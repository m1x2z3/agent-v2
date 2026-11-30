package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
)

const testAPIKey = "sk-agent-test-key"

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

	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: 2 * time.Second,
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

func TestNewRejectsNilClient(t *testing.T) {
	if _, err := New(context.Background(), nil); err == nil {
		t.Fatal("New() error = nil, want an error")
	}
}

func TestAgentRunSucceeds(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply("```json\n{\"summary\":\"解释结构化输出的价值\"}\n```"),
		chatReply(`{"answer":"结构化输出便于程序校验。"}`),
	)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "  为什么结构化输出便于校验  ")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	if result.Analysis.Summary != "解释结构化输出的价值" {
		t.Fatalf("Summary = %q", result.Analysis.Summary)
	}
	if result.Answer.Answer != "结构化输出便于程序校验。" {
		t.Fatalf("Answer = %q", result.Answer.Answer)
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want exactly 2", got)
	}

	// 第一次请求：system 指令 + 独立的 user 问题。
	first := messagesOf(t, upstream.at(t, 0))
	if len(first) != 2 {
		t.Fatalf("first request messages = %d, want 2", len(first))
	}
	if first[0].Role != llm.RoleSystem {
		t.Fatalf("first message role = %q, want system", first[0].Role)
	}
	if strings.Contains(first[0].Content, "为什么结构化输出便于校验") {
		t.Fatal("question must not be embedded in the system message")
	}
	if first[1].Role != llm.RoleUser || first[1].Content != "为什么结构化输出便于校验" {
		t.Fatalf("user message = %+v, want the trimmed question", first[1])
	}

	// 第二次请求：必须同时携带问题与第一次解析出的摘要。
	second := messagesOf(t, upstream.at(t, 1))
	if len(second) != 2 {
		t.Fatalf("second request messages = %d, want 2", len(second))
	}
	joined := second[1].Content
	if !strings.Contains(joined, "为什么结构化输出便于校验") {
		t.Fatalf("second user message = %q, want the original question", joined)
	}
	if !strings.Contains(joined, "解释结构化输出的价值") {
		t.Fatalf("second user message = %q, want the parsed summary", joined)
	}
	if strings.Contains(second[0].Content, "解释结构化输出的价值") {
		t.Fatal("summary must not be embedded in the system message")
	}
}

func TestAgentRejectsEmptyQuestion(t *testing.T) {
	upstream, client := newFakeUpstream(t, chatReply(`{"summary":"unused"}`))

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	for _, question := range []string{"", "   \n\t "} {
		if _, err := agent.Run(context.Background(), question); !errors.Is(err, ErrEmptyQuestion) {
			t.Fatalf("Run(%q) error = %v, want ErrEmptyQuestion", question, err)
		}
	}
	if got := upstream.count(); got != 0 {
		t.Fatalf("model calls = %d, want 0", got)
	}
}

func TestAgentAnalysisModelError(t *testing.T) {
	upstream, client := newFakeUpstream(t, reply{status: http.StatusInternalServerError, body: `{"error":"boom"}`})

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(context.Background(), "问题")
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
			upstream, client := newFakeUpstream(t, chatReply(tt.content), chatReply(`{"answer":"不该被调用"}`))

			agent, err := New(context.Background(), client)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}

			_, err = agent.Run(context.Background(), "问题")
			stageErr := stageErrorOf(t, err)
			if stageErr.Stage != StageAnalysis || stageErr.Op != opDecode {
				t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnalysis, opDecode)
			}
			if !errors.Is(err, tt.wantsErr) {
				t.Fatalf("error = %v, want it to wrap %v", err, tt.wantsErr)
			}
			if got := upstream.count(); got != 1 {
				t.Fatalf("model calls = %d, want 1 (answer stage must not run)", got)
			}
		})
	}
}

func TestAgentAnswerModelError(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"摘要"}`),
		reply{status: http.StatusUnauthorized, body: `{"error":"nope"}`},
	)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(context.Background(), "问题")
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageAnswer || stageErr.Op != opModel {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnswer, opModel)
	}

	var apiErr *llm.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want it to wrap *llm.Error", err)
	}
	if apiErr.Code != llm.CodeAuth {
		t.Fatalf("llm code = %q, want %q", apiErr.Code, llm.CodeAuth)
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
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
				chatReply(tt.content),
			)

			agent, err := New(context.Background(), client)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}

			_, err = agent.Run(context.Background(), "问题")
			stageErr := stageErrorOf(t, err)
			if stageErr.Stage != StageAnswer || stageErr.Op != opDecode {
				t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageAnswer, opDecode)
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

func TestAgentPropagatesCancellationBeforeRun(t *testing.T) {
	upstream, client := newFakeUpstream(t, chatReply(`{"summary":"不会被用到"}`))

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Eino 会在图级别先发现 ctx 取消，这里只要求 Context 判断能力不被吞掉。
	_, err = agent.Run(ctx, "问题")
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

	client, err := llm.NewClient(llm.Config{
		BaseURL: server.URL + "/v1",
		APIKey:  testAPIKey,
		Model:   "test-model",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient() error = %v", err)
	}

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() {
		_, runErr := agent.Run(ctx, "问题")
		result <- runErr
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the model was never called")
	}
	cancel()

	err = <-result
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
	// 取消后不得执行回答阶段。
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("model calls = %d, want 1", got)
	}
}

func TestAgentReusesChainWithoutStateLeak(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"第一次摘要"}`),
		chatReply(`{"answer":"第一次答案"}`),
		chatReply(`{"summary":"第二次摘要"}`),
		chatReply(`{"answer":"第二次答案"}`),
	)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	first, err := agent.Run(context.Background(), "第一个问题")
	if err != nil {
		t.Fatalf("first Run() error = %v, want nil", err)
	}
	second, err := agent.Run(context.Background(), "第二个问题")
	if err != nil {
		t.Fatalf("second Run() error = %v, want nil", err)
	}

	if first.Analysis.Summary != "第一次摘要" || first.Answer.Answer != "第一次答案" {
		t.Fatalf("first result = %+v", first)
	}
	if second.Analysis.Summary != "第二次摘要" || second.Answer.Answer != "第二次答案" {
		t.Fatalf("second result = %+v", second)
	}

	// 第二次请求（索引 2）只能携带第二个问题，不能残留第一次的内容。
	third := messagesOf(t, upstream.at(t, 2))
	if strings.Contains(third[1].Content, "第一个问题") {
		t.Fatal("second analysis request leaked the previous question")
	}
	if !strings.Contains(third[1].Content, "第二个问题") {
		t.Fatalf("second analysis request = %q, want the new question", third[1].Content)
	}

	fourth := messagesOf(t, upstream.at(t, 3))
	if strings.Contains(fourth[1].Content, "第一次摘要") {
		t.Fatal("second answer request leaked the previous summary")
	}
	if !strings.Contains(fourth[1].Content, "第二次摘要") {
		t.Fatalf("second answer request = %q, want the new summary", fourth[1].Content)
	}
	if got := upstream.count(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
}

func TestAgentErrorsDoNotLeakModelContent(t *testing.T) {
	const marker = "MODEL-RAW-MARKER-should-not-appear"

	upstream, client := newFakeUpstream(t, chatReply(marker+" 这不是 JSON"))

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	_, err = agent.Run(context.Background(), "问题")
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

	// 按 system 消息判断当前阶段，而不是按请求序号，避免并发下串号。
	upstream.responder = func(body []byte) reply {
		var payload struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || len(payload.Messages) == 0 {
			return reply{status: http.StatusBadRequest, body: `{"error":"bad request"}`}
		}
		if payload.Messages[0].Content == analysisSystemPrompt {
			return chatReply(`{"summary":"并发摘要"}`)
		}
		return chatReply(`{"answer":"并发答案"}`)
	}

	agent, err := New(context.Background(), client)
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

			result, err := agent.Run(context.Background(), fmt.Sprintf("问题 %d", i))
			if err != nil {
				errs <- err
				return
			}
			if result.Analysis.Summary != "并发摘要" || result.Answer.Answer != "并发答案" {
				errs <- fmt.Errorf("unexpected result: %+v", result)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent Run() error = %v", err)
	}

	// 每次 Run 恰好两次调用，且并发下互不干扰。
	if got, want := upstream.count(), goroutines*2; got != want {
		t.Fatalf("model calls = %d, want %d", got, want)
	}
}
