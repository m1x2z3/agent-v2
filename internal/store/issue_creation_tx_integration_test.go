package store

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func testIssueRevocation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"downgrade", ErrCreateIssuePermissionDenied},
		{"remove", ErrCreateIssueTenantUnavailable},
		{"disable", ErrCreateIssueIdentityUnavailable},
		{"invalid role", ErrInvalidIdentityData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, req := newIssueCreationFixture(t)
			if got, err := createIssueInTx(t, st, req); err != nil || !got.Inserted {
				t.Fatal("initial write failed")
			}
			ctx := t.Context()
			var err error
			switch tc.name {
			case "downgrade":
				err = st.SetMembership(ctx, req.CreatedBy, req.TenantID, RoleViewer)
			case "remove":
				err = st.RemoveMembership(ctx, req.CreatedBy, req.TenantID)
			case "disable":
				err = st.SetUserDisabled(ctx, req.CreatedBy, true)
			case "invalid role":
				mustExec(t, st, `alter table memberships drop constraint memberships_role_valid;
					update memberships set role='invalid' where tenant_id='issue-team'`)
			}
			if err != nil {
				t.Fatal("identity change failed")
			}
			requireIssueDenied(t, st, req, tc.want)
			req.OperationID = "op_" + strings.Repeat("e", 32)
			req.IssueID = "NEW-" + strings.Repeat("f", 32)
			requireIssueDenied(t, st, req, tc.want)
			requireIssueCount(t, st, 1)
		})
	}
}

func testIssueCreationLocks(t *testing.T) {
	t.Run("revocation first", func(t *testing.T) {
		st, req := newIssueCreationFixture(t)
		ctx, holder := documentTestTx(t, st)
		if err := requireMembershipParents(ctx, holder, req.CreatedBy, req.TenantID); err != nil {
			t.Fatal("membership lock setup failed")
		}
		if _, err := holder.Exec(ctx, `update memberships set role='viewer' where tenant_id=$1`, req.TenantID); err != nil {
			t.Fatal("downgrade setup failed")
		}
		short := &Store{pool: st.pool, timeout: 150 * time.Millisecond}
		if got, err := createIssueInTx(t, short, req); !errors.Is(err, context.DeadlineExceeded) || got != (CreateIssueResult{}) {
			t.Fatal("creation did not respect the lock budget")
		}

		// 用持锁连接观察当前事务确实阻塞了写入，再提交撤权，不依赖固定睡眠。
		done := make(chan error, 1)
		go func() {
			got, err := createIssueInTx(t, st, req)
			if got != (CreateIssueResult{}) {
				err = errors.New("unexpected creation result")
			}
			done <- err
		}()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var waiting bool
			if err := holder.QueryRow(ctx, `select exists (
				select 1 from pg_locks where not granted and pg_backend_pid() = any(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
				t.Fatal("lock observation failed")
			}
			if waiting {
				break
			}
			select {
			case <-done:
				t.Fatal("writer did not wait for revocation")
			case <-ctx.Done():
				t.Fatal("no blocked writer observed")
			case <-ticker.C:
			}
		}
		if err := holder.Commit(ctx); err != nil {
			t.Fatal("revocation commit failed")
		}
		if !errors.Is(<-done, ErrCreateIssuePermissionDenied) {
			t.Fatal("writer used stale permission after lock release")
		}
		requireIssueCount(t, st, 0)
	})
	t.Run("creation first", func(t *testing.T) {
		st, req := newIssueCreationFixture(t)
		ctx, tx := documentTestTx(t, st)
		if got, err := createIssueTx(ctx, tx, req); err != nil || !got.Inserted {
			t.Fatal("creation setup failed")
		}
		short := &Store{pool: st.pool, timeout: 150 * time.Millisecond}
		if err := short.SetUserDisabled(ctx, req.CreatedBy, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("account change did not wait for creation")
		}
		if err := short.RemoveMembership(ctx, req.CreatedBy, req.TenantID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("membership change did not wait for creation")
		}
		if err := commitCreateIssue(ctx, tx); err != nil {
			t.Fatal("creation commit failed")
		}
		if err := st.SetUserDisabled(ctx, req.CreatedBy, true); err != nil {
			t.Fatal("account lock not released")
		}
		requireIssueDenied(t, st, req, ErrCreateIssueIdentityUnavailable)
		requireIssueCount(t, st, 1)
	})
}

func testIssueCreationConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name     string
		conflict error
	}{
		{"same operation", nil},
		{"different binding", ErrCreateIssueOperationConflict},
		{"same target", ErrCreateIssueTargetConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, req := newIssueCreationFixture(t)
			type outcome struct {
				row CreateIssueResult
				err error
			}
			start := make(chan struct{})
			done := make(chan outcome, 8)
			for i := range cap(done) {
				candidate := req
				if i%2 == 1 {
					switch tc.conflict {
					case ErrCreateIssueOperationConflict:
						candidate.Title += " "
					case ErrCreateIssueTargetConflict:
						candidate.OperationID = "op_" + strings.Repeat("c", 32)
					}
				}
				go func() {
					<-start
					got, err := createIssueInTx(t, st, candidate)
					done <- outcome{got, err}
				}()
			}
			close(start)
			var inserted, conflicts int
			var stamp time.Time
			for range cap(done) {
				got := <-done
				if got.err != nil {
					if !errors.Is(got.err, tc.conflict) || got.row != (CreateIssueResult{}) {
						t.Error("unexpected concurrent failure or leaked result")
					}
					conflicts++
					continue
				}
				if stamp.IsZero() {
					stamp = got.row.CreatedAt
				}
				if stamp.IsZero() || !got.row.CreatedAt.Equal(stamp) || got.row.IssueID != req.IssueID {
					t.Error("inconsistent concurrent replay")
				}
				if got.row.Inserted {
					inserted++
				}
			}
			if inserted != 1 || tc.conflict == nil && conflicts != 0 || tc.conflict != nil && conflicts != 4 {
				t.Fatalf("inserted=%d conflicts=%d", inserted, conflicts)
			}
			requireIssueCount(t, st, 1)
		})
	}
}

func testIssueLostAcknowledgement(t *testing.T) {
	st, req := newIssueCreationFixture(t)
	ctx, tx := documentTestTx(t, st)
	// 先保留另一条物理连接，提交后才在它上面开启只读事务。
	other, err := st.pool.Acquire(ctx)
	if err != nil {
		t.Fatal("cannot acquire independent connection")
	}
	defer other.Release()
	if tx.Conn().PgConn().PID() == other.Conn().PgConn().PID() {
		t.Fatal("connections are not independent")
	}
	calls := 0
	wrapped := documentFaultTx{Tx: tx, rollback: tx.Rollback, commit: func(c context.Context) error {
		calls++
		if err := tx.Commit(c); err != nil {
			t.Fatal("real commit failed")
		}
		// 只模拟提交确认丢失，不能把这个用例当作实测网络断连。
		return io.EOF
	}}
	got, err := runCreateIssueTx(ctx, wrapped, req)
	if got != (CreateIssueResult{}) || calls != 1 || !errors.Is(err, ErrCreateIssueCommitUnknown) || !errors.Is(err, io.EOF) {
		t.Fatal("lost acknowledgement retried or exposed tentative result")
	}
	read, err := other.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal("cannot start read-only transaction")
	}
	defer func() {
		var cleanupErr error
		cleanupCreateIssueTx(read, &got, &cleanupErr)
		if cleanupErr != nil {
			t.Error("read-only transaction cleanup failed")
		}
	}()
	recovered, err := reconcileCreateIssue(ctx, read, req)
	var at time.Time
	if err != nil || recovered.Inserted || recovered.IssueID != req.IssueID ||
		read.QueryRow(ctx, `select created_at from issues`).Scan(&at) != nil || !at.Equal(recovered.CreatedAt) {
		t.Fatal("read-only reconciliation lost original result")
	}
	requireIssueCount(t, st, 1)
}

func testIssueCreationDatabaseFailures(t *testing.T) {
	st, req := newIssueCreationFixture(t)
	mustExec(t, st, `create function issue_failure() returns trigger language plpgsql as $$
		begin raise exception 'private-diagnostic %', new.title; end $$;
		create trigger issue_error before insert on issues for each row execute function issue_failure()`)
	got, err := createIssueInTx(t, st, req)
	var pgErr *pgconn.PgError
	if got != (CreateIssueResult{}) || !errors.As(err, &pgErr) || pgErr.Code != "P0001" || !strings.Contains(pgErr.Message, req.Title) {
		t.Fatal("insert fault was not triggered or underlying error lost")
	}
	assertIssueRedacted(t, err, "private-", req.Title)
	requireIssueCount(t, st, 0)
	mustExec(t, st, `drop trigger issue_error on issues;
		create constraint trigger issue_error after insert on issues deferrable initially deferred
		for each row execute function issue_failure()`)
	got, err = createIssueInTx(t, st, req)
	if got != (CreateIssueResult{}) || !errors.As(err, &pgErr) || pgErr.Code != "P0001" ||
		!errors.Is(err, ErrCreateIssueCommitFailed) || errors.Is(err, ErrCreateIssueCommitUnknown) {
		t.Fatal("deferred failure was not a known rollback")
	}
	assertIssueRedacted(t, err, "private-", req.Title)
	requireIssueCount(t, st, 0)
	mustExec(t, st, `drop table issues`)
	got, err = reconcileIssueInTx(t, st, req)
	if got != (CreateIssueResult{}) || !errors.As(err, &pgErr) || pgErr.Code != "42P01" || errors.Is(err, ErrCreateIssueReconcileUnconfirmed) {
		t.Fatal("reconciliation fault treated as missing evidence")
	}
	assertIssueRedacted(t, err, "does not exist")
}
