package store

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 复用文档链路的协议夹具。仅拦截这个测试池真实 COMMIT 的成功响应。
func workflowLostCommit(t *testing.T, st *Store) (*Store, *atomic.Bool) {
	t.Helper()
	cfg := st.pool.Config()
	cfg.ConnConfig.TLSConfig = nil
	cfg.ConnConfig.Fallbacks = nil
	var observed atomic.Bool
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &documentLostCommitConn{Conn: conn, observed: &observed}, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("无法建立测试连接")
	}
	t.Cleanup(pool.Close)
	return &Store{pool: pool, timeout: 5 * time.Second}, &observed
}

func testRunApprovalTransactions(t *testing.T) {
	for _, phase := range []string{"start", "need", "failure", "pause", "approve", "reject", "execute", "precondition"} {
		for _, lost := range []bool{true, false} {
			name := "rollback"
			if lost {
				name = "lost"
			}
			t.Run(phase+"_"+name, func(t *testing.T) {
				st, p := workflowFixture(t)
				ctx := t.Context()
				var a Approval
				var ref *ApprovalResume
				want := RunStatusRunning
				switch phase {
				case "start":
				case "need", "failure", "pause":
					workflowStart(t, st, p)
				default:
					a = workflowPause(t, st, p)
					want = RunStatusWaitingApproval
					if phase == "execute" || phase == "precondition" {
						ref = workflowApprove(t, st, a)
						want = RunStatusPendingVerification
						if phase == "precondition" && st.SetMembership(ctx, p.ApproverUserID, p.TenantID, RoleViewer) != nil {
							t.Fatal("撤权失败")
						}
					}
				}
				before := snapshotRunTables(t, st)
				target := st
				var observed *atomic.Bool
				if lost {
					target, observed = workflowLostCommit(t, st)
				} else {
					// 每条分支都必须写 Run。延迟到提交时才失败，验证没有交付回调中的暂定结果。
					mustExec(t, st, `create function reject_run_commit() returns trigger language plpgsql as $$
						begin raise exception 'private-failure' using errcode='23514';end $$;
						create constraint trigger reject_run_commit after insert or update on agent_runs
						deferrable initially deferred for each row execute function reject_run_commit()`)
				}
				var err error
				var committed RunStatus
				var partial bool
				unknown := ErrRunCommitUnknown
				switch phase {
				case "start":
					var r Run
					var created bool
					r, created, err = target.StartRun(ctx, p)
					partial = created || r.ID != ""
					committed = RunStatusRunning
				case "need":
					err = target.FinishIssueDraftNeedInput(ctx, IssueDraftNeedInputParams{TenantID: p.TenantID, UserID: p.UserID, RunID: p.RunID, TokenUsage: workflowProposal(p).TokenUsage})
					committed = RunStatusNeedInput
				case "failure":
					err = target.FailIssueDraft(ctx, FailIssueDraftParams{TenantID: p.TenantID, UserID: p.UserID, RunID: p.RunID, ErrorCode: "AGENT_FAILED", ErrorStage: "analysis", ErrorOp: "model"})
					committed = RunStatusFailed
				case "pause":
					var out Approval
					out, err = target.PauseIssueRun(ctx, workflowProposal(p), rand.Reader)
					partial = out != (Approval{})
					committed = RunStatusWaitingApproval
				case "approve", "reject":
					op := ApprovalStatusApproved
					committed = RunStatusPendingVerification
					if phase == "reject" {
						op, committed = ApprovalStatusRejected, RunStatusCanceled
					}
					var out DecideApprovalResult
					out, err = target.DecideApproval(ctx, approvalDecision(a, op))
					unknown, partial = ErrApprovalCommitUnknown, out != (DecideApprovalResult{})
				case "execute", "precondition":
					var out RunResult
					out, err = target.ResumeApprovedIssue(ctx, ref)
					unknown, partial = ErrApprovalCommitUnknown, !reflect.DeepEqual(out, RunResult{})
					committed = RunStatusSucceeded
					if phase == "precondition" {
						committed = RunStatusFailed
					}
					if _, e := st.ResumeApprovedIssue(ctx, ref); !errors.Is(e, ErrApprovalResumeConsumed) {
						t.Fatal("提交异常后引用复活")
					}
				}
				if err == nil || partial {
					t.Fatal("错误交付了暂定结果")
				}
				assertIssueRedacted(t, err, "private-")
				if lost {
					if !observed.Load() || !errors.Is(err, unknown) {
						t.Fatalf("未观测到真实提交确认或未知分类不符：%T", err)
					}
					want = committed
				} else {
					requireDocumentSQLState(t, err, "23514")
					if errors.Is(err, unknown) || !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
						t.Fatal("明确回滚后结果不一致")
					}
					if phase == "start" {
						requireApprovalCount(t, st, 0)
						return
					}
				}
				r := workflowResult(t, st, p, want)
				if phase == "pause" && !lost || phase == "failure" || phase == "need" || phase == "start" {
					requireApprovalCount(t, st, 0)
				} else {
					requireApprovalCount(t, st, 1)
				}
				if want == RunStatusSucceeded {
					requireIssueCount(t, st, 1)
				} else {
					requireIssueCount(t, st, 0)
				}
				if lost && phase == "need" && (r.Run.TokenUsage == nil || r.Run.TokenUsage.TotalTokens != 5) {
					t.Fatal("澄清用量缺失")
				}
				if lost && phase == "failure" && (r.Run.ErrorStage != "analysis" || r.Run.ErrorOp != "model") {
					t.Fatal("草拟失败上下文缺失")
				}
				if lost && phase == "precondition" && r.Run.ErrorCode != "ISSUE_EXECUTION_PRECONDITION_FAILED" {
					t.Fatal("撤权失败分类错误")
				}
				if lost && (phase == "approve" || phase == "reject" || phase == "execute") {
					d, e := st.DecideApproval(ctx, approvalDecision(a, r.Run.Approval.Status))
					if e != nil || d.Changed || d.Resume != nil {
						t.Fatal("丢确认后重复决定生成恢复引用")
					}
				}
			})
		}
	}
	for _, table := range []string{"messages", "tool_calls", "issues"} {
		t.Run("abort_"+table, func(t *testing.T) {
			st, p := workflowFixture(t)
			a := workflowPause(t, st, p)
			ref := workflowApprove(t, st, a)
			before := snapshotRunTables(t, st)
			// issues 返回空行模拟非过期零插入，其余两种故障发生在 Issue 已插入以后。
			body := `raise exception 'private-injected';`
			if table == "issues" {
				body = `return null;`
			}
			mustExec(t, st, `create function abort_insert() returns trigger language plpgsql as $$begin `+body+`end$$;
				create trigger abort_insert before insert on `+table+` for each row execute function abort_insert()`)
			if _, err := st.ResumeApprovedIssue(t.Context(), ref); err == nil {
				t.Fatal("异常写入被判成功")
			}
			if _, err := st.ResumeApprovedIssue(t.Context(), ref); !errors.Is(err, ErrApprovalResumeConsumed) {
				t.Fatal("回滚后重复执行")
			}
			if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
				t.Fatal("执行留下部分结果")
			}
			requireIssueCount(t, st, 0)
			workflowResult(t, st, p, RunStatusPendingVerification)
		})
	}
}
