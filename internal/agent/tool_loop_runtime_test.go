package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

// toolReply 构造一次工具决策。
func toolReply(name, arguments string) reply {
	return chatReply(fmt.Sprintf(`{"action":"call_tool","tool_name":%q,"arguments":%s}`, name, arguments))
}

// answerDecision 构造一次 answer 决策。
func answerDecision() reply {
	return chatReply(`{"action":"answer"}`)
}

// continueDecision 构造一次 continue 决策。
func continueDecision() reply {
	return chatReply(`{"action":"continue"}`)
}

// toolCallsIn 取最终回答请求里的 user 内容，便于断言工具证据与上限标记。
func finalUserMessage(t *testing.T, upstream *fakeUpstream, index int) string {
	t.Helper()

	messages := messagesOf(t, upstream.at(t, index))
	if len(messages) < 2 {
		t.Fatalf("request %d has %d messages, want 2", index, len(messages))
	}
	return messages[1].Content
}

func TestAgentToolLimitReachedAfterSixCalls(t *testing.T) {
	replies := []reply{chatReply(`{"summary":"连续调用工具"}`)}
	for i := 0; i < maxToolCalls; i++ {
		replies = append(replies, toolReply(tool.NameGetCurrentTime, `{}`))
	}
	replies = append(replies, answerDecision(), chatReply(`{"answer":"答案"}`))

	upstream, client := newFakeUpstream(t, replies...)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	if got := len(result.ToolCalls); got != maxToolCalls {
		t.Fatalf("ToolCalls = %d, want %d", got, maxToolCalls)
	}
	// 分析 + 6 次决策（call_tool）+ 1 次决策（answer）+ 回答。
	if got, want := upstream.count(), 2+maxToolCalls+1; got != want {
		t.Fatalf("model calls = %d, want %d", got, want)
	}

	final := finalUserMessage(t, upstream, upstream.count()-1)
	if !strings.Contains(final, "tool_call_limit_reached") {
		t.Fatalf("final message = %q, want the tool limit marker", final)
	}
	if strings.Contains(final, "decision_limit_reached") {
		t.Fatalf("final message = %q, must not contain the decision limit marker", final)
	}
}

func TestAgentDecisionLimitReachedWithContinues(t *testing.T) {
	replies := []reply{chatReply(`{"summary":"连续决策"}`)}
	for i := 0; i < maxToolCalls; i++ {
		replies = append(replies, toolReply(tool.NameGetCurrentTime, `{}`))
	}
	for i := 0; i < maxToolDecisions-maxToolCalls; i++ {
		replies = append(replies, continueDecision())
	}
	replies = append(replies, chatReply(`{"answer":"答案"}`))

	upstream, client := newFakeUpstream(t, replies...)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	if got := len(result.ToolCalls); got != maxToolCalls {
		t.Fatalf("ToolCalls = %d, want %d", got, maxToolCalls)
	}
	// 分析 1 次 + 决策 maxToolDecisions 次 + 回答 1 次，不得出现第 9 次决策。
	if got, want := upstream.count(), 1+maxToolDecisions+1; got != want {
		t.Fatalf("model calls = %d, want %d", got, want)
	}

	final := finalUserMessage(t, upstream, upstream.count()-1)
	for _, marker := range []string{"tool_call_limit_reached", "decision_limit_reached"} {
		if !strings.Contains(final, marker) {
			t.Fatalf("final message = %q, want marker %q", final, marker)
		}
	}

	// 最后一次请求必须是回答，而不是又一次决策。
	if got := stageOf(t, upstream.at(t, upstream.count()-1)); got != StageAnswer {
		t.Fatalf("last request stage = %s, want %s", got, StageAnswer)
	}
}

func TestAgentIgnoresToolCallAfterToolLimit(t *testing.T) {
	replies := []reply{chatReply(`{"summary":"第 7 次意图"}`)}
	for i := 0; i < maxToolCalls; i++ {
		replies = append(replies, toolReply(tool.NameGetCurrentTime, `{}`))
	}
	// 达到 6 次后模型仍要求工具：必须被忽略，不执行、不记录、不报错。
	replies = append(replies, toolReply(tool.NameGetCurrentTime, `{}`), chatReply(`{"answer":"答案"}`))

	upstream, client := newFakeUpstream(t, replies...)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil: exceeding the tool limit is normal control flow", err)
	}

	if got := len(result.ToolCalls); got != maxToolCalls {
		t.Fatalf("ToolCalls = %d, want %d (the 7th must not be recorded)", got, maxToolCalls)
	}
	// 分析 + 6 次工具决策 + 第 7 次意图 + 回答。
	if got, want := upstream.count(), 1+maxToolCalls+1+1; got != want {
		t.Fatalf("model calls = %d, want %d", got, want)
	}

	final := finalUserMessage(t, upstream, upstream.count()-1)
	if !strings.Contains(final, "tool_call_limit_reached") {
		t.Fatalf("final message = %q, want the tool limit marker", final)
	}
}

func TestAgentDecisionLimitWithoutTools(t *testing.T) {
	replies := []reply{chatReply(`{"summary":"只 continue"}`)}
	for i := 0; i < maxToolDecisions; i++ {
		replies = append(replies, continueDecision())
	}
	replies = append(replies, chatReply(`{"answer":"答案"}`))

	upstream, client := newFakeUpstream(t, replies...)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "问题")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if got := len(result.ToolCalls); got != 0 {
		t.Fatalf("ToolCalls = %d, want 0", got)
	}
	if got, want := upstream.count(), 1+maxToolDecisions+1; got != want {
		t.Fatalf("model calls = %d, want %d", got, want)
	}

	final := finalUserMessage(t, upstream, upstream.count()-1)
	if !strings.Contains(final, "decision_limit_reached") {
		t.Fatalf("final message = %q, want the decision limit marker", final)
	}
	if strings.Contains(final, "tool_call_limit_reached") {
		t.Fatalf("final message = %q, must not contain the tool limit marker", final)
	}
}

func TestAgentSearchToolPath(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"检索项目文档"}`),
		toolReply(tool.NameSearchProjectDocs, `{"query":"Eino"}`),
		answerDecision(),
		chatReply(`{"answer":"agent-v2 用 Go 与 Eino 构建。"}`),
	)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "项目用什么技术栈")
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}

	if len(result.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %d, want 1", len(result.ToolCalls))
	}
	if result.ToolCalls[0].ToolName != tool.NameSearchProjectDocs {
		t.Fatalf("ToolCall.ToolName = %q", result.ToolCalls[0].ToolName)
	}

	var output struct {
		Documents []struct {
			ID      string `json:"id"`
			Title   string `json:"title"`
			Snippet string `json:"snippet"`
		} `json:"documents"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(result.ToolCalls[0].Output, &output); err != nil {
		t.Fatalf("tool output is not valid JSON: %v", err)
	}
	if len(output.Documents) == 0 {
		t.Fatal("documents = 0, want at least one match from the builtin corpus")
	}

	// 工具结果必须进入最终回答的 Prompt。
	final := finalUserMessage(t, upstream, 3)
	if !strings.Contains(final, "agent-v2-overview") {
		t.Fatalf("final message = %q, want the retrieved document id", final)
	}
}

func TestAgentToolInvalidArgumentsFails(t *testing.T) {
	upstream, client := newFakeUpstream(t,
		chatReply(`{"summary":"非法参数"}`),
		toolReply(tool.NameGetCurrentTime, `{"zone":"UTC"}`),
	)

	agent, err := New(context.Background(), client)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	result, err := agent.Run(context.Background(), "问题")
	if err == nil {
		t.Fatal("Run() error = nil, want an argument error")
	}
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageTool || stageErr.Op != opExecute {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageTool, opExecute)
	}
	if !errors.Is(err, tool.ErrInvalidArguments) {
		t.Fatalf("error = %v, want it to wrap tool.ErrInvalidArguments", err)
	}
	if result.ToolCalls != nil {
		t.Fatalf("ToolCalls = %+v, want nil", result.ToolCalls)
	}
	if got := upstream.count(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
}

// fakeInvoker 是确定性的工具执行替身，用于覆盖真实工具走不到的分支。
type fakeInvoker struct {
	invoke func(ctx context.Context) (tool.Result, error)
}

func (f *fakeInvoker) Definitions() []tool.Definition {
	return []tool.Definition{{Name: "fake_tool", Description: "测试替身", ArgumentsSchema: `{}`}}
}

func (f *fakeInvoker) Invoke(ctx context.Context, _ string, _ json.RawMessage) (tool.Result, error) {
	return f.invoke(ctx)
}

// newAgentWithInvoker 用测试替身构造一个运行时，并挂到最小链上。
func newAgentWithInvoker(t *testing.T, client *llm.Client, invoker toolInvoker) *ToolLoopRuntime {
	t.Helper()

	runtime, err := newToolLoopRuntime(client, invoker)
	if err != nil {
		t.Fatalf("newToolLoopRuntime() error = %v, want nil", err)
	}
	return runtime
}

func TestRuntimeToolFailureIsStageError(t *testing.T) {
	_, client := newFakeUpstream(t,
		chatReply(`{"action":"call_tool","tool_name":"fake_tool","arguments":{}}`),
	)
	runtime := newAgentWithInvoker(t, client, &fakeInvoker{
		invoke: func(context.Context) (tool.Result, error) {
			return tool.Result{}, fmt.Errorf("%w: boom", tool.ErrToolFailed)
		},
	})

	state := runState{question: "问题", analysis: structuredoutput.TaskAnalysis{Summary: "摘要"}}
	updated, err := runtime.run(context.Background(), state)

	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageTool || stageErr.Op != opExecute {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageTool, opExecute)
	}
	if !errors.Is(err, tool.ErrToolFailed) {
		t.Fatalf("error = %v, want it to wrap tool.ErrToolFailed", err)
	}
	if updated.toolCalls != nil {
		t.Fatalf("toolCalls = %+v, want nil on failure", updated.toolCalls)
	}
}

func TestRuntimeCancellationBeforeTool(t *testing.T) {
	_, client := newFakeUpstream(t,
		chatReply(`{"action":"call_tool","tool_name":"fake_tool","arguments":{}}`),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runtime := newAgentWithInvoker(t, client, &fakeInvoker{
		invoke: func(toolCtx context.Context) (tool.Result, error) {
			// 模拟工具执行前被取消：父 ctx 取消后子 ctx 立即跟随。
			cancel()
			<-toolCtx.Done()
			return tool.Result{}, toolCtx.Err()
		},
	})

	state := runState{question: "问题", analysis: structuredoutput.TaskAnalysis{Summary: "摘要"}}
	_, err := runtime.run(ctx, state)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
	stageErr := stageErrorOf(t, err)
	if stageErr.Stage != StageTool || stageErr.Op != opExecute {
		t.Fatalf("stage/op = %s/%s, want %s/%s", stageErr.Stage, stageErr.Op, StageTool, opExecute)
	}
}

func TestNewToolLoopRuntimeRejectsNilDependencies(t *testing.T) {
	if _, err := newToolLoopRuntime(nil, &fakeInvoker{}); err == nil {
		t.Fatal("newToolLoopRuntime(nil client) error = nil, want an error")
	}
	if _, err := newToolLoopRuntime(nil, nil); err == nil {
		t.Fatal("newToolLoopRuntime(nil, nil) error = nil, want an error")
	}
}

func TestFormatToolCatalogEmpty(t *testing.T) {
	if got := formatToolCatalog(nil); got != "（当前没有可用工具）" {
		t.Fatalf("formatToolCatalog(nil) = %q", got)
	}
}

func TestFormatToolCallsEmpty(t *testing.T) {
	if got := formatToolCalls(nil); got != "（没有执行过任何工具）" {
		t.Fatalf("formatToolCalls(nil) = %q", got)
	}
}

func TestAnswerMessagesMarkers(t *testing.T) {
	none := answerMessages("问题", "摘要", nil, false, false)
	if strings.Contains(none[1].Content, "_limit_reached") {
		t.Fatalf("no-limit message = %q, want no markers", none[1].Content)
	}

	toolOnly := answerMessages("问题", "摘要", nil, true, false)
	if !strings.Contains(toolOnly[1].Content, "tool_call_limit_reached") {
		t.Fatalf("tool-limit message = %q, want the tool marker", toolOnly[1].Content)
	}
	if strings.Contains(toolOnly[1].Content, "decision_limit_reached") {
		t.Fatalf("tool-limit message = %q, must not contain the decision marker", toolOnly[1].Content)
	}

	both := answerMessages("问题", "摘要", nil, true, true)
	for _, marker := range []string{"tool_call_limit_reached", "decision_limit_reached"} {
		if !strings.Contains(both[1].Content, marker) {
			t.Fatalf("both-limits message = %q, want %q", both[1].Content, marker)
		}
	}
}

func TestToolCallsAreCopied(t *testing.T) {
	original := []ToolCall{{
		ToolName:  "get_current_time",
		Arguments: json.RawMessage(`{}`),
		Output:    json.RawMessage(`{"timezone":"UTC"}`),
	}}

	cloned := cloneToolCalls(original)
	cloned[0].ToolName = "tampered"
	cloned[0].Arguments[0] = 'x'
	cloned[0].Output[0] = 'x'

	if original[0].ToolName != "get_current_time" {
		t.Fatal("cloneToolCalls() shares the name with the original")
	}
	if string(original[0].Arguments) != `{}` || string(original[0].Output) != `{"timezone":"UTC"}` {
		t.Fatalf("cloneToolCalls() shares RawMessage storage: %s / %s", original[0].Arguments, original[0].Output)
	}

	if got := cloneToolCalls(nil); got != nil {
		t.Fatalf("cloneToolCalls(nil) = %+v, want nil", got)
	}
}

func TestRuntimeStagesAreDistinct(t *testing.T) {
	// 防御分支与阶段常量本身的取值固定下来。
	seen := map[Stage]bool{
		StageAnalysis:     true,
		StageToolDecision: true,
		StageTool:         true,
		StageAnswer:       true,
	}
	for stage := range seen {
		if stage == "" {
			t.Fatal("stage constants must not be empty")
		}
	}
	if len(seen) != 4 {
		t.Fatalf("stage constants collide: %v", seen)
	}
}

func TestCloneRawKeepsNil(t *testing.T) {
	if got := cloneRaw(nil); got != nil {
		t.Fatalf("cloneRaw(nil) = %v, want nil", got)
	}
}

func TestNewToolLoopRuntimeRejectsNilExecutor(t *testing.T) {
	_, client := newFakeUpstream(t)

	if _, err := newToolLoopRuntime(client, nil); err == nil {
		t.Fatal("newToolLoopRuntime(client, nil) error = nil, want an error")
	}
}
