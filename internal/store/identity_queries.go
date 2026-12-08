package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

var (
	ErrUserNotFound        = errors.New("store: user not found")
	ErrInvalidIdentityData = errors.New("store: invalid identity data")
)

type MembershipRole string

const (
	RoleViewer     MembershipRole = "viewer"
	RoleDeveloper  MembershipRole = "developer"
	RoleMaintainer MembershipRole = "maintainer"
	RoleAdmin      MembershipRole = "admin"
)

// UserCredentials 仅供密码校验读取；禁用状态不等于“账号不存在”。
// 禁止直接记录字段。整体格式化和 JSON 均脱敏，避免诊断或误序列化泄露凭据。
type UserCredentials struct {
	ID           string `json:"-"`
	Username     string `json:"-"`
	PasswordHash string `json:"-"`
	Disabled     bool   `json:"-"`
}

func (UserCredentials) String() string   { return "store.UserCredentials{redacted}" }
func (UserCredentials) GoString() string { return "store.UserCredentials{redacted}" }

// Membership 是指定用户的一条团队成员关系，不包含账号凭据或业务数据。
type Membership struct {
	TenantID   string
	TenantName string
	Role       MembershipRole
}

// UserIdentity 是一次语句快照；Membership 为 nil 表示未加入请求的团队。
// 即使成员关系缺失也保留 Disabled，让认证层能先拒绝禁用账号，不能把它误判为仅无团队权限。
type UserIdentity struct {
	UserID     string
	Username   string
	Disabled   bool
	Membership *Membership
}

// GetUserByUsername 精确读取已规范化的账号；规范化由后续登录/维护入口共用的组件负责。
func (s *Store) GetUserByUsername(ctx context.Context, username string) (UserCredentials, error) {
	const op = "get user by username"
	if !validNormalizedUsername(username) {
		return UserCredentials{}, invalidInput("username")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return UserCredentials{}, storeOpError(ctx, op)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var user UserCredentials
	err := s.pool.QueryRow(opCtx, `
		select id, username, password_hash, disabled from users where username=$1`,
		username,
	).Scan(&user.ID, &user.Username, &user.PasswordHash, &user.Disabled)
	if opCtx.Err() != nil {
		return UserCredentials{}, storeOpError(opCtx, op)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return UserCredentials{}, ErrUserNotFound
	}
	if err != nil {
		return UserCredentials{}, storeOpError(opCtx, op)
	}
	// 这里只守住读出的基本形状；哈希算法、参数或损坏哈希的解析属于密码组件。
	if !validIdentityID(user.ID) || !validNormalizedUsername(user.Username) ||
		strings.TrimSpace(user.PasswordHash) == "" || !validText(user.PasswordHash) {
		return UserCredentials{}, fmt.Errorf("%s: %w", op, ErrInvalidIdentityData)
	}
	return user, nil
}

// ListUserMemberships 用单条查询区分“用户不存在”和“存在但没有成员关系”。
func (s *Store) ListUserMemberships(ctx context.Context, userID string) ([]Membership, error) {
	const op = "list user memberships"
	if !validIdentityID(userID) {
		return nil, invalidInput("user_id")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return nil, storeOpError(ctx, op)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.pool.Query(opCtx, `
		select m.tenant_id, t.name, m.role
		from users u
		left join memberships m on m.user_id=u.id
		left join tenants t on t.id=m.tenant_id
		where u.id=$1
		order by m.tenant_id collate "C"`, userID)
	if err != nil {
		return nil, storeOpError(opCtx, op)
	}
	defer rows.Close()
	memberships := make([]Membership, 0)
	foundUser := false
	for rows.Next() {
		var tenantID, tenantName, role *string
		if err := rows.Scan(&tenantID, &tenantName, &role); err != nil {
			return nil, storeOpError(opCtx, op)
		}
		foundUser = true
		// LEFT JOIN 的全 NULL 行是存在但无团队；部分 NULL 是损坏数据，不能静默跳过。
		member, err := membershipFromColumns(tenantID, tenantName, role)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		if member != nil {
			memberships = append(memberships, *member)
		}
	}
	if rows.Err() != nil || opCtx.Err() != nil {
		return nil, storeOpError(opCtx, op)
	}
	if !foundUser {
		return nil, ErrUserNotFound
	}
	return memberships, nil
}

// GetUserIdentity 同时读取账号状态及指定成员关系；不缓存角色，不把可读取等同于可授权。
func (s *Store) GetUserIdentity(ctx context.Context, userID, tenantID string) (UserIdentity, error) {
	const op = "get user identity"
	if !validIdentityID(userID) {
		return UserIdentity{}, invalidInput("user_id")
	}
	if !validIdentityID(tenantID) {
		return UserIdentity{}, invalidInput("tenant_id")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return UserIdentity{}, storeOpError(ctx, op)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var identity UserIdentity
	var memberTenant, memberName, role *string
	// 团队条件必须在 JOIN 中；放到 WHERE 会过滤掉无成员关系的用户，从而丢失禁用状态。
	err := s.pool.QueryRow(opCtx, `
		select u.id, u.username, u.disabled, m.tenant_id, t.name, m.role
		from users u
		left join memberships m on m.user_id=u.id and m.tenant_id=$2
		left join tenants t on t.id=m.tenant_id
		where u.id=$1`, userID, tenantID,
	).Scan(&identity.UserID, &identity.Username, &identity.Disabled, &memberTenant, &memberName, &role)
	if opCtx.Err() != nil {
		return UserIdentity{}, storeOpError(opCtx, op)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return UserIdentity{}, ErrUserNotFound
	}
	if err != nil {
		return UserIdentity{}, storeOpError(opCtx, op)
	}
	if !validIdentityID(identity.UserID) || !validNormalizedUsername(identity.Username) {
		return UserIdentity{}, fmt.Errorf("%s: %w", op, ErrInvalidIdentityData)
	}
	member, err := membershipFromColumns(memberTenant, memberName, role)
	if err != nil {
		return UserIdentity{}, fmt.Errorf("%s: %w", op, err)
	}
	identity.Membership = member
	return identity, nil
}

func membershipFromColumns(tenantID, tenantName, role *string) (*Membership, error) {
	if tenantID == nil && tenantName == nil && role == nil {
		return nil, nil
	}
	if tenantID == nil || tenantName == nil || role == nil ||
		!validIdentityID(*tenantID) || strings.TrimSpace(*tenantName) == "" || !validText(*tenantName) {
		return nil, ErrInvalidIdentityData
	}
	memberRole := MembershipRole(*role)
	switch memberRole {
	case RoleViewer, RoleDeveloper, RoleMaintainer, RoleAdmin:
	default:
		return nil, ErrInvalidIdentityData
	}
	return &Membership{TenantID: *tenantID, TenantName: *tenantName, Role: memberRole}, nil
}

func validIdentityID(id string) bool {
	// 不修剪有效 ID，避免把带空格的签名身份映射成另一个用户或团队。
	return strings.TrimSpace(id) != "" && validText(id)
}

func validNormalizedUsername(username string) bool {
	// 对应 0004 的可见 ASCII、长度及小写约束，只校验，不改变调用方的查询键。
	if len(username) < 3 || len(username) > 64 {
		return false
	}
	for i := 0; i < len(username); i++ {
		c := username[i]
		if c < '!' || c > '~' || c >= 'A' && c <= 'Z' {
			return false
		}
	}
	return true
}
