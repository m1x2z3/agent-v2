package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

// 只替换事务边界。分支、授权、错误链和节点调度经过真实编译的恢复图。
type decisionProbe struct {
	result                store.DecideApprovalResult
	aErr, bErr            error
	decisions, executions int
	cancel                context.CancelFunc
}

func (p *decisionProbe) DecideApproval(_ context.Context, req store.DecideApprovalRequest) (store.DecideApprovalResult, error) {
	p.decisions++
	if req.BindingHash != "private-hash" || req.ApprovalID != "private-id" || req.Decision != p.result.Approval.Status {
		return store.DecideApprovalResult{}, store.ErrInvalidInput
	}
	if p.cancel != nil {
		p.cancel()
	}
	return p.result, p.aErr
}

func (p *decisionProbe) ResumeApprovedIssue(_ context.Context, ref *store.ApprovalResume) (store.RunResult, error) {
	p.executions++
	if ref == nil || ref != p.result.Resume {
		return store.RunResult{}, store.ErrApprovalResumeState
	}
	return store.RunResult{Run: store.Run{Status: store.RunStatusSucceeded}}, p.bErr
}

func TestApprovalResumeGraph(t *testing.T) {
	id := testIdentity()
	id.Membership.Role = store.RoleMaintainer
	ctx, err := auth.WithIdentity(t.Context(), id)
	if err != nil {
		t.Fatal("身份初始化失败")
	}
	if runner, err := NewApprovalDecisionRunner(ctx, nil); err == nil || runner != nil {
		t.Fatal("允许缺失决定存储")
	}
	runID := "private-run"
	for _, name := range []string{"manual", "replay", "reject", "wrong_hash", "expired", "reverse", "unknown_A", "missing_ref", "extra_ref", "approved", "cancel_after_A", "unknown_B", "corrupt", "foreign", "viewer"} {
		t.Run(name, func(t *testing.T) {
			in := ApprovalDecisionInput{TenantID: id.Membership.TenantID, ApproverUserID: id.UserID, ApprovalID: "private-id", BindingHash: "private-hash", Decision: store.ApprovalStatusApproved}
			p := &decisionProbe{result: store.DecideApprovalResult{Approval: store.Approval{Status: in.Decision, RunID: &runID}, Changed: true}}
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			var want error
			a, b := 1, 0
			switch name {
			case "manual":
				p.result.Approval.RunID = nil
			case "replay":
				p.result.Changed = false
			case "reject":
				in.Decision = store.ApprovalStatusRejected
				p.result.Approval.Status = in.Decision
			case "wrong_hash":
				want = store.ErrApprovalBindingMismatch
				p.aErr = want
			case "expired":
				want = store.ErrApprovalExpired
				p.aErr = want
			case "reverse":
				want = store.ErrApprovalAlreadyDecided
				p.aErr = want
			case "unknown_A":
				want = store.ErrApprovalCommitUnknown
				p.aErr = errors.Join(want, context.DeadlineExceeded)
			case "missing_ref":
				want = store.ErrApprovalResumeState
			case "extra_ref":
				p.result.Changed = false
				p.result.Resume = &store.ApprovalResume{}
				want = store.ErrApprovalResumeState
			case "foreign":
				in.TenantID = "other"
				want = auth.ErrPermissionDenied
				a = 0
			case "viewer":
				viewer := id
				viewer.Membership.Role = store.RoleViewer
				callCtx, err = auth.WithIdentity(t.Context(), viewer)
				if err != nil {
					t.Fatal("Viewer 身份初始化失败")
				}
				want = auth.ErrPermissionDenied
				a = 0
			default:
				p.result.Resume = &store.ApprovalResume{}
				b = 1
				switch name {
				case "cancel_after_A":
					p.cancel = cancel
					want = store.ErrApprovalExecutionUnconfirmed
					b = 0
				case "unknown_B":
					p.bErr = errors.Join(store.ErrApprovalCommitUnknown, context.DeadlineExceeded)
					want = store.ErrApprovalExecutionUnconfirmed
				case "corrupt":
					p.bErr = store.ErrInvalidApprovalData
					want = p.bErr
				}
			}
			runner, err := NewApprovalDecisionRunner(ctx, p)
			if err != nil {
				t.Fatal("恢复图编译失败")
			}
			out, err := runner.Run(callCtx, in)
			if !errors.Is(err, want) || p.decisions != a || p.executions != b || errors.Is(err, store.ErrApprovalExecutionUnconfirmed) != (want == store.ErrApprovalExecutionUnconfirmed) {
				t.Fatalf("错误分类或调用次数不符：A=%d B=%d", p.decisions, p.executions)
			}
			if err == nil && (out.Changed != p.result.Changed || out.Executed != (b == 1) || (out.RunResult != nil) != (b == 1) || out.Approval.Status != in.Decision) {
				t.Fatal("图结果不匹配")
			}
			if err != nil && out != (ApprovalDecisionOutput{}) {
				t.Fatal("失败时返回了暂定结果")
			}
			if strings.Contains(fmt.Sprintf("%+v %#v", in, out), "private-") {
				t.Fatal("格式化泄露审批信息")
			}
		})
	}
}
