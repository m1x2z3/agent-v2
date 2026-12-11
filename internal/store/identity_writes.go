package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrIdentityNotInitialized = errors.New("store: identity not initialized")
	ErrTenantNotFound         = errors.New("store: tenant not found")
	ErrMembershipNotFound     = errors.New("store: membership not found")
)

// CreateUserParams 的 ID 和哈希由调用方生成；禁止单独记录凭据字段。
type CreateUserParams struct {
	UserID       string `json:"-"`
	Username     string `json:"-"`
	PasswordHash string `json:"-"`
}

func (CreateUserParams) String() string   { return "store.CreateUserParams{redacted}" }
func (CreateUserParams) GoString() string { return "store.CreateUserParams{redacted}" }

type CreateTenantParams struct {
	TenantID  string
	Name      string
	CreatedBy string
}

// CreateUser 只创建启用账号，不复用已有用户，也不隐式分配团队。
func (s *Store) CreateUser(ctx context.Context, p CreateUserParams) error {
	if !validIdentityID(p.UserID) {
		return invalidInput("user_id")
	}
	if !validNormalizedUsername(p.Username) {
		return invalidInput("username")
	}
	if strings.TrimSpace(p.PasswordHash) == "" || !validText(p.PasswordHash) {
		return invalidInput("password_hash")
	}
	return s.writeInitializedIdentity(ctx, "create user", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into users (id, username, password_hash) values ($1,$2,$3)`,
			p.UserID, p.Username, p.PasswordHash)
		return identityWriteError(ctx, "insert user", err)
	})
}

// CreateTenant 仅记录团队和不可变创建者；赋予成员角色必须显式调用 SetMembership。
func (s *Store) CreateTenant(ctx context.Context, p CreateTenantParams) error {
	if !validIdentityID(p.TenantID) {
		return invalidInput("tenant_id")
	}
	if strings.TrimSpace(p.Name) == "" || !validText(p.Name) {
		return invalidInput("tenant_name")
	}
	if !validIdentityID(p.CreatedBy) {
		return invalidInput("created_by")
	}
	return s.writeInitializedIdentity(ctx, "create tenant", func(ctx context.Context, tx pgx.Tx) error {
		// 先确认创建者并保护父记录，避免检查后被删除；不根据角色猜测创建者。
		var id string
		err := tx.QueryRow(ctx, `select id from users where id=$1 for key share`, p.CreatedBy).Scan(&id)
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		if err != nil {
			return identityWriteError(ctx, "read tenant creator", err)
		}
		_, err = tx.Exec(ctx, `insert into tenants (id, name, created_by) values ($1,$2,$3)`,
			p.TenantID, p.Name, p.CreatedBy)
		return identityWriteError(ctx, "insert tenant", err)
	})
}

// SetMembership 仅新增成员或修改角色，不改变创建者，也不恢复已禁用账号。
func (s *Store) SetMembership(ctx context.Context, userID, tenantID string, role MembershipRole) error {
	if err := validateMembershipIdentity(userID, tenantID); err != nil {
		return err
	}
	switch role {
	case RoleViewer, RoleDeveloper, RoleMaintainer, RoleAdmin:
	default:
		return invalidInput("role")
	}
	return s.writeInitializedIdentity(ctx, "set membership", func(ctx context.Context, tx pgx.Tx) error {
		if err := requireMembershipParents(ctx, tx, userID, tenantID); err != nil {
			return err
		}
		// 唯一键仲裁同一成员的并发设置；只更新角色，不覆盖创建时间。
		// 相同角色是成功的无变化操作，避免重复调用刷新 updated_at。
		_, err := tx.Exec(ctx, `
			insert into memberships (user_id, tenant_id, role) values ($1,$2,$3)
			on conflict (user_id, tenant_id) do update
			set role=excluded.role, updated_at=clock_timestamp()
			where memberships.role is distinct from excluded.role`,
			userID, tenantID, string(role))
		return identityWriteError(ctx, "set membership", err)
	})
}

// RemoveMembership 不删除用户或团队；最后一个 Admin 也不施加额外产品限制。
func (s *Store) RemoveMembership(ctx context.Context, userID, tenantID string) error {
	if err := validateMembershipIdentity(userID, tenantID); err != nil {
		return err
	}
	return s.writeInitializedIdentity(ctx, "remove membership", func(ctx context.Context, tx pgx.Tx) error {
		// 区分用户缺失、团队缺失和成员关系缺失，不把它们归为同一种错误。
		if err := requireMembershipParents(ctx, tx, userID, tenantID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `delete from memberships where user_id=$1 and tenant_id=$2`, userID, tenantID)
		if err != nil || ctx.Err() != nil {
			return identityWriteError(ctx, "remove membership", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrMembershipNotFound
		}
		return nil
	})
}

// SetUserDisabled 保留账号与成员关系，以便重新启用后按当前成员状态恢复访问。
func (s *Store) SetUserDisabled(ctx context.Context, userID string, disabled bool) error {
	if !validIdentityID(userID) {
		return invalidInput("user_id")
	}
	return s.writeInitializedIdentity(ctx, "set user disabled", func(ctx context.Context, tx pgx.Tx) error {
		// 单条 UPDATE 区分账号不存在与重复设置；后者保留原业务时间。
		tag, err := tx.Exec(ctx, `
			update users
			set disabled=$2,
			    updated_at=case when disabled is distinct from $2 then clock_timestamp() else updated_at end
			where id=$1`, userID, disabled)
		if err != nil || ctx.Err() != nil {
			return identityWriteError(ctx, "set user disabled", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrUserNotFound
		}
		return nil
	})
}

func validateMembershipIdentity(userID, tenantID string) error {
	if !validIdentityID(userID) {
		return invalidInput("user_id")
	}
	if !validIdentityID(tenantID) {
		return invalidInput("tenant_id")
	}
	return nil
}

func requireMembershipParents(ctx context.Context, tx pgx.Tx, userID, tenantID string) error {
	// 与团队成员 HTTP 写入保持同一顺序：先团队行写锁，再用户行 SHARE 锁。
	// 这样 Owner 命令与普通 Admin 的添加/改角色/移除会按同一把团队锁串行。
	var id string
	err := tx.QueryRow(ctx, `select id from tenants where id=$1 for no key update`, tenantID).Scan(&id)
	if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return ErrTenantNotFound
	}
	if err != nil {
		return identityWriteError(ctx, "read membership tenant", err)
	}
	err = tx.QueryRow(ctx, `select id from users where id=$1 for share`, userID).Scan(&id)
	if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return ErrUserNotFound
	}
	return identityWriteError(ctx, "read membership user", err)
}

// writeInitializedIdentity 只用于身份维护，统一初始化前置条件和事务预算。
// 不负责认证授权，不能作为普通团队 Admin 的直接调用入口。
func (s *Store) writeInitializedIdentity(ctx context.Context, op string, write func(context.Context, pgx.Tx) error) (retErr error) {
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return storeOpError(ctx, op)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return storeOpError(opCtx, "begin "+op)
	}
	defer cleanupIdentityTx(tx, op, &retErr)
	var id string
	// 标记不存在时拒绝维护，不创建 local；只锁已有标记行，不串行整张团队表。
	err = tx.QueryRow(opCtx, `select id from tenants where id='local' for key share`).Scan(&id)
	if opCtx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return ErrIdentityNotInitialized
	}
	if err != nil {
		return storeOpError(opCtx, "check initialization for "+op)
	}
	if err := write(opCtx, tx); err != nil {
		return err
	}
	return commitIdentityTx(opCtx, tx, op)
}

func identityWriteError(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return storeOpError(ctx, op)
	}
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "users_pkey", "users_username_unique", "tenants_pkey":
			return errors.Join(ErrIdentityConflict, storeOpError(ctx, op))
		}
	}
	// 原始错误可能含用户名、哈希或团队名称，只返回固定操作名及安全分类。
	return storeOpError(ctx, op)
}

func commitIdentityTx(ctx context.Context, tx pgx.Tx, op string) error {
	// 尚未发送 COMMIT 的取消可回滚；发送后的断线不能证明提交失败。
	if ctx.Err() != nil {
		return storeOpError(ctx, "before "+op+" commit")
	}
	if err := tx.Commit(ctx); err != nil {
		knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" &&
			pgErr.Code != "40003" && !strings.HasPrefix(pgErr.Code, "08") {
			knownRollback = true
		}
		failure := storeOpError(ctx, "commit "+op)
		if !knownRollback {
			return errors.Join(ErrIdentityCommitUnknown, failure)
		}
		return failure
	}
	return nil
}

func cleanupIdentityTx(tx pgx.Tx, op string, retErr *error) {
	// 即使原请求取消也必须清理；独立有界预算避免回滚一直占用连接和锁。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		*retErr = errors.Join(*retErr, storeOpError(ctx, "rollback "+op))
	}
}
