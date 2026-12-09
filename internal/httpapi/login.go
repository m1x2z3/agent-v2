package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"agent-v2/internal/auth"
)

const (
	authRequestTimeout          = 5 * time.Second
	codeInvalidCredentials      = "INVALID_CREDENTIALS"
	codeTenantAccessDenied      = "TENANT_ACCESS_DENIED"
	codePermissionDenied        = "PERMISSION_DENIED"
	codeTenantSelectionRequired = "TENANT_SELECTION_REQUIRED"
	codeLoginRateLimited        = "LOGIN_RATE_LIMITED"
)

type loginService interface {
	Login(context.Context, auth.LoginInput) (auth.LoginResult, error)
}

// RawMessage 区分缺省与显式 null，不能把 null 悄悄变成空字符串。
type loginRequest struct {
	Username json.RawMessage `json:"username"`
	Password json.RawMessage `json:"password"`
	TenantID json.RawMessage `json:"tenant_id"`
}

type authUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type authTenant struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type loginResponse struct {
	RequestID   string     `json:"request_id"`
	AccessToken string     `json:"access_token"`
	TokenType   string     `json:"token_type"`
	ExpiresIn   int64      `json:"expires_in"`
	User        authUser   `json:"user"`
	Tenant      authTenant `json:"tenant"`
	Role        string     `json:"role"`
}

type tenantSelectionResponse struct {
	errorResponse
	Tenants []authTenant `json:"tenants"`
}

func (p loginRequest) input() (auth.LoginInput, *requestProblem) {
	var input auth.LoginInput
	for _, field := range []struct {
		name     string
		raw      json.RawMessage
		required bool
		target   *string
	}{
		{"username", p.Username, true, &input.Username},
		{"password", p.Password, true, &input.Password},
		{"tenant_id", p.TenantID, false, &input.TenantID},
	} {
		if len(field.raw) == 0 {
			if field.required {
				return auth.LoginInput{}, &requestProblem{
					status: http.StatusBadRequest, code: codeInvalidRequest, message: field.name + " is required",
				}
			}
			continue
		}
		if isJSONNull(field.raw) || json.Unmarshal(field.raw, field.target) != nil {
			return auth.LoginInput{}, invalidType(field.name)
		}
	}
	// 不修剪密码或团队 ID；账号规范化和字段约束由登录服务复用同一套规则。
	return input, nil
}

func (h *Handler) serveLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: authRequestTimeout, msg: "login request"})
	defer scope.finish()
	if !ok {
		return
	}
	var payload loginRequest
	consumed, problem := readStrictJSONObject(scope.ctx, scope.recorder.ResponseWriter, r, &payload)
	if problem != nil {
		h.writePersistenceProblem(scope.recorder, r, scope.state, scope.requestID, problem, consumed)
		return
	}
	input, problem := payload.input()
	if problem != nil {
		h.writePersistenceProblem(scope.recorder, r, scope.state, scope.requestID, problem, true)
		return
	}
	result, err := h.login.Login(scope.ctx, input)
	// 即使依赖返回成功或团队选项，也不能在预算耗尽或取消后写出凭证/身份。
	if scope.ctx.Err() != nil {
		err = scope.ctx.Err()
	}
	if err != nil {
		scope.writeAuthenticationError(err, result)
		return
	}
	writeJSON(scope.recorder, http.StatusOK, loginResponse{
		RequestID: scope.requestID, AccessToken: result.AccessToken,
		TokenType: "Bearer", ExpiresIn: int64(auth.TokenLifetime / time.Second),
		User:   authUser{ID: result.UserID, Username: result.Username},
		Tenant: authTenant{ID: result.Membership.TenantID, Name: result.Membership.TenantName},
		Role:   string(result.Membership.Role),
	})
}

// writeAuthenticationError 供两个认证接口共用，不输出底层错误或认证输入。
func (s *requestScope) writeAuthenticationError(err error, result auth.LoginResult) {
	s.state.err = err
	var limit *auth.LoginLimitError
	status, code, message := http.StatusInternalServerError, codeInternalError, "could not authenticate request"
	switch {
	case errors.Is(err, context.DeadlineExceeded), requestDeadlinePassed(s.ctx):
		status, code, message = http.StatusGatewayTimeout, codeRequestTimeout, "the request timed out"
	case errors.Is(err, context.Canceled):
		// 沿用客户端取消时不写响应的约定，结束日志 status 保持 0。
		s.state.code = codeRequestCanceled
		return
	case errors.Is(err, auth.ErrInvalidUsername), errors.Is(err, auth.ErrInvalidPassword),
		errors.Is(err, auth.ErrInvalidTenantID):
		status, code, message = http.StatusBadRequest, codeInvalidRequest, "invalid login input"
	case errors.Is(err, auth.ErrInvalidCredentials):
		status, code, message = http.StatusUnauthorized, codeInvalidCredentials, "invalid credentials"
	case errors.Is(err, auth.ErrUnauthenticated):
		s.recorder.Header().Set("WWW-Authenticate", "Bearer")
		status, code, message = http.StatusUnauthorized, codeUnauthenticated, "authentication required"
	case errors.Is(err, auth.ErrTenantAccessDenied):
		status, code, message = http.StatusForbidden, codeTenantAccessDenied, "tenant access denied"
	case errors.Is(err, auth.ErrPermissionDenied):
		status, code, message = http.StatusForbidden, codePermissionDenied, "permission denied"
	case errors.Is(err, auth.ErrTenantSelectionRequired):
		// 显式挑选本人团队字段，绝不将内部结果或错误直接序列化。
		s.state.code = codeTenantSelectionRequired
		tenants := make([]authTenant, len(result.Tenants))
		for i, member := range result.Tenants {
			tenants[i] = authTenant{ID: member.TenantID, Name: member.TenantName}
		}
		writeJSON(s.recorder, http.StatusConflict, tenantSelectionResponse{
			errorResponse: errorResponse{
				RequestID: s.requestID,
				Error:     errorDetail{Code: codeTenantSelectionRequired, Message: "select a tenant"},
			},
			Tenants: tenants,
		})
		return
	case errors.As(err, &limit):
		s.recorder.Header().Set("Retry-After", strconv.Itoa(limit.RetryAfter))
		status, code, message = http.StatusTooManyRequests, codeLoginRateLimited, "login rate limited"
	}
	s.state.code = code
	writeError(s.recorder, status, s.requestID, "", code, message)
}
