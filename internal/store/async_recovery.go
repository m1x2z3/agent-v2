package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrAsyncRecoveryCaseNotFound   = errors.New("store: async recovery case not found")
	ErrAsyncRecoveryInvalid        = errors.New("store: invalid async recovery record")
	ErrAsyncRecoveryNotConfirmable = errors.New("store: async publish is not confirmable")
)

// AsyncRecoveryKind 是恢复扫描使用的固定故障分类，不能写入任意文本。
type AsyncRecoveryKind string

const (
	AsyncRecoveryPublishUnconfirmed          AsyncRecoveryKind = "publish_unconfirmed"
	AsyncRecoveryPublicationConfirmed        AsyncRecoveryKind = "publication_confirmed"
	AsyncRecoveryPublicationConflict         AsyncRecoveryKind = "publication_conflict"
	AsyncRecoveryPublishedStreamMissing      AsyncRecoveryKind = "published_stream_missing"
	AsyncRecoveryWorkerInProgressUnconfirmed AsyncRecoveryKind = "worker_in_progress_unconfirmed"
	AsyncRecoveryWorkerRunningWithoutPending AsyncRecoveryKind = "worker_running_without_pending"
	AsyncRecoveryTerminalPending             AsyncRecoveryKind = "terminal_pending"
	AsyncRecoveryInvalidStreamEntry          AsyncRecoveryKind = "invalid_stream_entry"
	AsyncRecoveryStreamBindingConflict       AsyncRecoveryKind = "stream_binding_conflict"
	AsyncRecoveryOrphanStreamEntry           AsyncRecoveryKind = "orphan_stream_entry"
)

// AsyncRecoveryCaseState 表示恢复记录本身的处置状态，不是 Run 的业务状态。
type AsyncRecoveryCaseState string

const (
	AsyncRecoveryCaseOpen           AsyncRecoveryCaseState = "open"
	AsyncRecoveryCaseAwaitingReview AsyncRecoveryCaseState = "awaiting_review"
	AsyncRecoveryCaseResolved       AsyncRecoveryCaseState = "resolved"
)

// AsyncRecoveryCaseParams 只允许写入固定分类和安全数值摘要。
type AsyncRecoveryCaseParams struct {
	TenantID       string
	RunID          string
	StreamID       string
	Kind           AsyncRecoveryKind
	State          AsyncRecoveryCaseState
	DispatchStatus AsyncDispatchStatus
	PendingIdle    *time.Duration
	DeliveryCount  *int
}

// AsyncRecoveryCase 是恢复记录的安全投影，不包含消息正文或 Redis 诊断。
type AsyncRecoveryCase struct {
	CaseID         string
	DedupeKey      string
	TenantID       string
	RunID          string
	StreamID       string
	Kind           AsyncRecoveryKind
	State          AsyncRecoveryCaseState
	DispatchStatus AsyncDispatchStatus
	PendingIdle    *time.Duration
	DeliveryCount  *int
	ObservedAt     time.Time
	ResolvedAt     *time.Time
}

func (AsyncRecoveryCaseParams) String() string { return "store.AsyncRecoveryCaseParams{redacted}" }
func (AsyncRecoveryCaseParams) GoString() string {
	return "store.AsyncRecoveryCaseParams{redacted}"
}
func (AsyncRecoveryCase) String() string { return "store.AsyncRecoveryCase{redacted}" }
func (AsyncRecoveryCase) GoString() string {
	return "store.AsyncRecoveryCase{redacted}"
}

// AsyncRecoverySnapshot 是核对投递证据所需的数据库权威快照。
// 它不返回用户问题、审批提案正文、模型输出或工具数据。
type AsyncRecoverySnapshot struct {
	TenantID           string
	RunID              string
	ConversationID     string
	UserMessageID      string
	RequestID          string
	CreatedBy          string
	Status             RunStatus
	Mode               RunMode
	Model              string
	ConfigVersionID    string
	ConfigRevision     int64
	ConfigManifestHash string
	ApproverUserID     string
	ExecutionVersion   int
	CreatedAt          time.Time
	Async              *AsyncExecutionSnapshot
}

// AsyncRecoveryRunTarget 是扫描运行中 Run 时使用的最小安全定位信息。
type AsyncRecoveryRunTarget struct {
	TenantID string
	RunID    string
}

func (AsyncRecoveryRunTarget) String() string   { return "store.AsyncRecoveryRunTarget{redacted}" }
func (AsyncRecoveryRunTarget) GoString() string { return "store.AsyncRecoveryRunTarget{redacted}" }

func (AsyncRecoverySnapshot) String() string   { return "store.AsyncRecoverySnapshot{redacted}" }
func (AsyncRecoverySnapshot) GoString() string { return "store.AsyncRecoverySnapshot{redacted}" }

// GetAsyncRecoverySnapshot 读取恢复核对需要的固定字段，不读取用户消息正文。
func (s *Store) GetAsyncRecoverySnapshot(ctx context.Context, tenantID, runID string) (AsyncRecoverySnapshot, error) {
	if !validIdentityID(tenantID) || !validIdentityID(runID) {
		return AsyncRecoverySnapshot{}, invalidInput("async_recovery_target")
	}
	if ctx == nil {
		return AsyncRecoverySnapshot{}, errors.New("store: get async recovery snapshot requires a context")
	}
	if err := ctx.Err(); err != nil {
		return AsyncRecoverySnapshot{}, fmt.Errorf("store: get async recovery snapshot: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return AsyncRecoverySnapshot{}, errors.New("store: get async recovery snapshot failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var out AsyncRecoverySnapshot
	var status string
	var contractVersion *int
	var deadline *time.Time
	var profileHash, inputHash, dispatchStatus, streamID *string
	var attemptedAt, publishedAt *time.Time
	var executionVersion *int
	var configVersionID, configManifestHash *string
	var configRevision *int64
	// 只读取 Run 的定位、状态和异步摘要，恢复流程不需要也不允许读取用户正文。
	err := s.pool.QueryRow(opCtx, `
		select tenant_id, id, conversation_id, user_message_id, request_id, created_by,
		       status, mode, model, config_version_id, config_revision, config_manifest_hash,
		       coalesce(approver_user_id, ''), execution_version,
		       created_at, async_contract_version, async_deadline_at, async_profile_hash,
		       async_input_hash, async_dispatch_status, async_stream_id,
		       async_dispatch_attempted_at, async_published_at
		from agent_runs
		where tenant_id=$1 and id=$2`,
		tenantID, runID,
	).Scan(&out.TenantID, &out.RunID, &out.ConversationID, &out.UserMessageID,
		&out.RequestID, &out.CreatedBy, &status, &out.Mode, &out.Model,
		&configVersionID, &configRevision, &configManifestHash,
		&out.ApproverUserID, &executionVersion, &out.CreatedAt, &contractVersion,
		&deadline, &profileHash, &inputHash, &dispatchStatus, &streamID,
		&attemptedAt, &publishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AsyncRecoverySnapshot{}, ErrRunNotFound
	}
	if err != nil {
		return AsyncRecoverySnapshot{}, storeOpError(opCtx, "get async recovery snapshot")
	}
	if configVersionID == nil || configRevision == nil || configManifestHash == nil {
		return AsyncRecoverySnapshot{}, ErrInvalidAsyncRunData
	}
	out.ConfigVersionID = *configVersionID
	out.ConfigRevision = *configRevision
	out.ConfigManifestHash = *configManifestHash
	if executionVersion != nil {
		out.ExecutionVersion = *executionVersion
	}
	// 复用现有异步快照校验，拒绝半套字段、非法投递状态或损坏的生命周期组合。
	out.Status = RunStatus(status)
	out.Async, err = asyncSnapshotFromColumnsForRead(out.Status, out.CreatedAt, contractVersion,
		deadline, profileHash, inputHash, dispatchStatus, streamID, attemptedAt, publishedAt)
	if err != nil {
		return AsyncRecoverySnapshot{}, err
	}
	if out.Async == nil {
		return AsyncRecoverySnapshot{}, ErrInvalidAsyncRunData
	}
	return out, nil
}

// ListAsyncRecoveryRunning 返回当前仍处于 running 的异步 Run 定位信息。
// 这里只读租户和 Run ID，扫描服务随后用 Pending 集合判断是否存在对应消息。
func (s *Store) ListAsyncRecoveryRunning(ctx context.Context) ([]AsyncRecoveryRunTarget, error) {
	if ctx == nil {
		return nil, errors.New("store: list async recovery running requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: list async recovery running: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return nil, errors.New("store: list async recovery running failed")
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.pool.Query(opCtx, `
		select tenant_id, id
		from agent_runs
		where async_contract_version is not null
		  and status = 'running'
		order by tenant_id, id`)
	if err != nil {
		return nil, storeOpError(opCtx, "list async recovery running")
	}
	defer rows.Close()
	out := make([]AsyncRecoveryRunTarget, 0)
	for rows.Next() {
		var target AsyncRecoveryRunTarget
		if err := rows.Scan(&target.TenantID, &target.RunID); err != nil {
			return nil, storeOpError(opCtx, "list async recovery running")
		}
		out = append(out, target)
	}
	if err := rows.Err(); err != nil {
		return nil, storeOpError(opCtx, "list async recovery running")
	}
	return out, nil
}

// ConfirmAsyncPublishFromEvidence 只把已有尝试的 pending/unknown 单向确认成 published。
// 调用方必须先在 Redis 取得完整 marker 和 Stream entry 证据，本方法不访问 Redis。
func (s *Store) ConfirmAsyncPublishFromEvidence(ctx context.Context, tenantID, runID, streamID string) (bool, error) {
	if !validIdentityID(tenantID) || !validIdentityID(runID) {
		return false, invalidInput("async_recovery_target")
	}
	if err := validateAsyncStreamID(streamID); err != nil {
		return false, ErrAsyncRecoveryNotConfirmable
	}
	if ctx == nil {
		return false, errors.New("store: confirm async publish requires a context")
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("store: confirm async publish: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return false, errors.New("store: confirm async publish failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var status string
	// 条件更新只允许已有尝试的 queued/canceled Run 单向补齐 Redis Stream 事实。
	err := s.pool.QueryRow(opCtx, `
		update agent_runs
		set async_dispatch_status='published',
		    async_stream_id=$3,
		    async_published_at=clock_timestamp()
		where tenant_id=$1 and id=$2
		  and async_contract_version is not null
		  and status in ('queued', 'canceled')
		  and async_dispatch_status in ('pending', 'unknown')
		  and async_dispatch_attempted_at is not null
		  and async_stream_id is null
		  and async_published_at is null
		returning async_dispatch_status`,
		tenantID, runID, streamID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		// 并发调用可能已经完成相同确认；只接受完全相同的已发布事实作为幂等成功。
		current, stateErr := s.GetAsyncPublishState(opCtx, tenantID, runID)
		if stateErr == nil && current.Status == AsyncDispatchStatusPublished && current.StreamID == streamID {
			return false, nil
		}
		return false, ErrAsyncRecoveryNotConfirmable
	}
	if err != nil {
		return false, storeOpError(opCtx, "confirm async publish")
	}
	if status != string(AsyncDispatchStatusPublished) {
		return false, ErrAsyncRecoveryNotConfirmable
	}
	return true, nil
}

// UpsertAsyncRecoveryCase 幂等记录一次固定分类；重复扫描只更新观察摘要，不重复建案。
func (s *Store) UpsertAsyncRecoveryCase(ctx context.Context, params AsyncRecoveryCaseParams) (AsyncRecoveryCase, error) {
	if err := validateAsyncRecoveryCaseParams(params); err != nil {
		return AsyncRecoveryCase{}, err
	}
	if ctx == nil {
		return AsyncRecoveryCase{}, errors.New("store: upsert async recovery case requires a context")
	}
	if err := ctx.Err(); err != nil {
		return AsyncRecoveryCase{}, fmt.Errorf("store: upsert async recovery case: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return AsyncRecoveryCase{}, errors.New("store: upsert async recovery case failed")
	}

	dedupeKey := asyncRecoveryDedupeKey(params)
	caseID, err := newCreateID(rand.Reader, "rec_")
	if err != nil {
		return AsyncRecoveryCase{}, err
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var out AsyncRecoveryCase
	var dispatchStatus *string
	var pendingIdleMS *int64
	var resolvedAt *time.Time
	// 通过唯一 dedupe_key 合并重复扫描，只更新最近观察到的安全摘要。
	err = s.pool.QueryRow(opCtx, `
		insert into async_recovery_cases
			(case_id, dedupe_key, tenant_id, run_id, stream_id, kind, state,
			 dispatch_status, pending_idle_ms, delivery_count, resolved_at)
		values ($1,$2,nullif($3,''),nullif($4,''),nullif($5,''),$6,$7,
		        nullif($8,''),$9,$10,
		        case when $7='resolved' then clock_timestamp() end)
		on conflict (dedupe_key) do update
		set observed_at=clock_timestamp(),
		    dispatch_status=excluded.dispatch_status,
		    pending_idle_ms=excluded.pending_idle_ms,
		    delivery_count=excluded.delivery_count
		returning case_id, dedupe_key, coalesce(tenant_id,''), coalesce(run_id,''),
		          coalesce(stream_id,''), kind, state, dispatch_status,
		          pending_idle_ms, delivery_count, observed_at, resolved_at`,
		caseID, dedupeKey, params.TenantID, params.RunID, params.StreamID,
		string(params.Kind), string(params.State), string(params.DispatchStatus),
		durationMillis(params.PendingIdle), params.DeliveryCount,
	).Scan(&out.CaseID, &out.DedupeKey, &out.TenantID, &out.RunID, &out.StreamID,
		&out.Kind, &out.State, &dispatchStatus, &pendingIdleMS, &out.DeliveryCount,
		&out.ObservedAt, &resolvedAt)
	if err != nil {
		return AsyncRecoveryCase{}, storeOpError(opCtx, "upsert async recovery case")
	}
	if dispatchStatus != nil {
		out.DispatchStatus = AsyncDispatchStatus(*dispatchStatus)
	}
	out.PendingIdle = durationPtrFromMillis(pendingIdleMS)
	out.ResolvedAt = cloneTimePtr(resolvedAt)
	return out, nil
}

// ResolveAsyncRecoveryCase 只关闭已完成安全动作对应的恢复记录，不能重新打开已解决记录。
func (s *Store) ResolveAsyncRecoveryCase(ctx context.Context, caseID string) (bool, error) {
	if !validText(caseID) {
		return false, invalidInput("case_id")
	}
	if ctx == nil {
		return false, errors.New("store: resolve async recovery case requires a context")
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("store: resolve async recovery case: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return false, errors.New("store: resolve async recovery case failed")
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var resolvedAt time.Time
	// 只有已存在且尚未解决的记录能进入 resolved，避免恢复动作被重复伪造。
	err := s.pool.QueryRow(opCtx, `
		update async_recovery_cases
		set state='resolved', resolved_at=clock_timestamp(), observed_at=clock_timestamp()
		where case_id=$1 and state <> 'resolved'
		returning resolved_at`,
		caseID).Scan(&resolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		var state string
		err = s.pool.QueryRow(opCtx, `select state from async_recovery_cases where case_id=$1`, caseID).Scan(&state)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, ErrAsyncRecoveryCaseNotFound
		}
		if err != nil {
			return false, storeOpError(opCtx, "resolve async recovery case")
		}
		return state == string(AsyncRecoveryCaseResolved), nil
	}
	if err != nil {
		return false, storeOpError(opCtx, "resolve async recovery case")
	}
	return !resolvedAt.IsZero(), nil
}

func validateAsyncRecoveryCaseParams(params AsyncRecoveryCaseParams) error {
	if params.TenantID == "" && params.RunID != "" || params.TenantID != "" && params.RunID == "" {
		return ErrAsyncRecoveryInvalid
	}
	if params.TenantID != "" && !validIdentityID(params.TenantID) ||
		params.RunID != "" && !validIdentityID(params.RunID) {
		return ErrAsyncRecoveryInvalid
	}
	if params.StreamID != "" && validateAsyncStreamID(params.StreamID) != nil {
		return ErrAsyncRecoveryInvalid
	}
	switch params.Kind {
	case AsyncRecoveryPublishUnconfirmed, AsyncRecoveryPublicationConfirmed,
		AsyncRecoveryPublicationConflict, AsyncRecoveryPublishedStreamMissing,
		AsyncRecoveryWorkerInProgressUnconfirmed, AsyncRecoveryWorkerRunningWithoutPending,
		AsyncRecoveryTerminalPending, AsyncRecoveryInvalidStreamEntry,
		AsyncRecoveryStreamBindingConflict, AsyncRecoveryOrphanStreamEntry:
	default:
		return ErrAsyncRecoveryInvalid
	}
	switch params.State {
	case AsyncRecoveryCaseOpen, AsyncRecoveryCaseAwaitingReview, AsyncRecoveryCaseResolved:
	default:
		return ErrAsyncRecoveryInvalid
	}
	if params.DispatchStatus != "" && params.DispatchStatus != AsyncDispatchStatusPending &&
		params.DispatchStatus != AsyncDispatchStatusPublished && params.DispatchStatus != AsyncDispatchStatusUnknown {
		return ErrAsyncRecoveryInvalid
	}
	if params.PendingIdle != nil && *params.PendingIdle < 0 ||
		params.DeliveryCount != nil && *params.DeliveryCount < 0 {
		return ErrAsyncRecoveryInvalid
	}
	return nil
}

func asyncRecoveryDedupeKey(params AsyncRecoveryCaseParams) string {
	raw := strings.Join([]string{
		string(params.Kind), params.TenantID, params.RunID, params.StreamID,
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func durationMillis(value *time.Duration) *int64 {
	if value == nil {
		return nil
	}
	millis := value.Milliseconds()
	return &millis
}

func durationPtrFromMillis(value *int64) *time.Duration {
	if value == nil {
		return nil
	}
	out := time.Duration(*value) * time.Millisecond
	return &out
}
