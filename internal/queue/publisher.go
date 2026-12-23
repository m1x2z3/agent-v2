package queue

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-v2/internal/store"
)

const asyncPublishScript = `
local existing = redis.call("GET", KEYS[1])
if existing then
    return existing
end
local streamID = redis.call("XADD", KEYS[2], "*", unpack(ARGV))
redis.call("SET", KEYS[1], streamID)
return streamID
`

const asyncPublicationKeyPrefix = "agent-v2:async-publication:"

// Publisher 负责把 Store 已核对的异步 Run 投递到固定 Redis Stream。
//
// Publisher 不创建 Run、不读取模型、不执行工具，也不改变 Run 的业务状态；
// 它只维护 Redis 投递事实，并把结果分类为 confirmed/already_published/unknown。
type Publisher struct {
	store  asyncPublisherStore
	redis  RedisScriptClient
	stream string
}

type asyncPublisherStore interface {
	LoadAsyncPublishEnvelope(context.Context, string, string) (store.AsyncPublishEnvelope, error)
	ClaimAsyncPublishAttempt(context.Context, string, string) (time.Time, bool, error)
	GetAsyncPublishState(context.Context, string, string) (store.AsyncPublishState, error)
	MarkAsyncRunPublished(context.Context, string, string, string) (bool, error)
	MarkAsyncRunUnknown(context.Context, string, string) (bool, error)
}

// NewPublisher 创建显式内部 Publisher，不访问网络。
func NewPublisher(st asyncPublisherStore, client RedisScriptClient, stream string) (*Publisher, error) {
	if st == nil || client == nil || stream == "" {
		return nil, ErrAsyncPublishNotAttempted
	}
	return &Publisher{store: st, redis: client, stream: stream}, nil
}

// PublishAsyncRun 按 tenant/run 定位并投递一个异步 Run。
//
// 关键顺序：读取并校验快照 -> 抢占一次尝试 -> Lua 原子去重并 XADD ->
// 回写 published；任何抢占后的不确定结果都记录 unknown，禁止自动重试。
func (p *Publisher) PublishAsyncRun(ctx context.Context, params PublishAsyncRunParams) (PublishAsyncRunResult, error) {
	if err := validatePublishParams(params); err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishNotAttempted, err)
	}
	if p == nil || p.store == nil || p.redis == nil || p.stream == "" {
		return PublishAsyncRunResult{}, ErrAsyncPublishNotAttempted
	}
	if err := ctx.Err(); err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishNotAttempted, err)
	}

	envelope, err := p.store.LoadAsyncPublishEnvelope(ctx, params.TenantID, params.RunID)
	if err != nil {
		if errors.Is(err, store.ErrAsyncRunNotPublishable) {
			return p.resolveAfterLoadFailure(ctx, params)
		}
		if errors.Is(err, store.ErrInvalidAsyncRunData) {
			return PublishAsyncRunResult{}, errors.Join(ErrAsyncRunNotPublishable, err)
		}
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishNotAttempted, err)
	}

	// 先落库一次性尝试时间，再允许发起 Redis 命令，避免并发调用重复 XADD。
	attemptedAt, claimed, err := p.store.ClaimAsyncPublishAttempt(ctx, params.TenantID, params.RunID)
	if err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishNotAttempted, err)
	}
	if !claimed {
		return p.resolveExistingState(ctx, params)
	}
	envelope.AttemptedAt = &attemptedAt

	// Lua 脚本同时检查发布标记、写入固定 Stream 并保存 Stream ID，三步在 Redis 内原子执行。
	streamID, err := p.redis.Eval(ctx, asyncPublishScript, []string{
		publicationKey(params.TenantID, params.RunID), p.stream,
	}, streamArguments(envelope)...)
	if err != nil {
		return p.markUnknown(ctx, params)
	}
	if err := validateStreamID(streamID); err != nil {
		return p.markUnknown(ctx, params)
	}

	// Redis 返回成功后再写回 PostgreSQL；确认失败不能自动再次投递。
	updated, err := p.store.MarkAsyncRunPublished(ctx, params.TenantID, params.RunID, streamID)
	if err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishPersistence, err)
	}
	if !updated {
		return p.resolvePostRedisState(ctx, params, streamID)
	}
	return PublishAsyncRunResult{Status: PublishStatusConfirmed, StreamID: streamID}, nil
}

func (p *Publisher) resolveAfterLoadFailure(ctx context.Context, params PublishAsyncRunParams) (PublishAsyncRunResult, error) {
	state, err := p.store.GetAsyncPublishState(ctx, params.TenantID, params.RunID)
	if errors.Is(err, store.ErrAsyncRunNotPublishable) {
		return PublishAsyncRunResult{}, ErrAsyncRunNotPublishable
	}
	if err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishNotAttempted, err)
	}
	switch state.Status {
	case store.AsyncDispatchStatusPublished:
		return PublishAsyncRunResult{Status: PublishStatusAlreadyPublished, StreamID: state.StreamID}, nil
	case store.AsyncDispatchStatusUnknown:
		return PublishAsyncRunResult{}, ErrAsyncPublishUnknown
	case store.AsyncDispatchStatusPending:
		if state.AttemptedAt != nil {
			return PublishAsyncRunResult{}, ErrAsyncPublishUnknown
		}
	}
	return PublishAsyncRunResult{}, ErrAsyncRunNotPublishable
}

func (p *Publisher) resolveExistingState(ctx context.Context, params PublishAsyncRunParams) (PublishAsyncRunResult, error) {
	state, err := p.store.GetAsyncPublishState(ctx, params.TenantID, params.RunID)
	if err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishUnknown, err)
	}
	switch state.Status {
	case store.AsyncDispatchStatusPublished:
		return PublishAsyncRunResult{Status: PublishStatusAlreadyPublished, StreamID: state.StreamID}, nil
	case store.AsyncDispatchStatusUnknown:
		return PublishAsyncRunResult{}, ErrAsyncPublishUnknown
	case store.AsyncDispatchStatusPending:
		if state.AttemptedAt != nil {
			return PublishAsyncRunResult{}, ErrAsyncPublishUnknown
		}
	}
	return PublishAsyncRunResult{}, ErrAsyncRunNotPublishable
}

func (p *Publisher) resolvePostRedisState(ctx context.Context, params PublishAsyncRunParams, streamID string) (PublishAsyncRunResult, error) {
	state, err := p.store.GetAsyncPublishState(ctx, params.TenantID, params.RunID)
	if err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishPersistence, err)
	}
	if state.Status == store.AsyncDispatchStatusPublished && state.StreamID == streamID {
		return PublishAsyncRunResult{Status: PublishStatusAlreadyPublished, StreamID: streamID}, nil
	}
	return PublishAsyncRunResult{}, ErrAsyncPublishUnknown
}

func (p *Publisher) markUnknown(ctx context.Context, params PublishAsyncRunParams) (PublishAsyncRunResult, error) {
	if _, err := p.store.MarkAsyncRunUnknown(ctx, params.TenantID, params.RunID); err != nil {
		return PublishAsyncRunResult{}, errors.Join(ErrAsyncPublishPersistence, err)
	}
	return PublishAsyncRunResult{}, ErrAsyncPublishUnknown
}

func validatePublishParams(params PublishAsyncRunParams) error {
	if params.TenantID == "" || params.RunID == "" {
		return errors.New("queue: invalid publish parameters")
	}
	return nil
}

func publicationKey(tenantID, runID string) string {
	return asyncPublicationKeyPrefix + hex.EncodeToString([]byte(tenantID)) + ":" +
		hex.EncodeToString([]byte(runID))
}

func streamArguments(envelope store.AsyncPublishEnvelope) []any {
	// 固定字段顺序和键名，避免 map 遍历顺序漂移或把不允许的正文写入队列。
	fields := []string{
		"schema_version", StreamSchemaVersion,
		"tenant_id", envelope.TenantID,
		"run_id", envelope.RunID,
		"conversation_id", envelope.ConversationID,
		"user_message_id", envelope.UserMessageID,
		"request_id", envelope.RequestID,
		"created_by", envelope.CreatedBy,
		"mode", string(envelope.Mode),
		"model", envelope.Model,
		"config_version_id", envelope.ConfigVersionID,
		"config_revision", fmt.Sprintf("%d", envelope.ConfigRevision),
		"config_manifest_hash", envelope.ConfigManifestHash,
		"async_contract_version", fmt.Sprintf("%d", envelope.ContractVersion),
		"async_deadline_at", envelope.DeadlineAt.UTC().Format(time.RFC3339Nano),
		"async_profile_hash", envelope.ProfileHash,
		"async_input_hash", envelope.InputHash,
		"execution_version", fmt.Sprintf("%d", envelope.ExecutionVersion),
	}
	if envelope.ApproverUserID != "" {
		fields = append(fields, "approver_user_id", envelope.ApproverUserID)
	}
	args := make([]any, len(fields))
	for i := range fields {
		args[i] = fields[i]
	}
	return args
}

func validateStreamID(streamID string) error {
	if streamID == "" {
		return errors.New("queue: invalid Redis stream id")
	}
	separator := strings.IndexByte(streamID, '-')
	if separator <= 0 || separator == len(streamID)-1 ||
		separator != strings.LastIndexByte(streamID, '-') {
		return errors.New("queue: invalid Redis stream id")
	}
	for i := range streamID {
		if i == separator {
			continue
		}
		if streamID[i] < '0' || streamID[i] > '9' {
			return errors.New("queue: invalid Redis stream id")
		}
	}
	return nil
}
