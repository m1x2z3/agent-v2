package recovery

import (
	"context"
	"errors"
	"time"

	"agent-v2/internal/queue"
	"agent-v2/internal/store"
)

var (
	ErrRecoveryService       = errors.New("recovery: service is not ready")
	ErrRecoveryPublishTarget = errors.New("recovery: async run is not publishable")
	ErrRecoveryEvidence      = errors.New("recovery: publication evidence is not confirmable")
)

// Store 是发布事实核对所需的最小数据库边界。
type Store interface {
	GetAsyncRecoverySnapshot(context.Context, string, string) (store.AsyncRecoverySnapshot, error)
	ListAsyncRecoveryRunning(context.Context) ([]store.AsyncRecoveryRunTarget, error)
	ConfirmAsyncPublishFromEvidence(context.Context, string, string, string) (bool, error)
	UpsertAsyncRecoveryCase(context.Context, store.AsyncRecoveryCaseParams) (store.AsyncRecoveryCase, error)
	ResolveAsyncRecoveryCase(context.Context, string) (bool, error)
}

// Publisher 是受控的一次性发布入口；恢复服务不复制 Publisher 的 Redis 写逻辑。
type Publisher interface {
	PublishAsyncRun(context.Context, queue.PublishAsyncRunParams) (queue.PublishAsyncRunResult, error)
}

// Service 只编排发布事实核对和未尝试 Run 的一次性投递，不执行 Worker 或业务副作用。
type Service struct {
	store        Store
	redis        queue.RecoveryRedis
	publisher    Publisher
	stream       string
	pendingLimit int
}

// NewService 创建恢复服务；本构造函数不访问数据库、Redis 或模型。
func NewService(st Store, redisClient queue.RecoveryRedis, publisher Publisher, stream string, pendingLimit int) (*Service, error) {
	if st == nil || redisClient == nil || stream == "" || pendingLimit <= 0 {
		return nil, ErrRecoveryService
	}
	return &Service{
		store:        st,
		redis:        redisClient,
		publisher:    publisher,
		stream:       stream,
		pendingLimit: pendingLimit,
	}, nil
}

// PublishReconcileResult 是一次发布事实核对的安全结果，不包含消息正文或 Redis 诊断。
type PublishReconcileResult struct {
	TenantID  string
	RunID     string
	Kind      store.AsyncRecoveryKind
	StreamID  string
	Confirmed bool
}

// PendingScanResult 是一次 Pending 扫描的安全汇总，不包含消息正文或 Redis 原始回复。
type PendingScanResult struct {
	Scanned              int
	RecentPending        int
	Recorded             int
	WorkerWithoutPending int
}

// TerminalAckResult 是一次终态 Pending ACK 的安全结果。
type TerminalAckResult struct {
	TenantID string
	RunID    string
	StreamID string
	Acked    bool
}

func (TerminalAckResult) String() string   { return "recovery.TerminalAckResult{redacted}" }
func (TerminalAckResult) GoString() string { return "recovery.TerminalAckResult{redacted}" }

func (PendingScanResult) String() string   { return "recovery.PendingScanResult{redacted}" }
func (PendingScanResult) GoString() string { return "recovery.PendingScanResult{redacted}" }

func (PublishReconcileResult) String() string {
	return "recovery.PublishReconcileResult{redacted}"
}
func (PublishReconcileResult) GoString() string {
	return "recovery.PublishReconcileResult{redacted}"
}

// ReconcilePublish 核对 marker、Stream entry 和 PostgreSQL 快照，只在完整正向证据下补写 published。
func (s *Service) ReconcilePublish(ctx context.Context, tenantID, runID string) (PublishReconcileResult, error) {
	if s == nil || s.store == nil || s.redis == nil || s.stream == "" || ctx == nil {
		return PublishReconcileResult{}, ErrRecoveryService
	}
	// 先读取 PostgreSQL 权威快照，决定当前只允许核对发布事实还是拒绝恢复动作。
	snapshot, err := s.store.GetAsyncRecoverySnapshot(ctx, tenantID, runID)
	if err != nil {
		return PublishReconcileResult{}, errors.Join(ErrRecoveryEvidence, err)
	}
	if snapshot.Async == nil {
		return PublishReconcileResult{}, ErrRecoveryPublishTarget
	}
	result := PublishReconcileResult{TenantID: tenantID, RunID: runID}
	// 未确认状态只能寻找正向证据；已发布状态只做证据完整性核对，不降级数据库事实。
	switch snapshot.Async.DispatchStatus {
	case store.AsyncDispatchStatusPending, store.AsyncDispatchStatusUnknown:
		if snapshot.Async.AttemptedAt == nil {
			return PublishReconcileResult{}, ErrRecoveryPublishTarget
		}
		result.Kind = store.AsyncRecoveryPublishUnconfirmed
		return s.reconcileUnconfirmed(ctx, snapshot, result)
	case store.AsyncDispatchStatusPublished:
		result.Kind = store.AsyncRecoveryPublishedStreamMissing
		return s.reconcilePublished(ctx, snapshot, result)
	default:
		return PublishReconcileResult{}, ErrRecoveryEvidence
	}
}

func (s *Service) reconcileUnconfirmed(ctx context.Context, snapshot store.AsyncRecoverySnapshot, result PublishReconcileResult) (PublishReconcileResult, error) {
	marker, found, err := s.redis.GetPublicationMarker(ctx, snapshot.TenantID, snapshot.RunID)
	if err != nil {
		return result, s.recordCase(ctx, snapshot, result.Kind, "", nil)
	}
	if !found {
		return result, s.recordCase(ctx, snapshot, result.Kind, "", nil)
	}
	result.StreamID = marker
	message, found, err := s.redis.ReadStreamEntry(ctx, s.stream, marker)
	if err != nil || !found {
		return s.recordPublicationConflict(ctx, snapshot, result, err)
	}
	entry, err := queue.DecodeConsumerEntry(message)
	if err != nil || !samePublication(snapshot, entry, marker) {
		return s.recordPublicationConflict(ctx, snapshot, result, err)
	}

	// 只有完整 marker、entry 和数据库绑定同时匹配，才允许单向补写 published。
	_, err = s.store.ConfirmAsyncPublishFromEvidence(ctx, snapshot.TenantID, snapshot.RunID, marker)
	if err != nil {
		return result, errors.Join(ErrRecoveryEvidence, err)
	}
	result.Kind = store.AsyncRecoveryPublicationConfirmed
	result.Confirmed = true
	if _, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
		TenantID: snapshot.TenantID, RunID: snapshot.RunID, StreamID: marker,
		Kind: result.Kind, State: store.AsyncRecoveryCaseResolved,
		DispatchStatus: snapshot.Async.DispatchStatus,
	}); err != nil {
		return result, errors.Join(ErrRecoveryEvidence, err)
	}
	return result, nil
}

func (s *Service) reconcilePublished(ctx context.Context, snapshot store.AsyncRecoverySnapshot, result PublishReconcileResult) (PublishReconcileResult, error) {
	if snapshot.Async.StreamID == "" {
		return result, s.recordCase(ctx, snapshot, store.AsyncRecoveryPublishedStreamMissing, "", nil)
	}
	// marker 必须继续指向数据库记录的 Stream ID，防止旧 Run 被错误关联到其他发布记录。
	marker, found, err := s.redis.GetPublicationMarker(ctx, snapshot.TenantID, snapshot.RunID)
	if err != nil || !found || marker != snapshot.Async.StreamID {
		return result, s.recordCase(ctx, snapshot, store.AsyncRecoveryPublishedStreamMissing, snapshot.Async.StreamID, err)
	}
	message, found, err := s.redis.ReadStreamEntry(ctx, s.stream, snapshot.Async.StreamID)
	if err != nil || !found {
		return result, s.recordCase(ctx, snapshot, store.AsyncRecoveryPublishedStreamMissing, snapshot.Async.StreamID, err)
	}
	entry, err := queue.DecodeConsumerEntry(message)
	if err != nil || !samePublication(snapshot, entry, snapshot.Async.StreamID) {
		return result, s.recordCase(ctx, snapshot, store.AsyncRecoveryPublicationConflict, snapshot.Async.StreamID, err)
	}
	result.Kind = store.AsyncRecoveryPublicationConfirmed
	result.StreamID = snapshot.Async.StreamID
	result.Confirmed = true
	if _, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
		TenantID: snapshot.TenantID, RunID: snapshot.RunID, StreamID: result.StreamID,
		Kind: result.Kind, State: store.AsyncRecoveryCaseResolved,
		DispatchStatus: snapshot.Async.DispatchStatus,
	}); err != nil {
		return result, errors.Join(ErrRecoveryEvidence, err)
	}
	return result, nil
}

// PublishUnattempted 只允许 queued + pending + 未写入 attempted_at 的 Run 调用既有 Publisher 一次。
func (s *Service) PublishUnattempted(ctx context.Context, tenantID, runID string) (queue.PublishAsyncRunResult, error) {
	if s == nil || s.store == nil || s.publisher == nil || ctx == nil {
		return queue.PublishAsyncRunResult{}, ErrRecoveryService
	}
	// 先重新读取数据库事实，确保显式维护动作没有绕过 queued/pending/未尝试边界。
	snapshot, err := s.store.GetAsyncRecoverySnapshot(ctx, tenantID, runID)
	if err != nil {
		return queue.PublishAsyncRunResult{}, errors.Join(ErrRecoveryPublishTarget, err)
	}
	if snapshot.Status != store.RunStatusQueued || snapshot.Async == nil ||
		snapshot.Async.DispatchStatus != store.AsyncDispatchStatusPending ||
		snapshot.Async.AttemptedAt != nil {
		return queue.PublishAsyncRunResult{}, ErrRecoveryPublishTarget
	}
	// 复用既有 Publisher，避免恢复入口自行复制抢占、Lua 去重和未知结果处理。
	result, err := s.publisher.PublishAsyncRun(ctx, queue.PublishAsyncRunParams{
		TenantID: tenantID,
		RunID:    runID,
	})
	if err == nil {
		return result, nil
	}
	if errors.Is(err, queue.ErrAsyncPublishUnknown) {
		_, caseErr := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
			TenantID: tenantID, RunID: runID, Kind: store.AsyncRecoveryPublishUnconfirmed,
			State: store.AsyncRecoveryCaseOpen, DispatchStatus: store.AsyncDispatchStatusUnknown,
		})
		if caseErr != nil {
			return queue.PublishAsyncRunResult{}, errors.Join(err, caseErr)
		}
	}
	return queue.PublishAsyncRunResult{}, err
}

// ScanPending 只扫描 Pending 元数据和固定 Stream entry，记录故障分类，不改变 Redis 或 Run 事实。
func (s *Service) ScanPending(ctx context.Context, group string, idleThreshold time.Duration) (PendingScanResult, error) {
	if s == nil || s.store == nil || s.redis == nil || s.stream == "" ||
		group == "" || idleThreshold <= 0 || ctx == nil {
		return PendingScanResult{}, ErrRecoveryService
	}
	pending, err := s.redis.ListPendingMessages(ctx, s.stream, group, s.pendingLimit)
	if err != nil {
		return PendingScanResult{}, errors.Join(ErrRecoveryEvidence, err)
	}
	result := PendingScanResult{Scanned: len(pending)}
	pendingRuns := make(map[string]struct{}, len(pending))
	for _, item := range pending {
		// 先按 Pending ID 读取固定 entry；读不到或解码失败都只记故障，不把消息交给 Worker。
		message, found, readErr := s.redis.ReadStreamEntry(ctx, s.stream, item.StreamID)
		if readErr != nil || !found {
			if err := s.upsertPendingCase(ctx, "", "", item, store.AsyncRecoveryInvalidStreamEntry); err != nil {
				return result, err
			}
			result.Recorded++
			continue
		}
		entry, decodeErr := queue.DecodeConsumerEntry(message)
		if decodeErr != nil {
			if err := s.upsertPendingCase(ctx, "", "", item, store.AsyncRecoveryInvalidStreamEntry); err != nil {
				return result, err
			}
			result.Recorded++
			continue
		}
		runKey := recoveryRunKey(entry.TenantID, entry.RunID)
		pendingRuns[runKey] = struct{}{}
		snapshot, snapshotErr := s.store.GetAsyncRecoverySnapshot(ctx, entry.TenantID, entry.RunID)
		if errors.Is(snapshotErr, store.ErrRunNotFound) {
			if err := s.upsertPendingCase(ctx, entry.TenantID, entry.RunID, item, store.AsyncRecoveryOrphanStreamEntry); err != nil {
				return result, err
			}
			result.Recorded++
			continue
		}
		if snapshotErr != nil {
			return result, errors.Join(ErrRecoveryEvidence, snapshotErr)
		}
		if !samePublication(snapshot, entry, item.StreamID) {
			if err := s.upsertPendingCase(ctx, entry.TenantID, entry.RunID, item, store.AsyncRecoveryStreamBindingConflict); err != nil {
				return result, err
			}
			result.Recorded++
			continue
		}
		// 只有数据库终态或超出观察阈值的 running Pending 才建案，近期 Pending 仅计数。
		if isTerminalRun(snapshot.Status) {
			if err := s.upsertPendingCase(ctx, entry.TenantID, entry.RunID, item, store.AsyncRecoveryTerminalPending); err != nil {
				return result, err
			}
			result.Recorded++
			continue
		}
		if snapshot.Status == store.RunStatusRunning {
			if item.Idle >= idleThreshold {
				if err := s.upsertPendingCase(ctx, entry.TenantID, entry.RunID, item, store.AsyncRecoveryWorkerInProgressUnconfirmed); err != nil {
					return result, err
				}
				result.Recorded++
			} else {
				result.RecentPending++
			}
		}
	}
	// 反向检查数据库中的 running Run，识别 Redis Pending 集合中完全没有对应消息的情况。
	running, err := s.store.ListAsyncRecoveryRunning(ctx)
	if err != nil {
		return result, errors.Join(ErrRecoveryEvidence, err)
	}
	for _, target := range running {
		if _, ok := pendingRuns[recoveryRunKey(target.TenantID, target.RunID)]; ok {
			continue
		}
		if _, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
			TenantID: target.TenantID, RunID: target.RunID,
			Kind:  store.AsyncRecoveryWorkerRunningWithoutPending,
			State: store.AsyncRecoveryCaseOpen,
		}); err != nil {
			return result, errors.Join(ErrRecoveryEvidence, err)
		}
		result.Recorded++
		result.WorkerWithoutPending++
	}
	return result, nil
}

// AckTerminal 只对数据库终态且消息绑定完整的 Pending entry 补 ACK，不执行任何业务重放。
func (s *Service) AckTerminal(ctx context.Context, tenantID, runID, group string) (TerminalAckResult, error) {
	if s == nil || s.store == nil || s.redis == nil || s.stream == "" ||
		tenantID == "" || runID == "" || group == "" || ctx == nil {
		return TerminalAckResult{}, ErrRecoveryService
	}
	snapshot, err := s.store.GetAsyncRecoverySnapshot(ctx, tenantID, runID)
	if err != nil {
		return TerminalAckResult{}, errors.Join(ErrRecoveryEvidence, err)
	}
	if snapshot.Async == nil || !isTerminalRun(snapshot.Status) || snapshot.Async.StreamID == "" {
		return TerminalAckResult{}, ErrRecoveryPublishTarget
	}
	// 只在当前 Consumer Group 的 Pending 集合中找到数据库记录的 Stream ID 后继续核对。
	pending, err := s.redis.ListPendingMessages(ctx, s.stream, group, s.pendingLimit)
	if err != nil {
		return TerminalAckResult{}, errors.Join(ErrRecoveryEvidence, err)
	}
	for _, item := range pending {
		if item.StreamID != snapshot.Async.StreamID {
			continue
		}
		message, found, err := s.redis.ReadStreamEntry(ctx, s.stream, item.StreamID)
		if err != nil || !found {
			return TerminalAckResult{}, s.recordTerminalCase(ctx, snapshot, item, store.AsyncRecoveryInvalidStreamEntry)
		}
		entry, err := queue.DecodeConsumerEntry(message)
		if err != nil || !samePublication(snapshot, entry, item.StreamID) {
			return TerminalAckResult{}, s.recordTerminalCase(ctx, snapshot, item, store.AsyncRecoveryStreamBindingConflict)
		}
		// 先记录待 ACK 证据，再执行单条 XACK；ACK 未确认时保留 open 记录。
		caseRecord, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
			TenantID: tenantID, RunID: runID, StreamID: item.StreamID,
			Kind: store.AsyncRecoveryTerminalPending, State: store.AsyncRecoveryCaseOpen,
			PendingIdle: durationPtr(item.Idle), DeliveryCount: deliveryPtr(item.Deliveries),
		})
		if err != nil {
			return TerminalAckResult{}, errors.Join(ErrRecoveryEvidence, err)
		}
		acked, err := s.redis.AckConsumerMessage(ctx, s.stream, group, item.StreamID)
		if err != nil {
			return TerminalAckResult{}, errors.Join(ErrRecoveryEvidence, err)
		}
		if !acked {
			return TerminalAckResult{TenantID: tenantID, RunID: runID, StreamID: item.StreamID}, nil
		}
		if _, err := s.store.ResolveAsyncRecoveryCase(ctx, caseRecord.CaseID); err != nil {
			return TerminalAckResult{}, errors.Join(ErrRecoveryEvidence, err)
		}
		return TerminalAckResult{TenantID: tenantID, RunID: runID, StreamID: item.StreamID, Acked: true}, nil
	}
	return TerminalAckResult{}, ErrRecoveryPublishTarget
}

func (s *Service) recordTerminalCase(ctx context.Context, snapshot store.AsyncRecoverySnapshot, item queue.RedisPendingMessage, kind store.AsyncRecoveryKind) error {
	if _, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
		TenantID: snapshot.TenantID, RunID: snapshot.RunID, StreamID: item.StreamID,
		Kind: kind, State: store.AsyncRecoveryCaseOpen,
		PendingIdle: durationPtr(item.Idle), DeliveryCount: deliveryPtr(item.Deliveries),
	}); err != nil {
		return errors.Join(ErrRecoveryEvidence, err)
	}
	return ErrRecoveryEvidence
}

func durationPtr(value time.Duration) *time.Duration {
	return &value
}

func deliveryPtr(value int64) *int {
	out := int(value)
	return &out
}

func (s *Service) upsertPendingCase(ctx context.Context, tenantID, runID string, item queue.RedisPendingMessage, kind store.AsyncRecoveryKind) error {
	idle := item.Idle
	deliveries := int(item.Deliveries)
	_, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
		TenantID: tenantID, RunID: runID, StreamID: item.StreamID,
		Kind: kind, State: store.AsyncRecoveryCaseOpen,
		PendingIdle: &idle, DeliveryCount: &deliveries,
	})
	if err != nil {
		return errors.Join(ErrRecoveryEvidence, err)
	}
	return nil
}

func isTerminalRun(status store.RunStatus) bool {
	switch status {
	case store.RunStatusSucceeded, store.RunStatusFailed, store.RunStatusCanceled,
		store.RunStatusNeedInput, store.RunStatusWaitingApproval, store.RunStatusPendingVerification:
		return true
	default:
		return false
	}
}

func recoveryRunKey(tenantID, runID string) string {
	return tenantID + "\x00" + runID
}

func (s *Service) recordPublicationConflict(ctx context.Context, snapshot store.AsyncRecoverySnapshot, result PublishReconcileResult, cause error) (PublishReconcileResult, error) {
	result.Kind = store.AsyncRecoveryPublicationConflict
	if err := s.recordCase(ctx, snapshot, result.Kind, result.StreamID, cause); err != nil {
		return result, err
	}
	return result, nil
}

func (s *Service) recordCase(ctx context.Context, snapshot store.AsyncRecoverySnapshot, kind store.AsyncRecoveryKind, streamID string, _ error) error {
	if snapshot.Async == nil {
		return ErrRecoveryEvidence
	}
	_, err := s.store.UpsertAsyncRecoveryCase(ctx, store.AsyncRecoveryCaseParams{
		TenantID: snapshot.TenantID, RunID: snapshot.RunID, StreamID: streamID,
		Kind: kind, State: store.AsyncRecoveryCaseOpen,
		DispatchStatus: snapshot.Async.DispatchStatus,
	})
	if err != nil {
		return errors.Join(ErrRecoveryEvidence, err)
	}
	return nil
}

func samePublication(snapshot store.AsyncRecoverySnapshot, entry queue.ConsumerEntry, expectedStreamID string) bool {
	if snapshot.Async == nil {
		return false
	}
	return snapshot.TenantID == entry.TenantID &&
		snapshot.RunID == entry.RunID &&
		snapshot.ConversationID == entry.ConversationID &&
		snapshot.UserMessageID == entry.UserMessageID &&
		snapshot.RequestID == entry.RequestID &&
		snapshot.CreatedBy == entry.CreatedBy &&
		string(snapshot.Mode) == entry.Mode &&
		snapshot.Model == entry.Model &&
		snapshot.ConfigVersionID == entry.ConfigVersionID &&
		snapshot.ConfigRevision == entry.ConfigRevision &&
		snapshot.ConfigManifestHash == entry.ConfigManifestHash &&
		snapshot.Async.ContractVersion == entry.ContractVersion &&
		snapshot.Async.DeadlineAt.Equal(entry.DeadlineAt) &&
		snapshot.Async.ProfileHash == entry.ProfileHash &&
		snapshot.Async.InputHash == entry.InputHash &&
		snapshot.ApproverUserID == entry.ApproverUserID &&
		snapshot.ExecutionVersion == entry.ExecutionVersion &&
		expectedStreamID == entry.StreamID
}
