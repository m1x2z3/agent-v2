package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// teamMemberTxStub 只替换提交和回滚协议；其他未实现方法被调用会使测试直接失败。
type teamMemberTxStub struct {
	pgx.Tx
	commitErr, rollbackErr error
	commits, rollbacks     int
	rollbackHasBudget      bool
}

func (tx *teamMemberTxStub) Commit(context.Context) error {
	tx.commits++
	return tx.commitErr
}

func (tx *teamMemberTxStub) Rollback(ctx context.Context) error {
	tx.rollbacks++
	deadline, ok := ctx.Deadline()
	tx.rollbackHasBudget = ctx.Err() == nil && ok && time.Until(deadline) > 0 && time.Until(deadline) <= 5*time.Second
	return tx.rollbackErr
}

func TestTeamMemberCommitOutcome(t *testing.T) {
	private := errors.New("private-team-member-diagnostic")
	for _, tc := range []struct {
		name    string
		cause   error
		unknown bool
	}{
		{name: "success"},
		{name: "known rollback", cause: pgx.ErrTxCommitRollback},
		{name: "constraint", cause: &pgconn.PgError{Severity: "ERROR", Code: "23514", Detail: "private-detail"}},
		{name: "serialization", cause: &pgconn.PgError{Severity: "ERROR", Code: "40001"}},
		{name: "statement completion unknown", cause: &pgconn.PgError{Severity: "ERROR", Code: "40003"}, unknown: true},
		{name: "connection", cause: &pgconn.PgError{Severity: "ERROR", Code: "08006"}, unknown: true},
		{name: "deadline after commit", cause: context.DeadlineExceeded, unknown: true},
		{name: "private failure", cause: private, unknown: true},
		{name: "eof", cause: io.EOF, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &teamMemberTxStub{commitErr: tc.cause}
			err := commitTeamMemberWrite(t.Context(), tx, "test")
			if tx.commits != 1 || errors.Is(err, ErrTeamMemberCommitUnknown) != tc.unknown || (err == nil) != (tc.cause == nil) {
				t.Fatalf("commit classification = %v, commits = %d", err, tx.commits)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatal("commit cause was lost")
			}
			if err != nil && strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
				t.Fatal("commit diagnostics were exposed")
			}
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &teamMemberTxStub{}
	if err := commitTeamMemberWrite(ctx, tx, "test"); !errors.Is(err, context.Canceled) || tx.commits != 0 || errors.Is(err, ErrTeamMemberCommitUnknown) {
		t.Fatalf("canceled commit = %v, commits = %d", err, tx.commits)
	}
}

func TestTeamMemberRollbackCleanup(t *testing.T) {
	private := errors.New("private-rollback-diagnostic")
	for _, tc := range []struct {
		name      string
		cause     error
		wantError bool
	}{
		{name: "already closed", cause: pgx.ErrTxClosed},
		{name: "clean rollback"},
		{name: "rollback failure", cause: private, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &teamMemberTxStub{rollbackErr: tc.cause}
			err := rollbackTeamMemberTx(tx, "test")
			if tx.rollbacks != 1 || !tx.rollbackHasBudget || (err != nil) != tc.wantError {
				t.Fatalf("rollback = %v, calls = %d, bounded = %v", err, tx.rollbacks, tx.rollbackHasBudget)
			}
			if tc.wantError && (!errors.Is(err, tc.cause) || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-")) {
				t.Fatal("rollback cause was lost or exposed")
			}
		})
	}
}

func TestTeamMemberErrorChainIsSafe(t *testing.T) {
	private := errors.New("private-database-detail")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := teamMemberError(ctx, "test", private)
	if !errors.Is(err, private) || !errors.Is(err, context.Canceled) {
		t.Fatal("operation error lost its cause or context")
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
		t.Fatal("operation error exposed private diagnostics")
	}
}

func TestTeamMemberInvalidInputBeforeConnect(t *testing.T) {
	st := &Store{}
	for name, call := range map[string]func() error{
		"list operator": func() error {
			_, err := st.ListTeamMembers(t.Context(), ListTeamMembersParams{TenantID: "team", Limit: 20})
			return err
		},
		"list limit low": func() error {
			_, err := st.ListTeamMembers(t.Context(), ListTeamMembersParams{OperatorUserID: "admin", TenantID: "team"})
			return err
		},
		"list limit high": func() error {
			_, err := st.ListTeamMembers(t.Context(), ListTeamMembersParams{OperatorUserID: "admin", TenantID: "team", Limit: 101})
			return err
		},
		"list cursor": func() error {
			_, err := st.ListTeamMembers(t.Context(), ListTeamMembersParams{OperatorUserID: "admin", TenantID: "team", AfterUserID: "bad\x00", Limit: 20})
			return err
		},
		"add target": func() error {
			_, err := st.AddTeamMember(t.Context(), AddTeamMemberParams{OperatorUserID: "admin", TenantID: "team", TargetUserID: " ", Role: RoleViewer})
			return err
		},
		"add role": func() error {
			_, err := st.AddTeamMember(t.Context(), AddTeamMemberParams{OperatorUserID: "admin", TenantID: "team", TargetUserID: "target", Role: "owner"})
			return err
		},
		"set role": func() error {
			_, err := st.SetTeamMemberRole(t.Context(), SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "team", TargetUserID: "target", Role: "owner"})
			return err
		},
		"remove target": func() error {
			return st.RemoveTeamMember(t.Context(), RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "team", TargetUserID: "bad\x00"})
		},
	} {
		if err := call(); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
