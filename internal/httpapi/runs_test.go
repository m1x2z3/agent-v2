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

	"agent-v2/internal/agent"
	"agent-v2/internal/store"
)

// newRunTestHandler 构造没有 Agent 的 handler，用于校验类用例。
func newRunTestHandler(t *testing.T, fake *fakeConversationStore) *Handler {
	t.Helper()

	handler, err := newComponentHandler(nil, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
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
	handler.serveWithIdentity(rec, req)
	return rec
}

// decodeRunResponse 解码响应体。
func decodeRunResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()

	var payload map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return payload
}

func checkWorkflowFailedRun(t *testing.T, fake *fakeConversationStore, first map[string]any, replay func() *httptest.ResponseRecorder) {
	t.Helper()
	started, ok := fake.lastStarted()
	failed, saved := fake.lastFail()
	if !ok || !saved || failed.Status != store.RunStatusFailed || failed.RunID != started.RunID ||
		failed.ErrorCode != codeAgentFailed || failed.ErrorStage != "tool" || failed.ErrorOp != "execute" ||
		first["run_id"] != started.RunID || first["request_id"] != started.RequestID {
		t.Fatal("工具失败没有保存正确终态")
	}
	// 从首次错误构造重放数据，避免用无关的固定响应掩盖错误分类变化。
	fake.startReplay = &store.Run{
		ID: started.RunID, ConversationID: started.ConversationID, RequestID: started.RequestID,
		Status: failed.Status, ErrorCode: failed.ErrorCode, ErrorStage: failed.ErrorStage, ErrorOp: failed.ErrorOp,
	}
	fake.getResult = store.RunResult{Run: *fake.startReplay}
	rec := replay()
	got := decodeRunResponse(t, rec)
	if rec.Code != 200 || got["created"] != false || got["run_id"] != started.RunID || got["status"] != "failed" ||
		got["original_request_id"] != started.RequestID || got["error_code"] != codeAgentFailed ||
		got["error_stage"] != "tool" || got["error_op"] != "execute" ||
		fake.startCount() != 2 || fake.failCount() != 1 || fake.finishCount() != 0 {
		t.Fatal("失败重放改变了原终态或重复完成 Run")
	}
}

func TestCreateRunExecutesAndPersists(t *testing.T) {
	fake := newFakeConversationStore()
	handler, model := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"  分析构建失败  "}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	if payload["created"] != true || payload["status"] != "succeeded" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload["answer"] != "最终答案" || payload["analysis_summary"] != "任务摘要" {
		t.Fatalf("answer/summary = %v/%v", payload["answer"], payload["analysis_summary"])
	}
	if payload["tool_calls"] == nil {
		t.Fatal("tool_calls must be an array, not omitted")
	}
	if tools, ok := payload["tool_calls"].([]any); !ok || len(tools) != 0 {
		t.Fatalf("tool_calls = %v, want empty array", payload["tool_calls"])
	}
	if model.calls != 3 {
		t.Fatalf("model calls = %d, want 3", model.calls)
	}

	started, ok := fake.lastStarted()
	if !ok || started.TenantID != "local" || started.Question != "分析构建失败" {
		t.Fatalf("start params = %+v", started)
	}

	finishParams, ok := fake.lastFinish()
	if !ok {
		t.Fatal("FinishRun was not called")
	}
	if finishParams.TenantID != "local" || finishParams.RunID != started.RunID {
		t.Fatalf("finish params = %+v", finishParams)
	}
	if finishParams.Answer != "最终答案" || finishParams.AnalysisSummary != "任务摘要" {
		t.Fatalf("finish answer/summary = %q/%q", finishParams.Answer, finishParams.AnalysisSummary)
	}
	if finishParams.AssistantMessageID == "" || !strings.HasPrefix(finishParams.AssistantMessageID, "msg_") {
		t.Fatalf("assistant id = %q", finishParams.AssistantMessageID)
	}
	wantUsage := store.TokenUsage{PromptTokens: 30, CompletionTokens: 15, TotalTokens: 45}
	if finishParams.TokenUsage == nil || *finishParams.TokenUsage != wantUsage {
		t.Fatalf("token usage = %+v, want aggregated {30 15 45}", finishParams.TokenUsage)
	}
}

func TestCreateRunPersistsToolCalls(t *testing.T) {
	fake := newFakeConversationStore()
	handler, model := newExecutingRunHandler(t, fake,
		`{"summary":"任务摘要"}`,
		`{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
		`{"action":"answer"}`,
		`{"answer":"最终答案"}`,
	)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"现在几点"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}

	finishParams, ok := fake.lastFinish()
	if !ok {
		t.Fatal("FinishRun was not called")
	}
	if len(finishParams.ToolCalls) != 1 || finishParams.ToolCalls[0].ToolName != "get_current_time" {
		t.Fatalf("tool calls = %+v", finishParams.ToolCalls)
	}

	payload := decodeRunResponse(t, rec)
	tools, ok := payload["tool_calls"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("response tool_calls = %v", payload["tool_calls"])
	}
	if model.calls != 4 {
		t.Fatalf("model calls = %d, want 4", model.calls)
	}
}

func TestCreateRunReplaySucceeded(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:                 "run_original",
		ConversationID:     "conv_1",
		UserMessageID:      "msg_user",
		AssistantMessageID: "msg_answer",
		RequestID:          "req_original",
		Status:             store.RunStatusSucceeded,
		Model:              "original-model",
		AnalysisSummary:    "旧摘要",
		TokenUsage:         &store.TokenUsage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
		CreatedAt:          conversationTestTime,
		FinishedAt:         &conversationTestTime,
	}
	fake.startReplay = &original
	fake.getResult = store.RunResult{
		Run:    original,
		Answer: "旧答案",
		ToolCalls: []store.ToolCall{
			{ID: "tool_1", Sequence: 1, ToolName: "get_current_time", Arguments: []byte(`{}`), Output: []byte(`{}`)},
		},
	}

	handler, model := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"分析构建失败"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	if payload["created"] != false || payload["status"] != "succeeded" || payload["answer"] != "旧答案" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload["run_id"] != "run_original" || payload["original_request_id"] != "req_original" {
		t.Fatalf("ids = %+v", payload)
	}
	if payload["request_id"] == payload["original_request_id"] {
		t.Fatal("request_id must be the current attempt")
	}
	if tools, ok := payload["tool_calls"].([]any); !ok || len(tools) != 1 {
		t.Fatalf("tool_calls = %v", payload["tool_calls"])
	}
	if model.calls != 0 || fake.finishCount() != 0 || fake.failCount() != 0 {
		t.Fatalf("replay must not execute: model=%d finish=%d fail=%d", model.calls, fake.finishCount(), fake.failCount())
	}
}

func TestCreateRunReplayRunning(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:             "run_running",
		ConversationID: "conv_1",
		UserMessageID:  "msg_user",
		RequestID:      "req_original",
		Status:         store.RunStatusRunning,
		Model:          "deepseek-chat",
		CreatedAt:      conversationTestTime,
	}
	fake.startReplay = &original

	handler, model := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"分析构建失败"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	errBody, ok := payload["error"].(map[string]any)
	if !ok || errBody["code"] != codeRunInProgress {
		t.Fatalf("payload = %+v", payload)
	}
	if fake.getResultCount() != 0 || model.calls != 0 {
		t.Fatalf("running replay must not read result or call model: get=%d model=%d", fake.getResultCount(), model.calls)
	}
}

func TestCreateRunReplayFailed(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:             "run_failed",
		ConversationID: "conv_1",
		UserMessageID:  "msg_user",
		RequestID:      "req_original",
		Status:         store.RunStatusFailed,
		Model:          "deepseek-chat",
		ErrorCode:      "LLM_RATE_LIMITED",
		CreatedAt:      conversationTestTime,
		FinishedAt:     &conversationTestTime,
	}
	fake.startReplay = &original
	fake.getResult = store.RunResult{Run: original}

	handler, model := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"分析构建失败"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	if payload["status"] != "failed" || payload["error_code"] != "LLM_RATE_LIMITED" {
		t.Fatalf("payload = %+v", payload)
	}
	if answer, ok := payload["answer"]; ok && answer != "" {
		t.Fatalf("answer = %v, want omitted/empty", answer)
	}
	if model.calls != 0 {
		t.Fatalf("model calls = %d, want 0", model.calls)
	}
}

func TestCreateRunReplayPersistenceError(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:             "run_done",
		ConversationID: "conv_1",
		UserMessageID:  "msg_user",
		RequestID:      "req_original",
		Status:         store.RunStatusSucceeded,
		Model:          "deepseek-chat",
		CreatedAt:      conversationTestTime,
	}
	fake.startReplay = &original
	fake.getResultErr = errors.New("boom")

	handler, _ := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	payload := decodeRunResponse(t, rec)
	errBody, ok := payload["error"].(map[string]any)
	if !ok || errBody["code"] != codeRunPersistenceFailed {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestCreateRunWithoutModel(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if fake.startCount() != 0 || fake.getResultCount() != 0 {
		t.Fatalf("store calls = start:%d get:%d, want 0", fake.startCount(), fake.getResultCount())
	}
}

func TestCreateRunAgentFailure(t *testing.T) {
	fake := newFakeConversationStore()
	model, client := newFakeModel(t, `{"summary":"任务摘要"}`)
	model.withUsage = true
	model.statuses = []int{http.StatusOK, http.StatusInternalServerError}

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v", err)
	}
	handler, err := newComponentHandler(runner, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v", err)
	}

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}

	failParams, ok := fake.lastFail()
	if !ok || failParams.Status != store.RunStatusFailed || failParams.ErrorCode != codeAgentFailed {
		t.Fatalf("fail params = %+v", failParams)
	}
	if failParams.ErrorStage != string(agent.StageToolDecision) || failParams.ErrorOp != "model" {
		t.Fatalf("stage/op = %s/%s", failParams.ErrorStage, failParams.ErrorOp)
	}

	payload := decodeRunResponse(t, rec)
	errBody, ok := payload["error"].(map[string]any)
	if !ok || errBody["code"] != codeAgentFailed {
		t.Fatalf("payload = %+v", payload)
	}
	if payload["request_id"] == "" {
		t.Fatal("error response must carry request_id")
	}
}

func TestCreateRunRateLimited(t *testing.T) {
	fake := newFakeConversationStore()
	model, client := newFakeModel(t, `{"summary":"摘要"}`)
	model.withUsage = true
	model.statuses = []int{http.StatusOK, http.StatusTooManyRequests}

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v", err)
	}
	handler, err := newComponentHandler(runner, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v", err)
	}

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}

	failParams, ok := fake.lastFail()
	if !ok || failParams.Status != store.RunStatusFailed || failParams.ErrorCode != codeRateLimited {
		t.Fatalf("fail params = %+v", failParams)
	}
}

func TestCreateRunTimeout(t *testing.T) {
	fake := newFakeConversationStore()
	handler, model := newExecutingRunHandlerWithConfig(t, fake, handlerTestConfig(50*time.Millisecond))
	model.responder = func([]byte) (int, string) {
		time.Sleep(200 * time.Millisecond)
		return http.StatusOK, `{"summary":"摘要"}`
	}

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504; body = %s", rec.Code, rec.Body.String())
	}

	failParams, ok := fake.lastFail()
	if !ok || failParams.Status != store.RunStatusFailed || failParams.ErrorCode != codeRequestTimeout {
		t.Fatalf("fail params = %+v", failParams)
	}
}

func TestCreateRunCancelWritesNoResponse(t *testing.T) {
	fake := newFakeConversationStore()
	handler, model := newExecutingRunHandlerWithConfig(t, fake, handlerTestConfig(time.Minute))

	block := make(chan struct{})
	model.responder = func([]byte) (int, string) {
		<-block
		return http.StatusOK, `{"summary":"摘要"}`
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/conversations/conv_1/runs", strings.NewReader(`{"question":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(idempotencyKeyHeader, "run-key-1")
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		handler.serveWithIdentity(rec, req)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for model.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if model.callCount() == 0 {
		close(block)
		cancel()
		<-done
		t.Fatal("model was not called")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("handler did not return after cancel")
	}
	close(block)

	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}

	failParams, ok := fake.lastFail()
	if !ok || failParams.Status != store.RunStatusCanceled || failParams.ErrorCode != codeRequestCanceled {
		t.Fatalf("fail params = %+v", failParams)
	}
	if failParams.ErrorStage != string(agent.StageAnalysis) || failParams.ErrorOp != "model" {
		t.Fatalf("canceled stage/op = %q/%q, want analysis/model", failParams.ErrorStage, failParams.ErrorOp)
	}
	if failCtx := fake.lastFailContext(); failCtx == nil || failCtx.Err() != nil {
		t.Fatalf("fail context must be detached from the canceled request: %v", failCtx)
	}
}

func TestCreateRunFinishFailure(t *testing.T) {
	fake := newFakeConversationStore()
	fake.finishErr = errors.New("boom")
	handler, _ := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
	}

	payload := decodeRunResponse(t, rec)
	errBody, ok := payload["error"].(map[string]any)
	if !ok || errBody["code"] != codeRunPersistenceFailed {
		t.Fatalf("payload = %+v", payload)
	}
	if fail, ok := payload["answer"]; ok && fail != "" {
		t.Fatalf("answer = %v, want none", fail)
	}
	if fake.failCount() != 0 {
		t.Fatalf("FailRun calls = %d, want 0 (no automatic second completion)", fake.failCount())
	}
}

func TestCreateRunFailPersistenceFailure(t *testing.T) {
	fake := newFakeConversationStore()
	fake.failErr = errors.New("boom")
	handler, _ := newExecutingRunHandler(t, fake,
		`{"summary":"摘要"}`,
		`{"action":"answer"}`,
	)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	payload := decodeRunResponse(t, rec)
	errBody, ok := payload["error"].(map[string]any)
	if !ok || errBody["code"] != codeRunPersistenceFailed {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestCreateRunIDGenerationFailures(t *testing.T) {
	cases := map[string]func(*Handler){
		"run id":            func(h *Handler) { h.newRunID = func() (string, error) { return "", errors.New("boom") } },
		"user message id":   func(h *Handler) { h.newMessageID = func() (string, error) { return "", errors.New("boom") } },
		"assistant message": func(h *Handler) { h.newMessageID = func() (string, error) { return "", errors.New("boom") } },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeConversationStore()
			handler, model := newExecutingRunHandler(t, fake)
			mutate(handler)

			rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", rec.Code)
			}
			if fake.startCount() != 0 || model.calls != 0 {
				t.Fatalf("start=%d model=%d, want 0", fake.startCount(), model.calls)
			}
		})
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
		{"config activation unavailable", store.ErrConfigActivationNotFound, http.StatusServiceUnavailable, codeConfigActivationUnavailable},
		{"other", errors.New("boom"), http.StatusInternalServerError, codeInternalError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeConversationStore()
			fake.startErr = tc.err
			handler, model := newExecutingRunHandler(t, fake)

			rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if model.calls != 0 {
				t.Fatalf("model calls = %d, want 0", model.calls)
			}

			payload := decodeRunResponse(t, rec)
			errBody, ok := payload["error"].(map[string]any)
			if !ok || errBody["code"] != tc.wantCode {
				t.Fatalf("payload = %+v", payload)
			}
		})
	}
}

func TestCreateRunUsesAgentDeadline(t *testing.T) {
	fake := newFakeConversationStore()
	config := handlerTestConfig(2 * time.Second)
	handler, _ := newExecutingRunHandlerWithConfig(t, fake, config)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}

	ctx := fake.lastStartContext()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("StartRun context has no deadline")
	}
	if remaining := time.Until(deadline); remaining > 2*time.Second {
		t.Fatalf("deadline = %v, want the agent request timeout", remaining)
	}
}

func TestCreateRunLogsOriginalRunID(t *testing.T) {
	logger, buffer := capturedLogger()
	fake := newFakeConversationStore()
	model, client := newFakeModel(t,
		`{"summary":"摘要"}`, `{"action":"answer"}`, `{"answer":"最终答案"}`)
	model.withUsage = true
	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v", err)
	}
	handler, err := newComponentHandler(runner, fake, logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v", err)
	}

	rec := postRun(t, handler, "/conversations/conv_1/runs", "secret-key-1", `{"question":"机密问题"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	rendered := buffer.String()
	for _, forbidden := range []string{"secret-key-1", "机密问题"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("log leaks %q: %s", forbidden, rendered)
		}
	}

	lines := logLines(t, buffer)
	if len(lines) != 1 || lines[0]["msg"] != "run request" {
		t.Fatalf("log = %+v", lines)
	}
	payload := decodeRunResponse(t, rec)
	if lines[0]["run_id"] != payload["run_id"] {
		t.Fatalf("logged run_id = %v, want %v", lines[0]["run_id"], payload["run_id"])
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
			handler, _ := newExecutingRunHandler(t, fake)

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
	handler, _ := newExecutingRunHandler(t, fake)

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

func TestRunRouteMatching(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	invalid := []string{
		"/conversations//runs",
		"/conversations/conv_1/runs/",
		"/conversations/conv_1/runs/extra",
		"/conversations/conv_1/runs2",
		"/conversations/%00/runs",
		"/conversations/%FF/runs",
	}
	for _, path := range invalid {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"question":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(idempotencyKeyHeader, "k1")
		rec := httptest.NewRecorder()
		handler.serveWithIdentity(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, rec.Code)
		}
	}

	// 错误 Content-Type：415。
	reqCt := httptest.NewRequest(http.MethodPost, "/conversations/conv_1/runs", strings.NewReader(`{"question":"x"}`))
	reqCt.Header.Set("Content-Type", "text/plain")
	reqCt.Header.Set(idempotencyKeyHeader, "k1")
	recCt := httptest.NewRecorder()
	handler.serveWithIdentity(recCt, reqCt)
	if recCt.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content type: status = %d, want 415", recCt.Code)
	}

	// 错误方法：405 + Allow。
	req := httptest.NewRequest(http.MethodDelete, "/conversations/conv_1/runs", nil)
	rec := httptest.NewRecorder()
	handler.serveWithIdentity(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if rec.Header().Get("Allow") != "GET, POST" {
		t.Fatalf("Allow = %q, want GET, POST", rec.Header().Get("Allow"))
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
			if _, err := newComponentHandler(nil, newFakeConversationStore(), discardLogger(), config); err == nil {
				t.Fatalf("newComponentHandler(RunModel=%q) error = nil, want an error", model)
			}
		})
	}
}

// TestRunEarlyResponsesDoNotWaitForUnreadBody 用真实 TCP 验证 runs 路由的
// 提前响应不会被未消费 body 的自动 drain 卡住。
func TestRunEarlyResponsesDoNotWaitForUnreadBody(t *testing.T) {
	handler := newRunTestHandler(t, newFakeConversationStore())
	server := httptest.NewServer(http.HandlerFunc(handler.serveWithIdentity))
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

func TestAgentDoesNotCreateRuns(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newRunTestHandler(t, fake)

	req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(`{"question":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.serveWithIdentity(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if fake.startCount() != 0 || fake.getResultCount() != 0 {
		t.Fatalf("store calls = start:%d get:%d, want 0", fake.startCount(), fake.getResultCount())
	}
}

func TestCreateRunAssistantIDGenerationFailure(t *testing.T) {
	fake := newFakeConversationStore()
	handler, model := newExecutingRunHandler(t, fake)

	calls := 0
	handler.newMessageID = func() (string, error) {
		calls++
		if calls == 2 {
			return "", errors.New("boom")
		}
		return "msg_candidate", nil
	}

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if fake.startCount() != 0 || model.calls != 0 {
		t.Fatalf("start=%d model=%d, want 0", fake.startCount(), model.calls)
	}
}

func TestCreateRunStartRunCancelWritesNoResponse(t *testing.T) {
	fake := newFakeConversationStore()
	fake.startErr = context.Canceled
	handler, _ := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
	if fake.finishCount() != 0 || fake.failCount() != 0 {
		t.Fatalf("finish=%d fail=%d, want 0", fake.finishCount(), fake.failCount())
	}
}

func TestCreateRunReplayReadCancelWritesNoResponse(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:             "run_done",
		ConversationID: "conv_1",
		UserMessageID:  "msg_user",
		RequestID:      "req_original",
		Status:         store.RunStatusSucceeded,
		Model:          "deepseek-chat",
		CreatedAt:      conversationTestTime,
	}
	fake.startReplay = &original
	fake.getResultErr = context.Canceled
	handler, _ := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
}

func TestCreateRunReplayReadDeadline(t *testing.T) {
	fake := newFakeConversationStore()
	original := store.Run{
		ID:             "run_done",
		ConversationID: "conv_1",
		UserMessageID:  "msg_user",
		RequestID:      "req_original",
		Status:         store.RunStatusSucceeded,
		Model:          "deepseek-chat",
		CreatedAt:      conversationTestTime,
	}
	fake.startReplay = &original
	fake.getResultErr = context.DeadlineExceeded
	handler, _ := newExecutingRunHandler(t, fake)

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rec.Code)
	}
}

func TestCreateRunCancelPersistenceFailure(t *testing.T) {
	fake := newFakeConversationStore()
	fake.failErr = errors.New("boom")
	handler, model := newExecutingRunHandlerWithConfig(t, fake, handlerTestConfig(time.Minute))

	block := make(chan struct{})
	model.responder = func([]byte) (int, string) {
		<-block
		return http.StatusOK, `{"summary":"摘要"}`
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/conversations/conv_1/runs", strings.NewReader(`{"question":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(idempotencyKeyHeader, "run-key-1")
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		handler.serveWithIdentity(rec, req)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for model.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("handler did not return after cancel")
	}
	close(block)

	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
	if fake.failCount() != 1 {
		t.Fatalf("FailRun calls = %d, want 1", fake.failCount())
	}
}

func TestCreateRunWithoutUsageKeepsTokensNull(t *testing.T) {
	fake := newFakeConversationStore()
	model, client := newFakeModel(t,
		`{"summary":"摘要"}`, `{"action":"answer"}`, `{"answer":"最终答案"}`)
	// 不使用 usage：Result.Usage 为 nil，FinishRun 收到 nil TokenUsage。
	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v", err)
	}
	handler, err := newComponentHandler(runner, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v", err)
	}
	_ = model

	rec := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	finishParams, ok := fake.lastFinish()
	if !ok || finishParams.TokenUsage != nil {
		t.Fatalf("finish token usage = %+v, want nil", finishParams.TokenUsage)
	}
	payload := decodeRunResponse(t, rec)
	if _, exists := payload["token_usage"]; exists {
		t.Fatalf("token_usage = %v, want omitted", payload["token_usage"])
	}
}

func TestCreateRunNormalizesAnswerAndSummary(t *testing.T) {
	fake := newFakeConversationStore()
	handler, _ := newExecutingRunHandler(t, fake,
		`{"summary":"  任务摘要  "}`,
		`{"action":"answer"}`,
		`{"answer":"  最终答案  "}`,
	)

	first := postRun(t, handler, "/conversations/conv_1/runs", "run-key-1", `{"question":"x"}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", first.Code)
	}
	firstPayload := decodeRunResponse(t, first)
	if firstPayload["answer"] != "最终答案" || firstPayload["analysis_summary"] != "任务摘要" {
		t.Fatalf("first payload not normalized: %+v", firstPayload)
	}

	finishParams, ok := fake.lastFinish()
	if !ok || finishParams.Answer != "最终答案" || finishParams.AnalysisSummary != "任务摘要" {
		t.Fatalf("finish params = %+v, want normalized text", finishParams)
	}

	// 用与落库相同的文本模拟重放，断言 200 与首次完全一致。
	original := store.Run{
		ID:              "run_original",
		ConversationID:  "conv_1",
		UserMessageID:   "msg_user",
		RequestID:       "req_original",
		Status:          store.RunStatusSucceeded,
		Model:           "deepseek-chat",
		AnalysisSummary: "任务摘要",
		CreatedAt:       conversationTestTime,
	}
	fake.startReplay = &original
	fake.getResult = store.RunResult{Run: original, Answer: "最终答案"}

	second := postRun(t, handler, "/conversations/conv_1/runs", "run-key-2", `{"question":"x"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", second.Code)
	}
	secondPayload := decodeRunResponse(t, second)
	if secondPayload["answer"] != firstPayload["answer"] || secondPayload["analysis_summary"] != firstPayload["analysis_summary"] {
		t.Fatalf("replay mismatch: first=%+v second=%+v", firstPayload, secondPayload)
	}
}
