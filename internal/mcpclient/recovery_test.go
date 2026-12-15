package mcpclient_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/mcpserver"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type recoveryIdentity struct {
	reads atomic.Int32
	role  atomic.Value
}

func (s *recoveryIdentity) GetUserIdentity(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
	s.reads.Add(1)
	id, err := (identityStore{}).GetUserIdentity(ctx, user, tenant)
	if role, ok := s.role.Load().(store.MembershipRole); ok {
		if role == "" {
			id.Membership = nil
		} else {
			id.Membership.Role = role
		}
	}
	return id, err
}

type recoveryIssues struct{ queries atomic.Int32 }

func (s *recoveryIssues) GetIssue(ctx context.Context, tenant, id string) (store.Issue, error) {
	s.queries.Add(1)
	return (scopedIssues{}).GetIssue(ctx, tenant, id)
}

type recoveryFixture struct {
	local, remote recoveryIdentity
	issues        recoveryIssues
	delegation    *auth.MCPDelegation
	handler       http.Handler
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	f := new(recoveryFixture)
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("r", 32)))
	manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: secret, Issuer: "recovery", Audience: "recovery"})
	if err != nil {
		t.Fatal(err)
	}
	// 委派前复查与服务端认证分别计数，相同 JWT 不足以证明只委派了一次。
	local, err := auth.NewIdentityService(&f.local, manager)
	if err != nil {
		t.Fatal(err)
	}
	f.delegation, err = auth.NewMCPDelegation(local, manager)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := auth.NewIdentityService(&f.remote, manager)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := issue.NewReader(&f.issues, approved(true), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	f.handler, err = mcpserver.NewHandler(remote, tool.NewExecutor(nil, remote, reader, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func recoveryContext(t *testing.T) context.Context {
	t.Helper()
	ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{
		UserID: "user-1", Membership: store.Membership{TenantID: "team-1", Role: store.RoleDeveloper},
		ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func disconnectRecovery(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error("未能注入连接中断")
		return
	}
	_ = conn.Close()
}

func TestMCPRecoveryBeforeCall(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		want                  error
		lists, calls, queries int32
	}{
		{"recover", nil, 1, 1, 1},
		{"removed", auth.ErrTenantAccessDenied, 0, 0, 0},
		{"downgraded", auth.ErrPermissionDenied, 1, 1, 0},
		{"lost_result", mcpclient.ErrCallOutcomeUnknown, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			var discover, lists, calls atomic.Int32
			var once sync.Once
			var bearer string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				once.Do(func() { bearer = r.Header.Get("Authorization") })
				if bearer == "" || bearer != r.Header.Get("Authorization") || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Idempotency-Key") != "" {
					t.Error("凭证变化或附带幂等键")
				}
				switch r.Header.Get("Mcp-Method") {
				case "server/discover":
					if discover.Add(1) == 1 {
						// 完成首次认证后丢弃发现响应，第二次必须重新查当前身份。
						rec := httptest.NewRecorder()
						f.handler.ServeHTTP(rec, r)
						if rec.Code != 200 || f.remote.reads.Load() == 0 {
							t.Error("首次发现未认证成功")
						}
						switch tc.name {
						case "removed":
							f.remote.role.Store(store.MembershipRole(""))
						case "downgraded":
							f.remote.role.Store(store.RoleViewer)
						}
						disconnectRecovery(t, w)
						return
					}
				case "tools/list":
					lists.Add(1)
				case "tools/call":
					calls.Add(1)
					if tc.name == "lost_result" {
						rec := httptest.NewRecorder()
						f.handler.ServeHTTP(rec, r)
						if rec.Code != 200 || f.issues.queries.Load() != 1 {
							t.Error("中断前查询未完成")
						}
						disconnectRecovery(t, w)
						return
					}
				}
				f.handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			client, err := mcpclient.NewClient(server.URL+"/mcp", 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.InvokeGetIssue(recoveryContext(t), f.delegation, []byte(`{"issue_id":"ISSUE-001"}`))
			if !errors.Is(err, tc.want) || err == nil && !strings.Contains(string(result.Output), `"found":true`) || err != nil && len(result.Output) != 0 {
				t.Fatalf("重建结果异常: %v", err)
			}
			if f.local.reads.Load() != 1 || discover.Load() != 2 || lists.Load() != tc.lists || calls.Load() != tc.calls || f.issues.queries.Load() != tc.queries {
				t.Fatalf("复查/发现/目录/到达/查询=%d/%d/%d/%d/%d", f.local.reads.Load(), discover.Load(), lists.Load(), calls.Load(), f.issues.queries.Load())
			}
		})
	}
}

func TestMCPNoRetryAfterCall(t *testing.T) {
	f := newRecoveryFixture(t)
	var calls, discovery, lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Mcp-Method") {
		case "server/discover":
			discovery.Add(1)
		case "tools/list":
			lists.Add(1)
		case "tools/call":
			calls.Add(1)
			disconnectRecovery(t, w)
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	client, err := mcpclient.NewClient(server.URL+"/mcp", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := recoveryContext(t)
	_, err = client.InvokeGetIssue(ctx, f.delegation, []byte(`{"issue_id":"ISSUE-001"}`))
	if !errors.Is(err, mcpclient.ErrCallOutcomeUnknown) {
		t.Fatalf("调用后断连分类 = %v", err)
	}
	if calls.Load() != 1 || discovery.Load() != 1 || lists.Load() != 1 || f.issues.queries.Load() != 0 {
		t.Fatal("调用到达后中断仍重新准备或执行了查询")
	}
}

func TestMCPInvokeToolRecovery(t *testing.T) {
	for _, tc := range []struct {
		name         string
		schema       json.RawMessage
		args, output string
	}{
		{tool.NameGetIssue, tool.GetIssueInputSchema(), `{"issue_id":"ISSUE-001"}`, `{"schema_version":1,"data_source":"seed","found":false,"issue":null}`},
		{tool.NameSearchProjectDocs, tool.SearchProjectDocsInputSchema(), `{"query":"fixture"}`, `{"documents":[],"truncated":false}`},
		{tool.NameListRecentCommits, tool.ListRecentCommitsInputSchema(), `{"repository_id":"repo-a"}`, `{"schema_version":1,"data_source":"local_git","repository_id":"repo-a","branch":"main","commits":[]}`},
		{tool.NameSearchErrorLogs, tool.SearchErrorLogsInputSchema(), `{"start_time":"2026-01-01T00:00:00Z","end_time":"2026-01-02T00:00:00Z","keyword":"demo"}`, `{"schema_version":1,"data_source":"seed","logs":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			var discover, lists, calls atomic.Int32
			srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
			srv.AddTool(&mcp.Tool{Name: tc.name, InputSchema: tc.schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: tc.output}}}, nil
			})
			h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Header.Get("Mcp-Method") {
				case "server/discover":
					discover.Add(1)
				case "tools/list":
					if lists.Add(1) == 1 {
						disconnectRecovery(t, w)
						return
					}
				}
				h.ServeHTTP(w, r)
			}))
			defer s.Close()
			c, err := mcpclient.NewClient(s.URL+"/mcp", 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.InvokeTool(recoveryContext(t), f.delegation, tc.name, []byte(tc.args))
			if err != nil || got.ToolName != tc.name || string(got.Output) != tc.output || f.local.reads.Load() != 1 || discover.Load() != 2 || lists.Load() != 2 || calls.Load() != 1 {
				t.Fatalf("四工具重建契约不符: %v", err)
			}
		})
	}
}

func TestMCPLegacyDocuments(t *testing.T) {
	f := newRecoveryFixture(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	const output = `{"documents":[],"truncated":false}`
	srv.AddTool(&mcp.Tool{Name: tool.NameSearchProjectDocs, InputSchema: tool.SearchProjectDocsInputSchema()}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: output}}}, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	var mu sync.Mutex
	var methods []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 旧协议没有 Mcp-Method 头，按 JSON-RPC 方法计数，保留原始正文交给 SDK。
		raw, err := io.ReadAll(r.Body)
		var req struct {
			Method string
			ID     json.RawMessage
		}
		if err != nil || json.Unmarshal(raw, &req) != nil {
			t.Error("无法解析旧协议请求")
			return
		}
		mu.Lock()
		methods = append(methods, req.Method)
		mu.Unlock()
		if req.Method == "server/discover" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"supportedVersions": []string{"2025-11-25"}, "capabilities": map[string]any{"tools": map[string]any{}}}})
			return
		}
		if req.Method == "tools/call" && r.Header.Get("Mcp-Protocol-Version") != "2025-11-25" {
			t.Error("未按协商版本调用文档工具")
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		h.ServeHTTP(w, r)
	}))
	defer s.Close()
	c, err := mcpclient.NewClient(s.URL+"/mcp", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.InvokeTool(recoveryContext(t), f.delegation, tool.NameSearchProjectDocs, []byte(`{"query":"fixture"}`))
	mu.Lock()
	defer mu.Unlock()
	if err != nil || string(got.Output) != output || strings.Join(methods, ",") != "server/discover,initialize,notifications/initialized,tools/list,tools/call" {
		t.Fatalf("旧协议文档调用异常，序列=%v，错误=%v", methods, err)
	}
}

func TestMCPConcurrentRecovery(t *testing.T) {
	f := newRecoveryFixture(t)
	var mu sync.Mutex
	// 仅在此测试内按凭证分组，两个身份各自消耗一次恢复机会。
	attempts := make(map[string]int)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") == "server/discover" {
			key := r.Header.Get("Authorization")
			mu.Lock()
			attempts[key]++
			first := attempts[key] == 1
			mu.Unlock()
			if first {
				disconnectRecovery(t, w)
				return
			}
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer s.Close()
	c, err := mcpclient.NewClient(s.URL+"/mcp", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two"} {
		user, team := "user-"+id, "team-"+id
		ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{UserID: user, Membership: store.Membership{TenantID: team, Role: store.RoleDeveloper}, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			res, err := c.InvokeGetIssue(ctx, f.delegation, []byte(`{"issue_id":"ISSUE-001"}`))
			if err != nil || !strings.Contains(string(res.Output), user+"/"+team+"/ISSUE-001") {
				t.Error("并发重建后结果与身份不匹配")
			}
		})
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 2 || f.local.reads.Load() != 2 || f.issues.queries.Load() != 2 {
		t.Fatal("凭证、委派或查询次数不符")
	}
	for _, n := range attempts {
		if n != 2 {
			t.Fatal("恢复次数跨操作共享")
		}
	}
}
