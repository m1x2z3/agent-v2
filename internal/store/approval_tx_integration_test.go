package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func testApprovalRetiredVersion(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	// 同一事务实现只替换当前可执行版本，数据库仍只允许写入绑定完整的 v1。
	decide := func(a Approval, status ApprovalStatus) (DecideApprovalResult, error) {
		var result DecideApprovalResult
		err := st.approvalWrite(ctx, a.TenantID, func(tx pgx.Tx) error {
			var err error
			result, err = decideApprovalTx(ctx, tx, approvalDecision(a, status), 2)
			return err
		})
		return result, err
	}
	a := createPending(t, st, req)
	got, err := decide(a, ApprovalStatusApproved)
	if got != (DecideApprovalResult{}) || !errors.Is(err, ErrApprovalPreconditionFailed) || !errors.Is(err, ErrCreateIssueUnsupportedVersion) {
		t.Fatal("合法 v1 停用后首次同意未被拒绝")
	}
	detail, err := st.GetApproval(ctx, a.TenantID, a.ApprovalID, a.ApproverUserID)
	if err != nil || detail.Status != ApprovalStatusPending || detail.DecidedAt != nil || detail.DecidedBy != nil || detail.BindingHash != a.BindingHash {
		t.Fatal("版本停用改变了原单或阻止查看")
	}
	replay, err := st.CreateApproval(ctx, req, bytes.NewReader(nil))
	if err != nil || replay.Created || replay.Approval.BindingHash != a.BindingHash {
		t.Fatal("版本停用阻止原键核对")
	}
	if got, err := decide(a, ApprovalStatusRejected); err != nil || !got.Changed || got.Approval.Status != ApprovalStatusRejected {
		t.Fatal("版本停用阻止拒绝")
	}
	req.RequestKey = "approved-before-retirement"
	b := createPending(t, st, req)
	first, err := st.DecideApproval(ctx, approvalDecision(b, ApprovalStatusApproved))
	if err != nil || !first.Changed || first.Approval.DecidedAt == nil {
		t.Fatal("准备历史同意失败")
	}
	got, err = decide(b, ApprovalStatusApproved)
	if err != nil || got.Changed || got.Approval.Status != ApprovalStatusApproved || got.Approval.DecidedAt == nil ||
		!got.Approval.DecidedAt.Equal(*first.Approval.DecidedAt) {
		t.Fatal("版本停用改变历史同意")
	}
}

func testApprovalDecisionOrder(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	a := createPending(t, st, req)
	d := approvalDecision(a, ApprovalStatusApproved)
	wrong := d
	wrong.BindingHash = strings.Repeat("0", 64)
	for _, tc := range []struct {
		user string
		want error
	}{
		{"admin", ErrApprovalNotFound}, {"viewer", ErrTeamMemberPermissionDenied},
		{req.RequesterUserID, ErrTeamMemberPermissionDenied}, {"missing", ErrTeamMemberOperatorUnauthenticated},
	} {
		dec := wrong
		dec.ApproverUserID = tc.user
		requireDecisionError(t, st, dec, tc.want)
	}
	if st.SetMembership(ctx, req.RequesterUserID, req.TenantID, RoleAdmin) != nil {
		t.Fatal("申请人升权失败")
	}
	self := wrong
	self.ApproverUserID = req.RequesterUserID
	requireDecisionError(t, st, self, ErrApprovalSelfApproval)
	badTeam := wrong
	badTeam.TenantID = "other-team"
	requireDecisionError(t, st, badTeam, ErrApprovalNotFound)
	// 目标已占用不影响拒绝；历史同意也不能因目标后来被占用而失效。
	for _, mode := range []string{"number", "operation", "replay"} {
		r := req
		r.RequestKey = mode
		b := createPending(t, st, r)
		dec := approvalDecision(b, ApprovalStatusApproved)
		if mode == "replay" {
			if got, err := st.DecideApproval(ctx, dec); err != nil || !got.Changed {
				t.Fatal("首次同意失败")
			}
		}
		item := createIssueFixtureRequest(b.OperationID, b.IssueID)
		switch mode {
		case "number":
			seed := issueFixture()
			seed.IssueID = b.IssueID
			if _, err := st.SeedIssues(ctx, seed.TenantID, []Issue{seed}); err != nil {
				t.Fatal("占用种子编号失败")
			}
		case "operation", "replay":
			if mode == "operation" {
				item.IssueID = "NEW-" + strings.Repeat("f", 32)
			}
			if _, err := createIssueInTx(t, st, item); err != nil {
				t.Fatal("占用目标夹具失败")
			}
		}
		if mode == "replay" {
			if got, err := st.DecideApproval(ctx, dec); err != nil || got.Changed {
				t.Fatal("终态重放再次检查目标")
			}
			continue
		}
		requireDecisionError(t, st, dec, ErrApprovalPreconditionFailed)
		dec.Decision = ApprovalStatusRejected
		if got, err := st.DecideApproval(ctx, dec); err != nil || !got.Changed {
			t.Fatal("目标变化阻止拒绝")
		}
	}
	if st.SetMembership(ctx, req.RequesterUserID, req.TenantID, RoleViewer) != nil {
		t.Fatal("申请人降级失败")
	}
	requireDecisionError(t, st, wrong, ErrApprovalBindingMismatch)
	requireDecisionError(t, st, d, ErrApprovalPreconditionFailed)
	d.Decision = ApprovalStatusRejected
	if got, err := st.DecideApproval(ctx, d); err != nil || !got.Changed {
		t.Fatal("申请人失权阻止拒绝")
	}
	requireDecisionError(t, st, wrong, ErrApprovalBindingMismatch)
	requireDecisionError(t, st, approvalDecision(a, ApprovalStatusApproved), ErrApprovalAlreadyDecided)
	// 合法的历史决定，重放时已过期且申请人已失权。
	old := approvalVector()
	old.RequestKey = "historical"
	insertApprovalFixture(t, st, old)
	if _, err := st.pool.Exec(ctx, `update approvals set status='approved',decided_at=created_at,decided_by=approver_user_id
		where approval_id=$1`, old.ApprovalID); err != nil {
		t.Fatal("历史决定夹具失败")
	}
	replay := approvalDecision(old, ApprovalStatusApproved)
	got, err := st.DecideApproval(ctx, replay)
	if err != nil || got.Changed || got.Approval.DecidedAt == nil || !got.Approval.DecidedAt.Equal(old.CreatedAt) {
		t.Fatal("历史同意被改写")
	}
	if st.RemoveMembership(ctx, req.ApproverUserID, req.TenantID) != nil {
		t.Fatal("移除审批人失败")
	}
	requireDecisionError(t, st, replay, ErrTeamMemberTenantAccessDenied)
	if st.SetUserDisabled(ctx, req.ApproverUserID, true) != nil {
		t.Fatal("禁用审批人失败")
	}
	requireDecisionError(t, st, replay, ErrTeamMemberOperatorUnauthenticated)
}

func testApprovalConcurrency(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	var n atomic.Int64
	source := approvalReaderFunc(func(p []byte) (int, error) { n.Add(int64(len(p))); return rand.Read(p) })
	type creation struct {
		result CreateApprovalResult
		err    error
	}
	start := make(chan struct{})
	done := make(chan creation, 8)
	for range cap(done) {
		go func() { <-start; got, err := st.CreateApproval(ctx, req, source); done <- creation{got, err} }()
	}
	close(start)
	var first Approval
	created := 0
	for range cap(done) {
		got := <-done
		if got.err != nil {
			t.Error("并发创建失败")
			continue
		}
		a := got.result.Approval
		if first.ApprovalID == "" {
			first = a
		}
		if a.ApprovalID != first.ApprovalID || a.IssueID != first.IssueID || a.OperationID != first.OperationID ||
			!a.CreatedAt.Equal(first.CreatedAt) || !a.ExpiresAt.Equal(first.ExpiresAt) || a.BindingHash != first.BindingHash {
			t.Error("重放未保留同一提案")
		}
		if got.result.Created {
			created++
		}
	}
	if created != 1 || n.Load() != 48 {
		t.Fatal("并发重复创建或重复发号")
	}
	requireApprovalCount(t, st, 1)
	for _, mixed := range []bool{false, true} {
		a := first
		total, wantConflicts := 8, 0
		if mixed {
			total, wantConflicts = 2, 1
			req.RequestKey = "opposite"
			a = createPending(t, st, req)
		}
		type decision struct {
			result DecideApprovalResult
			status ApprovalStatus
			err    error
		}
		ready := make(chan struct{})
		results := make(chan decision, total)
		for i := range total {
			req := approvalDecision(a, ApprovalStatusApproved)
			if mixed && i == 1 {
				req.Decision = ApprovalStatusRejected
			}
			go func() { <-ready; r, e := st.DecideApproval(ctx, req); results <- decision{r, req.Decision, e} }()
		}
		close(ready)
		changed, conflicts := 0, 0
		var original Approval
		for range total {
			got := <-results
			if got.err != nil {
				if !errors.Is(got.err, ErrApprovalAlreadyDecided) || got.result != (DecideApprovalResult{}) {
					t.Error("竞争返回意外错误或部分结果")
				}
				conflicts++
				continue
			}
			b := got.result.Approval
			if original.DecidedAt == nil {
				original = b
			}
			if b.DecidedAt == nil || !b.DecidedAt.Equal(*original.DecidedAt) || b.Status != got.status || b.DecidedBy == nil || *b.DecidedBy != a.ApproverUserID {
				t.Error("决定人、时间或状态被改写")
			}
			if got.result.Changed {
				changed++
			}
		}
		if changed != 1 || conflicts != wantConflicts {
			t.Fatal("决定竞争生效次数或冲突数不符")
		}
		got, err := st.CreateApproval(ctx, req, bytes.NewReader(nil))
		if err != nil || got.Created || got.Approval.Status != original.Status || got.Approval.DecidedAt == nil || !got.Approval.DecidedAt.Equal(*original.DecidedAt) {
			t.Fatal("创建重放未返回原决定")
		}
	}
	requireApprovalCount(t, st, 2)
	requireIssueCount(t, st, 0)
}

func testApprovalLocks(t *testing.T) {
	for _, mode := range []string{"approver", "requester", "replay", "expiry"} {
		t.Run(mode, func(t *testing.T) {
			st, req := approvalFixture(t)
			ctx, holder := documentTestTx(t, st)
			var a Approval
			if mode == "expiry" {
				a = approvalVector()
				if err := holder.QueryRow(ctx, `select clock_timestamp()+interval '1 second'`).Scan(&a.ExpiresAt); err != nil {
					t.Fatal("读取数据库时钟失败")
				}
				a.CreatedAt = a.ExpiresAt.Add(-24 * time.Hour)
				var err error
				a.BindingHash, err = ApprovalBindingHash(a.BindingInput())
				if err != nil {
					t.Fatal("临期夹具绑定失败")
				}
				insertApprovalFixture(t, st, a)
			} else {
				a = createPending(t, st, req)
			}
			d := approvalDecision(a, ApprovalStatusApproved)
			if mode == "replay" {
				if got, err := st.DecideApproval(ctx, d); err != nil || !got.Changed {
					t.Fatal("重放夹具失败")
				}
			}
			if err := lockTeamMemberTenant(ctx, holder, req.TenantID); err != nil {
				t.Fatal("锁团队失败")
			}
			want := ErrTeamMemberPermissionDenied
			if mode == "expiry" {
				want = ErrApprovalExpired
			} else {
				id := req.ApproverUserID
				if mode == "requester" {
					id = req.RequesterUserID
					want = ErrApprovalPreconditionFailed
				}
				if tag, err := holder.Exec(ctx, `update memberships set role='viewer' where tenant_id=$1 and user_id=$2`, req.TenantID, id); err != nil || tag.RowsAffected() != 1 {
					t.Fatal("撤权夹具失败")
				}
			}
			if mode == "approver" {
				short := &Store{pool: st.pool, timeout: 150 * time.Millisecond}
				requireDecisionError(t, short, d, context.DeadlineExceeded)
			}
			done := make(chan error, 1)
			go func() {
				got, err := st.DecideApproval(ctx, d)
				if got != (DecideApprovalResult{}) {
					err = errors.New("unexpected result")
				}
				done <- err
			}()
			// 用阻塞关系确认真实排队，再由数据库时钟确认是否跨过期限。
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			queued := false
			for {
				var waiting, expired bool
				err := holder.QueryRow(ctx, `select exists(select 1 from pg_locks where not granted
					and pg_backend_pid()=any(pg_blocking_pids(pid))),clock_timestamp()>=$1`, a.ExpiresAt).Scan(&waiting, &expired)
				if err != nil {
					t.Fatal("观察等待失败")
				}
				if waiting && !expired {
					queued = true
				}
				if waiting && queued && (mode != "expiry" || expired) {
					break
				}
				select {
				case <-done:
					t.Fatal("决定未等待锁")
				case <-ctx.Done():
					t.Fatal("未观察到预期排队或到期")
				case <-ticker.C:
				}
			}
			if holder.Commit(ctx) != nil || !errors.Is(<-done, want) {
				t.Fatal("锁后未按新权限或数据库时钟拒绝")
			}
			var pending, empty bool
			if st.pool.QueryRow(ctx, `select status='pending',decided_by is null and decided_at is null from approvals`).Scan(&pending, &empty) != nil ||
				pending != (mode != "replay") || empty != pending {
				t.Fatal("失败改变了决定状态")
			}
		})
	}
}

func testApprovalLostAcknowledgement(t *testing.T) {
	st, req := approvalFixture(t)
	var original Approval
	for _, action := range []string{"create", "approve"} {
		ctx, tx := documentTestTx(t, st)
		if lockTeamMemberTenant(ctx, tx, req.TenantID) != nil {
			t.Fatal("团队加锁失败")
		}
		if action == "create" {
			got, err := createApprovalTx(ctx, tx, req, rand.Reader)
			if err != nil || !got.Created {
				t.Fatal("创建失败")
			}
			original = got.Approval
		} else {
			got, err := decideApprovalTx(ctx, tx, approvalDecision(original, ApprovalStatusApproved), createIssueToolVersion)
			if err != nil || !got.Changed {
				t.Fatal("决定失败")
			}
			original = got.Approval
		}
		// 真实提交一次，只在返回确认时模拟断连和超时。核对走公开接口，不再发决定。
		calls := 0
		wrapped := documentFaultTx{Tx: tx, commit: func(c context.Context) error {
			calls++
			if tx.Commit(c) != nil {
				t.Fatal("真实提交失败")
			}
			return errors.Join(io.EOF, context.DeadlineExceeded)
		}}
		err := commitApproval(ctx, wrapped)
		if calls != 1 || !errors.Is(err, ErrApprovalCommitUnknown) || !errors.Is(err, io.EOF) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("提交未知分类或次数错误")
		}
		if action == "create" {
			got, err := st.CreateApproval(ctx, req, bytes.NewReader(nil))
			if err != nil || got.Created || got.Approval.BindingHash != original.BindingHash {
				t.Fatal("同键核对未取回原单")
			}
		} else {
			got, err := st.GetApproval(ctx, original.TenantID, original.ApprovalID, original.ApproverUserID)
			if err != nil || got.Status != original.Status || got.DecidedAt == nil || !got.DecidedAt.Equal(*original.DecidedAt) {
				t.Fatal("详情核对未取回原决定")
			}
		}
		requireApprovalCount(t, st, 1)
	}
}

func testApprovalDatabaseFailures(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	mustExec(t, st, `create function approval_failure() returns trigger language plpgsql as $$
		begin raise exception 'private-diagnostic %',new.title;end $$;
		create constraint trigger approval_error after insert or update on approvals
		deferrable initially deferred for each row execute function approval_failure()`)
	got, err := st.CreateApproval(ctx, req, rand.Reader)
	var pg *pgconn.PgError
	if got != (CreateApprovalResult{}) || !errors.As(err, &pg) || pg.Code != "P0001" || !errors.Is(err, ErrApprovalCommitFailed) ||
		errors.Is(err, ErrApprovalCommitUnknown) {
		t.Fatal("真实提交回滚未正确分类")
	}
	assertIssueRedacted(t, err, "private-", req.Title)
	requireApprovalCount(t, st, 0)
	mustExec(t, st, "drop trigger approval_error on approvals")
	a := createPending(t, st, req)
	mustExec(t, st, `create constraint trigger approval_error after update on approvals
		deferrable initially deferred for each row execute function approval_failure()`)
	d := approvalDecision(a, ApprovalStatusApproved)
	requireDecisionError(t, st, d, ErrApprovalCommitFailed)
	mustExec(t, st, `drop trigger approval_error on approvals;alter table issues rename to hidden_issues`)
	r, err := st.DecideApproval(ctx, d)
	if r != (DecideApprovalResult{}) || !errors.As(err, &pg) || pg.Code != "42P01" || errors.Is(err, ErrApprovalPreconditionFailed) {
		t.Fatal("查询故障被误判为目标占用")
	}
	assertIssueRedacted(t, err, "does not exist", a.Title)
	d.Decision = ApprovalStatusRejected
	if got, err := st.DecideApproval(ctx, d); err != nil || !got.Changed {
		t.Fatal("拒绝不应查询目标表")
	}
}
