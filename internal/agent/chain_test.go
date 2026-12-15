package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/embedding"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

const testAPIKey = "sk-agent-test-key"

// 决策阶段 system 的前缀，用于按内容区分阶段（决策 system 后面还会拼工具目录）。
const decisionSystemPrefix = "你是一个任务决策器"

// reply 是假上游对第 N 次请求的响应。
type reply struct {
	status int
	body   string
}

// recordedRequest 是一次被记录的上游请求。
type recordedRequest struct {
	method string
	path   string
	body   []byte
}

// fakeUpstream 是按顺序应答的假 OpenAI 兼容上游。
type fakeUpstream struct {
	mu       sync.Mutex
	requests []recordedRequest
	replies  []reply

	// responder 非 nil 时按请求内容决定响应，避免并发下按序号串号。
	responder func(body []byte) reply
}

func newFakeUpstream(t *testing.T, replies ...reply) (*fakeUpstream, *llm.Client) {
	t.Helper()
	return newFakeUpstreamWithTimeout(t, 30*time.Second, replies...)
}

// newFakeUpstreamWithTimeout 允许流程调试单独放宽模型超时，不改变其他测试或生产配置。
func newFakeUpstreamWithTimeout(t *testing.T, timeout time.Duration, replies ...reply) (*fakeUpstream, *llm.Client) {
	t.Helper()

	f := &fakeUpstream{replies: replies}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{method: r.Method, path: r.URL.Path, body: body})
		index := len(f.requests) - 1
		responder := f.responder
		replies := f.replies
		f.mu.Unlock()

		current := reply{status: http.StatusInternalServerError, body: `{"error":"unexpected extra call"}`}
		switch {
		case responder != nil:
			current = responder(body)
		case index < len(replies):
			current = replies[index]
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(current.status)
		_, _ = io.WriteString(w, current.body)
	}))
	t.Cleanup(server.Close)

	// 测试侧超时只用于兜住「请求永远不返回」的情况，不用于验证产品的超时策略：
	// 假上游是纯内存响应，正常耗时 <1ms。放宽到 30s 是为了让用例在调试器断点、
	// 机器卡顿或休眠恢复后仍然有意义；真正的超时行为由 internal/llm 自己的用例覆盖。
	//
	// 流程调试用例可以通过参数放宽超时，不影响其他测试或产品行为。
	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: timeout,
	})
	if err != nil {
		t.Fatalf("llm.NewClient() error = %v, want nil", err)
	}

	return f, client
}

func (f *fakeUpstream) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeUpstream) at(t *testing.T, index int) recordedRequest {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()
	if index >= len(f.requests) {
		t.Fatalf("upstream got %d requests, want at least %d", len(f.requests), index+1)
	}
	return f.requests[index]
}

// chatReply 构造一条 OpenAI 兼容的成功响应。
func chatReply(content string) reply {
	payload, err := json.Marshal(map[string]any{
		"model": "test-model",
		"choices": []map[string]any{
			{"message": map[string]any{"role": "assistant", "content": content}},
		},
	})
	if err != nil {
		panic(err)
	}
	return reply{status: http.StatusOK, body: string(payload)}
}

// chatReplyWithUsage 构造一条带 usage 的成功响应。
func chatReplyWithUsage(content string, prompt, completion int64) reply {
	payload, err := json.Marshal(map[string]any{
		"model": "test-model",
		"choices": []map[string]any{
			{"message": map[string]any{"role": "assistant", "content": content}},
		},
		"usage": map[string]any{
			"prompt_tokens":     prompt,
			"completion_tokens": completion,
			"total_tokens":      prompt + completion,
		},
	})
	if err != nil {
		panic(err)
	}
	return reply{status: http.StatusOK, body: string(payload)}
}

// toolReplyWithUsage 构造一条带 usage 的工具决策响应。
func toolReplyWithUsage(name, arguments string, prompt, completion int64) reply {
	return chatReplyWithUsage(
		fmt.Sprintf(`{"action":"call_tool","tool_name":%q,"arguments":%s}`, name, arguments),
		prompt, completion,
	)
}

// messagesOf 解出请求体里的 messages。
func messagesOf(t *testing.T, req recordedRequest) []llm.Message {
	t.Helper()

	var payload struct {
		Messages []llm.Message `json:"messages"`
	}
	if err := json.Unmarshal(req.body, &payload); err != nil {
		t.Fatalf("request body is not valid JSON: %v", err)
	}
	if len(payload.Messages) == 0 {
		t.Fatal("request has no messages")
	}
	return payload.Messages
}

func stageErrorOf(t *testing.T, err error) *StageError {
	t.Helper()

	if err == nil {
		t.Fatal("error = nil, want an error")
	}
	var stageErr *StageError
	if !errors.As(err, &stageErr) {
		t.Fatalf("error = %T (%v), want *agent.StageError", err, err)
	}
	return stageErr
}

// stageOf 返回一次请求所属的阶段，用于断言三段 Prompt 各自的内容。
func stageOf(t *testing.T, req recordedRequest) Stage {
	t.Helper()

	system := messagesOf(t, req)[0].Content
	switch {
	case system == analysisSystemPrompt:
		return StageAnalysis
	case strings.HasPrefix(system, decisionSystemPrefix):
		return StageToolDecision
	case system == answerSystemPrompt:
		return StageAnswer
	default:
		t.Fatalf("unrecognized system prompt: %.40q", system)
		return ""
	}
}

// questionFrom 从 user 消息里取回原始问题。
func questionFrom(user string) string {
	trimmed := strings.TrimPrefix(user, "用户问题：\n")
	if index := strings.Index(trimmed, "\n\n"); index >= 0 {
		return trimmed[:index]
	}
	return trimmed
}

func TestNewRejectsNilClient(t *testing.T) {
	agent, err := New(context.Background(), nil, newTestExecutor(nil))
	if err == nil || agent != nil {
		t.Fatalf("New() = (%v, %v), want nil Agent and an error", agent, err)
	}
}

func TestNewRejectsNilExecutor(t *testing.T) {
	var typedNil *tool.Executor
	for _, tc := range []struct {
		name     string
		executor *tool.Executor
	}{
		{name: "nil", executor: nil},
		{name: "typed_nil", executor: typedNil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, client := newFakeUpstream(t)
			agent, err := New(context.Background(), client, tc.executor)
			if err == nil || agent != nil {
				t.Fatalf("New() = (%v, %v), want nil Agent and an error", agent, err)
			}
			if got := upstream.count(); got != 0 {
				t.Fatalf("model calls = %d, want 0 for missing dependency", got)
			}
		})
	}
}

func TestNewDoesNotCallModel(t *testing.T) {
	upstream, client := newFakeUpstream(t)
	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil || agent == nil {
		t.Fatalf("New() = (%v, %v), want non-nil Agent and nil error", agent, err)
	}
	if got := upstream.count(); got != 0 {
		t.Fatalf("model calls = %d, want 0 during construction", got)
	}
}

func TestAgentUsesInjectedExecutor(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"检索 Eino 文档"}`),
		toolReply(tool.NameSearchProjectDocs, `{"query":"Eino"}`),
		answerDecision(),
		chatReply(`{"answer":"没有找到文档。"}`),
	)

	// 注入真实 Searcher 和拒绝请求的 HTTP Fake：只有使用传入执行器才会调用它。
	// 不需要数据库，因为身份查询失败后必须停止，不能回退或继续生成回答。
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "private-embedding-response")
	}))
	defer fake.Close()
	searcher := newModelAccessSearcher(t, &store.Store{}, embedding.Config{
		BaseURL: fake.URL, Model: "bge-m3:latest",
		Digest:     "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab",
		Dimensions: 1024, Timeout: time.Second,
	}, time.Minute)
	agent, err := New(context.Background(), client, newTestExecutor(searcher))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	result, err := agent.Run(authedContext(), "查找 Eino 文档")
	var modelErr *embedding.Error
	if !errors.Is(err, tool.ErrToolFailed) || !errors.As(err, &modelErr) || modelErr.Code != embedding.CodeRateLimited {
		t.Fatalf("Run() error = %v, want the injected embedding failure", err)
	}
	if got := upstream.count(); got != 2 || calls.Load() != 1 {
		t.Fatal("injected dependency was ignored or execution continued after failure")
	}
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageTool || stageErr.Op != opExecute || result.ToolCalls != nil || result.Answer.Answer != "" {
		t.Fatal("tool failure lost its stage or returned a partial result")
	}
	if strings.Contains(err.Error(), "private-") {
		t.Fatal("tool error leaked supplier response")
	}
	if !strings.Contains(messagesOf(t, upstream.at(t, 1))[0].Content, tool.NameSearchProjectDocs) {
		t.Fatal("configured search is missing from the trusted catalog")
	}
}

func TestAgentRunSucceeds(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply("```json\n{\"summary\":\"解释结构化输出的价值\"}\n```"),
		chatReply(`{"action":"answer"}`),
		chatReply(`{"answer":"结构化输出便于程序校验。"}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "  为什么结构化输出便于校验  ")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	if result.Analysis.Summary != "解释结构化输出的价值" {
		t.Fatalf("Summary = %q", result.Analysis.Summary)
	}
	if result.Answer.Answer != "结构化输出便于程序校验。" {
		t.Fatalf("Answer = %q", result.Answer.Answer)
	}
	if result.ToolCalls != nil {
		t.Fatalf("ToolCalls = %+v, want nil when no tool was executed", result.ToolCalls)
	}

	// 无工具成功路径：分析 + 一次 answer 决策 + 回答，恰好三次调用。
	if got := upstream.count(); got != 3 {
		t.Fatalf("model calls = %d, want exactly 3", got)
	}

	// 调用 0：分析阶段，system 是分析指令，user 是去空白后的原问题。
	if got := stageOf(t, upstream.at(t, 0)); got != StageAnalysis {
		t.Fatalf("call 0 stage = %s, want %s", got, StageAnalysis)
	}
	analysis := messagesOf(t, upstream.at(t, 0))
	if strings.Contains(analysis[0].Content, "为什么结构化输出便于校验") {
		t.Fatal("question must not be embedded in the analysis system message")
	}
	if analysis[1].Role != llm.RoleUser || analysis[1].Content != "为什么结构化输出便于校验" {
		t.Fatalf("analysis user message = %+v, want the trimmed question", analysis[1])
	}

	// 调用 1：决策阶段，system 带可信工具目录，user 带问题与摘要。
	if got := stageOf(t, upstream.at(t, 1)); got != StageToolDecision {
		t.Fatalf("call 1 stage = %s, want %s", got, StageToolDecision)
	}
	decision := messagesOf(t, upstream.at(t, 1))
	if !strings.Contains(decision[0].Content, tool.NameGetCurrentTime) {
		t.Fatal("decision system message missing the time tool")
	}
	if strings.Contains(decision[0].Content, tool.NameSearchProjectDocs) {
		t.Fatal("time-only executor must not advertise document search")
	}
	if strings.Contains(decision[0].Content, "为什么结构化输出便于校验") {
		t.Fatal("question must not be embedded in the decision system message")
	}
	if strings.Contains(decision[0].Content, "解释结构化输出的价值") {
		t.Fatal("summary must not be embedded in the decision system message")
	}
	if !strings.Contains(decision[1].Content, "为什么结构化输出便于校验") {
		t.Fatalf("decision user message = %q, want the original question", decision[1].Content)
	}
	if !strings.Contains(decision[1].Content, "解释结构化输出的价值") {
		t.Fatalf("decision user message = %q, want the parsed summary", decision[1].Content)
	}
	// 预算必须进提示词：首次决策时工具还剩 6 次、决策还剩 8 轮。
	if !strings.Contains(decision[1].Content, "剩余预算") {
		t.Fatalf("decision user message = %q, want the remaining budget", decision[1].Content)
	}
	if !strings.Contains(decision[1].Content, "工具还可执行 6 次") {
		t.Fatalf("decision user message = %q, want 6 remaining tool calls", decision[1].Content)
	}
	if !strings.Contains(decision[1].Content, "决策还可进行 8 轮") {
		t.Fatalf("decision user message = %q, want 8 remaining decisions", decision[1].Content)
	}
	// system 里必须写明上限规则。
	for _, rule := range []string{"工具最多调用 6 次", "决策最多 8 轮"} {
		if !strings.Contains(decision[0].Content, rule) {
			t.Fatalf("decision system message = %q, want rule %q", decision[0].Content, rule)
		}
	}

	// 调用 2：回答阶段，user 同时携带问题、摘要与「没有工具结果」的说明，且无上限标记。
	if got := stageOf(t, upstream.at(t, 2)); got != StageAnswer {
		t.Fatalf("call 2 stage = %s, want %s", got, StageAnswer)
	}
	finalMessages := messagesOf(t, upstream.at(t, 2))
	if !strings.Contains(finalMessages[1].Content, "为什么结构化输出便于校验") {
		t.Fatalf("answer user message = %q, want the original question", finalMessages[1].Content)
	}
	if !strings.Contains(finalMessages[1].Content, "解释结构化输出的价值") {
		t.Fatalf("answer user message = %q, want the parsed summary", finalMessages[1].Content)
	}
	if !strings.Contains(finalMessages[1].Content, "没有执行过任何工具") {
		t.Fatalf("answer user message = %q, want it to state that no tool ran", finalMessages[1].Content)
	}
	for _, marker := range []string{"tool_call_limit_reached", "decision_limit_reached"} {
		if strings.Contains(finalMessages[1].Content, marker) {
			t.Fatalf("answer user message = %q, must not contain %q", finalMessages[1].Content, marker)
		}
	}
}

func TestAgentRejectsEmptyQuestion(t *testing.T) {
	upstream, client := newFakeUpstream(t, chatReply(`{"summary":"unused"}`))

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	for _, question := range []string{"", "   \n\t "} {
		if _, err := agent.Run(authedContext(), question); !errors.Is(err, ErrEmptyQuestion) {
			t.Fatalf("Run(%q) error = %v, want ErrEmptyQuestion", question, err)
		}
	}
	if got := upstream.count(); got != 0 {
		t.Fatalf("model calls = %d, want 0", got)
	}
}

func TestAgentAnalysisModelError(t *testing.T) {
	upstream, client := newFakeUpstream(t, reply{status: http.StatusInternalServerError, body: `{"error":"boom"}`})

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(authedContext(), "问题")
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageAnalysis || stageErr.Op != opModel {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnalysis, opModel)
	}

	var apiErr *llm.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want it to wrap *llm.Error", err)
	}
	if apiErr.Code != llm.CodeUpstream {
		t.Fatalf("llm code = %q, want %q", apiErr.Code, llm.CodeUpstream)
	}
	if got := upstream.count(); got != 1 {
		t.Fatalf("model calls = %d, want 1", got)
	}
}

func TestAgentAnalysisDecodeError(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantsErr error
	}{
		{name: "not json", content: "我建议用结构化输出", wantsErr: structuredoutput.ErrInvalidJSON},
		{name: "empty summary", content: `{"summary":"   "}`, wantsErr: structuredoutput.ErrInvalidSemantics},
		{name: "unknown field", content: `{"summary":"x","extra":1}`, wantsErr: structuredoutput.ErrInvalidJSON},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, client := newFakeUpstream(t, chatReply(tt.content), chatReply(`{"action":"answer"}`))

			agent, err := New(context.Background(), client, newTestExecutor(nil))
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}

			_, err = agent.Run(authedContext(), "问题")
			stageErr := stageErrorOf(t, err)
			if stageErr.Stage != StageAnalysis || stageErr.Op != opDecode {
				t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnalysis, opDecode)
			}
			if !errors.Is(err, tt.wantsErr) {
				t.Fatalf("error = %v, want it to wrap %v", err, tt.wantsErr)
			}
			if got := upstream.count(); got != 1 {
				t.Fatalf("model calls = %d, want 1", got)
			}
		})
	}
}

func TestAgentDecisionModelError(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"摘要"}`),
		reply{status: http.StatusInternalServerError, body: `{"error":"boom"}`},
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(authedContext(), "问题")
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageToolDecision || stageErr.Op != opModel {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageToolDecision, opModel)
	}

	var apiErr *llm.Error
	if !errors.As(err, &apiErr) || apiErr.Code != llm.CodeUpstream {
		t.Fatalf("error = %v, want it to wrap an upstream *llm.Error", err)
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
}

func TestAgentDecisionDecodeError(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantsErr error
	}{
		{name: "not json", content: "我决定调用工具", wantsErr: structuredoutput.ErrInvalidJSON},
		{name: "missing action", content: `{}`, wantsErr: structuredoutput.ErrInvalidSemantics},
		{name: "answer with tool fields", content: `{"action":"answer","tool_name":"get_current_time"}`, wantsErr: structuredoutput.ErrInvalidSemantics},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, client := newFakeUpstream(t, chatReply(`{"summary":"摘要"}`), chatReply(tt.content))

			agent, err := New(context.Background(), client, newTestExecutor(nil))
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}

			_, err = agent.Run(authedContext(), "问题")
			stageErr := stageErrorOf(t, err)
			if stageErr.Stage != StageToolDecision || stageErr.Op != opDecode {
				t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageToolDecision, opDecode)
			}
			if !errors.Is(err, tt.wantsErr) {
				t.Fatalf("error = %v, want it to wrap %v", err, tt.wantsErr)
			}
			if got := upstream.count(); got != 2 {
				t.Fatalf("model calls = %d, want 2", got)
			}
		})
	}
}

func TestAgentContinueThenAnswer(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"摘要"}`),
		chatReply(`{"action":"continue"}`),
		chatReply(`{"action":"answer"}`),
		chatReply(`{"answer":"答案"}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if result.ToolCalls != nil {
		t.Fatalf("ToolCalls = %+v, want nil: continue must not record a tool call", result.ToolCalls)
	}

	// 分析 + 两次决策（continue、answer）+ 回答。
	if got := upstream.count(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
	if got := stageOf(t, upstream.at(t, 1)); got != StageToolDecision {
		t.Fatalf("call 1 stage = %s, want %s", got, StageToolDecision)
	}
	if got := stageOf(t, upstream.at(t, 2)); got != StageToolDecision {
		t.Fatalf("call 2 stage = %s, want %s", got, StageToolDecision)
	}
	if got := stageOf(t, upstream.at(t, 3)); got != StageAnswer {
		t.Fatalf("call 3 stage = %s, want %s", got, StageAnswer)
	}

	finalMessages := messagesOf(t, upstream.at(t, 3))
	if strings.Contains(finalMessages[1].Content, "tool_call_limit_reached") {
		t.Fatal("continue must not set a limit marker")
	}
}

func TestAgentExecutesToolOnce(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"查询上海时间"}`),
		chatReply(`{"action":"call_tool","tool_name":"get_current_time","arguments":{"timezone":"Asia/Shanghai"}}`),
		chatReply(`{"action":"answer"}`),
		chatReply(`{"answer":"上海现在是 18 点。"}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "上海现在几点")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	if len(result.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %d, want 1", len(result.ToolCalls))
	}
	call := result.ToolCalls[0]
	if call.ToolName != tool.NameGetCurrentTime {
		t.Fatalf("ToolCall.ToolName = %q, want %q", call.ToolName, tool.NameGetCurrentTime)
	}
	if string(call.Arguments) != `{"timezone":"Asia/Shanghai"}` {
		t.Fatalf("ToolCall.Arguments = %s, want the model-provided arguments", call.Arguments)
	}

	var output map[string]any
	if err := json.Unmarshal(call.Output, &output); err != nil {
		t.Fatalf("ToolCall.Output is not valid JSON: %v", err)
	}
	if output["timezone"] != "Asia/Shanghai" {
		t.Fatalf("output timezone = %v, want Asia/Shanghai", output["timezone"])
	}

	// 分析 + 决策（call_tool）+ 决策（answer）+ 回答。
	if got := upstream.count(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}

	// 工具之后的决策请求必须携带上一条工具结果，并且预算相应减少。
	secondDecision := messagesOf(t, upstream.at(t, 2))
	if !strings.Contains(secondDecision[1].Content, "工具还可执行 5 次") {
		t.Fatalf("second decision = %q, want the budget to drop to 5 tool calls", secondDecision[1].Content)
	}
	if !strings.Contains(secondDecision[1].Content, "get_current_time") {
		t.Fatalf("decision user message = %q, want the executed tool name", secondDecision[1].Content)
	}
	if !strings.Contains(secondDecision[1].Content, "Asia/Shanghai") {
		t.Fatalf("decision user message = %q, want the tool output", secondDecision[1].Content)
	}

	// 最终回答也携带同一条工具结果。
	finalMessages := messagesOf(t, upstream.at(t, 3))
	if !strings.Contains(finalMessages[1].Content, tool.NameGetCurrentTime) {
		t.Fatalf("answer user message = %q, want the tool name", finalMessages[1].Content)
	}
	if !strings.Contains(finalMessages[1].Content, "Asia/Shanghai") {
		t.Fatalf("answer user message = %q, want the tool output", finalMessages[1].Content)
	}
}

func TestAgentUnknownToolFails(t *testing.T) {
	for name, decision := range map[string]string{
		"unknown":         `{"action":"call_tool","tool_name":"rm_rf","arguments":{}}`,
		"create":          `{"action":"call_tool","tool_name":"create_issue","arguments":{"title":"test","description":"body","kind":"bug"}}`,
		"forged approval": `{"action":"call_tool","tool_name":"create_issue","arguments":{"approved":true}}`,
	} {
		t.Run(name, func(t *testing.T) { checkAgentUnknownTool(t, decision) })
	}
}

func checkAgentUnknownTool(t *testing.T, decision string) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"摘要"}`),
		chatReply(decision),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err == nil {
		t.Fatal("Run() error = nil, want an unknown-tool error")
	}
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageTool || stageErr.Op != opExecute {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageTool, opExecute)
	}
	if !errors.Is(err, tool.ErrUnknownTool) {
		t.Fatal("expected tool.ErrUnknownTool")
	}
	if result.ToolCalls != nil {
		t.Fatal("an unknown tool must not be recorded")
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
}

func TestAgentAnswerModelError(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"摘要"}`),
		chatReply(`{"action":"answer"}`),
		reply{status: http.StatusInternalServerError, body: `{"error":"boom"}`},
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(authedContext(), "问题")
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageAnswer || stageErr.Op != opModel {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnswer, opModel)
	}

	var apiErr *llm.Error
	if !errors.As(err, &apiErr) || apiErr.Code != llm.CodeUpstream {
		t.Fatalf("error = %v, want it to wrap an upstream *llm.Error", err)
	}
	if got := upstream.count(); got != 3 {
		t.Fatalf("model calls = %d, want 3", got)
	}
}

func TestAgentAnswerDecodeError(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantsErr error
	}{
		{name: "not json", content: "这不是 JSON", wantsErr: structuredoutput.ErrInvalidJSON},
		{name: "empty answer", content: `{"answer":""}`, wantsErr: structuredoutput.ErrInvalidSemantics},
		{name: "unknown field", content: `{"answer":"x","extra":1}`, wantsErr: structuredoutput.ErrInvalidJSON},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, client := newFakeUpstream(t,
				chatReply(`{"summary":"摘要"}`),
				chatReply(`{"action":"answer"}`),
				chatReply(tt.content),
			)

			agent, err := New(context.Background(), client, newTestExecutor(nil))
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}

			_, err = agent.Run(authedContext(), "问题")
			stageErr := stageErrorOf(t, err)
			if stageErr.Stage != StageAnswer || stageErr.Op != opDecode {
				t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnswer, opDecode)
			}
			if !errors.Is(err, tt.wantsErr) {
				t.Fatalf("error = %v, want it to wrap %v", err, tt.wantsErr)
			}
			if got := upstream.count(); got != 3 {
				t.Fatalf("model calls = %d, want 3", got)
			}
		})
	}
}

func TestAgentPropagatesCancellationBeforeRun(t *testing.T) {
	upstream, client := newFakeUpstream(t, chatReply(`{"summary":"不会被用到"}`))

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Eino 会在图级别先发现 ctx 取消，这里只要求 Context 判断能力不被吞掉。
	_, err = agent.Run(withTestIdentity(ctx), "问题")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
	if got := upstream.count(); got != 0 {
		t.Fatalf("model calls = %d, want 0", got)
	}
}

func TestAgentStopsAfterCancellationDuringFirstModel(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var calls int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		once.Do(func() { close(started) })
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	// 这条用例验证取消，不验证超时：给足够的余量，避免卡顿时先触发超时。
	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient() error = %v, want nil", err)
	}

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() {
		_, runErr := agent.Run(withTestIdentity(ctx), "问题")
		result <- runErr
	}()

	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the model was never called")
	}
	cancel()

	err = <-result
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
	// 取消后不得进入决策与回答阶段。
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("model calls = %d, want 1", got)
	}
}

func TestAgentReusesChainWithoutStateLeak(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"第一次摘要"}`),
		chatReply(`{"action":"answer"}`),
		chatReply(`{"answer":"第一次答案"}`),
		chatReply(`{"summary":"第二次摘要"}`),
		chatReply(`{"action":"answer"}`),
		chatReply(`{"answer":"第二次答案"}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	first, err := agent.Run(authedContext(), "第一个问题")
	if err != nil {
		t.Fatalf("first Run() error = %v, want nil", err)
	}
	second, err := agent.Run(authedContext(), "第二个问题")
	if err != nil {
		t.Fatalf("second Run() error = %v, want nil", err)
	}

	if first.Analysis.Summary != "第一次摘要" || first.Answer.Answer != "第一次答案" {
		t.Fatalf("first result = %+v", first)
	}
	if second.Analysis.Summary != "第二次摘要" || second.Answer.Answer != "第二次答案" {
		t.Fatalf("second result = %+v", second)
	}

	// 第二次 Run 的三段请求都只能携带第二个问题与第二次摘要。
	for _, index := range []int{3, 4, 5} {
		messages := messagesOf(t, upstream.at(t, index))
		if strings.Contains(messages[1].Content, "第一个问题") {
			t.Fatalf("request %d leaked the previous question", index)
		}
		if strings.Contains(messages[1].Content, "第一次摘要") {
			t.Fatalf("request %d leaked the previous summary", index)
		}
	}
	if !strings.Contains(messagesOf(t, upstream.at(t, 3))[1].Content, "第二个问题") {
		t.Fatal("second analysis request missing the new question")
	}
	if !strings.Contains(messagesOf(t, upstream.at(t, 5))[1].Content, "第二次摘要") {
		t.Fatal("second answer request missing the new summary")
	}
	if got := upstream.count(); got != 6 {
		t.Fatalf("model calls = %d, want 6", got)
	}
}

func TestAgentErrorsDoNotLeakModelContent(t *testing.T) {
	const marker = "MODEL-RAW-MARKER-should-not-appear"

	upstream, client := newFakeUpstream(t, chatReply(marker+" 这不是 JSON"))

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(authedContext(), "问题")
	if err == nil {
		t.Fatal("Run() error = nil, want an error")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("error = %q, must not include raw model content", err)
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("error = %q, must not include the API key", err)
	}
	if got := upstream.count(); got != 1 {
		t.Fatalf("model calls = %d, want 1", got)
	}
}

func TestAgentConcurrentRunsAreIsolated(t *testing.T) {
	upstream, client := newFakeUpstream(t)

	// 按 system 消息判断阶段，并回显本请求的问题，证明状态不跨 Run 污染。
	upstream.responder = func(body []byte) reply {
		var payload struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || len(payload.Messages) < 2 {
			return reply{status: http.StatusBadRequest, body: `{"error":"bad request"}`}
		}

		system := payload.Messages[0].Content
		switch {
		case system == analysisSystemPrompt:
			return chatReply(fmt.Sprintf(`{"summary":"摘要:%s"}`, payload.Messages[1].Content))
		case strings.HasPrefix(system, decisionSystemPrefix):
			return chatReply(`{"action":"answer"}`)
		default:
			return chatReply(fmt.Sprintf(`{"answer":"答案:%s"}`, questionFrom(payload.Messages[1].Content)))
		}
	}

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	const goroutines = 8

	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			question := fmt.Sprintf("问题 %d", i)

			result, err := agent.Run(authedContext(), question)
			if err != nil {
				errs <- err
				return
			}
			if result.Analysis.Summary != "摘要:"+question {
				errs <- fmt.Errorf("summary = %q, want %q", result.Analysis.Summary, "摘要:"+question)
				return
			}
			if result.Answer.Answer != "答案:"+question {
				errs <- fmt.Errorf("answer = %q, want %q", result.Answer.Answer, "答案:"+question)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent Run() error = %v", err)
	}

	// 每次 Run 三次调用（分析、决策、回答），并发下互不干扰。
	if got, want := upstream.count(), goroutines*3; got != want {
		t.Fatalf("model calls = %d, want %d", got, want)
	}
}

// TestAgentEndToEndToolLoop 用一次真实 Run 串起整条新增链路：
// 结构化决策解码 -> 运行时循环（continue + 两次工具）-> Executor 白名单与参数校验
// -> 两次时间工具 -> 工具证据累积 -> 最终回答解析。
// 文档搜索的完整 Agent/Run 联合回归在本阶段第 3 步补充。
func TestAgentEndToEndToolLoop(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"查询两个时区的时间"}`),
		chatReply(`{"action":"continue"}`),
		chatReply(`{"action":"call_tool","tool_name":"get_current_time","arguments":{"timezone":"Asia/Shanghai"}}`),
		chatReply(`{"action":"call_tool","tool_name":"get_current_time","arguments":{"timezone":"UTC"}}`),
		chatReply(`{"action":"answer"}`),
		chatReply(`{"answer":"已查询上海和 UTC 时间。"}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "请查询上海和 UTC 当前时间")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	// 分析 + continue + 两次工具 + answer + 回答 = 6 次模型调用。
	if got := upstream.count(); got != 6 {
		t.Fatalf("model calls = %d, want 6", got)
	}

	// 结果解析与记录。
	if result.Analysis.Summary != "查询两个时区的时间" {
		t.Fatalf("Summary = %q", result.Analysis.Summary)
	}
	if result.Answer.Answer != "已查询上海和 UTC 时间。" {
		t.Fatalf("Answer = %q", result.Answer.Answer)
	}
	if len(result.ToolCalls) != 2 {
		t.Fatalf("ToolCalls = %d, want 2", len(result.ToolCalls))
	}

	// 第一个工具：参数由模型给出，时区生效，时间是合法 RFC3339。
	timeCall := result.ToolCalls[0]
	if timeCall.ToolName != tool.NameGetCurrentTime {
		t.Fatalf("ToolCalls[0].ToolName = %q", timeCall.ToolName)
	}
	if string(timeCall.Arguments) != `{"timezone":"Asia/Shanghai"}` {
		t.Fatalf("ToolCalls[0].Arguments = %s", timeCall.Arguments)
	}

	var timeOutput struct {
		Timezone    string `json:"timezone"`
		CurrentTime string `json:"current_time"`
	}
	if err := json.Unmarshal(timeCall.Output, &timeOutput); err != nil {
		t.Fatalf("time output is not valid JSON: %v", err)
	}
	if timeOutput.Timezone != "Asia/Shanghai" {
		t.Fatalf("timezone = %q, want Asia/Shanghai", timeOutput.Timezone)
	}
	if _, err := time.Parse(time.RFC3339, timeOutput.CurrentTime); err != nil {
		t.Fatalf("current_time = %q, want RFC3339: %v", timeOutput.CurrentTime, err)
	}

	// 第二次工具调用使用不同参数，结果不能复用上一次的时区。
	secondCall := result.ToolCalls[1]
	if secondCall.ToolName != tool.NameGetCurrentTime || string(secondCall.Arguments) != `{"timezone":"UTC"}` {
		t.Fatal("second tool call changed")
	}
	if json.Unmarshal(secondCall.Output, &timeOutput) != nil || timeOutput.Timezone != "UTC" {
		t.Fatal("second output did not use UTC")
	}
	if _, err := time.Parse(time.RFC3339, timeOutput.CurrentTime); err != nil {
		t.Fatal("second output has invalid timestamp")
	}

	// 证据累积：第二次工具后的决策要看到第一个工具结果，最后一次决策要看到两条。
	afterFirstTool := messagesOf(t, upstream.at(t, 3))[1].Content
	if !strings.Contains(afterFirstTool, tool.NameGetCurrentTime) || !strings.Contains(afterFirstTool, "Asia/Shanghai") {
		t.Fatalf("decision after first tool = %q, want the first tool evidence", afterFirstTool)
	}
	if strings.Contains(afterFirstTool, `"timezone":"UTC"`) {
		t.Fatalf("decision after first tool = %q, must not contain the second tool yet", afterFirstTool)
	}

	lastDecision := messagesOf(t, upstream.at(t, 4))[1].Content
	for _, want := range []string{tool.NameGetCurrentTime, `"timezone":"Asia/Shanghai"`, `"timezone":"UTC"`} {
		if !strings.Contains(lastDecision, want) {
			t.Fatalf("last decision = %q, want %q", lastDecision, want)
		}
	}

	// 最终回答携带两条工具结果，且没有上限标记。
	final := messagesOf(t, upstream.at(t, 5))[1].Content
	for _, want := range []string{tool.NameGetCurrentTime, `"timezone":"Asia/Shanghai"`, `"timezone":"UTC"`} {
		if !strings.Contains(final, want) {
			t.Fatalf("final message = %q, want %q", final, want)
		}
	}
	for _, marker := range []string{"tool_call_limit_reached", "decision_limit_reached"} {
		if strings.Contains(final, marker) {
			t.Fatalf("final message = %q, must not contain %q", final, marker)
		}
	}

	// 顺序与阶段也必须对得上。
	wantStages := []Stage{StageAnalysis, StageToolDecision, StageToolDecision, StageToolDecision, StageToolDecision, StageAnswer}
	for i, want := range wantStages {
		if got := stageOf(t, upstream.at(t, i)); got != want {
			t.Fatalf("call %d stage = %s, want %s", i, got, want)
		}
	}
}

// TestAgentRejectsAmbiguousDecision 确认 jsonstrict 的重复 key 保护在整条链上生效：
// 歧义决策必须在解码阶段失败，绝不会执行工具。
func TestAgentRejectsAmbiguousDecision(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"歧义决策"}`),
		chatReply(`{"action":"answer","action":"call_tool","tool_name":"get_current_time","arguments":{}}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err == nil {
		t.Fatal("Run() error = nil, want a decode error")
	}

	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageToolDecision || stageErr.Op != opDecode {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageToolDecision, opDecode)
	}
	if !errors.Is(err, structuredoutput.ErrInvalidJSON) {
		t.Fatalf("error = %v, want ErrInvalidJSON", err)
	}
	if !strings.Contains(err.Error(), "duplicate object key") {
		t.Fatalf("error = %q, want it to report the duplicate key", err)
	}
	if result.ToolCalls != nil {
		t.Fatalf("ToolCalls = %+v, want nil: an ambiguous decision must not execute tools", result.ToolCalls)
	}
	// 分析 + 一次决策，之后不再有调用。
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
}

func TestAgentRejectsCaseVariantDecision(t *testing.T) {
	// {"action":"answer","Action":"call_tool"} 曾会绕过重复 key 检查并真的执行工具。
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"大小写歧义"}`),
		chatReply(`{"action":"answer","Action":"call_tool","tool_name":"get_current_time","arguments":{}}`),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err == nil {
		t.Fatal("Run() error = nil, want a decode error")
	}

	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageToolDecision || stageErr.Op != opDecode {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageToolDecision, opDecode)
	}
	if !errors.Is(err, structuredoutput.ErrInvalidJSON) {
		t.Fatalf("error = %v, want ErrInvalidJSON", err)
	}
	if !strings.Contains(err.Error(), "unknown object field") {
		t.Fatalf("error = %q, want it to report the non-exact field name", err)
	}
	if result.ToolCalls != nil {
		t.Fatalf("ToolCalls = %+v, want nil: the ambiguous decision must not execute tools", result.ToolCalls)
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
}

func TestAgentAggregatesUsageAcrossModelCalls(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReplyWithUsage(`{"summary":"摘要"}`, 10, 5),
		chatReplyWithUsage(`{"action":"answer"}`, 20, 10),
		chatReplyWithUsage(`{"answer":"最终答案"}`, 30, 20),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if got := upstream.count(); got != 3 {
		t.Fatalf("model calls = %d, want 3", got)
	}
	if result.Usage == nil {
		t.Fatal("Usage = nil, want the aggregated usage")
	}
	want := llm.Usage{PromptTokens: 60, CompletionTokens: 35, TotalTokens: 95}
	if *result.Usage != want {
		t.Fatalf("Usage = %+v, want %+v", *result.Usage, want)
	}
}

func TestAgentAggregatesUsageWithToolCalls(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReplyWithUsage(`{"summary":"摘要"}`, 10, 5),
		toolReplyWithUsage(tool.NameGetCurrentTime, `{}`, 20, 10),
		chatReplyWithUsage(`{"action":"answer"}`, 30, 15),
		chatReplyWithUsage(`{"answer":"最终答案"}`, 40, 20),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if got := upstream.count(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %d, want 1", len(result.ToolCalls))
	}
	if result.Usage == nil {
		t.Fatal("Usage = nil, want the aggregated usage")
	}
	want := llm.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}
	if *result.Usage != want {
		t.Fatalf("Usage = %+v, want %+v", *result.Usage, want)
	}
}

func TestAgentMissingUsageReturnsNil(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReplyWithUsage(`{"summary":"摘要"}`, 10, 5),
		chatReply(`{"action":"answer"}`), // 缺少 usage
		chatReplyWithUsage(`{"answer":"最终答案"}`, 30, 20),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(authedContext(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if got := upstream.count(); got != 3 {
		t.Fatalf("model calls = %d, want 3", got)
	}
	if result.Usage != nil {
		t.Fatalf("Usage = %+v, want nil when any call lacks usage", *result.Usage)
	}
}

func TestAgentUsageOverflowFails(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReplyWithUsage(`{"summary":"摘要"}`, math.MaxInt64, 0),
		chatReplyWithUsage(`{"action":"answer"}`, 1, 0),
	)

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(authedContext(), "问题")
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageToolDecision || stageErr.Op != opModel {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageToolDecision, opModel)
	}
	if !errors.Is(err, errUsageOverflow) {
		t.Fatalf("error = %v, want errUsageOverflow", err)
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
}

func TestAgentConcurrentUsageIsolation(t *testing.T) {
	upstream, client := newFakeUpstream(t)

	// 每个 Run 的三次调用都按问题里的数字给出 usage，串值会立刻暴露。
	upstream.responder = func(body []byte) reply {
		var payload struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || len(payload.Messages) < 2 {
			return reply{status: http.StatusBadRequest, body: `{"error":"bad request"}`}
		}

		system := payload.Messages[0].Content
		var question string
		if system == analysisSystemPrompt {
			question = payload.Messages[1].Content
		} else {
			question = questionFrom(payload.Messages[1].Content)
		}

		var index int64
		if _, err := fmt.Sscanf(question, "问题 %d", &index); err != nil {
			return reply{status: http.StatusBadRequest, body: `{"error":"bad question"}`}
		}

		switch {
		case system == analysisSystemPrompt:
			return chatReplyWithUsage(fmt.Sprintf(`{"summary":"摘要:%s"}`, question), index, index)
		case strings.HasPrefix(system, decisionSystemPrefix):
			return chatReplyWithUsage(`{"action":"answer"}`, index, index)
		default:
			return chatReplyWithUsage(fmt.Sprintf(`{"answer":"答案:%s"}`, question), index, index)
		}
	}

	agent, err := New(context.Background(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	const goroutines = 8
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			question := fmt.Sprintf("问题 %d", i)
			result, err := agent.Run(authedContext(), question)
			if err != nil {
				errs <- err
				return
			}

			want := llm.Usage{
				PromptTokens:     3 * int64(i),
				CompletionTokens: 3 * int64(i),
				TotalTokens:      6 * int64(i),
			}
			if result.Usage == nil || *result.Usage != want {
				errs <- fmt.Errorf("question %q usage = %+v, want %+v", question, result.Usage, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent Run() error = %v", err)
	}
}
