package queue

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	ErrInvalidConsumerEntry = errors.New("queue: invalid consumer stream entry")
	ErrConsumerEntryUnknown = errors.New("queue: unknown consumer stream entry")
)

// ConsumerRedis 是 Worker 使用的最小 Redis 消费边界，不暴露任意 Redis 命令。
type ConsumerRedis interface {
	EnsureConsumerGroup(context.Context, string, string) error
	ReadConsumerMessage(context.Context, string, string, string, time.Duration) (RedisStreamMessage, bool, error)
	AckConsumerMessage(context.Context, string, string, string) (bool, error)
	PendingSummary(context.Context, string, string) (RedisPendingSummary, error)
}

// ConsumerEntry 是 Worker 领取前已经完成格式校验的 Stream 消息。
// 它只包含定位和核对所需的摘要，不包含用户问题、模型输出或工具数据。
type ConsumerEntry struct {
	StreamID           string
	SchemaVersion      string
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
	ContractVersion    int
	DeadlineAt         time.Time
	ProfileHash        string
	InputHash          string
	ApproverUserID     string
	ExecutionVersion   int
}

var consumerEntryFields = map[string]struct{}{
	"schema_version": {}, "tenant_id": {}, "run_id": {}, "conversation_id": {},
	"user_message_id": {}, "request_id": {}, "created_by": {}, "mode": {},
	"model": {}, "async_contract_version": {}, "async_deadline_at": {},
	"config_version_id": {}, "config_revision": {}, "config_manifest_hash": {},
	"async_profile_hash": {}, "async_input_hash": {}, "approver_user_id": {},
	"execution_version": {},
}

// DecodeConsumerEntry 严格解码固定字段集合，错误只返回稳定分类，不回显消息内容。
func DecodeConsumerEntry(message RedisStreamMessage) (ConsumerEntry, error) {
	if validateStreamID(message.ID) != nil {
		return ConsumerEntry{}, ErrInvalidConsumerEntry
	}
	// 先拒绝未声明字段，再检查必需字段，避免把队列中的扩展字段默默当成已兼容协议。
	values := make(map[string]string, len(message.Fields))
	for _, field := range message.Fields {
		if _, ok := consumerEntryFields[field.Key]; !ok {
			return ConsumerEntry{}, ErrConsumerEntryUnknown
		}
		if _, exists := values[field.Key]; exists {
			return ConsumerEntry{}, ErrInvalidConsumerEntry
		}
		values[field.Key] = field.Value
	}
	required := []string{"schema_version", "tenant_id", "run_id", "conversation_id", "user_message_id",
		"request_id", "created_by", "mode", "model", "config_version_id", "config_revision",
		"config_manifest_hash", "async_contract_version", "async_deadline_at",
		"async_profile_hash", "async_input_hash", "execution_version"}
	for _, key := range required {
		if values[key] == "" {
			return ConsumerEntry{}, ErrInvalidConsumerEntry
		}
	}
	// 只把固定字段复制到脱敏的内部对象，正文和工具数据没有进入解码类型的入口。
	entry := ConsumerEntry{StreamID: message.ID}
	entry.SchemaVersion = values["schema_version"]
	entry.TenantID = values["tenant_id"]
	entry.RunID = values["run_id"]
	entry.ConversationID = values["conversation_id"]
	entry.UserMessageID = values["user_message_id"]
	entry.RequestID = values["request_id"]
	entry.CreatedBy = values["created_by"]
	entry.Mode = values["mode"]
	entry.Model = values["model"]
	entry.ConfigVersionID = values["config_version_id"]
	entry.ConfigManifestHash = values["config_manifest_hash"]
	entry.ApproverUserID = values["approver_user_id"]
	var err error
	entry.ContractVersion, err = strconv.Atoi(values["async_contract_version"])
	if err != nil {
		return ConsumerEntry{}, ErrInvalidConsumerEntry
	}
	entry.ExecutionVersion, err = strconv.Atoi(values["execution_version"])
	if err != nil {
		return ConsumerEntry{}, ErrInvalidConsumerEntry
	}
	entry.ConfigRevision, err = strconv.ParseInt(values["config_revision"], 10, 64)
	if err != nil {
		return ConsumerEntry{}, ErrInvalidConsumerEntry
	}
	if entry.DeadlineAt, err = time.Parse(time.RFC3339Nano, values["async_deadline_at"]); err != nil ||
		entry.DeadlineAt.IsZero() {
		return ConsumerEntry{}, ErrInvalidConsumerEntry
	}
	entry.ProfileHash = values["async_profile_hash"]
	entry.InputHash = values["async_input_hash"]
	if err := validateConsumerEntry(entry); err != nil {
		return ConsumerEntry{}, err
	}
	return entry, nil
}

func validateConsumerEntry(entry ConsumerEntry) error {
	// 版本必须与当前 Worker 契约一致，防止旧消息或未来消息被错误执行。
	if entry.SchemaVersion != StreamSchemaVersion || entry.ContractVersion != AsyncContractVersion {
		return ErrInvalidConsumerEntry
	}
	for _, value := range []string{entry.TenantID, entry.RunID, entry.ConversationID, entry.UserMessageID,
		entry.RequestID, entry.CreatedBy, entry.Model} {
		if !visibleConsumerText(value) {
			return ErrInvalidConsumerEntry
		}
	}
	switch entry.Mode {
	case "auto", "documents":
		// 普通模式不允许携带审批绑定，避免把 Issue 审批字段带入其他执行分支。
		if entry.ApproverUserID != "" || entry.ExecutionVersion != 0 {
			return ErrInvalidConsumerEntry
		}
	case "create_issue":
		// Issue 模式必须有审批人且使用执行版本 1，后续数据库仍会再次核对这些字段。
		if !visibleConsumerText(entry.ApproverUserID) || entry.ExecutionVersion != 1 {
			return ErrInvalidConsumerEntry
		}
	default:
		return ErrInvalidConsumerEntry
	}
	if len(entry.ProfileHash) != 64 || !isLowerHex(entry.ProfileHash) ||
		len(entry.InputHash) != 64 || !isLowerHex(entry.InputHash) ||
		entry.ConfigRevision <= 0 || len(entry.ConfigManifestHash) != 64 ||
		!isLowerHex(entry.ConfigManifestHash) || !visibleConsumerText(entry.ConfigVersionID) {
		return ErrInvalidConsumerEntry
	}
	return nil
}

func visibleConsumerText(value string) bool {
	return value != "" && len(value) <= 256 &&
		strings.IndexFunc(value, func(r rune) bool { return r < 0x21 || r > 0x7e }) < 0
}

func isLowerHex(value string) bool {
	if _, err := hex.DecodeString(value); err != nil {
		return false
	}
	return strings.ToLower(value) == value
}

func (e ConsumerEntry) String() string {
	return fmt.Sprintf("queue.ConsumerEntry{stream_id:%q}", e.StreamID)
}
func (e ConsumerEntry) GoString() string { return "queue.ConsumerEntry{redacted}" }
