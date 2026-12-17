package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// SDK 会把 HTTP 拒绝包装为调用错误。只在移除后唯一的列目录请求上核验原始拒绝，不保存正文。
type memberTransport struct {
	endpoint, token string
	base            http.Transport
	calls           atomic.Int32
	lists           atomic.Int32
	tenantDenied    atomic.Bool
}

func (b *memberTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != b.endpoint {
		return nil, errors.New("直接 MCP 请求目标错误")
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	resp, err := b.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	switch req.Header.Get("Mcp-Method") {
	case "tools/call":
		b.calls.Add(1)
		return resp, nil
	case "tools/list":
		b.lists.Add(1)
	default:
		return resp, nil
	}
	const limit = 4096
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body.Close()
	if err != nil || len(data) > limit {
		return nil, errors.New("成员移除响应读取失败或超限")
	}
	b.tenantDenied.Store(resp.StatusCode == http.StatusForbidden && matchesResearchJSON(string(data),
		map[string]any{"error": map[string]any{"code": "TENANT_ACCESS_DENIED", "message": "tenant access denied"}}))
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

func directMCPSession(t *testing.T, addr, token string) (*mcp.ClientSession, *memberTransport) {
	t.Helper()
	tr := &memberTransport{endpoint: "http://" + addr + "/mcp", token: token,
		base: http.Transport{Proxy: nil, DisableCompression: true}}
	t.Cleanup(tr.base.CloseIdleConnections)
	client := mcp.NewClient(&mcp.Implementation{Name: "member-direct", Version: "1"}, &mcp.ClientOptions{
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: tr.endpoint,
		HTTPClient: &http.Client{Transport: tr, Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal("直接 MCP Session 连接失败")
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, tr
}

func matchesMemberResult(result *mcp.CallToolResult, want map[string]any, denied bool) bool {
	if denied {
		want = map[string]any{"error": map[string]any{"code": "PERMISSION_DENIED", "message": "permission denied"}}
	}
	return matchesDirectResult(result, want, denied)
}

func matchesDirectResult(result *mcp.CallToolResult, want map[string]any, denied bool) bool {
	if result == nil || result.IsError != denied || len(result.Content) != 1 || result.StructuredContent != nil ||
		result.NeedsInput() || result.RequestState != "" || len(result.InputRequests) != 0 {
		return false
	}
	// 默认协议由 SDK 添加服务标识；拒绝通过其他元数据夹带业务结果。
	serverInfo := mcp.Meta{mcp.MetaKeyServerInfo: map[string]any{"name": "agent-v2-mcp", "version": "0.1.0"}}
	if len(result.Meta) != 0 && !reflect.DeepEqual(result.Meta, serverInfo) {
		return false
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok || text == nil || len(text.Meta) != 0 || text.Annotations != nil {
		return false
	}
	return matchesResearchJSON(text.Text, want)
}

func checkMCPMemberChanges(t *testing.T, api *restartAPI, st *store.Store, addr string, evidence []researchCall, head string) {
	t.Helper()
	const memberID = "member-direct"
	if err := st.CreateUser(t.Context(), store.CreateUserParams{UserID: memberID, Username: memberID, PasswordHash: "fixture"}); err != nil {
		t.Fatal("创建直接 MCP 成员失败")
	}
	api.request(t, http.MethodPost, "/team/members", "", map[string]any{"user_id": memberID, "role": "maintainer"}, http.StatusCreated)
	manager, err := auth.NewMCPTokenManager(testMCPConfig(addr).JWT)
	if err != nil {
		t.Fatal("初始化 MCP 签发器失败")
	}
	sign := func(id string) string {
		t.Helper()
		token, err := manager.Sign(id, "local", 5*time.Minute)
		if err != nil {
			t.Fatal("签发测试身份失败")
		}
		return token
	}
	calls := []researchCall{
		evidence[0], evidence[1],
		{tool.NameListRecentCommits, map[string]any{"repository_id": "repo-a"}, researchCommitOutput(t, head)},
		{tool.NameSearchErrorLogs, documentAgentJSON(t, json.RawMessage(logProcessArguments)), logProcessOutput(t, recentLogFixture(errorlog.DemoLogs("local")))},
	}
	check := func(session *mcp.ClientSession, tr *memberTransport, role string) {
		t.Helper()
		for _, call := range calls {
			before := tr.calls.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.name, Arguments: call.arguments})
			cancel()
			denied := role == "viewer" || role == "developer" && call.name == tool.NameSearchErrorLogs
			if err != nil || tr.calls.Load() != before+1 || !matchesMemberResult(result, call.output, denied) {
				t.Fatalf("%s 直调 %s 结果或拒绝分类错误", role, call.name)
			}
		}
	}
	admin, adminTransport := directMCPSession(t, addr, sign("user-1"))
	check(admin, adminTransport, "admin")
	// 目标成员只签发一次，沿用同一 SDK Session，强制服务端逐请求重新读取角色。
	token := sign(memberID)
	member, transport := directMCPSession(t, addr, token)
	check(member, transport, "maintainer")
	for _, role := range []string{"developer", "viewer"} {
		api.request(t, http.MethodPost, "/team/members/set-role", "", map[string]any{"user_id": memberID, "role": role}, http.StatusOK)
		check(member, transport, role)
	}
	api.request(t, http.MethodPost, "/team/members/remove", "", map[string]any{"user_id": memberID}, http.StatusOK)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, listErr := member.ListTools(ctx, nil)
	id, err := manager.Verify(token)
	if err != nil || id.UserID != memberID || id.TenantID != "local" {
		t.Fatal("移除后原凭证未通过独立验签")
	}
	if listErr == nil || ctx.Err() != nil || transport.lists.Load() != 1 || !transport.tenantDenied.Load() {
		t.Fatal("移除后原凭证未收到唯一的 403 TENANT_ACCESS_DENIED")
	}
}

func researchCommitOutput(t *testing.T, head string) map[string]any {
	t.Helper()
	// 临时仓库的固定提交时间从东八区换算为 UTC。
	return documentAgentJSON(t, map[string]any{"schema_version": 1, "data_source": "local_git", "repository_id": "repo-a",
		"branch": "main", "commits": []any{map[string]any{"commit_id": head, "subject": "research fixture", "committed_at": "2026-01-01T19:04:05Z"}}})
}

func TestMCPMemberResult(t *testing.T) {
	const denied = `{"error":{"code":"PERMISSION_DENIED","message":"permission denied"}}`
	want := map[string]any{"found": true}
	response := func(raw string, failed bool) *mcp.CallToolResult {
		return &mcp.CallToolResult{IsError: failed, Content: []mcp.Content{&mcp.TextContent{Text: raw}}}
	}
	extra := response(denied, true)
	extra.StructuredContent = want
	meta := response(denied, true)
	meta.Meta = mcp.Meta{"other": want}
	for _, tc := range []struct {
		name     string
		result   *mcp.CallToolResult
		deny, ok bool
	}{
		{"read", response(`{"found":true}`, false), false, true},
		{"denied", response(denied, true), true, true},
		{"nil", nil, false, false},
		{"empty", &mcp.CallToolResult{}, false, false},
		{"other_content", &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{}}}, false, false},
		{"unrelated", response(`{"found":false}`, false), false, false},
		{"wrong_flag", response(denied, false), true, false},
		{"wrong_code", response(`{"error":{"code":"INTERNAL_ERROR","message":"permission denied"}}`, true), true, false},
		{"extra_data", response(`{"error":{"code":"PERMISSION_DENIED","message":"permission denied"},"found":true}`, true), true, false},
		{"structured", extra, true, false},
		{"metadata", meta, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if matchesMemberResult(tc.result, want, tc.deny) != tc.ok {
				t.Fatal("成员直调断言误判")
			}
		})
	}
}
