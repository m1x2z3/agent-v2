package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/cloudwego/eino/compose"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

// 恢复图节点名只在此定义；注册、边和分支共用，避免字符串漂移。
const (
	approvalDecisionNodeDecide  = "decide"
	approvalDecisionNodeExecute = "execute"
	approvalDecisionNodeFinish  = "finish"
)

// ApprovalDecisionInput 是恢复图的唯一输入；不含模型、Token 或原申请 Context。
type ApprovalDecisionInput struct {
	TenantID       string
	ApprovalID     string
	ApproverUserID string
	BindingHash    string
	Decision       store.ApprovalStatus
	// 每次调用独享，图在 A 和 B 之间因预算结束时仍能识别已提交的批准。
	approved *atomic.Bool
}

func (ApprovalDecisionInput) String() string   { return "agent.ApprovalDecisionInput{redacted}" }
func (ApprovalDecisionInput) GoString() string { return "agent.ApprovalDecisionInput{redacted}" }

// ApprovalDecisionOutput 是决定图的输出；只暴露审批决定和是否进入过 B。
type ApprovalDecisionOutput struct {
	Approval  store.Approval
	Changed   bool
	Executed  bool
	RunResult *store.RunResult
}

func (ApprovalDecisionOutput) String() string   { return "agent.ApprovalDecisionOutput{redacted}" }
func (ApprovalDecisionOutput) GoString() string { return "agent.ApprovalDecisionOutput{redacted}" }

type approvalDecisionState struct {
	input    ApprovalDecisionInput
	decision store.DecideApprovalResult
	executed bool
	run      *store.RunResult
}

// ApprovalDecisionStore 是恢复图需要的两个 Store 操作。
type ApprovalDecisionStore interface {
	DecideApproval(context.Context, store.DecideApprovalRequest) (store.DecideApprovalResult, error)
	ResumeApprovedIssue(context.Context, *store.ApprovalResume) (store.RunResult, error)
}

// ApprovalDecisionRunner 持有编译后的无模型图，可并发复用。
type ApprovalDecisionRunner struct {
	run compose.Runnable[ApprovalDecisionInput, ApprovalDecisionOutput]
}

func (ApprovalDecisionRunner) String() string   { return "agent.ApprovalDecisionRunner{redacted}" }
func (ApprovalDecisionRunner) GoString() string { return "agent.ApprovalDecisionRunner{redacted}" }

// NewApprovalDecisionRunner 编译决定、执行和结束三个节点；构造时不访问数据库。
func NewApprovalDecisionRunner(ctx context.Context, decisions ApprovalDecisionStore) (*ApprovalDecisionRunner, error) {
	if ctx == nil || decisions == nil {
		return nil, errors.New("agent: approval decision store must not be nil")
	}
	// 将审批决定和实际创建分成两个独立事务，最后由结束节点统一返回决定结果。
	graph := compose.NewGraph[ApprovalDecisionInput, ApprovalDecisionOutput]()
	if err := graph.AddLambdaNode(approvalDecisionNodeDecide, compose.InvokableLambda(decideApprovalNode(decisions))); err != nil {
		return nil, fmt.Errorf("agent: add approval decide node: %w", err)
	}
	if err := graph.AddLambdaNode(approvalDecisionNodeExecute, compose.InvokableLambda(executeApprovalNode(decisions))); err != nil {
		return nil, fmt.Errorf("agent: add approval execute node: %w", err)
	}
	if err := graph.AddLambdaNode(approvalDecisionNodeFinish, compose.InvokableLambda(finishApprovalNode)); err != nil {
		return nil, fmt.Errorf("agent: add approval finish node: %w", err)
	}
	if err := graph.AddEdge(compose.START, approvalDecisionNodeDecide); err != nil {
		return nil, fmt.Errorf("agent: add approval start edge: %w", err)
	}
	if err := graph.AddEdge(approvalDecisionNodeExecute, approvalDecisionNodeFinish); err != nil {
		return nil, fmt.Errorf("agent: add approval execute edge: %w", err)
	}
	if err := graph.AddEdge(approvalDecisionNodeFinish, compose.END); err != nil {
		return nil, fmt.Errorf("agent: add approval finish edge: %w", err)
	}
	// 只有首次批准已提交并取得一次性引用才允许创建；手工单、拒绝和重放直接结束。
	branch := compose.NewGraphBranch(func(_ context.Context, state approvalDecisionState) (string, error) {
		if state.decision.Resume != nil {
			return approvalDecisionNodeExecute, nil
		}
		return approvalDecisionNodeFinish, nil
	}, map[string]bool{approvalDecisionNodeExecute: true, approvalDecisionNodeFinish: true})
	if err := graph.AddBranch(approvalDecisionNodeDecide, branch); err != nil {
		return nil, fmt.Errorf("agent: add approval resume branch: %w", err)
	}
	compiled, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AllPredecessor))
	if err != nil {
		return nil, fmt.Errorf("agent: compile approval decision graph: %w", err)
	}
	return &ApprovalDecisionRunner{run: compiled}, nil
}

// Run 只执行一次决定图；不会再次调用模型。
func (r *ApprovalDecisionRunner) Run(ctx context.Context, input ApprovalDecisionInput) (ApprovalDecisionOutput, error) {
	if r == nil || r.run == nil {
		return ApprovalDecisionOutput{}, errors.New("agent: approval decision runner is not ready")
	}
	identity, err := auth.Authorize(ctx, auth.OperationDecideApproval)
	if err != nil {
		return ApprovalDecisionOutput{}, err
	}
	if identity.UserID != input.ApproverUserID || identity.Membership.TenantID != input.TenantID {
		return ApprovalDecisionOutput{}, auth.ErrPermissionDenied
	}
	input.approved = new(atomic.Bool)
	result, err := r.run.Invoke(ctx, input)
	if err != nil && input.approved.Load() && !errors.Is(err, store.ErrInvalidApprovalData) &&
		!errors.Is(err, store.ErrApprovalResumeState) && !errors.Is(err, store.ErrInvalidIdentityData) {
		return ApprovalDecisionOutput{}, errors.Join(store.ErrApprovalExecutionUnconfirmed, err)
	}
	return result, err
}

func decideApprovalNode(source ApprovalDecisionStore) func(context.Context, ApprovalDecisionInput) (approvalDecisionState, error) {
	return func(ctx context.Context, input ApprovalDecisionInput) (approvalDecisionState, error) {
		result, err := source.DecideApproval(ctx, store.DecideApprovalRequest{
			TenantID: input.TenantID, ApprovalID: input.ApprovalID,
			ApproverUserID: input.ApproverUserID, BindingHash: input.BindingHash,
			Decision: input.Decision,
		})
		if err != nil {
			return approvalDecisionState{}, err
		}
		firstApproval := result.Changed && result.Approval.RunID != nil &&
			input.Decision == store.ApprovalStatusApproved && result.Approval.Status == store.ApprovalStatusApproved
		if firstApproval {
			input.approved.Store(true)
		}
		if firstApproval != (result.Resume != nil) {
			return approvalDecisionState{}, store.ErrApprovalResumeState
		}
		return approvalDecisionState{input: input, decision: result}, nil
	}
}

func executeApprovalNode(source ApprovalDecisionStore) func(context.Context, approvalDecisionState) (approvalDecisionState, error) {
	return func(ctx context.Context, state approvalDecisionState) (approvalDecisionState, error) {
		if state.decision.Resume == nil {
			return approvalDecisionState{}, errors.New("agent: approval resume reference is missing")
		}
		if err := ctx.Err(); err != nil {
			return approvalDecisionState{}, err
		}
		started, err := source.ResumeApprovedIssue(ctx, state.decision.Resume)
		if err != nil {
			return approvalDecisionState{}, err
		}
		state.executed = true
		state.run = &started
		return state, nil
	}
}

func finishApprovalNode(_ context.Context, state approvalDecisionState) (ApprovalDecisionOutput, error) {
	return ApprovalDecisionOutput{
		Approval: state.decision.Approval, Changed: state.decision.Changed,
		Executed: state.executed, RunResult: state.run,
	}, nil
}
