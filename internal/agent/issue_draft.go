package agent

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

const (
	issueDraftToolName   = "create_issue"
	issueDraftVersion    = 1
	issueDraftRisk       = "high"
	issueDraftTarget     = "local_issue"
	issueDraftStatus     = "open"
	issueDraftNeedReason = "insufficient_information"
)

// IssueDraftApproval 是服务端固定的审批前草稿；不包含操作 ID、Issue 编号或批准事实。
type IssueDraftApproval struct {
	ToolName      string
	ToolVersion   int
	Risk          string
	TargetKind    string
	RequireAbsent bool
	Title         string
	Description   string
	Kind          string
	InitialStatus string
	Assignee      *string
	Usage         *llm.Usage
}

func (IssueDraftApproval) String() string   { return "agent.IssueDraftApproval{redacted}" }
func (IssueDraftApproval) GoString() string { return "agent.IssueDraftApproval{redacted}" }

// 原始参数的大小和字段边界由 ParseCreateIssueArguments 校验。
// 交付前只核对业务字段是否完整、服务端固定的审批约束是否仍成立，不重新编码参数。
func (a IssueDraftApproval) validate() error {
	if a.ToolName != issueDraftToolName || a.ToolVersion != issueDraftVersion || a.Risk != issueDraftRisk ||
		a.TargetKind != issueDraftTarget || !a.RequireAbsent || a.InitialStatus != issueDraftStatus || a.Assignee != nil {
		return errors.New("agent: invalid issue draft approval policy")
	}
	if !validWorkflowText(a.Title) || !validWorkflowText(a.Description) || (a.Kind != "bug" && a.Kind != "requirement") {
		return errors.New("agent: invalid issue draft approval fields")
	}
	return nil
}

// issueDraftOutcome 是草拟分支的互斥输出：clarify 与 approval 至多一个非 nil。
type issueDraftOutcome struct {
	Clarify  *IssueDraftClarification
	Approval *IssueDraftApproval
}

func (issueDraftOutcome) String() string   { return "agent.issueDraftOutcome{redacted}" }
func (issueDraftOutcome) GoString() string { return "agent.issueDraftOutcome{redacted}" }

// IssueDraftClarification 只携带服务端固定原因和用量，不接收模型生成的原因或业务参数。
type IssueDraftClarification struct {
	Reason string
	Usage  *llm.Usage
}

func (IssueDraftClarification) String() string   { return "agent.IssueDraftClarification{redacted}" }
func (IssueDraftClarification) GoString() string { return "agent.IssueDraftClarification{redacted}" }

// draftIssue 只调用一次模型，严格解析动作，并把合法原始参数交给纯解析器。
// 它不发号、不创建审批单、不执行工具，也不写 Issue。
func draftIssue(client *llm.Client) func(context.Context, string, string) (issueDraftOutcome, error) {
	return func(ctx context.Context, question, model string) (issueDraftOutcome, error) {
		if err := ctx.Err(); err != nil {
			return issueDraftOutcome{}, &StageError{Stage: StageAnalysis, Op: opModel, Err: err}
		}
		state, err := callModel(client)(ctx, runState{
			question: question, model: model, stage: StageAnalysis, messages: issueDraftMessages(question),
		})
		if err != nil {
			return issueDraftOutcome{}, err
		}
		if err := ctx.Err(); err != nil {
			return issueDraftOutcome{}, &StageError{Stage: StageAnalysis, Op: opModel, Err: err}
		}
		draft, err := structuredoutput.DecodeIssueDraft(state.content)
		if err != nil {
			op := opDecode
			if errors.Is(err, structuredoutput.ErrInvalidSemantics) {
				op = opValidate
			}
			return issueDraftOutcome{}, &StageError{Stage: StageAnalysis, Op: op, Err: err}
		}
		state.content = ""
		usage := finalUsage(state)
		switch draft.Action {
		case structuredoutput.ActionNeedInput:
			return issueDraftOutcome{Clarify: &IssueDraftClarification{Reason: issueDraftNeedReason, Usage: usage}}, nil
		case structuredoutput.ActionProposeIssue:
			args, err := tool.ParseCreateIssueArguments(draft.Arguments)
			if err != nil {
				return issueDraftOutcome{}, &StageError{Stage: StageAnalysis, Op: opValidate, Err: err}
			}
			return issueDraftOutcome{
				Approval: &IssueDraftApproval{
					ToolName: issueDraftToolName, ToolVersion: issueDraftVersion, Risk: issueDraftRisk,
					TargetKind: issueDraftTarget, RequireAbsent: true,
					Title: args.Title, Description: args.Description, Kind: string(args.Kind),
					InitialStatus: issueDraftStatus, Assignee: nil, Usage: usage,
				},
			}, nil
		default:
			// DecodeIssueDraft 已拒绝未知动作；保留防御式终止，绝不降级为只读回答。
			return issueDraftOutcome{}, &StageError{Stage: StageAnalysis, Op: opValidate, Err: structuredoutput.ErrInvalidSemantics}
		}
	}
}

const maxIssueDraftQuestionRunes = 4000

// ErrInvalidIssueDraftQuestion 表示草拟问题超出本地输入边界。
var ErrInvalidIssueDraftQuestion = errors.New("agent: invalid issue draft question")

// ErrIssueDraftIdentityChanged 表示两次身份复查与原始请求不一致。
var ErrIssueDraftIdentityChanged = errors.New("agent: issue draft identity changed")

// IssueDraftResult 是窄入口结果；NeedInput 与 ApprovalRequired 恰一非空。
type IssueDraftResult struct {
	NeedInput        *IssueDraftClarification
	ApprovalRequired *IssueDraftApproval
}

// prepareIssueDraft 在模型调用前后各复查一次身份；两次都要求原用户、原团队及两项权限。
func (a *Agent) prepareIssueDraft(ctx context.Context, rechecker tool.IdentityRechecker, question string, models ...string) (workflowOutcome, error) {
	model := ""
	if len(models) > 0 {
		model = models[0]
	}
	if ctx == nil {
		return workflowOutcome{}, auth.ErrIdentityContext
	}
	if err := ctx.Err(); err != nil {
		return workflowOutcome{}, err
	}
	if a == nil || a.workflow == nil || rechecker == nil {
		return workflowOutcome{}, auth.ErrUnauthenticated
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return workflowOutcome{}, ErrEmptyQuestion
	}
	if !utf8.ValidString(question) || strings.ContainsRune(question, 0) ||
		utf8.RuneCountInString(question) > maxIssueDraftQuestionRunes {
		return workflowOutcome{}, ErrInvalidIssueDraftQuestion
	}
	original, ok := auth.IdentityFromContext(ctx)
	if !ok {
		return workflowOutcome{}, auth.ErrUnauthenticated
	}
	if err := authorizeIssueDraft(ctx); err != nil {
		return workflowOutcome{}, err
	}
	firstCtx, err := recheckIssueDraftIdentity(ctx, rechecker, original)
	if err != nil {
		return workflowOutcome{}, err
	}
	outcome, err := a.workflow.Invoke(firstCtx, workflowInput{Task: workflowTaskIssueDraft, Question: question, Model: model})
	if err != nil {
		return workflowOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return workflowOutcome{}, err
	}
	if err := outcome.validate(workflowTaskIssueDraft); err != nil {
		return workflowOutcome{}, err
	}
	// 交付前再复查一次；失败时丢弃结果和用量，不重新执行模型。
	if _, err := recheckIssueDraftIdentity(firstCtx, rechecker, original); err != nil {
		return workflowOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return workflowOutcome{}, err
	}
	return outcome, nil
}

func authorizeIssueDraft(ctx context.Context) error {
	if _, err := auth.Authorize(ctx, auth.OperationRunAgent); err != nil {
		return err
	}
	if _, err := auth.Authorize(ctx, auth.OperationRequestCreateIssue); err != nil {
		return err
	}
	return nil
}

func recheckIssueDraftIdentity(ctx context.Context, rechecker tool.IdentityRechecker, original auth.CurrentIdentity) (context.Context, error) {
	rechecked, err := rechecker.Recheck(ctx)
	if err != nil {
		return nil, err
	}
	if rechecked.UserID != original.UserID || rechecked.Membership.TenantID != original.Membership.TenantID {
		return nil, ErrIssueDraftIdentityChanged
	}
	newCtx, err := auth.WithIdentity(ctx, rechecked)
	if err != nil {
		return nil, err
	}
	if err := authorizeIssueDraft(newCtx); err != nil {
		return nil, err
	}
	return newCtx, nil
}

// PrepareIssueDraft 是 HTTP/持久化层唯一的草拟入口；不暴露 workflowOutcome。
func (a *Agent) PrepareIssueDraft(ctx context.Context, rechecker tool.IdentityRechecker, question string) (IssueDraftResult, error) {
	return a.PrepareIssueDraftWithModel(ctx, rechecker, question, "")
}

// PrepareIssueDraftWithModel 使用 Run 快照中的模型生成草拟结果；空模型表示沿用客户端启动配置。
func (a *Agent) PrepareIssueDraftWithModel(ctx context.Context, rechecker tool.IdentityRechecker, question, model string) (IssueDraftResult, error) {
	outcome, err := a.prepareIssueDraft(ctx, rechecker, question, model)
	if err != nil {
		return IssueDraftResult{}, err
	}
	if outcome.NeedInput == nil && outcome.ApprovalRequired == nil {
		return IssueDraftResult{}, errors.New("agent: issue draft produced an empty outcome")
	}
	return IssueDraftResult{NeedInput: outcome.NeedInput, ApprovalRequired: outcome.ApprovalRequired}, nil
}
