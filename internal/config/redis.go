package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const maxRedisStreamLength = 256

// RedisConfig 是异步 Publisher 使用的 Redis 连接配置。
//
// 密码只保存在内存配置中，不能进入日志、错误文本或格式化输出。
type RedisConfig struct {
	Addr     string
	Password string
	DB       int
	Stream   string
	Timeout  time.Duration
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
	return RedisConfig{
		Addr:     addr,
		Password: stringValue(envRedisPassword, values, ""),
		DB:       int(db),
		Stream:   stream,
		Timeout:  timeout,
	}, nil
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
