package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/store"
)

func TestMCPProtocolErrorsDoNotEchoInputs(t *testing.T) {
	handler, err := NewHandler(testIdentity(t, fakeIdentityStore{}), testExecutor(t, store.RoleDeveloper, validTestIssue(), true))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(&logs, "", 0)
	server.Start()
	defer server.Close()
	token := mustSign(t, testMCPManager(t))
	const secret = "private-protocol-sentinel"
	for _, tc := range []struct {
		name, body, host, headerName string
		status                       int
		code                         int
	}{
		{"parameter-type", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":123,"arguments":{"issue_id":"` + secret + `"}}}`, "", "", 200, -32602},
		{"unknown-tool", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + secret + `","arguments":{}}}`, "", "", 200, -32602},
		{"initialize-type", `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":123,"version":"` + secret + `"},"capabilities":{}}}`, "", "", 200, 0},
		{"header-mismatch", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_issue","arguments":{"issue_id":"ISSUE-001"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, "", secret, 400, mcp.CodeHeaderMismatch},
		{"host-rejected", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`, secret + ".invalid", "", 403, 0},
		{"malformed-json", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_issue","arguments":"` + secret + `"} trailing}`, "", "", 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/mcp", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			setMCPHeaders(req, token, "2025-11-25")
			if tc.host != "" {
				req.Host = tc.host
			}
			if tc.headerName != "" {
				req.Header.Set("MCP-Protocol-Version", "2026-07-28")
				req.Header.Set("Mcp-Name", tc.headerName)
				req.Header.Set("Mcp-Method", "tools/call")
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || strings.Contains(string(data), secret) || !json.Valid(data) {
				t.Fatalf("unsafe or unexpected protocol error: status=%d body=%s", resp.StatusCode, data)
			}
			if tc.code != 0 {
				var envelope struct {
					ID    int `json:"id"`
					Error struct {
						Code int `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(data, &envelope); err != nil || envelope.Error.Code != tc.code || envelope.ID != 7 {
					t.Fatalf("protocol identity/code changed: %s", data)
				}
			}
			if tc.name == "initialize-type" && !strings.Contains(string(data), `"error"`) {
				t.Fatal("invalid initialization was accepted")
			}
		})
	}
	server.Close()
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), token) {
		t.Fatal("protocol diagnostics leaked input")
	}
}

func TestSafeProtocolResponsePreservesResultsAndBoundsErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantStatus int
	}{
		{"success", `{"jsonrpc":"2.0","id":8,"result":{"content":[{"type":"text","text":"approved-result"}]}}`, 200, 200},
		{"batch", `[{"jsonrpc":"2.0","id":8,"result":{}},{"jsonrpc":"2.0","id":9,"error":{"code":-32602,"message":"private-diagnostic","data":{"content":"private-diagnostic"}}}]`, 200, 200},
		{"invalid-success", "private-diagnostic", 200, 500},
		{"invalid-json", `{"jsonrpc":`, 200, 500},
		{"invalid-envelope", `{"jsonrpc":"2.0"}`, 200, 500},
		{"invalid-batch", `[{"jsonrpc":"2.0","id":1}]`, 200, 500},
		{"empty-batch", `[]`, 200, 500},
		{"http-error", "private-diagnostic", 403, 403},
		{"method", "private-diagnostic", 405, 405},
		{"notification", "", 202, 202},
		{"oversize", strings.Repeat("x", maxMCPResponseBodyBytes+1), 200, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			rec := httptest.NewRecorder()
			withSafeProtocolResponse(next).ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", nil))
			if rec.Code != tc.wantStatus || strings.Contains(rec.Body.String(), "private-diagnostic") {
				t.Fatalf("response=%d %s", rec.Code, rec.Body.String())
			}
			if tc.name == "success" && rec.Body.String() != tc.body {
				t.Fatal("successful tool result was rewritten")
			}
			if tc.status == 405 && rec.Header().Get("Allow") != "POST" {
				t.Fatal("method error lost Allow header")
			}
		})
	}
	// 多次 Write 也不能突破内存上限，超限后不重新积累正文。
	buffer := &protocolResponse{header: make(http.Header)}
	for range 3 {
		_, _ = buffer.Write(bytes.Repeat([]byte("x"), maxMCPResponseBodyBytes/2))
	}
	if !buffer.overflow || buffer.body.Len() != 0 {
		t.Fatal("response buffer retained oversized content")
	}
}

func TestSafeProtocolVersionNegotiation(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32022,"message":"private-version","data":{"requested":"private-version","supported":["private-version"]}}}`)
	safe, err := safeProtocolJSON(raw)
	if err != nil || bytes.Contains(safe, []byte("private-version")) {
		t.Fatalf("unsafe negotiation error: %s %v", safe, err)
	}
	var envelope struct {
		Error struct {
			Data mcp.UnsupportedProtocolVersionData `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(safe, &envelope); err != nil || len(envelope.Error.Data.Supported) != len(mcp.SupportedProtocolVersions()) {
		t.Fatal("negotiation lost supported versions")
	}
	// 真实 SDK 发现和调用仍由 TestMCPHandlerStreamableFlow 验证，不把静态 JSON 当协议验收。
}

func setMCPHeaders(req *http.Request, token, version string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", version)
}

func mcpToolRequest(t *testing.T, ctx context.Context, version, token, issueID string) *http.Request {
	t.Helper()
	params := map[string]any{"name": "get_issue", "arguments": map[string]string{"issue_id": issueID}}
	if version == "2026-07-28" {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    version,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw)).WithContext(ctx)
	setMCPHeaders(req, token, version)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "get_issue")
	return req
}
