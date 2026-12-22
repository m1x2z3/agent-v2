package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/queue"
	"agent-v2/internal/store"
)

type asyncHTTPStoreFake struct {
	*fakeConversationStore
	asyncRun     store.Run
	asyncCreated bool
	asyncErr     error
	cancelRun    store.Run
	cancelErr    error
	cancelCalls  int
	cancelParams store.CancelAsyncRunParams
}

func (f *asyncHTTPStoreFake) StartAsyncRun(context.Context, store.StartAsyncRunParams) (store.Run, bool, error) {
	if f.asyncErr != nil {
		return store.Run{}, false, f.asyncErr
	}
	return f.asyncRun, f.asyncCreated, nil
}

func (f *asyncHTTPStoreFake) CancelAsyncRun(_ context.Context, params store.CancelAsyncRunParams) (store.Run, error) {
	f.cancelCalls++
	f.cancelParams = params
	return f.cancelRun, f.cancelErr
}

type asyncHTTPPublisherFake struct {
	result queue.PublishAsyncRunResult
	err    error
	calls  int
}

func (f *asyncHTTPPublisherFake) PublishAsyncRun(context.Context, queue.PublishAsyncRunParams) (queue.PublishAsyncRunResult, error) {
	f.calls++
	return f.result, f.err
}

type asyncHTTPProfileFake struct{}

func (asyncHTTPProfileFake) ProfileHash(store.RunMode) (string, error) {
	return strings.Repeat("a", 64), nil
}

func asyncHTTPRun(status store.RunStatus) store.Run {
	deadline := conversationTestTime.Add(time.Hour)
	return store.Run{
		ID: "run_async_1", ConversationID: "conv_1", UserMessageID: "msg_async_1",
		RequestID: "request-original", Status: status, Mode: store.RunModeAuto, Model: "deepseek-chat",
		CreatedAt: conversationTestTime, FinishedAt: func() *time.Time {
			if status != store.RunStatusCanceled {
				return nil
			}
			finished := conversationTestTime.Add(time.Minute)
			return &finished
		}(),
		ErrorCode: func() string {
			if status == store.RunStatusCanceled {
				return "ASYNC_RUN_CANCELED"
			}
			return ""
		}(),
		Async: &store.AsyncExecutionSnapshot{
			ContractVersion: 1, DeadlineAt: deadline,
			ProfileHash: strings.Repeat("a", 64), InputHash: strings.Repeat("b", 64),
			DispatchStatus: store.AsyncDispatchStatusPending,
		},
	}
}

func newAsyncHTTPHandler(t *testing.T, fake *asyncHTTPStoreFake) *Handler {
	t.Helper()
	cfg := handlerTestConfig(time.Minute)
	cfg.AsyncTaskBudget = time.Minute
	cfg.AsyncProfileVersion = "async-run-profile-v1"
	cfg.AsyncPublisher = &asyncHTTPPublisherFake{
		result: queue.PublishAsyncRunResult{Status: queue.PublishStatusConfirmed, StreamID: "1710000000000-0"},
	}
	cfg.AsyncProfileProvider = asyncHTTPProfileFake{}
	handler, err := newComponentHandler(nil, fake, discardLogger(), cfg)
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v", err)
	}
	return handler
}

func cancelRequest(t *testing.T, handler *Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	identityCtx, err := auth.WithIdentity(req.Context(), httpTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	scope := &requestScope{
		handler: handler, recorder: &statusRecorder{ResponseWriter: rec},
		state: &requestLog{}, requestID: "request-cancel", ctx: identityCtx,
	}
	handler.handleCancelRun(scope, req.WithContext(identityCtx), "run_async_1")
	return rec
}

func asyncPostRun(t *testing.T, handler *Handler, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(idempotencyKeyHeader, key)
	identity := httpTestIdentity()
	identity.ExpiresAt = time.Now().Add(time.Hour)
	ctx, err := auth.WithIdentity(req.Context(), identity)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

func TestHandleCancelRunRejectsBodyAndQueryBeforeStore(t *testing.T) {
	// 取消接口在进入 Store 前拒绝正文和查询参数，避免请求语义出现多个来源。
	fake := &asyncHTTPStoreFake{fakeConversationStore: newFakeConversationStore(), cancelRun: asyncHTTPRun(store.RunStatusCanceled)}
	handler := newAsyncHTTPHandler(t, fake)

	for _, tc := range []struct {
		name, path, body string
	}{
		{name: "body", path: "/runs/run_async_1/cancel", body: `{}`},
		{name: "query", path: "/runs/run_async_1/cancel?unexpected=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := cancelRequest(t, handler, http.MethodPost, tc.path, tc.body)
			if rec.Code != http.StatusBadRequest || fake.cancelCalls != 0 {
				t.Fatalf("status = %d, calls = %d, body = %s", rec.Code, fake.cancelCalls, rec.Body.String())
			}
			requireErrorCode(t, rec, codeInvalidRequest)
		})
	}
}

func TestHandleCancelRunMapsStoreErrorsAndRedactsResponse(t *testing.T) {
	// Store 的三类稳定错误分别映射 HTTP 分类，内部错误文本不能进入响应。
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{name: "not cancellable", err: store.ErrAsyncRunNotCancellable, code: codeAsyncRunNotCancellable},
		{name: "not found", err: store.ErrRunNotFound, code: codeRunNotFound},
		{name: "commit unknown", err: store.ErrRunCommitUnknown, code: codeRunCommitUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &asyncHTTPStoreFake{
				fakeConversationStore: newFakeConversationStore(),
				cancelErr:             tc.err,
			}
			handler := newAsyncHTTPHandler(t, fake)
			rec := cancelRequest(t, handler, http.MethodPost, "/runs/run_async_1/cancel", "")
			if rec.Code == http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			requireErrorCode(t, rec, tc.code)
			if strings.Contains(rec.Body.String(), "private") || strings.Contains(rec.Body.String(), "question") {
				t.Fatalf("response leaked sensitive data: %s", rec.Body.String())
			}
		})
	}
}

func TestHandleCancelRunReturnsCanceledSnapshotAndIdentity(t *testing.T) {
	// 成功取消只返回安全投影，并核对租户、用户和 Run ID均来自可信身份/路径。
	fake := &asyncHTTPStoreFake{
		fakeConversationStore: newFakeConversationStore(),
		cancelRun:             asyncHTTPRun(store.RunStatusCanceled),
	}
	handler := newAsyncHTTPHandler(t, fake)
	rec := cancelRequest(t, handler, http.MethodPost, "/runs/run_async_1/cancel", "")
	if rec.Code != http.StatusOK || fake.cancelCalls != 1 ||
		fake.cancelParams.TenantID != "local" || fake.cancelParams.UserID != "user-1" ||
		fake.cancelParams.RunID != "run_async_1" {
		t.Fatalf("status = %d, calls = %d, params = %+v, body = %s",
			rec.Code, fake.cancelCalls, fake.cancelParams, rec.Body.String())
	}
	payload := decodeRunResponse(t, rec)
	if payload["status"] != string(store.RunStatusCanceled) ||
		payload["error_code"] != "ASYNC_RUN_CANCELED" ||
		payload["run_id"] != "run_async_1" {
		t.Fatalf("payload = %+v", payload)
	}
	if strings.Contains(rec.Body.String(), strings.Repeat("a", 64)) ||
		strings.Contains(rec.Body.String(), strings.Repeat("b", 64)) {
		t.Fatalf("response leaked async digest: %s", rec.Body.String())
	}
}

func TestAsyncCreateRunUsesPublisherOnlyForNewRun(t *testing.T) {
	// 首次受理只发布一次；同一幂等请求重放直接返回原快照，不再次访问 Publisher。
	publisher := &asyncHTTPPublisherFake{
		result: queue.PublishAsyncRunResult{Status: queue.PublishStatusConfirmed, StreamID: "1710000000000-0"},
	}
	fake := &asyncHTTPStoreFake{
		fakeConversationStore: newFakeConversationStore(),
		asyncRun:              asyncHTTPRun(store.RunStatusQueued),
		asyncCreated:          true,
	}
	cfg := handlerTestConfig(time.Minute)
	cfg.AsyncTaskBudget = time.Minute
	cfg.AsyncProfileVersion = "async-run-profile-v1"
	cfg.AsyncPublisher = publisher
	cfg.AsyncProfileProvider = asyncHTTPProfileFake{}
	handler, err := newComponentHandler(nil, fake, discardLogger(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := asyncPostRun(t, handler, "/conversations/conv_1/runs", "async-key", `{"question":"private question","execution":"async"}`)
	if rec.Code != http.StatusAccepted || publisher.calls != 1 {
		t.Fatalf("first status = %d, publisher calls = %d, body = %s", rec.Code, publisher.calls, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "private question") || strings.Contains(rec.Body.String(), "async-key") {
		t.Fatalf("async response leaked input: %s", rec.Body.String())
	}

	fake.asyncCreated = false
	rec = asyncPostRun(t, handler, "/conversations/conv_1/runs", "async-key", `{"question":"private question","execution":"async"}`)
	if rec.Code != http.StatusOK || publisher.calls != 1 {
		t.Fatalf("replay status = %d, publisher calls = %d, body = %s", rec.Code, publisher.calls, rec.Body.String())
	}
}

func TestHandleCancelRunLeavesContextErrorClassificationStable(t *testing.T) {
	// 未分类的 Store 故障保持统一 INTERNAL_ERROR，避免泄露底层诊断。
	fake := &asyncHTTPStoreFake{fakeConversationStore: newFakeConversationStore(), cancelErr: errors.New("private store detail")}
	handler := newAsyncHTTPHandler(t, fake)
	rec := cancelRequest(t, handler, http.MethodPost, "/runs/run_async_1/cancel", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec, codeInternalError)
}
