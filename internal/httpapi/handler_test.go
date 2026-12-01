package httpapi

import (
	"encoding/json"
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

	handler, err := NewHandler(nil, discardLogger(), time.Minute)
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
