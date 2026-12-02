package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/store"
)

var conversationTestTime = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// handlerTestConfig 返回测试用运行参数。
func handlerTestConfig(agentTimeout time.Duration) HandlerConfig {
	return HandlerConfig{
		AgentRequestTimeout: agentTimeout,
		PersistenceTimeout:  time.Minute,
		RunModel:            "deepseek-chat",
	}
}

// fakeConversationStore 是 HTTP 层用的线程安全确定性 Fake。
type fakeConversationStore struct {
	mu sync.Mutex

	createCalls int
	appendCalls int
	created     []store.CreateConversationParams
	appended    []store.AppendMessageParams

	createErr error
	appendErr error

	createResult *store.Conversation
	appendResult *store.Message

	startCalls  int
	started     []store.StartRunParams
	startCtx    context.Context
	startErr    error
	startReplay *store.Run

	finishCalls  []store.FinishRunParams
	finishErr    error
	finishResult *store.Run

	failCalls  []store.FailRunParams
	failCtx    context.Context
	failErr    error
	failResult *store.Run

	getResultCalls int
	getResultErr   error
	getResult      store.RunResult

	queryCalls         []fakeQueryCall
	queryErr           error
	conversationResult store.Conversation
	messagePage        store.MessagePage
	runsResult         []store.RunSummary
}

type fakeQueryCall struct {
	method string
	tenant string
	id     string
	limit  int
	after  int64
	ctx    context.Context
}

func newFakeConversationStore() *fakeConversationStore {
	return &fakeConversationStore{}
}

func (f *fakeConversationStore) CreateConversation(_ context.Context, params store.CreateConversationParams) (store.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.createCalls++
	f.created = append(f.created, params)
	if f.createErr != nil {
		return store.Conversation{}, f.createErr
	}
	if f.createResult != nil {
		return *f.createResult, nil
	}
	return store.Conversation{
		ID:        params.ID,
		Title:     params.Title,
		CreatedAt: conversationTestTime,
		UpdatedAt: conversationTestTime,
	}, nil
}

func (f *fakeConversationStore) AppendMessage(_ context.Context, params store.AppendMessageParams) (store.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.appendCalls++
	f.appended = append(f.appended, params)
	if f.appendErr != nil {
		return store.Message{}, f.appendErr
	}
	if f.appendResult != nil {
		return *f.appendResult, nil
	}
	return store.Message{
		ID:             params.ID,
		ConversationID: params.ConversationID,
		Sequence:       int64(len(f.appended)),
		Role:           params.Role,
		Content:        params.Content,
		CreatedAt:      conversationTestTime,
	}, nil
}

func (f *fakeConversationStore) StartRun(ctx context.Context, params store.StartRunParams) (store.Run, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.startCalls++
	f.started = append(f.started, params)
	f.startCtx = ctx

	if f.startErr != nil {
		return store.Run{}, false, f.startErr
	}
	if f.startReplay != nil {
		return *f.startReplay, false, nil
	}

	return store.Run{
		ID:             params.RunID,
		ConversationID: params.ConversationID,
		UserMessageID:  params.UserMessageID,
		RequestID:      params.RequestID,
		Status:         store.RunStatusRunning,
		Model:          params.Model,
		CreatedAt:      conversationTestTime,
	}, true, nil
}

// startCount 返回 StartRun 调用次数。
func (f *fakeConversationStore) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls
}

// lastStarted 返回最后一次 StartRun 参数。
func (f *fakeConversationStore) lastStarted() (store.StartRunParams, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.started) == 0 {
		return store.StartRunParams{}, false
	}
	return f.started[len(f.started)-1], true
}

// lastStartContext 返回 StartRun 收到的 Context。
func (f *fakeConversationStore) lastStartContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCtx
}

func (f *fakeConversationStore) FinishRun(_ context.Context, params store.FinishRunParams) (store.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.finishCalls = append(f.finishCalls, params)
	if f.finishErr != nil {
		return store.Run{}, f.finishErr
	}
	if f.finishResult != nil {
		return *f.finishResult, nil
	}
	return store.Run{
		ID:                 params.RunID,
		ConversationID:     "conv_1",
		UserMessageID:      "msg_user",
		AssistantMessageID: params.AssistantMessageID,
		RequestID:          "req_1",
		Status:             store.RunStatusSucceeded,
		Model:              "deepseek-chat",
		AnalysisSummary:    params.AnalysisSummary,
		TokenUsage:         params.TokenUsage,
		CreatedAt:          conversationTestTime,
		FinishedAt:         &conversationTestTime,
	}, nil
}

func (f *fakeConversationStore) FailRun(ctx context.Context, params store.FailRunParams) (store.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.failCalls = append(f.failCalls, params)
	f.failCtx = ctx
	if f.failErr != nil {
		return store.Run{}, f.failErr
	}
	if f.failResult != nil {
		return *f.failResult, nil
	}
	return store.Run{
		ID:             params.RunID,
		ConversationID: "conv_1",
		UserMessageID:  "msg_user",
		RequestID:      "req_1",
		Status:         params.Status,
		Model:          "deepseek-chat",
		ErrorCode:      params.ErrorCode,
		ErrorStage:     params.ErrorStage,
		ErrorOp:        params.ErrorOp,
		CreatedAt:      conversationTestTime,
		FinishedAt:     &conversationTestTime,
	}, nil
}

func (f *fakeConversationStore) GetRunResult(ctx context.Context, tenant, id string) (store.RunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.getResultCalls++
	f.queryCalls = append(f.queryCalls, fakeQueryCall{method: "run", tenant: tenant, id: id, ctx: ctx})
	if f.getResultErr != nil {
		return store.RunResult{}, f.getResultErr
	}
	return f.getResult, nil
}

func (f *fakeConversationStore) GetConversation(ctx context.Context, tenant, id string) (store.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{method: "conversation", tenant: tenant, id: id, ctx: ctx})
	return f.conversationResult, f.queryErr
}

func (f *fakeConversationStore) ListMessages(ctx context.Context, params store.ListMessagesParams) (store.MessagePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{
		method: "messages", tenant: params.TenantID, id: params.ConversationID,
		limit: params.Limit, after: params.AfterSequence, ctx: ctx,
	})
	return f.messagePage, f.queryErr
}

func (f *fakeConversationStore) ListRuns(ctx context.Context, params store.ListRunsParams) ([]store.RunSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{
		method: "runs", tenant: params.TenantID, id: params.ConversationID, limit: params.Limit, ctx: ctx,
	})
	return f.runsResult, f.queryErr
}

func (f *fakeConversationStore) queries() []fakeQueryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeQueryCall(nil), f.queryCalls...)
}

func (f *fakeConversationStore) finishCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.finishCalls)
}

func (f *fakeConversationStore) failCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.failCalls)
}

func (f *fakeConversationStore) lastFinish() (store.FinishRunParams, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.finishCalls) == 0 {
		return store.FinishRunParams{}, false
	}
	return f.finishCalls[len(f.finishCalls)-1], true
}

func (f *fakeConversationStore) lastFail() (store.FailRunParams, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.failCalls) == 0 {
		return store.FailRunParams{}, false
	}
	return f.failCalls[len(f.failCalls)-1], true
}

func (f *fakeConversationStore) lastFailContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failCtx
}

func (f *fakeConversationStore) getResultCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getResultCalls
}

func (f *fakeConversationStore) counts() (created, appended int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createCalls, f.appendCalls
}

func (f *fakeConversationStore) lastCreated() (store.CreateConversationParams, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) == 0 {
		return store.CreateConversationParams{}, false
	}
	return f.created[len(f.created)-1], true
}

func (f *fakeConversationStore) lastAppended() (store.AppendMessageParams, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.appended) == 0 {
		return store.AppendMessageParams{}, false
	}
	return f.appended[len(f.appended)-1], true
}

func newConversationTestHandler(t *testing.T, fake *fakeConversationStore) *Handler {
	t.Helper()

	handler, err := NewHandler(nil, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v, want nil", err)
	}
	return handler
}

func postConversation(t *testing.T, handler *Handler, path, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestCreateConversationSuccess(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"  项目排查  "}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	var payload struct {
		RequestID string    `json:"request_id"`
		ID        string    `json:"id"`
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !strings.HasPrefix(payload.ID, "conv_") {
		t.Fatalf("id = %q, want conv_ prefix", payload.ID)
	}
	if payload.Title != "项目排查" {
		t.Fatalf("title = %q, want trimmed", payload.Title)
	}
	if payload.RequestID == "" || rec.Header().Get(requestIDHeader) != payload.RequestID {
		t.Fatalf("request id header = %q, body = %q", rec.Header().Get(requestIDHeader), payload.RequestID)
	}
	if !payload.CreatedAt.Equal(conversationTestTime) {
		t.Fatalf("created_at = %v, want %v", payload.CreatedAt, conversationTestTime)
	}

	params, ok := fake.lastCreated()
	if !ok {
		t.Fatal("store was not called")
	}
	if params.TenantID != localTenantID {
		t.Fatalf("tenant = %q, want %q", params.TenantID, localTenantID)
	}

	// 201 而不是 200。
	if rec.Code == http.StatusOK {
		t.Fatal("status 200 is not acceptable, want 201")
	}
}

func TestCreateConversationEmptyObject(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	rec := postConversation(t, handler, conversationsPath, "application/json", `{}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	params, _ := fake.lastCreated()
	if params.Title != "" {
		t.Fatalf("title = %q, want empty", params.Title)
	}
}

func TestCreateConversationRejectsInvalidRequests(t *testing.T) {
	cases := map[string]struct {
		body     string
		wantCode int
	}{
		"empty body":       {"", http.StatusBadRequest},
		"array body":       {`[]`, http.StatusBadRequest},
		"null title":       {`{"title":null}`, http.StatusBadRequest},
		"number title":     {`{"title":123}`, http.StatusBadRequest},
		"array title":      {`{"title":["x"]}`, http.StatusBadRequest},
		"nul title":        {`{"title":"\u0000"}`, http.StatusBadRequest},
		"unknown field":    {`{"name":"x"}`, http.StatusBadRequest},
		"case variant":     {`{"Title":"x"}`, http.StatusBadRequest},
		"duplicate key":    {`{"title":"a","title":"b"}`, http.StatusBadRequest},
		"multiple values":  {`{} {}`, http.StatusBadRequest},
		"invalid utf8":     {"{\"title\":\"\xff\"}", http.StatusBadRequest},
		"trailing garbage": {`{}x`, http.StatusBadRequest},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeConversationStore()
			handler := newConversationTestHandler(t, fake)

			rec := postConversation(t, handler, conversationsPath, "application/json", tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if created, appended := fake.counts(); created != 0 || appended != 0 {
				t.Fatalf("store calls = (%d, %d), want (0, 0)", created, appended)
			}
		})
	}
}

func TestCreateConversationBoundaries(t *testing.T) {
	// title 恰好 200 runes 合法；201 拒绝。
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	ok := strings.Repeat("标", 200)
	if rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"`+ok+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("200 runes: status = %d, want 201", rec.Code)
	}

	tooLong := strings.Repeat("标", 201)
	if rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"`+tooLong+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("201 runes: status = %d, want 400", rec.Code)
	}

	// 16 KiB 边界：超过上限返回 413。
	big := `{"title":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`
	if rec := postConversation(t, handler, conversationsPath, "application/json", big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status = %d, want 413", rec.Code)
	}
}

func TestConversationRoutesRejectBadMethodAndMediaType(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	// 资源路径上的错误方法：405 + Allow。
	for _, path := range []string{conversationsPath, "/conversations/conv_1/messages"} {
		req := httptest.NewRequest(http.MethodDelete, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: status = %d, want 405", path, rec.Code)
		}
		wantAllow := "POST"
		if path != conversationsPath {
			wantAllow = "GET, POST"
		}
		if got := rec.Header().Get("Allow"); got != wantAllow {
			t.Fatalf("%s: Allow = %q, want %q", path, got, wantAllow)
		}
	}

	// 错误 Content-Type：415。
	for _, path := range []string{conversationsPath, "/conversations/conv_1/messages"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s: status = %d, want 415", path, rec.Code)
		}
	}

	// 未命中的路径：404，且不带 request ID。
	unmatched := []string{
		"/conversations/",
		"/conversations/conv_1/messages/",
		"/conversations//messages",
		"/conversations/conv_1/messages/extra",
		"/conversations/%00/messages",
		"/conversations/%FF/messages",
	}
	for _, path := range unmatched {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, rec.Code)
		}
		if got := rec.Header().Get(requestIDHeader); got != "" {
			t.Fatalf("%s: X-Request-ID = %q, want empty", path, got)
		}
	}

	if created, appended := fake.counts(); created != 0 || appended != 0 {
		t.Fatalf("store calls = (%d, %d), want (0, 0)", created, appended)
	}
}

func TestAppendMessageSuccess(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", `{"content":"  帮我排查  "}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	var payload struct {
		RequestID      string    `json:"request_id"`
		ID             string    `json:"id"`
		ConversationID string    `json:"conversation_id"`
		Sequence       int64     `json:"sequence"`
		Role           string    `json:"role"`
		Content        string    `json:"content"`
		CreatedAt      time.Time `json:"created_at"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !strings.HasPrefix(payload.ID, "msg_") {
		t.Fatalf("id = %q, want msg_ prefix", payload.ID)
	}
	if payload.ConversationID != "conv_1" || payload.Role != "user" {
		t.Fatalf("payload = %+v, want conversation_id conv_1 and role user", payload)
	}
	if payload.Content != "帮我排查" {
		t.Fatalf("content = %q, want trimmed", payload.Content)
	}
	if payload.Sequence != 1 {
		t.Fatalf("sequence = %d, want 1", payload.Sequence)
	}
	if payload.RequestID == "" || rec.Header().Get(requestIDHeader) != payload.RequestID {
		t.Fatal("request id header and body must match")
	}

	params, ok := fake.lastAppended()
	if !ok {
		t.Fatal("store was not called")
	}
	if params.TenantID != localTenantID || params.ConversationID != "conv_1" || params.Role != store.MessageRoleUser {
		t.Fatalf("params = %+v, want local tenant, conversation conv_1, user role", params)
	}
}

func TestAppendMessageRejectsInvalidRequests(t *testing.T) {
	cases := map[string]struct {
		body     string
		wantCode int
	}{
		"empty body":      {"", http.StatusBadRequest},
		"missing content": {`{}`, http.StatusBadRequest},
		"null content":    {`{"content":null}`, http.StatusBadRequest},
		"number content":  {`{"content":1}`, http.StatusBadRequest},
		"array content":   {`{"content":["x"]}`, http.StatusBadRequest},
		"nul content":     {`{"content":"a\u0000b"}`, http.StatusBadRequest},
		"blank content":   {`{"content":"   "}`, http.StatusBadRequest},
		"role field":      {`{"content":"x","role":"assistant"}`, http.StatusBadRequest},
		"unknown field":   {`{"content":"x","sequence":1}`, http.StatusBadRequest},
		"duplicate key":   {`{"content":"a","content":"b"}`, http.StatusBadRequest},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeConversationStore()
			handler := newConversationTestHandler(t, fake)

			rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if created, appended := fake.counts(); created != 0 || appended != 0 {
				t.Fatalf("store calls = (%d, %d), want (0, 0)", created, appended)
			}
		})
	}
}

func TestAppendMessageBoundaries(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	ok := strings.Repeat("问", 4000)
	if rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", `{"content":"`+ok+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("4000 runes: status = %d, want 201", rec.Code)
	}

	tooLong := strings.Repeat("问", 4001)
	if rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", `{"content":"`+tooLong+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("4001 runes: status = %d, want 400", rec.Code)
	}
}

func TestConversationStoreErrorsAreMapped(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"invalid input", store.ErrInvalidInput, http.StatusBadRequest, codeInvalidRequest},
		{"not found", store.ErrConversationNotFound, http.StatusNotFound, codeConversationNotFound},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, codeRequestTimeout},
		{"other", errors.New("boom"), http.StatusInternalServerError, codeInternalError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeConversationStore()
			fake.createErr = tc.err
			handler := newConversationTestHandler(t, fake)

			rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"x"}`)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}

			var payload struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if payload.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", payload.Error.Code, tc.wantCode)
			}
		})
	}
}

func TestConversationCancelWritesNoResponse(t *testing.T) {
	fake := newFakeConversationStore()
	fake.createErr = context.Canceled
	handler := newConversationTestHandler(t, fake)

	rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"x"}`)
	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
	if rec.Header().Get(requestIDHeader) == "" {
		t.Fatal("X-Request-ID should still be set")
	}
}

func TestConversationIDGenerationFailures(t *testing.T) {
	t.Run("request id", func(t *testing.T) {
		fake := newFakeConversationStore()
		handler := newConversationTestHandler(t, fake)
		handler.newRequestID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"x"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if created, appended := fake.counts(); created != 0 || appended != 0 {
			t.Fatalf("store calls = (%d, %d), want (0, 0)", created, appended)
		}
	})

	t.Run("conversation id", func(t *testing.T) {
		fake := newFakeConversationStore()
		handler := newConversationTestHandler(t, fake)
		handler.newConversationID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"x"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if created, _ := fake.counts(); created != 0 {
			t.Fatalf("store create calls = %d, want 0", created)
		}
	})

	t.Run("message id", func(t *testing.T) {
		fake := newFakeConversationStore()
		handler := newConversationTestHandler(t, fake)
		handler.newMessageID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", `{"content":"x"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if _, appended := fake.counts(); appended != 0 {
			t.Fatalf("store append calls = %d, want 0", appended)
		}
	})
}

func TestNewHandlerRejectsBadConversationDependencies(t *testing.T) {
	if _, err := NewHandler(nil, nil, discardLogger(), handlerTestConfig(time.Minute)); err == nil {
		t.Fatal("NewHandler(nil store) error = nil, want an error")
	}
	if _, err := NewHandler(nil, newFakeConversationStore(), discardLogger(), HandlerConfig{AgentRequestTimeout: time.Minute, PersistenceTimeout: 0, RunModel: "deepseek-chat"}); err == nil {
		t.Fatal("NewHandler(zero persistence timeout) error = nil, want an error")
	}
}

// TestConversationEarlyResponsesDoNotWaitForUnreadBody 用真实 TCP 验证
// 未消费 body 的提前响应不会被 net/http 自动 drain 卡住。
func TestConversationEarlyResponsesDoNotWaitForUnreadBody(t *testing.T) {
	handler := newConversationTestHandler(t, newFakeConversationStore())
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	cases := []struct {
		name       string
		request    string
		wantStatus int
	}{
		{
			name:       "conversations wrong method",
			request:    "GET /conversations HTTP/1.1\r\nHost: test\r\nContent-Length: 100\r\n\r\nab",
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "messages wrong content type",
			request:    "POST /conversations/conv_1/messages HTTP/1.1\r\nHost: test\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\nab",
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
				t.Fatalf("elapsed = %v, want prompt response", elapsed)
			}
			if response.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, tc.wantStatus)
			}
		})
	}
}

var _ = net.Dial
var _ = bytes.NewReader

func TestAppendMessageRequestIDFailure(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)
	handler.newRequestID = func() (string, error) { return "", errors.New("random source failed") }

	rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", `{"content":"x"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if _, appended := fake.counts(); appended != 0 {
		t.Fatalf("store append calls = %d, want 0", appended)
	}
}

func TestAppendMessageMapsStoreNotFound(t *testing.T) {
	fake := newFakeConversationStore()
	fake.appendErr = store.ErrConversationNotFound
	handler := newConversationTestHandler(t, fake)

	rec := postConversation(t, handler, "/conversations/conv_missing/messages", "application/json", `{"content":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}

	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.Error.Code != codeConversationNotFound {
		t.Fatalf("code = %q, want %q", payload.Error.Code, codeConversationNotFound)
	}
}

func TestConversationRequestWritesOneEndLog(t *testing.T) {
	logger, buffer := capturedLogger()
	fake := newFakeConversationStore()
	handler, err := NewHandler(nil, fake, logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	rec := postConversation(t, handler, conversationsPath, "application/json", `{"title":"x"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}

	lines := logLines(t, buffer)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if lines[0]["msg"] != "conversation request" {
		t.Fatalf("msg = %v, want conversation request", lines[0]["msg"])
	}
	if lines[0]["status"] != float64(http.StatusCreated) {
		t.Fatalf("status = %v, want 201", lines[0]["status"])
	}
	if lines[0]["request_id"] == "" {
		t.Fatal("request_id must be logged")
	}
}

func TestConversationCancelDuringBodyReadWritesNoResponse(t *testing.T) {
	logger, buffer := capturedLogger()
	fake := newFakeConversationStore()
	handler, err := NewHandler(nil, fake, logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	const request = "POST /conversations HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"tit"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write: %v", err)
	}

	// 让服务端进入 body 读取后再断开。
	time.Sleep(50 * time.Millisecond)
	_ = conn.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(logLines(t, buffer)) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	lines := logLines(t, buffer)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if lines[0]["status"] != float64(0) {
		t.Fatalf("status = %v, want 0 for a canceled request", lines[0]["status"])
	}
	if lines[0]["code"] != codeRequestCanceled {
		t.Fatalf("code = %v, want %s", lines[0]["code"], codeRequestCanceled)
	}
	if created, appended := fake.counts(); created != 0 || appended != 0 {
		t.Fatalf("store calls = (%d, %d), want (0, 0)", created, appended)
	}
}

func TestAppendMessageOversizedBody(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	big := `{"content":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`
	rec := postConversation(t, handler, "/conversations/conv_1/messages", "application/json", big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if _, appended := fake.counts(); appended != 0 {
		t.Fatalf("store append calls = %d, want 0", appended)
	}
}

func TestContentTypeWithCharsetIsAccepted(t *testing.T) {
	fake := newFakeConversationStore()
	handler := newConversationTestHandler(t, fake)

	rec := postConversation(t, handler, conversationsPath, "application/json; charset=utf-8", `{"title":"x"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
}
