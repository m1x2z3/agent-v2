package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

const (
	// maxToolCalls 是一次 Run 中允许执行工具的次数上限。
	maxToolCalls = 6
	// maxToolDecisions 是一次 Run 中允许的 ToolDecision 轮次上限。
	maxToolDecisions = 8
)

// ToolCall 是一次成功执行的工具记录。
//
// Arguments 与 Output 在追加与返回时都会复制，调用方修改不会污染历史记录。
type ToolCall struct {
	ToolName  string
	Arguments json.RawMessage
	Output    json.RawMessage
}

// toolInvoker 是运行时依赖的最小工具接口。
//
// 生产实现是 *tool.Executor（精确白名单 + 严格参数 + 只读实现）；
// 抽象成接口只为让「工具失败」和「工具前取消」可以被确定性测试触发。
type toolInvoker interface {
	Definitions() []tool.Definition
	Invoke(ctx context.Context, name string, arguments json.RawMessage) (tool.Result, error)
}

// ToolLoopRuntime 是分析与最终回答之间的受控决策循环。
//
// 它持有构造后不可变的依赖（模型客户端与工具执行器），所有可变状态都挂在
// runState 上，因此同一个 Agent 可以并发复用。执行权在这里：
// 模型只能提出 ToolDecision，名称必须命中 Executor 白名单，参数由 Executor 独立校验。
type ToolLoopRuntime struct {
	client   *llm.Client
	executor toolInvoker
}

// newToolLoopRuntime 构造运行时；依赖为 nil 时返回错误。
func newToolLoopRuntime(client *llm.Client, executor toolInvoker) (*ToolLoopRuntime, error) {
	if client == nil {
		return nil, fmt.Errorf("agent: tool loop requires an llm client")
	}
	if executor == nil {
		return nil, fmt.Errorf("agent: tool loop requires a tool executor")
	}

	return &ToolLoopRuntime{client: client, executor: executor}, nil
}

// run 执行决策循环，直到模型选择 answer、达到任一上限、或发生错误。
//
// 工具次数上限是正常控制流，不返回错误；未知工具、非法参数与工具失败都立即终止。
func (r *ToolLoopRuntime) run(ctx context.Context, state runState) (runState, error) {
	for {
		// 决策轮次达到上限：不再发起第 9 次决策，直接进入最终回答。
		if state.decisionCount >= maxToolDecisions {
			state.decisionLimitReached = true
			clearScratch(&state)
			return state, nil
		}

		state.stage = StageToolDecision
		state.messages = decisionMessages(
			state.question,
			state.analysis.Summary,
			r.executor.Definitions(),
			state.toolCalls,
			maxToolCalls-len(state.toolCalls),
			maxToolDecisions-state.decisionCount,
		)

		reply, err := chatModel(r.client, ctx, state.model, state.messages)
		if err != nil {
			return state, &StageError{Stage: StageToolDecision, Op: opModel, Err: err}
		}
		if err := addUsage(&state, reply.Usage); err != nil {
			return state, &StageError{Stage: StageToolDecision, Op: opModel, Err: err}
		}
		state.decisionCount++

		decision, err := structuredoutput.DecodeToolDecision(reply.Content)
		if err != nil {
			return state, &StageError{Stage: StageToolDecision, Op: opDecode, Err: err}
		}

		switch decision.Action {
		case structuredoutput.ActionAnswer:
			clearScratch(&state)
			return state, nil

		case structuredoutput.ActionContinue:
			// 不执行工具、不追加记录，仅进入下一轮决策。
			clearScratch(&state)
			continue

		case structuredoutput.ActionCallTool:
			if len(state.toolCalls) >= maxToolCalls {
				// 已达到工具上限：忽略这次意图，不再执行，直接进入最终回答。
				state.toolLimitReached = true
				clearScratch(&state)
				return state, nil
			}

			result, err := r.executor.Invoke(ctx, decision.ToolName, decision.Arguments)
			if err != nil {
				return state, &StageError{Stage: StageTool, Op: opExecute, Err: err}
			}

			state.toolCalls = appendToolCall(state.toolCalls, ToolCall{
				ToolName:  result.ToolName,
				Arguments: cloneRaw(decision.Arguments),
				Output:    cloneRaw(result.Output),
			})
			if len(state.toolCalls) >= maxToolCalls {
				state.toolLimitReached = true
			}

			clearScratch(&state)
			continue

		default:
			// DecodeToolDecision 已经校验过合法取值，这里只是防御。
			return state, &StageError{
				Stage: StageToolDecision,
				Op:    opDecode,
				Err:   fmt.Errorf("%w: unsupported action", structuredoutput.ErrInvalidSemantics),
			}
		}
	}
}

// clearScratch 清理本轮的临时消息与原始输出，避免跨轮污染。
func clearScratch(state *runState) {
	state.messages = nil
	state.content = ""
}

// appendToolCall 追加一条记录，并复制 RawMessage 避免共享底层数组。
func appendToolCall(calls []ToolCall, call ToolCall) []ToolCall {
	copied := call
	copied.Arguments = cloneRaw(call.Arguments)
	copied.Output = cloneRaw(call.Output)

	return append(calls, copied)
}

// cloneRaw 复制 RawMessage；nil 保持 nil。
func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// cloneToolCalls 复制整个记录切片，供 Result 返回。
func cloneToolCalls(calls []ToolCall) []ToolCall {
	if len(calls) == 0 {
		return nil
	}

	cloned := make([]ToolCall, len(calls))
	for i, call := range calls {
		cloned[i] = ToolCall{
			ToolName:  call.ToolName,
			Arguments: cloneRaw(call.Arguments),
			Output:    cloneRaw(call.Output),
		}
	}
	return cloned
}
