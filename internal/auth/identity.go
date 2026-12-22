package auth

import (
	"context"
	"errors"
	"time"

	"agent-v2/internal/store"
)

// 身份查询最多占用 5 秒，同时继承父请求更短的剩余预算。
const identityQueryTimeout = 5 * time.Second

var (
	ErrIdentityService = errors.New("auth: identity service is not initialized")
	ErrUnauthenticated = errors.New("auth: unauthenticated")
	// ErrIdentityOperation 标记验签组件或身份查询的内部故障，不代表权限不足。
	ErrIdentityOperation = errors.New("auth: identity operation failed")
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
	// ExpiresAt 是入口凭证已验证的绝对到期时间；零值只允许本地测试身份，
	// 不能用来签发 MCP 委派凭证。
	ExpiresAt time.Time `json:"-"`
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
	if ctx == nil {
		return CurrentIdentity{}, ErrIdentityContext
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

	// 入口认证与执行中复查共用查库规则，但只有入口认证负责检查原始凭证。
	return s.readCurrentIdentity(ctx, signed.UserID, signed.TenantID, signed.ExpiresAt)
}

// Recheck 仅复查可信 Context 绑定的用户和团队，不接受客户端或模型提供的身份参数。
// 不重新验签、不读取或延长 Token；角色始终以本次数据库结果为准。
func (s *IdentityService) Recheck(ctx context.Context) (CurrentIdentity, error) {
	if s == nil || s.store == nil {
		return CurrentIdentity{}, ErrIdentityService
	}
	if ctx == nil {
		return CurrentIdentity{}, ErrIdentityContext
	}
	if err := ctx.Err(); err != nil {
		return CurrentIdentity{}, err
	}
	trusted, ok := IdentityFromContext(ctx)
	if !ok {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	// 只使用旧快照的身份键，不检查旧角色后提前放行或拒绝；升降级均在本次查询生效。
	// 返回值不修改原 Context，调用方必须使用新身份做后续角色判断，不能继续使用旧快照。
	// 只沿用原 Context 中已验证的到期时间；复查角色不能续期或补默认 1 小时。
	return s.readCurrentIdentity(ctx, trusted.UserID, trusted.Membership.TenantID, trusted.ExpiresAt)
}

// RecheckBoundIdentity 按 Worker 已从数据库锁定的用户和团队复查当前身份。
// 它不读取 Stream 身份字段、不验签、不保存凭证，并把任务期限作为本次后台执行边界。
func (s *IdentityService) RecheckBoundIdentity(ctx context.Context, userID, tenantID string, executionDeadline time.Time) (CurrentIdentity, error) {
	if s == nil || s.store == nil {
		return CurrentIdentity{}, ErrIdentityService
	}
	if ctx == nil {
		return CurrentIdentity{}, ErrIdentityContext
	}
	if err := ctx.Err(); err != nil {
		return CurrentIdentity{}, err
	}
	if executionDeadline.IsZero() {
		return CurrentIdentity{}, ErrInvalidCurrentIdentity
	}
	return s.readCurrentIdentity(ctx, userID, tenantID, executionDeadline)
}

func (s *IdentityService) readCurrentIdentity(ctx context.Context, userID, tenantID string, expiresAt time.Time) (CurrentIdentity, error) {
	// 两条路径均只接受格式有效的身份键；验签依赖返回坏数据时按内部故障拒绝。
	// 不修剪 ID、不切换团队，也不使用 local 或其他成员关系兜底。
	if !validTokenID(userID) || !validTokenID(tenantID) {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: store.ErrInvalidIdentityData}
	}
	queryCtx, cancel := context.WithTimeout(ctx, identityQueryTimeout)
	defer cancel()
	var current store.UserIdentity
	err := queryCtx.Err()
	if err == nil {
		current, err = s.store.GetUserIdentity(queryCtx, userID, tenantID)
	}
	if queryErr := queryCtx.Err(); queryErr != nil {
		// 父请求取消、调用预算耗尽或凭证到期由上层分类，不能误报为查库故障。
		if parentErr := ctx.Err(); parentErr != nil {
			return CurrentIdentity{}, parentErr
		}
		// 仅身份查询自身超时属于内部故障。即使依赖迟到后返回成功，也不交付身份。
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: queryErr}
	}
	if errors.Is(err, store.ErrUserNotFound) {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	if err != nil {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: err}
	}
	// 不把依赖返回的其他用户或团队当成已认证身份，边界不一致按内部故障拒绝。
	if current.UserID != userID {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: store.ErrInvalidIdentityData}
	}
	// 账号禁用优先于成员缺失，避免将已失效账号误判成仅缺少团队权限。
	if current.Disabled {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	if current.Membership == nil {
		return CurrentIdentity{}, ErrTenantAccessDenied
	}
	if current.Membership.TenantID != tenantID {
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: store.ErrInvalidIdentityData}
	}
	// 未知角色属于身份数据损坏，不当成 Viewer，也不伪装成正常的角色不足。
	switch current.Membership.Role {
	case store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
	default:
		return CurrentIdentity{}, &identityOperationError{op: "read identity", cause: store.ErrInvalidIdentityData}
	}
	// 复制成员值，不向外暴露 Store/Fake 的共享指针；不保留或回传原始凭证。
	return CurrentIdentity{
		UserID: current.UserID, Username: current.Username, Membership: *current.Membership,
		ExpiresAt: expiresAt,
	}, nil
}

// 固定操作名用于诊断，原因仅供 errors.Is/As 分类，禁止记录解包后的原始内容。
type identityOperationError struct {
	op    string
	cause error
}

func (e *identityOperationError) Error() string        { return "auth: identity " + e.op + " failed" }
func (e *identityOperationError) GoString() string     { return e.Error() }
func (e *identityOperationError) Unwrap() error        { return e.cause }
func (e *identityOperationError) Is(target error) bool { return target == ErrIdentityOperation }
