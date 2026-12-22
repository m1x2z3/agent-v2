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

func decodeRedisStreamReply(raw interface{}) ([]RedisStreamMessage, error) {
	streams, ok := raw.([]interface{})
	if !ok {
		return nil, ErrConsumerRead
	}
	var messages []RedisStreamMessage
	for _, rawStream := range streams {
		streamParts, ok := rawStream.([]interface{})
		if !ok || len(streamParts) != 2 {
			return nil, ErrConsumerRead
		}
		rawMessages, ok := streamParts[1].([]interface{})
		if !ok {
			return nil, ErrConsumerRead
		}
		for _, rawMessage := range rawMessages {
			messageParts, ok := rawMessage.([]interface{})
			if !ok || len(messageParts) != 2 {
				return nil, ErrConsumerRead
			}
			id, ok := redisText(messageParts[0])
			if !ok {
				return nil, ErrConsumerRead
			}
			rawFields, ok := messageParts[1].([]interface{})
			if !ok || len(rawFields)%2 != 0 {
				return nil, ErrConsumerRead
			}
			fields := make([]RedisStreamField, 0, len(rawFields)/2)
			for i := 0; i < len(rawFields); i += 2 {
				key, keyOK := redisText(rawFields[i])
				value, valueOK := redisText(rawFields[i+1])
				if !keyOK || !valueOK {
					return nil, ErrConsumerRead
				}
				fields = append(fields, RedisStreamField{Key: key, Value: value})
			}
			messages = append(messages, RedisStreamMessage{ID: id, Fields: fields})
		}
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
