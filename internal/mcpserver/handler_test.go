package mcpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/store"
)

type staticAuthTransport struct{ token string }

func (t staticAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if t.token != "" {
		clone.Header.Set("Authorization", "Bearer "+t.token)
	}
	return http.DefaultTransport.RoundTrip(clone)
}

func TestMCPHandlerStreamableFlow(t *testing.T) {
	manager := testMCPManager(t)
	identity := testIdentity(t, fakeIdentityStore{})
	handler, err := NewHandler(identity, testExecutor(t, store.RoleDeveloper, validTestIssue(), true))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	token := mustSign(t, manager)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: staticAuthTransport{token: token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "get_issue" {
		t.Fatalf("tools = %+v", tools.Tools)
	}
	for _, args := range []map[string]any{
		{"title": "private-marker", "description": "body", "kind": "bug"},
		{"approved": true, "title": "private-marker"},
	} {
		got, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "create_issue", Arguments: args})
		var rpcErr *jsonrpc.Error
		if got != nil || !errors.As(err, &rpcErr) || rpcErr.Code != -32602 || strings.Contains(err.Error(), "private-marker") {
			t.Fatal("write tool must be rejected as unknown without echoing arguments")
		}
	}
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_issue", Arguments: map[string]any{"issue_id": "ISSUE-001"},
	})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("call = %+v, %v", result, err)
	}
	if !strings.Contains(result.Content[0].(*mcp.TextContent).Text, `"found":true`) {
		t.Fatalf("call output = %s", result.Content[0].(*mcp.TextContent).Text)
	}
	invalid, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_issue", Arguments: map[string]any{"issue_id": "ISSUE-001", "extra": true},
	})
	if err != nil || !invalid.IsError || !strings.Contains(invalid.Content[0].(*mcp.TextContent).Text, "INVALID_ARGUMENTS") {
		t.Fatalf("invalid call = %+v, %v", invalid, err)
	}
}

func TestMCPHandlerRejectsMissingAuthAndUnknownPaths(t *testing.T) {
	handler, err := NewHandler(testIdentity(t, fakeIdentityStore{}), testExecutor(t, store.RoleDeveloper, validTestIssue(), true))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	if _, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", DisableStandaloneSSE: true,
	}, nil); err == nil {
		t.Fatal("unauthenticated MCP connection succeeded")
	}
	for _, path := range []string{"/", "/mcp/", "/other"} {
		resp, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestMCPHandlerRequestLimits(t *testing.T) {
	manager := testMCPManager(t)
	handler, err := NewHandler(testIdentity(t, fakeIdentityStore{}), testExecutor(t, store.RoleDeveloper, validTestIssue(), true))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	token := mustSign(t, manager)

	body := strings.NewReader(strings.Repeat("x", maxMCPRequestBodyBytes+1))
	req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("oversized body status = %d, want 413: %s", resp.StatusCode, data)
	}

	// 无认证时不读取协议，也不会把超大 body 当作有效 MCP 请求。
	req, _ = http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-auth status = %d, want 401", resp.StatusCode)
	}
}

func TestNewHandlerRejectsMissingDependencies(t *testing.T) {
	if _, err := NewHandler(nil, nil); err == nil {
		t.Fatal("nil dependencies accepted")
	}
	identity := testIdentity(t, fakeIdentityStore{})
	if _, err := NewHandler(identity, nil); err == nil {
		t.Fatal("nil executor accepted")
	}
	if _, err := NewHandler(nil, testExecutor(t, store.RoleDeveloper, validTestIssue(), true)); err == nil {
		t.Fatal("nil identity accepted")
	}
}

type deadlineWriter struct {
	httptest.ResponseRecorder
	readDeadline  time.Time
	writeDeadline time.Time
}

func (w *deadlineWriter) SetReadDeadline(deadline time.Time) error {
	w.readDeadline = deadline
	return nil
}

func (w *deadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.writeDeadline = deadline
	return nil
}

func TestTimeoutMiddlewareSetsSocketAndContextDeadlines(t *testing.T) {
	writer := &deadlineWriter{}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deadline, ok := r.Context().Deadline(); !ok || !deadline.Equal(writer.writeDeadline) {
			t.Error("request context lacks deadline")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	withLifecycle(next, time.Second, time.Minute).ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if writer.readDeadline.IsZero() || writer.writeDeadline.Sub(writer.readDeadline) < 58*time.Second {
		t.Fatalf("socket deadlines = read %v write %v", writer.readDeadline, writer.writeDeadline)
	}
	if writer.Code != http.StatusNoContent {
		t.Fatalf("status = %d", writer.Code)
	}
}
