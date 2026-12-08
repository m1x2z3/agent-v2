package auth

import (
	"context"
	"errors"

	"agent-v2/internal/store"
)

var (
	ErrIdentityService = errors.New("auth: identity service is not initialized")
	ErrUnauthenticated = errors.New("auth: unauthenticated")
)

type TokenVerifier interface {
	Verify(token string) (TokenIdentity, error)
}

// IdentityStore 在一次查询快照中返回账号状态和指定团队的当前成员关系。
type IdentityStore interface {
	GetUserIdentity(context.Context, string, string) (store.UserIdentity, error)
}

// CurrentIdentity 只保存本次检查通过的身份，不含凭证，也不表示拥有全部业务权限。
// HTTP 必须显式构造响应；整体格式化和 JSON 脱敏不能替代对单独字段的保护。
type CurrentIdentity struct {
	UserID     string           `json:"-"`
	Username   string           `json:"-"`
	Membership store.Membership `json:"-"`
}

func (CurrentIdentity) String() string   { return "auth.CurrentIdentity{redacted}" }
func (CurrentIdentity) GoString() string { return "auth.CurrentIdentity{redacted}" }

// IdentityService 构造后只读依赖，不缓存用户、成员或角色，也不保存原始 Token。
type IdentityService struct {
	store  IdentityStore
	tokens TokenVerifier
}

func (*IdentityService) String() string   { return "auth.IdentityService{redacted}" }
func (*IdentityService) GoString() string { return "auth.IdentityService{redacted}" }

func NewIdentityService(s IdentityStore, tokens TokenVerifier) (*IdentityService, error) {
	if s == nil || tokens == nil {
		return nil, ErrIdentityService
	}
	return &IdentityService{store: s, tokens: tokens}, nil
}

// Authenticate 先确认凭证可信，再确认当前账号和成员仍有效；不从普通请求字段获取身份。
// 返回值是一次检查快照，权限变化在下一次检查生效，不中断已经开始的业务。
func (s *IdentityService) Authenticate(ctx context.Context, token string) (CurrentIdentity, error) {
	if s == nil || s.store == nil || s.tokens == nil {
		return CurrentIdentity{}, ErrIdentityService
	}
	if err := ctx.Err(); err != nil {
		return CurrentIdentity{}, err
	}
	signed, err := s.tokens.Verify(token)
	if ctx.Err() != nil {
		return CurrentIdentity{}, ctx.Err()
	}
	if errors.Is(err, ErrInvalidToken) {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	if err != nil {
		// 配置或验签组件故障是内部问题，不能伪装成客户端凭证无效。
		return CurrentIdentity{}, &identityOperationError{op: "verify token", cause: err}
	}

	// 只使用签名身份作为查询条件；角色从数据库读取，不沿用登录时的快照。
	current, err := s.store.GetUserIdentity(ctx, signed.UserID, signed.TenantID)
	if ctx.Err() != nil {
		return CurrentIdentity{}, ctx.Err()
	}
	if errors.Is(err, store.ErrUserNotFound) {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	if err != nil {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: err}
	}
	// 不把依赖返回的其他用户或团队当成已认证身份，边界不一致按内部故障拒绝。
	if current.UserID != signed.UserID {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: store.ErrInvalidIdentityData}
	}
	// 账号禁用优先于成员缺失，避免将已失效账号误判成仅缺少团队权限。
	if current.Disabled {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	if current.Membership == nil {
		return CurrentIdentity{}, ErrTenantAccessDenied
	}
	if current.Membership.TenantID != signed.TenantID {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: store.ErrInvalidIdentityData}
	}
	// 复制成员值，不向外暴露 Store/Fake 的共享指针；不保留或回传原始凭证。
	return CurrentIdentity{
		UserID: current.UserID, Username: current.Username, Membership: *current.Membership,
	}, nil
}

// 固定操作名用于诊断，原因仅供 errors.Is/As 分类，禁止记录解包后的原始内容。
type identityOperationError struct {
	op    string
	cause error
}

func (e *identityOperationError) Error() string    { return "auth: identity " + e.op + " failed" }
func (e *identityOperationError) GoString() string { return e.Error() }
func (e *identityOperationError) Unwrap() error    { return e.cause }
