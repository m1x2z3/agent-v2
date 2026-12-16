package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/embedding"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
)

var (
	requestIDPattern = regexp.MustCompile(`^req_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	runIDPattern     = regexp.MustCompile(`^run_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func TestAgentSearchFailureMapping(t *testing.T) {
	for _, mode := range []string{"rate limited", "upstream", "search timeout", "request timeout", "canceled", "invalid arguments"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch mode {
				case "search timeout", "request timeout":
					<-r.Context().Done()
				case "canceled":
					cancel()
					<-r.Context().Done()
				default:
					status := http.StatusServiceUnavailable
					if mode == "rate limited" {
						status = http.StatusTooManyRequests
					}
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "private-embedding-response")
				}
			}))
			defer fake.Close()
			searchTimeout, requestTimeout := time.Second, 5*time.Second
			if mode == "search timeout" {
				searchTimeout = 100 * time.Millisecond
			}
			if mode == "request timeout" {
				requestTimeout = 500 * time.Millisecond
			}
			searcher := newTestSearcher(t, &store.Store{}, embedding.Config{
				BaseURL: fake.URL, Model: "bge-m3:latest",
				Digest:     "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab",
				Dimensions: 1024, Timeout: 10 * time.Second,
			}, searchTimeout)
			arguments := `{"query":"private-query"}`
			if mode == "invalid arguments" {
				arguments = `{"query":"private-query","tenant_id":"other"}`
			}
			model, client := newFakeModel(t,
				`{"summary":"private-summary"}`,
				`{"action":"call_tool","tool_name":"search_project_docs","arguments":`+arguments+`}`,
				`{"action":"answer"}`, `{"answer":"must not be generated"}`,
			)
			runner, err := agent.New(context.Background(), client, testToolExecutor(searcher))
			if err != nil {
				t.Fatal(err)
			}
			logger, logs := capturedLogger()
			handler, err := newComponentHandler(runner, newFakeConversationStore(), logger, handlerTestConfig(requestTimeout))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(`{"question":"private-question"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.serveWithIdentity(rec, req)
			wantCalls := int32(1)
			if mode == "invalid arguments" {
				wantCalls = 0
			}
			if calls.Load() != wantCalls || model.callCount() != 2 {
				t.Fatal("tool failure retried, fell back or continued model generation")
			}
			if strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), testAPIKey) {
				t.Fatal("search failure leaked sensitive data into logs")
			}
			if mode == "canceled" {
				if rec.Body.Len() != 0 {
					t.Fatal("canceled request wrote a response")
				}
				return
			}
			wantStatus, wantCode := http.StatusBadGateway, codeAgentFailed
			if mode == "request timeout" {
				wantStatus, wantCode = http.StatusGatewayTimeout, codeRequestTimeout
			}
			if rec.Code != wantStatus || !strings.Contains(rec.Body.String(), wantCode) ||
				strings.Contains(rec.Body.String(), "private-") {
				t.Fatalf("search failure mapping status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// newTestHandler 构造一个使用真实 Agent + 假上游的 Handler。
func newTestHandler(t *testing.T, replies ...string) (*Handler, *fakeModel) {
	t.Helper()

	model, client := newFakeModel(t, replies...)
	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}

	handler, err := newComponentHandler(runner, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}
	return handler, model
}

// postAgent 发送一次 POST /agent。
func postAgent(t *testing.T, handler *Handler, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	rec := httptest.NewRecorder()
	handler.serveWithIdentity(rec, req)
	return rec
}

// agentPayload 是成功响应的解析结构。
type agentPayload struct {
	RequestID string `json:"request_id"`
	RunID     string `json:"run_id"`
	Answer    string `json:"answer"`
	ToolCalls []struct {
		ToolName  string          `json:"tool_name"`
		Arguments json.RawMessage `json:"arguments"`
		Output    json.RawMessage `json:"output"`
	} `json:"tool_calls"`
}

func TestWorkflowHTTPBoundary(t *testing.T) {
	const analysis = `{"summary":"private-summary"}`
	const write = `{"action":"call_tool","tool_name":"create_issue","arguments":{"title":"private-title"}}`
	const read = `{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`
	const body = `{"question":"private-question","mode":"auto"}`
	for _, endpoint := range []string{"agent", "runs"} {
		t.Run(endpoint, func(t *testing.T) {
			post := func(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
				t.Helper()
				if endpoint == "runs" {
					return postRun(t, h, "/conversations/conv_1/runs", "private-key", body)
				}
				return postAgent(t, h, "application/json", body)
			}
			t.Run("closed_input", func(t *testing.T) {
				fake := newFakeConversationStore()
				h, model := newExecutingRunHandler(t, fake)
				logger, logs := capturedLogger()
				approvals := &approvalRecorder{}
				h.logger, h.approvals = logger, approvals
				inputs := []string{
					`{"question":"private-question","mode":"issue_draft"}`,
					`{"question":"private-question","mode":"create_issue"}`,
					`{"question":"private-question","approver_user_id":"private-user"}`,
					`{"question":"private-question","approved":true}`,
					`{"question":"private-question","arguments":{"title":"private-title"}}`,
				}
				if endpoint == "runs" {
					inputs = append(inputs, `{"question":"private-a\u0000b"}`)
				}
				for i, input := range inputs {
					rec := post(t, h, input)
					if rec.Code != 400 || strings.Contains(rec.Body.String(), "private-") || len(logLines(t, logs)) != i+1 {
						t.Fatalf("入口校验或日志错误：序号 %d，状态 %d", i, rec.Code)
					}
				}
				if model.callCount() != 0 || approvals.calls != 0 || fake.startCount() != 0 || strings.Contains(logs.String(), "private-") {
					t.Fatal("拒绝输入后仍执行业务或泄露请求内容")
				}
			})
			for _, tc := range []struct {
				name    string
				replies []string
			}{
				{"reject_write", []string{analysis, write}},
				{"ignore_seventh", []string{analysis, read, read, read, read, read, read, write, `{"answer":"private-answer"}`}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fake := newFakeConversationStore()
					h, model := newExecutingRunHandler(t, fake, tc.replies...)
					logger, logs := capturedLogger()
					approvals := &approvalRecorder{}
					h.logger, h.approvals = logger, approvals
					rec := post(t, h, body)
					lines := logLines(t, logs)
					if len(lines) != 1 || lines[0]["status"] != float64(rec.Code) {
						t.Fatal("缺少唯一请求结束日志")
					}
					payload := decodeRunResponse(t, rec)
					if tc.name == "reject_write" {
						e, _ := payload["error"].(map[string]any)
						if rec.Code != 502 || e["code"] != codeAgentFailed || lines[0]["code"] != codeAgentFailed {
							t.Fatal("额度内写工具未按未知工具拒绝")
						}
						// /agent 在日志标记失败阶段，Run 在终态和重放结果中保存阶段。
						if endpoint == "agent" && (lines[0]["stage"] != "tool" || lines[0]["op"] != "execute") {
							t.Fatal("工具失败日志分类错误")
						}
						if endpoint == "runs" {
							checkWorkflowFailedRun(t, fake, payload, func() *httptest.ResponseRecorder { return post(t, h, body) })
							if len(logLines(t, logs)) != 2 {
								t.Fatal("重放日志次数错误")
							}
						}
					} else {
						want := 200
						if endpoint == "runs" {
							want = 201
							saved, ok := fake.lastFinish()
							if !ok || len(saved.ToolCalls) != 6 || fake.finishCount() != 1 || fake.failCount() != 0 {
								t.Fatal("工具额度耗尽后的成功快照错误")
							}
						}
						calls, _ := payload["tool_calls"].([]any)
						if rec.Code != want || payload["answer"] != "private-answer" || len(calls) != 6 {
							t.Fatal("第七次工具请求未被忽略")
						}
						for _, call := range calls {
							item, _ := call.(map[string]any)
							if item["tool_name"] != "get_current_time" {
								t.Fatal("只读快照出现非预期工具")
							}
						}
					}
					if model.callCount() != len(tc.replies) || approvals.calls != 0 || strings.Contains(logs.String(), "private-") {
						t.Fatal("模型或审批调用次数错误，或日志包含敏感数据")
					}
				})
			}
		})
	}
	// 非持久化问答不继承草拟和 Run 的 NUL 限制。文档夹具未提供检索器，须走到检索才失败。
	t.Run("agent_nul", func(t *testing.T) {
		h, model := newTestHandler(t, analysis, `{"action":"answer"}`, `{"answer":"ok"}`,
			`{"summary":"s","search_query":"query"}`)
		if rec := postAgent(t, h, "application/json", `{"question":"a\u0000b"}`); rec.Code != 200 || model.callCount() != 3 {
			t.Fatal("自动问答错误拒绝 NUL")
		}
		if rec := postAgent(t, h, "application/json", `{"question":"a\u0000b","mode":"documents"}`); rec.Code != 502 || model.callCount() != 4 {
			t.Fatalf("文档问答未进入检索，状态 %d", rec.Code)
		}
	})
}

func TestAgentSuccessWithoutTools(t *testing.T) {
	handler, model := newTestHandler(t,
		`{"summary":"解释结构化输出"}`,
		`{"action":"answer"}`,
		`{"answer":"结构化输出便于程序校验。"}`,
	)

	rec := postAgent(t, handler, "application/json", `{"question":"为什么结构化输出便于校验"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body = %s)", rec.Code, rec.Body.String())
	}
	requireContentType(t, rec)

	var payload agentPayload
	decode(t, rec, &payload)

	if payload.Answer != "结构化输出便于程序校验。" {
		t.Fatalf("answer = %q", payload.Answer)
	}
	if !requestIDPattern.MatchString(payload.RequestID) {
		t.Fatalf("request_id = %q, want req_<uuid v4>", payload.RequestID)
	}
	if !runIDPattern.MatchString(payload.RunID) {
		t.Fatalf("run_id = %q, want run_<uuid v4>", payload.RunID)
	}
	if got := rec.Header().Get(requestIDHeader); got != payload.RequestID {
		t.Fatalf("X-Request-ID = %q, want %q", got, payload.RequestID)
	}
	// 无工具时必须是空数组而不是 null。
	if payload.ToolCalls == nil {
		t.Fatalf("tool_calls = null, want []")
	}
	if len(payload.ToolCalls) != 0 {
		t.Fatalf("tool_calls = %d, want 0", len(payload.ToolCalls))
	}
	if got := model.callCount(); got != 3 {
		t.Fatalf("model calls = %d, want 3", got)
	}
}

func TestAgentSuccessWithToolCall(t *testing.T) {
	handler, model := newTestHandler(t,
		`{"summary":"查询上海时间"}`,
		`{"action":"call_tool","tool_name":"get_current_time","arguments":{"timezone":"Asia/Shanghai"}}`,
		`{"action":"answer"}`,
		`{"answer":"上海现在 10 点。"}`,
	)

	rec := postAgent(t, handler, "application/json; charset=utf-8", `{"question":"上海现在几点"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body = %s)", rec.Code, rec.Body.String())
	}

	var payload agentPayload
	decode(t, rec, &payload)

	if len(payload.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %d, want 1", len(payload.ToolCalls))
	}
	call := payload.ToolCalls[0]
	if call.ToolName != "get_current_time" {
		t.Fatalf("tool_name = %q", call.ToolName)
	}

	// Arguments / Output 必须是 JSON object，而不是被二次编码的字符串。
	var arguments map[string]any
	if err := json.Unmarshal(call.Arguments, &arguments); err != nil {
		t.Fatalf("arguments is not a JSON object: %v (%s)", err, call.Arguments)
	}
	if arguments["timezone"] != "Asia/Shanghai" {
		t.Fatalf("arguments = %s", call.Arguments)
	}

	var output map[string]any
	if err := json.Unmarshal(call.Output, &output); err != nil {
		t.Fatalf("output is not a JSON object: %v (%s)", err, call.Output)
	}
	if output["timezone"] != "Asia/Shanghai" {
		t.Fatalf("output = %s", call.Output)
	}

	if got := model.callCount(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
}

func TestAgentRejectsNonPost(t *testing.T) {
	handler, _ := newTestHandler(t)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, agentPath, nil)
			rec := httptest.NewRecorder()
			handler.serveWithIdentity(rec, req)

			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != http.MethodPost {
				t.Fatalf("Allow = %q, want POST", got)
			}
			if got := rec.Header().Get(requestIDHeader); !requestIDPattern.MatchString(got) {
				t.Fatalf("X-Request-ID = %q, want a generated id even on 405", got)
			}
		})
	}
}

func TestAgentRejectsWrongContentType(t *testing.T) {
	handler, model := newTestHandler(t)

	for _, contentType := range []string{"", "text/plain", "application/jsonp"} {
		t.Run("content-type:"+contentType, func(t *testing.T) {
			rec := postAgent(t, handler, contentType, `{"question":"问题"}`)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("status = %d, want 415", rec.Code)
			}
			requireErrorCode(t, rec, codeUnsupportedMedia)
		})
	}

	if got := model.callCount(); got != 0 {
		t.Fatalf("model calls = %d, want 0", got)
	}
}

func TestAgentRejectsOversizedBody(t *testing.T) {
	handler, model := newTestHandler(t)

	body := `{"question":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`
	rec := postAgent(t, handler, "application/json", body)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	requireErrorCode(t, rec, codeRequestTooLarge)
	if got := model.callCount(); got != 0 {
		t.Fatalf("model calls = %d, want 0", got)
	}
}

func TestAgentRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "blank body", body: "   \n\t"},
		{name: "not json", body: "hello"},
		{name: "null", body: "null"},
		{name: "array", body: "[]"},
		{name: "scalar", body: `"question"`},
		{name: "two values", body: `{"question":"a"} {"question":"b"}`},
		{name: "trailing data", body: `{"question":"a"} junk`},
		{name: "missing question", body: `{}`},
		{name: "null question", body: `{"question":null}`},
		{name: "numeric question", body: `{"question":1}`},
		{name: "object question", body: `{"question":{}}`},
		{name: "empty question", body: `{"question":""}`},
		{name: "blank question", body: `{"question":"   "}`},
		{name: "unknown field", body: `{"question":"a","extra":1}`},
		{name: "duplicate question", body: `{"question":"a","question":"b"}`},
		{name: "case variant field", body: `{"Question":"a"}`},
		{name: "question too long", body: `{"question":"` + strings.Repeat("字", maxQuestionRunes+1) + `"}`},
		{name: "invalid utf8", body: "{\"question\":\"\xff\"}"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, model := newTestHandler(t, `{"summary":"不该被调用"}`)

			rec := postAgent(t, handler, "application/json", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body = %s)", rec.Code, rec.Body.String())
			}
			requireErrorCode(t, rec, codeInvalidRequest)

			var payload struct {
				RequestID string `json:"request_id"`
				RunID     string `json:"run_id"`
			}
			decode(t, rec, &payload)
			if !requestIDPattern.MatchString(payload.RequestID) {
				t.Fatalf("request_id = %q, want a generated id", payload.RequestID)
			}
			// 输入校验失败时尚未创建 Run，不应有 run_id。
			if payload.RunID != "" {
				t.Fatalf("run_id = %q, want empty before the run starts", payload.RunID)
			}
			if got := model.callCount(); got != 0 {
				t.Fatalf("model calls = %d, want 0", got)
			}
		})
	}
}

func TestAgentAcceptsBoundaryQuestionLength(t *testing.T) {
	handler, model := newTestHandler(t,
		`{"summary":"边界"}`,
		`{"action":"answer"}`,
		`{"answer":"ok"}`,
	)

	body := fmt.Sprintf(`{"question":%q}`, strings.Repeat("字", maxQuestionRunes))
	rec := postAgent(t, handler, "application/json", body)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body = %s)", rec.Code, rec.Body.String())
	}
	if got := model.callCount(); got != 3 {
		t.Fatalf("model calls = %d, want 3", got)
	}
}

func TestAgentReturns503WhenModelNotConfigured(t *testing.T) {
	handler, err := newComponentHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	// 健康检查不受影响。
	health := httptest.NewRecorder()
	handler.serveWithIdentity(health, httptest.NewRequest(http.MethodGet, healthPath, nil))
	if health.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", health.Code)
	}

	rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	requireErrorCode(t, rec, codeModelNotConfigured)

	// 输入校验在模型检查之前，非法请求仍然是 400。
	invalid := postAgent(t, handler, "application/json", `{"question":""}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid question status = %d, want 400", invalid.Code)
	}
}

func TestNewHandlerRejectsNonPositiveTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		if _, err := newComponentHandler(nil, newFakeConversationStore(), nil, HandlerConfig{AgentRequestTimeout: timeout, PersistenceTimeout: time.Minute, RunModel: "deepseek-chat"}); err == nil {
			t.Fatalf("newComponentHandler(timeout=%v) error = nil, want an error", timeout)
		}
	}
}

func TestNewHandlerUsesDefaultLoggerWhenNil(t *testing.T) {
	handler, err := newComponentHandler(nil, newFakeConversationStore(), nil, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}
	if handler.logger == nil {
		t.Fatal("logger = nil, want slog.Default()")
	}
}

// newTestHandlerWithLogger 构造带自定义 logger 的 Handler，用于日志断言。
func newTestHandlerWithLogger(t *testing.T, logger *slog.Logger, replies ...string) (*Handler, *fakeModel) {
	t.Helper()

	model, client := newFakeModel(t, replies...)
	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}

	handler, err := newComponentHandler(runner, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}
	return handler, model
}

func TestAgentErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		replies    []string
		statuses   []int
		wantStatus int
		wantCode   string
	}{
		{
			name:       "analysis upstream 500",
			statuses:   []int{http.StatusInternalServerError},
			wantStatus: http.StatusBadGateway,
			wantCode:   codeAgentFailed,
		},
		{
			name:       "rate limited",
			statuses:   []int{http.StatusTooManyRequests},
			wantStatus: http.StatusTooManyRequests,
			wantCode:   codeRateLimited,
		},
		{
			name:       "decision invalid json",
			replies:    []string{`{"summary":"s"}`, `not json`},
			wantStatus: http.StatusBadGateway,
			wantCode:   codeAgentFailed,
		},
		{
			name:       "unknown tool",
			replies:    []string{`{"summary":"s"}`, `{"action":"call_tool","tool_name":"rm_rf","arguments":{}}`},
			wantStatus: http.StatusBadGateway,
			wantCode:   codeAgentFailed,
		},
		{
			name:       "final answer invalid",
			replies:    []string{`{"summary":"s"}`, `{"action":"answer"}`, `not json`},
			wantStatus: http.StatusBadGateway,
			wantCode:   codeAgentFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model, client := newFakeModel(t, tc.replies...)
			model.mu.Lock()
			model.statuses = tc.statuses
			model.mu.Unlock()

			runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
			if err != nil {
				t.Fatalf("agent.New() error = %v, want nil", err)
			}
			handler, err := newComponentHandler(runner, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
			if err != nil {
				t.Fatalf("newComponentHandler() error = %v, want nil", err)
			}

			rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body = %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			requireErrorCode(t, rec, tc.wantCode)

			var payload struct {
				RequestID string `json:"request_id"`
				RunID     string `json:"run_id"`
				Error     struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			decode(t, rec, &payload)

			if !requestIDPattern.MatchString(payload.RequestID) {
				t.Fatalf("request_id = %q, want a generated id", payload.RequestID)
			}
			if !runIDPattern.MatchString(payload.RunID) {
				t.Fatalf("run_id = %q, want a generated id on agent failure", payload.RunID)
			}
			// 固定文案，不回显模型输出或内部错误。
			if strings.Contains(rec.Body.String(), "not json") || strings.Contains(rec.Body.String(), "rm_rf") {
				t.Fatalf("response leaked internal detail: %s", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), testAPIKey) {
				t.Fatal("response leaked the API key")
			}
		})
	}
}

func TestAgentRequestTimeout(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	var calls int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		once.Do(func() { close(started) })

		// 服务端只有在读连接（请求体）时才能察觉客户端断开，否则 r.Context()
		// 永远不会取消，这条用例就测不到取消往上游传播。
		go func() { _, _ = io.Copy(io.Discard, r.Body) }()

		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient() error = %v, want nil", err)
	}

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}

	handler, err := newComponentHandler(runner, newFakeConversationStore(), discardLogger(), handlerTestConfig(50*time.Millisecond))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	begin := time.Now()
	rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
	elapsed := time.Since(begin)

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body = %s)", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec, codeRequestTimeout)

	if elapsed > 5*time.Second {
		t.Fatalf("elapsed = %v, want a bounded timeout response", elapsed)
	}

	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream never observed the cancellation")
	}

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("model calls = %d, want 1 (no further calls after timeout)", got)
	}
}

func TestAgentClientCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		go func() { _, _ = io.Copy(io.Discard, r.Body) }()

		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient() error = %v, want nil", err)
	}

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}

	logger, buffer := capturedLogger()
	handler, err := newComponentHandler(runner, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(`{"question":"问题"}`)).
		WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.serveWithIdentity(rec, req)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the model was never called")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return after cancellation")
	}

	if rec.Body.Len() != 0 {
		t.Fatalf("response body = %q, want no response on client cancellation", rec.Body.String())
	}

	lines := logLines(t, buffer)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly 1", len(lines))
	}
	if got := lines[0]["status"]; got != float64(0) {
		t.Fatalf("log status = %v, want 0 for a canceled request", got)
	}
	if got := lines[0]["code"]; got != codeRequestCanceled {
		t.Fatalf("log code = %v, want %s", got, codeRequestCanceled)
	}
}

func TestAgentIDGenerationFailure(t *testing.T) {
	t.Run("request id failure", func(t *testing.T) {
		logger, buffer := capturedLogger()
		handler, err := newComponentHandler(nil, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
		if err != nil {
			t.Fatalf("newComponentHandler() error = %v, want nil", err)
		}
		handler.newRequestID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		requireErrorCode(t, rec, codeInternalError)
		if got := rec.Header().Get(requestIDHeader); got != "" {
			t.Fatalf("X-Request-ID = %q, want empty", got)
		}

		lines := logLines(t, buffer)
		if len(lines) != 1 || lines[0]["code"] != codeInternalError {
			t.Fatalf("log = %v, want one INTERNAL_ERROR line", lines)
		}
	})

	t.Run("run id failure", func(t *testing.T) {
		logger, buffer := capturedLogger()
		handler, model := newTestHandlerWithLogger(t, logger, `{"summary":"不该被调用"}`)
		handler.newRunID = func() (string, error) { return "", errors.New("random source failed") }

		rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (body = %s)", rec.Code, rec.Body.String())
		}
		requireErrorCode(t, rec, codeInternalError)

		var payload struct {
			RequestID string `json:"request_id"`
			RunID     string `json:"run_id"`
		}
		decode(t, rec, &payload)
		if !requestIDPattern.MatchString(payload.RequestID) {
			t.Fatalf("request_id = %q, want a generated id", payload.RequestID)
		}
		if payload.RunID != "" {
			t.Fatalf("run_id = %q, want empty when generation failed", payload.RunID)
		}
		if got := model.callCount(); got != 0 {
			t.Fatalf("model calls = %d, want 0", got)
		}

		lines := logLines(t, buffer)
		if len(lines) != 1 || lines[0]["code"] != codeInternalError {
			t.Fatalf("log = %v, want one INTERNAL_ERROR line", lines)
		}
	})
}

func TestAgentWritesSingleEndLog(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		logger, buffer := capturedLogger()
		handler, _ := newTestHandlerWithLogger(t, logger,
			`{"summary":"摘要正文"}`,
			`{"action":"answer"}`,
			`{"answer":"答案正文"}`,
		)

		rec := postAgent(t, handler, "application/json", `{"question":"问题正文"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}

		lines := logLines(t, buffer)
		if len(lines) != 1 {
			t.Fatalf("log lines = %d, want exactly 1", len(lines))
		}
		entry := lines[0]
		if entry["status"] != float64(http.StatusOK) {
			t.Fatalf("log status = %v, want 200", entry["status"])
		}
		if _, ok := entry["request_id"]; !ok {
			t.Fatal("log is missing request_id")
		}
		if _, ok := entry["run_id"]; !ok {
			t.Fatal("log is missing run_id")
		}
		if entry["tool_call_count"] != float64(0) {
			t.Fatalf("log tool_call_count = %v, want 0", entry["tool_call_count"])
		}
		if _, ok := entry["duration_ms"]; !ok {
			t.Fatal("log is missing duration_ms")
		}

		raw := buffer.String()
		for _, forbidden := range []string{"问题正文", "答案正文", "摘要正文", testAPIKey} {
			if strings.Contains(raw, forbidden) {
				t.Fatalf("log contains sensitive content %q: %s", forbidden, raw)
			}
		}
	})

	t.Run("agent failure", func(t *testing.T) {
		logger, buffer := capturedLogger()
		model, client := newFakeModel(t)
		model.mu.Lock()
		model.statuses = []int{http.StatusInternalServerError}
		model.mu.Unlock()

		runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
		if err != nil {
			t.Fatalf("agent.New() error = %v, want nil", err)
		}
		handler, err := newComponentHandler(runner, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
		if err != nil {
			t.Fatalf("newComponentHandler() error = %v, want nil", err)
		}

		rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}

		lines := logLines(t, buffer)
		if len(lines) != 1 {
			t.Fatalf("log lines = %d, want exactly 1", len(lines))
		}
		entry := lines[0]
		if entry["code"] != codeAgentFailed {
			t.Fatalf("log code = %v, want %s", entry["code"], codeAgentFailed)
		}
		if entry["stage"] != "analysis" || entry["op"] != "model" {
			t.Fatalf("log stage/op = %v/%v, want analysis/model", entry["stage"], entry["op"])
		}
		if entry["llm_code"] != string(llm.CodeUpstream) {
			t.Fatalf("log llm_code = %v, want %s", entry["llm_code"], llm.CodeUpstream)
		}
		// Agent 失败时不能把已执行工具次数当成 0 记录。
		if _, ok := entry["tool_call_count"]; ok {
			t.Fatal("log must omit tool_call_count when the agent fails")
		}
	})
}

func TestAgentConcurrentRequestsAreIsolated(t *testing.T) {
	logger, buffer := capturedLogger()
	model, client := newFakeModel(t)

	model.responder = func(body []byte) (int, string) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || len(payload.Messages) < 2 {
			return http.StatusBadRequest, `{"error":"bad request"}`
		}

		system := payload.Messages[0].Content
		user := payload.Messages[1].Content

		switch {
		case strings.Contains(system, "可用工具"):
			return http.StatusOK, `{"action":"answer"}`
		case strings.Contains(system, "回答助手"):
			return http.StatusOK, fmt.Sprintf(`{"answer":"答案:%s"}`, questionFrom(user))
		default:
			return http.StatusOK, fmt.Sprintf(`{"summary":"摘要:%s"}`, user)
		}
	}

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}
	handler, err := newComponentHandler(runner, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	const requests = 8

	var wg sync.WaitGroup
	errs := make(chan error, requests)
	ids := make(chan string, requests)

	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			question := fmt.Sprintf("问题 %d", i)
			rec := postAgent(t, handler, "application/json", fmt.Sprintf(`{"question":%q}`, question))
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("status = %d for %q", rec.Code, question)
				return
			}

			var payload agentPayload
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				errs <- fmt.Errorf("response is not valid JSON: %w", err)
				return
			}
			if payload.Answer != "答案:"+question {
				errs <- fmt.Errorf("answer = %q, want 答案:%s", payload.Answer, question)
				return
			}
			ids <- payload.RequestID + "|" + payload.RunID
		}(i)
	}
	wg.Wait()
	close(errs)
	close(ids)

	for err := range errs {
		t.Errorf("concurrent request error: %v", err)
	}

	seen := make(map[string]struct{}, requests)
	for id := range ids {
		if _, duplicate := seen[id]; duplicate {
			t.Fatalf("duplicate request/run id pair: %s", id)
		}
		seen[id] = struct{}{}
	}

	if got := len(logLines(t, buffer)); got != requests {
		t.Fatalf("log lines = %d, want %d", got, requests)
	}
}

// questionFrom 从回答/决策阶段的 user 消息里取回原始问题。
func questionFrom(user string) string {
	trimmed := strings.TrimPrefix(user, "用户问题：\n")
	if index := strings.Index(trimmed, "\n\n"); index >= 0 {
		return trimmed[:index]
	}
	return trimmed
}

// failingReader 用于覆盖读取请求体失败的路径。
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestAgentRequestBodyReadError(t *testing.T) {
	handler, err := newComponentHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	req := httptest.NewRequest(http.MethodPost, agentPath, failingReader{})
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	handler.serveWithIdentity(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	requireErrorCode(t, rec, codeInvalidRequest)
}

func TestAgentRejectsMalformedContentType(t *testing.T) {
	handler, err := newComponentHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	rec := postAgent(t, handler, `application/json; charset="`, `{"question":"问题"}`)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", rec.Code)
	}
	requireErrorCode(t, rec, codeUnsupportedMedia)
}

func TestAgentDetectsInvalidToolArguments(t *testing.T) {
	logger, buffer := capturedLogger()
	handler, _ := newTestHandlerWithLogger(t, logger,
		`{"summary":"非法参数"}`,
		`{"action":"call_tool","tool_name":"get_current_time","arguments":{"zone":"UTC"}}`,
	)

	rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	requireErrorCode(t, rec, codeAgentFailed)

	lines := logLines(t, buffer)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if lines[0]["tool_error"] != "invalid_arguments" {
		t.Fatalf("log tool_error = %v, want invalid_arguments", lines[0]["tool_error"])
	}
	if lines[0]["stage"] != "tool" || lines[0]["op"] != "execute" {
		t.Fatalf("log stage/op = %v/%v, want tool/execute", lines[0]["stage"], lines[0]["op"])
	}
}

func TestAgentUpstream408IsTimeout(t *testing.T) {
	logger, buffer := capturedLogger()
	model, client := newFakeModel(t)
	model.mu.Lock()
	model.statuses = []int{http.StatusRequestTimeout}
	model.mu.Unlock()

	runner, err := agent.New(context.Background(), client, testToolExecutor(nil))
	if err != nil {
		t.Fatalf("agent.New() error = %v, want nil", err)
	}
	handler, err := newComponentHandler(runner, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body = %s)", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec, codeRequestTimeout)

	lines := logLines(t, buffer)
	if len(lines) != 1 || lines[0]["llm_code"] != string(llm.CodeTimeout) {
		t.Fatalf("log = %v, want llm_code=%s", lines, llm.CodeTimeout)
	}
}

func TestAgentIgnoresClientRequestID(t *testing.T) {
	handler, _ := newTestHandler(t,
		`{"summary":"摘要"}`,
		`{"action":"answer"}`,
		`{"answer":"答案"}`,
	)

	req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(`{"question":"问题"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(requestIDHeader, "req_client_supplied")

	rec := httptest.NewRecorder()
	handler.serveWithIdentity(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var payload agentPayload
	decode(t, rec, &payload)

	if payload.RequestID == "req_client_supplied" {
		t.Fatal("client-supplied request id was accepted, want a server-generated id")
	}
	if !requestIDPattern.MatchString(payload.RequestID) {
		t.Fatalf("request_id = %q, want req_<uuid v4>", payload.RequestID)
	}
	if got := rec.Header().Get(requestIDHeader); got != payload.RequestID {
		t.Fatalf("X-Request-ID = %q, want %q", got, payload.RequestID)
	}
}

func TestAgentErrorResponsesDoNotEchoInput(t *testing.T) {
	const marker = "SECRET-QUESTION-MARKER"

	cases := []struct {
		name string
		body string
	}{
		{name: "unknown field", body: `{"question":"` + marker + `","extra":1}`},
		{name: "question too long", body: `{"question":"` + marker + strings.Repeat("字", maxQuestionRunes) + `"}`},
		{name: "invalid json", body: `{"question":"` + marker},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, _ := newTestHandler(t)

			rec := postAgent(t, handler, "application/json", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if strings.Contains(rec.Body.String(), marker) {
				t.Fatalf("error response echoed the input: %s", rec.Body.String())
			}
		})
	}
}

func TestAgentSuccessResponseHasNoExtraFields(t *testing.T) {
	handler, _ := newTestHandler(t,
		`{"summary":"摘要"}`,
		`{"action":"answer"}`,
		`{"answer":"答案"}`,
	)

	rec := postAgent(t, handler, "application/json", `{"question":"问题"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}

	allowed := map[string]bool{
		"request_id": true,
		"run_id":     true,
		"answer":     true,
		"tool_calls": true,
	}
	for field := range raw {
		if !allowed[field] {
			t.Fatalf("response contains unexpected field %q", field)
		}
	}

	// 方案要求不返回 summary、模型名或耗时等调试字段。
	for _, forbidden := range []string{"summary", "model", "duration", "token"} {
		if _, ok := raw[forbidden]; ok {
			t.Fatalf("response contains debug field %q", forbidden)
		}
	}
}

func TestAgentRouteIgnoresQueryString(t *testing.T) {
	// 路由按 Path 精确匹配，查询串不参与匹配。
	handler, _ := newTestHandler(t,
		`{"summary":"摘要"}`,
		`{"action":"answer"}`,
		`{"answer":"答案"}`,
	)

	req := httptest.NewRequest(http.MethodPost, agentPath+"?debug=1", strings.NewReader(`{"question":"问题"}`))
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	handler.serveWithIdentity(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestClassifyAgentErrorUsesRequestContext(t *testing.T) {
	// 工具自身 2 秒预算到期：请求预算仍存活 → 工具失败 502。
	toolDeadline := &agent.StageError{Stage: agent.StageTool, Op: "execute", Err: context.DeadlineExceeded}

	status, code, _ := classifyAgentError(context.Background(), toolDeadline)
	if status != http.StatusBadGateway || code != codeAgentFailed {
		t.Fatalf("live request: status/code = %d/%s, want 502/%s", status, code, codeAgentFailed)
	}

	// 请求预算到期 → 504，即使底层也是 DeadlineExceeded。
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	status, code, _ = classifyAgentError(expired, toolDeadline)
	if status != http.StatusGatewayTimeout || code != codeRequestTimeout {
		t.Fatalf("expired request: status/code = %d/%s, want 504/%s", status, code, codeRequestTimeout)
	}

	// 客户端取消 → 不写响应。
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	status, code, _ = classifyAgentError(canceled, toolDeadline)
	if status != 0 || code != codeRequestCanceled {
		t.Fatalf("canceled request: status/code = %d/%s, want 0/%s", status, code, codeRequestCanceled)
	}

	// llm 超时仍然是 504（请求预算存活也不影响模型层语义）。
	llmTimeout := &agent.StageError{Stage: agent.StageAnalysis, Op: "model", Err: &llm.Error{Code: llm.CodeTimeout}}
	status, code, _ = classifyAgentError(context.Background(), llmTimeout)
	if status != http.StatusGatewayTimeout || code != codeRequestTimeout {
		t.Fatalf("llm timeout: status/code = %d/%s, want 504/%s", status, code, codeRequestTimeout)
	}
}

func TestAgentSlowRequestBodyIsBoundedByRequestTimeout(t *testing.T) {
	logger, buffer := capturedLogger()
	handler, err := newComponentHandler(nil, newFakeConversationStore(), logger, handlerTestConfig(100*time.Millisecond))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	server := httptest.NewServer(http.HandlerFunc(handler.serveWithIdentity))
	t.Cleanup(server.Close)

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// 声明 100 字节 body，只发送 7 字节，然后停在读取响应上。
	_, err = fmt.Fprintf(conn, "POST /agent HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"quest")
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}

	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", response.StatusCode)
	}

	lines := logLines(t, buffer)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if lines[0]["status"] != float64(http.StatusGatewayTimeout) {
		t.Fatalf("log status = %v, want 504", lines[0]["status"])
	}
}

func TestAgentCanceledDuringBodyReadWritesNoResponse(t *testing.T) {
	logger, buffer := capturedLogger()
	handler, err := newComponentHandler(nil, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}

	server := httptest.NewServer(http.HandlerFunc(handler.serveWithIdentity))
	t.Cleanup(server.Close)

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	_, err = fmt.Fprintf(conn, "POST /agent HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"quest")
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	// 让服务端进入 body 读取后再断开连接。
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
		t.Fatalf("log status = %v, want 0 for a canceled request", lines[0]["status"])
	}
	if lines[0]["code"] != codeRequestCanceled {
		t.Fatalf("log code = %v, want %s", lines[0]["code"], codeRequestCanceled)
	}
}

func TestRequestIDFailureDoesNotWaitForUnreadBody(t *testing.T) {
	// request ID 生成失败发生在方法/Content-Type 校验和读 deadline 之前，
	// 必须同样对未消费 body 关闭连接，否则 500 会卡在 net/http 的自动 drain 上。
	logger, _ := capturedLogger()
	handler, err := newComponentHandler(nil, newFakeConversationStore(), logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatalf("newComponentHandler() error = %v, want nil", err)
	}
	handler.newRequestID = func() (string, error) { return "", errors.New("random source failed") }

	server := httptest.NewServer(http.HandlerFunc(handler.serveWithIdentity))
	t.Cleanup(server.Close)

	conn, reader := dialRequest(t, server, "POST /agent HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"que")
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
		t.Fatalf("elapsed = %v, want the 500 without waiting for the body", elapsed)
	}
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.StatusCode)
	}
	if !response.Close {
		t.Fatal("connection = keep-alive, want close when the body was not consumed")
	}

	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("response body is not valid JSON: %v", err)
	}
	if payload.Error.Code != codeInternalError {
		t.Fatalf("error code = %q, want %s", payload.Error.Code, codeInternalError)
	}
}

func TestClassifyAgentFailurePreservesStageOnCancel(t *testing.T) {
	canceled := &agent.StageError{Stage: agent.StageToolDecision, Op: "model", Err: context.Canceled}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// 分支 1：请求 Context 已取消。
	f := classifyAgentFailure(ctx, canceled)
	if f.Status != 0 || f.Code != codeRequestCanceled || f.Stage != string(agent.StageToolDecision) || f.Op != "model" {
		t.Fatalf("ctx-canceled failure = %+v, want canceled with stage/op", f)
	}

	// 分支 2：Context 存活，错误链包含 context.Canceled。
	f = classifyAgentFailure(context.Background(), canceled)
	if f.Status != 0 || f.Code != codeRequestCanceled || f.Stage != string(agent.StageToolDecision) || f.Op != "model" {
		t.Fatalf("wrapped-canceled failure = %+v, want canceled with stage/op", f)
	}

	// 分支 3：LLM 返回 canceled。
	llmCanceled := &agent.StageError{Stage: agent.StageAnalysis, Op: "model", Err: &llm.Error{Code: llm.CodeCanceled}}
	f = classifyAgentFailure(context.Background(), llmCanceled)
	if f.Status != 0 || f.Code != codeRequestCanceled || f.Stage != string(agent.StageAnalysis) || f.Op != "model" {
		t.Fatalf("llm-canceled failure = %+v, want canceled with stage/op", f)
	}

	// 没有 StageError 的普通取消：Stage/Op 允许为空，不伪造。
	f = classifyAgentFailure(context.Background(), context.Canceled)
	if f.Status != 0 || f.Code != codeRequestCanceled || f.Stage != "" || f.Op != "" {
		t.Fatalf("plain-canceled failure = %+v, want empty stage/op", f)
	}
}
