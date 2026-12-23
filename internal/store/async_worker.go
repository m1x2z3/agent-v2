package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrAsyncRunNotClaimable = errors.New("store: async run is not claimable")
	ErrAsyncRunInProgress   = errors.New("store: async run is already running")
)

// AsyncWorkerClaimParams 是 Worker 从 Stream 解码后传入 Store 的固定核对字段。
// 这些字段只作为数据库核对候选，不能替代数据库中的权威值或身份。
type AsyncWorkerClaimParams struct {
	TenantID           string
	RunID              string
	ConversationID     string
	UserMessageID      string
	RequestID          string
	CreatedBy          string
	Mode               RunMode
	Model              string
	ConfigVersionID    string
	ConfigRevision     int64
	ConfigManifestHash string
	ContractVersion    int
	DeadlineAt         time.Time
	ProfileHash        string
	InputHash          string
	ApproverUserID     string
	ExecutionVersion   int
	StreamID           string
}

func (AsyncWorkerClaimParams) String() string   { return "store.AsyncWorkerClaimParams{redacted}" }
func (AsyncWorkerClaimParams) GoString() string { return "store.AsyncWorkerClaimParams{redacted}" }

// AsyncWorkerExecution 是一次成功领取后交给 Worker 的数据库权威快照。
// Question 只存在于本次内存调用链，不进入日志、Redis、错误或格式化输出。
type AsyncWorkerExecution struct {
	TenantID           string
	RunID              string
	ConversationID     string
	UserMessageID      string
	RequestID          string
	CreatedBy          string
	Mode               RunMode
	Model              string
	ConfigVersionID    string
	ConfigRevision     int64
	ConfigManifestHash string
	Question           string
	DeadlineAt         time.Time
	ProfileHash        string
	InputHash          string
	ApproverUserID     string
	ExecutionVersion   int
	StreamID           string
}

func (AsyncWorkerExecution) String() string   { return "store.AsyncWorkerExecution{redacted}" }
func (AsyncWorkerExecution) GoString() string { return "store.AsyncWorkerExecution{redacted}" }

// AsyncWorkerClaimResult 区分领取成功、已完成、正在执行和过期收尾。
// Worker 只有 Claimed=true 才能调用 Agent；其他状态由后续消费编排决定 ACK 规则。
type AsyncWorkerClaimResult struct {
	Execution      *AsyncWorkerExecution
	Status         RunStatus
	Claimed        bool
	AlreadyHandled bool
	Expired        bool
}

func (AsyncWorkerClaimResult) String() string   { return "store.AsyncWorkerClaimResult{redacted}" }
func (AsyncWorkerClaimResult) GoString() string { return "store.AsyncWorkerClaimResult{redacted}" }

// ClaimAsyncRun 核对 Stream 与数据库权威快照，并原子地把 published queued Run 领取为 running。
//
// 关键顺序：锁团队和数据库身份 -> 锁 Run/会话/用户消息 -> 核对绑定、原文摘要和期限 ->
// 过期任务写入固定失败终态，否则 queued -> running；只有提交成功才返回可执行正文。
func (s *Store) ClaimAsyncRun(ctx context.Context, params AsyncWorkerClaimParams) (result AsyncWorkerClaimResult, retErr error) {
	if err := validateAsyncWorkerClaimParams(params); err != nil {
		return result, err
	}
	if ctx == nil {
		return result, errors.New("store: claim async run requires a context")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return result, storeOpError(ctx, "claim async run")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, storeOpError(opCtx, "begin claim async run")
	}
	defer func() {
		if rollbackErr := rollbackTeamMemberTx(tx, "claim async run"); rollbackErr != nil {
			result = AsyncWorkerClaimResult{}
			retErr = errors.Join(retErr, rollbackErr)
		}
	}()

	// 先锁团队，再读取数据库中的创建者；Stream 的 created_by 只用于后续逐项核对。
	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return result, err
	}
	var databaseCreatedBy string
	err = tx.QueryRow(opCtx, `
		select created_by from agent_runs
		where tenant_id=$1 and id=$2 for share`, params.TenantID, params.RunID).Scan(&databaseCreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, ErrRunNotFound
	}
	if err != nil {
		return result, storeOpError(opCtx, "read async run owner")
	}
	if !validIdentityID(databaseCreatedBy) {
		return result, ErrInvalidAsyncRunData
	}

	// 锁住数据库绑定的账号和成员关系，确保领取前的身份状态不会在核对后立刻变化。
	actors, err := lockApprovalActors(opCtx, tx, params.TenantID, databaseCreatedBy)
	if err != nil {
		return result, err
	}
	if !actors[databaseCreatedBy].enabled || !actors[databaseCreatedBy].member {
		return result, ErrTeamMemberTenantAccessDenied
	}

	var status string
	var databaseMode RunMode
	var databaseModel, databaseConfigVersionID, databaseConfigManifestHash *string
	var databaseConversationID, databaseMessageID, databaseRequestID string
	var databaseConfigRevision *int64
	var databaseApprover string
	var databaseDeadline time.Time
	var databaseProfileHash, databaseInputHash, databaseDispatchStatus, databaseStreamID *string
	var databaseContractVersion, databaseExecutionVersion *int
	var databaseCreatedAt time.Time
	err = tx.QueryRow(opCtx, `
		select r.created_by, r.conversation_id, r.user_message_id, r.request_id,
		       r.status, r.mode, r.model, r.config_version_id, r.config_revision, r.config_manifest_hash,
		       coalesce(r.approver_user_id, ''), coalesce(r.execution_version, 0),
		       r.created_at, r.async_contract_version, r.async_deadline_at,
		       r.async_profile_hash, r.async_input_hash, r.async_dispatch_status,
		       r.async_stream_id
		from agent_runs r
		where r.tenant_id=$1 and r.id=$2
		for update`, params.TenantID, params.RunID).Scan(
		&databaseCreatedBy, &databaseConversationID, &databaseMessageID, &databaseRequestID,
		&status, &databaseMode, &databaseModel, &databaseConfigVersionID, &databaseConfigRevision,
		&databaseConfigManifestHash, &databaseApprover, &databaseExecutionVersion,
		&databaseCreatedAt, &databaseContractVersion, &databaseDeadline,
		&databaseProfileHash, &databaseInputHash, &databaseDispatchStatus, &databaseStreamID,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrRunNotFound
		}
		return result, storeOpError(opCtx, "lock async run")
	}
	if databaseModel == nil || databaseConfigVersionID == nil || databaseConfigRevision == nil ||
		databaseConfigManifestHash == nil {
		return result, ErrInvalidAsyncRunData
	}

	result.Status = RunStatus(status)
	alreadyHandled := false
	switch result.Status {
	case RunStatusSucceeded, RunStatusFailed, RunStatusCanceled, RunStatusNeedInput,
		RunStatusWaitingApproval, RunStatusPendingVerification:
		alreadyHandled = true
	case RunStatusRunning:
		return result, ErrAsyncRunInProgress
	case RunStatusQueued:
		// 继续核对并尝试领取。
	default:
		return result, ErrInvalidAsyncRunData
	}

	if databaseDispatchStatus == nil || *databaseDispatchStatus != string(AsyncDispatchStatusPublished) ||
		databaseStreamID == nil || *databaseStreamID != params.StreamID {
		return result, ErrAsyncRunNotClaimable
	}
	if err := validateAsyncWorkerBinding(params, databaseCreatedBy, databaseConversationID, databaseMessageID,
		databaseRequestID, status, databaseMode, *databaseModel, databaseApprover, databaseExecutionVersion,
		*databaseConfigVersionID, *databaseConfigRevision, *databaseConfigManifestHash,
		databaseCreatedAt, databaseContractVersion, databaseDeadline, databaseProfileHash, databaseInputHash,
		databaseDispatchStatus, databaseStreamID); err != nil {
		return result, err
	}

	// 会话和用户消息必须与 Run 同租户、同创建者、同 ID，并在同一事务内加锁后读取原文。
	var messageRole MessageRole
	var question string
	err = tx.QueryRow(opCtx, `
		select c.created_by, m.role, m.content
		from conversations c
		join messages m on m.tenant_id=c.tenant_id and m.conversation_id=c.id
		where c.tenant_id=$1 and c.id=$2 and c.created_by=$3 and m.id=$4
		for update of c, m`,
		params.TenantID, databaseConversationID, databaseCreatedBy, databaseMessageID).
		Scan(&databaseCreatedBy, &messageRole, &question)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, ErrInvalidAsyncRunData
	}
	if err != nil {
		return result, storeOpError(opCtx, "lock async run message")
	}
	if messageRole != MessageRoleUser ||
		asyncInputHashForStored(params.TenantID, databaseCreatedBy, databaseConversationID,
			databaseMode, databaseApprover, question) != params.InputHash {
		return result, ErrInvalidAsyncRunData
	}
	if alreadyHandled {
		// 终态重放也必须完成 Stream、绑定和原消息核对，确认后才交给上层补 ACK。
		result.AlreadyHandled = true
		return commitAsyncWorkerClaimResult(opCtx, tx, result)
	}

	var dbNow time.Time
	if err := tx.QueryRow(opCtx, `select clock_timestamp()`).Scan(&dbNow); err != nil {
		return result, storeOpError(opCtx, "read async run clock")
	}
	if !dbNow.Before(databaseDeadline) {
		return expireAsyncWorkerRun(opCtx, tx, params, result)
	}

	// 条件更新与 Run 行锁共同保证并发领取只有一个调用者能从 queued 进入 running。
	if _, err := tx.Exec(opCtx, `
		update agent_runs
		set status='running'
		where tenant_id=$1 and id=$2 and status='queued'`, params.TenantID, params.RunID); err != nil {
		return result, storeOpError(opCtx, "claim async run")
	}
	result.Claimed = true
	result.Status = RunStatusRunning
	result.Execution = &AsyncWorkerExecution{
		TenantID: params.TenantID, RunID: params.RunID, ConversationID: databaseConversationID,
		UserMessageID: databaseMessageID, RequestID: databaseRequestID, CreatedBy: databaseCreatedBy,
		Mode: databaseMode, Model: *databaseModel, Question: question, DeadlineAt: databaseDeadline.UTC(),
		ConfigVersionID: *databaseConfigVersionID, ConfigRevision: *databaseConfigRevision,
		ConfigManifestHash: *databaseConfigManifestHash,
		ProfileHash:        *databaseProfileHash, InputHash: *databaseInputHash, ApproverUserID: databaseApprover,
		ExecutionVersion: *databaseExecutionVersion, StreamID: *databaseStreamID,
	}
	return commitAsyncWorkerClaimResult(opCtx, tx, result)
}

func commitAsyncWorkerClaimResult(ctx context.Context, tx pgx.Tx, result AsyncWorkerClaimResult) (AsyncWorkerClaimResult, error) {
	if err := ctx.Err(); err != nil {
		return AsyncWorkerClaimResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AsyncWorkerClaimResult{}, storeOpError(ctx, "commit claim async run")
	}
	return result, nil
}

func expireAsyncWorkerRun(ctx context.Context, tx pgx.Tx, params AsyncWorkerClaimParams, result AsyncWorkerClaimResult) (AsyncWorkerClaimResult, error) {
	// 只有数据库时钟确认已过期时才写入固定失败码，避免应用机时钟提前判死任务。
	tag, err := tx.Exec(ctx, `
		update agent_runs
		set status='failed', error_code='ASYNC_RUN_EXPIRED', error_stage='worker',
		    error_op='claim', finished_at=clock_timestamp()
		where tenant_id=$1 and id=$2 and status='queued'
		  and async_dispatch_status='published'
		  and clock_timestamp() >= async_deadline_at`,
		params.TenantID, params.RunID)
	if err != nil {
		return AsyncWorkerClaimResult{}, storeOpError(ctx, "expire async run")
	}
	if tag.RowsAffected() != 1 {
		return AsyncWorkerClaimResult{}, ErrAsyncRunNotClaimable
	}
	result.Status = RunStatusFailed
	result.Expired = true
	return commitAsyncWorkerClaimResult(ctx, tx, result)
}

func validateAsyncWorkerClaimParams(params AsyncWorkerClaimParams) error {
	for name, value := range map[string]string{
		"tenant_id": params.TenantID, "run_id": params.RunID, "conversation_id": params.ConversationID,
		"user_message_id": params.UserMessageID, "request_id": params.RequestID, "created_by": params.CreatedBy,
		"model": params.Model, "stream_id": params.StreamID,
	} {
		if !validIdentityID(value) {
			return invalidInput(name)
		}
	}
	if params.Mode != RunModeAuto && params.Mode != RunModeDocuments && params.Mode != RunModeCreateIssue {
		return invalidInput("mode")
	}
	if !validConfigVersionID(params.ConfigVersionID) || params.ConfigRevision <= 0 ||
		!validConfigVersionHash(params.ConfigManifestHash) {
		return invalidInput("config_snapshot")
	}
	if params.ContractVersion != asyncContractVersion {
		return invalidInput("async_contract_version")
	}
	if params.DeadlineAt.IsZero() || !validAsyncHash(params.ProfileHash) || !validAsyncHash(params.InputHash) {
		return ErrInvalidAsyncRunData
	}
	if params.Mode == RunModeCreateIssue {
		if !validIdentityID(params.ApproverUserID) || params.ExecutionVersion != 1 {
			return invalidInput("approver_user_id")
		}
	} else if params.ApproverUserID != "" || params.ExecutionVersion != 0 {
		return invalidInput("execution_version")
	}
	if err := validateAsyncStreamID(params.StreamID); err != nil {
		return invalidInput("stream_id")
	}
	return nil
}

func validateAsyncWorkerBinding(params AsyncWorkerClaimParams, createdBy, conversationID, messageID,
	requestID, status string, mode RunMode, model, approver string, executionVersion *int,
	configVersionID string, configRevision int64, configManifestHash string,
	createdAt time.Time, contractVersion *int, deadline time.Time, profileHash, inputHash, dispatchStatus,
	streamID *string) error {
	if createdBy != params.CreatedBy || conversationID != params.ConversationID || messageID != params.UserMessageID ||
		requestID != params.RequestID || mode != params.Mode ||
		model != params.Model || configVersionID != params.ConfigVersionID ||
		configRevision != params.ConfigRevision || configManifestHash != params.ConfigManifestHash ||
		approver != params.ApproverUserID || executionVersion == nil ||
		*executionVersion != params.ExecutionVersion || contractVersion == nil ||
		*contractVersion != params.ContractVersion || !deadline.Equal(params.DeadlineAt) ||
		profileHash == nil || *profileHash != params.ProfileHash || inputHash == nil ||
		*inputHash != params.InputHash || dispatchStatus == nil ||
		*dispatchStatus != string(AsyncDispatchStatusPublished) || streamID == nil ||
		*streamID != params.StreamID || !deadline.After(createdAt) {
		return ErrInvalidAsyncRunData
	}
	return nil
}
