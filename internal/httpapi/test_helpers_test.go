package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/llm"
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
	createCtx   context.Context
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
	reconcile      func(context.Context, string, string, string) (store.ReconcileIssueRunResult, error)

	queryCalls         []fakeQueryCall
	queryErr           error
	conversationResult store.Conversation
	messagePage        store.MessagePage
	runsResult         []store.RunSummary
}

type fakeQueryCall struct {
	method string
	tenant string
	user   string
	id     string
	limit  int
	after  int64
	ctx    context.Context
}

func newFakeConversationStore() *fakeConversationStore {
	return &fakeConversationStore{}
}

func (f *fakeConversationStore) CreateConversation(ctx context.Context, params store.CreateConversationParams) (store.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.createCalls++
	f.createCtx = ctx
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
		Mode:           params.Mode,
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
		Mode:               params.Mode,
		Model:              "deepseek-chat",
		AnalysisSummary:    params.AnalysisSummary,
		TokenUsage:         params.TokenUsage,
		DocumentAnswer:     params.DocumentAnswer,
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

func (f *fakeConversationStore) GetRunResult(ctx context.Context, tenant, user, id string) (store.RunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.getResultCalls++
	f.queryCalls = append(f.queryCalls, fakeQueryCall{method: "run", tenant: tenant, user: user, id: id, ctx: ctx})
	if f.getResultErr != nil {
		return store.RunResult{}, f.getResultErr
	}
	return f.getResult, nil
}

func (f *fakeConversationStore) ReconcileIssueRun(ctx context.Context, tenant, user, id string) (store.ReconcileIssueRunResult, error) {
	f.mu.Lock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{method: "reconcile", tenant: tenant, user: user, id: id, ctx: ctx})
	run := f.reconcile
	f.mu.Unlock()
	if run == nil {
		return store.ReconcileIssueRunResult{}, store.ErrRunNotFound
	}
	return run(ctx, tenant, user, id)
}

func (f *fakeConversationStore) GetConversation(ctx context.Context, tenant, user, id string) (store.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{method: "conversation", tenant: tenant, user: user, id: id, ctx: ctx})
	return f.conversationResult, f.queryErr
}

func (f *fakeConversationStore) ListMessages(ctx context.Context, params store.ListMessagesParams) (store.MessagePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{
		method: "messages", tenant: params.TenantID, user: params.UserID, id: params.ConversationID,
		limit: params.Limit, after: params.AfterSequence, ctx: ctx,
	})
	return f.messagePage, f.queryErr
}

func (f *fakeConversationStore) ListRuns(ctx context.Context, params store.ListRunsParams) ([]store.RunSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls = append(f.queryCalls, fakeQueryCall{
		method: "runs", tenant: params.TenantID, user: params.UserID, id: params.ConversationID, limit: params.Limit, ctx: ctx,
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

	handler, err := newComponentHandler(nil, fake, discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}
	return handler
}

const testAPIKey = "sk-httpapi-test-key"

// fakeModel 是按顺序或按内容返回的假 OpenAI 兼容上游。
type fakeModel struct {
	mu      sync.Mutex
	calls   int
	replies []string
	// statuses 非空时按调用序号覆盖状态码（用于 429/500 这类错误响应）。
	statuses []int
	// responder 非 nil 时按请求内容决定 (状态码, content)，用于并发场景。
	responder func(body []byte) (int, string)
	// withUsage 为 true 时每个响应都带 usage（10/5/15）。
	withUsage bool
}

func newFakeModel(t *testing.T, replies ...string) (*fakeModel, *llm.Client) {
	t.Helper()

	model := &fakeModel{replies: replies}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		model.mu.Lock()
		index := model.calls
		model.calls++
		status := http.StatusOK
		reply := `{"error":"unexpected extra call"}`
		if index < len(model.replies) {
			reply = model.replies[index]
		}
		if index < len(model.statuses) {
			status = model.statuses[index]
		}
		responder := model.responder
		modelWithUsage := model.withUsage
		model.mu.Unlock()

		if responder != nil {
			status, reply = responder(body)
		}

		response := map[string]any{
			"model": "test-model",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": reply}},
			},
		}
		if modelWithUsage {
			response["usage"] = map[string]any{
				"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15,
			}
		}
		payload, err := json.Marshal(response)
		if err != nil {
			panic(err)
		}

		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"upstream failure"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(server.Close)

	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient() error = %v, want nil", err)
	}

	return model, client
}

func (f *fakeModel) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// lockedBuffer 是并发安全的日志缓冲区：取消用例会在 handler 仍写日志时轮询。
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// capturedLogger 返回一个把 JSON 日志写进缓冲区的 logger。
func capturedLogger() (*slog.Logger, *lockedBuffer) {
	buffer := &lockedBuffer{}
	return slog.New(slog.NewJSONHandler(buffer, &slog.HandlerOptions{Level: slog.LevelInfo})), buffer
}

// logLines 把缓冲区解析成逐条 JSON 日志。
func logLines(t *testing.T, buffer *lockedBuffer) []map[string]any {
	t.Helper()

	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(buffer.String()), "\n") {
		if raw == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			t.Fatalf("log line is not valid JSON: %v (%s)", err, raw)
		}
		lines = append(lines, entry)
	}
	return lines
}

// discardLogger 让测试不把 INFO 日志写进 go test 输出；
// 需要断言日志内容的用例仍显式传 capturedLogger()。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

const wantContentType = "application/json"

// errorPayload 用于断言错误响应的稳定结构。
type errorPayload struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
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

// newExecutingRunHandler 构造带 Agent 的 handler。
//
// 默认回复依次完成「分析 -> 决策 answer -> 最终回答」，每个响应都带 usage。
func newExecutingRunHandler(t *testing.T, fake *fakeConversationStore, replies ...string) (*Handler, *fakeModel) {
	t.Helper()

	if len(replies) == 0 {
		replies = []string{
			`{"summary":"任务摘要"}`,
			`{"action":"answer"}`,
			`{"answer":"最终答案"}`,
		}
	}
	return newExecutingRunHandlerWithConfig(t, fake, handlerTestConfig(time.Minute), replies...)
}

// newExecutingRunHandlerWithConfig 允许指定运行参数，用于超时/取消用例。
func newExecutingRunHandlerWithConfig(
	t *testing.T,
	fake *fakeConversationStore,
	config HandlerConfig,
	replies ...string,
) (*Handler, *fakeModel) {
	t.Helper()

	if len(replies) == 0 {
		replies = []string{
			`{"summary":"任务摘要"}`,
			`{"action":"answer"}`,
			`{"answer":"最终答案"}`,
		}
	}

	model, client := newFakeModel(t, replies...)
	model.withUsage = true

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}
	handler, err := newComponentHandler(runner, fake, discardLogger(), config)
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}
	return handler, model
}

// fakeApprovalStore 用于不涉及审批的旧夹具；审批路由另用可记录调用的 Fake。
type fakeApprovalStore struct{}

func (*fakeApprovalStore) CreateApproval(context.Context, store.CreateApprovalRequest, io.Reader) (store.CreateApprovalResult, error) {
	return store.CreateApprovalResult{}, store.ErrInvalidInput
}
func (*fakeApprovalStore) GetApproval(context.Context, string, string, string) (store.Approval, error) {
	return store.Approval{}, store.ErrApprovalNotFound
}
func (*fakeApprovalStore) DecideApproval(context.Context, store.DecideApprovalRequest) (store.DecideApprovalResult, error) {
	return store.DecideApprovalResult{}, store.ErrInvalidInput
}

// fakeApprovalDecisionRunner 供旧构造器测试使用；正式审批路由测试会替换成真实图。
type approvalDecisionStore interface {
	DecideApproval(context.Context, store.DecideApprovalRequest) (store.DecideApprovalResult, error)
}

type fakeApprovalDecisionRunner struct{ store any }

func (f *fakeApprovalDecisionRunner) Run(ctx context.Context, in agent.ApprovalDecisionInput) (agent.ApprovalDecisionOutput, error) {
	if f == nil || f.store == nil {
		return agent.ApprovalDecisionOutput{}, store.ErrInvalidInput
	}
	source, ok := f.store.(approvalDecisionStore)
	if !ok {
		return agent.ApprovalDecisionOutput{}, store.ErrInvalidInput
	}
	result, err := source.DecideApproval(ctx, store.DecideApprovalRequest{
		TenantID: in.TenantID, ApprovalID: in.ApprovalID,
		ApproverUserID: in.ApproverUserID, BindingHash: in.BindingHash, Decision: in.Decision,
	})
	if err != nil {
		return agent.ApprovalDecisionOutput{}, err
	}
	return agent.ApprovalDecisionOutput{Approval: result.Approval, Changed: result.Changed}, nil
}
