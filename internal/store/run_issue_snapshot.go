package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// 草拟和等待可能在写事务内刚刚完成。锁后另发一条查询，避免拿锁前的快照派生过期。
func (s *Store) getIssueRun(ctx context.Context, tenant, owner, id string) (out RunResult, retErr error) {
	// 只有可能从草拟或等待状态派生出超时的快照需要再确认，正常终态直接返回。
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
	// 先等正在挂单或决定的事务释放 Run，再以新语句读取其提交后的状态。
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
	       (u.role='user' and r.document_answer is null) is true,u.content,
	       r.async_contract_version,r.async_deadline_at,r.async_profile_hash,
	       r.async_input_hash,r.async_dispatch_status,r.async_stream_id,
	       r.async_dispatch_attempted_at,r.async_published_at,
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

// issueRunEvidence 保留同一条语句读取的持久化状态和原单，不把派生过期当作执行结果。
type issueRunEvidence struct {
	result         RunResult
	approval       *Approval
	now            time.Time
	operationFound bool
	targetFound    bool
	targetMatches  bool
}

func (issueRunEvidence) String() string   { return "store.issueRunEvidence{redacted}" }
func (issueRunEvidence) GoString() string { return "store.issueRunEvidence{redacted}" }

func readIssueSnapshot(ctx context.Context, q rowQuerier, tenant, owner, id string) (RunResult, error) {
	e, err := readIssueEvidence(ctx, q, tenant, owner, id)
	if err != nil {
		return RunResult{}, err
	}
	// 只有详情投影使用派生状态；审批摘要与原单分开，不能修改原决定。
	result := e.result
	if a := e.approval; a != nil {
		result.Run.Approval = &RunApproval{ApprovalID: a.ApprovalID, Status: a.Status, ExpiresAt: a.ExpiresAt.UTC()}
	}
	if err := deriveRunStatus(&result.Run, e.now); err != nil {
		return RunResult{}, err
	}
	return result, nil
}

func readIssueEvidence(ctx context.Context, q rowQuerier, tenant, owner, id string) (*issueRunEvidence, error) {
	var e issueRunEvidence
	r := &e.result.Run
	var a Approval
	var created, expires *time.Time
	var prompt, completion, total, count *int64
	var assistant, summary, answer, approvalID, key, toolID *string
	var userOK, assistantOK bool
	var userContent *string
	var asyncContractVersion *int
	var asyncDeadline *time.Time
	var asyncProfileHash, asyncInputHash, asyncDispatchStatus, asyncStreamID *string
	var asyncAttemptedAt, asyncPublishedAt *time.Time
	var toolOK *bool
	var call ToolCall
	// 在同一快照读取原申请、审批、目标和执行结果，避免把并发提交前后的记录拼成一次结论。
	err := q.QueryRow(ctx, issueSnapshotSQL, tenant, id, owner).Scan(
		&r.ID, &r.ConversationID, &r.UserMessageID, &r.RequestID, &r.Status, &r.Model, &r.Mode,
		&r.CreatedAt, &r.FinishedAt, &r.ApproverUserID, &r.DraftDeadlineAt, &r.ExecutionVersion,
		&r.ErrorCode, &r.ErrorStage, &r.ErrorOp, &prompt, &completion, &total,
		&assistant, &summary, &answer, &userOK, &userContent,
		&asyncContractVersion, &asyncDeadline, &asyncProfileHash, &asyncInputHash, &asyncDispatchStatus,
		&asyncStreamID, &asyncAttemptedAt, &asyncPublishedAt,
		&assistantOK,
		&approvalID, &key, &a.RunID, &a.RequesterUserID, &a.ApproverUserID,
		&a.OperationID, &a.ToolName, &a.ToolVersion, &a.TargetKind, &a.RequireAbsent, &a.IssueID,
		&a.Title, &a.Description, &a.Kind, &a.InitialStatus, &a.Assignee, &a.BindingHash, &a.Status,
		&created, &expires, &a.DecidedAt, &a.DecidedBy, &e.operationFound, &e.targetFound, &e.targetMatches,
		&count, &toolOK, &toolID, &call.Arguments, &call.Output, &e.now)
	if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, createIssueError(ctx, "read workflow snapshot", err)
	}
	asyncSnapshot, err := asyncSnapshotFromColumnsForRead(r.Status, r.CreatedAt, asyncContractVersion,
		asyncDeadline, asyncProfileHash, asyncInputHash, asyncDispatchStatus,
		asyncStreamID, asyncAttemptedAt, asyncPublishedAt)
	if err != nil {
		return nil, err
	}
	r.Async = asyncSnapshot
	// 先检查原用户消息和执行版本，再按落库状态核实完成时间、失败码及用量是否完整。
	if !userOK || r.ExecutionVersion != 1 || r.DraftDeadlineAt == nil || r.ApproverUserID == owner ||
		!validTeamMemberID(r.ApproverUserID) || !workflowRunID.MatchString(r.ID) {
		return nil, ErrInvalidApprovalData
	}
	if r.Async != nil && (userContent == nil ||
		asyncInputHashForStored(tenant, owner, r.ConversationID, r.Mode, r.ApproverUserID, *userContent) != r.Async.InputHash) {
		return nil, ErrInvalidAsyncRunData
	}
	unfinished := r.Status == RunStatusQueued || r.Status == RunStatusRunning ||
		r.Status == RunStatusWaitingApproval || r.Status == RunStatusPendingVerification
	if unfinished != (r.FinishedAt == nil) || (r.Status == RunStatusFailed || r.Status == RunStatusCanceled) != (r.ErrorCode != "") ||
		r.FinishedAt != nil && r.FinishedAt.Before(r.CreatedAt) {
		return nil, ErrInvalidApprovalData
	}
	if prompt != nil || completion != nil || total != nil {
		if prompt == nil || completion == nil || total == nil || r.Status == RunStatusRunning {
			return nil, ErrInvalidApprovalData
		}
		r.TokenUsage = &TokenUsage{PromptTokens: *prompt, CompletionTokens: *completion, TotalTokens: *total}
		if validateStoredUsage(*r.TokenUsage) != nil {
			return nil, ErrInvalidApprovalData
		}
	}
	// 有单时校验双方身份和挂单、决定、完成的先后顺序；无单时不能出现审批或执行结论。
	if approvalID != nil {
		if key != nil || a.RunID == nil || *a.RunID != id || created == nil || expires == nil ||
			a.RequesterUserID != owner || a.ApproverUserID != r.ApproverUserID ||
			!validWorkflowApprovalTime(*created, r.CreatedAt, *r.DraftDeadlineAt, e.now) ||
			a.DecidedAt != nil && r.FinishedAt != nil && r.FinishedAt.Before(*a.DecidedAt) {
			return nil, ErrInvalidApprovalData
		}
		a.TenantID, a.ApprovalID, a.ExecutionVersion = tenant, *approvalID, r.ExecutionVersion
		a.CreatedAt, a.ExpiresAt = *created, *expires
		// 核对持久化的决定与 Run 终态，并按原提案和执行版本重算摘要，不能用派生过期代替批准。
		if !validWorkflowPair(r, &a, e.now) {
			return nil, ErrInvalidApprovalData
		}
		if err := ValidateApproval(a); err != nil {
			return nil, err
		}
		e.approval = &a
	} else if r.Status != RunStatusQueued && r.Status != RunStatusRunning && r.Status != RunStatusNeedInput &&
		r.Status != RunStatusFailed && r.Status != RunStatusCanceled ||
		r.ErrorCode == "APPROVAL_REJECTED" || r.ErrorCode == "APPROVAL_EXPIRED" ||
		r.ErrorCode == "ISSUE_EXECUTION_PRECONDITION_FAILED" || r.ErrorCode == issueWriteNotCommitted {
		return nil, ErrInvalidApprovalData
	}
	// 比对按操作 ID 和目标编号找到的记录。待核对时即使是其他操作占号，也不能判为未提交。
	if err := e.validateTarget(); err != nil {
		return nil, err
	}
	// 非成功也要检查实际的工具行和消息关联，不能以空 DTO 代替。
	if r.Status != RunStatusSucceeded {
		if assistant != nil || summary != nil || count != nil {
			return nil, fmt.Errorf("%w: unexpected workflow result", ErrApprovalResumeState)
		}
		return &e, nil
	}
	// 目标存在还不能证明整次执行成功。固定回复和唯一工具记录也必须指向原审批及同一 Issue。
	if !assistantOK || assistant == nil || summary == nil || *summary != issueSuccessSummary ||
		answer == nil || *answer != "已创建 Issue："+a.IssueID ||
		count == nil || *count != 1 || toolOK == nil || !*toolOK || toolID == nil {
		return nil, fmt.Errorf("%w: incomplete workflow result", ErrApprovalResumeState)
	}
	r.AssistantMessageID, r.AnalysisSummary = *assistant, *summary
	call.ID, call.Sequence, call.ToolName = *toolID, 1, a.ToolName
	e.result.Answer, e.result.IssueID, e.result.ToolCalls = *answer, a.IssueID, []ToolCall{call}
	return &e, nil
}

// 原操作命中时必须与目标和成功结果相符。其他操作占号不否定已确认的失败，
// 但待核对时不能把占号解释成原操作未提交。
func (e *issueRunEvidence) validateTarget() error {
	status := e.result.Run.Status
	switch {
	case e.operationFound && !e.targetMatches:
		return errors.Join(ErrApprovalResumeState, ErrCreateIssueOperationConflict)
	case e.operationFound && status != RunStatusSucceeded:
		return fmt.Errorf("%w: unexpected workflow operation", ErrApprovalResumeState)
	case e.targetFound && !e.operationFound && (status == RunStatusPendingVerification || status == RunStatusSucceeded):
		return errors.Join(ErrApprovalResumeState, ErrCreateIssueTargetConflict)
	case status == RunStatusSucceeded && (!e.operationFound || !e.targetFound || !e.targetMatches):
		return fmt.Errorf("%w: missing workflow target", ErrApprovalResumeState)
	}
	return nil
}
