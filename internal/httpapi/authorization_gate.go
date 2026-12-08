package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"
)

const codeAuthorizationNotReady = "AUTHORIZATION_NOT_READY"

// NewAuthenticationHandler 必须装配两种认证服务，不能注入 Agent 或业务 Store。
func NewAuthenticationHandler(login loginService, identity identityService, logger *slog.Logger) (http.Handler, error) {
	if login == nil || identity == nil {
		return nil, errors.New("httpapi: authentication services must not be nil")
	}
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		login: login, identity: identity, logger: logger, newRequestID: newRequestID,
		// 复用 GET 公共流程的预算字段；旧业务 Handler 的配置不受影响。
		config: HandlerConfig{PersistenceTimeout: authRequestTimeout},
	}
	return http.HandlerFunc(h.serveRestrictedHTTP), nil
}

// NewRestrictedHandler 保留仅健康检查开放的独立门禁组件，供既有回归使用。
//
// 不接收业务依赖或放行开关，只保留日志与请求 ID；旧业务 Handler 仍可独立做组件测试，
// 生产固定使用必须装配认证依赖的 NewAuthenticationHandler，不用本函数绕过配置检查。
func NewRestrictedHandler(logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{logger: logger, newRequestID: newRequestID}
	return http.HandlerFunc(h.serveRestrictedHTTP)
}

func (h *Handler) serveRestrictedHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	route, _ := routeForPath(r.URL.Path)
	// 登录需要读取 body，必须在“不消费 body”的业务门禁之前单独分发。
	// 该入口从不调用原业务 ServeHTTP，认证成功也不能提前放行未隔离的业务。
	if route == routeLogin && h.login != nil {
		h.serveLogin(w, r)
		return
	}
	if route == routeIdentity && h.identity != nil {
		h.serveIdentity(w, r)
		return
	}
	// 所有早返回路径都不消费请求体；先禁止自动 drain，避免慢客户端拖住拒绝响应。
	closeUnreadBody(w, r)
	switch route {
	case routeHealth:
		h.serveHealth(w, r)
		return
	case routeUnknown, routeLogin, routeIdentity:
		writeError(w, http.StatusNotFound, "", "", codeNotFound, "route not found")
		return
	}

	// 已注册的业务路径先于方法、参数、模型配置和数据库检查被拒绝。
	// 只生成关联 ID 和一条结束日志，不记录路径中的资源 ID、请求头或 body。
	scope := &requestScope{
		handler: h, recorder: &statusRecorder{ResponseWriter: w},
		state: &requestLog{msg: "authorization gate"}, start: time.Now(),
	}
	defer scope.finish()
	requestID, err := h.newRequestID()
	if err != nil {
		scope.state.code = codeInternalError
		writeError(scope.recorder, http.StatusInternalServerError, "", "", codeInternalError, "could not generate request id")
		return
	}
	scope.state.requestID = requestID
	scope.state.code = codeAuthorizationNotReady
	writeError(scope.recorder, http.StatusServiceUnavailable, requestID, "", codeAuthorizationNotReady, "business authorization is not ready")
}
