package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ErrRunNotReconcilable 仅表示本人的合法 Run 不适用写结果核对，不代表证据损坏。
var ErrRunNotReconcilable = errors.New("store: run is not reconcilable")

// ReconcileIssueRunResult 只返回原 Run 的核对结论，Changed 仅表示本次明确提交了收尾。
type ReconcileIssueRunResult struct {
	RunID     string
	Status    RunStatus
	ErrorCode string
	Changed   bool
}

func (ReconcileIssueRunResult) String() string   { return "store.ReconcileIssueRunResult{redacted}" }
func (ReconcileIssueRunResult) GoString() string { return "store.ReconcileIssueRunResult{redacted}" }

// ReconcileIssueRun 核对申请人本人的原操作，不恢复执行，也不重新创建 Issue。
func (s *Store) ReconcileIssueRun(ctx context.Context, tenantID, userID, runID string) (ReconcileIssueRunResult, error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil ||
		!validIdentityID(tenantID) || !validIdentityID(userID) || !workflowRunID.MatchString(runID) {
		return ReconcileIssueRunResult{}, ErrInvalidInput
	}

	// 从取连接开始共用一次超时预算，不能在等锁结束后重新计时。
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// 使用读已提交隔离级别，让锁后的新查询能看到等待期间已提交的创建结果。
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ReconcileIssueRunResult{}, createIssueError(ctx, "begin issue reconciliation", err)
	}
	return reconcileIssueRunTx(ctx, tx, tenantID, userID, runID)
}

// reconcileIssueRunTx 接管核对事务，负责决定是否提交并释放锁。
func reconcileIssueRunTx(ctx context.Context, tx pgx.Tx, tenant, owner, id string) (out ReconcileIssueRunResult, retErr error) {
	// 只读和出错分支都靠回滚释放锁。即使请求已取消，清理仍使用独立预算；
	// 清理失败则清空返回值，并保留原错误和清理错误。
	defer func() {
		if err := rollbackTeamMemberTx(tx, "issue reconciliation"); err != nil {
			out, retErr = ReconcileIssueRunResult{}, errors.Join(retErr, errApprovalRollback, err)
		}
		// 回滚使用独立预算，释放锁时原预算可能已耗尽。只丢弃超时或取消的只读结果，
		// 不覆盖已提交的变更，也不改写提交未知或清理失败的错误链。
		if err := ctx.Err(); err != nil && retErr == nil && !out.Changed {
			out, retErr = ReconcileIssueRunResult{}, err
		}
	}()

	// 在同一事务内锁定申请人、Run 和审批单，再核对创建证据。查询失败不能当作未创建。
	d, err := inspectIssueRunTx(ctx, tx, tenant, owner, id)
	if err != nil {
		return ReconcileIssueRunResult{}, err
	}

	// 已有终态直接返回；尚未到期时原执行仍可能到达，保留待核对状态。
	if d.closeApproval == nil {
		return ReconcileIssueRunResult{RunID: id, Status: d.status, ErrorCode: d.errorCode}, nil
	}

	// 到期且未发现写入证据时，继续持锁收尾，避免另一笔核对在判定和更新之间先改掉原状态。
	if err := closeUncommittedIssueRun(ctx, tx, tenant, owner, id, d.closeApproval); err != nil {
		return ReconcileIssueRunResult{}, err
	}

	// UPDATE 返回一行后，提交仍可能被延迟约束拒绝。丢失提交确认时返回
	// ErrRunCommitUnknown，不重发提交；只有明确提交成功才能返回 Changed=true。
	if err := draftCommitError(commitApproval(ctx, tx)); err != nil {
		return ReconcileIssueRunResult{}, err
	}
	return ReconcileIssueRunResult{RunID: id, Status: RunStatusFailed, ErrorCode: issueWriteNotCommitted, Changed: true}, nil
}

// 只保留持久化观察结果。closeApproval 非空时仍是待核对，必须在原事务内
// 完成条件更新并明确提交，才能对外报告已确认未提交。
type reconciliationDecision struct {
	status        RunStatus
	errorCode     string
	closeApproval *Approval
}

func (reconciliationDecision) String() string   { return "store.reconciliationDecision{redacted}" }
func (reconciliationDecision) GoString() string { return "store.reconciliationDecision{redacted}" }

// inspectIssueRunTx 由调用方持有 READ COMMITTED 事务，所有锁和证据读取共用一次预算。
func inspectIssueRunTx(ctx context.Context, tx pgx.Tx, tenant, owner, id string) (reconciliationDecision, error) {
	// 创建 Issue 和导入种子也先锁同一团队行，避免把对方尚未提交的写入误判为不存在。
	if err := lockTeamMemberTenant(ctx, tx, tenant); err != nil {
		return reconciliationDecision{}, err
	}
	// 只复查申请人的现有资格。原审批人的决定由历史绑定验证，不要求其仍在团队。
	actors, err := lockApprovalActors(ctx, tx, tenant, owner)
	if err != nil {
		return reconciliationDecision{}, err
	}
	if err := actors[owner].requireRequester(); err != nil {
		return reconciliationDecision{}, err
	}

	// 先按本人和会话归属定位，不能把本人的普通 Run 和无权查看的 Run 混为一类。
	var mode RunMode
	err = tx.QueryRow(ctx, `select r.mode from agent_runs r
		join conversations c on c.tenant_id=r.tenant_id and c.id=r.conversation_id and c.created_by=r.created_by
		where r.tenant_id=$1 and r.id=$2 and r.created_by=$3 for update of r`,
		tenant, id, owner).Scan(&mode)
	if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return reconciliationDecision{}, ErrRunNotFound
	}
	if err != nil {
		return reconciliationDecision{}, createIssueError(ctx, "lock reconciliation run", err)
	}
	switch mode {
	case RunModeAuto, RunModeDocuments:
		return reconciliationDecision{}, ErrRunNotReconcilable
	case RunModeCreateIssue:
	default:
		return reconciliationDecision{}, ErrInvalidApprovalData
	}

	// 草拟阶段可以没有关联单。是否缺少必需的审批，要结合锁后的持久化组合判断。
	var approvalID string
	err = tx.QueryRow(ctx, `select approval_id from approvals
		where run_id is not null and array[tenant_id,run_id]=array[$1::text,$2::text] for share`,
		tenant, id).Scan(&approvalID)
	if err != nil && (ctx.Err() != nil || !errors.Is(err, pgx.ErrNoRows)) {
		return reconciliationDecision{}, createIssueError(ctx, "lock reconciliation approval", err)
	}

	// 等锁期间原执行可能已提交，审批也可能刚好到期。用新语句同时查询原操作、
	// 目标编号、消息、工具记录和数据库时间，不沿用等锁前的判断。
	e, err := readIssueEvidence(ctx, tx, tenant, owner, id)
	if errors.Is(err, ErrRunNotFound) {
		// 本人的 Run 已经锁定，此时再查不到完整关联数据，属于数据异常而非资源不存在。
		return reconciliationDecision{}, ErrInvalidApprovalData
	}
	if err != nil {
		return reconciliationDecision{}, err
	}
	if err := ctx.Err(); err != nil {
		return reconciliationDecision{}, err
	}

	// 重读的审批必须是刚才锁定的那一张；无单时两次查询也必须一致。
	if (e.approval == nil) != (approvalID == "") || e.approval != nil && e.approval.ApprovalID != approvalID {
		return reconciliationDecision{}, ErrInvalidApprovalData
	}
	return e.reconciliationDecision()
}

// reconciliationDecision 根据已校验的持久化证据判断是否需要收尾。
func (e *issueRunEvidence) reconciliationDecision() (reconciliationDecision, error) {
	// 未获批准就没有可核对的执行，即使详情已把等待超时显示为失败。
	if e.approval == nil || e.approval.Status != ApprovalStatusApproved {
		return reconciliationDecision{}, ErrRunNotReconcilable
	}

	// 保留原状态和失败原因，不能用审批过期覆盖已确认的执行结果。
	r := &e.result.Run
	d := reconciliationDecision{status: r.Status, errorCode: r.ErrorCode}

	// 待核对项已排除原操作、目标占用及部分结果。到期时只传递用于条件更新的
	// 原审批单，判定本身不把 Run 改成失败。
	if r.Status == RunStatusPendingVerification && !e.now.Before(e.approval.ExpiresAt) {
		d.closeApproval = e.approval
	}
	return d, nil
}

// closeUncommittedIssueRun 只更新原 Run，不修改审批决定，也不补写 Issue。
func closeUncommittedIssueRun(ctx context.Context, tx pgx.Tx, tenant, owner, id string, a *Approval) error {
	// 把原状态、审批绑定和证据缺失都作为更新条件，任一条件不再成立就拒绝收尾。
	// 原操作只查创建记录，目标编号还要排除种子占用。到期判断和完成时间共用
	// 同一次数据库取时，不能用事务开始时间或审批到期时间代替实际完成时间。
	rows, err := tx.Query(ctx, `
		with clock as (select clock_timestamp() as now)
		update agent_runs r
		set status='failed', error_code=$8, error_stage='reconciliation', error_op='verify', finished_at=clock.now
		from approvals a, clock
		where r.tenant_id=$1 and r.id=$2 and r.created_by=$3 and r.mode='create_issue'
		  and r.status='pending_verification' and r.approver_user_id=$5 and r.execution_version=$6
		  and a.run_id is not null and array[a.tenant_id,a.run_id]=array[r.tenant_id,r.id]
		  and a.approval_id=$4 and a.requester_user_id=r.created_by and a.approver_user_id=r.approver_user_id
		  and a.status='approved' and a.decided_by=a.approver_user_id and a.binding_hash=$7
		  and clock.now >= a.expires_at
		  and r.assistant_message_id is null and r.analysis_summary is null
		  and not exists (select 1 from tool_calls where tenant_id=r.tenant_id and run_id=r.id)
		  and not exists (select 1 from issues where tenant_id=r.tenant_id and source='created'
		                  and create_operation_id=a.operation_id)
		  and not exists (select 1 from issues where tenant_id=r.tenant_id and issue_id=a.issue_id)
		returning (r.id=$2 and r.status='failed' and r.error_code=$8 and r.error_stage='reconciliation'
		           and r.error_op='verify' and r.finished_at=clock.now) is true`,
		tenant, id, owner, a.ApprovalID, a.ApproverUserID, a.ExecutionVersion, a.BindingHash, issueWriteNotCommitted)
	if err != nil {
		return createIssueError(ctx, "close uncommitted issue run", err)
	}

	// 必须恰好更新一行，且 RETURNING 校验的实际终态和完成时间都符合预期。
	// 零行、多行或字段不符时让外层回滚，不能把更新失败当作无需修改。
	valid, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[bool])
	if err != nil {
		return createIssueError(ctx, "read issue reconciliation update", err)
	}
	if !valid {
		return ErrInvalidApprovalData
	}
	return nil
}
