// Package mcpserver 提供独立 MCP Server 的 HTTP 边界与协议适配。
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"agent-v2/internal/auth"
)

const (
	codeUnauthenticated = "UNAUTHENTICATED"
	codeTenantDenied    = "TENANT_ACCESS_DENIED"
	codeInternalError   = "INTERNAL_ERROR"
	codeRequestTimeout  = "REQUEST_TIMEOUT"
)

// BearerAuth 只负责 MCP 请求的入口认证；每个请求都重新验签并查询当前身份。
// 它不缓存角色，也不把 Token 或身份写入日志。
type BearerAuth struct {
	identity *auth.IdentityService
}

// NewBearerAuth 要求显式注入已使用 MCP 专用 TokenManager 构造的 IdentityService。
// API 服务的 IdentityService 不能复用到 MCP 入口，否则会接受错误的凭证代际。
func NewBearerAuth(identity *auth.IdentityService) (*BearerAuth, error) {
	if identity == nil {
		return nil, errors.New("mcpserver: identity service must not be nil")
	}
	return &BearerAuth{identity: identity}, nil
}

// Middleware 验证 Authorization 后把 CurrentIdentity 写入请求 Context。
// 认证失败在进入 MCP 协议处理前返回稳定错误；不读取 Cookie、查询参数或请求正文。
func (a *BearerAuth) Middleware(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeAuthError(w, http.StatusInternalServerError, codeInternalError, "internal error")
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, err := bearerToken(r.Header)
		if err != nil {
			a.writeFailure(w, r, err)
			return
		}
		identity, err := a.identity.Authenticate(r.Context(), token)
		if err != nil {
			a.writeFailure(w, r, err)
			return
		}
		// 身份查询可能耗时；查询结束后凭证可能已经到期，不能继续进入 SDK。
		if identity.ExpiresAt.IsZero() || !identity.ExpiresAt.After(time.Now()) {
			a.writeFailure(w, r, auth.ErrUnauthenticated)
			return
		}
		ctx, cancel := tightenRequestLifetime(r.Context(), w, identity.ExpiresAt)
		defer cancel()
		ctx, err = auth.WithIdentity(ctx, identity)
		if err != nil {
			a.writeFailure(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *BearerAuth) writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(r.Context().Err(), context.Canceled) {
		// 客户端取消沿用不写响应的行为，结束日志由上层决定。
		return
	}
	if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		writeAuthError(w, http.StatusGatewayTimeout, codeRequestTimeout, "request timed out")
		return
	}
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		writeAuthError(w, http.StatusUnauthorized, codeUnauthenticated, "authentication required")
	case errors.Is(err, auth.ErrTenantAccessDenied):
		writeAuthError(w, http.StatusForbidden, codeTenantDenied, "tenant access denied")
	default:
		// 配置、验签组件和数据库故障不能伪装成凭证无效，也不回显原始错误。
		writeAuthError(w, http.StatusInternalServerError, codeInternalError, "internal error")
	}
}

func writeAuthError(w http.ResponseWriter, status int, code, message string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// bearerToken 严格解析单个 Bearer 头；行为与 API 入口一致，但不接受空格、换行或合并凭证。
func bearerToken(header http.Header) (string, error) {
	var value string
	count := 0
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
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return "", auth.ErrUnauthenticated
		}
	}
	return token, nil
}
