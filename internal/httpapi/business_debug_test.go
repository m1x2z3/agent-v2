package httpapi

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// 只用于单请求顺序 Debug 的有状态 Fake；隔离语义另由真实 PostgreSQL 测试证明。
type businessDebugStore struct {
	*fakeConversationStore
	owner, tenant string
	conversation  store.Conversation
	key           string
	saved         store.RunResult
}

func (s *businessDebugStore) CreateConversation(ctx context.Context, p store.CreateConversationParams) (store.Conversation, error) {
	c, err := s.fakeConversationStore.CreateConversation(ctx, p)
	if err == nil {
		s.owner, s.tenant, s.conversation = p.UserID, p.TenantID, c
	}
	return c, err
}
func (s *businessDebugStore) GetConversation(_ context.Context, tenant, user, id string) (store.Conversation, error) {
	if tenant != s.tenant || user != s.owner || id != s.conversation.ID {
		return store.Conversation{}, store.ErrConversationNotFound
	}
	return s.conversation, nil
}
func (s *businessDebugStore) StartRun(ctx context.Context, p store.StartRunParams) (store.Run, bool, error) {
	if _, err := s.GetConversation(ctx, p.TenantID, p.UserID, p.ConversationID); err != nil {
		return store.Run{}, false, err
	}
	if s.key == p.IdempotencyKey && s.saved.Run.ID != "" {
		return s.saved.Run, false, nil
	}
	s.key = p.IdempotencyKey
	return s.fakeConversationStore.StartRun(ctx, p)
}
func (s *businessDebugStore) FinishRun(ctx context.Context, p store.FinishRunParams) (store.Run, error) {
	run, err := s.fakeConversationStore.FinishRun(ctx, p)
	if err == nil {
		run.ConversationID = s.conversation.ID
		s.saved = store.RunResult{Run: run, Answer: p.Answer}
		for index, call := range p.ToolCalls {
			s.saved.ToolCalls = append(s.saved.ToolCalls, store.ToolCall{
				Sequence: index + 1, ToolName: call.ToolName, Arguments: call.Arguments, Output: call.Output,
			})
		}
	}
	return run, err
}
func (s *businessDebugStore) GetRunResult(_ context.Context, tenant, user, id string) (store.RunResult, error) {
	if tenant != s.tenant || user != s.owner || id != s.saved.Run.ID {
		return store.RunResult{}, store.ErrRunNotFound
	}
	return s.saved, nil
}

// 可直接 Debug：真实密码/JWT -> 登录 -> 私有会话 -> Agent/工具复查 -> 保存 -> 重放 -> 越权及降级拒绝。
// 数据库和对话模型端点均为确定性 Fake，不代表外部服务验收。
func TestBusinessAuthorizationDebugFlow(t *testing.T) {
	hash, err := auth.HashPassword("synthetic-password-123")
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.NewTokenManager(auth.JWTConfig{
		Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), Issuer: "test", Audience: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	member := store.Membership{TenantID: "local", TenantName: "Synthetic team", Role: store.RoleDeveloper}
	identityDB := &authenticationFixture{user: store.UserCredentials{ID: "user-1", PasswordHash: hash}, members: []store.Membership{member}}
	login, err := auth.NewLoginService(identityDB, tokens, auth.NewLoginGuard())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewIdentityService(businessIdentityStoreFunc(func(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
		if user == "other-user" {
			m := member
			m.Role = store.RoleAdmin
			return store.UserIdentity{UserID: user, Membership: &m}, nil
		}
		return identityDB.GetUserIdentity(ctx, user, tenant)
	}), tokens)
	if err != nil {
		t.Fatal(err)
	}
	model, client := newFakeModel(t, `{"summary":"摘要"}`, `{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
		`{"action":"answer"}`, `{"answer":"答案"}`)
	runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	st := &businessDebugStore{fakeConversationStore: newFakeConversationStore()}
	h, err := NewAuthenticationHandler(login, identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, runner, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, token string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "debug-key")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s 状态=%d，期望=%d", method, path, rec.Code, status)
		}
		return decodeRunResponse(t, rec)
	}
	logged := request("POST", "/auth/login", `{"username":"synthetic-user","password":"synthetic-password-123","tenant_id":"local"}`, "", 200)
	token, ok := logged["access_token"].(string)
	if !ok || token == "" {
		t.Fatal("登录未签发 Token")
	}
	created := request("POST", "/conversations", `{"title":"Debug"}`, token, 201)
	id, ok := created["id"].(string)
	if !ok || id == "" {
		t.Fatal("未创建会话")
	}
	path := "/conversations/" + id + "/runs"
	executed := request("POST", path, `{"question":"现在几点"}`, token, 201)
	if executed["answer"] != "答案" || model.callCount() != 4 || st.finishCount() != 1 {
		t.Fatal("执行链未完成")
	}
	replayed := request("POST", path, `{"question":"现在几点"}`, token, 200)
	if replayed["run_id"] != executed["run_id"] || replayed["created"] != false || model.callCount() != 4 {
		t.Fatal("重放触发了新执行")
	}
	otherToken, err := tokens.Sign("other-user", "local")
	if err != nil {
		t.Fatal(err)
	}
	request("GET", "/conversations/"+id, "", otherToken, 404)
	request("POST", path, `{"question":"现在几点"}`, otherToken, 404)
	member.Role = store.RoleViewer
	identityDB.mutate(false, member)
	request("POST", path, `{"question":"现在几点"}`, token, 403)
	request("GET", "/runs/"+st.saved.Run.ID, "", token, 200)
	identityDB.mutate(false)
	request("GET", "/conversations/"+id, "", token, 403)
	identityDB.mutate(true)
	request("GET", "/conversations/"+id, "", token, 401)
	identityDB.mutate(false, member)
	request("GET", "/conversations/"+id, "", token, 200)
	if model.callCount() != 4 || st.startCount() != 1 {
		t.Fatal("拒绝或查询触发了执行")
	}
}
