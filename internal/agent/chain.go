// Package agent 用 Eino Chain 组合一次「分析 + 回答」的两段模型调用。
//
// 每个节点只做一件事：构造消息、调用现有 llm.Client、或严格解析结构化输出。
// 中间结果通过显式 runState 在节点之间传递，不使用可变全局字段；模型调用只有
// llm.Client 一条 HTTP 路径。
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/compose"

	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
)

// ErrEmptyQuestion 表示输入问题为空：本地校验失败，不发起模型调用。
var ErrEmptyQuestion = errors.New("agent: question must not be empty")

// Stage 标识失败发生在哪一段。
type Stage string

const (
	// StageAnalysis 是分析阶段。
	StageAnalysis Stage = "analysis"
	// StageAnswer 是回答阶段。
	StageAnswer Stage = "answer"
)

// Op 取值。
const (
	opModel  = "model"
	opDecode = "decode"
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
type Result struct {
	Analysis structuredoutput.TaskAnalysis
	Answer   structuredoutput.FinalAnswer
}

// Agent 是编译好的最小调用链，可被多次 Run 复用。
type Agent struct {
	run compose.Runnable[string, Result]
}

// runState 是节点之间显式传递的状态。
type runState struct {
	question string
	stage    Stage
	messages []llm.Message
	content  string
	analysis structuredoutput.TaskAnalysis
}

// New 编译调用链。client 为 nil 时直接返回错误，不编译链路、不发起任何网络请求。
func New(ctx context.Context, client *llm.Client) (*Agent, error) {
	if client == nil {
		return nil, errors.New("agent: client must not be nil")
	}

	run, err := compose.NewChain[string, Result]().
		AppendLambda(compose.InvokableLambda(prepareAnalysis)).
		AppendLambda(compose.InvokableLambda(callModel(client))).
		AppendLambda(compose.InvokableLambda(parseAnalysis)).
		AppendLambda(compose.InvokableLambda(prepareAnswer)).
		AppendLambda(compose.InvokableLambda(callModel(client))).
		AppendLambda(compose.InvokableLambda(parseAnswer)).
		Compile(ctx)
	if err != nil {
		return nil, fmt.Errorf("agent: compile chain: %w", err)
	}

	return &Agent{run: run}, nil
}

// Run 执行一次「分析 + 回答」。成功时恰好调用模型两次。
func (a *Agent) Run(ctx context.Context, question string) (Result, error) {
	trimmed := strings.TrimSpace(question)
	if trimmed == "" {
		return Result{}, ErrEmptyQuestion
	}

	return a.run.Invoke(ctx, trimmed)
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
		reply, err := client.Chat(ctx, state.messages)
		if err != nil {
			// 保留 *llm.Error 与 Context 错误的判断能力。
			return state, &StageError{Stage: state.stage, Op: opModel, Err: err}
		}

		state.content = reply.Content
		state.messages = nil
		return state, nil
	}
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
	state.messages = answerMessages(state.question, state.analysis.Summary)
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

	return Result{Analysis: state.analysis, Answer: answer}, nil
}
