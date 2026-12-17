package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 只改隔离库中的时间夹具，按原规则重算绑定，保留全部提交时约束。
func nearApprovalDeadline(t *testing.T, st *Store, a Approval) Approval {
	t.Helper()
	ctx, tx := documentTestTx(t, st)
	if _, err := tx.Exec(ctx, `alter table agent_runs disable trigger agent_runs_workflow_guard_trigger;
		alter table approvals disable trigger approvals_guard_trigger`); err != nil {
		t.Fatal("初始化临期单失败")
	}
	if tx.QueryRow(ctx, `select clock_timestamp()+interval '1 second'`).Scan(&a.ExpiresAt) != nil {
		t.Fatal("数据库时钟不可读")
	}
	a.CreatedAt = a.ExpiresAt.Add(-24 * time.Hour)
	var err error
	a.BindingHash, err = ApprovalBindingHash(a.BindingInput())
	if err != nil {
		t.Fatal("临期摘要无效")
	}
	if tag, err := tx.Exec(ctx, `update agent_runs set created_at=$1::timestamptz-interval '1 second',draft_deadline_at=$1::timestamptz+interval '10 seconds' where id=$2`, a.CreatedAt, *a.RunID); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("临期申请失败")
	}
	if tag, err := tx.Exec(ctx, `update approvals set created_at=$1,expires_at=$2,binding_hash=$3 where approval_id=$4`, a.CreatedAt, a.ExpiresAt, a.BindingHash, a.ApprovalID); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("临期审批失败")
	}
	if _, err := tx.Exec(ctx, `set constraints all immediate;alter table agent_runs enable trigger agent_runs_workflow_guard_trigger;
		alter table approvals enable trigger approvals_guard_trigger`); err != nil || tx.Commit(ctx) != nil {
		t.Fatal("临期夹具提交失败")
	}
	return a
}

// 等待当前连接确实阻塞了其他后端；不依赖固定睡眠或其他 schema 的活动。
func workflowBarrier(ctx context.Context, q rowQuerier, waiting int, deadline time.Time) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked int
		var now time.Time
		if err := q.QueryRow(ctx, `select count(distinct pid),clock_timestamp() from pg_locks
			where not granted and pg_backend_pid()=any(pg_blocking_pids(pid))`).Scan(&blocked, &now); err != nil {
			return err
		}
		if blocked >= waiting && !now.Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type workflowTrace struct {
	inserts, pages, locks atomic.Int32
	beforeInsert          func(context.Context)
}

func (tr *workflowTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch {
	case strings.HasPrefix(strings.TrimSpace(data.SQL), "insert into issues"):
		tr.inserts.Add(1)
		if tr.beforeInsert != nil {
			tr.beforeInsert(ctx)
		}
	case strings.Contains(data.SQL, "order by r.created_at desc, r.id desc"):
		tr.pages.Add(1)
	case strings.Contains(data.SQL, `order by id collate "C" for share`) && strings.Contains(data.SQL, "from agent_runs"):
		tr.locks.Add(1)
	}
	return ctx
}
func (*workflowTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func tracedWorkflowStore(t *testing.T, st *Store, tr *workflowTrace) *Store {
	t.Helper()
	cfg := st.pool.Config()
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("创建观测连接失败")
	}
	t.Cleanup(pool.Close)
	return &Store{pool: pool, timeout: 5 * time.Second}
}

func testRunApprovalLocks(t *testing.T) {
	for _, name := range []string{"pause_revoked", "A_revoked", "B_revoked", "B_occupied", "B_conflict", "B_expired", "insert_expired", "timeout",
		"historical_B_expired", "historical_insert_expired", "B_owner_revoked", "B_owner_disabled", "B_owner_removed", "B_disabled", "B_removed"} {
		t.Run(name, func(t *testing.T) {
			name, historical := strings.CutPrefix(name, "historical_")
			st, p := workflowFixture(t)
			ctx, holder := documentTestTx(t, st)
			if name == "pause_revoked" {
				workflowStart(t, st, p)
				if st.SetUserDisabled(ctx, p.ApproverUserID, true) != nil {
					t.Fatal("禁用失败")
				}
				if _, err := st.PauseIssueRun(ctx, workflowProposal(p), rand.Reader); !errors.Is(err, ErrApprovalApproverUnavailable) {
					t.Fatal("候选禁用后仍挂单")
				}
				requireApprovalCount(t, st, 0)
				return
			}
			// 历史单从第一次插入就使用合法绑定；原有改时钟夹具仅作回归对照。
			var a Approval
			if historical {
				p, a = historicalApproval(t, st, 1)
			} else {
				a = workflowPause(t, st, p)
			}
			if !historical && (name == "B_expired" || name == "insert_expired") {
				a = nearApprovalDeadline(t, st, a)
			}
			if name == "timeout" {
				manual := createPending(t, st, CreateApprovalRequest{TenantID: p.TenantID, RequesterUserID: p.UserID, ApproverUserID: p.ApproverUserID, RequestKey: p.IdempotencyKey, Title: a.Title, Description: a.Description, Kind: a.Kind})
				short := &Store{pool: st.pool, timeout: 180 * time.Millisecond}
				// 分别阻塞受限预查和业务锁，检验两个入口在读取完整审批单之前的错误链。
				for _, lock := range []struct{ name, sql string }{
					{"source", `lock table approvals in access exclusive mode`},
					{"tenant", `select 1 from tenants for no key update`},
					{"member", `select 1 from memberships for update`},
				} {
					t.Run(lock.name, func(t *testing.T) {
						ctx, tx := documentTestTx(t, st)
						if _, err := tx.Exec(ctx, lock.sql); err != nil {
							t.Fatal("锁定审批依赖失败")
						}
						for _, item := range []Approval{a, manual} {
							// 来源不可读时不能推断是手工单；查到手工单才保留原超时语义。
							marked := lock.name == "source" || item.RunID != nil
							got, err := short.GetApproval(ctx, p.TenantID, item.ApprovalID, p.ApproverUserID)
							if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrRunSnapshotTimeout) != marked || got != (Approval{}) || ctx.Err() != nil {
								t.Fatal("详情局部超时来源错误")
							}
							for _, op := range []ApprovalStatus{ApprovalStatusApproved, ApprovalStatusRejected} {
								d, err := short.DecideApproval(ctx, approvalDecision(item, op))
								if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrWorkflowDecisionTimeout) != marked || d != (DecideApprovalResult{}) || ctx.Err() != nil {
									t.Fatal("决定局部超时来源错误")
								}
							}
						}
					})
				}
				workflowResult(t, st, p, RunStatusWaitingApproval)
				return
			}
			var ref *ApprovalResume
			if name != "A_revoked" {
				ref = workflowApprove(t, st, a)
			}
			tr := &workflowTrace{}
			traced := tracedWorkflowStore(t, st, tr)
			if historical {
				traced.timeout = 8 * time.Second
			}
			switch name {
			case "B_conflict":
				// 已有同操作、同内容也不能让 B 补写成功。
				if got, err := createIssueInTx(t, st, approvedIssueRequest(a)); err != nil || !got.Inserted {
					t.Fatal("操作占用夹具失败")
				}
				if _, err := traced.ResumeApprovedIssue(ctx, ref); !errors.Is(err, ErrApprovalResumeState) || tr.inserts.Load() != 0 {
					t.Fatal("已有操作仍进入插入")
				}
				if _, err := st.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrApprovalResumeState) {
					t.Fatal("矛盾证据被当作成功")
				}
				return
			case "insert_expired":
				// 在前提核对后、发送 INSERT 前等待数据库越过期限，验证 SQL 自身的条件。
				tr.beforeInsert = func(ctx context.Context) {
					if workflowBarrier(ctx, holder, 0, a.ExpiresAt) != nil {
						t.Error("未观察到插入前到期")
					}
				}
			case "B_expired":
				if _, err := holder.Exec(ctx, `select id from conversations where id=$1 for update`, p.ConversationID); err != nil {
					t.Fatal("锁会话失败")
				}
			default:
				if lockTeamMemberTenant(ctx, holder, p.TenantID) != nil {
					t.Fatal("锁业务团队失败")
				}
				if name == "B_occupied" {
					if _, err := holder.Exec(ctx, `insert into issues(tenant_id,issue_id,title,description,kind,status,source) select tenant_id,issue_id,title,description,kind,'open','seed' from approvals`); err != nil {
						t.Fatal("占用目标失败")
					}
				} else {
					// 在团队锁内修改双方之一，等请求确实排队才提交撤权。
					user := p.ApproverUserID
					if strings.HasPrefix(name, "B_owner_") {
						user = p.UserID
					}
					query := `update memberships set role='viewer' where tenant_id=$1 and user_id=$2`
					switch {
					case strings.HasSuffix(name, "removed"):
						query = `delete from memberships where tenant_id=$1 and user_id=$2`
					case strings.HasSuffix(name, "disabled"):
						query = `update users set disabled=true where id=$2 and exists(select 1 from memberships where tenant_id=$1 and user_id=$2)`
					}
					if tag, err := holder.Exec(ctx, query, p.TenantID, user); err != nil || tag.RowsAffected() != 1 {
						t.Fatal("撤权失败")
					}
				}
			}
			done := make(chan error, 1)
			go func() {
				if name == "A_revoked" {
					_, err := traced.DecideApproval(ctx, approvalDecision(a, ApprovalStatusApproved))
					done <- err
					return
				}
				_, err := traced.ResumeApprovedIssue(ctx, ref)
				done <- err
			}()
			if name != "insert_expired" {
				if workflowBarrier(ctx, holder, 1, time.Time{}) != nil {
					t.Fatal("未观察到排队")
				}
				if name == "B_expired" {
					var live bool
					if holder.QueryRow(ctx, "select clock_timestamp()<$1", a.ExpiresAt).Scan(&live) != nil || !live || workflowBarrier(ctx, holder, 1, a.ExpiresAt) != nil {
						t.Fatal("未观察到持锁跨期")
					}
				}
				if holder.Commit(ctx) != nil {
					t.Fatal("释放锁失败")
				}
			}
			err := <-done
			if name == "A_revoked" {
				if !errors.Is(err, ErrTeamMemberPermissionDenied) {
					t.Fatal("A 未检查最新权限")
				}
				workflowResult(t, st, p, RunStatusWaitingApproval)
				return
			}
			if err != nil {
				t.Fatalf("B 前提失败未正常收尾：%T", err)
			}
			// 本人被移除或禁用时不能直接查结果，先观察拒绝，再恢复读取资格。
			if name == "B_owner_removed" || name == "B_owner_disabled" {
				if _, err := st.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrRunNotFound) {
					t.Fatal("失效账号仍可查结果")
				}
				if st.SetUserDisabled(ctx, p.UserID, false) != nil || st.SetMembership(ctx, p.UserID, p.TenantID, RoleDeveloper) != nil {
					t.Fatal("恢复读取资格失败")
				}
			}
			r := workflowResult(t, st, p, RunStatusFailed)
			code := "ISSUE_EXECUTION_PRECONDITION_FAILED"
			if name == "B_expired" || name == "insert_expired" {
				code = "APPROVAL_EXPIRED"
			}
			var attempts int32
			if name == "insert_expired" {
				attempts = 1
			}
			if r.Run.ErrorCode != code || r.Run.Approval.Status != ApprovalStatusApproved || tr.inserts.Load() != attempts {
				t.Fatal("前提失败码、审批状态或插入尝试不符")
			}
			if name == "B_occupied" {
				requireIssueCount(t, st, 1)
			} else {
				requireIssueCount(t, st, 0)
			}
		})
	}
}

func checkExpiredReplay(t *testing.T, st *Store, p StartRunParams, code string) {
	t.Helper()
	before := reconciliationSnapshot(t, st, "")
	detail := workflowResult(t, st, p, RunStatusFailed)
	rows, err := st.ListRuns(t.Context(), ListRunsParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, Limit: 3})
	if err != nil || len(rows) == 0 || rows[0].ID != p.RunID || rows[0].Status != RunStatusFailed || rows[0].ErrorCode != code ||
		detail.Run.ErrorCode != code || detail.Run.FinishedAt == nil || rows[0].FinishedAt == nil || !rows[0].FinishedAt.Equal(*detail.Run.FinishedAt) {
		t.Fatal("过期详情与列表不一致")
	}
	// 同键命中后按 HTTP 的查询链读取原结果，不得重启草拟或写回派生状态。
	r, fresh, err := st.StartRun(t.Context(), p)
	if err != nil || fresh || r.ID != p.RunID || !reflect.DeepEqual(detail, workflowResult(t, st, p, RunStatusFailed)) || before != reconciliationSnapshot(t, st, "") {
		t.Fatal("过期重放改变原结果")
	}
}

func testRunApprovalSnapshot(t *testing.T) {
	t.Run("historical_waiting", func(t *testing.T) {
		st, _ := workflowFixture(t)
		p, a := historicalApproval(t, st, 1)
		waitForReconciliation(t, st.pool, 0, a.ExpiresAt)
		checkExpiredReplay(t, st, p, "APPROVAL_EXPIRED")
	})
	deadlineFixture := func(t *testing.T, historical bool) (*Store, StartRunParams, Approval) {
		st, p := workflowFixture(t)
		if historical {
			p, a := historicalApproval(t, st, 1)
			return st, p, a
		}
		return st, p, nearApprovalDeadline(t, st, workflowPause(t, st, p))
	}
	for _, name := range []string{"execution", "historical_execution"} {
		t.Run(name, func(t *testing.T) {
			st, p, a := deadlineFixture(t, name == "historical_execution")
			ref := workflowApprove(t, st, a)
			ctx, tx := documentTestTx(t, st)
			if !ref.consume() || lockTeamMemberTenant(ctx, tx, p.TenantID) != nil {
				t.Fatal("准备执行事务失败")
			}
			// B 已经写完但尚未提交：详情只能看见待核对，重放则必须等待团队锁释放。
			if _, err := executeApprovalTx(ctx, tx, ref); err != nil {
				t.Fatal("执行事务未完成")
			}
			workflowResult(t, st, p, RunStatusPendingVerification)
			done := make(chan bool, 1)
			go func() {
				r, fresh, err := st.StartRun(ctx, p)
				done <- err == nil && !fresh && r.Status == RunStatusSucceeded
			}()
			if workflowBarrier(ctx, tx, 1, time.Time{}) != nil || tx.Commit(ctx) != nil || !<-done {
				t.Fatal("重放未等待完整的执行结果")
			}
			// 已提交的执行跨过期限后仍须返回成功，不能再生成执行引用。
			if workflowBarrier(ctx, st.pool, 0, a.ExpiresAt) != nil {
				t.Fatal("等待已执行单到期失败")
			}
			if d, err := st.DecideApproval(ctx, approvalDecision(a, ApprovalStatusApproved)); err != nil || d.Changed || d.Resume != nil {
				t.Fatal("原决定在跨期后不能安全重放")
			}
			if st.RemoveMembership(ctx, p.ApproverUserID, p.TenantID) != nil {
				t.Fatal("移除原审批人失败")
			}
			workflowResult(t, st, p, RunStatusSucceeded)
		})
	}
	t.Run("unavailable", func(t *testing.T) {
		st, p := workflowFixture(t)
		a := workflowPause(t, st, p)
		workflowApprove(t, st, a)
		ctx, tx := documentTestTx(t, st)
		if _, err := tx.Exec(ctx, "lock table issues in access exclusive mode"); err != nil {
			t.Fatal("锁定证据表失败")
		}
		short := &Store{pool: st.pool, timeout: 200 * time.Millisecond}
		if r, err := short.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrRunSnapshotTimeout) || !errors.Is(err, context.DeadlineExceeded) || r.Run.ID != "" || ctx.Err() != nil {
			t.Fatal("查询故障被误当成查无记录")
		}
		if tx.Rollback(ctx) != nil {
			t.Fatal("释放证据表失败")
		}
		workflowResult(t, st, p, RunStatusPendingVerification)
	})
	t.Run("local_timeouts", func(t *testing.T) {
		st, p := workflowFixture(t)
		a := workflowPause(t, st, p)
		short := &Store{pool: st.pool, timeout: 200 * time.Millisecond}
		for _, name := range []string{"first_read", "list_owner", "list_page", "approval_link"} {
			t.Run(name, func(t *testing.T) {
				ctx, tx := documentTestTx(t, st)
				table := "agent_runs"
				if name == "list_owner" {
					table = "conversations"
				}
				if _, err := tx.Exec(ctx, "lock table "+table+" in access exclusive mode"); err != nil {
					t.Fatal("锁快照表失败")
				}
				var err error
				switch name {
				case "first_read":
					_, err = short.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID)
				case "approval_link":
					_, err = short.GetApproval(ctx, p.TenantID, a.ApprovalID, p.ApproverUserID)
				default:
					_, err = short.ListRuns(ctx, ListRunsParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, Limit: 2})
				}
				if !errors.Is(err, ErrRunSnapshotTimeout) || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					t.Fatal("快照局部超时未保留分类")
				}
			})
		}
	})
	t.Run("batch", func(t *testing.T) {
		st, p := workflowFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		p.ParentDeadline = time.Now().Add(time.Second)
		for i := 1; i <= 3; i++ {
			p.RunID = fmt.Sprintf("run_00000000-0000-4000-8000-%012d", i)
			p.RequestID, p.UserMessageID, p.IdempotencyKey = fmt.Sprintf("r%d", i), fmt.Sprintf("m%d", i), fmt.Sprintf("k%d", i)
			workflowStart(t, st, p)
		}
		var last time.Time
		if st.pool.QueryRow(ctx, `select max(draft_deadline_at) from agent_runs`).Scan(&last) != nil || workflowBarrier(ctx, st.pool, 0, last) != nil {
			t.Fatal("草拟未到期")
		}
		before := snapshotRunTables(t, st)
		tr := &workflowTrace{}
		rows, err := tracedWorkflowStore(t, st, tr).ListRuns(ctx, ListRunsParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, Limit: 3})
		if err != nil || len(rows) != 3 || tr.pages.Load() != 2 || tr.locks.Load() != 1 {
			t.Fatal("列表未批量复核过期候选")
		}
		for _, r := range rows {
			if r.Status != RunStatusFailed || r.ErrorCode != "ISSUE_DRAFT_TIMEOUT" || r.FinishedAt == nil {
				t.Fatal("草拟超时派生错误")
			}
		}
		checkExpiredReplay(t, st, p, "ISSUE_DRAFT_TIMEOUT")
		if _, err := st.PauseIssueRun(ctx, workflowProposal(p), rand.Reader); !errors.Is(err, ErrIssueDraftExpired) {
			t.Fatal("迟到结果挂单")
		}
		if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
			t.Fatal("到期派生改写数据")
		}
	})
	for _, name := range []string{"inflight", "historical_inflight"} {
		t.Run(name, func(t *testing.T) {
			st, p, a := deadlineFixture(t, name == "historical_inflight")
			ctx, tx := documentTestTx(t, st)
			// 在期限内完成决定，但把提交延迟到审批过期后。
			if lockTeamMemberTenant(ctx, tx, p.TenantID) != nil {
				t.Fatal("加锁失败")
			}
			d, err := decideApprovalTx(ctx, tx, approvalDecision(a, ApprovalStatusApproved), 1)
			if err != nil || !d.Changed || workflowBarrier(ctx, tx, 0, a.ExpiresAt) != nil {
				t.Fatal("未在期限内决定并跨期持锁")
			}
			// 两个查询都排队后再提交，验证锁后重读能看到已同意的决定。
			results := make(chan bool, 2)
			go func() {
				r, err := st.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID)
				results <- err == nil && r.Run.Status == RunStatusPendingVerification
			}()
			go func() {
				rows, err := st.ListRuns(ctx, ListRunsParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, Limit: 2})
				results <- err == nil && len(rows) == 1 && rows[0].Status == RunStatusPendingVerification
			}()
			if workflowBarrier(ctx, tx, 2, time.Time{}) != nil || tx.Commit(ctx) != nil {
				t.Fatal("详情和列表未等待在途决定")
			}
			for range cap(results) {
				if !<-results {
					t.Error("已批准的决定被误报为过期")
				}
			}
		})
	}
}
