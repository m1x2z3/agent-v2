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

func createIssueFixtureRequest(op, issueID string) CreateIssueRequest {
	return CreateIssueRequest{
		TenantID: "issue-team", CreatedBy: "issue-user",
		OperationID: op, IssueID: issueID,
		Title: "Synthetic create", Description: "Synthetic body",
		Kind: IssueKindBug, Status: IssueStatusOpen, ToolVersion: 1,
	}
}

func assertIssueRedacted(t *testing.T, value any, markers ...string) {
	t.Helper()
	formatted := fmt.Sprintf("%v %+v %#v", value, value, value)
	for _, marker := range markers {
		if strings.Contains(formatted, marker) {
			t.Fatal("issue data or diagnostic leaked")
		}
	}
}

func TestNewCreateIssueRequest(t *testing.T) {
	want := createIssueFixtureRequest("op_"+strings.Repeat("01", 16), "NEW-"+strings.Repeat("ab", 16))
	raw := strings.Repeat("\x01", 16) + strings.Repeat("\xab", 16)
	makeRequest := func(r io.Reader) (CreateIssueRequest, error) {
		return NewCreateIssueRequest(want.TenantID, want.CreatedBy, want.Title, want.Description, want.Kind, r)
	}
	if got, err := makeRequest(strings.NewReader(raw)); err != nil || got != want {
		t.Fatal("双 ID 的顺序或固定提案字段不符")
	}
	for _, n := range []int{1, 16, 31} {
		got, err := makeRequest(strings.NewReader(raw[:n]))
		if got != (CreateIssueRequest{}) || !errors.Is(err, ErrCreateIssueIDGeneration) ||
			!errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			t.Fatal("随机源不足时丢失原因或返回部分提案")
		}
	}
}

func TestCreateIssueRequestValidation(t *testing.T) {
	valid := createIssueFixtureRequest("op_"+strings.Repeat("a", 32), "NEW-"+strings.Repeat("b", 32))
	if err := validateCreateIssueRequest(valid); err != nil {
		t.Fatal("valid request rejected")
	}
	assertIssueRedacted(t, valid, valid.Title, valid.Description, valid.CreatedBy, valid.OperationID, valid.IssueID)
	assertIssueRedacted(t, CreateIssueResult{IssueID: valid.IssueID}, valid.IssueID)
	for name, change := range map[string]func(*CreateIssueRequest){
		"tenant":              func(r *CreateIssueRequest) { r.TenantID = " " },
		"creator":             func(r *CreateIssueRequest) { r.CreatedBy = "\x00" },
		"operation":           func(r *CreateIssueRequest) { r.OperationID = "op_" },
		"operation uppercase": func(r *CreateIssueRequest) { r.OperationID = "op_" + strings.Repeat("A", 32) },
		"operation prefix":    func(r *CreateIssueRequest) { r.OperationID = "id_" + strings.Repeat("a", 32) },
		"number":              func(r *CreateIssueRequest) { r.IssueID = "NEW-" },
		"number prefix":       func(r *CreateIssueRequest) { r.IssueID = "OLD-" + strings.Repeat("a", 32) },
		"number uppercase":    func(r *CreateIssueRequest) { r.IssueID = strings.ToUpper(r.IssueID) },
		"number hex":          func(r *CreateIssueRequest) { r.IssueID = "NEW-" + strings.Repeat("g", 32) },
		"number length":       func(r *CreateIssueRequest) { r.IssueID += "0" },
		"title":               func(r *CreateIssueRequest) { r.Title = strings.Repeat("文", 201) },
		"description":         func(r *CreateIssueRequest) { r.Description = strings.Repeat("x", 4097) },
		"kind":                func(r *CreateIssueRequest) { r.Kind = "other" },
		"status":              func(r *CreateIssueRequest) { r.Status = IssueStatusClosed },
	} {
		t.Run(name, func(t *testing.T) {
			req := valid
			change(&req)
			// Fake 没有 SQL 实现；若无效请求仍然访问数据库，用例会立即失败。
			for _, run := range []func(context.Context, pgx.Tx, CreateIssueRequest) (CreateIssueResult, error){createIssueTx, reconcileCreateIssue} {
				if got, err := run(t.Context(), &issueCommitTx{}, req); !errors.Is(err, ErrInvalidInput) || got != (CreateIssueResult{}) {
					t.Fatal("invalid binding accepted")
				}
			}
		})
	}
	valid.ToolVersion = 2
	if err := validateCreateIssueRequest(valid); !errors.Is(err, ErrCreateIssueUnsupportedVersion) {
		t.Fatal("unsupported version not distinguished")
	}
}

func TestCreateIssueInsertError(t *testing.T) {
	for _, tc := range []struct {
		code, constraint string
		want             error
	}{
		{"23505", "issues_pkey", ErrCreateIssueTargetConflict},
		{"23505", "issues_tenant_operation_uidx", ErrCreateIssueOperationConflict},
		{"23505", "another_index", nil},
		{"23514", "issues_pkey", nil},
	} {
		cause := &pgconn.PgError{Code: tc.code, ConstraintName: tc.constraint, Message: "private-title"}
		err := classifyCreateIssueInsertError(t.Context(), cause)
		if !errors.Is(err, cause) || errors.Is(err, ErrInvalidInput) ||
			errors.Is(err, ErrCreateIssueOperationConflict) != (tc.want == ErrCreateIssueOperationConflict) ||
			errors.Is(err, ErrCreateIssueTargetConflict) != (tc.want == ErrCreateIssueTargetConflict) {
			t.Fatal("wrong database error classification")
		}
		assertIssueRedacted(t, err, "private-")
	}
}

func TestCreateIssueCommitClassification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cause, want error
	}{
		{"success", nil, nil},
		{"rollback", pgx.ErrTxCommitRollback, ErrCreateIssueCommitFailed},
		{"constraint", &pgconn.PgError{Severity: "ERROR", Code: "23503", Message: "private-title"}, ErrCreateIssueCommitFailed},
		{"serialization", &pgconn.PgError{Severity: "ERROR", Code: "40001"}, ErrCreateIssueCommitFailed},
		{"unknown", &pgconn.PgError{Severity: "ERROR", Code: "40003"}, ErrCreateIssueCommitUnknown},
		{"connection", &pgconn.PgError{Severity: "ERROR", Code: "08006"}, ErrCreateIssueCommitUnknown},
		{"fatal", &pgconn.PgError{Severity: "FATAL", Code: "57P01"}, ErrCreateIssueCommitUnknown},
		{"wire", errors.New("private-wire-error"), ErrCreateIssueCommitUnknown},
		{"EOF", io.EOF, ErrCreateIssueCommitUnknown},
		{"deadline", context.DeadlineExceeded, ErrCreateIssueCommitUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &issueCommitTx{err: tc.cause}
			err := commitCreateIssue(t.Context(), tx)
			if tx.calls != 1 || !errors.Is(err, tc.cause) || !errors.Is(err, tc.want) ||
				errors.Is(err, ErrCreateIssueCommitFailed) && errors.Is(err, ErrCreateIssueCommitUnknown) {
				t.Fatal("wrong outcome, lost cause or unexpected retry")
			}
			assertIssueRedacted(t, err, "private-")
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &issueCommitTx{}
	if err := commitCreateIssue(ctx, tx); !errors.Is(err, ErrCreateIssueCommitFailed) || !errors.Is(err, context.Canceled) || tx.calls != 0 {
		t.Fatal("cancellation before commit must not send COMMIT")
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	err := commitCreateIssue(ctx, documentFaultTx{commit: func(context.Context) error {
		cancel()
		return io.EOF
	}})
	if !errors.Is(err, ErrCreateIssueCommitUnknown) || !errors.Is(err, io.EOF) || !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation after send lost transport cause or outcome")
	}
}

func TestCreateIssueRollbackCleanup(t *testing.T) {
	failure := errors.New("private-cleanup-fault")
	for _, cause := range []error{nil, pgx.ErrTxClosed, failure} {
		calls := 0
		tx := documentFaultTx{rollback: func(ctx context.Context) error {
			calls++
			deadline, ok := ctx.Deadline()
			if ctx.Err() != nil || !ok || time.Until(deadline) > 5*time.Second {
				t.Error("cleanup did not have an independent bounded context")
			}
			return cause
		}}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := createIssueFixtureRequest("op_"+strings.Repeat("a", 32), "NEW-"+strings.Repeat("b", 32))
		got, err := runCreateIssueTx(ctx, tx, req)
		if calls != 1 || got != (CreateIssueResult{}) || !errors.Is(err, context.Canceled) ||
			errors.Is(err, pgx.ErrTxClosed) || errors.Is(err, failure) != (cause == failure) {
			t.Fatal("cleanup lost original error or rollback failure")
		}
		assertIssueRedacted(t, err, "private-")
	}
}
