package store

import (
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestIntegrationIssueReconciliationMigration(t *testing.T) {
	integrationDSN(t)
	t.Run("upgrade", testReconciliationUpgrade)
	t.Run("legacy_conflict", func(t *testing.T) {
		st, _ := reconciliationV12(t)
		p := migrationRun(1)
		workflowStart(t, st, p)
		// 旧版允许无单草拟失败占用新码。升级必须停下，不能将历史记录重新解释成核对失败。
		workflowSQL(t, st, `update agent_runs set status='failed',error_code=$1,finished_at=clock_timestamp() where id=$2`, issueWriteNotCommitted, p.RunID)
		before := reconciliationHistory(t, st)
		requireFailedReconciliationMigration(t, st, st.Migrate(t.Context()), before)
	})
}

func reconciliationV12(t *testing.T) (*Store, map[string]string) {
	t.Helper()
	st, _ := newIntegrationStore(t)
	files, err := migrationFS()
	if err != nil {
		t.Fatal("迁移目录不可读")
	}
	all, err := loadMigrations(files)
	if err != nil {
		t.Fatal("迁移清单不可读")
	}
	// 使用嵌入文件原始字节保留校验和，故障只注入内存里的 0013 副本。
	history := map[string]string{}
	for _, m := range all {
		raw, err := fs.ReadFile(files, m.name)
		if err != nil {
			t.Fatal("迁移文件不可读")
		}
		if m.version == 13 {
			if migrate(t.Context(), st.pool, st.timeout, mapFSOf(history)) != nil || countMigrations(t, st) != 12 {
				t.Fatal("无法初始化 0012")
			}
			history[m.name] = string(raw) + "\nselect 1/0;"
			break
		}
		history[m.name] = string(raw)
	}
	// 只在旧结构下准备账号和会话，后续业务数据都从这个版本开始积累。
	mustExec(t, st, `insert into users(id,username,password_hash) values('issue-user','owner','fixture'),('reviewer','reviewer','fixture');
		insert into tenants(id,name,created_by) values ('issue-team','Team','issue-user'),('local','Local','issue-user');
		insert into memberships(user_id,tenant_id,role) values ('issue-user','issue-team','developer'),('reviewer','issue-team','maintainer');
		insert into conversations(tenant_id,id,created_by) values('issue-team','conv','issue-user')`)
	return st, history
}

func migrationRun(n int) StartRunParams {
	p := historicalRun(n)
	p.ConversationID = "conv"
	return p
}

func reconciliationHistory(t *testing.T, st *Store) string {
	t.Helper()
	var versions string
	if st.pool.QueryRow(t.Context(), `select jsonb_agg(m order by version)::text from schema_migrations m where version<=12`).Scan(&versions) != nil {
		t.Fatal("读取历史迁移记录失败")
	}
	return versions + reconciliationSnapshot(t, st, "")
}

func requireFailedReconciliationMigration(t *testing.T, st *Store, err error, before string) {
	t.Helper()
	if err == nil || err.Error() != "store: migration 0013_run_reconciliation.sql failed" || countMigrations(t, st) != 12 || before != reconciliationHistory(t, st) {
		t.Fatal("0013 未按预期中止或改变了历史数据")
	}
}

func migrationHistoryFixtures(t *testing.T, st *Store) (StartRunParams, Approval) {
	t.Helper()
	ctx := t.Context()
	// 原模式、手工审批、等待与拒绝均不应因新的核对终态而改变。
	for i, mode := range []RunMode{RunModeAuto, RunModeDocuments} {
		p := migrationRun(i + 1)
		p.Mode, p.ApproverUserID = mode, ""
		if _, fresh, err := st.StartRun(ctx, p); err != nil || !fresh {
			t.Fatal("初始化旧模式失败")
		}
	}
	v := approvalVector()
	createPending(t, st, CreateApprovalRequest{TenantID: v.TenantID, RequesterUserID: v.RequesterUserID, ApproverUserID: v.ApproverUserID, RequestKey: v.RequestKey, Title: v.Title, Description: v.Description, Kind: v.Kind})
	workflowPause(t, st, migrationRun(3))
	rejected := workflowPause(t, st, migrationRun(4))
	if d, err := st.DecideApproval(ctx, approvalDecision(rejected, ApprovalStatusRejected)); err != nil || !d.Changed {
		t.Fatal("旧拒绝决定失败")
	}
	// 用真实执行分别生成成功和前提失败，再恢复审批人资格。
	success := workflowPause(t, st, migrationRun(5))
	if r, err := st.ResumeApprovedIssue(ctx, workflowApprove(t, st, success)); err != nil || r.Run.Status != RunStatusSucceeded {
		t.Fatal("旧成功结果缺失")
	}
	ref := workflowApprove(t, st, workflowPause(t, st, migrationRun(6)))
	if st.SetMembership(ctx, v.ApproverUserID, v.TenantID, RoleViewer) != nil {
		t.Fatal("降级失败")
	}
	if r, err := st.ResumeApprovedIssue(ctx, ref); err != nil || r.Run.ErrorCode != "ISSUE_EXECUTION_PRECONDITION_FAILED" {
		t.Fatal("旧前提失败结果缺失")
	}
	if st.SetMembership(ctx, v.ApproverUserID, v.TenantID, RoleMaintainer) != nil {
		t.Fatal("恢复审批人失败")
	}
	// 两张临期单均先批准。到期后只执行后一张，前一张留给升级前后对照。
	p, a := historicalApproval(t, st, 7)
	workflowApprove(t, st, a)
	_, expired := historicalApproval(t, st, 8)
	late := workflowApprove(t, st, expired)
	waitForReconciliation(t, st.pool, 0, expired.ExpiresAt)
	if r, err := st.ResumeApprovedIssue(ctx, late); err != nil || r.Run.ErrorCode != "APPROVAL_EXPIRED" {
		t.Fatal("旧过期结果缺失")
	}
	return p, a
}

const migrationCloseSQL = `update agent_runs set status='failed',error_code=$2,error_stage=$3,error_op=$4,finished_at=$5 where id=$1`

func requireRejectedClose(t *testing.T, st *Store, deferred bool, id, code string, stage, op, at any) {
	t.Helper()
	before := reconciliationSnapshot(t, st, "")
	ctx, tx := documentTestTx(t, st)
	tag, err := tx.Exec(ctx, migrationCloseSQL, id, code, stage, op, at)
	// 延迟约束必须先命中一行；不能把语句本身报错当作提交保护生效。
	if deferred {
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("未到达延迟检查：%T", err)
		}
		err = tx.Commit(ctx)
	} else if tx.Rollback(ctx) != nil {
		t.Fatal("回滚行级拒绝事务失败")
	}
	requireDocumentSQLState(t, err, "23514")
	if before != reconciliationSnapshot(t, st, "") {
		t.Fatal("非法终态被持久化")
	}
}

func testReconciliationUpgrade(t *testing.T) {
	st, broken := reconciliationV12(t)
	ctx := t.Context()
	p, a := migrationHistoryFixtures(t, st)
	before := reconciliationHistory(t, st)
	// 证明原函数确实拒绝新码，并在注入升级失败后再次证明旧函数仍有效。
	oldReject := func() {
		requireRejectedClose(t, st, true, p.RunID, issueWriteNotCommitted, "reconciliation", "verify", a.ExpiresAt)
	}
	oldReject()
	requireFailedReconciliationMigration(t, st, migrate(ctx, st.pool, st.timeout, mapFSOf(broken)), before)
	oldReject()
	// 两个升级者共用迁移锁；重复运行也只能追加一条历史记录。
	done := make(chan error, 2)
	for range cap(done) {
		go func() { done <- st.Migrate(ctx) }()
	}
	for range cap(done) {
		if <-done != nil {
			t.Error("并发升级失败")
		}
	}
	var n int
	if st.Migrate(ctx) != nil || countMigrations(t, st) != expectedMigrationCount || before != reconciliationHistory(t, st) ||
		st.pool.QueryRow(ctx, `select count(*) from schema_migrations where version=13`).Scan(&n) != nil || n != 1 {
		t.Fatal("重复升级改变了数据、历史校验和或版本数")
	}
	// 字段级负例和真实收尾使用同一张单，排除旧数据本来就不满足条件的可能。
	testReconciliationInvalidClose(t, st, p, a)
	checkReconciliation(t, st, p, RunStatusFailed, issueWriteNotCommitted, true)
	checkApprovedReplay(t, st, a)
	requireRejectedClose(t, st, false, p.RunID, issueWriteNotCommitted, "reconciliation", "verify", a.ExpiresAt)
}

func testReconciliationInvalidClose(t *testing.T, st *Store, p StartRunParams, a Approval) {
	// 无单草拟可进入失败但不能使用新码；等待审批则连失败迁移都不允许。
	draft := migrationRun(9)
	workflowStart(t, st, draft)
	requireRejectedClose(t, st, true, draft.RunID, issueWriteNotCommitted, "reconciliation", "verify", time.Now())
	requireRejectedClose(t, st, false, migrationRun(3).RunID, issueWriteNotCommitted, "reconciliation", "verify", a.ExpiresAt)
	requireRejectedClose(t, st, false, p.RunID, issueWriteNotCommitted, "reconciliation", "verify", nil)
	requireRejectedClose(t, st, true, p.RunID, "UNKNOWN_FAILURE", "reconciliation", "verify", a.ExpiresAt)
	// 分别覆盖 SQL NULL、错误来源、早一微秒及无穷时间。
	for _, tc := range []struct{ stage, op, at any }{
		{nil, "verify", a.ExpiresAt}, {"reconciliation", nil, a.ExpiresAt},
		{"execution", "verify", a.ExpiresAt}, {"reconciliation", "insert", a.ExpiresAt},
		{"reconciliation", "verify", a.ExpiresAt.Add(-time.Microsecond)},
		{"reconciliation", "verify", pgtype.Timestamptz{Valid: true, InfinityModifier: pgtype.Infinity}},
	} {
		requireRejectedClose(t, st, true, p.RunID, issueWriteNotCommitted, tc.stage, tc.op, tc.at)
	}
	// 在延迟校验之前读取损坏组合，Run 和审批两个入口都必须拒读。
	ctx, tx := documentTestTx(t, st)
	if tag, err := tx.Exec(ctx, migrationCloseSQL, p.RunID, issueWriteNotCommitted, nil, "verify", a.ExpiresAt); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("未构造损坏组合")
	}
	if _, err := readIssueSnapshot(ctx, tx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrInvalidApprovalData) {
		t.Fatal("Run 接受了缺失阶段")
	}
	if _, err := scanApproval(ctx, tx, tx.QueryRow(ctx, approvalColumns+approvalByID, p.TenantID, a.ApprovalID)); !errors.Is(err, ErrInvalidApprovalData) {
		t.Fatal("审批接受了缺失阶段")
	}
	if tx.Rollback(ctx) != nil {
		t.Fatal("释放损坏夹具失败")
	}
}
