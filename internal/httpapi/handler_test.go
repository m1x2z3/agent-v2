package httpapi

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const wantContentType = "application/json"

// errorPayload 用于断言错误响应的稳定结构。
type errorPayload struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// serve 直接调用 Handler，不监听真实端口、不访问网络。
func doRequest(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()

	handler, err := NewHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v, want nil", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func requireContentType(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()

	if got := rec.Header().Get("Content-Type"); got != wantContentType {
		t.Fatalf("Content-Type = %q, want %q", got, wantContentType)
	}
}

func requireErrorCode(t *testing.T, rec *httptest.ResponseRecorder, wantCode string) {
	t.Helper()

	var payload errorPayload
	decode(t, rec, &payload)

	if payload.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q", payload.Error.Code, wantCode)
	}
	if payload.Error.Message == "" {
		t.Fatal("error message is empty, want a readable message")
	}
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, target any) {
	t.Helper()

	if err := json.Unmarshal(rec.Body.Bytes(), target); err != nil {
		t.Fatalf("response body is not valid JSON: %v (body = %q)", err, rec.Body.String())
	}
}

func TestGetHealthReturnsOK(t *testing.T) {
	rec := doRequest(t, http.MethodGet, healthPath)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	requireContentType(t, rec)

	var payload struct {
		Status string `json:"status"`
	}
	decode(t, rec, &payload)

	if payload.Status != "ok" {
		t.Fatalf(`status = %q, want "ok"`, payload.Status)
	}
}

func TestHealthRejectsOtherMethods(t *testing.T) {
	methods := []string{
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
		http.MethodHead,
		http.MethodOptions,
	}

	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			rec := doRequest(t, method, healthPath)

			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
			}
			requireContentType(t, rec)

			if got := rec.Header().Get("Allow"); got != http.MethodGet {
				t.Fatalf("Allow = %q, want %q", got, http.MethodGet)
			}
			requireErrorCode(t, rec, codeMethodNotAllowed)
		})
	}
}

func TestUnknownRoutesReturnNotFound(t *testing.T) {
	paths := []struct {
		name string
		path string
	}{
		{name: "root", path: "/"},
		{name: "unknown", path: "/unknown"},
		{name: "healthz", path: "/healthz"},
		// 尾斜杠路径是另一个路径，不能命中 /health。
		{name: "health trailing slash", path: "/health/"},
		{name: "health nested", path: "/health/nested"},
	}

	for _, tt := range paths {
		t.Run(tt.name, func(t *testing.T) {
			rec := doRequest(t, http.MethodGet, tt.path)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
			}
			requireContentType(t, rec)
			requireErrorCode(t, rec, codeNotFound)
		})
	}
}

func TestAllResponsesAreJSONObjects(t *testing.T) {
	requests := []struct {
		method string
		path   string
	}{
		{http.MethodGet, healthPath},
		{http.MethodPost, healthPath},
		{http.MethodGet, "/unknown"},
		{http.MethodGet, "/health/"},
	}

	for _, req := range requests {
		t.Run(req.method+" "+req.path, func(t *testing.T) {
			rec := doRequest(t, req.method, req.path)
			requireContentType(t, rec)

			var payload map[string]any
			decode(t, rec, &payload)

			if len(payload) == 0 {
				t.Fatalf("response body = %q, want a non-empty JSON object", rec.Body.String())
			}
		})
	}
}

// dialRequest 建立一条真实 TCP 连接并发送原始请求文本。
func dialRequest(t *testing.T, server *httptest.Server, request string) (net.Conn, *bufio.Reader) {
	t.Helper()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write: %v", err)
	}
	return conn, bufio.NewReader(conn)
}

func TestEarlyResponsesDoNotWaitForUnreadBody(t *testing.T) {
	// 这些路由不读 body，但客户端声明了 body 却只发了一部分。net/http 默认会
	// 尝试 drain 剩余 body 再复用连接；没有读超时就会把响应一直卡住。
	handler, err := NewHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v, want nil", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	cases := []struct {
		name       string
		request    string
		wantStatus int
	}{
		{
			name:       "health",
			request:    "GET /health HTTP/1.1\r\nHost: test\r\nContent-Length: 100\r\n\r\nab",
			wantStatus: http.StatusOK,
		},
		{
			name:       "unknown route",
			request:    "GET /nope HTTP/1.1\r\nHost: test\r\nContent-Length: 100\r\n\r\nab",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "agent wrong method",
			request:    "GET /agent HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\nab",
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "agent wrong content type",
			request:    "POST /agent HTTP/1.1\r\nHost: test\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\nab",
			wantStatus: http.StatusUnsupportedMediaType,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, reader := dialRequest(t, server, tc.request)
			t.Cleanup(func() { _ = conn.Close() })

			if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatalf("set read deadline: %v", err)
			}

			start := time.Now()
			response, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			defer func() { _ = response.Body.Close() }()

			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("elapsed = %v, want the response without waiting for the body", elapsed)
			}
			if response.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, tc.wantStatus)
			}
			if !response.Close {
				t.Fatal("connection = keep-alive, want close when the body was not consumed")
			}
		})
	}
}

func TestHealthKeepsConnectionAliveWithoutBody(t *testing.T) {
	// 没有 body 的正常请求不应被关闭连接，keep-alive 必须保持。
	handler, err := NewHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v, want nil", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	conn, reader := dialRequest(t, server, "GET /health HTTP/1.1\r\nHost: test\r\n\r\n")
	t.Cleanup(func() { _ = conn.Close() })

	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}

	first, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("first response: %v", err)
	}
	// 必须先读完 body，否则残留字节会被当成第二个响应解析。
	if _, err := io.ReadAll(first.Body); err != nil {
		t.Fatalf("read first body: %v", err)
	}
	_ = first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, want 200", first.StatusCode)
	}
	if first.Close {
		t.Fatal("first response closed the connection, want keep-alive")
	}

	// 同一条连接上再发一次，证明连接仍被复用。
	if _, err := conn.Write([]byte("GET /health HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatalf("second write: %v", err)
	}
	second, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("second response: %v", err)
	}
	if _, err := io.ReadAll(second.Body); err != nil {
		t.Fatalf("read second body: %v", err)
	}
	_ = second.Body.Close()
	if second.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", second.StatusCode)
	}
}
