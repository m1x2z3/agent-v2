package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/mcpserver"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// TestMCPAgentDebugFlow 可单步跟踪登录、委派、真实 SDK 往返、工具执行、快照及重放。
// 模型、身份和业务存储为 Fake，不依赖 PostgreSQL、外部模型或本机启动的 MCP 服务。
func TestMCPAgentDebugFlow(t *testing.T) {
	hash, err := auth.HashPassword("synthetic-password-123")
	if err != nil {
		t.Fatal(err)
	}
	apiTokens, err := auth.NewTokenManager(auth.JWTConfig{Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), Issuer: "api", Audience: "api"})
	if err != nil {
		t.Fatal(err)
	}
	mcpTokens, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32))), Issuer: "mcp", Audience: "mcp"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, team string
		nullStatus bool
	}{
		{"team-a", "team-a", false},
		{"team-b", "team-b", false},
		{"recheck-failure", "team-a", false},
		{"null-agent", "team-a", true},
		{"null-run", "team-a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			team := tc.team
			db := &authenticationFixture{user: store.UserCredentials{ID: "user-1", PasswordHash: hash}, members: []store.Membership{{TenantID: team, TenantName: "Synthetic", Role: store.RoleDeveloper}}}
			login, err := auth.NewLoginService(db, apiTokens, auth.NewLoginGuard())
			if err != nil {
				t.Fatal(err)
			}
			identity, err := auth.NewIdentityService(db, apiTokens)
			if err != nil {
				t.Fatal(err)
			}
			delegation, err := auth.NewMCPDelegation(identity, mcpTokens)
			if err != nil {
				t.Fatal(err)
			}

			// 前三次为发现、列目录、调用的入口验签查库；第四次为工具执行前复查。
			var reads atomic.Int32
			remoteIdentity, err := auth.NewIdentityService(businessIdentityStoreFunc(func(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
				if reads.Add(1) == 4 && tc.name == "recheck-failure" {
					return store.UserIdentity{}, errors.New("private-identity-failure")
				}
				return db.GetUserIdentity(ctx, user, tenant)
			}), mcpTokens)
			if err != nil {
				t.Fatal(err)
			}
			reader, err := issue.NewReader(httpIssueSource(func(_ context.Context, tenant, id string) (store.Issue, error) {
				if id != "ISSUE-001" {
					return store.Issue{}, store.ErrIssueNotFound
				}
				item := issue.DemoIssues(tenant)[0]
				item.Description = "synthetic-content-" + tenant
				return item, nil
			}), httpIssueApproval(true), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			remote, err := mcpserver.NewHandler(remoteIdentity, tool.NewExecutor(nil, remoteIdentity, reader, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			var requests, calls atomic.Int32
			var loginExpiry atomic.Int64
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Header.Get("Mcp-Method") == "tools/call" {
					calls.Add(1)
				}
				// 先用生产验签器确认签名，再读取同一凭证的时间；不输出原始 Token。
				raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				got, err := mcpTokens.Verify(raw)
				if err != nil || got.UserID != "user-1" || got.TenantID != team {
					t.Error("MCP 身份不匹配")
					w.WriteHeader(401)
					return
				}
				var claims jwt.RegisteredClaims
				if _, _, err := jwt.NewParser().ParseUnverified(raw, &claims); err != nil || claims.ExpiresAt == nil || claims.IssuedAt == nil ||
					claims.ExpiresAt.Unix() > loginExpiry.Load() || claims.ExpiresAt.Sub(claims.IssuedAt.Time) != auth.MCPTokenLifetime {
					t.Error("MCP 委派期限不正确")
				}
				if tc.nullStatus && r.Header.Get("Mcp-Method") == "tools/call" {
					injectNullCallStatus(t, remote, w, r)
					return
				}
				remote.ServeHTTP(w, r)
			}))
			defer s.Close()
			client, err := mcpclient.NewClient(s.URL+"/mcp", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			model, llm := newFakeModel(t, `{"summary":"查询工单"}`, `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`, `{"action":"answer"}`, `{"answer":"已查询工单"}`)
			runner, err := agent.NewWithMCP(t.Context(), llm, tool.NewExecutor(nil, identity, nil, nil, nil), client, delegation)
			if err != nil {
				t.Fatal(err)
			}
			st := &businessDebugStore{fakeConversationStore: newFakeConversationStore()}
			logger, logs := capturedLogger()
			h, err := NewAuthenticationHandler(login, identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, runner, logger, handlerTestConfig(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			var token string
			request := func(path, body string, status int) map[string]any {
				t.Helper()
				req := httptest.NewRequest("POST", path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "mcp-debug-key")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != status {
					t.Fatalf("%s 状态=%d，期望=%d", path, rec.Code, status)
				}
				if strings.Contains(rec.Body.String(), "private-identity-failure") {
					t.Fatal("内部错误泄露")
				}
				return decodeRunResponse(t, rec)
			}
			logged := request("/auth/login", fmt.Sprintf(`{"username":"synthetic-user","password":"synthetic-password-123","tenant_id":%q}`, team), 200)
			token, _ = logged["access_token"].(string)
			signed, err := apiTokens.Verify(token)
			if err != nil {
				t.Fatal(err)
			}
			loginExpiry.Store(signed.ExpiresAt.Unix())
			path := "/agent"
			if tc.name != "null-agent" {
				conv := request("/conversations", `{"title":"MCP Debug"}`, 201)
				path = "/conversations/" + conv["id"].(string) + "/runs"
			}
			const body = `{"question":"查询合成工单","mode":"auto"}`
			if tc.name == "recheck-failure" || tc.nullStatus {
				status, code := 500, codeInternalError
				if tc.nullStatus {
					status, code = 502, codeAgentFailed
				}
				response := request(path, body, status)
				failure, ok := response["error"].(map[string]any)
				if !ok || failure["code"] != code || response["answer"] != nil || response["tool_calls"] != nil ||
					st.finishCount() != 0 || model.callCount() != 2 {
					t.Fatal("工具失败后错误分类不符、继续回答或生成成功快照")
				}
				if path == "/agent" {
					if st.startCount() != 0 || st.failCount() != 0 {
						t.Fatal("临时请求不应写入 Run")
					}
				} else if p, ok := st.lastFail(); !ok || st.failCount() != 1 || p.Status != store.RunStatusFailed || p.ErrorCode != code || p.ErrorStage != "tool" {
					t.Fatal("工具故障未按原分类完成失败收尾")
				}
			} else {
				first := request(path, body, 201)
				saved := st.saved
				if first["answer"] != "已查询工单" || saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 ||
					saved.ToolCalls[0].ToolName != "get_issue" || !json.Valid(saved.ToolCalls[0].Output) || !strings.Contains(string(saved.ToolCalls[0].Output), "synthetic-content-"+team) {
					t.Fatal("工单快照错误")
				}
				again := request(path, body, 200)
				if again["run_id"] != first["run_id"] || again["created"] != false || !reflect.DeepEqual(again["tool_calls"], first["tool_calls"]) ||
					model.callCount() != 4 || st.finishCount() != 1 {
					t.Fatal("重放触发执行或改变工具快照")
				}
			}
			if calls.Load() != 1 || requests.Load() != 3 || reads.Load() != 4 {
				t.Fatalf("调用=%d 请求=%d 身份读取=%d", calls.Load(), requests.Load(), reads.Load())
			}
			for _, secret := range []string{token, "synthetic-content-", "private-identity-failure", "mcp-debug-key", "ISSUE-001"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatal("日志泄露敏感内容")
				}
			}
		})
	}
}

// 仅替换真实成功响应的状态字段，保留协议 ID、工具正文及服务端授权检查。
func injectNullCallStatus(t *testing.T, remote http.Handler, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	rec := httptest.NewRecorder()
	remote.ServeHTTP(rec, r)
	var reply map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
		t.Error("未收到可注入故障的 MCP 响应")
		return
	}
	result, ok := reply["result"].(map[string]any)
	if !ok || result["content"] == nil || result["isError"] == true {
		t.Error("注入前工具调用未成功")
		return
	}
	result["isError"] = nil
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		t.Error("写入模拟响应失败")
	}
}

func TestMCPDelegationIdentityDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget time.Duration
		status int
		code   string
	}{
		{"identity", time.Minute, http.StatusInternalServerError, codeInternalError},
		{"mcp_budget", time.Second, http.StatusBadGateway, codeAgentFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{
					Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32))), Issuer: "mcp", Audience: "mcp",
				})
				if err != nil {
					t.Fatal(err)
				}
				reads := 0
				identity, err := auth.NewIdentityService(businessIdentityStoreFunc(func(ctx context.Context, _, _ string) (store.UserIdentity, error) {
					reads++
					<-ctx.Done()
					return store.UserIdentity{}, ctx.Err()
				}), manager)
				if err != nil {
					t.Fatal(err)
				}
				delegation, err := auth.NewMCPDelegation(identity, manager)
				if err != nil {
					t.Fatal(err)
				}
				ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{
					UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleDeveloper},
					ExpiresAt: time.Now().Add(time.Hour),
				})
				if err != nil {
					t.Fatal(err)
				}
				// 两种超时均发生在签发前，无需启动 MCP 服务。
				client, err := mcpclient.NewClient("http://127.0.0.1:18081/mcp", tc.budget)
				if err != nil {
					t.Fatal(err)
				}
				_, err = client.InvokeGetIssue(ctx, delegation, []byte(`{"issue_id":"ISSUE-001"}`))
				got := classifyAgentFailure(ctx, err)
				if reads != 1 || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) ||
					errors.Is(err, auth.ErrIdentityOperation) != (tc.code == codeInternalError) || got.Status != tc.status || got.Code != tc.code {
					t.Fatalf("委派超时分类错误：读取=%d 状态=%d 错误码=%s", reads, got.Status, got.Code)
				}
			})
		})
	}
}

func TestMCPCredentialAndBudgetClassification(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{mcpclient.ErrExpiredCredential, 401}, {context.DeadlineExceeded, 502}, {mcpclient.ErrRemoteCall, 502},
		{mcpclient.ErrRemoteInternal, 500}, {auth.ErrIdentityOperation, 500},
	} {
		if got := classifyAgentFailure(t.Context(), tc.err); got.Status != tc.status {
			t.Fatalf("状态=%d, 期望=%d", got.Status, tc.status)
		}
	}
}
