package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const approvalRunID = "run_00000000-0000-4000-8000-000000000001"

func TestRunApprovalBinding(t *testing.T) {
	t.Run("redacted", func(t *testing.T) {
		input := StartRunParams{Question: "private-question", IdempotencyKey: "private-key"}
		run := Run{AnalysisSummary: "private-summary", ApproverUserID: "private-reviewer"}
		call := ToolCall{Arguments: []byte(`{"approval_id":"private-id"}`), Output: []byte(`{"issue_id":"private-result"}`)}
		result := RunResult{Run: run, Answer: "private-answer", ToolCalls: []ToolCall{call}}
		// RawMessage 的默认格式是字节数组，不能只检查字符串标记。
		for _, value := range []any{input, run, call, result} {
			for _, format := range []string{"%v", "%+v", "%#v"} {
				if fmt.Sprintf(format, value) != fmt.Sprintf("%T{redacted}", value) {
					t.Fatal("Run 或工具记录格式化未脱敏")
				}
			}
		}
	})
	manual := approvalVector()
	id, other := approvalRunID, "run_00000000-0000-4000-8000-000000000002"
	a := manual
	a.RequestKey, a.RunID, a.ExecutionVersion = "", &id, 1
	// 独立按 20 项原始字节和 8 字节大端长度前缀生成，不由被测编码器反推。
	a.BindingHash = "ca311deeb01ba2abd5fe78224e71be1b477de02bd320e44487dedae125d45cbc"
	for _, original := range []Approval{manual, a} {
		if got, err := ApprovalBindingHash(original.BindingInput()); err != nil || got != original.BindingHash || ValidateApproval(original) != nil {
			t.Fatal("审批来源与固定向量不一致")
		}
	}
	for name, change := range map[string]func(*Approval){
		"manual_hash": func(b *Approval) { b.BindingHash = manual.BindingHash },
		"missing_run": func(b *Approval) { b.RunID = nil },
		"other_run":   func(b *Approval) { b.RunID = &other },
		"manual_key":  func(b *Approval) { b.RequestKey = manual.RequestKey },
		"version":     func(b *Approval) { b.ExecutionVersion++ },
		"proposal":    func(b *Approval) { b.Description += " " },
		"not_null":    func(b *Approval) { s := ""; b.Assignee = &s },
	} {
		t.Run(name, func(t *testing.T) {
			b := a
			change(&b)
			if !errors.Is(ValidateApproval(b), ErrInvalidApprovalData) {
				t.Fatal("损坏的 Workflow 绑定被接受")
			}
		})
	}
	t.Run("clock", func(t *testing.T) {
		for _, delta := range []time.Duration{-time.Microsecond, 0, time.Microsecond} {
			for _, status := range []RunStatus{RunStatusRunning, RunStatusWaitingApproval, RunStatusPendingVerification} {
				r := Run{Mode: RunModeCreateIssue, Status: status, DraftDeadlineAt: &a.ExpiresAt}
				if status != RunStatusRunning {
					r.Approval = &RunApproval{Status: ApprovalStatusPending, ExpiresAt: a.ExpiresAt}
				}
				if status == RunStatusPendingVerification {
					r.Approval.Status = ApprovalStatusApproved
				}
				expired := delta >= 0 && status != RunStatusPendingVerification
				if deriveRunStatus(&r, a.ExpiresAt.Add(delta)) != nil || expired && (r.Status != RunStatusFailed || r.FinishedAt == nil || !r.FinishedAt.Equal(a.ExpiresAt)) || !expired && (r.Status != status || r.FinishedAt != nil) {
					t.Fatal("到期边界或已经批准的状态错误")
				}
			}
		}
	})
	t.Run("error_chain", func(t *testing.T) {
		for _, code := range []string{"23P01", "23505"} {
			cause := &pgconn.PgError{Code: code, ConstraintName: "approvals_run_uq"}
			err := classifyApprovalInsertError(t.Context(), cause)
			if !errors.Is(err, cause) || errors.Is(err, errApprovalKeyRace) || errors.Is(err, ErrApprovalIDGeneration) {
				t.Fatal("Run 排斥冲突不能走手工重放或重新发号")
			}
		}
		for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
			if err := workflowDecisionError(cause); !errors.Is(err, ErrWorkflowDecisionTimeout) || !errors.Is(err, cause) {
				t.Fatal("决定超时错误链缺失")
			}
			if err := runSnapshotError(cause); !errors.Is(err, ErrRunSnapshotTimeout) || !errors.Is(err, cause) {
				t.Fatal("快照超时错误链缺失")
			}
		}
	})
}
