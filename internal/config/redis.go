package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	maxRedisStreamLength     = 256
	maxAsyncWorkerNameLength = 128
	maxAsyncWorkerBlock      = 30 * time.Second
)

// RedisConfig 是异步 Publisher 和独立 Worker 共用的 Redis 连接配置。
//
// 密码只保存在内存配置中，不能进入日志、错误文本或格式化输出。
type RedisConfig struct {
	Addr                  string
	Password              string
	DB                    int
	Stream                string
	Timeout               time.Duration
	WorkerGroup           string
	WorkerName            string
	WorkerBlock           time.Duration
	WorkerBatch           int
	RecoveryIdleThreshold time.Duration
	RecoveryPendingLimit  int
}

func (RedisConfig) String() string   { return "config.RedisConfig{redacted}" }
func (RedisConfig) GoString() string { return "config.RedisConfig{redacted}" }

func loadRedisConfig(values map[string]string) (RedisConfig, error) {
	addr := stringValue(envRedisAddr, values, defaultRedisAddr)
	if err := validateRedisAddr(addr); err != nil {
		return RedisConfig{}, err
	}
	db, err := redisDBValue(values)
	if err != nil {
		return RedisConfig{}, err
	}
	stream := stringValue(envRedisStream, values, defaultRedisStream)
	if err := validateRedisStream(stream); err != nil {
		return RedisConfig{}, err
	}
	timeout, err := durationValue(envRedisTimeout, values, defaultRedisTimeout)
	if err != nil {
		return RedisConfig{}, err
	}
	// Consumer Group 固定为服务端拓扑常量，Worker 名称则留到独立 Worker 入口校验为必填。
	group := stringValue(envAsyncWorkerGroup, values, defaultAsyncWorkerGroup)
	if group != defaultAsyncWorkerGroup {
		return RedisConfig{}, errors.New("config: ASYNC_WORKER_GROUP must be agent-v2:async-workers")
	}
	name := stringValue(envAsyncWorkerName, values, "")
	if name != "" {
		if err := validateAsyncWorkerName(name); err != nil {
			return RedisConfig{}, err
		}
	}
	// 阻塞读取预算和批量大小只限制消费接口，不改变 Publisher 的 Redis 超时。
	block, err := durationValue(envAsyncWorkerBlock, values, defaultAsyncWorkerBlock)
	if err != nil {
		return RedisConfig{}, err
	}
	if block > maxAsyncWorkerBlock {
		return RedisConfig{}, fmt.Errorf("config: ASYNC_WORKER_BLOCK must not exceed %s", maxAsyncWorkerBlock)
	}
	batch, err := positiveIntValue(envAsyncWorkerBatch, values, defaultAsyncWorkerBatch)
	if err != nil {
		return RedisConfig{}, err
	}
	if batch != 1 {
		return RedisConfig{}, errors.New("config: ASYNC_WORKER_BATCH must be 1")
	}
	recoveryIdleThreshold, err := durationValue(envAsyncRecoveryIdleThreshold, values, defaultAsyncRecoveryIdleThreshold)
	if err != nil {
		return RedisConfig{}, err
	}
	recoveryPendingLimit, err := positiveIntValue(envAsyncRecoveryPendingLimit, values, defaultAsyncRecoveryPendingLimit)
	if err != nil || recoveryPendingLimit > maxRecoveryPendingLimit {
		return RedisConfig{}, fmt.Errorf("config: %s must be between 1 and %d", envAsyncRecoveryPendingLimit, maxRecoveryPendingLimit)
	}
	return RedisConfig{
		Addr:                  addr,
		Password:              stringValue(envRedisPassword, values, ""),
		DB:                    int(db),
		Stream:                stream,
		Timeout:               timeout,
		WorkerGroup:           group,
		WorkerName:            name,
		WorkerBlock:           block,
		WorkerBatch:           batch,
		RecoveryIdleThreshold: recoveryIdleThreshold,
		RecoveryPendingLimit:  recoveryPendingLimit,
	}, nil
}

const maxRecoveryPendingLimit = 1000

// validateAsyncWorkerName 只接受可见 ASCII，避免 Consumer 名称携带控制字符或日志换行。
func validateAsyncWorkerName(name string) error {
	if name == "" || len(name) > maxAsyncWorkerNameLength ||
		strings.IndexFunc(name, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		return fmt.Errorf("config: ASYNC_WORKER_NAME must be 1-%d visible ASCII characters", maxAsyncWorkerNameLength)
	}
	return nil
}

func positiveIntValue(key string, values map[string]string, fallback int) (int, error) {
	raw, ok := lookup(key, values)
	if !ok || raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("config: %s must be a positive integer", key)
	}
	return value, nil
}

// ValidateWorker 检查只有独立 Worker 入口才必须满足的配置。
func (c RedisConfig) ValidateWorker() error {
	if c.WorkerGroup != defaultAsyncWorkerGroup {
		return errors.New("config: ASYNC_WORKER_GROUP must be agent-v2:async-workers")
	}
	if err := validateAsyncWorkerName(c.WorkerName); err != nil {
		return err
	}
	if c.WorkerBlock <= 0 || c.WorkerBlock > maxAsyncWorkerBlock {
		return fmt.Errorf("config: ASYNC_WORKER_BLOCK must be between 1ns and %s", maxAsyncWorkerBlock)
	}
	if c.WorkerBatch != 1 {
		return errors.New("config: ASYNC_WORKER_BATCH must be 1")
	}
	return nil
}

// validateRedisAddr 只接受 host:port，不解析 URL、不接受路径和 query。
func validateRedisAddr(raw string) error {
	if raw == "" || strings.ContainsAny(raw, "/?#") {
		return errors.New("config: REDIS_ADDR must be a host and numeric port")
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || host == "" || port == "" {
		return errors.New("config: REDIS_ADDR must be a host and numeric port")
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return errors.New("config: REDIS_ADDR port must be between 1 and 65535")
	}
	return nil
}

func redisDBValue(values map[string]string) (int32, error) {
	raw, ok := lookup(envRedisDB, values)
	if !ok || raw == "" {
		return defaultRedisDB, nil
	}
	value, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || value < 0 || value > 15 {
		return 0, errors.New("config: REDIS_DB must be between 0 and 15")
	}
	return int32(value), nil
}

func validateRedisStream(stream string) error {
	if stream == "" || len(stream) > maxRedisStreamLength ||
		strings.IndexFunc(stream, func(r rune) bool {
			return r < 0x21 || r > 0x7e
		}) >= 0 {
		return fmt.Errorf("config: REDIS_STREAM must be 1-%d visible ASCII characters", maxRedisStreamLength)
	}
	return nil
}
