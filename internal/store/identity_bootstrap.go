package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrIdentityAlreadyInitialized = errors.New("store: identity already initialized")
	ErrIdentityConflict           = errors.New("store: identity conflict")
	ErrIdentityCommitUnknown      = errors.New("store: identity commit outcome unknown")
)

// BootstrapOwnerParams 只接收事务外生成的哈希；禁止单独记录任何凭据字段。
type BootstrapOwnerParams struct {
	UserID       string `json:"-"`
	Username     string `json:"-"`
	PasswordHash string `json:"-"`
	TenantName   string `json:"-"`
}

func (BootstrapOwnerParams) String() string   { return "store.BootstrapOwnerParams{redacted}" }
func (BootstrapOwnerParams) GoString() string { return "store.BootstrapOwnerParams{redacted}" }

// BootstrapOwner 一次性创建初始 Owner；不接管已有账号，也不改写旧业务归属。
func (s *Store) BootstrapOwner(ctx context.Context, p BootstrapOwnerParams) (retErr error) {
	if !validIdentityID(p.UserID) {
		return invalidInput("user_id")
	}
	if !validNormalizedUsername(p.Username) {
		return invalidInput("username")
	}
	// 哈希的算法及参数由密码组件验证；Store 只守住持久化所需的基本形状。
	if strings.TrimSpace(p.PasswordHash) == "" || !validText(p.PasswordHash) {
		return invalidInput("password_hash")
	}
	if strings.TrimSpace(p.TenantName) == "" || !validText(p.TenantName) {
		return invalidInput("tenant_name")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return storeOpError(ctx, "bootstrap owner")
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return storeOpError(opCtx, "begin owner bootstrap")
	}
	defer cleanupIdentityTx(tx, "owner bootstrap", &retErr)

	// local 尚不存在，不能用行锁串行化首次创建。表锁只用于低频初始化，
	// 不阻塞普通 SELECT；READ COMMITTED 让等待者在获锁后看到获胜者的提交。
	if _, err := tx.Exec(opCtx, `lock table tenants in share row exclusive mode`); err != nil {
		return storeOpError(opCtx, "lock owner bootstrap")
	}
	var initialized bool
	if err := tx.QueryRow(opCtx, `select exists(select 1 from tenants where id='local')`).Scan(&initialized); err != nil {
		return storeOpError(opCtx, "check owner bootstrap")
	}
	if initialized {
		return ErrIdentityAlreadyInitialized
	}
	if _, err := tx.Exec(opCtx, `
		insert into users (id, username, password_hash) values ($1,$2,$3)`,
		p.UserID, p.Username, p.PasswordHash); err != nil {
		var pgErr *pgconn.PgError
		if opCtx.Err() == nil && errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			(pgErr.ConstraintName == "users_pkey" || pgErr.ConstraintName == "users_username_unique") {
			return ErrIdentityConflict
		}
		return storeOpError(opCtx, "insert owner")
	}
	// 不使用 UPSERT：创建者是初始 Owner 的永久记录，重复调用不能覆盖。
	if _, err := tx.Exec(opCtx, `
		insert into tenants (id, name, created_by) values ('local',$1,$2)`,
		p.TenantName, p.UserID); err != nil {
		return storeOpError(opCtx, "insert local tenant")
	}
	if _, err := tx.Exec(opCtx, `
		insert into memberships (user_id, tenant_id, role) values ($1,'local',$2)`,
		p.UserID, string(RoleAdmin)); err != nil {
		return storeOpError(opCtx, "insert owner membership")
	}
	return commitIdentityTx(opCtx, tx, "owner bootstrap")
}
