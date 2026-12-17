package store

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestIssueReconciliationEvidence(t *testing.T) {
	t.Run("deadline", testReconciliationDeadline)
	t.Run("states", testReconciliationStates)
	t.Run("targets", testReconciliationTargets)
	t.Run("commit", testReconciliationCommit)
	t.Run("cleanup", testReconciliationCleanup)
}

func testReconciliationDeadline(t *testing.T) {
	a := approvalVector()
	a.Status = ApprovalStatusApproved
	for _, delta := range []time.Duration{-time.Microsecond, 0, time.Microsecond} {
		// 锁后达到期限也只能授权后续条件更新，不能提前向调用方返回 failed。
		at := a.ExpiresAt.Add(delta)
		e := issueRunEvidence{approval: &a, now: at}
		e.result.Run.Status = RunStatusPendingVerification
		d, err := e.reconciliationDecision()
		if err != nil || d.status != RunStatusPendingVerification || d.errorCode != "" ||
			(delta >= 0 && d.closeApproval != &a) || (delta < 0 && d.closeApproval != nil) {
			t.Fatalf("到期偏移 %s 的收尾判定错误", delta)
		}
		// 到期和当前时刻均为闭区间；即使符合到期条件也不能接受未来的收尾。
		for _, code := range []string{"APPROVAL_EXPIRED", issueWriteNotCommitted} {
			r := Run{Status: RunStatusFailed, ErrorCode: code, FinishedAt: &at}
			if code == issueWriteNotCommitted {
				r.ErrorStage, r.ErrorOp = "reconciliation", "verify"
			}
			if validWorkflowPair(&r, &a, at) != (delta >= 0) ||
				validWorkflowPair(&r, &a, at.Add(time.Hour)) != (delta >= 0) ||
				validWorkflowPair(&r, &a, at.Add(-time.Microsecond)) {
				t.Fatalf("%s 收尾时刻校验错误，偏移 %s", code, delta)
			}
		}
	}
	// 逐个破坏批准状态、收尾来源和完成时间，防止错误码独自成为成功证据。
	for _, mutate := range []func(*Run, *Approval){
		func(r *Run, a *Approval) { a.Status = ApprovalStatusRejected },
		func(r *Run, a *Approval) { r.Status = RunStatusPendingVerification },
		func(r *Run, a *Approval) { r.ErrorStage = "" },
		func(r *Run, a *Approval) { r.ErrorOp = "execute" },
		func(r *Run, a *Approval) { r.FinishedAt = nil },
		func(r *Run, a *Approval) { a.ExpiresAt = time.Time{} },
	} {
		copy := a
		r := Run{Status: RunStatusFailed, ErrorCode: issueWriteNotCommitted, ErrorStage: "reconciliation", ErrorOp: "verify", FinishedAt: &a.ExpiresAt}
		mutate(&r, &copy)
		if validWorkflowPair(&r, &copy, a.ExpiresAt) {
			t.Fatal("接受了非法的核对终态")
		}
	}
}

func testReconciliationStates(t *testing.T) {
	a := approvalVector()
	e := issueRunEvidence{now: a.ExpiresAt.Add(time.Hour)}
	// 没有获批事实时，不能从派生失败倒推执行过。
	for _, approval := range []*Approval{nil, &a, {Status: ApprovalStatusRejected}} {
		e.approval = approval
		if d, err := e.reconciliationDecision(); !errors.Is(err, ErrRunNotReconcilable) || d != (reconciliationDecision{}) {
			t.Fatal("为无单或未批准的申请返回了结论")
		}
	}
	// 过期不会覆盖既有成功或失败。格式化证据和结果时不能带出原单。
	a.Status, e.approval = ApprovalStatusApproved, &a
	for _, code := range []string{"", "APPROVAL_EXPIRED", "ISSUE_EXECUTION_PRECONDITION_FAILED", issueWriteNotCommitted} {
		status := RunStatusFailed
		if code == "" {
			status = RunStatusSucceeded
		}
		e.result.Run = Run{Status: status, ErrorCode: code}
		if d, err := e.reconciliationDecision(); err != nil || d != (reconciliationDecision{status: status, errorCode: code}) {
			t.Fatal("已确认的终态被改写")
		}
	}
	for _, value := range []any{e, reconciliationDecision{closeApproval: &a}, ReconcileIssueRunResult{RunID: approvalRunID}} {
		assertIssueRedacted(t, value, approvalRunID, a.BindingHash, a.OperationID, a.Title, a.RequestKey)
	}
}

func testReconciliationTargets(t *testing.T) {
	// 操作和目标必须同时匹配才能接受成功；失败后其他操作占号不改变原结论。
	for _, tc := range []struct {
		status            RunStatus
		op, target, match bool
		want              error
	}{
		{RunStatusSucceeded, true, true, true, nil},
		{RunStatusSucceeded, false, false, false, ErrApprovalResumeState},
		{RunStatusSucceeded, true, false, false, ErrCreateIssueOperationConflict},
		{RunStatusPendingVerification, true, true, true, ErrApprovalResumeState},
		{RunStatusPendingVerification, false, true, false, ErrCreateIssueTargetConflict},
		{RunStatusPendingVerification, true, true, false, ErrCreateIssueOperationConflict},
		{RunStatusPendingVerification, false, false, false, nil},
		{RunStatusFailed, true, true, true, ErrApprovalResumeState},
		{RunStatusFailed, false, true, false, nil},
	} {
		e := issueRunEvidence{operationFound: tc.op, targetFound: tc.target, targetMatches: tc.match}
		e.result.Run.Status = tc.status
		// 原操作冲突和编号冲突还必须保留共同的恢复状态错误，供上层统一拒绝。
		if err := e.validateTarget(); !errors.Is(err, tc.want) || err != nil && !errors.Is(err, ErrApprovalResumeState) {
			t.Fatalf("目标证据分类不符：%s", tc.status)
		}
	}
}

func testReconciliationCommit(t *testing.T) {
	// 提交前取消不能发送 COMMIT；提交后丢失确认则只保留未知分类，禁止重发。
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &teamMemberTxStub{}
	if err := draftCommitError(commitApproval(ctx, tx)); !errors.Is(err, context.Canceled) || errors.Is(err, ErrRunCommitUnknown) || tx.commits != 0 {
		t.Fatal("提交前取消被当成提交未知")
	}
	// 提交已发出时，只把明确的数据库回滚归为失败，连接断开或结果不明保留未知分类。
	for _, tc := range []struct {
		cause   error
		unknown bool
	}{
		{nil, false}, {pgx.ErrTxCommitRollback, false},
		{&pgconn.PgError{Severity: "ERROR", Code: "23514", Detail: "private-detail"}, false},
		{&pgconn.PgError{Severity: "ERROR", Code: "40003"}, true},
		{&pgconn.PgError{Severity: "ERROR", Code: "08006"}, true},
		{io.EOF, true}, {context.DeadlineExceeded, true}, {context.Canceled, true},
	} {
		tx := &teamMemberTxStub{commitErr: tc.cause}
		err := draftCommitError(commitApproval(t.Context(), tx))
		if tx.commits != 1 || !errors.Is(err, tc.cause) || errors.Is(err, ErrRunCommitUnknown) != tc.unknown ||
			errors.Is(err, ErrApprovalCommitFailed) != (tc.cause != nil && !tc.unknown) {
			t.Fatal("核对事务提交分类或提交次数不符")
		}
		assertIssueRedacted(t, err, "private-")
	}
}

type reconciliationLockFault struct {
	*teamMemberTxStub
	err error
}

func (tx reconciliationLockFault) QueryRow(context.Context, string, ...any) pgx.Row { return tx }
func (tx reconciliationLockFault) Scan(...any) error                                { return tx.err }

func testReconciliationCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := reconciliationLockFault{&teamMemberTxStub{rollbackErr: errors.New("private-cleanup")}, errors.New("private-lock")}
	got, err := reconcileIssueRunTx(ctx, tx, "team", "owner", approvalRunID)
	if got != (ReconcileIssueRunResult{}) || tx.commits != 0 || tx.rollbacks != 1 || !tx.rollbackHasBudget ||
		!errors.Is(err, errApprovalRollback) || !errors.Is(err, tx.rollbackErr) || !errors.Is(err, tx.err) || !errors.Is(err, context.Canceled) {
		t.Fatal("清理没有独立预算，或主错误和清理错误未同时保留")
	}
	assertIssueRedacted(t, err, "private-")
}
