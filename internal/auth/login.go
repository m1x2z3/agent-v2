package auth

import (
	"context"
	"errors"

	"agent-v2/internal/store"
)

var (
	ErrLoginService            = errors.New("auth: login service is not initialized")
	ErrInvalidTenantID         = errors.New("auth: invalid tenant id")
	ErrInvalidCredentials      = errors.New("auth: invalid credentials")
	ErrTenantAccessDenied      = errors.New("auth: tenant access denied")
	ErrTenantSelectionRequired = errors.New("auth: tenant selection required")
)

// LoginStore 只读取认证凭据和本人团队，不承担业务资源授权或身份维护。
type LoginStore interface {
	GetUserByUsername(context.Context, string) (store.UserCredentials, error)
	ListUserMemberships(context.Context, string) ([]store.Membership, error)
}

type TokenSigner interface {
	Sign(userID, tenantID string) (string, error)
}

// LoginInput 不允许整体序列化或记录；密码和用户名字段本身仍属于敏感数据。
type LoginInput struct {
	Username string `json:"-"`
	Password string `json:"-"`
	TenantID string `json:"-"`
}

func (LoginInput) String() string   { return "auth.LoginInput{redacted}" }
func (LoginInput) GoString() string { return "auth.LoginInput{redacted}" }

// LoginResult 仅在成功时携带凭证；需要选择团队时只填 Tenants，其余失败为零值。
// HTTP 层须显式构造约定响应，不能直接序列化内部结果或写日志。
type LoginResult struct {
	AccessToken string             `json:"-"`
	UserID      string             `json:"-"`
	Username    string             `json:"-"`
	Membership  store.Membership   `json:"-"`
	Tenants     []store.Membership `json:"-"`
}

func (LoginResult) String() string   { return "auth.LoginResult{redacted}" }
func (LoginResult) GoString() string { return "auth.LoginResult{redacted}" }

// LoginService 构造后只读依赖；所有请求共用同一保护组件，不为每次登录重置额度。
type LoginService struct {
	store          LoginStore
	tokens         TokenSigner
	guard          *LoginGuard
	verifyPassword func(password, encoded string) (bool, error)
}

func (*LoginService) String() string   { return "auth.LoginService{redacted}" }
func (*LoginService) GoString() string { return "auth.LoginService{redacted}" }

func NewLoginService(s LoginStore, tokens TokenSigner, guard *LoginGuard) (*LoginService, error) {
	if s == nil || tokens == nil || guard == nil {
		return nil, ErrLoginService
	}
	return &LoginService{
		store: s, tokens: tokens, guard: guard, verifyPassword: VerifyPassword,
	}, nil
}

func (s *LoginService) Login(ctx context.Context, input LoginInput) (LoginResult, error) {
	if s == nil || s.store == nil || s.tokens == nil || s.guard == nil || s.verifyPassword == nil {
		return LoginResult{}, ErrLoginService
	}
	if err := ctx.Err(); err != nil {
		return LoginResult{}, err
	}
	username, err := NormalizeUsername(input.Username)
	if err != nil {
		return LoginResult{}, err
	}
	if err := ValidatePassword(input.Password); err != nil {
		return LoginResult{}, err
	}
	if input.TenantID != "" && !validTokenID(input.TenantID) {
		return LoginResult{}, ErrInvalidTenantID
	}
	release, err := s.guard.Acquire(ctx, username)
	if err != nil {
		return LoginResult{}, err
	}
	// 包括错误、取消、团队待选择等所有返回路径；密码计算未结束不会归还名额。
	defer release()

	if err := ctx.Err(); err != nil {
		return LoginResult{}, err
	}
	user, err := s.store.GetUserByUsername(ctx, username)
	if ctx.Err() != nil {
		return LoginResult{}, ctx.Err()
	}
	missing := errors.Is(err, store.ErrUserNotFound)
	if err != nil && !missing {
		return LoginResult{}, &loginOperationError{op: "read credentials", cause: err}
	}
	encoded := user.PasswordHash
	if missing {
		// 不存在的账号也做等参数哈希计算，但占位比较结果永远不能授予身份。
		encoded = placeholderPasswordHash
	}
	if err := ctx.Err(); err != nil {
		return LoginResult{}, err
	}
	matched, err := s.verifyPassword(input.Password, encoded)
	if ctx.Err() != nil {
		return LoginResult{}, ctx.Err()
	}
	if err != nil {
		// 损坏哈希是内部数据故障，不应被掩盖成用户输错密码。
		return LoginResult{}, &loginOperationError{op: "verify password", cause: err}
	}
	if missing || user.Disabled || !matched {
		return LoginResult{}, ErrInvalidCredentials
	}

	// 只有密码验证成功且账号未禁用才读取团队，防止未经认证枚举成员关系。
	memberships, err := s.store.ListUserMemberships(ctx, user.ID)
	if ctx.Err() != nil {
		return LoginResult{}, ctx.Err()
	}
	if errors.Is(err, store.ErrUserNotFound) {
		// 两次查询之间账号可能被删除；不能继续使用先前读到的凭据签发。
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, &loginOperationError{op: "list memberships", cause: err}
	}
	member, err := selectLoginMembership(memberships, input.TenantID)
	if errors.Is(err, ErrTenantSelectionRequired) {
		// 复制选项，避免结果与 Store/Fake 的共享切片互相修改；此分支不签发。
		return LoginResult{Tenants: append([]store.Membership(nil), memberships...)}, err
	}
	if err != nil {
		return LoginResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return LoginResult{}, err
	}
	token, err := s.tokens.Sign(user.ID, member.TenantID)
	if ctx.Err() != nil {
		// 签发本身不接收 Context；若期间取消，丢弃凭证而不是返回部分成功。
		return LoginResult{}, ctx.Err()
	}
	if err != nil {
		return LoginResult{}, &loginOperationError{op: "sign token", cause: err}
	}
	return LoginResult{
		AccessToken: token, UserID: user.ID, Username: username, Membership: member,
	}, nil
}

func selectLoginMembership(memberships []store.Membership, tenantID string) (store.Membership, error) {
	if len(memberships) == 0 {
		return store.Membership{}, ErrTenantAccessDenied
	}
	if tenantID == "" {
		if len(memberships) > 1 {
			return store.Membership{}, ErrTenantSelectionRequired
		}
		return memberships[0], nil
	}
	// 精确匹配，不把带空格的 ID 映射到另一个团队，也不查询其他团队是否存在。
	for _, member := range memberships {
		if member.TenantID == tenantID {
			return member, nil
		}
	}
	return store.Membership{}, ErrTenantAccessDenied
}

// 错误文本只包含固定操作名；保留原因供 errors.Is/As 分类，禁止记录解包后的值。
type loginOperationError struct {
	op    string
	cause error
}

func (e *loginOperationError) Error() string    { return "auth: login " + e.op + " failed" }
func (e *loginOperationError) GoString() string { return e.Error() }
func (e *loginOperationError) Unwrap() error    { return e.cause }
