package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/tool"
)

const (
	issueArgs = `{"issue_id":"ISSUE-001"}`
	notFound  = `{"schema_version":1,"data_source":"seed","found":false,"issue":null}`
)

// 在真实 SDK 的 HTTP 接收端计数，避免把一次 Go 方法调用误当作一次出站。
func TestMCPWireContract(t *testing.T) {
	const discover = "server/discover"
	const list = discover + ",tools/list"
	const call = list + ",tools/call"
	for _, tc := range []struct {
		name, methods string
		want          error
	}{
		{"normal", call, nil},
		{"legacy", discover + ",initialize,notifications/initialized,tools/list,tools/call", nil},
		{"wrong-type", list, ErrToolCatalog},
		{"param-header", list, ErrToolCatalog},
		{"duplicate-tool", list, ErrToolCatalog},
		{"next-page", list, ErrToolCatalog},
		{"refresh", call, ErrRemoteCall},
		{"invalid-json", discover, ErrRemoteCall},
		{"duplicate", discover, ErrRemoteCall},
		{"invalid-discovery", discover, ErrRemoteCall},
		{"chunked-limit", discover, ErrRemoteCall},
		{"header-limit", discover, ErrRemoteCall},
		{"stream", discover, ErrRemoteCall},
		{"unknown-401", discover, ErrRemoteCall},
		{"unauthenticated", discover, auth.ErrUnauthenticated},
		{"protocol-403", discover, ErrRemoteCall},
		{"denied", discover, auth.ErrTenantAccessDenied},
		{"internal", discover, ErrRemoteInternal},
		{"busy", discover, ErrRemoteCall},
		{"local-timeout", discover, context.DeadlineExceeded},
		{"expires", discover, ErrExpiredCredential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schema map[string]any
			if err := json.Unmarshal(tool.GetIssueInputSchema(), &schema); err != nil {
				t.Fatal(err)
			}
			property := schema["properties"].(map[string]any)["issue_id"].(map[string]any)
			switch tc.name {
			case "wrong-type":
				property["type"] = "integer"
			case "param-header":
				property["x-mcp-header"] = "Fixture"
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
			srv.AddTool(&mcp.Tool{Name: tool.NameGetIssue, InputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: notFound}}}, nil
			})
			h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
			var mu sync.Mutex
			var methods []string
			release := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("Mcp-Param-Fixture") != "" {
					t.Error("凭证缺失或工具参数被写入 HTTP 头")
				}
				b, err := io.ReadAll(r.Body)
				var p struct {
					Method string
					ID     json.RawMessage
				}
				if err != nil || json.Unmarshal(b, &p) != nil {
					t.Error("夹具无法读取协议请求")
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(b))
				mu.Lock()
				methods = append(methods, p.Method)
				mu.Unlock()
				if p.Method == discover {
					w.Header().Set("Content-Type", "application/json")
					switch tc.name {
					case "legacy":
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"unsupported"}}`, p.ID)
						return
					case "invalid-json":
						io.WriteString(w, "{")
						return
					case "invalid-discovery":
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, p.ID)
						return
					case "duplicate":
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"id":%s,"result":{"supportedVersions":["2026-07-28"],"capabilities":{}}}`, p.ID, p.ID)
						return
					case "chunked-limit":
						w.(http.Flusher).Flush()
						io.WriteString(w, strings.Repeat(" ", maxResponseBodyBytes+1))
						return
					case "header-limit":
						w.Header().Set("X-Fixture", strings.Repeat("a", maxResponseHeaderBytes))
					case "stream":
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {}\n\n")
						return
					case "expires", "local-timeout":
						// 不发送响应，直到调用预算到期。关闭通道保证断言失败时也能回收服务端。
						select {
						case <-r.Context().Done():
						case <-release:
						}
						return
					}
					status, code := 0, ""
					switch tc.name {
					case "unknown-401":
						status, code = 401, "UNKNOWN"
					case "unauthenticated":
						status, code = 401, "UNAUTHENTICATED"
					case "protocol-403":
						status, code = 403, "MCP_PROTOCOL_ERROR"
					case "denied":
						status, code = 403, "TENANT_ACCESS_DENIED"
					case "internal":
						status, code = 500, "INTERNAL_ERROR"
					case "busy":
						status, code = 429, "BUSY"
					}
					if status != 0 {
						w.WriteHeader(status)
						fmt.Fprintf(w, `{"error":{"code":%q,"message":"private-fixture"}}`, code)
						return
					}
					w.Header().Del("Content-Type")
				}
				if p.Method == "tools/list" && (tc.name == "duplicate-tool" || tc.name == "next-page") {
					page := map[string]any{"tools": []any{map[string]any{"name": "get_issue", "inputSchema": schema}}}
					if tc.name == "duplicate-tool" {
						page["tools"] = append(page["tools"].([]any), map[string]any{"name": "get_issue", "inputSchema": map[string]any{"type": "object", "x-mcp-header": "invalid"}})
					} else {
						page["nextCursor"] = "next"
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": p.ID, "result": page}); err != nil {
						t.Error(err)
					}
					return
				}
				if tc.name == "refresh" && p.Method == "tools/call" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"fixture"}}`, p.ID, mcp.CodeHeaderMismatch)
					return
				}
				h.ServeHTTP(w, r)
			}))
			defer s.Close()
			defer close(release)
			timeout, lifetime := 3*time.Second, time.Minute
			if tc.name == "expires" {
				lifetime = 250 * time.Millisecond
			}
			if tc.name == "local-timeout" {
				timeout = 250 * time.Millisecond
			}
			client, err := NewClient(s.URL+"/mcp", timeout)
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.CallGetIssue(t.Context(), "team", "synthetic", time.Now().Add(lifetime), []byte(issueArgs))
			mu.Lock()
			actual := strings.Join(methods, ",")
			mu.Unlock()
			if actual != tc.methods || !errors.Is(err, tc.want) || (err == nil && string(got.Output) != notFound) || (err != nil && len(got.Output) != 0) {
				t.Fatalf("实际出站=%s，错误=%v；期望=%s，%v", actual, err, tc.methods, tc.want)
			}
		})
	}
}

func TestIssueCatalogAndResult(t *testing.T) {
	for _, page := range []*mcp.ListToolsResult{
		nil, {}, {Tools: []*mcp.Tool{nil}}, {Tools: make([]*mcp.Tool, 33)},
		{NextCursor: "next"}, {Tools: []*mcp.Tool{{Name: "other"}}},
	} {
		if !errors.Is(validateCatalogFor(page, tool.NameGetIssue), ErrToolCatalog) {
			t.Fatal("非法目录被接受")
		}
	}
	text := &mcp.TextContent{Text: notFound}
	validate, err := bindResultValidator(tool.NameGetIssue, "team", []byte(issueArgs))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []*mcp.CallToolResult{
		nil, {}, {Content: []mcp.Content{text, text}}, {Content: []mcp.Content{&mcp.ImageContent{}}},
		{Content: []mcp.Content{text}, StructuredContent: map[string]any{"found": true}},
		{Content: []mcp.Content{&mcp.TextContent{Text: `{"error":{"code":"UNKNOWN","code":"UNAUTHENTICATED","message":"fixture"}}`}}, IsError: true},
	} {
		if _, err := convertSelectedResult(bad, tool.NameGetIssue, validate); !errors.Is(err, ErrInvalidRemoteResult) {
			t.Fatal("非法结果被接受")
		}
	}
	for code, want := range map[string]error{
		"UNAUTHENTICATED": auth.ErrUnauthenticated, "TENANT_ACCESS_DENIED": auth.ErrTenantAccessDenied,
		"PERMISSION_DENIED": auth.ErrPermissionDenied, "MODEL_ACCESS_NOT_APPROVED": issue.ErrModelAccessNotApproved,
		"INVALID_ARGUMENTS": tool.ErrInvalidArguments, "TOOL_FAILED": tool.ErrToolFailed,
		"IDENTITY_CHECK_FAILED": auth.ErrIdentityOperation, "ISSUE_LOOKUP_FAILED": tool.ErrIssueLookupFailed,
		"REQUEST_TIMEOUT": context.DeadlineExceeded, "UNKNOWN": ErrInvalidRemoteResult,
	} {
		raw := fmt.Sprintf(`{"error":{"code":%q,"message":"private-fixture"}}`, code)
		result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: raw}}, IsError: true}
		if out, err := convertSelectedResult(result, tool.NameGetIssue, validate); !errors.Is(err, want) || len(out) != 0 || strings.Contains(err.Error(), "private-fixture") {
			t.Fatalf("错误分类 %s: %v", code, err)
		}
	}
}
