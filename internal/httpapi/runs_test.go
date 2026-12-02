package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
)

func newRunTestHandler(t *testing.T, fake *fakeConversationStore) *Handler {
	t.Helper()

	handler, err := NewHandler(nil, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v, want nil", err)
	}
	return handler
}

// postRun 发送创建 Run 请求；key 为空时不设置幂等键头。
func postRun(t *testing.T, handler *Handler, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set(idempotencyKeyHeader, key)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeRunResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()

	var payload map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return payload
}

func TestCreateRunSuccess(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"  分析构建失败  "}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	if payload["created"] != true {
		t.Fatalf("created = %v, want true", payload["created"])
	}
	if payload["status"] != "running" || payload["conversation_id"] != "conv_1" {
		t.Fatalf("payload = %+v", payload)
	}
	if !strings.HasPrefix(payload["run_id"].(string), "run_") || !strings.HasPrefix(payload["user_message_id"].(string), "msg_") {
		t.Fatalf("run/message id prefixes missing: %+v", payload)
	}
	if payload["request_id"] != payload["original_request_id"] {
		t.Fatalf("request_id=%v original=%v, want equal on first create", payload["request_id"], payload["original_request_id"])
	}
	if rec.Header().Get(requestIDHeader) != payload["request_id"] {
		t.Fatalf("X-Request-ID mismatch: header=%q body=%v", rec.Header().Get(requestIDHeader), payload["request_id"])
	}
	if payload["model"] != "deepseek-chat" {
		t.Fatalf("model = %v, want config model", payload["model"])
	}

	params, ok := fake.lastStarted()
	if !ok {
		t.Fatal("StartRun was not called")
	}
	if params.TenantID != localTenantID || params.ConversationID != "conv_1" ||
		params.IdempotencyKey != "run-key-1" || params.Question != "分析构建失败" ||
		params.Model != "deepseek-chat" {
		t.Fatalf("params = %+v", params)
	}
}

func TestCreateRunReplaysExistingRun(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:             "run_original",
		ConversationID: "conv_1",
		UserMessageID:  "msg_original",
		RequestID:      "req_original",
		Status:         store.RunStatusRunning,
		Model:          "original-model",
		CreatedAt:      conversationTestTime,
	}
	fake.startReplay = &original
	handler := newRunTestHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"分析构建失败"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	if payload["created"] != false {
		t.Fatalf("created = %v, want false", payload["created"])
	}
	if payload["run_id"] != "run_original" || payload["user_message_id"] != "msg_original" ||
		payload["original_request_id"] != "req_original" || payload["model"] != "original-model" {
		t.Fatalf("payload = %+v, want original values", payload)
	}
	if payload["request_id"] == payload["original_request_id"] {
		t.Fatal("request_id must be the current attempt, not the original")
	}
}

func TestCreateRunRejectsInvalidIdempotencyKey(t *testing.T) {
	cases := map[string]string{
		"missing":   "",
		"blank":     "   ",
		"too long":  strings.Repeat("a", 129),
		"inner gap": "run key",
		"tab":       "run\tkey",
		"nul":       "run\x00key",
		"non ascii": "run-key-中文",
	}

	for name, key := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeConversationStore()
			handler := newRunTestHandler(t, fake)

			// 空 key 表示不发送请求头；显式发送空白值也走同一路径。
			rec := postRun(t, handler, "/conversations/conv_1/runs", key, `{"question":"x"}`)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if fake.startCount() != 0 {
				t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
			}
		})
	}
}

func TestCreateRunAcceptsBoundaryKeys(t *testing.T) {
	for name, key := range map[string]string{
		"single byte": "a",
		"128 bytes":   strings.Repeat("~", 128),
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeConversationStore()
			handler := newRunTestHandler(t, fake)

			rec := postRun(t, handler, "/conversations/conv_1/runs", key, `{"question":"x"}`)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201", rec.Code)
			}
		})
	}
}

func TestCreateRunRejectsInvalidQuestion(t *testing.T) {
	cases := map[string]struct {
		body     string
		wantCode int
	}{
		"empty body":       {"", http.StatusBadRequest},
		"missing question": {`{}`, http.StatusBadRequest},
		"null question":    {`{"question":null}`, http.StatusBadRequest},
		"number question":  {`{"question":1}`, http.StatusBadRequest},
		"array question":   {`{"question":["x"]}`, http.StatusBadRequest},
		"blank question":   {`{"question":"   "}`, http.StatusBadRequest},
		"nul question":     {`{"question":"a\u0000b"}`, http.StatusBadRequest},
		"unknown field":    {`{"question":"x","model":"m"}`, http.StatusBadRequest},
		"duplicate key":    {`{"question":"a","question":"b"}`, http.StatusBadRequest},
		"case variant":     {`{"Question":"x"}`, http.StatusBadRequest},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeConversationStore()
			handler := newRunTestHandler(t, fake)

			rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if fake.startCount() != 0 {
				t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
			}
		})
	}
}

func TestCreateRunQuestionBoundaries(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	ok := strings.Repeat("问", 4000)
	if rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"`+ok+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("4000 runes: status = %d, want 201", rec.Code)
	}

	tooLong := strings.Repeat("问", 4001)
	if rec := postRun(t, handler, "/conversations/conv_1/runs", "k2", `{"question":"`+tooLong+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("4001 runes: status = %d, want 400", rec.Code)
	}

	big := `{"question":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`
	if rec := postRun(t, handler, "/conversations/conv_1/runs", "k3", big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status = %d, want 413", rec.Code)
	}
}

func TestCreateRunStoreErrorsAreMapped(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"invalid input", store.ErrInvalidInput, http.StatusBadRequest, codeInvalidRequest},
		{"not found", store.ErrConversationNotFound, http.StatusNotFound, codeConversationNotFound},
		{"conflict", store.ErrIdempotencyConflict, http.StatusConflict, codeIdempotencyConflict},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, codeRequestTimeout},
		{"other", errors.New("boom"), http.StatusInternalServerError, codeInternalError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeConversationStore()
			fake.startErr = tc.err
			handler := newRunTestHandler(t, fake)

			rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"x"}`)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}

			payload := decodeRunResponse(t, rec)
			errBody, ok := payload["error"].(map[string]any)
			if !ok {
				t.Fatalf("payload = %+v, want an error object", payload)
			}
			if errBody["code"] != tc.wantCode {
				t.Fatalf("code = %v, want %q", errBody["code"], tc.wantCode)
			}
		})
	}
}

func TestCreateRunCancelWritesNoResponse(t *testing.T) {
	fake := newFakeConversationStore()
	fake.startErr = context.Canceled
	handler := newRunTestHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"x"}`)
	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
	if rec.Header().Get(requestIDHeader) == "" {
		t.Fatal("X-Request-ID should still be set")
	}
}

func TestCreateRunIDGenerationFailures(t *testing.T) {
	t.Run("request id", func(t *testing.T) {
		fake := newFakeConversationStore()
		handler := newRunTestHandler(t, fake)
		handler.newRequestID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"x"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if fake.startCount() != 0 {
			t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
		}
	})

	t.Run("run id", func(t *testing.T) {
		fake := newFakeConversationStore()
		handler := newRunTestHandler(t, fake)
		handler.newRunID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"x"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if fake.startCount() != 0 {
			t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
		}
	})

	t.Run("message id", func(t *testing.T) {
		fake := newFakeConversationStore()
		handler := newRunTestHandler(t, fake)
		handler.newMessageID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"x"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if fake.startCount() != 0 {
			t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
		}
	})
}

func TestRunRouteMatching(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	// 非法路径全部 404，且不调用 Store。
	invalid := []string{
		"/conversations//runs",
		"/conversations/conv_1/runs/",
		"/conversations/conv_1/runs/extra",
		"/conversations/conv_1",
		"/conversations/conv_1/runs2",
		"/conversations/%00/runs",
		"/conversations/%FF/runs",
	}
	for _, path := range invalid {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"question":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(idempotencyKeyHeader, "k1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, rec.Code)
		}
	}

	// 错误 Content-Type：415。
	reqCt := httptest.NewRequest(http.MethodPost, "/conversations/conv_1/runs", strings.NewReader(`{"question":"x"}`))
	reqCt.Header.Set("Content-Type", "text/plain")
	reqCt.Header.Set(idempotencyKeyHeader, "k1")
	recCt := httptest.NewRecorder()
	handler.ServeHTTP(recCt, reqCt)
	if recCt.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content type: status = %d, want 415", recCt.Code)
	}

	// 资源路径上的错误方法：405 + Allow。
	req := httptest.NewRequest(http.MethodGet, "/conversations/conv_1/runs", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", rec.Header().Get("Allow"))
	}

	if fake.startCount() != 0 {
		t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
	}
}

func TestCreateRunUsesPersistenceDeadline(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	postRun(t, handler, "/conversations/conv_1/runs", "k1", `{"question":"x"}`)

	ctx := fake.lastStartContext()
	if ctx == nil {
		t.Fatal("StartRun did not receive a context")
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("StartRun context has no deadline")
	}
	if time.Until(deadline) > time.Minute {
		t.Fatalf("deadline = %v, want the persistence timeout", deadline)
	}
}

func TestCreateRunLogsOriginalRunID(t *testing.T) {
	logger, buffer := capturedLogger()
	fake := newFakeConversationStore()
	handler, err := NewHandler(nil, fake, logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	rec := postRun(t, handler, "/conversations/conv_1/runs", "secret-key-1", `{"question":"机密问题"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	lines := logLines(t, buffer)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if lines[0]["msg"] != "run request" {
		t.Fatalf("msg = %v, want run request", lines[0]["msg"])
	}
	payload := decodeRunResponse(t, rec)
	if lines[0]["run_id"] != payload["run_id"] {
		t.Fatalf("logged run_id = %v, want %v", lines[0]["run_id"], payload["run_id"])
	}
	rendered := buffer.String()
	for _, forbidden := range []string{"secret-key-1", "机密问题"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("log leaks %q: %s", forbidden, rendered)
		}
	}
}

func TestAgentDoesNotCreateRuns(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(`{"question":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	// 无模型时 503，但无论如何都不应创建 Run。
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if fake.startCount() != 0 {
		t.Fatalf("StartRun calls = %d, want 0", fake.startCount())
	}
}

func TestNewHandlerRejectsInvalidRunModel(t *testing.T) {
	for name, model := range map[string]string{
		"blank":        "   ",
		"nul":          "deepseek\x00",
		"invalid utf8": "deepseek\xff",
	} {
		t.Run(name, func(t *testing.T) {
			config := handlerTestConfig(time.Minute)
			config.RunModel = model
			if _, err := NewHandler(nil, newFakeConversationStore(), discardLogger(), config); err == nil {
				t.Fatalf("NewHandler(RunModel=%q) error = nil, want an error", model)
			}
		})
	}
}

// TestRunEarlyResponsesDoNotWaitForUnreadBody 用真实 TCP 验证 runs 路由的
// 提前响应不会被未消费 body 的自动 drain 卡住。
func TestRunEarlyResponsesDoNotWaitForUnreadBody(t *testing.T) {
	handler := newRunTestHandler(t, newFakeConversationStore())
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	conn, reader := dialRequest(t, server, "POST /conversations/conv_1/runs HTTP/1.1\r\nHost: test\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\nab")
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
		t.Fatalf("elapsed = %v, want prompt response", elapsed)
	}
	if response.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", response.StatusCode)
	}
}
