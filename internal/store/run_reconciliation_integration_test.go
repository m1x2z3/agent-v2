package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// 六表共用一条语句的快照。只有预期收尾时才排除指定 Run 允许变化的五列。
func reconciliationSnapshot(t *testing.T, st *Store, closing string) string {
	t.Helper()
	var data string
	err := st.pool.QueryRow(t.Context(), `select jsonb_build_array(
		(select jsonb_agg(a order by tenant_id,approval_id) from approvals a),
		(select jsonb_agg(i order by tenant_id,issue_id) from issues i),
		(select jsonb_agg(case when id=$1 then to_jsonb(r)-'status'-'error_code'-'error_stage'-'error_op'-'finished_at'
			else to_jsonb(r) end order by tenant_id,id) from agent_runs r),
		(select jsonb_agg(c order by tenant_id,id) from conversations c),
		(select jsonb_agg(m order by tenant_id,conversation_id,sequence) from messages m),
		(select jsonb_agg(t order by tenant_id,run_id,sequence) from tool_calls t)
		)::text`, closing).Scan(&data)
	if err != nil {
		t.Fatalf("读取核对快照失败：%T", err)
	}
	return data
}

func historicalRun(n int) StartRunParams {
	p := startRunParams(fmt.Sprintf("history-%d", n), fmt.Sprintf("key-%d", n), "private-question")
	p.RunID = fmt.Sprintf("run_00000000-0000-4000-8000-%012d", n)
	p.TenantID, p.UserID, p.ApproverUserID = "issue-team", "issue-user", "reviewer"
	p.Mode, p.ParentDeadline = RunModeCreateIssue, time.Now().Add(time.Minute)
	return p
}

// 临期数据只模拟历史挂单。真实批准、执行、核对都使用生产事务和数据库时间。
func historicalApproval(t *testing.T, st *Store, n int) (StartRunParams, Approval) {
	t.Helper()
	p := historicalRun(n)
	ctx, tx := documentTestTx(t, st)
	a := approvalVector()
	a.RequestKey, a.RunID, a.ExecutionVersion = "", &p.RunID, 1
	a.ApprovalID, a.OperationID, a.IssueID = fmt.Sprintf("apr_%032x", n), fmt.Sprintf("op_%032x", n), fmt.Sprintf("NEW-%032x", n)
	// 先确定到期时间，再从中倒推 24 小时。原单一旦插入就不再重签或调整时间。
	if tx.QueryRow(ctx, `select clock_timestamp()+interval '5 seconds'`).Scan(&a.ExpiresAt) != nil {
		t.Fatal("读取数据库时间失败")
	}
	a.CreatedAt = a.ExpiresAt.Add(-24 * time.Hour)
	hash, err := ApprovalBindingHash(a.BindingInput())
	if err != nil {
		t.Fatal("计算临期绑定失败")
	}
	a.BindingHash = hash
	insert := func(sql string, args ...any) {
		t.Helper()
		if tag, err := tx.Exec(ctx, sql, args...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("历史挂单写入未命中一行：%T", err)
		}
	}
	// 保证会话、消息、申请、审批顺序正确，并在有效草拟期限内完成挂单。
	insert(`insert into conversations(tenant_id,id,created_by,created_at,updated_at) values($1,$2,$3,$4,$5)`,
		p.TenantID, p.ConversationID, p.UserID, a.CreatedAt.Add(-3*time.Second), a.CreatedAt)
	insert(`insert into messages(tenant_id,conversation_id,id,sequence,role,content,created_at) values($1,$2,$3,1,'user',$4,$5)`,
		p.TenantID, p.ConversationID, p.UserMessageID, p.Question, a.CreatedAt.Add(-2*time.Second))
	insert(`insert into agent_runs(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,model,created_by,
		approver_user_id,created_at,mode,status,execution_version,draft_deadline_at)
		values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'create_issue','running',1,clock_timestamp()+interval '1 minute')`,
		p.TenantID, p.RunID, p.ConversationID, p.UserMessageID, p.RequestID, p.IdempotencyKey, p.Model, p.UserID, p.ApproverUserID, a.CreatedAt.Add(-time.Second))
	insert(`insert into approvals(tenant_id,approval_id,requester_user_id,approver_user_id,run_id,operation_id,tool_name,tool_version,
		target_kind,require_absent,issue_id,title,description,kind,initial_status,binding_hash,status,created_at,expires_at)
		values($1,$2,$3,$4,$5,$6,'create_issue',1,'local_issue',true,$7,$8,$9,'bug','open',$10,'pending',$11,$12)`,
		a.TenantID, a.ApprovalID, a.RequesterUserID, a.ApproverUserID, p.RunID, a.OperationID, a.IssueID, a.Title, a.Description, hash, a.CreatedAt, a.ExpiresAt)
	insert(`update agent_runs set status='waiting_approval' where tenant_id=$1 and id=$2`, p.TenantID, p.RunID)
	// 提交触发双表约束，再从详情验证无用量的历史快照。
	if tx.Commit(ctx) != nil {
		t.Fatal("历史挂单提交失败")
	}
	r := workflowResult(t, st, p, RunStatusWaitingApproval)
	if r.Run.TokenUsage != nil || r.Run.Approval == nil || !r.Run.Approval.ExpiresAt.Equal(a.ExpiresAt) {
		t.Fatal("历史单期限或空用量不符")
	}
	return p, a
}

func waitForReconciliation(t *testing.T, q rowQuerier, waiting int, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	if workflowBarrier(ctx, q, waiting, at) != nil {
		t.Fatal("未在预算内观察到锁等待或到期")
	}
}

func checkReconciliation(t *testing.T, st *Store, p StartRunParams, status RunStatus, code string, changed bool) {
	t.Helper()
	var closing string
	if changed {
		closing = p.RunID
	}
	before := reconciliationSnapshot(t, st, closing)
	trace := &workflowTrace{}
	target := tracedWorkflowStore(t, st, trace)
	got, err := target.ReconcileIssueRun(t.Context(), p.TenantID, p.UserID, p.RunID)
	want := ReconcileIssueRunResult{RunID: p.RunID, Status: status, ErrorCode: code, Changed: changed}
	if err != nil || got != want || trace.inserts.Load() != 0 || before != reconciliationSnapshot(t, st, closing) {
		t.Fatalf("核对结论、写尝试或六表快照错误：%s changed=%t err=%T", got.Status, got.Changed, err)
	}
}

func reconciliationError(t *testing.T, st *Store, p StartRunParams, want error) {
	t.Helper()
	before := reconciliationSnapshot(t, st, "")
	got, err := st.ReconcileIssueRun(t.Context(), p.TenantID, p.UserID, p.RunID)
	if !errors.Is(err, want) || got != (ReconcileIssueRunResult{}) || before != reconciliationSnapshot(t, st, "") {
		t.Fatalf("核对失败分类或快照不符，预期 %v，实际 %T", want, err)
	}
}

func TestIntegrationIssueReconciliation(t *testing.T) {
	integrationDSN(t)
	// 三个独立入口用于按基本块计数，不能在核对专用场景预先调用写原语。
	t.Run("first_success", testReconciliationSuccess)
	t.Run("reconcile_only", func(t *testing.T) { testReconciliationClose(t, false) })
	t.Run("late_execution", func(t *testing.T) { testReconciliationClose(t, true) })
	t.Run("permissions", testReconciliationPermissions)
	t.Run("ineligible", testReconciliationIneligible)
	t.Run("other_outcomes", testReconciliationOtherOutcomes)
	t.Run("early_failure", testReconciliationEarlyFailure)
	t.Run("corruption", testReconciliationCorruption)
	t.Run("rollback", testReconciliationRollback)
	t.Run("cleanup_deadline", testReconciliationCleanupDeadline)
	t.Run("locks", testReconciliationLocks)
	t.Run("concurrent", testReconciliationConcurrent)
}

func testReconciliationEarlyFailure(t *testing.T) {
	for _, code := range []string{"APPROVAL_EXPIRED", issueWriteNotCommitted} {
		t.Run(code, func(t *testing.T) {
			st, p := workflowFixture(t)
			a := workflowPause(t, st, p)
			workflowApprove(t, st, a)
			ctx := t.Context()
			// 保留真实批准与数据库约束，只模拟错误写方提前宣告过期，或预填未来的完成时间。
			if code == "APPROVAL_EXPIRED" {
				workflowSQL(t, st, `update agent_runs set status='failed', error_code=$2, finished_at=clock_timestamp() where id=$1`, p.RunID, code)
			} else {
				workflowSQL(t, st, migrationCloseSQL, p.RunID, code, "reconciliation", "verify", a.ExpiresAt)
			}
			before := reconciliationSnapshot(t, st, "")
			// 列表、详情、决定重放和核对都必须拒绝损坏的终态，不能改写原单或触发执行。
			page := ListRunsParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, Limit: 10}
			if got, err := st.ListRuns(ctx, page); !errors.Is(err, ErrInvalidApprovalData) || len(got) != 0 {
				t.Error("列表未拒绝异常时间")
			}
			if _, err := st.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrInvalidApprovalData) {
				t.Error("Run 详情未拒绝异常时间")
			}
			if _, err := st.GetApproval(ctx, p.TenantID, a.ApprovalID, p.ApproverUserID); !errors.Is(err, ErrInvalidApprovalData) {
				t.Error("审批详情未拒绝异常时间")
			}
			requireDecisionError(t, st, approvalDecision(a, ApprovalStatusApproved), ErrInvalidApprovalData)
			reconciliationError(t, st, p, ErrInvalidApprovalData)
			if before != reconciliationSnapshot(t, st, "") {
				t.Fatal("异常终态读取改变了持久化数据")
			}
		})
	}
}

type delayedReconciliationRollback struct {
	pgx.Tx
	parent   context.Context
	observed bool
}

func (tx *delayedReconciliationRollback) Rollback(cleanup context.Context) error {
	// 只延迟真实回滚，保证查询时尚未到期，且等待不会超过独立清理期限。
	if tx.parent.Err() == nil {
		select {
		case <-tx.parent.Done():
			tx.observed = true
		case <-cleanup.Done():
			return cleanup.Err()
		}
	}
	return tx.Tx.Rollback(cleanup)
}

func testReconciliationCleanupDeadline(t *testing.T) {
	st, p := workflowFixture(t)
	workflowApprove(t, st, workflowPause(t, st, p))
	before := reconciliationSnapshot(t, st, "")
	_, tx := documentTestTx(t, st)
	// 已批准但未到期的 Run 走只读分支，跨期回滚应释放锁并丢弃暂定结果。
	parent, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	delayed := &delayedReconciliationRollback{Tx: tx, parent: parent}
	got, err := reconcileIssueRunTx(parent, delayed, p.TenantID, p.UserID, p.RunID)
	if !delayed.observed || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errApprovalRollback) || got != (ReconcileIssueRunResult{}) {
		t.Fatalf("只读回滚跨期未正确丢弃结果：跨期=%t err=%T", delayed.observed, err)
	}
	if before != reconciliationSnapshot(t, st, "") {
		t.Fatal("只读回滚跨期改变了原始数据")
	}
}

func testReconciliationSuccess(t *testing.T) {
	st, p := workflowFixture(t)
	a := workflowPause(t, st, p)
	ref := workflowApprove(t, st, a)
	checkReconciliation(t, st, p, RunStatusPendingVerification, "", false)
	trace := &workflowTrace{}
	if _, err := tracedWorkflowStore(t, st, trace).ResumeApprovedIssue(t.Context(), ref); err != nil || trace.inserts.Load() != 1 {
		t.Fatal("未到期核对阻断首次执行")
	}
	requireIssueCount(t, st, 1)
	want := workflowResult(t, st, p, RunStatusSucceeded)
	if st.RemoveMembership(t.Context(), p.ApproverUserID, p.TenantID) != nil {
		t.Fatal("移除审批人失败")
	}
	checkReconciliation(t, st, p, RunStatusSucceeded, "", false)
	if want.IssueID != a.IssueID || !reflect.DeepEqual(want, workflowResult(t, st, p, RunStatusSucceeded)) {
		t.Fatal("审批人离开后原结果发生变化")
	}
}

func testReconciliationClose(t *testing.T, late bool) {
	st, _ := workflowFixture(t)
	p, a := historicalApproval(t, st, 1)
	ref := workflowApprove(t, st, a)
	waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
	checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, true)
	before := reconciliationSnapshot(t, st, "")
	// 原引用仍未被消费。迟到执行应在读取 Run 状态时被拦截，不能走到写原语。
	if late {
		tr := &workflowTrace{}
		if _, err := tracedWorkflowStore(t, st, tr).ResumeApprovedIssue(t.Context(), ref); !errors.Is(err, ErrApprovalResumeState) || tr.inserts.Load() != 0 {
			t.Fatal("迟到执行未在写入前被拒绝")
		}
	}
	// 检查详情、列表和同键重放指向同一个失败终态，并保留原请求、消息和空用量。
	r := workflowResult(t, st, p, RunStatusFailed).Run
	if r.ErrorCode != issueWriteNotCommitted || r.ErrorStage != "reconciliation" || r.ErrorOp != "verify" ||
		r.FinishedAt == nil || r.FinishedAt.Before(a.ExpiresAt) || r.RequestID != p.RequestID || r.UserMessageID != p.UserMessageID ||
		r.TokenUsage != nil || r.Approval == nil || r.Approval.Status != ApprovalStatusApproved {
		t.Fatal("核对终态或历史字段不符")
	}
	ctx := t.Context()
	rows, err := st.ListRuns(ctx, ListRunsParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, Limit: 2})
	if err != nil || len(rows) != 1 || rows[0].ID != p.RunID || rows[0].Status != r.Status || rows[0].ErrorCode != r.ErrorCode ||
		rows[0].FinishedAt == nil || !rows[0].FinishedAt.Equal(*r.FinishedAt) {
		t.Fatal("核对后的列表摘要不符")
	}
	if replay, fresh, err := st.StartRun(ctx, p); err != nil || fresh || replay.ID != p.RunID || replay.Status != r.Status {
		t.Fatal("原键未命中已关闭的 Run")
	}
	// 重复同意只读取原决定，反向决定仍冲突，重复核对不得刷新完成时间。
	checkApprovedReplay(t, st, a)
	checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, false)
	if before != reconciliationSnapshot(t, st, "") {
		t.Fatal("迟到执行、重放或重复核对修改了历史")
	}
	requireIssueCount(t, st, 0)
}

func checkApprovedReplay(t *testing.T, st *Store, a Approval) {
	t.Helper()
	got, err := st.GetApproval(t.Context(), a.TenantID, a.ApprovalID, a.ApproverUserID)
	if err != nil || got.Status != ApprovalStatusApproved || got.BindingHash != a.BindingHash {
		t.Fatal("原批准或摘要丢失")
	}
	d, err := st.DecideApproval(t.Context(), approvalDecision(a, ApprovalStatusApproved))
	if err != nil || d.Changed || d.Resume != nil || !reflect.DeepEqual(got, d.Approval) {
		t.Fatal("重复同意更改决定或发放了引用")
	}
	requireDecisionError(t, st, approvalDecision(a, ApprovalStatusRejected), ErrApprovalAlreadyDecided)
}

func testReconciliationPermissions(t *testing.T) {
	st, p := workflowFixture(t)
	a := workflowPause(t, st, p)
	workflowApprove(t, st, a)
	ctx := t.Context()
	// 审批人、其他管理员和跨团队成员都不能由响应推断 Run 是否存在。
	for _, user := range []string{p.ApproverUserID, "admin"} {
		q := p
		q.UserID = user
		reconciliationError(t, st, q, ErrRunNotFound)
	}
	q := p
	q.TenantID = "other-team"
	reconciliationError(t, st, q, ErrRunNotFound)
	// 入口身份快照不能替代事务内复查。降级后仍能读，移除、禁用分别返回权限或认证错误。
	if st.SetMembership(ctx, p.UserID, p.TenantID, RoleViewer) != nil {
		t.Fatal("降级失败")
	}
	workflowResult(t, st, p, RunStatusPendingVerification)
	reconciliationError(t, st, p, ErrTeamMemberPermissionDenied)
	if st.RemoveMembership(ctx, p.UserID, p.TenantID) != nil {
		t.Fatal("移除成员失败")
	}
	reconciliationError(t, st, p, ErrTeamMemberTenantAccessDenied)
	if st.SetUserDisabled(ctx, p.UserID, true) != nil {
		t.Fatal("禁用账号失败")
	}
	reconciliationError(t, st, p, ErrTeamMemberOperatorUnauthenticated)
}

func testReconciliationIneligible(t *testing.T) {
	st, p := workflowFixture(t)
	ctx := t.Context()
	// 普通 Run 属于本人但没有写入流程，不能把它们误报为不存在。
	for i, mode := range []RunMode{RunModeAuto, RunModeDocuments} {
		q := historicalRun(i + 10)
		q.ConversationID, q.Mode, q.ApproverUserID = p.ConversationID, mode, ""
		if _, fresh, err := st.StartRun(ctx, q); err != nil || !fresh {
			t.Fatal("普通 Run 初始化失败")
		}
		reconciliationError(t, st, q, ErrRunNotReconcilable)
	}
	workflowStart(t, st, p)
	reconciliationError(t, st, p, ErrRunNotReconcilable)
	if err := st.FailIssueDraft(ctx, FailIssueDraftParams{TenantID: p.TenantID, UserID: p.UserID, RunID: p.RunID, ErrorCode: issueWriteNotCommitted}); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("草拟失败可冒用核对失败码")
	}
	if st.FinishIssueDraftNeedInput(ctx, IssueDraftNeedInputParams{TenantID: p.TenantID, UserID: p.UserID, RunID: p.RunID}) != nil {
		t.Fatal("澄清收尾失败")
	}
	reconciliationError(t, st, p, ErrRunNotReconcilable)
	// 同为 APPROVAL_EXPIRED，只有真正批准并由 B 记录的失败才能返回原终态。
	waiting, a := historicalApproval(t, st, 2)
	reconciliationError(t, st, waiting, ErrRunNotReconcilable)
	expired, b := historicalApproval(t, st, 3)
	ref := workflowApprove(t, st, b)
	waitForReconciliation(t, st.pool, 0, b.ExpiresAt)
	if !a.ExpiresAt.Before(b.ExpiresAt) || workflowResult(t, st, waiting, RunStatusFailed).Run.ErrorCode != "APPROVAL_EXPIRED" {
		t.Fatal("未决定审批未派生过期")
	}
	reconciliationError(t, st, waiting, ErrRunNotReconcilable)
	if _, err := st.ResumeApprovedIssue(ctx, ref); err != nil {
		t.Fatal("过期执行未落库")
	}
	checkReconciliation(t, st, expired, RunStatusFailed, "APPROVAL_EXPIRED", false)
}

func testReconciliationOtherOutcomes(t *testing.T) {
	st, p := workflowFixture(t)
	ctx := t.Context()
	// 被拒绝、草拟失败和派生超时都没有批准事实，不能做执行核对。
	rejected := workflowPause(t, st, p)
	if d, err := st.DecideApproval(ctx, approvalDecision(rejected, ApprovalStatusRejected)); err != nil || !d.Changed || d.Resume != nil {
		t.Fatal("拒绝决定未生效")
	}
	reconciliationError(t, st, p, ErrRunNotReconcilable)
	q := historicalRun(2)
	q.ConversationID = p.ConversationID
	workflowStart(t, st, q)
	if st.FailIssueDraft(ctx, FailIssueDraftParams{TenantID: q.TenantID, UserID: q.UserID, RunID: q.RunID, ErrorCode: "AGENT_FAILED", ErrorStage: "analysis", ErrorOp: "model"}) != nil {
		t.Fatal("草拟失败未落库")
	}
	reconciliationError(t, st, q, ErrRunNotReconcilable)
	q = historicalRun(3)
	q.ConversationID, q.ParentDeadline = p.ConversationID, time.Now().Add(time.Second)
	r := workflowStart(t, st, q)
	waitForReconciliation(t, st.pool, 0, *r.DraftDeadlineAt)
	if workflowResult(t, st, q, RunStatusFailed).Run.ErrorCode != "ISSUE_DRAFT_TIMEOUT" {
		t.Fatal("未观察到草拟超时")
	}
	reconciliationError(t, st, q, ErrRunNotReconcilable)

	// 批准之后审批人丧失资格会让执行失败，核对必须保留该失败原因。
	q = historicalRun(4)
	q.ConversationID = p.ConversationID
	ref := workflowApprove(t, st, workflowPause(t, st, q))
	if st.SetMembership(ctx, p.ApproverUserID, p.TenantID, RoleViewer) != nil {
		t.Fatal("审批人降级失败")
	}
	if _, err := st.ResumeApprovedIssue(ctx, ref); err != nil {
		t.Fatal("执行前提失败未落库")
	}
	checkReconciliation(t, st, q, RunStatusFailed, "ISSUE_EXECUTION_PRECONDITION_FAILED", false)
	requireIssueCount(t, st, 0)
}

func testReconciliationCorruption(t *testing.T) {
	st, p := workflowFixture(t)
	ref := workflowApprove(t, st, workflowPause(t, st, p))
	// 每次只破坏一种证据。不可变字段用会话临时副本模拟坏数据，不修改或关闭原表保护。
	reject := func(name, sql string, want error) {
		t.Run(name, func(t *testing.T) {
			before := reconciliationSnapshot(t, st, "")
			ctx, tx := documentTestTx(t, st)
			// 重新解析未限定表名，避免复用创建临时副本之前绑定到原表的预编译语句。
			if err := tx.Conn().DeallocateAll(ctx); err != nil {
				t.Fatal("无法清理夹具连接的预编译语句")
			}
			if tag, err := tx.Exec(ctx, sql); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("异常证据构造失败：%T", err)
			}
			got, err := reconcileIssueRunTx(ctx, tx, p.TenantID, p.UserID, p.RunID)
			if !errors.Is(err, want) || got != (ReconcileIssueRunResult{}) || reconciliationSnapshot(t, st, "") != before {
				t.Fatalf("矛盾证据未被拒绝或改变了原记录：%T", err)
			}
		})
	}
	const copyApproval = `create temp table approvals on commit drop as select * from approvals;`
	reject("missing_approval", copyApproval+`delete from approvals`, ErrInvalidApprovalData)
	reject("binding", copyApproval+`update approvals set binding_hash=repeat('0',64)`, ErrInvalidApprovalData)
	reject("requester", copyApproval+`update approvals set requester_user_id='admin'`, ErrInvalidApprovalData)
	reject("version", `create temp table agent_runs on commit drop as select * from agent_runs;update agent_runs set execution_version=2`, ErrInvalidApprovalData)

	// 这些行是人为制造的冲突，并非真实执行事务能留下的部分提交。
	const created = `insert into issues(tenant_id,issue_id,title,description,kind,status,source,created_by,create_operation_id,create_tool_version)
		select tenant_id,issue_id,title,description,kind,'open','created',requester_user_id,operation_id,1 from approvals;`
	reject("same_operation", created, ErrApprovalResumeState)
	reject("different_description", created+`update issues set description='wrong'`, ErrCreateIssueOperationConflict)
	reject("different_operation", created+`update issues set create_operation_id='op_'||repeat('0',32)`, ErrCreateIssueTargetConflict)
	reject("seed", `insert into issues(tenant_id,issue_id,title,description,kind,status,source) select tenant_id,issue_id,title,description,kind,'open','seed' from approvals`, ErrCreateIssueTargetConflict)
	reject("partial_tool", `insert into tool_calls(tenant_id,run_id,id,sequence,tool_name,arguments,output) select tenant_id,id,'x',1,'create_issue','{}','{}' from agent_runs`, ErrApprovalResumeState)

	// 先得到一份真实成功结果，再分别破坏目标、消息关联和工具证据。
	if _, err := st.ResumeApprovedIssue(t.Context(), ref); err != nil {
		t.Fatal("准备成功结果失败")
	}
	for name, sql := range map[string]string{
		"missing_target": `delete from issues`,
		"wrong_id":       `update issues set issue_id='NEW-'||repeat('0',32)`,
		"wrong_creator":  `update issues set created_by='reviewer'`,
		"wrong_title":    `update issues set title='wrong'`,
		"wrong_source":   `update issues set source='seed',created_by=null,create_operation_id=null,create_tool_version=null`,
		"wrong_answer":   `update messages set content='wrong' where role='assistant'`,
		"role":           `update messages set role='user' where role='assistant'`,
		"reference":      `create temp table agent_runs on commit drop as select * from agent_runs;update agent_runs set assistant_message_id=user_message_id`,
		"arguments":      `update tool_calls set arguments='{"approval_id":null}'`,
		"output":         `update tool_calls set output='{"issue_id":null}'`,
		"sequence":       `update tool_calls set sequence=2`,
		"missing_tool":   `delete from tool_calls`,
		"extra_tool":     `insert into tool_calls(tenant_id,run_id,id,sequence,tool_name,arguments,output) select tenant_id,run_id,'extra',2,tool_name,arguments,output from tool_calls`,
	} {
		reject(name, sql, ErrApprovalResumeState)
	}
	checkReconciliation(t, st, p, RunStatusSucceeded, "", false)
}

func testReconciliationRollback(t *testing.T) {
	st, _ := workflowFixture(t)
	p, a := historicalApproval(t, st, 1)
	workflowApprove(t, st, a)
	waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
	// 拦掉唯一的条件更新，零行不能伪装成只读核对成功。
	mustExec(t, st, `create function skip_close() returns trigger language plpgsql as $$begin return null; end$$;
		create trigger skip_close before update on agent_runs for each row execute function skip_close()`)
	reconciliationError(t, st, p, pgx.ErrNoRows)
	// 允许 UPDATE 成功，直到 COMMIT 才明确拒绝；调用方不能拿到暂定终态。
	mustExec(t, st, `drop trigger skip_close on agent_runs;
		create function reject_close() returns trigger language plpgsql as $$begin raise exception 'private-close' using errcode='23514'; end$$;
		create constraint trigger reject_close after update on agent_runs deferrable initially deferred for each row execute function reject_close()`)
	before := reconciliationSnapshot(t, st, "")
	got, err := st.ReconcileIssueRun(t.Context(), p.TenantID, p.UserID, p.RunID)
	requireDocumentSQLState(t, err, "23514")
	if !errors.Is(err, ErrApprovalCommitFailed) || errors.Is(err, ErrRunCommitUnknown) || got != (ReconcileIssueRunResult{}) || before != reconciliationSnapshot(t, st, "") {
		t.Fatal("明确回滚被误报为提交未知或交付了暂定结果")
	}
	assertIssueRedacted(t, err, "private-close")
	mustExec(t, st, `drop trigger reject_close on agent_runs`)
	checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, true)
}

type reconciliationOutcome struct {
	result ReconcileIssueRunResult
	err    error
}

func asyncReconciliation(ctx context.Context, st *Store, p StartRunParams) <-chan reconciliationOutcome {
	done := make(chan reconciliationOutcome, 1)
	go func() {
		r, err := st.ReconcileIssueRun(ctx, p.TenantID, p.UserID, p.RunID)
		done <- reconciliationOutcome{r, err}
	}()
	return done
}

func testReconciliationLocks(t *testing.T) {
	st, p := workflowFixture(t)
	workflowApprove(t, st, workflowPause(t, st, p))
	before := reconciliationSnapshot(t, st, "")
	// 分别卡住权限检查和证据查询，局部超时不能被解释为无写入证据。
	for name, sql := range map[string]string{
		"tenant":   `select id from tenants for no key update`,
		"member":   `select user_id from memberships for update`,
		"evidence": `lock table issues in access exclusive mode`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, tx := documentTestTx(t, st)
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Fatal("加锁失败")
			}
			short := &Store{pool: st.pool, timeout: 200 * time.Millisecond}
			got, err := short.ReconcileIssueRun(ctx, p.TenantID, p.UserID, p.RunID)
			if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || got != (ReconcileIssueRunResult{}) {
				t.Fatal("局部超时返回了核对结果或失去错误分类")
			}
		})
	}
	// 先提交撤权。已经在排队的核对必须看到新角色。
	ctx, tx := documentTestTx(t, st)
	if _, err := tx.Exec(ctx, `update memberships set role='viewer' where tenant_id=$1 and user_id=$2`, p.TenantID, p.UserID); err != nil {
		t.Fatal("撤权失败")
	}
	done := asyncReconciliation(ctx, st, p)
	waitForReconciliation(t, tx, 1, time.Time{})
	if tx.Commit(ctx) != nil {
		t.Fatal("撤权未提交")
	}
	if out := <-done; !errors.Is(out.err, ErrTeamMemberPermissionDenied) || out.result != (ReconcileIssueRunResult{}) {
		t.Fatal("锁后未重新检查角色")
	}
	// 反向排队：核对拿到成员锁后，撤权必须等核对结束才能生效。
	if st.SetMembership(ctx, p.UserID, p.TenantID, RoleDeveloper) != nil {
		t.Fatal("恢复权限失败")
	}
	ctx, holder := documentTestTx(t, st)
	if _, err := inspectIssueRunTx(ctx, holder, p.TenantID, p.UserID, p.RunID); err != nil {
		t.Fatal("锁住核对证据失败")
	}
	revoked := make(chan error, 1)
	go func() { revoked <- st.SetMembership(ctx, p.UserID, p.TenantID, RoleViewer) }()
	waitForReconciliation(t, holder, 1, time.Time{})
	got, err := reconcileIssueRunTx(ctx, holder, p.TenantID, p.UserID, p.RunID)
	if err != nil || got != (ReconcileIssueRunResult{RunID: p.RunID, Status: RunStatusPendingVerification}) || <-revoked != nil {
		t.Fatal("核对与撤权顺序错误")
	}
	reconciliationError(t, st, p, ErrTeamMemberPermissionDenied)
	if before != reconciliationSnapshot(t, st, "") {
		t.Fatal("超时或撤权改变了业务数据")
	}
}

func testReconciliationConcurrent(t *testing.T) {
	t.Run("execution_commit", func(t *testing.T) { executionBeforeReconciliation(t, true) })
	t.Run("execution_rollback", func(t *testing.T) { executionBeforeReconciliation(t, false) })
	t.Run("verify_live", func(t *testing.T) { reconciliationBeforeExecution(t, false) })
	t.Run("verify_expired", func(t *testing.T) { reconciliationBeforeExecution(t, true) })
	t.Run("two_closers", func(t *testing.T) {
		st, _ := workflowFixture(t)
		p, a := historicalApproval(t, st, 1)
		workflowApprove(t, st, a)
		waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
		before := reconciliationSnapshot(t, st, p.RunID)
		// 表锁让两条核对请求都直接阻塞在本连接，避免行锁队列只显示队首。
		ctx, tx := documentTestTx(t, st)
		if _, err := tx.Exec(ctx, `lock table tenants in access exclusive mode`); err != nil {
			t.Fatal("阻塞核对失败")
		}
		first, second := asyncReconciliation(ctx, st, p), asyncReconciliation(ctx, st, p)
		waitForReconciliation(t, tx, 2, time.Time{})
		if tx.Rollback(ctx) != nil {
			t.Fatal("释放并发核对失败")
		}
		// 两者必须取得相同终态，但只能有一个请求报告实际变更。
		a1, a2 := <-first, <-second
		want := ReconcileIssueRunResult{RunID: p.RunID, Status: RunStatusFailed, ErrorCode: issueWriteNotCommitted}
		if a1.err != nil || a2.err != nil || a1.result.Changed == a2.result.Changed {
			t.Fatal("并发收尾次数错误")
		}
		a1.result.Changed, a2.result.Changed = false, false
		if a1.result != want || a2.result != want || before != reconciliationSnapshot(t, st, p.RunID) {
			t.Fatal("并发结果或快照不一致")
		}
		checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, false)
	})
}

func executionBeforeReconciliation(t *testing.T, commit bool) {
	st, _ := workflowFixture(t)
	ctx, tx := documentTestTx(t, st)
	p, a := historicalApproval(t, st, 1)
	ref := workflowApprove(t, st, a)
	// 在执行事务内看到目标，而旁路连接仍只能看到待核对。
	if !ref.consume() || lockTeamMemberTenant(ctx, tx, p.TenantID) != nil {
		t.Fatal("执行取锁失败")
	}
	if r, err := executeApprovalTx(ctx, tx, ref); err != nil || r.IssueID != a.IssueID {
		t.Fatal("执行未写入原目标")
	}
	requireIssueCount(t, st, 0)
	workflowResult(t, st, p, RunStatusPendingVerification)
	done := asyncReconciliation(ctx, st, p)
	waitForReconciliation(t, tx, 1, time.Time{})
	var live bool
	if tx.QueryRow(ctx, `select clock_timestamp()<$1 and exists(select 1 from issues where issue_id=$2)`, a.ExpiresAt, a.IssueID).Scan(&live) != nil || !live {
		t.Fatal("未在期限内观察到执行插入及核对排队")
	}
	// 跨期才释放执行锁。核对必须按实际提交结果决定是否允许关闭。
	waitForReconciliation(t, tx, 1, a.ExpiresAt)
	want := ReconcileIssueRunResult{RunID: p.RunID, Status: RunStatusSucceeded}
	if commit {
		if tx.Commit(ctx) != nil {
			t.Fatal("执行提交失败")
		}
		requireIssueCount(t, st, 1)
	} else {
		if tx.Rollback(ctx) != nil {
			t.Fatal("执行回滚失败")
		}
		want.Status, want.ErrorCode, want.Changed = RunStatusFailed, issueWriteNotCommitted, true
		requireIssueCount(t, st, 0)
	}
	if out := <-done; out.err != nil || out.result != want {
		t.Fatal("锁后未看到真实执行结果")
	}
	checkReconciliation(t, st, p, want.Status, want.ErrorCode, false)
}

func reconciliationBeforeExecution(t *testing.T, expired bool) {
	st, p := workflowFixture(t)
	tr := &workflowTrace{}
	target := tracedWorkflowStore(t, st, tr)
	// 两个场景都只使用第一次同意的引用；临期单在批准后等到真实到期。
	var a Approval
	if expired {
		p, a = historicalApproval(t, st, 1)
	} else {
		a = workflowPause(t, st, p)
	}
	ref := workflowApprove(t, st, a)
	if expired {
		waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
	}
	ctx, tx := documentTestTx(t, st)
	if d, err := inspectIssueRunTx(ctx, tx, p.TenantID, p.UserID, p.RunID); err != nil || (d.closeApproval != nil) != expired {
		t.Fatal("核对未能先锁定原记录")
	}
	done := make(chan error, 1)
	go func() { _, err := target.ResumeApprovedIssue(ctx, ref); done <- err }()
	waitForReconciliation(t, tx, 1, time.Time{})
	// 在原事务内完成核对再释放锁；未到期可以首次执行，已关闭则必须在插入前返回。
	r, err := reconcileIssueRunTx(ctx, tx, p.TenantID, p.UserID, p.RunID)
	execErr := <-done
	if err != nil || r.Changed != expired || r.RunID != p.RunID {
		t.Fatal("核对未按预期结束")
	}
	if expired {
		if r.ErrorCode != issueWriteNotCommitted || !errors.Is(execErr, ErrApprovalResumeState) || tr.inserts.Load() != 0 {
			t.Fatal("已关闭仍尝试执行")
		}
		workflowResult(t, st, p, RunStatusFailed)
	} else {
		if r.Status != RunStatusPendingVerification || execErr != nil || tr.inserts.Load() != 1 {
			t.Fatal("首次执行被阻断")
		}
		workflowResult(t, st, p, RunStatusSucceeded)
	}
}

func TestIntegrationIssueWriteLostCommitResponse(t *testing.T) {
	integrationDSN(t)
	for _, phase := range []string{"approval", "execution", "reconciliation"} {
		t.Run(phase, func(t *testing.T) {
			st, p := workflowFixture(t)
			target, observed := workflowLostCommit(t, st)
			ctx := t.Context()
			// 仅目标事务走故障连接。前置批准和后续观察均使用独立正常连接。
			var a Approval
			if phase == "execution" {
				a = workflowPause(t, st, p)
			} else {
				p, a = historicalApproval(t, st, 1)
			}
			unknown := ErrApprovalCommitUnknown
			var err error
			switch phase {
			case "approval":
				var d DecideApprovalResult
				d, err = target.DecideApproval(ctx, approvalDecision(a, ApprovalStatusApproved))
				if d != (DecideApprovalResult{}) {
					t.Fatal("批准未知仍交付决定或引用")
				}
			case "execution":
				var r RunResult
				r, err = target.ResumeApprovedIssue(ctx, workflowApprove(t, st, a))
				if !reflect.DeepEqual(r, RunResult{}) {
					t.Fatal("执行未知仍交付暂定结果")
				}
			case "reconciliation":
				workflowApprove(t, st, a)
				waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
				before := reconciliationSnapshot(t, st, p.RunID)
				unknown = ErrRunCommitUnknown
				var r ReconcileIssueRunResult
				r, err = target.ReconcileIssueRun(ctx, p.TenantID, p.UserID, p.RunID)
				if r != (ReconcileIssueRunResult{}) || before != reconciliationSnapshot(t, st, p.RunID) {
					t.Fatal("核对未知交付了结果或改动超出五列")
				}
			}
			if !observed.exactlyOnce() || !errors.Is(err, unknown) {
				t.Fatalf("未捕获成功 COMMIT 或未知分类不符：%T", err)
			}
			// 观察到成功提交后先查原单，不能通过重新执行消除不确定性。
			checkApprovedReplay(t, st, a)
			switch phase {
			case "approval":
				workflowResult(t, st, p, RunStatusPendingVerification)
				checkReconciliation(t, st, p, RunStatusPendingVerification, "", false)
				waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
				checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, true)
			case "execution":
				r := workflowResult(t, st, p, RunStatusSucceeded)
				var unique bool
				if r.IssueID != a.IssueID || ctx.Err() != nil || st.pool.QueryRow(ctx, `select (select count(*)=1 from messages where role='assistant') and (select count(*)=1 from tool_calls)`).Scan(&unique) != nil || !unique {
					t.Fatal("执行丢确认后的原结果不唯一")
				}
				requireIssueCount(t, st, 1)
				checkReconciliation(t, st, p, RunStatusSucceeded, "", false)
				return
			}
			if workflowResult(t, st, p, RunStatusFailed).Run.ErrorCode != issueWriteNotCommitted {
				t.Fatal("未查到核对终态")
			}
			requireIssueCount(t, st, 0)
			checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, false)
		})
	}
}
