// Package queue 定义异步 Run 投递所需的最小队列协议。
//
// Publisher 只接受可信的 tenant/run 定位参数，消息字段由 Store 快照生成。
package queue

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	StreamSchemaVersion  = "2"
	AsyncContractVersion = 1
)

// PublishAsyncRunParams 只允许可信调用方按租户和 Run ID 定位任务。
type PublishAsyncRunParams struct {
	TenantID string
	RunID    string
}

func (PublishAsyncRunParams) String() string   { return "queue.PublishAsyncRunParams{redacted}" }
func (PublishAsyncRunParams) GoString() string { return "queue.PublishAsyncRunParams{redacted}" }

// PublishStatus 描述 Publisher 已知的投递结果。
type PublishStatus string

const (
	PublishStatusConfirmed        PublishStatus = "confirmed"
	PublishStatusAlreadyPublished PublishStatus = "already_published"
	PublishStatusUnknown          PublishStatus = "unknown"
)

// PublishAsyncRunResult 不包含消息正文或 Redis 原始诊断。
type PublishAsyncRunResult struct {
	Status   PublishStatus
	StreamID string
}

func (PublishAsyncRunResult) String() string   { return "queue.PublishAsyncRunResult{redacted}" }
func (PublishAsyncRunResult) GoString() string { return "queue.PublishAsyncRunResult{redacted}" }

var (
	ErrAsyncRunNotPublishable   = errors.New("queue: async run is not publishable")
	ErrAsyncPublishNotAttempted = errors.New("queue: async publish was not attempted")
	ErrAsyncPublishUnknown      = errors.New("queue: async publish result is unknown")
	ErrAsyncPublishPersistence  = errors.New("queue: async publish persistence failed")
)

// StreamEnvelope 是从数据库快照构造的固定投递字段。
//
// Question、幂等键、Prompt、Token、工具参数和工具结果均不在此类型中。
type StreamEnvelope struct {
	TenantID           string
	RunID              string
	ConversationID     string
	UserMessageID      string
	RequestID          string
	CreatedBy          string
	Mode               string
	Model              string
	ConfigVersionID    string
	ConfigRevision     int64
	ConfigManifestHash string
	DeadlineAt         time.Time
	ProfileHash        string
	InputHash          string
	ApproverUserID     string
	ExecutionVersion   int
	ContractVersion    int
}

func (StreamEnvelope) String() string   { return "queue.StreamEnvelope{redacted}" }
func (StreamEnvelope) GoString() string { return "queue.StreamEnvelope{redacted}" }

// Validate 做基础协议校验，避免后续 Publisher 把不完整快照送入 Redis。
//
// 具体的数据库绑定、哈希重算和权限检查属于 Store 步骤；这里仅拒绝明显缺失的协议字段。
func (e StreamEnvelope) Validate() error {
	if e.TenantID == "" || e.RunID == "" || e.ConversationID == "" ||
		e.UserMessageID == "" || e.RequestID == "" || e.CreatedBy == "" ||
		e.Mode == "" || e.Model == "" || e.ConfigVersionID == "" || e.ConfigRevision <= 0 ||
		e.ConfigManifestHash == "" || e.ProfileHash == "" || e.InputHash == "" ||
		e.DeadlineAt.IsZero() || e.ContractVersion != AsyncContractVersion {
		return fmt.Errorf("queue: invalid stream envelope")
	}
	if e.Mode == "create_issue" && e.ApproverUserID == "" {
		return fmt.Errorf("queue: invalid stream envelope")
	}
	return nil
}

// RedisScriptClient 是 Publisher 执行固定 Lua 脚本所需的最小边界。
//
// 具体客户端适配在后续步骤实现；接口不允许调用方注入任意 key 或 Stream。
type RedisScriptClient interface {
	Eval(ctx context.Context, script string, keys []string, args ...any) (string, error)
}

// RecoveryRedis 是恢复核对使用的最小 Redis 边界，只读取固定发布标记、
// Stream entry 和 Consumer Group Pending 摘要，不提供任意 Redis 命令。
type RecoveryRedis interface {
	GetPublicationMarker(context.Context, string, string) (string, bool, error)
	ReadStreamEntry(context.Context, string, string) (RedisStreamMessage, bool, error)
	ListPendingMessages(context.Context, string, string, int) ([]RedisPendingMessage, error)
	AckConsumerMessage(context.Context, string, string, string) (bool, error)
}
