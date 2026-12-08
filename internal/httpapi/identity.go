package httpapi

import (
	"context"
	"net/http"
	"strings"

	"agent-v2/internal/auth"
)

const codeUnauthenticated = "UNAUTHENTICATED"

type identityService interface {
	Authenticate(context.Context, string) (auth.CurrentIdentity, error)
}

// 私有类型键避免与外部中间件的字符串键冲突；这里只存已认证身份，不存原 Token。
type authenticatedIdentityKey struct{}

func identityFromContext(ctx context.Context) (auth.CurrentIdentity, bool) {
	identity, ok := ctx.Value(authenticatedIdentityKey{}).(auth.CurrentIdentity)
	return identity, ok
}

type identityResponse struct {
	RequestID string     `json:"request_id"`
	User      authUser   `json:"user"`
	Tenant    authTenant `json:"tenant"`
	Role      string     `json:"role"`
}

func (h *Handler) serveIdentity(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.beginQueryRequest(w, r, "identity request", http.MethodGet)
	defer scope.finish()
	if !ok {
		return
	}
	if err := scope.ctx.Err(); err != nil {
		scope.writeAuthenticationError(err, auth.LoginResult{})
		return
	}
	token, err := bearerToken(r.Header)
	if err != nil {
		scope.writeAuthenticationError(err, auth.LoginResult{})
		return
	}
	identity, err := h.identity.Authenticate(scope.ctx, token)
	if scope.ctx.Err() != nil {
		err = scope.ctx.Err()
	}
	if err != nil {
		scope.writeAuthenticationError(err, auth.LoginResult{})
		return
	}
	// 仅在本次认证成功后覆盖私有身份键，调用方已有 Context 不能替代验签和查库。
	r = r.WithContext(context.WithValue(scope.ctx, authenticatedIdentityKey{}, identity))
	scope.writeIdentity(r)
}

// 响应步骤只读取可信 Context，不从查询参数、请求头或 Cookie 拼装用户/团队。
func (s *requestScope) writeIdentity(r *http.Request) {
	if err := r.Context().Err(); err != nil {
		s.writeAuthenticationError(err, auth.LoginResult{})
		return
	}
	identity, ok := identityFromContext(r.Context())
	if !ok {
		// 缺少身份说明内部调用链未完成认证，必须拒绝，不能回退到外部身份字段。
		s.writeAuthenticationError(auth.ErrIdentityService, auth.LoginResult{})
		return
	}
	writeJSON(s.recorder, http.StatusOK, identityResponse{
		RequestID: s.requestID,
		User:      authUser{ID: identity.UserID, Username: identity.Username},
		Tenant:    authTenant{ID: identity.Membership.TenantID, Name: identity.Membership.TenantName},
		Role:      string(identity.Membership.Role),
	})
}

func bearerToken(header http.Header) (string, error) {
	var value string
	count := 0
	// HTTP 解析器通常规范化键名；这里也拒绝直接构造 Header 时的不同大小写重复键。
	for name, values := range header {
		if !strings.EqualFold(name, "Authorization") {
			continue
		}
		if count != 0 || len(values) != 1 {
			return "", auth.ErrUnauthenticated
		}
		count++
		value = values[0]
	}
	if count != 1 || len(value) > len("Bearer ")+auth.MaxTokenBytes {
		return "", auth.ErrUnauthenticated
	}
	scheme, token, found := strings.Cut(value, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", auth.ErrUnauthenticated
	}
	// 不修剪 Token；额外空白、合并多个凭证、换行或填充字符均明确拒绝。
	// 这里只检查传输形式，签名、字段和时间检查仍由 TokenManager 完成。
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return "", auth.ErrUnauthenticated
		}
	}
	return token, nil
}
