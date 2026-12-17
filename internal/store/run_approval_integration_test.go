package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestIntegrationRunApproval(t *testing.T) {
	integrationDSN(t)
	t.Run("sources", testRunApprovalSources)
	t.Run("concurrency", testRunApprovalConcurrency)
	t.Run("ordered", testWorkflowDecisionOrder)
	t.Run("preconditions", testWorkflowPreconditions)
	t.Run("evidence", testRunApprovalEvidence)
	t.Run("authorization", testRunApprovalAuthorization)
	t.Run("transactions", testRunApprovalTransactions)
	t.Run("upgrade", testRunApprovalUpgrade)
	t.Run("locks", testRunApprovalLocks)
	t.Run("snapshot", testRunApprovalSnapshot)
}

func testWorkflowPreconditions(t *testing.T) {
	for _, name := range []string{"occupied", "retired"} {
		t.Run(name, func(t *testing.T) {
			st, p := workflowFixture(t)
			a := workflowPause(t, st, p)
			ctx := t.Context()
			// 同一份合法绑定分别遇到目标占用和工具版本停用，不篡改单据。
			version, cause := 2, ErrCreateIssueUnsupportedVersion
			if name == "occupied" {
				workflowSQL(t, st, `insert into issues(tenant_id,issue_id,title,description,kind,status,source)
					select tenant_id,issue_id,title,description,kind,'open','seed' from approvals`)
				version, cause = 1, ErrApprovalTargetOccupied
			}
			before := reconciliationSnapshot(t, st, "")
			decide := func(status ApprovalStatus) (DecideApprovalResult, error) {
				var out DecideApprovalResult
				err := st.approvalWrite(ctx, p.TenantID, func(tx pgx.Tx) error {
					var err error
					out, err = decideApprovalTx(ctx, tx, approvalDecision(a, status), version)
					return err
				})
				return out, err
			}
			// 同意失败不得记下决定或签发引用；相同前提下拒绝仍可收尾。
			if d, err := decide(ApprovalStatusApproved); !errors.Is(err, ErrApprovalPreconditionFailed) || !errors.Is(err, cause) || d != (DecideApprovalResult{}) || before != reconciliationSnapshot(t, st, "") {
				t.Fatal("首次同意前提检查失败")
			}
			if d, err := decide(ApprovalStatusRejected); err != nil || !d.Changed || d.Resume != nil || d.Approval.Status != ApprovalStatusRejected {
				t.Fatal("前提失败后无法拒绝")
			}
		})
	}
}

func testWorkflowDecisionOrder(t *testing.T) {
	for _, first := range []ApprovalStatus{ApprovalStatusApproved, ApprovalStatusRejected} {
		t.Run(string(first)+"_first", func(t *testing.T) {
			st, p := workflowFixture(t)
			a := workflowPause(t, st, p)
			ctx, tx := documentTestTx(t, st)
			second, status := ApprovalStatusRejected, RunStatusPendingVerification
			if first == ApprovalStatusRejected {
				second, status = ApprovalStatusApproved, RunStatusCanceled
			}
			// 首个决定暂不提交，让反向决定确实进入锁队列。
			if lockTeamMemberTenant(ctx, tx, p.TenantID) != nil {
				t.Fatal("首个决定加锁失败")
			}
			d, err := decideApprovalTx(ctx, tx, approvalDecision(a, first), 1)
			// 事务体返回时尚未确认提交，只有外层 DecideApproval 才能签发执行引用。
			if err != nil || !d.Changed || d.Approval.Status != first || d.Resume != nil {
				t.Fatal("首次决定或引用错误")
			}
			done := make(chan bool, 1)
			go func() {
				other, err := st.DecideApproval(ctx, approvalDecision(a, second))
				done <- errors.Is(err, ErrApprovalAlreadyDecided) && other == (DecideApprovalResult{})
			}()
			// 释放后只能保留赢家的状态；这里不消费引用，不能出现任何执行结果。
			if workflowBarrier(ctx, tx, 1, time.Time{}) != nil || tx.Commit(ctx) != nil || !<-done {
				t.Fatal("反向决定未按锁顺序冲突")
			}
			r := workflowResult(t, st, p, status)
			if r.Run.Approval == nil || r.Run.Approval.Status != first || first == ApprovalStatusRejected && r.Run.ErrorCode != "APPROVAL_REJECTED" {
				t.Fatal("决定与原申请不符")
			}
			requireIssueCount(t, st, 0)
		})
	}
}

func workflowFixture(t *testing.T) (*Store, StartRunParams) {
	t.Helper()
	st, req := approvalFixture(t)
	p := startRunParams("conv_1", req.RequestKey, "private-question")
	p.TenantID, p.UserID, p.ApproverUserID = req.TenantID, req.RequesterUserID, req.ApproverUserID
	p.RunID, p.Mode, p.ParentDeadline = approvalRunID, RunModeCreateIssue, time.Now().Add(time.Minute)
	for _, id := range []string{p.ConversationID, "conv_2"} {
		if _, err := st.CreateConversation(t.Context(), CreateConversationParams{TenantID: p.TenantID, UserID: p.UserID, ID: id}); err != nil {
			t.Fatal("创建申请会话失败")
		}
	}
	return st, p
}

func workflowStart(t *testing.T, st *Store, p StartRunParams) Run {
	t.Helper()
	r, created, err := st.StartRun(t.Context(), p)
	if err != nil || !created || r.Status != RunStatusRunning || r.DraftDeadlineAt == nil || r.ApproverUserID != p.ApproverUserID {
		t.Fatalf("启动失败：%T", err)
	}
	return r
}

func workflowProposal(p StartRunParams) PauseIssueRunParams {
	return PauseIssueRunParams{TenantID: p.TenantID, UserID: p.UserID, RunID: p.RunID, ApproverUserID: p.ApproverUserID,
		Title: "private-title", Description: "private-description", Kind: IssueKindBug, TokenUsage: &TokenUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}
}

func workflowPause(t *testing.T, st *Store, p StartRunParams) Approval {
	t.Helper()
	workflowStart(t, st, p)
	a, err := st.PauseIssueRun(t.Context(), workflowProposal(p), rand.Reader)
	if err != nil || a.RunID == nil || *a.RunID != p.RunID || a.RequestKey != "" || ValidateApproval(a) != nil {
		t.Fatalf("挂单失败：%T", err)
	}
	return a
}

func workflowApprove(t *testing.T, st *Store, a Approval) *ApprovalResume {
	t.Helper()
	d, err := st.DecideApproval(t.Context(), approvalDecision(a, ApprovalStatusApproved))
	if err != nil || !d.Changed || d.Resume == nil || d.Approval.DecidedBy == nil || *d.Approval.DecidedBy != a.ApproverUserID {
		t.Fatalf("首次批准失败：%T", err)
	}
	assertIssueRedacted(t, d.Resume, a.ApprovalID, *a.RunID)
	return d.Resume
}

func workflowResult(t *testing.T, st *Store, p StartRunParams, want RunStatus) RunResult {
	t.Helper()
	r, err := st.GetRunResult(t.Context(), p.TenantID, p.UserID, p.RunID)
	if err != nil || r.Run.Status != want || r.Run.ID != p.RunID || r.Run.Mode != RunModeCreateIssue {
		t.Fatalf("快照状态 %s，预期 %s，错误 %T", r.Run.Status, want, err)
	}
	if want != RunStatusSucceeded && (len(r.ToolCalls) != 0 || r.Run.AssistantMessageID != "" || r.Answer != "" || r.IssueID != "") {
		t.Fatal("非成功状态出现执行结果")
	}
	return r
}

func workflowSQL(t *testing.T, st *Store, query string, args ...any) {
	t.Helper()
	tag, err := st.pool.Exec(t.Context(), query, args...)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("隔离夹具影响行数 %d，错误 %T", tag.RowsAffected(), err)
	}
}

func testRunApprovalSources(t *testing.T) {
	st, p := workflowFixture(t)
	ctx := t.Context()
	run := workflowStart(t, st, p)
	if run.DraftDeadlineAt.Sub(run.CreatedAt) < 30*time.Second {
		t.Fatal("草拟期限误用了数据库短预算")
	}
	f := finishParams(run)
	f.TenantID, f.UserID = p.TenantID, p.UserID
	if _, err := st.FinishRun(ctx, f); !errors.Is(err, ErrRunWorkflowManaged) {
		t.Fatal("普通成功收尾绕过审批")
	}
	if _, err := st.FailRun(ctx, FailRunParams{TenantID: p.TenantID, UserID: p.UserID, RunID: p.RunID, Status: RunStatusFailed, ErrorCode: "AGENT_FAILED"}); !errors.Is(err, ErrRunWorkflowManaged) {
		t.Fatal("普通失败收尾绕过审批")
	}
	for _, stmt := range []string{
		`update agent_runs set status='waiting_approval'`,
		`update agent_runs set status='pending_verification'`,
		`update agent_runs set approver_user_id='admin',status='waiting_approval'`,
		`update agent_runs set mode='auto',status='failed',error_code='BAD',finished_at=clock_timestamp()`,
		`update agent_runs set created_by=null,status='need_input',finished_at=clock_timestamp()`,
	} {
		_, err := st.pool.Exec(ctx, stmt)
		requireDocumentSQLState(t, err, "23514")
	}
	manual := createPending(t, st, CreateApprovalRequest{TenantID: p.TenantID, RequesterUserID: p.UserID, ApproverUserID: p.ApproverUserID, RequestKey: p.IdempotencyKey, Title: "private-title", Description: "private-description", Kind: IssueKindBug})
	// 以手工单为来源构造非法关联，独立检查行级保护、两种排斥空间和提交时的双表检查。
	const clone = `insert into approvals select (jsonb_populate_record(null::approvals,to_jsonb(a)||jsonb_build_object(
		'run_id',$1::text,'idempotency_key',null,'approval_id','apr_'||repeat('1',32),'operation_id','op_'||repeat('2',32))||$2::jsonb)).*
		from approvals a where run_id is null`
	for _, change := range []string{`{"run_id":null}`, `{"idempotency_key":"manual"}`, `{"tenant_id":"other-team"}`, `{"requester_user_id":"admin"}`, `{"approver_user_id":"admin"}`, `{}`} {
		_, err := st.pool.Exec(ctx, clone, p.RunID, change)
		requireDocumentSQLState(t, err, "23514")
	}
	for key, val := range map[string]string{"approval_id": manual.ApprovalID, "operation_id": manual.OperationID} {
		_, err := st.pool.Exec(ctx, clone, p.RunID, map[string]string{key: val})
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "23P01" || !errors.Is(classifyApprovalInsertError(ctx, err), ErrApprovalIDGeneration) {
			t.Fatal("跨来源重复 ID 未命中排斥约束")
		}
	}
	ctxTx, tx := documentTestTx(t, st)
	if _, err := tx.Exec(ctxTx, clone, p.RunID, `{}`); err != nil {
		t.Fatal("合法的事务中间状态被拒绝")
	}
	_, err := tx.Exec(ctxTx, clone, p.RunID, `{"approval_id":"apr_33333333333333333333333333333333","operation_id":"op_44444444444444444444444444444444"}`)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23P01" || pg.ConstraintName != "approvals_run_uq" {
		t.Fatal("同一 Run 允许重复挂单")
	}
	if tx.Rollback(ctxTx) != nil {
		t.Fatal("释放排斥测试事务失败")
	}
	var generated int
	reader := approvalReaderFunc(func(b []byte) (int, error) { generated += len(b); return rand.Read(b) })
	a, err := st.PauseIssueRun(ctx, workflowProposal(p), reader)
	if err != nil || generated != 48 {
		t.Fatalf("首次发号字节数 %d 或挂单错误 %T", generated, err)
	}
	if _, err = st.PauseIssueRun(ctx, workflowProposal(p), reader); !errors.Is(err, ErrIssueRunNotWaiting) || generated != 48 {
		t.Fatal("重复挂单重新发号")
	}
	for _, stmt := range []string{
		`update approvals set run_id=null,idempotency_key='changed' where run_id is not null`,
		`update approvals set status='approved',decided_at=clock_timestamp(),decided_by=approver_user_id where run_id is not null`,
		`update agent_runs set status='pending_verification'`,
	} {
		_, err = st.pool.Exec(ctx, stmt)
		requireDocumentSQLState(t, err, "23514")
	}
	next := p
	next.RunID, next.RequestID, next.UserMessageID, next.IdempotencyKey = strings.TrimSuffix(p.RunID, "1")+"2", "req_2", "msg_2", "second"
	other := workflowPause(t, st, next)
	if a.ApprovalID == other.ApprovalID || a.OperationID == other.OperationID {
		t.Fatal("不同 Run 共用了审批或操作")
	}
	requireApprovalCount(t, st, 3)
	if d, err := st.DecideApproval(ctx, approvalDecision(manual, ApprovalStatusApproved)); err != nil || !d.Changed || d.Resume != nil {
		t.Fatal("手工决定错误交付恢复引用")
	}
	for _, read := range []func(context.Context, StartRunParams) (Run, bool, error){st.StartRun, st.replayAfterConflict} {
		for _, field := range []string{"question", "conversation", "mode", "candidate", "same"} {
			q := p
			switch field {
			case "question":
				q.Question += "!"
			case "conversation":
				q.ConversationID = "conv_2"
			case "mode":
				q.Mode, q.ApproverUserID = RunModeAuto, ""
			case "candidate":
				q.ApproverUserID = "missing"
			}
			r, fresh, err := read(ctx, q)
			if fresh || field == "same" && (err != nil || r.ID != p.RunID) || field != "same" && !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("重放比较失败：%s", field)
			}
		}
	}
	requireIssueCount(t, st, 0)
}

func testRunApprovalConcurrency(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed_%t", mixed), func(t *testing.T) {
			st, p := workflowFixture(t)
			ctx := t.Context()
			var a Approval
			type decision struct {
				d   DecideApprovalResult
				err error
			}
			done := make(chan decision, 8)
			gate := make(chan struct{})
			for range cap(done) {
				go func() {
					<-gate
					_, fresh, err := st.StartRun(ctx, p)
					done <- decision{DecideApprovalResult{Changed: fresh}, err}
				}()
			}
			close(gate)
			var created int
			for range cap(done) {
				d := <-done
				if d.err != nil {
					t.Error("并发申请失败")
				}
				if d.d.Changed {
					created++
				}
			}
			if created != 1 {
				t.Fatal("并发申请生效次数不为一")
			}
			a, err := st.PauseIssueRun(ctx, workflowProposal(p), rand.Reader)
			if err != nil {
				t.Fatal("并发申请挂单失败")
			}
			if _, err := st.AppendMessage(ctx, AppendMessageParams{TenantID: p.TenantID, UserID: p.UserID, ConversationID: p.ConversationID, ID: "later", Role: MessageRoleUser, Content: "later"}); err != nil {
				t.Fatal("等待时追加消息失败")
			}
			for i := range cap(done) {
				op := ApprovalStatusApproved
				if mixed && i%2 == 1 {
					op = ApprovalStatusRejected
				}
				go func() { d, err := st.DecideApproval(ctx, approvalDecision(a, op)); done <- decision{d, err} }()
			}
			var winner DecideApprovalResult
			var changed, conflicts int
			for range cap(done) {
				result := <-done
				if errors.Is(result.err, ErrApprovalAlreadyDecided) {
					conflicts++
				} else if result.err != nil {
					t.Error("决定失败")
				}
				if result.d.Changed {
					changed++
					winner = result.d
				} else if result.d.Resume != nil {
					t.Error("重放交付了引用")
				}
			}
			if changed != 1 || mixed && conflicts != 4 || !mixed && conflicts != 0 {
				t.Fatal("并发决定次数不符")
			}
			if winner.Approval.Status == ApprovalStatusRejected {
				if winner.Resume != nil || workflowResult(t, st, p, RunStatusCanceled).Run.ErrorCode != "APPROVAL_REJECTED" {
					t.Fatal("拒绝仍可恢复")
				}
				requireIssueCount(t, st, 0)
				return
			}
			if winner.Resume == nil {
				t.Fatal("首个批准缺少引用")
			}
			if _, err := st.ResumeApprovedIssue(ctx, &ApprovalResume{}); !errors.Is(err, ErrApprovalResumeInvalid) {
				t.Fatal("接受空引用")
			}
			ref := *winner.Resume
			results := make(chan error, 8)
			for i := range cap(results) {
				r := winner.Resume
				if i%2 != 0 {
					r = &ref
				}
				go func() { _, err := st.ResumeApprovedIssue(ctx, r); results <- err }()
			}
			success := 0
			for range cap(results) {
				err := <-results
				if err == nil {
					success++
				} else if !errors.Is(err, ErrApprovalResumeConsumed) {
					t.Errorf("恢复错误 %T", err)
				}
			}
			if success != 1 {
				t.Fatal("引用及副本未共享一次性消费状态")
			}
			requireIssueCount(t, st, 1)
			r := workflowResult(t, st, p, RunStatusSucceeded)
			if r.IssueID != a.IssueID || r.Answer != "已创建 Issue："+a.IssueID || len(r.ToolCalls) != 1 || r.Run.TokenUsage == nil || r.Run.TokenUsage.TotalTokens != 5 {
				t.Fatal("恢复结果或用量错误")
			}
			var valid bool
			if st.pool.QueryRow(ctx, `select i.created_by=$1 and i.create_operation_id=$2 and i.title=$3 and i.description=$4 and m.sequence=3
				from issues i join messages m on m.tenant_id=i.tenant_id where m.id=$5 and i.issue_id=$6`, p.UserID, a.OperationID, a.Title, a.Description, r.Run.AssistantMessageID, a.IssueID).Scan(&valid) != nil || !valid {
				t.Fatal("原绑定、创建者或消息序号不符")
			}
			if d, err := st.DecideApproval(ctx, approvalDecision(a, ApprovalStatusApproved)); err != nil || d.Changed || d.Resume != nil {
				t.Fatal("已成功决定被重复执行")
			}
			_, err = st.pool.Exec(ctx, `update agent_runs set status='pending_verification',assistant_message_id=null,analysis_summary=null,finished_at=null`)
			requireDocumentSQLState(t, err, "23514")
		})
	}
}

func testRunApprovalEvidence(t *testing.T) {
	st, p := workflowFixture(t)
	a := workflowPause(t, st, p)
	ref := workflowApprove(t, st, a)
	ctx := t.Context()
	workflowResult(t, st, p, RunStatusPendingVerification)
	// 损坏只在单独事务中制造并回滚；同一条快照查询必须拒绝矛盾证据。
	reject := func(name, sql string) {
		t.Run(name, func(t *testing.T) {
			ctx, tx := documentTestTx(t, st)
			if tag, err := tx.Exec(ctx, sql); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("未能构造损坏快照：%T", err)
			}
			_, err := readIssueSnapshot(ctx, tx, p.TenantID, p.UserID, p.RunID)
			if !errors.Is(err, ErrApprovalResumeState) && !errors.Is(err, ErrInvalidApprovalData) {
				t.Fatal("损坏证据未被拒绝")
			}
		})
	}
	reject("pending_tool", `insert into tool_calls(tenant_id,run_id,id,sequence,tool_name,arguments,output) select tenant_id,id,'x',1,'create_issue','{}','{}' from agent_runs`)
	reject("pending_target", `insert into issues(tenant_id,issue_id,title,description,kind,status,source) select tenant_id,issue_id,title,description,kind,'open','seed' from approvals`)
	if _, err := st.ResumeApprovedIssue(ctx, ref); err != nil {
		t.Fatal("合法结果未提交")
	}
	before := snapshotRunTables(t, st)
	// 解除单行约束只在可回滚的损坏夹具中进行，确保快照校验本身也能识别错误摘要。
	reject("summary", `alter table agent_runs disable trigger agent_runs_workflow_guard_trigger;
		alter table agent_runs drop constraint agent_runs_workflow_fields;
		update agent_runs set analysis_summary='wrong'`)
	reject("binding", `alter table approvals disable trigger approvals_guard_trigger;
		update approvals set binding_hash=repeat('0',64)`)
	for name, sql := range map[string]string{
		"assistant":      `update messages set content='wrong' where role='assistant'`,
		"role":           `update messages set role='user' where role='assistant'`,
		"user":           `update messages set role='assistant' where role='user'`,
		"missing":        `delete from tool_calls`,
		"extra":          `insert into tool_calls(tenant_id,run_id,id,sequence,tool_name,arguments,output) select tenant_id,run_id,'x',2,tool_name,arguments,output from tool_calls`,
		"sequence":       `update tool_calls set sequence=2`,
		"arguments":      `update tool_calls set arguments=arguments||'{"extra":true}'`,
		"output":         `update tool_calls set output='{"issue_id":null}'`,
		"wrong_title":    `update issues set title='wrong'`,
		"wrong_owner":    `update issues set created_by='reviewer'`,
		"target_only":    `update issues set create_operation_id='op_'||repeat('0',32)`,
		"operation_only": `update issues set issue_id='NEW-'||repeat('0',32)`,
		"neither":        `delete from issues`,
		"seed":           `update issues set source='seed',created_by=null,create_operation_id=null,create_tool_version=null`,
		"split":          `update issues set issue_id='NEW-'||repeat('0',32);insert into issues(tenant_id,issue_id,title,description,kind,status,source) select tenant_id,issue_id,title,description,kind,'open','seed' from approvals`,
	} {
		reject(name, sql)
	}
	workflowResult(t, st, p, RunStatusSucceeded)
	if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
		t.Fatal("读取修改了持久化结果")
	}
}

func testRunApprovalAuthorization(t *testing.T) {
	st, p := workflowFixture(t)
	ctx := t.Context()
	a := workflowPause(t, st, p)
	bad := approvalDecision(a, ApprovalStatusApproved)
	bad.ApproverUserID = "admin"
	requireDecisionError(t, st, bad, ErrApprovalNotFound)
	bad = approvalDecision(a, ApprovalStatusApproved)
	bad.BindingHash = strings.Repeat("0", 64)
	requireDecisionError(t, st, bad, ErrApprovalBindingMismatch)
	if _, err := st.GetRunResult(ctx, p.TenantID, p.ApproverUserID, p.RunID); !errors.Is(err, ErrRunNotFound) {
		t.Fatal("审批人读取了他人 Run")
	}
	if st.SetMembership(ctx, p.ApproverUserID, p.TenantID, RoleViewer) != nil {
		t.Fatal("候选降级失败")
	}
	if r, fresh, err := st.StartRun(ctx, p); err != nil || fresh || r.ID != p.RunID {
		t.Fatal("重放重新要求候选资格")
	}
	requireDecisionError(t, st, approvalDecision(a, ApprovalStatusApproved), ErrTeamMemberPermissionDenied)
	if st.SetMembership(ctx, p.ApproverUserID, p.TenantID, RoleMaintainer) != nil || st.SetMembership(ctx, p.UserID, p.TenantID, RoleViewer) != nil {
		t.Fatal("调整成员失败")
	}
	workflowResult(t, st, p, RunStatusWaitingApproval)
	if _, _, err := st.StartRun(ctx, p); !errors.Is(err, ErrTeamMemberPermissionDenied) {
		t.Fatal("Viewer 可以重放申请")
	}
	requireDecisionError(t, st, approvalDecision(a, ApprovalStatusApproved), ErrApprovalPreconditionFailed)
	if d, err := st.DecideApproval(ctx, approvalDecision(a, ApprovalStatusRejected)); err != nil || !d.Changed || d.Resume != nil {
		t.Fatal("申请人降级后不能拒绝")
	}
	workflowResult(t, st, p, RunStatusCanceled)
	if st.SetUserDisabled(ctx, p.UserID, true) != nil {
		t.Fatal("禁用申请人失败")
	}
	if _, err := st.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrRunNotFound) {
		t.Fatal("禁用成员仍可读")
	}
	if st.SetUserDisabled(ctx, p.UserID, false) != nil || st.RemoveMembership(ctx, p.UserID, p.TenantID) != nil {
		t.Fatal("移除成员失败")
	}
	if _, err := st.GetRunResult(ctx, p.TenantID, p.UserID, p.RunID); !errors.Is(err, ErrRunNotFound) {
		t.Fatal("移除成员仍可读")
	}
}
