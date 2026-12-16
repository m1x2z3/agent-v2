package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 方案中的独立固定向量。不得用被测编码器回填期望摘要。
func approvalVector() Approval {
	return Approval{
		TenantID: "issue-team", RequesterUserID: "issue-user", ApproverUserID: "reviewer",
		ApprovalID: "apr_" + strings.Repeat("a", 32), OperationID: "op_" + strings.Repeat("b", 32),
		IssueID: "NEW-" + strings.Repeat("c", 32), RequestKey: "private-key",
		ToolName: "create_issue", ToolVersion: 1, TargetKind: "local_issue", RequireAbsent: true,
		Title: " 合成测试 ", Description: "第一行\n第二行", Kind: IssueKindBug, InitialStatus: IssueStatusOpen,
		Status: ApprovalStatusPending, CreatedAt: time.UnixMicro(1700000000123456).UTC(),
		ExpiresAt:   time.UnixMicro(1700086400123456).UTC(),
		BindingHash: "d7396c7b65e8df7429cb9a1f718954a64163099d1e590d306618963ad772fb92",
	}
}

func TestApprovalBindingAndIntegrity(t *testing.T) {
	a := approvalVector()
	if hash, err := ApprovalBindingHash(a.BindingInput()); err != nil || hash != a.BindingHash || ValidateApproval(a) != nil {
		t.Fatal("绑定不符合 v1 固定向量")
	}
	for _, v := range []any{a, a.BindingInput(), CreateApprovalResult{Approval: a}, DecideApprovalResult{Approval: a}} {
		assertIssueRedacted(t, v, a.BindingHash, a.RequestKey, a.Title, "第一行")
	}
	empty := ""
	for name, change := range map[string]func(*Approval){
		"tenant":          func(b *Approval) { b.TenantID = "other-team" },
		"id":              func(b *Approval) { b.ApprovalID = "apr_" + strings.Repeat("f", 32) },
		"requester":       func(b *Approval) { b.RequesterUserID = "other" },
		"approver":        func(b *Approval) { b.ApproverUserID = "other" },
		"operation":       func(b *Approval) { b.OperationID = "op_" + strings.Repeat("e", 32) },
		"tool":            func(b *Approval) { b.ToolName = "other" },
		"unknown version": func(b *Approval) { b.ToolVersion++ },
		"target":          func(b *Approval) { b.TargetKind = "other" },
		"absence":         func(b *Approval) { b.RequireAbsent = false },
		"number":          func(b *Approval) { b.IssueID = "NEW-" + strings.Repeat("d", 32) },
		"title":           func(b *Approval) { b.Title = strings.TrimSpace(b.Title) },
		"description":     func(b *Approval) { b.Description += " " },
		"kind":            func(b *Approval) { b.Kind = IssueKindRequirement },
		"status":          func(b *Approval) { b.InitialStatus = IssueStatusClosed },
		"empty assignee":  func(b *Approval) { b.Assignee = &empty },
		"creation":        func(b *Approval) { b.CreatedAt = b.CreatedAt.Add(time.Microsecond) },
		"expiry":          func(b *Approval) { b.ExpiresAt = b.ExpiresAt.Add(time.Microsecond) },
		"microsecond": func(b *Approval) {
			b.CreatedAt = b.CreatedAt.Add(time.Microsecond)
			b.ExpiresAt = b.ExpiresAt.Add(time.Microsecond)
		},
		"hash":             func(b *Approval) { b.BindingHash = strings.Repeat("0", 64) },
		"key":              func(b *Approval) { b.RequestKey = "has space" },
		"derived":          func(b *Approval) { b.Status = ApprovalStatusExpired },
		"partial decision": func(b *Approval) { b.DecidedBy = &a.ApproverUserID },
	} {
		t.Run(name, func(t *testing.T) {
			b := a
			change(&b)
			if err := ValidateApproval(b); !errors.Is(err, ErrInvalidApprovalData) || errors.Is(err, ErrApprovalBindingMismatch) {
				t.Fatal("原单异常未被识别为存量错误")
			}
		})
	}
	// 时区和申请键不影响绑定，时间精度为数据库微秒。
	a.RequestKey = "different"
	a.CreatedAt = a.CreatedAt.In(time.FixedZone("test", 8*3600))
	if ValidateApproval(a) != nil || ApprovalStatusAt(a, a.ExpiresAt.Add(-time.Microsecond)) != ApprovalStatusPending ||
		ApprovalStatusAt(a, a.ExpiresAt) != ApprovalStatusExpired {
		t.Fatal("时间或申请键语义错误")
	}
	for _, status := range []ApprovalStatus{ApprovalStatusApproved, ApprovalStatusRejected} {
		b := a
		b.Status = status
		b.DecidedBy = &a.ApproverUserID
		if ValidateApproval(b) == nil {
			t.Fatal("缺决定时间")
		}
		for _, stamp := range []time.Time{a.CreatedAt.Add(-time.Microsecond), a.CreatedAt, a.ExpiresAt.Add(-time.Microsecond), a.ExpiresAt} {
			b.DecidedAt = &stamp
			valid := !stamp.Before(a.CreatedAt) && stamp.Before(a.ExpiresAt)
			if (ValidateApproval(b) == nil) != valid || ApprovalStatusAt(b, a.ExpiresAt) != status {
				t.Fatal("决定时间边界或终态错误")
			}
		}
		b.DecidedAt = &a.CreatedAt
		b.DecidedBy = &a.RequesterUserID
		if ValidateApproval(b) == nil {
			t.Fatal("伪造决定人")
		}
	}
}

func TestApprovalVersionAndInsertErrors(t *testing.T) {
	a := approvalVector()
	if ValidateApproval(a) != nil || ApprovalStatusAt(a, a.CreatedAt) != ApprovalStatusPending {
		t.Fatal("合法历史绑定被拒绝")
	}
	// 只改变当前支持的版本，不修改历史单据或摘要。版本不匹配必须先于目标查询返回。
	actor := approvalActor{enabled: true, member: true, role: RoleDeveloper}
	err := checkApprovalPreconditions(t.Context(), nil, a, actor, 2)
	if !errors.Is(err, ErrApprovalPreconditionFailed) || !errors.Is(err, ErrCreateIssueUnsupportedVersion) ||
		errors.Is(err, ErrInvalidApprovalData) || ValidateApproval(a) != nil {
		t.Fatal("已停用的合法历史版本必须仍可核对，但不能首次同意")
	}
	unknown := a
	unknown.ToolVersion = 2
	if _, err := ApprovalBindingHash(unknown.BindingInput()); !errors.Is(err, ErrInvalidApprovalData) ||
		!errors.Is(ValidateApproval(unknown), ErrInvalidApprovalData) {
		t.Fatal("未知版本不能生成或通过历史绑定校验")
	}
	for _, tc := range []struct {
		code, name string
		want       error
	}{
		{"23P01", "approvals_request_key_uq", errApprovalKeyRace},
		{"23P01", "approvals_operation_uq", ErrApprovalIDGeneration},
		{"23P01", "approvals_id_uq", ErrApprovalIDGeneration},
		{"23P01", "other", nil}, {"23505", "approvals_request_key_uq", nil},
		{"23514", "approvals_request_key_uq", nil},
	} {
		cause := &pgconn.PgError{Code: tc.code, ConstraintName: tc.name, Detail: "private-diagnostic"}
		err := classifyApprovalInsertError(t.Context(), cause)
		if !errors.Is(err, cause) || errors.Is(err, ErrApprovalIdempotencyConflict) ||
			errors.Is(err, errApprovalKeyRace) != (tc.want == errApprovalKeyRace) ||
			errors.Is(err, ErrApprovalIDGeneration) != (tc.want == ErrApprovalIDGeneration) {
			t.Fatal("唯一约束分类错误")
		}
		assertIssueRedacted(t, err, "private-")
	}
}

func TestApprovalCommitAndCleanup(t *testing.T) {
	for _, tc := range []struct{ cause, want error }{
		{pgx.ErrTxCommitRollback, ErrApprovalCommitFailed},
		{&pgconn.PgError{Severity: "ERROR", Code: "23503", Message: "private-fault"}, ErrApprovalCommitFailed},
		{&pgconn.PgError{Severity: "ERROR", Code: "40003"}, ErrApprovalCommitUnknown},
		{&pgconn.PgError{Severity: "ERROR", Code: "08006"}, ErrApprovalCommitUnknown},
		{context.DeadlineExceeded, ErrApprovalCommitUnknown},
		{errors.New("private-wire"), ErrApprovalCommitUnknown},
	} {
		tx := &issueCommitTx{err: tc.cause}
		err := commitApproval(t.Context(), tx)
		if tx.calls != 1 || !errors.Is(err, tc.cause) || !errors.Is(err, tc.want) ||
			errors.Is(err, ErrApprovalCommitUnknown) == errors.Is(err, ErrApprovalCommitFailed) {
			t.Fatal("提交分类、次数或错误链不符")
		}
		assertIssueRedacted(t, err, "private-")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := &issueCommitTx{}
	if err := commitApproval(ctx, tx); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrApprovalCommitFailed) || tx.calls != 0 {
		t.Fatal("取消后发送了提交")
	}
	cause := errors.New("private-cleanup")
	fault := documentFaultTx{rollback: func(c context.Context) error {
		end, ok := c.Deadline()
		if !ok || c.Err() != nil || time.Until(end) > 5*time.Second {
			t.Fatal("清理未使用独立预算")
		}
		return cause
	}}
	err := rollbackTeamMemberTx(fault, "approval")
	if !errors.Is(err, cause) {
		t.Fatal("回滚原因丢失")
	}
	assertIssueRedacted(t, err, "private-")
}
