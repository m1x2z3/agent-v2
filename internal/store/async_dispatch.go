package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrAsyncRunNotPublishable 表示 Run 不满足当前阶段的异步投递前置条件。
var ErrAsyncRunNotPublishable = errors.New("store: async run is not publishable")

// AsyncPublishEnvelope 是从数据库读取的固定投递快照，不包含原始用户消息正文。
type AsyncPublishEnvelope struct {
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
	AttemptedAt        *time.Time
}

func (AsyncPublishEnvelope) String() string   { return "store.AsyncPublishEnvelope{redacted}" }
func (AsyncPublishEnvelope) GoString() string { return "store.AsyncPublishEnvelope{redacted}" }

// AsyncPublishState 是数据库中异步投递事实的安全投影。
type AsyncPublishState struct {
	Status      AsyncDispatchStatus
	StreamID    string
	AttemptedAt *time.Time
	PublishedAt *time.Time
}

func (AsyncPublishState) String() string   { return "store.AsyncPublishState{redacted}" }
func (AsyncPublishState) GoString() string { return "store.AsyncPublishState{redacted}" }

const asyncPublishEnvelopeSQL = `
	select r.tenant_id, r.id, r.conversation_id, r.user_message_id, r.request_id,
	       r.created_by, r.mode, r.model, r.config_version_id, r.config_revision,
	       r.config_manifest_hash, r.async_contract_version,
	       r.async_deadline_at, r.async_profile_hash, r.async_input_hash,
	       coalesce(r.approver_user_id, ''), coalesce(r.execution_version, 0),
	       r.created_at, r.async_dispatch_attempted_at, r.async_dispatch_status,
	       m.role, m.content
	from agent_runs r
	join conversations c
	  on c.tenant_id = r.tenant_id
	 and c.id = r.conversation_id
	 and c.created_by = r.created_by
	join messages m
	  on m.tenant_id = r.tenant_id
	 and m.conversation_id = r.conversation_id
	 and m.id = r.user_message_id
	where r.tenant_id = $1
	  and r.id = $2
	  and r.status = 'queued'
	  and r.async_contract_version is not null
`

// LoadAsyncPublishEnvelope 读取并核对 queued Run 的异步快照和原始用户消息绑定。
//
// 这里只返回摘要、固定绑定和审批关联，不返回 Question；消息内容只在数据库内
// 重新计算 InputHash，用来确认投递不会引用被替换的原始输入。
func (s *Store) LoadAsyncPublishEnvelope(ctx context.Context, tenantID, runID string) (AsyncPublishEnvelope, error) {
	if err := ctx.Err(); err != nil {
		return AsyncPublishEnvelope{}, fmt.Errorf("store: load async publish envelope: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return AsyncPublishEnvelope{}, errors.New("store: load async publish envelope failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var envelope AsyncPublishEnvelope
	var status string
	var messageRole, messageContent string
	var createdAt time.Time
	var attemptedAt *time.Time
	var configVersionID, configManifestHash *string
	var configRevision *int64
	err := s.pool.QueryRow(opCtx, asyncPublishEnvelopeSQL, tenantID, runID).Scan(
		&envelope.TenantID, &envelope.RunID, &envelope.ConversationID, &envelope.UserMessageID,
		&envelope.RequestID, &envelope.CreatedBy, &envelope.Mode, &envelope.Model,
		&configVersionID, &configRevision, &configManifestHash,
		&envelope.ContractVersion, &envelope.DeadlineAt, &envelope.ProfileHash,
		&envelope.InputHash, &envelope.ApproverUserID, &envelope.ExecutionVersion,
		&createdAt, &attemptedAt, &status, &messageRole, &messageContent,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AsyncPublishEnvelope{}, ErrAsyncRunNotPublishable
	}
	if err != nil {
		return AsyncPublishEnvelope{}, storeOpError(opCtx, "load async publish envelope")
	}
	if configVersionID == nil || configRevision == nil || configManifestHash == nil {
		return AsyncPublishEnvelope{}, ErrInvalidAsyncRunData
	}
	envelope.ConfigVersionID = *configVersionID
	envelope.ConfigRevision = *configRevision
	envelope.ConfigManifestHash = *configManifestHash
	envelope.AttemptedAt = cloneTimePtr(attemptedAt)

	// 只有 pending 且尚未抢占的 Run 可以进入一次新的 Redis 写尝试。
	if status != string(AsyncDispatchStatusPending) || attemptedAt != nil ||
		MessageRole(messageRole) != MessageRoleUser {
		return AsyncPublishEnvelope{}, ErrAsyncRunNotPublishable
	}
	if err := validateAsyncPublishEnvelope(envelope, createdAt, messageContent); err != nil {
		return AsyncPublishEnvelope{}, err
	}
	return envelope, nil
}

// ClaimAsyncPublishAttempt 用数据库时钟原子抢占一次发布尝试。
//
// 受影响行数为 1 表示当前调用者取得唯一尝试资格；返回 false 表示已有调用者
// 先完成抢占或 Run 已经离开可尝试状态，调用方必须重新读取事实后决定是否访问 Redis。
func (s *Store) ClaimAsyncPublishAttempt(ctx context.Context, tenantID, runID string) (time.Time, bool, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, false, fmt.Errorf("store: claim async publish attempt: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return time.Time{}, false, errors.New("store: claim async publish attempt failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var attemptedAt time.Time
	err := s.pool.QueryRow(opCtx, `
		update agent_runs
		set async_dispatch_attempted_at = clock_timestamp()
		where tenant_id = $1
		  and id = $2
		  and status = 'queued'
		  and async_contract_version is not null
		  and async_dispatch_status = 'pending'
		  and async_dispatch_attempted_at is null
		returning async_dispatch_attempted_at`,
		tenantID, runID).Scan(&attemptedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, storeOpError(opCtx, "claim async publish attempt")
	}
	return attemptedAt.UTC(), true, nil
}

// GetAsyncPublishState 读取已持久化的投递事实，供并发调用者在抢占失败后重新分类。
func (s *Store) GetAsyncPublishState(ctx context.Context, tenantID, runID string) (AsyncPublishState, error) {
	if err := ctx.Err(); err != nil {
		return AsyncPublishState{}, fmt.Errorf("store: get async publish state: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return AsyncPublishState{}, errors.New("store: get async publish state failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var state AsyncPublishState
	var status string
	err := s.pool.QueryRow(opCtx, `
		select async_dispatch_status, coalesce(async_stream_id, ''),
		       async_dispatch_attempted_at, async_published_at
		from agent_runs
		where tenant_id = $1 and id = $2 and status = 'queued'
		  and async_contract_version is not null`,
		tenantID, runID).Scan(&status, &state.StreamID, &state.AttemptedAt, &state.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AsyncPublishState{}, ErrAsyncRunNotPublishable
	}
	if err != nil {
		return AsyncPublishState{}, storeOpError(opCtx, "get async publish state")
	}
	state.Status = AsyncDispatchStatus(status)
	state.AttemptedAt = cloneTimePtr(state.AttemptedAt)
	state.PublishedAt = cloneTimePtr(state.PublishedAt)
	if !validAsyncPublishState(state) {
		return AsyncPublishState{}, ErrInvalidAsyncRunData
	}
	return state, nil
}

// MarkAsyncRunPublished 只把已有尝试事实标记为 published，不改变 Run 的业务状态。
func (s *Store) MarkAsyncRunPublished(ctx context.Context, tenantID, runID, streamID string) (bool, error) {
	if err := validateAsyncStreamID(streamID); err != nil {
		return false, err
	}
	return s.markAsyncDispatchFact(ctx, tenantID, runID, "published", streamID)
}

// MarkAsyncRunUnknown 记录已发起但无法确认结果的投递事实，禁止自动清除尝试时间。
func (s *Store) MarkAsyncRunUnknown(ctx context.Context, tenantID, runID string) (bool, error) {
	return s.markAsyncDispatchFact(ctx, tenantID, runID, "unknown", "")
}

func (s *Store) markAsyncDispatchFact(ctx context.Context, tenantID, runID, status, streamID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("store: mark async publish fact: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return false, errors.New("store: mark async publish fact failed")
	}
	if status != "published" && status != "unknown" {
		return false, ErrInvalidAsyncRunData
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var marker string
	err := s.pool.QueryRow(opCtx, `
		update agent_runs
		set async_dispatch_status = $3,
		    async_stream_id = nullif($4, ''),
		    async_published_at = case when $3 = 'published' then clock_timestamp() end
		where tenant_id = $1
		  and id = $2
		  and status = 'queued'
		  and async_contract_version is not null
		  and async_dispatch_status = 'pending'
		  and async_dispatch_attempted_at is not null
		  and async_stream_id is null
		  and async_published_at is null
		returning async_dispatch_status`,
		tenantID, runID, status, streamID).Scan(&marker)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storeOpError(opCtx, "mark async publish fact")
	}
	return marker == status, nil
}

func validateAsyncPublishEnvelope(envelope AsyncPublishEnvelope, createdAt time.Time, messageContent string) error {
	if envelope.ContractVersion != asyncContractVersion ||
		envelope.Mode != RunModeAuto && envelope.Mode != RunModeDocuments && envelope.Mode != RunModeCreateIssue ||
		!validConfigVersionID(envelope.ConfigVersionID) || envelope.ConfigRevision <= 0 ||
		!validConfigVersionHash(envelope.ConfigManifestHash) ||
		!envelope.DeadlineAt.After(createdAt) || !validAsyncHash(envelope.ProfileHash) ||
		!validAsyncHash(envelope.InputHash) ||
		asyncInputHashForStored(envelope.TenantID, envelope.CreatedBy, envelope.ConversationID,
			envelope.Mode, envelope.ApproverUserID, messageContent) != envelope.InputHash {
		return ErrInvalidAsyncRunData
	}
	if envelope.Mode == RunModeCreateIssue {
		if !validIdentityID(envelope.ApproverUserID) || envelope.ExecutionVersion != 1 {
			return ErrInvalidAsyncRunData
		}
	} else if envelope.ApproverUserID != "" || envelope.ExecutionVersion != 0 {
		return ErrInvalidAsyncRunData
	}
	return nil
}

func validAsyncPublishState(state AsyncPublishState) bool {
	switch state.Status {
	case AsyncDispatchStatusPending:
		return state.StreamID == "" && state.PublishedAt == nil
	case AsyncDispatchStatusPublished:
		return validateAsyncStreamID(state.StreamID) == nil &&
			state.AttemptedAt != nil && state.PublishedAt != nil &&
			!state.PublishedAt.Before(*state.AttemptedAt)
	case AsyncDispatchStatusUnknown:
		return state.StreamID == "" && state.PublishedAt == nil && state.AttemptedAt != nil
	default:
		return false
	}
}

func validateAsyncStreamID(streamID string) error {
	if !asyncStreamIDPattern.MatchString(streamID) {
		return invalidInput("stream_id")
	}
	return nil
}

func cloneTimePtr(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := value.UTC()
	return &cloned
}
