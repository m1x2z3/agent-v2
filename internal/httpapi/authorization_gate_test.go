package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRestrictedHandlerBusinessRoutes(t *testing.T) {
	logger, logs := capturedLogger()
	handler := NewRestrictedHandler(logger)
	paths := []string{
		"/agent", "/conversations", "/conversations/private-id",
		"/conversations/private-id/messages", "/conversations/private-id/runs",
		"/runs/private-id", "/%61gent", "/conversations/private-id?tenant_id=foreign",
		reconcileTestPath,
		"/approvals", approvalTestPath, approvalTestPath + "/approve", approvalTestPath + "/reject",
	}
	methods := []string{
		http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodHead, http.MethodOptions,
	}
	seen := make(map[string]bool)
	for _, path := range paths {
		for _, method := range methods {
			t.Run(method+" "+path, func(t *testing.T) {
				req := httptest.NewRequest(method, path, nil)
				body := &gateUnreadBody{}
				req.Body, req.ContentLength = body, 100
				req.Header.Set("Content-Type", "text/plain")
				req.Header.Set("Authorization", "Bearer private-token")
				req.Header.Set("Idempotency-Key", "private-key")
				req.Header.Set("X-Tenant-ID", "private-tenant")
				req.Header.Set(requestIDHeader, "private-request-id")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status=%d, want 503", rec.Code)
				}
				requireErrorCode(t, rec, codeAuthorizationNotReady)
				requireContentType(t, rec)
				if rec.Header().Get("Cache-Control") != "no-store" ||
					rec.Header().Get("Connection") != "close" || rec.Header().Get("Allow") != "" {
					t.Fatal("gate must reject before method validation and close unread bodies")
				}
				var payload errorResponse
				decode(t, rec, &payload)
				if payload.RequestID == "" || payload.RequestID != rec.Header().Get(requestIDHeader) ||
					seen[payload.RequestID] || payload.RunID != "" {
					t.Fatal("gate request ID must be fresh and no Run may be created")
				}
				seen[payload.RequestID] = true
				if body.reads != 0 {
					t.Fatal("gate consumed request body")
				}
				for _, marker := range []string{"private-", "foreign"} {
					if strings.Contains(rec.Body.String(), marker) {
						t.Fatal("gate response leaked request data")
					}
				}
			})
		}
	}
	lines := logLines(t, logs)
	if len(lines) != len(paths)*len(methods) || strings.Contains(logs.String(), "private-") ||
		strings.Contains(logs.String(), "foreign") {
		t.Fatal("gate must emit one safe log per rejected request")
	}
	for _, line := range lines {
		id, _ := line["request_id"].(string)
		if line["msg"] != "business authorization" || line["status"] != float64(503) ||
			line["code"] != codeAuthorizationNotReady || !seen[id] {
			t.Fatal("gate log does not match the rejection")
		}
	}
}

// gateUnreadBody 让“不读取 body”成为可断言的行为，而不是只靠返回码推断。
type gateUnreadBody struct{ reads int }

func (b *gateUnreadBody) Read([]byte) (int, error) {
	b.reads++
	return 0, io.EOF
}
func (*gateUnreadBody) Close() error { return nil }

func TestRestrictedHandlerHealthAndUnknownPaths(t *testing.T) {
	handler := NewRestrictedHandler(nil)
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodGet, "/health", 200, ""},
		{http.MethodPost, "/health", 405, codeMethodNotAllowed},
		{http.MethodHead, "/health", 405, codeMethodNotAllowed},
		{http.MethodGet, "/", 404, codeNotFound},
		{http.MethodGet, "/health/", 404, codeNotFound},
		{http.MethodGet, "/agent/", 404, codeNotFound},
		{http.MethodGet, "/agent/extra", 404, codeNotFound},
		{http.MethodGet, "/conversations/", 404, codeNotFound},
		{http.MethodGet, "/conversations//messages", 404, codeNotFound},
		{http.MethodGet, "/conversations/a/unknown", 404, codeNotFound},
		{http.MethodGet, "/conversations/a/messages/", 404, codeNotFound},
		{http.MethodGet, "/conversations/%00", 404, codeNotFound},
		{http.MethodGet, "/conversations/%FF", 404, codeNotFound},
		{http.MethodGet, "/runs", 404, codeNotFound},
		{http.MethodGet, "/runs/", 404, codeNotFound},
		{http.MethodGet, "/runs/a/extra", 404, codeNotFound},
		{http.MethodGet, "/runs/%00", 404, codeNotFound},
		{http.MethodPost, "/auth/login", 404, codeNotFound},
		{http.MethodGet, "/auth/me", 404, codeNotFound},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.status {
				t.Fatalf("status=%d, want %d", rec.Code, tc.status)
			}
			requireContentType(t, rec)
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("restricted response lacks no-store")
			}
			if tc.code != "" {
				requireErrorCode(t, rec, tc.code)
			} else {
				var payload healthResponse
				decode(t, rec, &payload)
				if payload.Status != "ok" {
					t.Fatal("health response changed")
				}
			}
			if tc.status == 405 && rec.Header().Get("Allow") != http.MethodGet {
				t.Fatal("health must preserve Allow: GET")
			}
		})
	}
}

func TestRestrictedHandlerMakesNoBusinessCalls(t *testing.T) {
	fake := newFakeConversationStore()
	handler, model := newExecutingRunHandler(t, fake)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/agent", `{"question":"private-question"}`},
		{http.MethodPost, "/conversations", `{"title":"private-title"}`},
		{http.MethodPost, "/conversations/conv/messages", `{"content":"private-content"}`},
		{http.MethodPost, "/conversations/conv/runs", `{"question":"private-question"}`},
		{http.MethodGet, "/conversations/conv", ""},
		{http.MethodGet, "/conversations/conv/messages", ""},
		{http.MethodGet, "/conversations/conv/runs", ""},
		{http.MethodGet, "/runs/run", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "private-idempotency")
		rec := httptest.NewRecorder()
		// 即便人为注入可工作的业务依赖，生产门禁处理方法也不能调用它们。
		handler.serveRestrictedHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("gate status=%d, want 503", rec.Code)
		}
	}
	created, appended := fake.counts()
	if created != 0 || appended != 0 || fake.startCount() != 0 ||
		fake.finishCount() != 0 || fake.failCount() != 0 || len(fake.queries()) != 0 ||
		fake.getResultCount() != 0 || model.callCount() != 0 {
		t.Fatal("gate reached a business dependency")
	}
	// 正向控制证明 Fake 确实能计数，原业务组件没有被改成一律拒绝来通过门禁测试。
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/conversations", `{"title":"private-title"}`, 201},
		{"/agent", `{"question":"private-question"}`, 200},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.serveWithIdentity(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("component control status=%d, want %d", rec.Code, tc.status)
		}
	}
	if created, _ := fake.counts(); created != 1 || model.callCount() != 3 {
		t.Fatal("component control did not exercise counting dependencies")
	}
}

func TestRestrictedHandlerRequestIDFailure(t *testing.T) {
	logger, logs := capturedLogger()
	h := &Handler{
		logger: logger,
		newRequestID: func() (string, error) {
			return "", errors.New("private-random-source")
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/agent", strings.NewReader("private-body"))
	rec := httptest.NewRecorder()
	h.serveRestrictedHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Connection") != "close" {
		t.Fatal("request ID failure must fail closed without consuming body")
	}
	requireErrorCode(t, rec, codeInternalError)
	lines := logLines(t, logs)
	if len(lines) != 1 || lines[0]["status"] != float64(500) ||
		lines[0]["code"] != codeInternalError || strings.Contains(logs.String()+rec.Body.String(), "private-") {
		t.Fatal("request ID failure log is incorrect or leaks internal details")
	}
}

func TestRestrictedHandlerConcurrentRequests(t *testing.T) {
	handler := NewRestrictedHandler(discardLogger())
	results := make(chan *httptest.ResponseRecorder, 32)
	for i := 0; i < cap(results); i++ {
		go func() {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/id", nil))
			results <- rec
		}()
	}
	seen := make(map[string]bool)
	for i := 0; i < cap(results); i++ {
		rec := <-results
		id := rec.Header().Get(requestIDHeader)
		if rec.Code != http.StatusServiceUnavailable || id == "" || seen[id] {
			t.Fatal("concurrent gate requests shared state or failed")
		}
		seen[id] = true
	}
}

func TestRestrictedHandlerEarlyResponsesOverTCP(t *testing.T) {
	server := httptest.NewServer(NewRestrictedHandler(discardLogger()))
	t.Cleanup(server.Close)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPost, "/agent", 503},
		{http.MethodPost, "/conversations", 503},
		{http.MethodGet, "/conversations/id", 503},
		{http.MethodPost, "/conversations/id/messages", 503},
		{http.MethodPost, "/conversations/id/runs", 503},
		{http.MethodGet, "/runs/id", 503},
		{http.MethodGet, "/health", 200},
		{http.MethodPost, "/health", 405},
		{http.MethodPost, "/auth/login", 404},
	} {
		for _, framing := range []string{"length", "chunked"} {
			t.Run(tc.method+" "+tc.path+"/"+framing, func(t *testing.T) {
				conn, reader := dialQueryTCP(t, server)
				body := "Content-Length: 100\r\n\r\nab"
				if framing == "chunked" {
					body = "Transfer-Encoding: chunked\r\n\r\n2\r\nab\r\n"
				}
				// 永远不发送剩余 body；若门禁忘记关闭连接，读取会触发探针 deadline。
				if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: test\r\n%s", tc.method, tc.path, body); err != nil {
					t.Fatal("write partial request failed")
				}
				response, _ := readQueryTCP(t, reader, tc.method)
				if response.StatusCode != tc.status || !response.Close {
					t.Fatal("early response waited for unread body or left the connection reusable")
				}
			})
		}
	}
	t.Run("keep alive without body", func(t *testing.T) {
		conn, reader := dialQueryTCP(t, server)
		for _, path := range []string{"/agent", "/health"} {
			if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: test\r\n\r\n", path); err != nil {
				t.Fatal("write keep-alive request failed")
			}
			response, _ := readQueryTCP(t, reader, http.MethodGet)
			want := http.StatusServiceUnavailable
			if path == "/health" {
				want = http.StatusOK
			}
			if response.StatusCode != want || response.Close {
				t.Fatal("body-free requests must remain reusable")
			}
		}
	})
}
