package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/compose"

	"agent-v2/internal/llm"
)

const (
	workflowTaskAuto       = "auto"
	workflowTaskDocuments  = "documents"
	workflowTaskIssueDraft = "issue_draft"
)

// 图节点名只在这里定义；注册、连边和条件分支共用同一组常量，避免字符串漂移。
const (
	workflowNodeClassify     = "classify"
	workflowNodeAutoAnalyze  = "auto_analyze"
	workflowNodeAutoResearch = "auto_research"
	workflowNodeAutoAnswer   = "auto_answer"
	workflowNodeDocAnalyze   = "doc_analyze"
	workflowNodeDocRetrieve  = "doc_retrieve"
	workflowNodeDocAnswer    = "doc_answer"
	workflowNodeIssueAnalyze = "issue_analyze"
	workflowNodeAssessRisk   = "assess_risk"
	workflowNodeClarify      = "clarify"
	workflowNodeApprovalGate = "approval_gate"
)

// workflowInput 是一次图调用的唯一输入；task 只由内部入口选择，不来自模型。
type workflowInput struct {
	Task     string
	Question string
	Model    string
}

func (workflowInput) String() string   { return "agent.workflowInput{redacted}" }
func (workflowInput) GoString() string { return "agent.workflowInput{redacted}" }

// workflowOutcome 是图的三类互斥输出；恰好一个指针非 nil。
type workflowOutcome struct {
	Answered         *Result
	NeedInput        *IssueDraftClarification
	ApprovalRequired *IssueDraftApproval
}

func (workflowOutcome) String() string   { return "agent.workflowOutcome{redacted}" }
func (workflowOutcome) GoString() string { return "agent.workflowOutcome{redacted}" }

func (o workflowOutcome) validate(task string) error {
	// 每条路径只能交付一种结果，不能同时返回回答、澄清或待审提案。
	count := 0
	if o.Answered != nil {
		count++
	}
	if o.NeedInput != nil {
		count++
	}
	if o.ApprovalRequired != nil {
		count++
	}
	if count != 1 {
		return errors.New("agent: workflow outcome must contain exactly one payload")
	}
	// 再按入口检查结果类型，防止把只读回答误交给挂单流程。
	switch task {
	case workflowTaskAuto, workflowTaskDocuments:
		if o.Answered == nil || !validWorkflowText(o.Answered.Analysis.Summary) || !validWorkflowText(o.Answered.Answer.Answer) {
			return errors.New("agent: incomplete workflow answer")
		}
		return validateWorkflowDocument(task, o.Answered.DocumentAnswer)
	case workflowTaskIssueDraft:
		if o.ApprovalRequired != nil {
			return o.ApprovalRequired.validate()
		}
		if o.NeedInput == nil || o.NeedInput.Reason != issueDraftNeedReason {
			return errors.New("agent: invalid issue draft clarification")
		}
		return nil
	default:
		return errors.New("agent: unknown workflow task")
	}
}

func validWorkflowText(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

// 引用与证据的匹配已在文档节点完成；这里检查交付时的模式与回答、拒答元数据是否一致。
func validateWorkflowDocument(task string, doc *DocumentAnswer) error {
	if task == workflowTaskAuto {
		if doc != nil {
			return errors.New("agent: auto outcome must not contain document answer")
		}
		return nil
	}
	if doc == nil {
		return errors.New("agent: documents outcome requires document answer")
	}
	switch doc.Status {
	case DocumentStatusAnswered:
		if doc.Reason == "" && len(doc.Citations) > 0 {
			return nil
		}
	case DocumentStatusRefused:
		if len(doc.Citations) == 0 && (doc.Reason == DocumentReasonNoResults || doc.Reason == DocumentReasonInsufficientEvidence) {
			return nil
		}
	}
	return errors.New("agent: invalid document answer metadata")
}

func classifyWorkflow(_ context.Context, input workflowInput) (workflowInput, error) {
	switch input.Task {
	case workflowTaskAuto, workflowTaskDocuments, workflowTaskIssueDraft:
	default:
		return workflowInput{}, errors.New("agent: unknown workflow task")
	}
	// 共用节点只检查各入口共有的非空约束；草拟专属的 NUL、编码和长度检查留在草拟入口。
	if strings.TrimSpace(input.Question) == "" {
		return workflowInput{}, ErrEmptyQuestion
	}
	return input, nil
}

func autoAnalyzeNode(client *llm.Client) func(context.Context, workflowInput) (runState, error) {
	return func(ctx context.Context, input workflowInput) (runState, error) {
		state, err := prepareAnalysis(ctx, input.Question)
		if err != nil {
			return runState{}, err
		}
		state.model = input.Model
		state, err = callModel(client)(ctx, state)
		if err != nil {
			return runState{}, err
		}
		return parseAnalysis(ctx, state)
	}
}

func documentAnalyzeNode(client *llm.Client) func(context.Context, workflowInput) (documentRunState, error) {
	return func(ctx context.Context, input workflowInput) (documentRunState, error) {
		return analyzeDocumentQuestion(client, input.Model)(ctx, input.Question)
	}
}

func autoAnswerNode(client *llm.Client) func(context.Context, runState) (workflowOutcome, error) {
	return func(ctx context.Context, state runState) (workflowOutcome, error) {
		state, err := prepareAnswer(ctx, state)
		if err != nil {
			return workflowOutcome{}, err
		}
		state, err = callModel(client)(ctx, state)
		if err != nil {
			return workflowOutcome{}, err
		}
		result, err := parseAnswer(ctx, state)
		if err != nil {
			return workflowOutcome{}, err
		}
		outcome := workflowOutcome{Answered: &result}
		if err := outcome.validate(workflowTaskAuto); err != nil {
			return workflowOutcome{}, err
		}
		return outcome, nil
	}
}

func documentAnswerNode(client *llm.Client) func(context.Context, documentRunState) (workflowOutcome, error) {
	return func(ctx context.Context, state documentRunState) (workflowOutcome, error) {
		result, err := answerDocumentQuestion(client)(ctx, state)
		if err != nil {
			return workflowOutcome{}, err
		}
		outcome := workflowOutcome{Answered: &result}
		if err := outcome.validate(workflowTaskDocuments); err != nil {
			return workflowOutcome{}, err
		}
		return outcome, nil
	}
}

type issueDraftState struct {
	outcome issueDraftOutcome
}

func (issueDraftState) String() string   { return "agent.issueDraftState{redacted}" }
func (issueDraftState) GoString() string { return "agent.issueDraftState{redacted}" }

func issueAnalyzeNode(client *llm.Client) func(context.Context, workflowInput) (issueDraftState, error) {
	draft := draftIssue(client)
	return func(ctx context.Context, input workflowInput) (issueDraftState, error) {
		outcome, err := draft(ctx, input.Question, input.Model)
		if err != nil {
			return issueDraftState{}, err
		}
		return issueDraftState{outcome: outcome}, nil
	}
}

func assessIssueDraft(_ context.Context, state issueDraftState) (issueDraftState, error) {
	switch {
	case state.outcome.Clarify != nil && state.outcome.Approval == nil:
		return state, nil
	case state.outcome.Approval != nil && state.outcome.Clarify == nil:
		return state, nil
	default:
		return issueDraftState{}, errors.New("agent: issue draft outcome is ambiguous")
	}
}

func clarifyNode(_ context.Context, state issueDraftState) (workflowOutcome, error) {
	if state.outcome.Clarify == nil || state.outcome.Approval != nil {
		return workflowOutcome{}, errors.New("agent: clarification payload is invalid")
	}
	outcome := workflowOutcome{NeedInput: state.outcome.Clarify}
	if err := outcome.validate(workflowTaskIssueDraft); err != nil {
		return workflowOutcome{}, err
	}
	return outcome, nil
}

func approvalGateNode(_ context.Context, state issueDraftState) (workflowOutcome, error) {
	if state.outcome.Approval == nil || state.outcome.Clarify != nil {
		return workflowOutcome{}, errors.New("agent: approval payload is invalid")
	}
	outcome := workflowOutcome{ApprovalRequired: state.outcome.Approval}
	if err := outcome.validate(workflowTaskIssueDraft); err != nil {
		return workflowOutcome{}, err
	}
	return outcome, nil
}

// compileWorkflow 装配一次可复用的无环图；编译时不访问模型、MCP 或数据库。
func compileWorkflow(ctx context.Context, client *llm.Client, documents toolInvoker, runtime *ToolLoopRuntime) (compose.Runnable[workflowInput, workflowOutcome], error) {
	if client == nil || documents == nil || runtime == nil {
		return nil, errors.New("agent: workflow dependencies must not be nil")
	}
	// 注册三个入口共用的分类节点和各自的处理节点，编译时不执行模型或工具。
	graph := compose.NewGraph[workflowInput, workflowOutcome]()
	add := func(name string, node *compose.Lambda) error {
		if err := graph.AddLambdaNode(name, node); err != nil {
			return fmt.Errorf("agent: add workflow node %s: %w", name, err)
		}
		return nil
	}
	nodes := map[string]*compose.Lambda{
		workflowNodeClassify:     compose.InvokableLambda(classifyWorkflow),
		workflowNodeAutoAnalyze:  compose.InvokableLambda(autoAnalyzeNode(client)),
		workflowNodeAutoResearch: compose.InvokableLambda(runtime.run),
		workflowNodeAutoAnswer:   compose.InvokableLambda(autoAnswerNode(client)),
		workflowNodeDocAnalyze:   compose.InvokableLambda(documentAnalyzeNode(client)),
		workflowNodeDocRetrieve:  compose.InvokableLambda(searchDocumentEvidence(documents)),
		workflowNodeDocAnswer:    compose.InvokableLambda(documentAnswerNode(client)),
		workflowNodeIssueAnalyze: compose.InvokableLambda(issueAnalyzeNode(client)),
		workflowNodeAssessRisk:   compose.InvokableLambda(assessIssueDraft),
		workflowNodeClarify:      compose.InvokableLambda(clarifyNode),
		workflowNodeApprovalGate: compose.InvokableLambda(approvalGateNode),
	}
	for name, node := range nodes {
		if err := add(name, node); err != nil {
			return nil, err
		}
	}
	// 先连接各分支内部的固定步骤，入口选择与草拟结果分流单独处理。
	edges := [][2]string{
		{compose.START, workflowNodeClassify},
		{workflowNodeAutoAnalyze, workflowNodeAutoResearch}, {workflowNodeAutoResearch, workflowNodeAutoAnswer}, {workflowNodeAutoAnswer, compose.END},
		{workflowNodeDocAnalyze, workflowNodeDocRetrieve}, {workflowNodeDocRetrieve, workflowNodeDocAnswer}, {workflowNodeDocAnswer, compose.END},
		{workflowNodeIssueAnalyze, workflowNodeAssessRisk}, {workflowNodeClarify, compose.END}, {workflowNodeApprovalGate, compose.END},
	}
	for _, edge := range edges {
		if err := graph.AddEdge(edge[0], edge[1]); err != nil {
			return nil, fmt.Errorf("agent: add workflow edge: %w", err)
		}
	}
	// 任务类型由可信入口指定，模型不能将问答或检索切换为写申请。
	classifyBranch := compose.NewGraphBranch(func(_ context.Context, input workflowInput) (string, error) {
		switch input.Task {
		case workflowTaskAuto:
			return workflowNodeAutoAnalyze, nil
		case workflowTaskDocuments:
			return workflowNodeDocAnalyze, nil
		case workflowTaskIssueDraft:
			return workflowNodeIssueAnalyze, nil
		default:
			return "", errors.New("agent: unknown workflow task")
		}
	}, map[string]bool{
		workflowNodeAutoAnalyze: true, workflowNodeDocAnalyze: true, workflowNodeIssueAnalyze: true,
	})
	if err := graph.AddBranch(workflowNodeClassify, classifyBranch); err != nil {
		return nil, fmt.Errorf("agent: add classify branch: %w", err)
	}
	// 草拟后只能转入澄清或交付待审提案，结果不明确时直接终止。
	riskBranch := compose.NewGraphBranch(func(_ context.Context, state issueDraftState) (string, error) {
		switch {
		case state.outcome.Clarify != nil && state.outcome.Approval == nil:
			return workflowNodeClarify, nil
		case state.outcome.Approval != nil && state.outcome.Clarify == nil:
			return workflowNodeApprovalGate, nil
		default:
			return "", errors.New("agent: ambiguous issue draft")
		}
	}, map[string]bool{workflowNodeClarify: true, workflowNodeApprovalGate: true})
	if err := graph.AddBranch(workflowNodeAssessRisk, riskBranch); err != nil {
		return nil, fmt.Errorf("agent: add risk branch: %w", err)
	}
	compiled, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AllPredecessor))
	if err != nil {
		return nil, fmt.Errorf("agent: compile workflow: %w", err)
	}
	return compiled, nil
}
