package store

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrIssueDraftExpired 表示 create_issue 草拟已越过父请求期限。
	ErrIssueDraftExpired = errors.New("store: issue draft expired")
	// ErrIssueRunNotWaiting 表示 Run 已不再是本次草拟可挂单的状态。
	ErrIssueRunNotWaiting = errors.New("store: issue run is not running")
)

// IssueDraftNeedInputParams 结束一次信息不足的草拟；不改写审批或答案。
type IssueDraftNeedInputParams struct {
	TenantID   string
	UserID     string
	RunID      string
	TokenUsage *TokenUsage
}

// FinishIssueDraftNeedInput 条件收尾 running create_issue Run 为 need_input。
func (s *Store) FinishIssueDraftNeedInput(ctx context.Context, params IssueDraftNeedInputParams) (retErr error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil {
		return ErrInvalidInput
	}
	if !validIdentityID(params.TenantID) || !validIdentityID(params.UserID) || !validText(params.RunID) {
		return ErrInvalidInput
	}
	if params.TokenUsage != nil {
		if err := validateStoredUsage(*params.TokenUsage); err != nil {
			return err
		}
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return createIssueError(opCtx, "begin issue draft close", err)
	}
	defer cleanupDraft(tx, &retErr)
	// 团队锁与 Run 锁顺序和挂单路径一致；随后才判断期限。
	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return err
	}
	actors, err := lockApprovalActors(opCtx, tx, params.TenantID, params.UserID)
	if err != nil {
		return err
	}
	if err := actors[params.UserID].requireRequester(); err != nil {
		return err
	}
	var mode, status string
	var deadline *time.Time
	if err := tx.QueryRow(opCtx, `select mode, status, draft_deadline_at from agent_runs
		where tenant_id=$1 and id=$2 and created_by=$3 for update`, params.TenantID, params.RunID, params.UserID).
		Scan(&mode, &status, &deadline); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunNotFound
		}
		return createIssueError(opCtx, "lock issue draft run", err)
	}
	if mode != string(RunModeCreateIssue) || status != string(RunStatusRunning) || deadline == nil {
		return ErrIssueRunNotWaiting
	}
	var now time.Time
	if err := tx.QueryRow(opCtx, `select clock_timestamp()`).Scan(&now); err != nil {
		return createIssueError(opCtx, "read issue draft clock", err)
	}
	if !now.Before(*deadline) {
		return ErrIssueDraftExpired
	}
	prompt, completion, total := optionalUsage(params.TokenUsage)
	res, err := tx.Exec(opCtx, `update agent_runs
		set status='need_input', finished_at=clock_timestamp(),
		    prompt_tokens=$4, completion_tokens=$5, total_tokens=$6
		where tenant_id=$1 and id=$2 and created_by=$3 and mode='create_issue' and status='running'
		  and clock_timestamp() < draft_deadline_at`+emptyDraftResult+noDraftApproval, params.TenantID, params.RunID, params.UserID, prompt, completion, total)
	if err != nil {
		return createIssueError(opCtx, "finish issue draft", err)
	}
	if res.RowsAffected() != 1 {
		return ErrIssueRunNotWaiting
	}
	return draftCommitError(commitApproval(opCtx, tx))
}

// 失败或信息不足不得覆盖已挂单、已计量或已有结果的申请。
const emptyDraftResult = ` and execution_version=1 and assistant_message_id is null and finished_at is null
	and analysis_summary is null and error_code is null and prompt_tokens is null
	and completion_tokens is null and total_tokens is null
	and not exists(select 1 from tool_calls t where t.tenant_id=$1 and t.run_id=$2)`
const noDraftApproval = ` and not exists(select 1 from approvals a where a.run_id is not null
	and array[a.tenant_id,a.run_id]=array[$1::text,$2::text])`

func cleanupDraft(tx pgx.Tx, retErr *error) {
	if err := rollbackTeamMemberTx(tx, "issue draft"); err != nil {
		*retErr = errors.Join(*retErr, errApprovalRollback, err)
	}
}

func draftCommitError(err error) error {
	if errors.Is(err, ErrApprovalCommitUnknown) {
		return errors.Join(ErrRunCommitUnknown, err)
	}
	return err
}

// PauseIssueRunParams 是挂起 create_issue Run 的完整可信输入。
type PauseIssueRunParams struct {
	TenantID       string
	UserID         string
	RunID          string
	ApproverUserID string
	Title          string
	Description    string
	Kind           IssueKind
	TokenUsage     *TokenUsage
}

func (PauseIssueRunParams) String() string   { return "store.PauseIssueRunParams{redacted}" }
func (PauseIssueRunParams) GoString() string { return "store.PauseIssueRunParams{redacted}" }

// PauseIssueRun 在同一事务内生成提案、插入 Workflow 审批单并把 Run 改为 waiting_approval。
func (s *Store) PauseIssueRun(ctx context.Context, params PauseIssueRunParams, random io.Reader) (Approval, error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil || random == nil {
		return Approval{}, ErrInvalidInput
	}
	if !validIdentityID(params.TenantID) || !validIdentityID(params.UserID) ||
		!validTeamMemberID(params.ApproverUserID) || !validText(params.RunID) ||
		validateApprovalFields(params.Title, params.Description, params.Kind) != nil {
		return Approval{}, ErrInvalidInput
	}
	if params.UserID == params.ApproverUserID {
		return Approval{}, ErrApprovalSelfApproval
	}
	if params.TokenUsage != nil {
		if err := validateStoredUsage(*params.TokenUsage); err != nil {
			return Approval{}, err
		}
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var approval Approval
	err := s.approvalWrite(opCtx, params.TenantID, func(tx pgx.Tx) error {
		actors, err := lockApprovalActors(opCtx, tx, params.TenantID, params.UserID, params.ApproverUserID)
		if err != nil {
			return err
		}
		if err := actors[params.UserID].requireRequester(); err != nil {
			return err
		}
		if err := actors[params.ApproverUserID].requireApprover(); err != nil {
			if errors.Is(err, ErrInvalidIdentityData) {
				return err
			}
			return ErrApprovalApproverUnavailable
		}
		var mode, status, runApprover string
		var deadline *time.Time
		if err := tx.QueryRow(opCtx, `select mode, status, coalesce(approver_user_id,''), draft_deadline_at
			from agent_runs where tenant_id=$1 and id=$2 and created_by=$3 for update`,
			params.TenantID, params.RunID, params.UserID).Scan(&mode, &status, &runApprover, &deadline); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrRunNotFound
			}
			return createIssueError(opCtx, "lock pause run", err)
		}
		if mode != string(RunModeCreateIssue) || status != string(RunStatusRunning) ||
			runApprover != params.ApproverUserID || deadline == nil {
			return ErrIssueRunNotWaiting
		}
		// 锁后用新快照检查结果和关联。已有证据是完整性错误，不是资源不存在。
		var now time.Time
		var empty bool
		if err := tx.QueryRow(opCtx, `select clock_timestamp(), exists(
			select 1 from agent_runs where tenant_id=$1 and id=$2`+emptyDraftResult+noDraftApproval+`)`,
			params.TenantID, params.RunID).Scan(&now, &empty); err != nil {
			return createIssueError(opCtx, "check pause run", err)
		}
		if !empty {
			return ErrInvalidApprovalData
		}
		if !now.Before(*deadline) {
			return ErrIssueDraftExpired
		}
		proposal, err := NewCreateIssueRequest(params.TenantID, params.UserID,
			params.Title, params.Description, params.Kind, random)
		if err != nil {
			return err
		}
		occupied, err := issueTargetOccupied(opCtx, tx, params.TenantID, proposal.IssueID, proposal.OperationID)
		if err != nil {
			return err
		}
		if occupied {
			return ErrApprovalTargetOccupied
		}
		approvalID, err := newCreateID(random, "apr_")
		if err != nil {
			return ErrApprovalIDGeneration
		}
		createdAt := now.UTC().Truncate(time.Microsecond)
		a := Approval{
			ApprovalID: approvalID, TenantID: params.TenantID,
			RequesterUserID: params.UserID, ApproverUserID: params.ApproverUserID,
			RunID: &params.RunID, OperationID: proposal.OperationID,
			ToolName: "create_issue", ToolVersion: 1, TargetKind: "local_issue", RequireAbsent: true,
			IssueID: proposal.IssueID, Title: proposal.Title, Description: proposal.Description,
			Kind: proposal.Kind, InitialStatus: IssueStatusOpen, Status: ApprovalStatusPending,
			ExecutionVersion: 1, CreatedAt: createdAt, ExpiresAt: createdAt.Add(24 * time.Hour),
		}
		a.BindingHash, err = ApprovalBindingHash(a.BindingInput())
		if err != nil {
			return err
		}
		inserted, err := tx.Exec(opCtx, `insert into approvals
			(approval_id, tenant_id, requester_user_id, approver_user_id, idempotency_key, run_id,
			 operation_id, tool_name, tool_version, target_kind, require_absent, issue_id,
			 title, description, kind, initial_status, assignee, binding_hash, status, created_at, expires_at)
			values ($1,$2,$3,$4,null,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
			a.ApprovalID, a.TenantID, a.RequesterUserID, a.ApproverUserID, params.RunID,
			a.OperationID, a.ToolName, a.ToolVersion, a.TargetKind, a.RequireAbsent, a.IssueID,
			a.Title, a.Description, a.Kind, a.InitialStatus, a.Assignee, a.BindingHash, a.Status,
			a.CreatedAt, a.ExpiresAt)
		if err != nil {
			return createIssueError(opCtx, "insert workflow approval", err)
		}
		if inserted.RowsAffected() != 1 {
			return ErrInvalidApprovalData
		}
		prompt, completion, total := optionalUsage(params.TokenUsage)
		res, err := tx.Exec(opCtx, `update agent_runs
			set status='waiting_approval', prompt_tokens=$4, completion_tokens=$5, total_tokens=$6
			where tenant_id=$1 and id=$2 and created_by=$3 and mode='create_issue' and status='running'
			  and clock_timestamp() < draft_deadline_at`+emptyDraftResult+`
			  and exists(select 1 from approvals a where a.run_id is not null
			    and array[a.tenant_id,a.run_id]=array[$1::text,$2::text]
			    and a.approval_id=$7 and a.status='pending' and a.binding_hash=$8)`,
			params.TenantID, params.RunID, params.UserID, prompt, completion, total, a.ApprovalID, a.BindingHash)
		if err != nil {
			return createIssueError(opCtx, "pause issue run", err)
		}
		if res.RowsAffected() != 1 {
			return ErrIssueRunNotWaiting
		}
		approval = a
		return nil
	})
	if err != nil {
		return Approval{}, draftCommitError(err)
	}
	return approval, nil
}

func optionalUsage(usage *TokenUsage) (any, any, any) {
	if usage == nil {
		return nil, nil, nil
	}
	return usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
}

func validateStoredUsage(usage TokenUsage) error {
	if usage.PromptTokens < 0 || usage.CompletionTokens < 0 || usage.TotalTokens < 0 ||
		usage.PromptTokens+usage.CompletionTokens != usage.TotalTokens {
		return invalidInput("token_usage")
	}
	return nil
}

// FailIssueDraftParams 是草拟失败的专用收尾入参。
type FailIssueDraftParams struct {
	TenantID   string
	UserID     string
	RunID      string
	ErrorCode  string
	ErrorStage string
	ErrorOp    string
}

// FailIssueDraft 条件收尾 running create_issue Run 为 failed，不调用普通 FailRun。
func (s *Store) FailIssueDraft(ctx context.Context, params FailIssueDraftParams) (retErr error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil {
		return ErrInvalidInput
	}
	validated, err := validateFailRun(FailRunParams{
		TenantID: params.TenantID, UserID: params.UserID, RunID: params.RunID, Status: RunStatusFailed,
		ErrorCode: params.ErrorCode, ErrorStage: params.ErrorStage, ErrorOp: params.ErrorOp,
	})
	// 草拟阶段还没有审批，不能冒用获批后核对未提交的结论。
	if err != nil || validated.RunID != params.RunID || validated.ErrorCode != params.ErrorCode ||
		params.ErrorCode == issueWriteNotCommitted ||
		validated.ErrorStage != params.ErrorStage || validated.ErrorOp != params.ErrorOp {
		return ErrInvalidInput
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return createIssueError(opCtx, "begin issue draft failure", err)
	}
	defer cleanupDraft(tx, &retErr)
	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return err
	}
	var mode, status string
	var deadline *time.Time
	if err := tx.QueryRow(opCtx, `select mode, status, draft_deadline_at from agent_runs
		where tenant_id=$1 and id=$2 and created_by=$3 for update`, params.TenantID, params.RunID, params.UserID).
		Scan(&mode, &status, &deadline); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunNotFound
		}
		return createIssueError(opCtx, "lock issue draft failure run", err)
	}
	if mode != string(RunModeCreateIssue) || status != string(RunStatusRunning) || deadline == nil {
		return ErrIssueRunNotWaiting
	}
	var now time.Time
	if err := tx.QueryRow(opCtx, `select clock_timestamp()`).Scan(&now); err != nil {
		return createIssueError(opCtx, "read issue draft failure clock", err)
	}
	if !now.Before(*deadline) {
		return ErrIssueDraftExpired
	}
	var stage, op any
	if params.ErrorStage != "" {
		stage = params.ErrorStage
	}
	if params.ErrorOp != "" {
		op = params.ErrorOp
	}
	res, err := tx.Exec(opCtx, `update agent_runs
		set status='failed', error_code=$4, error_stage=$5, error_op=$6, finished_at=clock_timestamp()
		where tenant_id=$1 and id=$2 and created_by=$3 and mode='create_issue' and status='running'
		  and clock_timestamp() < draft_deadline_at`+emptyDraftResult+noDraftApproval, params.TenantID, params.RunID, params.UserID,
		params.ErrorCode, stage, op)
	if err != nil {
		return createIssueError(opCtx, "fail issue draft", err)
	}
	if res.RowsAffected() != 1 {
		return ErrIssueRunNotWaiting
	}
	return draftCommitError(commitApproval(opCtx, tx))
}
