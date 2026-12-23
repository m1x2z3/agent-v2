// Package agent 用一张 Eino 无环图组合分析、文档检索、工具决策和草拟分支。
//
// 每个节点只做一件事：构造消息、调用现有 llm.Client、或严格解析结构化输出。
// 中间结果通过显式 runState 在节点之间传递，不使用可变全局字段；模型调用只有
// llm.Client 一条 HTTP 路径。
package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/cloudwego/eino/compose"

	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

// ErrEmptyQuestion 表示输入问题为空：本地校验失败，不发起模型调用。
var ErrEmptyQuestion = errors.New("agent: question must not be empty")

// Stage 标识失败发生在哪一段。
type Stage string

const (
	// StageAnalysis 是分析阶段。
	StageAnalysis Stage = "analysis"
	// StageToolDecision 是决策阶段。
	StageToolDecision Stage = "tool_decision"
	// StageTool 是工具执行阶段。
	StageTool Stage = "tool"
	// StageAnswer 是回答阶段。
	StageAnswer Stage = "answer"
)

// Op 取值。
const (
	opModel   = "model"
	opDecode  = "decode"
	opExecute = "execute"
)

// StageError 给底层错误标注阶段与操作。
//
// Error() 只输出阶段、操作和底层原因，不包含原始模型输出；Unwrap() 保留
// *llm.Error、structuredoutput 的两个哨兵错误以及 Context 错误的判断能力。
type StageError struct {
	Stage Stage
	Op    string
	Err   error
}

// Error 实现 error 接口。
func (e *StageError) Error() string {
	return fmt.Sprintf("agent: %s/%s: %v", e.Stage, e.Op, e.Err)
}

// Unwrap 保留底层错误的判断能力。
func (e *StageError) Unwrap() error { return e.Err }

// Result 是一次 Run 的结果。
//
// ToolCalls 只记录成功执行的工具；失败 Run 不返回部分 Result。
// Usage 汇总本次 Run 内所有成功模型调用的计量；任意一次缺少 usage 时为 nil，
// 不把部分调用拼成看似完整的总量。
type Result struct {
	Analysis  structuredoutput.TaskAnalysis
	Answer    structuredoutput.FinalAnswer
	ToolCalls []ToolCall
	Usage     *llm.Usage
	// DocumentAnswer 仅在文档模式成功（含合法拒答）时非 nil；自动模式不附加文档元数据。
	DocumentAnswer *DocumentAnswer
}

// Agent 持有一张编译后的 Eino 图，可并发复用；入口只选择固定任务类型。
type Agent struct {
	workflow compose.Runnable[workflowInput, workflowOutcome]
}

// runState 是节点之间显式传递的状态。
//
// 所有循环状态都是本次 Run 的副本，不保存在 Agent 或 Runtime 的可变字段里，
// 因此同一个 Agent 可以并发复用。
type runState struct {
	question string
	model    string
	stage    Stage
	messages []llm.Message
	content  string
	analysis structuredoutput.TaskAnalysis

	// 决策循环状态。
	toolCalls            []ToolCall
	decisionCount        int
	toolLimitReached     bool
	decisionLimitReached bool

	// 本次 Run 的 token 计量累计。usageMissing 一旦为 true，
	// 最终 Result.Usage 就返回 nil。
	usage        llm.Usage
	usageCalls   int
	usageMissing bool
}

// 累计 token 计量的稳定错误。
var (
	errUsageOverflow = errors.New("agent: token usage overflow")
	errUsageInvalid  = errors.New("agent: token usage must not be negative")
)

// addUsage 记录一次成功模型调用的计量。
//
// 缺失 usage 时只做标记，不累加；累加前检查非负与 int64 溢出。
// 所有调用都在同一个 runState 副本上累计，因此 Agent 可以并发复用。
func addUsage(state *runState, usage *llm.Usage) error {
	state.usageCalls++
	if usage == nil {
		state.usageMissing = true
		return nil
	}
	if usage.PromptTokens < 0 || usage.CompletionTokens < 0 || usage.TotalTokens < 0 {
		return errUsageInvalid
	}

	totals := []struct {
		current *int64
		delta   int64
	}{
		{&state.usage.PromptTokens, usage.PromptTokens},
		{&state.usage.CompletionTokens, usage.CompletionTokens},
		{&state.usage.TotalTokens, usage.TotalTokens},
	}
	for _, total := range totals {
		if total.delta > math.MaxInt64-*total.current {
			return errUsageOverflow
		}
	}
	for _, total := range totals {
		*total.current += total.delta
	}
	return nil
}

// finalUsage 返回本次 Run 的汇总计量；一次调用都没有或任一次缺失时为 nil。
func finalUsage(state runState) *llm.Usage {
	if state.usageCalls == 0 || state.usageMissing {
		return nil
	}
	usage := state.usage
	return &usage
}

// New 用调用方提供的客户端与执行器编译调用链，不隐式创建工具依赖，也不发起网络请求。
// 任一依赖为 nil 时直接返回错误，不编译链路。
func New(ctx context.Context, client *llm.Client, executor *tool.Executor) (*Agent, error) {
	// 先检查具体指针，避免 typed nil 转成 toolInvoker 接口后绕过 nil 校验。
	if executor == nil {
		return nil, errors.New("agent: executor must not be nil")
	}
	return newAgent(ctx, client, executor, executor)
}

// NewWithMCP 把自动链和固定文档链都接到同一 MCP 分发器。
// 本地 Executor 必须不暴露文档或 Issue，避免生产环境保留旁路。
func NewWithMCP(ctx context.Context, client *llm.Client, local *tool.Executor, mcp *mcpclient.Client, delegation *auth.MCPDelegation) (*Agent, error) {
	dispatcher, err := newMCPToolDispatcher(local, mcp, delegation)
	if err != nil {
		return nil, err
	}
	return newAgent(ctx, client, dispatcher, dispatcher)
}

func newAgent(ctx context.Context, client *llm.Client, automatic, documents toolInvoker) (*Agent, error) {
	if client == nil {
		return nil, errors.New("agent: client must not be nil")
	}
	if automatic == nil || documents == nil {
		return nil, errors.New("agent: tool executor must not be nil")
	}
	runtime, err := newToolLoopRuntime(client, automatic)
	if err != nil {
		return nil, err
	}
	workflow, err := compileWorkflow(ctx, client, documents, runtime)
	if err != nil {
		return nil, err
	}
	return &Agent{workflow: workflow}, nil
}

// Run 执行一次「分析 + 决策 + 回答」。
//
// 无工具成功路径最少调用模型三次（分析、一次 answer 决策、回答）；
// 每次工具调用后还会多一轮决策，模型调用总数受 maxToolDecisions 约束。
func (a *Agent) Run(ctx context.Context, question string) (Result, error) {
	return a.RunWithModel(ctx, question, "")
}

// RunWithModel 使用 Run 快照中的模型执行自动模式；空模型表示沿用客户端启动配置。
func (a *Agent) RunWithModel(ctx context.Context, question, model string) (Result, error) {
	trimmed := strings.TrimSpace(question)
	if trimmed == "" {
		return Result{}, ErrEmptyQuestion
	}
	// 可信身份与执行权限来自调用方 Context；缺失或角色不足时在首次模型调用前拒绝。
	if err := authorizeRun(ctx); err != nil {
		return Result{}, err
	}

	outcome, err := a.workflow.Invoke(ctx, workflowInput{Task: workflowTaskAuto, Question: trimmed, Model: model})
	if err != nil {
		return Result{}, err
	}
	if err := outcome.validate(workflowTaskAuto); err != nil {
		return Result{}, err
	}
	return *outcome.Answered, nil
}

// authorizeRun 检查本次 Agent 执行的可信身份与角色，不查库、不缓存。
// 工具执行前还会由 Executor 重新复查当前账号、成员和角色。
func authorizeRun(ctx context.Context) error {
	if ctx == nil {
		return auth.ErrIdentityContext
	}
	// 请求级取消优先：保留 context.Canceled / DeadlineExceeded 的分类，
	// 不把已取消的请求误报为未认证。
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("agent: run: %w", err)
	}
	if _, err := auth.Authorize(ctx, auth.OperationRunAgent); err != nil {
		return err
	}
	return nil
}

// prepareAnalysis 把用户问题变成分析阶段的消息。
func prepareAnalysis(_ context.Context, question string) (runState, error) {
	return runState{
		question: question,
		stage:    StageAnalysis,
		messages: analysisMessages(question),
	}, nil
}

// callModel 调用一次模型，只保留原始文本，并清理已消费的消息。
func callModel(client *llm.Client) func(context.Context, runState) (runState, error) {
	return func(ctx context.Context, state runState) (runState, error) {
		reply, err := chatModel(client, ctx, state.model, state.messages)
		if err != nil {
			// 保留 *llm.Error 与 Context 错误的判断能力。
			return state, &StageError{Stage: state.stage, Op: opModel, Err: err}
		}
		if err := addUsage(&state, reply.Usage); err != nil {
			return state, &StageError{Stage: state.stage, Op: opModel, Err: err}
		}

		state.content = reply.Content
		state.messages = nil
		return state, nil
	}
}

func chatModel(client *llm.Client, ctx context.Context, model string, messages []llm.Message) (llm.Reply, error) {
	if strings.TrimSpace(model) == "" {
		return client.Chat(ctx, messages)
	}
	return client.ChatWithModel(ctx, model, messages)
}

// parseAnalysis 解析分析阶段的输出。
func parseAnalysis(_ context.Context, state runState) (runState, error) {
	analysis, err := structuredoutput.DecodeTaskAnalysis(state.content)
	if err != nil {
		return state, &StageError{Stage: StageAnalysis, Op: opDecode, Err: err}
	}

	state.analysis = analysis
	state.content = ""
	return state, nil
}

// prepareAnswer 用问题与已解析的摘要构造回答阶段的消息。
func prepareAnswer(_ context.Context, state runState) (runState, error) {
	state.stage = StageAnswer
	state.messages = answerMessages(
		state.question,
		state.analysis.Summary,
		state.toolCalls,
		state.toolLimitReached,
		state.decisionLimitReached,
	)
	return state, nil
}

// parseAnswer 解析回答阶段的输出并产出结果。
func parseAnswer(_ context.Context, state runState) (Result, error) {
	answer, err := structuredoutput.DecodeFinalAnswer(state.content)
	if err != nil {
		return Result{}, &StageError{Stage: StageAnswer, Op: opDecode, Err: err}
	}

	// 与 parseAnalysis 保持一致：消费完原始输出就清空，避免后续改动误用。
	// state 是值传递，这一行在当前链路没有副作用，属于节点契约的一致性。
	state.content = ""

	return Result{
		Analysis:  state.analysis,
		Answer:    answer,
		ToolCalls: cloneToolCalls(state.toolCalls),
		Usage:     finalUsage(state),
	}, nil
}
