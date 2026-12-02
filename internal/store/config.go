// Package store 负责 PostgreSQL 的生命周期：配置、连接池与迁移。
//
// 它不包含业务查询：会话、消息、Run 与工具记录的读写属于后续阶段。
// DSN 属于敏感配置，本包的错误、日志和格式化输出都不会回显原始值。
package store

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Config 是 Store 的连接配置。
//
// DSN 只在内存中保存；String 与 GoString 只显示是否设置，不输出内容。
type Config struct {
	// DSN 是 PostgreSQL 连接串，去空白后不能为空。
	DSN string
	// Timeout 是单次 Open / Migrate / Store 写操作的上限，必须大于 0。
	Timeout time.Duration
	// MaxConns 是连接池最大连接数，必须大于 0。
	MaxConns int32
}

// String 输出脱敏后的配置，用于日志与错误信息。
func (c Config) String() string {
	return c.describe()
}

// GoString 保证 %#v 也不会泄露 DSN。
func (c Config) GoString() string {
	return c.describe()
}

func (c Config) describe() string {
	state := "unset"
	if strings.TrimSpace(c.DSN) != "" {
		state = "set"
	}
	return fmt.Sprintf("store.Config{DSN:%s Timeout:%s MaxConns:%d}", state, c.Timeout, c.MaxConns)
}

// validate 在联网前检查配置；错误只指出字段，不回显配置值。
func (c Config) validate() error {
	if strings.TrimSpace(c.DSN) == "" {
		return errors.New("store: DSN must not be empty")
	}
	if c.Timeout <= 0 {
		return errors.New("store: Timeout must be greater than 0")
	}
	if c.MaxConns <= 0 {
		return errors.New("store: MaxConns must be greater than 0")
	}
	return nil
}
