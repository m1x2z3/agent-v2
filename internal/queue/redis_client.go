package queue

import (
	"context"

	"github.com/redis/go-redis/v9"

	"agent-v2/internal/config"
)

// RedisClient 是 RedisScriptClient 的 go-redis 适配器。
//
// 构造函数只创建客户端对象，不执行 Ping 或其他网络操作；连接会在后续
// Publisher 真正调用 Eval 时按 Context 和 Redis 配置预算建立。
type RedisClient struct {
	client *redis.Client
}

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
	if c == nil || c.client == nil {
		return "", ErrAsyncPublishNotAttempted
	}
	return c.client.Eval(ctx, script, keys, args...).Text()
}

// Close 释放客户端内部资源；未建立连接时也可安全调用。
func (c *RedisClient) Close() error {
	if c == nil || c.client == nil {
		return nil
	}
	return c.client.Close()
}
