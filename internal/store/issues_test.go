package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func issueFixture() Issue {
	return Issue{TenantID: "issue-team", IssueID: "ISSUE-001", Title: "标题",
		Description: "合成描述", Kind: IssueKindBug, Status: IssueStatusOpen, Assignee: "alice"}
}

func TestIssueValidationAndHash(t *testing.T) {
	item := issueFixture()
	hash, err := IssueContentHash(item)
	if err != nil {
		t.Fatal(err)
	}
	// 独立拼出短字段的 uint64 大端长度，避免测试直接复用生产编码函数。
	bytes := []byte("issue-model-content-v1")
	for _, field := range []string{item.IssueID, item.Title, item.Description, "bug", "open", "alice"} {
		bytes = append(bytes, 0, 0, 0, 0, 0, 0, 0, byte(len(field)))
		bytes = append(bytes, field...)
	}
	digest := sha256.Sum256(bytes)
	if hash != hex.EncodeToString(digest[:]) {
		t.Fatal("hash field order or encoding changed")
	}
	for name, mutate := range map[string]func(*Issue){
		"id":          func(v *Issue) { v.IssueID += "2" },
		"title":       func(v *Issue) { v.Title += " " },
		"description": func(v *Issue) { v.Description += " " },
		"kind":        func(v *Issue) { v.Kind = IssueKindRequirement },
		"status":      func(v *Issue) { v.Status = IssueStatusClosed },
		"assignee":    func(v *Issue) { v.Assignee = "" },
	} {
		t.Run(name, func(t *testing.T) {
			v := item
			mutate(&v)
			changed, err := IssueContentHash(v)
			if err != nil || changed == hash {
				t.Fatal("business field missing from hash")
			}
		})
	}
	other := item
	other.TenantID, other.CreatedAt, other.UpdatedAt = "another-team", time.Now(), time.Now()
	if got, err := IssueContentHash(other); err != nil || got != hash {
		t.Fatal("tenant or timestamp entered hash")
	}
	a, b := item, item
	a.Title, a.Description = "ab", "c"
	b.Title, b.Description = "a", "bc"
	ha, _ := IssueContentHash(a)
	hb, _ := IssueContentHash(b)
	if ha == hb {
		t.Fatal("field boundaries ambiguous")
	}
	for name, mutate := range map[string]func(*Issue){
		"tenant":            func(v *Issue) { v.TenantID = "" },
		"id":                func(v *Issue) { v.IssueID = "private/path" },
		"id size":           func(v *Issue) { v.IssueID = strings.Repeat("a", 65) },
		"title blank":       func(v *Issue) { v.Title = "\t\n" },
		"title size":        func(v *Issue) { v.Title = strings.Repeat("文", 201) },
		"description size":  func(v *Issue) { v.Description = strings.Repeat("x", 4097) },
		"description blank": func(v *Issue) { v.Description = " " },
		"nul":               func(v *Issue) { v.Description = "private\x00text" },
		"utf8":              func(v *Issue) { v.Assignee = string([]byte{255}) },
		"assignee size":     func(v *Issue) { v.Assignee = strings.Repeat("人", 65) },
		"kind":              func(v *Issue) { v.Kind = "unknown" },
		"status":            func(v *Issue) { v.Status = "unknown" },
	} {
		t.Run("invalid/"+name, func(t *testing.T) {
			v := item
			mutate(&v)
			if !errors.Is(ValidateIssue(v), ErrInvalidInput) {
				t.Fatal("invalid field accepted")
			}
			if digest, err := IssueContentHash(v); digest != "" || !errors.Is(err, ErrInvalidInput) {
				t.Fatal("invalid content hashed")
			}
		})
	}
	item.IssueID, item.Title = strings.Repeat("a", 64), strings.Repeat("文", 200)
	item.Description, item.Assignee = strings.Repeat("x", 4096), strings.Repeat("人", 64)
	if err := ValidateIssue(item); err != nil {
		t.Fatal("exact limits rejected")
	}
}

// 仅替换事务提交，其他方法若被意外调用会立即失败；不为测试添加生产注入字段。
type issueCommitTx struct {
	pgx.Tx
	err   error
	calls int
}

func (tx *issueCommitTx) Commit(context.Context) error { tx.calls++; return tx.err }

func TestIssueSeedCommitClassification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   error
		unknown bool
	}{
		{"success", nil, false},
		{"rollback", pgx.ErrTxCommitRollback, false},
		{"constraint", &pgconn.PgError{Severity: "ERROR", Code: "23503", Detail: "private-detail"}, false},
		{"serialization", &pgconn.PgError{Severity: "ERROR", Code: "40001"}, false},
		{"unknown transaction", &pgconn.PgError{Severity: "ERROR", Code: "40003"}, true},
		{"connection", &pgconn.PgError{Severity: "ERROR", Code: "08006"}, true},
		{"transport", errors.New("private-wire-failure"), true},
		{"deadline after send", context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &issueCommitTx{err: tc.cause}
			err := commitIssueSeed(t.Context(), tx)
			if tx.calls != 1 || errors.Is(err, ErrIssueSeedCommitUnknown) != tc.unknown || !errors.Is(err, tc.cause) {
				t.Fatalf("wrong commit classification: %v", err)
			}
			if err != nil && strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
				t.Fatal("diagnostic leaked")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &issueCommitTx{}
	if err := commitIssueSeed(ctx, tx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrIssueSeedCommitUnknown) || tx.calls != 0 {
		t.Fatal("cancellation before commit must not send COMMIT")
	}
}
