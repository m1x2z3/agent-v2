package store

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 嵌入接口只为隔离提交/回滚协议；未使用的方法一旦被误调会使测试失败。
type identityTxStub struct {
	pgx.Tx
	commitErr, rollbackErr error
	commits                int
	rollbackCtxErr         error
}

func (tx *identityTxStub) Commit(context.Context) error { tx.commits++; return tx.commitErr }
func (tx *identityTxStub) Rollback(ctx context.Context) error {
	tx.rollbackCtxErr = ctx.Err()
	return tx.rollbackErr
}

func TestIdentityCommitOutcomeAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"success", nil, false}, {"rollback", pgx.ErrTxCommitRollback, false},
		{"constraint", &pgconn.PgError{Severity: "ERROR", Code: "23514"}, false},
		{"serialization", &pgconn.PgError{Severity: "ERROR", Code: "40001"}, false},
		{"unknown", &pgconn.PgError{Severity: "ERROR", Code: "40003"}, true},
		{"connection", &pgconn.PgError{Severity: "ERROR", Code: "08006"}, true},
		{"eof", io.EOF, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &identityTxStub{commitErr: tc.err}
			err := commitIdentityTx(t.Context(), tx, "test")
			if errors.Is(err, ErrIdentityCommitUnknown) != tc.unknown || (err == nil) != (tc.err == nil) || tx.commits != 1 {
				t.Fatal("提交结果分类不符")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &identityTxStub{}
	err := commitIdentityTx(ctx, tx, "test")
	if !errors.Is(err, context.Canceled) || tx.commits != 0 {
		t.Fatal("发送提交前取消仍调用 Commit")
	}
	original := ErrIdentityConflict
	tx.rollbackErr = io.EOF
	cleanupIdentityTx(tx, "test", &original)
	if !errors.Is(original, ErrIdentityConflict) || tx.rollbackCtxErr != nil || original == ErrIdentityConflict {
		t.Fatal("清理未保留原错或未使用独立预算")
	}
}

func TestIdentityWriteInvalidInput(t *testing.T) {
	st := &Store{}
	for _, call := range []func() error{
		func() error { return st.BootstrapOwner(t.Context(), BootstrapOwnerParams{}) },
		func() error { return st.CreateUser(t.Context(), CreateUserParams{}) },
		func() error { return st.CreateTenant(t.Context(), CreateTenantParams{}) },
		func() error { return st.SetMembership(t.Context(), "user", "team", "owner") },
		func() error { return st.RemoveMembership(t.Context(), "", "team") },
		func() error { return st.SetUserDisabled(t.Context(), "", true) },
	} {
		if err := call(); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("非法参数没有在连接前拒绝")
		}
	}
}
