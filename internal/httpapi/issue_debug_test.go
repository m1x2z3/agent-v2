package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// TestIssueAgentDebugFlow 可在 IDE 中逐步调试整个链路：登录 -> 工具 -> 查询/批准 -> 保存/重放。
// 需要 DATABASE_TEST_URL 指向本机专用测试库；真实 PostgreSQL，模型为确定性 Fake。
// Handler、Agent、Reader 与 Store 均在当前测试进程内，断点不需要附加到服务器子进程。
func TestIssueAgentDebugFlow(t *testing.T) {
	if strings.TrimSpace(os.Getenv("DATABASE_TEST_URL")) == "" {
		t.Skip("DATABASE_TEST_URL is not set; real PostgreSQL Issue Debug flow not run")
	}
	st, _ := documentHTTPDatabase(t)
	hash, err := auth.HashPassword("issue-debug-password")
	if err != nil {
		t.Fatal(err)
	}
	// 旧隔离夹具只有一个无成员关系的用户；使用独立 Owner 完成正式初始化。
	if err := st.BootstrapOwner(t.Context(), store.BootstrapOwnerParams{
		UserID: "issue-debug-owner", Username: "issue-debug-owner", PasswordHash: hash, TenantName: "Debug",
	}); err != nil {
		t.Fatal(err)
	}
	seeds := issue.DemoIssues("local")
	if result, err := st.SeedIssues(t.Context(), "local", seeds); err != nil || result.Inserted != 50 {
		t.Fatal("seed failed")
	}

	// 精确批准第一条合成内容，配置仍从临时工作目录加载，不读取实际 .env。
	contentHash, err := store.IssueContentHash(seeds[0])
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]config.IssueModelAccessVersion{{TenantID: "local", IssueID: "ISSUE-001", ContentHash: contentHash}})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("ISSUE_MODEL_ACCESS_ALLOWLIST", string(raw))
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST", "")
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
	reader, err := issue.NewReader(st, cfg.IssueModelAccessAllowlist, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	model, client := newFakeModel(t, `{"summary":"查询合成工单"}`, `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`, `{"action":"answer"}`, `{"answer":"已读取合成工单。"}`)
	runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, reader, nil, nil))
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
		req.Header.Set("Idempotency-Key", "issue-debug-key")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("Debug status=%d want=%d", rec.Code, status)
		}
		return decodeRunResponse(t, rec)
	}
	logged := request("POST", "/auth/login", `{"username":"issue-debug-owner","password":"issue-debug-password","tenant_id":"local"}`, "", 200)
	token, ok := logged["access_token"].(string)
	if !ok || token == "" {
		t.Fatal("login did not issue token")
	}
	conversation := request("POST", "/conversations", `{"title":"Issue Debug"}`, token, 201)
	conversationID, ok := conversation["id"].(string)
	if !ok || conversationID == "" {
		t.Fatal("conversation missing")
	}
	path := "/conversations/" + conversationID + "/runs"
	body := `{"question":"查询 ISSUE-001","mode":"auto"}`
	first := request("POST", path, body, token, 201)
	runID, ok := first["run_id"].(string)
	if !ok || runID == "" {
		t.Fatal("run id missing")
	}
	saved, err := st.GetRunResult(t.Context(), "local", "issue-debug-owner", runID)
	if err != nil || saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 || model.callCount() != 4 {
		t.Fatal("Issue flow incomplete")
	}
	var output struct {
		Found bool `json:"found"`
		Issue struct {
			Description string `json:"description"`
			Hash        string `json:"content_hash"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(saved.ToolCalls[0].Output, &output); err != nil || !output.Found || output.Issue.Description != seeds[0].Description || output.Issue.Hash != contentHash {
		t.Fatal("wrong persisted Issue snapshot")
	}
	request("GET", "/runs/"+runID, "", token, 200)
	again := request("POST", path, body, token, 200)
	if again["run_id"] != runID || again["created"] != false || model.callCount() != 4 {
		t.Fatal("replay invoked Agent")
	}
}
