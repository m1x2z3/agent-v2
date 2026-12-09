package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestConversationClaimCommitClassification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   error
		unknown bool
	}{
		{"success", nil, false},
		{"rollback", pgx.ErrTxCommitRollback, false},
		{"constraint", &pgconn.PgError{Severity: "ERROR", Code: "23505", Detail: "private-key"}, false},
		{"serialization", &pgconn.PgError{Severity: "ERROR", Code: "40001"}, false},
		{"unknown", &pgconn.PgError{Severity: "ERROR", Code: "40003"}, true},
		{"connection", &pgconn.PgError{Severity: "ERROR", Code: "08006"}, true},
		{"lost response", io.EOF, true},
		{"deadline during commit", context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &identityTxStub{commitErr: tc.cause}
			err := commitConversationClaim(t.Context(), tx)
			if (err == nil) != (tc.cause == nil) || errors.Is(err, ErrConversationClaimCommitUnknown) != tc.unknown || tx.commits != 1 {
				t.Fatal("认领提交结果分类错误")
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatal("丢失内部原因")
			}
			if strings.Contains(fmt.Sprintf("%v %#v", err, err), "private-key") {
				t.Fatal("泄露原始数据库诊断")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &identityTxStub{}
	if err := commitConversationClaim(ctx, tx); !errors.Is(err, context.Canceled) ||
		errors.Is(err, ErrConversationClaimCommitUnknown) || tx.commits != 0 {
		t.Fatal("尚未发送提交的取消被当作结果未知")
	}
}
