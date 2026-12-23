package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	asyncContractVersion   = 1
	asyncInputHashDomain   = "async-run-input-v1"
	asyncProfileHashLength = sha256.Size * 2
)

var (
	// ErrAsyncCredentialExpired 表示可信身份期限已在数据库时钟下失效。
	ErrAsyncCredentialExpired = errors.New("store: async credential expired")
	// ErrInvalidAsyncRunData 表示已有异步 Run 的绑定摘要与原始输入不一致。
	ErrInvalidAsyncRunData = errors.New("store: invalid async run data")
)

// AsyncDispatchStatus 是异步任务的投递事实状态。
//
// pending 表示数据库已受理但尚未确认 Redis 投递；它不代表已发布或 Worker 已领取。
type AsyncDispatchStatus string

const (
	AsyncDispatchStatusPending   AsyncDispatchStatus = "pending"
	AsyncDispatchStatusPublished AsyncDispatchStatus = "published"
	AsyncDispatchStatusUnknown   AsyncDispatchStatus = "unknown"
)

var asyncStreamIDPattern = regexp.MustCompile(`^[0-9]+-[0-9]+$`)

// AsyncExecutionParams 是可信服务端为异步 Run 提供的执行期限和配置指纹。
//
// CredentialExpiresAt 只用于计算任务绝对上限，不会被保存成登录凭证或身份快照。
type AsyncExecutionParams struct {
	ContractVersion     int
	ProfileHash         string
	TaskBudget          time.Duration
	CredentialExpiresAt time.Time
}

func (AsyncExecutionParams) String() string   { return "store.AsyncExecutionParams{redacted}" }
func (AsyncExecutionParams) GoString() string { return "store.AsyncExecutionParams{redacted}" }

// AsyncExecutionSnapshot 是 Run 内部保存的异步执行快照。
//
// InputHash 只用于校验原用户消息未被替换；它不替代原文，也不进入 HTTP 响应。
type AsyncExecutionSnapshot struct {
	ContractVersion int
	DeadlineAt      time.Time
	ProfileHash     string
	InputHash       string
	DispatchStatus  AsyncDispatchStatus
	StreamID        string
	AttemptedAt     *time.Time
	PublishedAt     *time.Time
}

func (AsyncExecutionSnapshot) String() string {
	return "store.AsyncExecutionSnapshot{redacted}"
}

func (AsyncExecutionSnapshot) GoString() string {
	return "store.AsyncExecutionSnapshot{redacted}"
}

// StartAsyncRunParams 是创建异步 Run 的可信入参，不接受调用方指定的状态或投递事实。
type StartAsyncRunParams struct {
	TenantID       string
	UserID         string
	ConversationID string
	RunID          string
	UserMessageID  string
	RequestID      string
	IdempotencyKey string
	Model          string
	Question       string
	Mode           RunMode
	ApproverUserID string
	Execution      AsyncExecutionParams
}

func (StartAsyncRunParams) String() string   { return "store.StartAsyncRunParams{redacted}" }
func (StartAsyncRunParams) GoString() string { return "store.StartAsyncRunParams{redacted}" }

// startRunParams 只复制异步入口允许复用的公共字段，明确排除 ParentDeadline。
func (params StartAsyncRunParams) startRunParams() StartRunParams {
	return StartRunParams{
		TenantID: params.TenantID, UserID: params.UserID,
		ConversationID: params.ConversationID, RunID: params.RunID,
		UserMessageID: params.UserMessageID, RequestID: params.RequestID,
		IdempotencyKey: params.IdempotencyKey, Model: params.Model,
		Question: params.Question, Mode: params.Mode,
		ApproverUserID: params.ApproverUserID,
	}
}

// StartAsyncRun 在一个事务里创建「用户消息 + queued Run」。
//
// 关键顺序：校验 -> 团队/账号/成员锁 -> 锁会话 -> 查幂等键 ->
// 锁后计算期限 -> 追加消息与异步快照 -> 提交。只有明确提交成功才返回 created=true。
func (s *Store) StartAsyncRun(ctx context.Context, params StartAsyncRunParams) (out Run, created bool, retErr error) {
	startParams, err := normalizeRunStartParams(params.startRunParams())
	if err != nil {
		return Run{}, false, err
	}
	if err := validateAsyncExecutionParams(params.Execution); err != nil {
		return Run{}, false, err
	}
	inputHash, err := asyncInputHash(startParams)
	if err != nil {
		return Run{}, false, err
	}
	if ctx == nil {
		return Run{}, false, errors.New("store: start async run requires a context")
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return Run{}, false, errors.New("store: start async run failed")
	}
	if err := ctx.Err(); err != nil {
		return Run{}, false, fmt.Errorf("store: start async run: %w", err)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Run{}, false, storeOpError(opCtx, "begin start async run")
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, "start async run"); err != nil {
			out, created, retErr = Run{}, false, errors.Join(retErr, err)
		}
	}()

	// 1. 先锁团队、申请人和候选审批人；重放时只锁申请人，避免探测后来变化的候选资格。
	actors, err := lockRunApplicants(opCtx, tx, startParams, false)
	if err != nil {
		return Run{}, false, err
	}

	// 2. 锁住本人会话后再查幂等键，保证同会话同键的消息与 Run 串行创建。
	var lockedID string
	err = tx.QueryRow(opCtx, `
		select id from conversations
		where tenant_id = $1 and id = $2 and created_by = $3
		for update`,
		startParams.TenantID, startParams.ConversationID, startParams.UserID,
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, false, ErrConversationNotFound
	}
	if err != nil {
		return Run{}, false, storeOpError(opCtx, "start async run")
	}

	// 3. 已命中幂等键时只读原记录；同步 Run 或绑定不一致都不能被异步入口重放。
	existing, existingQuestion, found, err := findRunByKey(opCtx, tx, startParams.TenantID, startParams.UserID, startParams.IdempotencyKey)
	if err != nil {
		return Run{}, false, storeOpError(opCtx, "start async run")
	}
	if found {
		if !sameRunRequest(existing, startParams, existingQuestion) ||
			(existing.Status != RunStatusQueued && existing.Status != RunStatusRunning) {
			return Run{}, false, ErrIdempotencyConflict
		}
		existing.Async, err = loadAsyncSnapshot(opCtx, tx, startParams.TenantID, existing.ID)
		if err != nil {
			return Run{}, false, err
		}
		if existing.Async == nil {
			return Run{}, false, ErrIdempotencyConflict
		}
		if existing.Async.InputHash != inputHash {
			return Run{}, false, ErrInvalidAsyncRunData
		}
		if err := ensureAsyncCredentialActive(opCtx, tx, params.Execution.CredentialExpiresAt); err != nil {
			return Run{}, false, err
		}
		return existing, false, nil
	}

	configSnapshot, err := loadRunConfigSnapshotTx(opCtx, tx)
	if err != nil {
		return Run{}, false, err
	}

	// 4. 新建 create_issue 需要在锁后确认指定审批人仍是有效的审批角色。
	if startParams.Mode == RunModeCreateIssue {
		if err := actors[startParams.ApproverUserID].requireApprover(); err != nil {
			if errors.Is(err, ErrInvalidIdentityData) {
				return Run{}, false, err
			}
			return Run{}, false, ErrApprovalApproverUnavailable
		}
	}

	// 5. 用一次数据库时钟同时校验凭证并计算绝对任务期限，避免使用应用机时间或请求超时。
	var dbNow time.Time
	if err := tx.QueryRow(opCtx, `select clock_timestamp()`).Scan(&dbNow); err != nil {
		return Run{}, false, storeOpError(opCtx, "start async run")
	}
	deadline, err := asyncDeadline(dbNow, params.Execution)
	if err != nil {
		return Run{}, false, err
	}

	// 6. 消息和 queued Run 在同一事务中写入；任一步失败都会整体回滚。
	message, err := appendMessageTx(opCtx, tx, AppendMessageParams{
		TenantID: startParams.TenantID, UserID: startParams.UserID,
		ConversationID: startParams.ConversationID, ID: startParams.UserMessageID,
		Role: MessageRoleUser, Content: startParams.Question,
	})
	if err != nil {
		return Run{}, false, err
	}
	run := Run{
		ID: startParams.RunID, ConversationID: startParams.ConversationID,
		UserMessageID: message.ID, RequestID: startParams.RequestID,
		Status: RunStatusQueued, Model: configSnapshot.Model, Config: &configSnapshot, Mode: startParams.Mode,
		ApproverUserID: startParams.ApproverUserID, CreatedAt: message.CreatedAt,
		Async: &AsyncExecutionSnapshot{
			ContractVersion: params.Execution.ContractVersion,
			DeadlineAt:      deadline, ProfileHash: params.Execution.ProfileHash,
			InputHash: inputHash, DispatchStatus: AsyncDispatchStatusPending,
		},
	}
	var draftDeadline any
	var executionVersion any
	if startParams.Mode == RunModeCreateIssue {
		draftDeadline, executionVersion = deadline, 1
		run.DraftDeadlineAt, run.ExecutionVersion = &deadline, 1
	}
	err = tx.QueryRow(opCtx, `
		insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, created_at,
			 status, model, mode, created_by, config_version_id, config_revision, config_manifest_hash,
			 approver_user_id, draft_deadline_at, execution_version,
			 async_contract_version, async_deadline_at, async_profile_hash, async_input_hash, async_dispatch_status)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
		returning created_at`,
		startParams.TenantID, startParams.RunID, startParams.ConversationID, startParams.UserMessageID,
		startParams.RequestID, startParams.IdempotencyKey, dbNow, string(RunStatusQueued),
		configSnapshot.Model, startParams.Mode, startParams.UserID,
		configSnapshot.VersionID, configSnapshot.Revision, configSnapshot.ManifestHash,
		nullableString(startParams.ApproverUserID), draftDeadline, executionVersion, params.Execution.ContractVersion, deadline,
		params.Execution.ProfileHash, inputHash, string(AsyncDispatchStatusPending),
	).Scan(&run.CreatedAt)
	if err != nil {
		if isIdempotencyConflict(err) {
			if rollbackErr := rollbackTeamMemberTx(tx, "async run conflict"); rollbackErr != nil {
				return Run{}, false, errors.Join(createIssueError(opCtx, "start async run conflict", err), rollbackErr)
			}
			return s.replayAsyncAfterConflict(opCtx, startParams, params.Execution, inputHash)
		}
		return Run{}, false, storeOpError(opCtx, "start async run")
	}

	// 7. 提交前取消不发 COMMIT；COMMIT 结果未知时返回零值并保留未知分类。
	if err := opCtx.Err(); err != nil {
		return Run{}, false, err
	}
	if err := tx.Commit(opCtx); err != nil {
		failure := createIssueError(opCtx, "commit async run", err)
		if knownCommitRollback(err) {
			return Run{}, false, failure
		}
		return Run{}, false, errors.Join(ErrRunCommitUnknown, failure)
	}
	return run, true, nil
}

func (s *Store) replayAsyncAfterConflict(ctx context.Context, params StartRunParams, execution AsyncExecutionParams, inputHash string) (Run, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Run{}, false, storeOpError(ctx, "begin replay async run")
	}
	defer func() { _ = rollbackTeamMemberTx(tx, "replay async run") }()

	// 冲突事务已经回滚；重查仍按同一团队、账号、成员、会话顺序锁定，
	// 防止在释放写事务后读到未完成的归属或权限变化。
	if _, err := lockRunApplicants(ctx, tx, params, true); err != nil {
		return Run{}, false, err
	}
	var conversationID string
	if err := tx.QueryRow(ctx, `
		select id from conversations
		where tenant_id=$1 and id=$2 and created_by=$3 for share`,
		params.TenantID, params.ConversationID, params.UserID,
	).Scan(&conversationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Run{}, false, ErrConversationNotFound
		}
		return Run{}, false, storeOpError(ctx, "replay async run")
	}

	// 复用同一幂等查询，确保冲突方只返回已经提交的原 Run，不追加消息或刷新期限。
	existing, existingQuestion, found, err := findRunByKey(ctx, tx, params.TenantID, params.UserID, params.IdempotencyKey)
	if err != nil {
		return Run{}, false, storeOpError(ctx, "replay async run")
	}
	if !found || !sameRunRequest(existing, params, existingQuestion) ||
		(existing.Status != RunStatusQueued && existing.Status != RunStatusRunning) {
		return Run{}, false, ErrIdempotencyConflict
	}
	existing.Async, err = loadAsyncSnapshot(ctx, tx, params.TenantID, existing.ID)
	if err != nil {
		return Run{}, false, err
	}
	if existing.Async == nil {
		return Run{}, false, ErrIdempotencyConflict
	}
	if existing.Async.InputHash != inputHash {
		return Run{}, false, ErrInvalidAsyncRunData
	}
	// 重放也必须确认当前凭证仍在数据库时钟下有效，但不重新计算原任务期限。
	if err := ensureAsyncCredentialActive(ctx, tx, execution.CredentialExpiresAt); err != nil {
		return Run{}, false, err
	}
	return existing, false, nil
}

func loadAsyncSnapshot(ctx context.Context, q rowQuerier, tenantID, runID string) (*AsyncExecutionSnapshot, error) {
	var contractVersion *int
	var deadlineAt *time.Time
	var profileHash, inputHash, dispatchStatus, streamID *string
	var attemptedAt, publishedAt *time.Time
	var status string
	var createdAt time.Time
	// 读回五个异步字段并和状态、创建时间一起核对，避免把损坏快照交给上层。
	err := q.QueryRow(ctx, `
		select async_contract_version, async_deadline_at, async_profile_hash,
		       async_input_hash, async_dispatch_status, async_stream_id,
		       async_dispatch_attempted_at, async_published_at, status, created_at
		from agent_runs
		where tenant_id=$1 and id=$2`,
		tenantID, runID,
	).Scan(&contractVersion, &deadlineAt, &profileHash,
		&inputHash, &dispatchStatus, &streamID, &attemptedAt, &publishedAt, &status, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, storeOpError(ctx, "read async run")
	}
	return asyncSnapshotFromColumnsForRead(RunStatus(status), createdAt, contractVersion, deadlineAt,
		profileHash, inputHash, dispatchStatus, streamID, attemptedAt, publishedAt)
}

func ensureAsyncCredentialActive(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, expiresAt time.Time) error {
	var now time.Time
	if err := q.QueryRow(ctx, `select clock_timestamp()`).Scan(&now); err != nil {
		return storeOpError(ctx, "check async credential")
	}
	if !expiresAt.After(now) {
		return ErrAsyncCredentialExpired
	}
	return nil
}

func asyncDeadline(dbNow time.Time, params AsyncExecutionParams) (time.Time, error) {
	if !params.CredentialExpiresAt.After(dbNow) {
		return time.Time{}, ErrAsyncCredentialExpired
	}
	deadline := dbNow.Add(params.TaskBudget)
	if params.CredentialExpiresAt.Before(deadline) {
		deadline = params.CredentialExpiresAt
	}
	deadline = deadline.UTC().Truncate(time.Microsecond)
	if !deadline.After(dbNow) {
		return time.Time{}, ErrAsyncCredentialExpired
	}
	return deadline, nil
}

// validateAsyncExecutionParams 校验不依赖数据库时钟的异步参数。
//
// 截止时间要等锁定目标并读取数据库时钟后再计算，因此这里不提前判断
// CredentialExpiresAt 是否已过期，避免用应用机时钟替代数据库事实。
func validateAsyncExecutionParams(params AsyncExecutionParams) error {
	if params.ContractVersion != asyncContractVersion {
		return invalidInput("async_contract_version")
	}
	if !validAsyncHash(params.ProfileHash) {
		return invalidInput("async_profile_hash")
	}
	if params.TaskBudget <= 0 {
		return invalidInput("async_task_budget")
	}
	if params.CredentialExpiresAt.IsZero() {
		return invalidInput("credential_expires_at")
	}
	return nil
}

// validAsyncHash 只接受小写十六进制 SHA-256，避免大小写和长度差异破坏快照比较。
func validAsyncHash(value string) bool {
	if len(value) != asyncProfileHashLength {
		return false
	}
	if strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// asyncInputHash 计算异步 Run 的输入绑定摘要。
//
// 先复用公共 Run 字段规范化，再按固定域、字段顺序和 8 字节大端长度编码；
// 这样不同租户、会话、模式、审批人或问题不会因简单拼接产生歧义。
func asyncInputHash(params StartRunParams) (string, error) {
	params, err := normalizeRunStartParams(params)
	if err != nil {
		return "", err
	}
	return asyncInputHashForStored(params.TenantID, params.UserID, params.ConversationID,
		params.Mode, params.ApproverUserID, params.Question), nil
}

// asyncInputHashForStored 按数据库中已经落库的原值重算摘要，不再次裁剪问题或模式。
func asyncInputHashForStored(tenantID, userID, conversationID string, mode RunMode, approverUserID, question string) string {
	// 规范化后的字段按固定顺序进入摘要，避免调用方以不同空白或模式写法
	// 生成不同快照，也避免简单字符串拼接造成字段边界歧义。
	hasher := sha256.New()
	writeAsyncHashField(hasher, asyncInputHashDomain)
	writeAsyncHashField(hasher, tenantID)
	writeAsyncHashField(hasher, userID)
	writeAsyncHashField(hasher, conversationID)
	writeAsyncHashField(hasher, string(mode))
	writeAsyncHashField(hasher, approverUserID)
	writeAsyncHashField(hasher, question)
	return hex.EncodeToString(hasher.Sum(nil))
}

// asyncSnapshotFromColumns 校验异步受理/重放使用的快照，要求 Run 仍处于 queued。
func asyncSnapshotFromColumns(status RunStatus, createdAt time.Time, contractVersion *int,
	deadlineAt *time.Time, profileHash, inputHash, dispatchStatus *string, extras ...any) (*AsyncExecutionSnapshot, error) {
	return asyncSnapshotFromColumnsWithLifecycle(status, createdAt, contractVersion, deadlineAt,
		profileHash, inputHash, dispatchStatus, false, extras...)
}

// asyncSnapshotFromColumnsForRead 校验查询使用的异步快照，允许其随 Run 进入后续生命周期状态。
//
// 受理和发布路径仍调用严格入口；查询路径单独放行 running、审批等待和终态，
// 防止把已领取或已完成的合法任务误判为数据损坏。
func asyncSnapshotFromColumnsForRead(status RunStatus, createdAt time.Time, contractVersion *int,
	deadlineAt *time.Time, profileHash, inputHash, dispatchStatus *string, extras ...any) (*AsyncExecutionSnapshot, error) {
	return asyncSnapshotFromColumnsWithLifecycle(status, createdAt, contractVersion, deadlineAt,
		profileHash, inputHash, dispatchStatus, true, extras...)
}

func asyncSnapshotFromColumnsWithLifecycle(status RunStatus, createdAt time.Time, contractVersion *int,
	deadlineAt *time.Time, profileHash, inputHash, dispatchStatus *string, allowLifecycle bool,
	extras ...any) (*AsyncExecutionSnapshot, error) {
	if allowLifecycle {
		switch status {
		case RunStatusQueued, RunStatusRunning, RunStatusSucceeded, RunStatusFailed,
			RunStatusCanceled, RunStatusWaitingApproval, RunStatusPendingVerification, RunStatusNeedInput:
		default:
			return nil, ErrInvalidAsyncRunData
		}
	}
	var streamID *string
	var attemptedAt, publishedAt *time.Time
	if len(extras) != 0 {
		var ok bool
		streamID, ok = extras[0].(*string)
		if !ok || len(extras) != 3 {
			return nil, ErrInvalidAsyncRunData
		}
		attemptedAt, ok = extras[1].(*time.Time)
		if !ok {
			return nil, ErrInvalidAsyncRunData
		}
		publishedAt, ok = extras[2].(*time.Time)
		if !ok {
			return nil, ErrInvalidAsyncRunData
		}
	}
	// 先统计五个字段是否整套出现；全空只对同步 Run 合法，queued 不能缺少快照。
	present := 0
	if contractVersion != nil {
		present++
	}
	if deadlineAt != nil {
		present++
	}
	if profileHash != nil {
		present++
	}
	if inputHash != nil {
		present++
	}
	if dispatchStatus != nil {
		present++
	}
	if present == 0 {
		if status == RunStatusQueued {
			return nil, ErrInvalidAsyncRunData
		}
		return nil, nil
	}
	// 再校验版本、期限、摘要格式和投递事实，阻止损坏或半更新的快照进入执行/查询链路。
	if present != 5 || (!allowLifecycle && status != RunStatusQueued) || contractVersion == nil ||
		*contractVersion != asyncContractVersion || deadlineAt == nil || !deadlineAt.After(createdAt) ||
		profileHash == nil || !validAsyncHash(*profileHash) ||
		inputHash == nil || !validAsyncHash(*inputHash) ||
		dispatchStatus == nil {
		return nil, ErrInvalidAsyncRunData
	}
	state := AsyncPublishState{
		Status: AsyncDispatchStatus(*dispatchStatus), StreamID: stringValue(streamID),
		AttemptedAt: attemptedAt, PublishedAt: publishedAt,
	}
	if !validAsyncPublishState(state) {
		return nil, ErrInvalidAsyncRunData
	}
	// 返回只读快照副本，并统一期限时区；调用方不能据此修改数据库事实。
	return &AsyncExecutionSnapshot{
		ContractVersion: *contractVersion,
		DeadlineAt:      deadlineAt.UTC(),
		ProfileHash:     *profileHash,
		InputHash:       *inputHash,
		DispatchStatus:  AsyncDispatchStatus(*dispatchStatus),
		StreamID:        state.StreamID,
		AttemptedAt:     cloneTimePtr(attemptedAt),
		PublishedAt:     cloneTimePtr(publishedAt),
	}, nil
}

// writeAsyncHashField 使用长度前缀写入原始 UTF-8 字节，不修剪、不截断。
func writeAsyncHashField(hasher interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = hasher.Write(length[:])
	_, _ = hasher.Write([]byte(value))
}
