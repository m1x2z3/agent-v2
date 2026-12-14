package auth

import (
	"context"
	"errors"
	"time"
)

// ErrMCPDelegation 表示委派组件未初始化。
var ErrMCPDelegation = errors.New("auth: MCP delegation is not initialized")

// MCPDelegatedToken 只交给本次 MCP Client 调用；凭证和绝对到期时间都不落库。
type MCPDelegatedToken struct {
	AccessToken string    `json:"-"`
	ExpiresAt   time.Time `json:"-"`
}

func (MCPDelegatedToken) String() string   { return "auth.MCPDelegatedToken{redacted}" }
func (MCPDelegatedToken) GoString() string { return "auth.MCPDelegatedToken{redacted}" }

// MCPDelegation 从可信 Context 重新确认身份，再按原登录凭证的绝对期限签发 MCP Token。
// 它不接受用户、团队、角色或 Token 参数，不能被模型或普通请求字段直接调用。
type MCPDelegation struct {
	identity     *IdentityService
	tokenManager *MCPTokenManager
}

func NewMCPDelegation(identity *IdentityService, tokenManager *MCPTokenManager) (*MCPDelegation, error) {
	if identity == nil || tokenManager == nil {
		return nil, ErrMCPDelegation
	}
	return &MCPDelegation{identity: identity, tokenManager: tokenManager}, nil
}

// DelegateTool 为一次固定 MCP 工具调用签发专用凭证。
// operation 必须是本阶段四个只读操作之一；它不是模型参数，也不改变 Token 声明。
// 流程：检查登录期限 -> 查库复查当前身份 -> 再次校验剩余期限 -> 重新授权 ->
// 用同一 now 按 min(now+5m, 原登录 exp) 签发。任何失败都不返回部分凭证。
func (d *MCPDelegation) DelegateTool(ctx context.Context, operation Operation) (MCPDelegatedToken, error) {
	if d == nil || d.identity == nil || !d.tokenManager.ready() {
		return MCPDelegatedToken{}, ErrMCPDelegation
	}
	if !delegatableMCPOperation(operation) {
		return MCPDelegatedToken{}, ErrMCPDelegation
	}
	if ctx == nil {
		return MCPDelegatedToken{}, ErrIdentityContext
	}
	if err := ctx.Err(); err != nil {
		return MCPDelegatedToken{}, err
	}

	// 不为已经无法委派的身份查询数据库。复查可能跨秒，签发时仍须重新取时。
	trusted, ok := IdentityFromContext(ctx)
	if !ok || trusted.ExpiresAt.Sub(d.tokenManager.now()) < time.Second {
		return MCPDelegatedToken{}, ErrUnauthenticated
	}
	identity, err := d.identity.Recheck(ctx)
	if err != nil {
		return MCPDelegatedToken{}, err
	}
	if err := ctx.Err(); err != nil {
		return MCPDelegatedToken{}, err
	}

	// 到期时间只能来自已验证的入口凭证；缺失、已过期或不足 1 秒都不能出站。
	now := d.tokenManager.now()
	if identity.ExpiresAt.IsZero() || !identity.ExpiresAt.After(now) ||
		identity.ExpiresAt.Sub(now) < time.Second {
		return MCPDelegatedToken{}, ErrUnauthenticated
	}

	// 使用本次查询到的新身份做角色判断；旧 Context 里的角色不能作为授权依据。
	rechecked, err := WithIdentity(ctx, identity)
	if err != nil {
		return MCPDelegatedToken{}, err
	}
	if _, err := Authorize(rechecked, operation); err != nil {
		return MCPDelegatedToken{}, err
	}
	if err := ctx.Err(); err != nil {
		return MCPDelegatedToken{}, err
	}

	token, expiresAt, err := d.tokenManager.signUntil(identity.UserID, identity.Membership.TenantID, now, identity.ExpiresAt)
	if err != nil {
		return MCPDelegatedToken{}, err
	}
	// 签发后父请求可能已经取消；不把已生成但已失去调用窗口的凭证交给上层。
	if err := ctx.Err(); err != nil {
		return MCPDelegatedToken{}, err
	}
	return MCPDelegatedToken{AccessToken: token, ExpiresAt: expiresAt}, nil
}

// DelegateGetIssue 保留第二阶段调用入口；新 Client 按工具选择 DelegateTool。
func (d *MCPDelegation) DelegateGetIssue(ctx context.Context) (MCPDelegatedToken, error) {
	return d.DelegateTool(ctx, OperationGetIssue)
}

// delegatableMCPOperation 只接受本阶段四个固定只读工具操作；
// 其他 Operation（包括运行 Agent、导入、种子、团队管理）一律拒绝。
func delegatableMCPOperation(operation Operation) bool {
	switch operation {
	case OperationSearchDocuments, OperationGetIssue, OperationListRecentCommits, OperationSearchErrorLogs:
		return true
	default:
		return false
	}
}
