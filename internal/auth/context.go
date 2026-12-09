package auth

import (
	"context"
	"errors"
)

var (
	ErrIdentityContext        = errors.New("auth: identity context must not be nil")
	ErrInvalidCurrentIdentity = errors.New("auth: current identity is invalid")
)

// 私有类型键只由本包读写，外部字符串键或请求字段不能冒充可信身份。
type authenticatedIdentityKey struct{}

// WithIdentity 传递已经通过验签和当前身份查询的结果，本函数本身不执行认证。
// 仅供可信入口在认证成功后调用，不能把客户端或模型提交的身份直接传入。
func WithIdentity(ctx context.Context, identity CurrentIdentity) (context.Context, error) {
	if ctx == nil {
		return nil, ErrIdentityContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 沿用签名身份的格式与长度边界，只检查、不修剪，避免绑定到另一个用户或团队。
	if !validTokenID(identity.UserID) || !validTokenID(identity.Membership.TenantID) {
		return nil, ErrInvalidCurrentIdentity
	}
	// CurrentIdentity 及其 Membership 都是值；不保存原 Token 或可变成员指针。
	// 派生 Context 继承父级取消和截止时间，也覆盖父级已有身份而不修改父级。
	return context.WithValue(ctx, authenticatedIdentityKey{}, identity), nil
}

// IdentityFromContext 返回身份快照的副本；缺少或损坏的身份不回退到 local。
// 这里只取身份，不证明角色仍有效，也不代替取消检查、业务授权或资源归属校验。
func IdentityFromContext(ctx context.Context) (CurrentIdentity, bool) {
	if ctx == nil {
		return CurrentIdentity{}, false
	}
	identity, ok := ctx.Value(authenticatedIdentityKey{}).(CurrentIdentity)
	if !ok || !validTokenID(identity.UserID) || !validTokenID(identity.Membership.TenantID) {
		return CurrentIdentity{}, false
	}
	return identity, true
}
