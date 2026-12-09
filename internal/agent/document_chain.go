package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/cloudwego/eino/compose"

	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

// documentRunState 只保存本次文档执行的数据；复用 runState 的模型调用和计量，
// 但不运行工具决策循环，也不将查询、证据或中间答案保存在 Agent 共享字段中。
type documentRunState struct {
	runState
	query    string
	evidence tool.SearchOutput
}

// RunDocuments 固定执行分析和一次文档搜索；无候选直接拒答，否则再调用一次回答模型。
// 与 Run 分开入口，避免改变现有自动工具模式；任何错误都不返回部分结果。
func (a *Agent) RunDocuments(ctx context.Context, question string) (Result, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return Result{}, ErrEmptyQuestion
	}
	// 文档模式同样要求可信身份与执行权限；检索工具内部还会检查当前角色和版本外发许可。
	if err := authorizeRun(ctx); err != nil {
		return Result{}, err
	}
	result, err := a.documents.Invoke(ctx, question)
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// compileDocumentChain 只装配节点，不发起 I/O；依赖已由 New 校验。
// 复用既有工具接口以覆盖取消和故障，不新增模型接口或公共测试注入入口。
func compileDocumentChain(ctx context.Context, client *llm.Client, executor toolInvoker) (compose.Runnable[string, Result], error) {
	return compose.NewChain[string, Result]().
		AppendLambda(compose.InvokableLambda(analyzeDocumentQuestion(client))).
		AppendLambda(compose.InvokableLambda(searchDocumentEvidence(executor))).
		AppendLambda(compose.InvokableLambda(answerDocumentQuestion(client))).
		Compile(ctx)
}

func analyzeDocumentQuestion(client *llm.Client) func(context.Context, string) (documentRunState, error) {
	return func(ctx context.Context, question string) (documentRunState, error) {
		if err := ctx.Err(); err != nil {
			return documentRunState{}, &StageError{Stage: StageAnalysis, Op: opModel, Err: err}
		}
		state, err := callModel(client)(ctx, runState{
			question: question, stage: StageAnalysis, messages: documentAnalysisMessages(question),
		})
		if err != nil {
			return documentRunState{}, err
		}
		if err := ctx.Err(); err != nil {
			return documentRunState{}, &StageError{Stage: StageAnalysis, Op: opModel, Err: err}
		}
		analysis, err := parseDocumentAnalysis(state.content)
		if err != nil {
			return documentRunState{}, err
		}
		state.analysis = structuredoutput.TaskAnalysis{Summary: analysis.Summary}
		state.content = ""
		return documentRunState{runState: state, query: analysis.SearchQuery}, nil
	}
}

func searchDocumentEvidence(executor toolInvoker) func(context.Context, documentRunState) (documentRunState, error) {
	return func(ctx context.Context, state documentRunState) (documentRunState, error) {
		if err := ctx.Err(); err != nil {
			return documentRunState{}, &StageError{Stage: StageTool, Op: opExecute, Err: err}
		}
		// 工具名称由程序固定，模型只能生成已校验的查询；结构化编码避免把查询拼成 JSON 指令。
		arguments, err := json.Marshal(struct {
			Query string `json:"query"`
		}{Query: state.query})
		if err != nil {
			return documentRunState{}, &StageError{
				Stage: StageTool, Op: opExecute, Err: errors.New("agent: search arguments could not be encoded"),
			}
		}
		result, err := executor.Invoke(ctx, tool.NameSearchProjectDocs, arguments)
		if err != nil {
			return documentRunState{}, &StageError{Stage: StageTool, Op: opExecute, Err: err}
		}
		if err := ctx.Err(); err != nil {
			return documentRunState{}, &StageError{Stage: StageTool, Op: opExecute, Err: err}
		}
		// 先保存工具实际返回的快照，再从同一份 JSON 解析证据。不能重新查库或使用裁剪前候选，
		// 否则会允许模型引用没有看到的片段；空结果和损坏结果也必须在这里区分。
		state.toolCalls = appendToolCall(nil, ToolCall{
			ToolName: tool.NameSearchProjectDocs, Arguments: arguments, Output: result.Output,
		})
		evidence, err := decodeDocumentEvidence(state.toolCalls[0].Output)
		if err != nil {
			return documentRunState{}, err
		}
		state.evidence = evidence
		state.query = ""
		return state, nil
	}
}

func answerDocumentQuestion(client *llm.Client) func(context.Context, documentRunState) (Result, error) {
	return func(ctx context.Context, state documentRunState) (Result, error) {
		if err := ctx.Err(); err != nil {
			return Result{}, &StageError{Stage: StageAnswer, Op: opExecute, Err: err}
		}
		var (
			answer structuredoutput.FinalAnswer
			meta   DocumentAnswer
		)
		if len(state.evidence.Documents) == 0 {
			// 空候选是正常业务结果，不浪费一次回答调用；Usage 只包含已经完成的分析调用。
			answer, meta = noDocumentResults()
		} else {
			state.stage = StageAnswer
			state.messages = documentAnswerMessages(state.question, state.analysis.Summary, state.toolCalls)
			updated, err := callModel(client)(ctx, state.runState)
			if err != nil {
				return Result{}, err
			}
			state.runState = updated
			if err := ctx.Err(); err != nil {
				return Result{}, &StageError{Stage: StageAnswer, Op: opModel, Err: err}
			}
			answer, meta, err = resolveDocumentAnswer(state.content, state.evidence)
			if err != nil {
				return Result{}, err
			}
			state.content = ""
		}
		// 所有节点继承同一个父预算；本地校验结束后也不能把已取消的请求包装成成功。
		if err := ctx.Err(); err != nil {
			return Result{}, &StageError{Stage: StageAnswer, Op: opValidate, Err: err}
		}
		return Result{
			Analysis: state.analysis, Answer: answer, DocumentAnswer: &meta,
			ToolCalls: cloneToolCalls(state.toolCalls), Usage: finalUsage(state.runState),
		}, nil
	}
}
