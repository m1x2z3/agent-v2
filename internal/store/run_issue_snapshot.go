package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// 草拟和等待可能在写事务内刚刚完成。锁后另发一条查询，避免拿锁前的快照派生过期。
func (s *Store) getIssueRun(ctx context.Context, tenant, owner, id string) (out RunResult, retErr error) {
	first, err := readIssueSnapshot(ctx, s.pool, tenant, owner, id)
	if err != nil {
		return RunResult{}, err
	}
	if first.Run.ErrorCode != "ISSUE_DRAFT_TIMEOUT" &&
		(first.Run.Approval == nil || first.Run.Approval.Status != ApprovalStatusExpired) {
		return first, nil
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return RunResult{}, createIssueError(ctx, "begin run snapshot", err)
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, "run snapshot"); err != nil {
			out, retErr = RunResult{}, errors.Join(retErr, err)
		}
	}()
	if err := lockSnapshotRuns(ctx, tx, tenant, owner, []string{id}); err != nil {
		return RunResult{}, err
	}
	return readIssueSnapshot(ctx, tx, tenant, owner, id)
}

func lockSnapshotRuns(ctx context.Context, tx pgx.Tx, tenant, owner string, ids []string) error {
	tag, err := tx.Exec(ctx, `select id from agent_runs
		where tenant_id=$1 and created_by=$2 and id=any($3::text[]) and mode='create_issue'
		order by id collate "C" for share`, tenant, owner, ids)
	if err != nil {
		return createIssueError(ctx, "lock run snapshot", err)
	}
	if tag.RowsAffected() != int64(len(ids)) {
		return ErrRunNotFound
	}
	return nil
}

// 不复用创建权限：有效成员（包括 Viewer）可查询本人历史记录。
// 同一快照按操作和目标各查一次，工具只取前两行即可识别缺失、重复或内容不符。
const issueSnapshotSQL = `
	select r.id,r.conversation_id,r.user_message_id,r.request_id,r.status,r.model,r.mode,
	       r.created_at,r.finished_at,r.approver_user_id,r.draft_deadline_at,r.execution_version,
	       coalesce(r.error_code,''),coalesce(r.error_stage,''),coalesce(r.error_op,''),
	       r.prompt_tokens,r.completion_tokens,r.total_tokens,
	       r.assistant_message_id,r.analysis_summary,m.content,
	       (u.role='user' and r.document_answer is null) is true,
	       (m.role='assistant' and m.sequence>u.sequence) is true,
	       a.approval_id,a.idempotency_key,a.run_id,
	       coalesce(a.requester_user_id,''),coalesce(a.approver_user_id,''),
	       coalesce(a.operation_id,''),coalesce(a.tool_name,''),coalesce(a.tool_version,0),
	       coalesce(a.target_kind,''),coalesce(a.require_absent,false),coalesce(a.issue_id,''),
	       coalesce(a.title,''),coalesce(a.description,''),coalesce(a.kind,''),coalesce(a.initial_status,''),
	       a.assignee,coalesce(a.binding_hash,''),coalesce(a.status,''),a.created_at,a.expires_at,a.decided_at,a.decided_by,
	       op.issue_id is not null, target.issue_id is not null,
	       (op.issue_id=target.issue_id and op.created_by=r.created_by and op.create_tool_version=a.tool_version
	        and op.title=a.title and op.description=a.description and op.kind=a.kind
	        and op.status='open' and op.assignee is null) is true,
	       tools.n,tools.valid,tools.id,tools.arguments,tools.output,clock_timestamp()
	from agent_runs r
	join conversations c on c.tenant_id=r.tenant_id and c.id=r.conversation_id and c.created_by=r.created_by
	join users viewer on viewer.id=r.created_by and not viewer.disabled
	join memberships member on member.tenant_id=r.tenant_id and member.user_id=r.created_by
	left join messages u on u.tenant_id=r.tenant_id and u.conversation_id=r.conversation_id and u.id=r.user_message_id
	left join messages m on m.tenant_id=r.tenant_id and m.conversation_id=r.conversation_id and m.id=r.assistant_message_id
	left join approvals a on a.run_id is not null and array[a.tenant_id,a.run_id]=array[r.tenant_id,r.id]
	left join issues op on op.tenant_id=r.tenant_id and op.source='created' and op.create_operation_id=a.operation_id
	left join issues target on target.tenant_id=r.tenant_id and target.issue_id=a.issue_id
	left join lateral (
	    select count(*) over() as n, t.id, t.arguments, t.output,
	           t.sequence=1 and t.tool_name='create_issue'
	           and t.arguments=jsonb_build_object('approval_id',a.approval_id)
	           and t.output=jsonb_build_object('issue_id',a.issue_id) as valid
	    from (select id,sequence,tool_name,arguments,output from tool_calls
	          where tenant_id=r.tenant_id and run_id=r.id order by sequence limit 2) t
	    limit 1
	) tools on true
	where r.tenant_id=$1 and r.id=$2 and r.created_by=$3 and r.mode='create_issue'`

func readIssueSnapshot(ctx context.Context, q rowQuerier, tenant, owner, id string) (RunResult, error) {
	var result RunResult
	r := &result.Run
	var a Approval
	var now time.Time
	var created, expires *time.Time
	var prompt, completion, total, count *int64
	var assistant, summary, answer, approvalID, key, toolID *string
	var userOK, assistantOK, operation, target, matches bool
	var toolOK *bool
	var call ToolCall
	err := q.QueryRow(ctx, issueSnapshotSQL, tenant, id, owner).Scan(
		&r.ID, &r.ConversationID, &r.UserMessageID, &r.RequestID, &r.Status, &r.Model, &r.Mode,
		&r.CreatedAt, &r.FinishedAt, &r.ApproverUserID, &r.DraftDeadlineAt, &r.ExecutionVersion,
		&r.ErrorCode, &r.ErrorStage, &r.ErrorOp, &prompt, &completion, &total,
		&assistant, &summary, &answer, &userOK, &assistantOK,
		&approvalID, &key, &a.RunID, &a.RequesterUserID, &a.ApproverUserID,
		&a.OperationID, &a.ToolName, &a.ToolVersion, &a.TargetKind, &a.RequireAbsent, &a.IssueID,
		&a.Title, &a.Description, &a.Kind, &a.InitialStatus, &a.Assignee, &a.BindingHash, &a.Status,
		&created, &expires, &a.DecidedAt, &a.DecidedBy, &operation, &target, &matches,
		&count, &toolOK, &toolID, &call.Arguments, &call.Output, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunResult{}, ErrRunNotFound
	}
	if err != nil {
		return RunResult{}, createIssueError(ctx, "read workflow snapshot", err)
	}
	if !userOK || r.ExecutionVersion != 1 || r.DraftDeadlineAt == nil || r.ApproverUserID == owner ||
		!validTeamMemberID(r.ApproverUserID) || !workflowRunID.MatchString(r.ID) {
		return RunResult{}, ErrInvalidApprovalData
	}
	unfinished := r.Status == RunStatusRunning || r.Status == RunStatusWaitingApproval || r.Status == RunStatusPendingVerification
	if unfinished != (r.FinishedAt == nil) || (r.Status == RunStatusFailed || r.Status == RunStatusCanceled) != (r.ErrorCode != "") ||
		r.FinishedAt != nil && r.FinishedAt.Before(r.CreatedAt) {
		return RunResult{}, ErrInvalidApprovalData
	}
	if prompt != nil || completion != nil || total != nil {
		if prompt == nil || completion == nil || total == nil || r.Status == RunStatusRunning {
			return RunResult{}, ErrInvalidApprovalData
		}
		r.TokenUsage = &TokenUsage{PromptTokens: *prompt, CompletionTokens: *completion, TotalTokens: *total}
		if validateStoredUsage(*r.TokenUsage) != nil {
			return RunResult{}, ErrInvalidApprovalData
		}
	}
	if approvalID != nil {
		if key != nil || a.RunID == nil || *a.RunID != id || created == nil || expires == nil ||
			a.RequesterUserID != owner || a.ApproverUserID != r.ApproverUserID ||
			!validWorkflowApprovalTime(*created, r.CreatedAt, *r.DraftDeadlineAt, now) ||
			a.DecidedAt != nil && r.FinishedAt != nil && r.FinishedAt.Before(*a.DecidedAt) ||
			!validWorkflowPair(r.Status, r.ErrorCode, a.Status) {
			return RunResult{}, ErrInvalidApprovalData
		}
		a.TenantID, a.ApprovalID, a.ExecutionVersion = tenant, *approvalID, r.ExecutionVersion
		a.CreatedAt, a.ExpiresAt = *created, *expires
		if err := ValidateApproval(a); err != nil {
			return RunResult{}, err
		}
		r.Approval = &RunApproval{ApprovalID: a.ApprovalID, Status: a.Status, ExpiresAt: a.ExpiresAt.UTC()}
	} else if r.Status != RunStatusRunning && r.Status != RunStatusNeedInput &&
		r.Status != RunStatusFailed && r.Status != RunStatusCanceled ||
		r.ErrorCode == "APPROVAL_REJECTED" || r.ErrorCode == "APPROVAL_EXPIRED" || r.ErrorCode == "ISSUE_EXECUTION_PRECONDITION_FAILED" {
		return RunResult{}, ErrInvalidApprovalData
	}
	// 非成功也要查库排除工具及原操作，不能以空 DTO 代替。已明确失败允许其他操作占号。
	if r.Status != RunStatusSucceeded {
		if assistant != nil || summary != nil || count != nil || operation ||
			r.Status == RunStatusPendingVerification && target {
			return RunResult{}, ErrApprovalResumeState
		}
		if err := deriveRunStatus(r, now); err != nil {
			return RunResult{}, err
		}
		return result, nil
	}
	if !matches || !assistantOK || assistant == nil || summary == nil || *summary != issueSuccessSummary ||
		answer == nil || *answer != "已创建 Issue："+a.IssueID ||
		count == nil || *count != 1 || toolOK == nil || !*toolOK || toolID == nil {
		return RunResult{}, ErrApprovalResumeState
	}
	r.AssistantMessageID, r.AnalysisSummary = *assistant, *summary
	call.ID, call.Sequence, call.ToolName = *toolID, 1, a.ToolName
	result.Answer, result.IssueID, result.ToolCalls = *answer, a.IssueID, []ToolCall{call}
	return result, nil
}
