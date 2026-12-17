package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
	"agent-v2/internal/tool"
)

// TestGitCommitsAgentDebugFlow 可直接在 IDE 调试登录、查库、Git、批准、工具、Run 保存和回放。
// PostgreSQL 来自显式 DATABASE_TEST_URL；Git 为真实临时仓库，模型是确定性 Fake。
func TestGitCommitsAgentDebugFlow(t *testing.T) {
	st, _ := testutil.Database(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("git-debug-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BootstrapOwner(t.Context(), store.BootstrapOwnerParams{UserID: "git-debug-owner", Username: "git-debug-owner", PasswordHash: hash, TenantName: "Debug"}); err != nil {
		t.Fatal(err)
	}
	// 登记前先校验真实仓库；不触碰当前项目历史，也不向模型发送源码。
	dir := testutil.Repository(t, "调试用合成提交")
	git, err := gitrepo.NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := gitrepo.InspectRepository(t.Context(), git, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterGitRepository(t.Context(), store.GitRepositoryRegistration{RepositoryID: "debug-repo", TenantID: "local", Name: "Debug", LocalPath: repo.CanonicalPath, DirectoryIdentity: repo.DirectoryIdentity}); err != nil {
		t.Fatal(err)
	}
	commits, err := gitrepo.ReadMainCommits(t.Context(), git, repo, 5)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]config.GitModelAccessApproval{{TenantID: "local", RepositoryID: "debug-repo", CommitID: commits[0].ID}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_MODEL_ACCESS_ALLOWLIST", string(raw))
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.NewTokenManager(auth.JWTConfig{Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), Issuer: "debug", Audience: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewLoginService(st, tokens, auth.NewLoginGuard())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewIdentityService(st, tokens)
	if err != nil {
		t.Fatal(err)
	}
	queries := 0
	source := httpCommitSource(func(ctx context.Context, tenant, id string) (store.GitRepository, error) {
		queries++
		return st.GetEnabledGitRepository(ctx, tenant, id)
	})
	reader, err := gitrepo.NewReader(source, git, cfg.GitModelAccessAllowlist, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	model, client := newFakeModel(t, `{"summary":"读取合成提交"}`, `{"action":"call_tool","tool_name":"list_recent_commits","arguments":{"repository_id":"debug-repo"}}`, `{"action":"answer"}`, `{"answer":"已读取合成提交。"}`)
	runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, nil, reader, nil))
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewAuthenticationHandler(login, identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, runner, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, token string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "git-debug-key")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("Debug HTTP=%d want=%d", rec.Code, status)
		}
		return decodeRunResponse(t, rec)
	}
	logged := request("POST", "/auth/login", `{"username":"git-debug-owner","password":"git-debug-password","tenant_id":"local"}`, "", 200)
	token, ok := logged["access_token"].(string)
	if !ok || token == "" {
		t.Fatal("没有登录 Token")
	}
	conversation := request("POST", "/conversations", `{"title":"Git Debug"}`, token, 201)
	id, ok := conversation["id"].(string)
	if !ok {
		t.Fatal("没有会话 ID")
	}
	path := "/conversations/" + id + "/runs"
	body := `{"question":"查询 debug-repo 最近提交","mode":"auto"}`
	first := request("POST", path, body, token, 201)
	runID, ok := first["run_id"].(string)
	if !ok {
		t.Fatal("没有 Run ID")
	}
	saved, err := st.GetRunResult(t.Context(), "local", "git-debug-owner", runID)
	if err != nil || saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 || model.callCount() != 4 || queries != 1 {
		t.Fatal("Git 问答链未完整执行")
	}
	var snapshot struct {
		RepositoryID string `json:"repository_id"`
		Commits      []struct {
			ID string `json:"commit_id"`
		} `json:"commits"`
	}
	if err := json.Unmarshal(saved.ToolCalls[0].Output, &snapshot); err != nil || snapshot.RepositoryID != "debug-repo" || len(snapshot.Commits) != 1 || snapshot.Commits[0].ID != commits[0].ID {
		t.Fatal("保存的工具快照错误")
	}
	// 停用后重放依然读取历史结果，不重新查仓库或调用模型。
	if err := st.SetGitRepositoryEnabled(t.Context(), "local", "debug-repo", false); err != nil {
		t.Fatal(err)
	}
	request("GET", "/runs/"+runID, "", token, 200)
	again := request("POST", path, body, token, 200)
	if again["run_id"] != runID || again["created"] != false || queries != 1 || model.callCount() != 4 {
		t.Fatal("回放触发了新的工具调用")
	}
}
