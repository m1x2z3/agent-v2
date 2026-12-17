package store

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/jackc/pgx/v5"
)

const issueSuccessSummary = "已按审批创建 Issue"

// 仅在 B 的全部锁和执行前提检查完成后构造，不在事务外保存。
type lockedApprovalTx struct {
	pgx.Tx
	approval Approval
}

func approvedIssueRequest(a Approval) CreateIssueRequest {
	return CreateIssueRequest{
		TenantID: a.TenantID, CreatedBy: a.RequesterUserID, OperationID: a.OperationID, IssueID: a.IssueID,
		Title: a.Title, Description: a.Description, Kind: a.Kind, Status: a.InitialStatus, ToolVersion: a.ToolVersion,
	}
}

// ResumeApprovedIssue 在事务 B 前消费引用。回滚、超时及提交未知都不复位。
func (s *Store) ResumeApprovedIssue(ctx context.Context, ref *ApprovalResume) (RunResult, error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil || ref == nil || ref.consumed == nil ||
		!validIdentityID(ref.tenantID) || !validApprovalID(ref.approvalID) ||
		!workflowRunID.MatchString(ref.runID) || !validIdentityID(ref.approverUserID) {
		return RunResult{}, ErrApprovalResumeInvalid
	}
	if !ref.consume() {
		return RunResult{}, ErrApprovalResumeConsumed
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var result RunResult
	err := s.approvalWrite(ctx, ref.tenantID, func(tx pgx.Tx) error {
		var err error
		result, err = executeApprovalTx(ctx, tx, ref)
		return err
	})
	if err != nil {
		return RunResult{}, err
	}
	return result, nil
}

func executeApprovalTx(ctx context.Context, tx pgx.Tx, ref *ApprovalResume) (RunResult, error) {
	// 预查只确定锁集合。团队锁后先按字节序锁双方账号及成员，再锁 Run、审批和会话。
	var requester, conversation string
	err := tx.QueryRow(ctx, `select requester_user_id from approvals`+approvalByID+`
		and run_id=$3 and approver_user_id=$4`, ref.tenantID, ref.approvalID, ref.runID, ref.approverUserID).Scan(&requester)
	if err != nil {
		return RunResult{}, executionLockError(ctx, "locate requester", err)
	}
	actors, err := lockApprovalActors(ctx, tx, ref.tenantID, requester, ref.approverUserID)
	if err != nil {
		return RunResult{}, err
	}
	err = tx.QueryRow(ctx, `select conversation_id from agent_runs
		where tenant_id=$1 and id=$2 and created_by=$3 and approver_user_id=$4
		  and mode='create_issue' and status='pending_verification' and assistant_message_id is null
		for update`, ref.tenantID, ref.runID, requester, ref.approverUserID).Scan(&conversation)
	if err != nil {
		return RunResult{}, executionLockError(ctx, "lock execution run", err)
	}
	var id string
	err = tx.QueryRow(ctx, `select approval_id from approvals`+approvalByID+`
		and run_id=$3 for share`, ref.tenantID, ref.approvalID, ref.runID).Scan(&id)
	if err != nil {
		return RunResult{}, executionLockError(ctx, "lock execution approval", err)
	}
	err = tx.QueryRow(ctx, `select id from conversations
		where tenant_id=$1 and id=$2 and created_by=$3 for update`, ref.tenantID, conversation, requester).Scan(&id)
	if err != nil {
		return RunResult{}, executionLockError(ctx, "lock execution conversation", err)
	}
	// 所有等待结束后重新读取原绑定和双方资格。缺失或矛盾的证据不能当作前提失败。
	a, err := scanApproval(ctx, tx, tx.QueryRow(ctx, approvalColumns+approvalByID, ref.tenantID, ref.approvalID))
	if err != nil {
		return RunResult{}, err
	}
	if a.RunID == nil || *a.RunID != ref.runID || a.Status != ApprovalStatusApproved ||
		a.RequesterUserID != requester || a.ApproverUserID != ref.approverUserID {
		return RunResult{}, ErrApprovalResumeState
	}
	expired, occupied, err := executionEvidence(ctx, tx, a)
	if err != nil {
		return RunResult{}, err
	}
	requestErr, approveErr := actors[requester].requireRequester(), actors[ref.approverUserID].requireApprover()
	switch {
	case errors.Is(requestErr, ErrInvalidIdentityData), errors.Is(approveErr, ErrInvalidIdentityData):
		return RunResult{}, ErrInvalidIdentityData
	case expired:
		return failExecution(ctx, tx, a, "APPROVAL_EXPIRED", "expiry")
	case requestErr != nil:
		return failExecution(ctx, tx, a, "ISSUE_EXECUTION_PRECONDITION_FAILED", "requester")
	case approveErr != nil:
		return failExecution(ctx, tx, a, "ISSUE_EXECUTION_PRECONDITION_FAILED", "approver")
	case occupied:
		return failExecution(ctx, tx, a, "ISSUE_EXECUTION_PRECONDITION_FAILED", "target")
	case a.ToolVersion != createIssueToolVersion || a.ExecutionVersion != 1:
		return failExecution(ctx, tx, a, "ISSUE_EXECUTION_PRECONDITION_FAILED", "version")
	}
	result, err := createIssueTx(ctx, &lockedApprovalTx{Tx: tx, approval: a}, approvedIssueRequest(a))
	if errors.Is(err, pgx.ErrNoRows) {
		// 只有未插入且能证明已经跨期时才允许失败收尾；约束错误不能在失败事务中重查。
		expired, _, checkErr := executionEvidence(ctx, tx, a)
		if checkErr != nil {
			return RunResult{}, checkErr
		}
		if expired {
			return failExecution(ctx, tx, a, "APPROVAL_EXPIRED", "expiry")
		}
	}
	if err != nil {
		return RunResult{}, err
	}
	if !result.Inserted {
		return RunResult{}, ErrApprovalResumeState
	}
	return finishExecution(ctx, tx, a, conversation)
}

func executionLockError(ctx context.Context, op string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrApprovalResumeState
	}
	return createIssueError(ctx, op, err)
}

// 目标可能被其他操作占用；原操作或工具已经存在则不能补写，也不能改记失败。
func executionEvidence(ctx context.Context, tx pgx.Tx, a Approval) (bool, bool, error) {
	var expired, occupied, existing, tools bool
	err := tx.QueryRow(ctx, `select clock_timestamp() >= $5,
		exists(select 1 from issues where tenant_id=$1 and issue_id=$2),
		exists(select 1 from issues where tenant_id=$1 and source='created' and create_operation_id=$3),
		exists(select 1 from tool_calls where tenant_id=$1 and run_id=$4)`,
		a.TenantID, a.IssueID, a.OperationID, *a.RunID, a.ExpiresAt).Scan(&expired, &occupied, &existing, &tools)
	if err != nil {
		return false, false, createIssueError(ctx, "check execution evidence", err)
	}
	if existing || tools {
		return false, false, ErrApprovalResumeState
	}
	return expired, occupied, nil
}

const executionRunWhere = `
	where tenant_id=$1 and id=$2 and mode='create_issue' and status='pending_verification'
	  and assistant_message_id is null and exists (
	    select 1 from approvals a where array[a.tenant_id,a.approval_id]=array[$1::text,$3::text]
	      and a.run_id=$2 and a.status='approved' and a.binding_hash=$4
	      and a.requester_user_id=agent_runs.created_by and a.decided_by=agent_runs.approver_user_id)`

func failExecution(ctx context.Context, tx pgx.Tx, a Approval, code, reason string) (RunResult, error) {
	run := Run{ID: *a.RunID, Mode: RunModeCreateIssue, Status: RunStatusFailed, ErrorCode: code}
	err := tx.QueryRow(ctx, `update agent_runs set status='failed', error_code=$5, finished_at=clock_timestamp()`+
		executionRunWhere+` and not exists(select 1 from tool_calls where tenant_id=$1 and run_id=$2)
		and not exists(select 1 from issues where tenant_id=$1 and source='created' and create_operation_id=$6)
		returning finished_at`, a.TenantID, *a.RunID, a.ApprovalID, a.BindingHash, code, a.OperationID).Scan(&run.FinishedAt)
	if err != nil {
		return RunResult{}, createIssueError(ctx, "fail execution "+reason, err)
	}
	return RunResult{Run: run}, nil
}

func finishExecution(ctx context.Context, tx pgx.Tx, a Approval, conversation string) (RunResult, error) {
	messageID, err := newCreateID(rand.Reader, "msg_")
	if err != nil {
		return RunResult{}, idGenerationFailure(err)
	}
	answer := "已创建 Issue：" + a.IssueID
	if _, err := appendMessageTx(ctx, tx, AppendMessageParams{
		TenantID: a.TenantID, UserID: a.RequesterUserID, ConversationID: conversation,
		ID: messageID, Role: MessageRoleAssistant, Content: answer,
	}); err != nil {
		return RunResult{}, err
	}
	// 由数据库构造固定 JSON，写入和终态变更都必须恰好影响一行。
	tag, err := tx.Exec(ctx, `insert into tool_calls
		(tenant_id, run_id, id, sequence, tool_name, arguments, output)
		values ($1,$2,'tool_1',1,'create_issue',jsonb_build_object('approval_id',$3::text),jsonb_build_object('issue_id',$4::text))`,
		a.TenantID, *a.RunID, a.ApprovalID, a.IssueID)
	if err != nil {
		return RunResult{}, createIssueError(ctx, "insert execution tool", err)
	}
	if tag.RowsAffected() != 1 {
		return RunResult{}, errors.New("store: execution tool was not inserted")
	}
	tag, err = tx.Exec(ctx, `update agent_runs set status='succeeded', assistant_message_id=$5,
		analysis_summary=$6, finished_at=clock_timestamp()`+executionRunWhere,
		a.TenantID, *a.RunID, a.ApprovalID, a.BindingHash, messageID, issueSuccessSummary)
	if err != nil {
		return RunResult{}, createIssueError(ctx, "finish execution run", err)
	}
	if tag.RowsAffected() != 1 {
		return RunResult{}, errors.New("store: execution run was not finished")
	}
	// 提交前核对实际写入的整组证据，不能用内存里拟写的结果替代。
	result, err := readIssueSnapshot(ctx, tx, a.TenantID, a.RequesterUserID, *a.RunID)
	if err != nil {
		return RunResult{}, err
	}
	if result.Run.Status != RunStatusSucceeded || result.Run.AssistantMessageID != messageID || result.IssueID != a.IssueID {
		return RunResult{}, ErrApprovalResumeState
	}
	return result, nil
}
