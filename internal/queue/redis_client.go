package queue

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"agent-v2/internal/config"
)

const redisBusyGroupPrefix = "BUSYGROUP"

// RedisClient 是 RedisScriptClient 的 go-redis 适配器。
//
// 构造函数只创建客户端对象，不执行 Ping 或其他网络操作；连接会在后续
// Publisher 真正调用 Eval 时按 Context 和 Redis 配置预算建立。
type RedisClient struct {
	client *redis.Client
}

// ready 判断 Redis 客户端是否已完成构造，供各命令入口复用。
func (c *RedisClient) ready() bool {
	return c != nil && c.client != nil
}

var (
	ErrConsumerGroup   = errors.New("queue: consumer group operation failed")
	ErrConsumerRead    = errors.New("queue: consumer read failed")
	ErrConsumerAck     = errors.New("queue: consumer ack failed")
	ErrConsumerPending = errors.New("queue: consumer pending query failed")
	ErrRecoveryMarker  = errors.New("queue: recovery publication marker read failed")
	ErrRecoveryEntry   = errors.New("queue: recovery stream entry read failed")
	ErrRecoveryPending = errors.New("queue: recovery pending query failed")
)

// NewRedisClient 根据配置创建 Redis 客户端，但不连接 Redis。
func NewRedisClient(cfg config.RedisConfig) *RedisClient {
	return &RedisClient{
		client: redis.NewClient(&redis.Options{
			Addr:         cfg.Addr,
			Password:     cfg.Password,
			DB:           cfg.DB,
			DialTimeout:  cfg.Timeout,
			ReadTimeout:  cfg.Timeout,
			WriteTimeout: cfg.Timeout,
		}),
	}
}

// Eval 执行调用方提供的脚本；固定 Stream、key 和字段的约束由后续 Publisher
// 负责，当前适配层只转换 Redis 返回值，不输出原始诊断。
func (c *RedisClient) Eval(ctx context.Context, script string, keys []string, args ...any) (string, error) {
	if !c.ready() {
		return "", ErrAsyncPublishNotAttempted
	}
	return c.client.Eval(ctx, script, keys, args...).Text()
}

// EnsureConsumerGroup 创建固定消费组；组已存在表示拓扑已就绪，不视为失败。
func (c *RedisClient) EnsureConsumerGroup(ctx context.Context, stream, group string) error {
	if !c.ready() {
		return ErrConsumerGroup
	}
	err := c.client.XGroupCreateMkStream(ctx, stream, group, "0").Err()
	if err != nil && !strings.HasPrefix(err.Error(), redisBusyGroupPrefix) {
		return ErrConsumerGroup
	}
	return nil
}

// ReadConsumerMessage 只读取指定 Stream 的一条新消息。
// 空读通过 found=false 表示；返回多条消息属于适配层协议错误，不交给 Worker 猜测处理。
func (c *RedisClient) ReadConsumerMessage(ctx context.Context, stream, group, consumer string, block time.Duration) (RedisStreamMessage, bool, error) {
	if !c.ready() {
		return RedisStreamMessage{}, false, ErrConsumerRead
	}
	// 使用固定命令参数读取原始 field/value 对，保留重复字段信息供协议解码器拒绝。
	args := []interface{}{"XREADGROUP", "GROUP", group, consumer}
	args = append(args, "COUNT", 1)
	if block >= 0 {
		args = append(args, "BLOCK", block.Milliseconds())
	}
	args = append(args, "STREAMS", stream, ">")
	raw, err := c.client.Do(ctx, args...).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return RedisStreamMessage{}, false, nil
		}
		return RedisStreamMessage{}, false, ErrConsumerRead
	}
	messages, err := decodeRedisStreamReply(raw)
	if err != nil {
		return RedisStreamMessage{}, false, err
	}
	if len(messages) == 0 {
		return RedisStreamMessage{}, false, nil
	}
	if len(messages) != 1 {
		return RedisStreamMessage{}, false, ErrConsumerRead
	}
	return messages[0], true, nil
}

// AckConsumerMessage 确认单条消息；返回值由 Redis 保留给调用方判断是否真的确认。
func (c *RedisClient) AckConsumerMessage(ctx context.Context, stream, group, id string) (bool, error) {
	if !c.ready() {
		return false, ErrConsumerAck
	}
	acked, err := c.client.XAck(ctx, stream, group, id).Result()
	if err != nil {
		return false, ErrConsumerAck
	}
	return acked == 1, nil
}

// PendingSummary 返回消费组 Pending 的概要，不下载消息正文或原始 Redis 诊断。
func (c *RedisClient) PendingSummary(ctx context.Context, stream, group string) (RedisPendingSummary, error) {
	if !c.ready() {
		return RedisPendingSummary{}, ErrConsumerPending
	}
	pending, err := c.client.XPending(ctx, stream, group).Result()
	if err != nil {
		return RedisPendingSummary{}, ErrConsumerPending
	}
	return RedisPendingSummary{Count: pending.Count}, nil
}

// GetPublicationMarker 只按固定 tenant/run 规则读取发布标记，不接受调用方注入 Redis key。
// marker 缺失通过 found=false 返回；非法 marker 交给恢复服务按冲突证据处理。
func (c *RedisClient) GetPublicationMarker(ctx context.Context, tenantID, runID string) (string, bool, error) {
	if !c.ready() || !validRecoveryLocator(tenantID) || !validRecoveryLocator(runID) {
		return "", false, ErrRecoveryMarker
	}
	marker, err := c.client.Get(ctx, publicationKey(tenantID, runID)).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, ErrRecoveryMarker
	}
	return marker, true, nil
}

// ReadStreamEntry 只读取固定 Stream 中指定 ID 的一条消息，并保留原始字段顺序。
// 读取结果交给 DecodeConsumerEntry 校验，适配层不执行 ACK 或 Worker 逻辑。
func (c *RedisClient) ReadStreamEntry(ctx context.Context, stream, id string) (RedisStreamMessage, bool, error) {
	if !c.ready() || !validRecoveryStream(stream) || validateStreamID(id) != nil {
		return RedisStreamMessage{}, false, ErrRecoveryEntry
	}
	raw, err := c.client.Do(ctx, "XRANGE", stream, id, id, "COUNT", 2).Result()
	if errors.Is(err, redis.Nil) {
		return RedisStreamMessage{}, false, nil
	}
	if err != nil {
		return RedisStreamMessage{}, false, ErrRecoveryEntry
	}
	messages, err := decodeRedisRangeReply(raw)
	if err != nil {
		return RedisStreamMessage{}, false, ErrRecoveryEntry
	}
	if len(messages) == 0 {
		return RedisStreamMessage{}, false, nil
	}
	if len(messages) != 1 || messages[0].ID != id {
		return RedisStreamMessage{}, false, ErrRecoveryEntry
	}
	return messages[0], true, nil
}

// ListPendingMessages 只读取 Consumer Group 的 Pending 元数据，不下载消息正文、不领取消息。
func (c *RedisClient) ListPendingMessages(ctx context.Context, stream, group string, limit int) ([]RedisPendingMessage, error) {
	if !c.ready() || !validRecoveryStream(stream) || !validRecoveryGroup(group) ||
		limit <= 0 || limit > maxRecoveryPendingLimit {
		return nil, ErrRecoveryPending
	}
	pending, err := c.client.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: stream,
		Group:  group,
		Start:  "-",
		End:    "+",
		Count:  int64(limit),
	}).Result()
	if err != nil {
		return nil, ErrRecoveryPending
	}
	out := make([]RedisPendingMessage, 0, len(pending))
	for _, item := range pending {
		if validateStreamID(item.ID) != nil || !validRecoveryConsumer(item.Consumer) ||
			item.Idle < 0 || item.RetryCount < 0 {
			return nil, ErrRecoveryPending
		}
		out = append(out, RedisPendingMessage{
			StreamID:   item.ID,
			Consumer:   item.Consumer,
			Idle:       item.Idle,
			Deliveries: item.RetryCount,
		})
	}
	return out, nil
}

// Close 释放客户端内部资源；未建立连接时也可安全调用。
func (c *RedisClient) Close() error {
	if !c.ready() {
		return nil
	}
	return c.client.Close()
}

type RedisStreamMessage struct {
	ID     string
	Fields []RedisStreamField
}

type RedisStreamField struct {
	Key   string
	Value string
}

type RedisPendingSummary struct {
	Count int64
}

// RedisPendingMessage 是恢复扫描使用的 Pending 安全摘要，不包含消息正文。
type RedisPendingMessage struct {
	StreamID   string
	Consumer   string
	Idle       time.Duration
	Deliveries int64
}

const maxRecoveryPendingLimit = 1000

func decodeRedisStreamReply(raw interface{}) ([]RedisStreamMessage, error) {
	var messages []RedisStreamMessage
	switch streams := raw.(type) {
	case []interface{}:
		for _, rawStream := range streams {
			streamParts, ok := rawStream.([]interface{})
			if !ok || len(streamParts) != 2 {
				return nil, ErrConsumerRead
			}
			rawMessages, ok := streamParts[1].([]interface{})
			if !ok {
				return nil, ErrConsumerRead
			}
			decoded, ok := decodeRedisStreamMessages(rawMessages)
			if !ok {
				return nil, ErrConsumerRead
			}
			messages = append(messages, decoded...)
		}
	case map[interface{}]interface{}:
		for _, rawMessages := range streams {
			messageList, ok := rawMessages.([]interface{})
			if !ok {
				return nil, ErrConsumerRead
			}
			decoded, ok := decodeRedisStreamMessages(messageList)
			if !ok {
				return nil, ErrConsumerRead
			}
			messages = append(messages, decoded...)
		}
	default:
		return nil, ErrConsumerRead
	}
	return messages, nil
}

func decodeRedisStreamMessages(rawMessages []interface{}) ([]RedisStreamMessage, bool) {
	messages := make([]RedisStreamMessage, 0, len(rawMessages))
	for _, rawMessage := range rawMessages {
		// 先校验消息是固定的 ID + field/value 二元组，拒绝 Redis 返回的未知结构。
		messageParts, ok := rawMessage.([]interface{})
		if !ok || len(messageParts) != 2 {
			return nil, false
		}
		id, ok := redisText(messageParts[0])
		if !ok {
			return nil, false
		}
		rawFields, ok := messageParts[1].([]interface{})
		if !ok || len(rawFields)%2 != 0 {
			return nil, false
		}
		// 按成对字段解码，并保留字段顺序；重复、未知字段由上层协议校验。
		fields := make([]RedisStreamField, 0, len(rawFields)/2)
		for i := 0; i < len(rawFields); i += 2 {
			key, keyOK := redisText(rawFields[i])
			value, valueOK := redisText(rawFields[i+1])
			if !keyOK || !valueOK {
				return nil, false
			}
			fields = append(fields, RedisStreamField{Key: key, Value: value})
		}
		messages = append(messages, RedisStreamMessage{ID: id, Fields: fields})
	}
	return messages, true
}

func decodeRedisRangeReply(raw interface{}) ([]RedisStreamMessage, error) {
	rawMessages, ok := raw.([]interface{})
	if !ok {
		return nil, ErrRecoveryEntry
	}
	messages := make([]RedisStreamMessage, 0, len(rawMessages))
	for _, rawMessage := range rawMessages {
		messageParts, ok := rawMessage.([]interface{})
		if !ok || len(messageParts) != 2 {
			return nil, ErrRecoveryEntry
		}
		id, ok := redisText(messageParts[0])
		if !ok {
			return nil, ErrRecoveryEntry
		}
		rawFields, ok := messageParts[1].([]interface{})
		if !ok || len(rawFields)%2 != 0 {
			return nil, ErrRecoveryEntry
		}
		fields := make([]RedisStreamField, 0, len(rawFields)/2)
		for i := 0; i < len(rawFields); i += 2 {
			key, keyOK := redisText(rawFields[i])
			value, valueOK := redisText(rawFields[i+1])
			if !keyOK || !valueOK {
				return nil, ErrRecoveryEntry
			}
			fields = append(fields, RedisStreamField{Key: key, Value: value})
		}
		messages = append(messages, RedisStreamMessage{ID: id, Fields: fields})
	}
	return messages, nil
}

func redisText(value interface{}) (string, bool) {
	switch value := value.(type) {
	case string:
		return value, true
	case []byte:
		return string(value), true
	default:
		return "", false
	}
}

func validRecoveryLocator(value string) bool {
	return value != "" && len(value) <= 256 && visibleConsumerText(value)
}

func validRecoveryStream(value string) bool {
	return validRecoveryLocator(value)
}

func validRecoveryGroup(value string) bool {
	return validRecoveryLocator(value)
}

func validRecoveryConsumer(value string) bool {
	return validRecoveryLocator(value)
}
