package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Store 持有连接池与单次操作超时。构造后不可变，连接池为私有字段，
// 后续 Repository 在同一包内使用；本阶段不对外暴露 Pool。
type Store struct {
	pool    *pgxpool.Pool
	timeout time.Duration
}

// Open 校验配置、建立连接池并做一次带超时的 Ping。
//
// 任何失败都会关闭已建立的连接池再返回，错误只包含固定描述与 Context 分类，
// 不回显 DSN、数据库密码或原始解析错误。
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	poolConfig, err := pgxpool.ParseConfig(strings.TrimSpace(cfg.DSN))
	if err != nil {
		// pgx 的解析错误会带出连接串片段（userinfo、query 里的密码等）。
		return nil, errors.New("store: DSN is not a valid connection string")
	}
	poolConfig.MaxConns = cfg.MaxConns

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("store: open PostgreSQL: %w", ctxErr)
		}
		return nil, errors.New("store: cannot create the connection pool")
	}

	pingCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		if ctxErr := pingCtx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("store: ping PostgreSQL: %w", ctxErr)
		}
		return nil, errors.New("store: cannot connect to PostgreSQL")
	}

	return &Store{pool: pool, timeout: cfg.Timeout}, nil
}

// Close 释放连接池；重复调用与 nil 接收者都是安全的。
func (s *Store) Close() {
	if s == nil || s.pool == nil {
		return
	}
	s.pool.Close()
}
