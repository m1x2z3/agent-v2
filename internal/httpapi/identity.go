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
	// 本接口认证后直接返回身份，不需要跨层传递；只使用本次验签和查库的结果。
	scope.writeIdentity(identity)
}

// 响应步骤显式接收认证结果，不从请求参数或已有 Context 中读取身份。
func (s *requestScope) writeIdentity(identity auth.CurrentIdentity) {
	if err := s.ctx.Err(); err != nil {
		s.writeAuthenticationError(err, auth.LoginResult{})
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
