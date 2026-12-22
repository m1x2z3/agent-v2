package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/tool"
)

const codeAuthorizationNotReady = "AUTHORIZATION_NOT_READY"

// NewAuthenticationHandler 装配生产入口：认证服务、业务 Store、成员 Store 与可选 Agent。
// agentRunner 为 nil 表示模型未配置，认证与查询能力仍可用。
func NewAuthenticationHandler(
	login loginService,
	identity identityService,
	persistence persistenceStore,
	members teamMemberStore,
	approvals approvalStore,
	approvalDecisions approvalDecisionRunner,
	agentRunner *agent.Agent,
	logger *slog.Logger,
	config HandlerConfig,
) (http.Handler, error) {
	if login == nil || identity == nil {
		return nil, errors.New("httpapi: authentication services must not be nil")
	}
	if members == nil {
		return nil, errors.New("httpapi: team member store must not be nil")
	}
	if approvals == nil {
		return nil, errors.New("httpapi: approval store must not be nil")
	}
	if approvalDecisions == nil {
		return nil, errors.New("httpapi: approval decision runner must not be nil")
	}
	h, err := newHandler(agentRunner, persistence, logger, config)
	if err != nil {
		return nil, err
	}
	h.login = login
	h.identity = identity
	h.members = members
	h.approvals = approvals
	h.approvalDecisions = approvalDecisions
	// 只有持久化 Store 具备草拟能力时才装配，必须复用认证所用的同一身份服务。
	if _, enabled := persistence.(issueDraftRunStore); enabled {
		rechecker, ok := identity.(tool.IdentityRechecker)
		if !ok {
			return nil, errors.New("httpapi: issue workflow requires identity recheck")
		}
		h.issueRechecker = rechecker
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
	route, routeID := routeForPath(r.URL.Path)
	// 登录需要读取 body，必须在“不消费 body”的业务门禁之前单独分发。
	// 业务请求另走下方认证分发，不重复创建请求 scope。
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

	// 业务路径先完成方法检查、认证与角色检查，然后复用同一个 scope 进入业务。
	scope, authorized := h.beginBusinessAuthorization(w, r, route)
	defer scope.finish()
	if !authorized {
		return
	}
	h.serveAuthenticatedBusiness(scope, r, route, routeID)
}

// beginBusinessAuthorization 是业务路径共用的认证前置流程：
// 方法检查 -> 认证 -> 角色检查。通过后返回已认证的 scope，由调用方进入业务或门禁；
// 任一失败都已写出稳定响应，调用方直接返回。
func (h *Handler) beginBusinessAuthorization(w http.ResponseWriter, r *http.Request, route routeKind) (*requestScope, bool) {
	scope := &requestScope{
		handler: h, recorder: &statusRecorder{ResponseWriter: w},
		state: &requestLog{msg: "business authorization"}, start: time.Now(),
	}
	requestID, err := h.newRequestID()
	if err != nil {
		closeUnreadBody(scope.recorder, r)
		scope.state.code = codeInternalError
		writeError(scope.recorder, http.StatusInternalServerError, "", "", codeInternalError, "could not generate request id")
		return scope, false
	}
	scope.requestID = requestID
	scope.state.requestID = requestID
	scope.recorder.Header().Set(requestIDHeader, requestID)
	scope.ctx = r.Context()

	// 独立门禁组件没有认证依赖时保持原有 503 行为，不进入业务分发。
	if h.identity == nil {
		closeUnreadBody(scope.recorder, r)
		scope.state.code = codeAuthorizationNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, requestID, "",
			codeAuthorizationNotReady, "business authorization is not ready")
		return scope, false
	}

	allow, operation, methodOK := businessRouteOperation(route, r.Method)
	if !methodOK {
		closeUnreadBody(scope.recorder, r)
		scope.recorder.Header().Set("Allow", allow)
		scope.state.code = codeMethodNotAllowed
		writeError(scope.recorder, http.StatusMethodNotAllowed, requestID, "", codeMethodNotAllowed, "method not allowed")
		return scope, false
	}

	// 方法检查后立即建立唯一预算，认证、正文读取和业务共享剩余时间。
	timeout := h.config.PersistenceTimeout
	if route == routeAgent || (route == routeRuns && r.Method == http.MethodPost) {
		timeout = h.config.AgentRequestTimeout
	}
	scope.ctx, scope.cancel = context.WithDeadline(r.Context(), scope.start.Add(timeout))

	token, err := bearerToken(r.Header)
	if err != nil {
		closeUnreadBody(scope.recorder, r)
		scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
		scope.state.code = codeUnauthenticated
		writeError(scope.recorder, http.StatusUnauthorized, requestID, "", codeUnauthenticated, "authentication required")
		return scope, false
	}

	// 认证查询只使用父级剩余预算（内部最多 5 秒），不重置整请求时间。
	identity, err := h.identity.Authenticate(scope.ctx, token)
	if err != nil {
		closeUnreadBody(scope.recorder, r)
		// 核对请求只按整请求的状态判断超时和断开。认证查库先耗尽自己的预算时，
		// 即使错误链中有 DeadlineExceeded，也要按局部故障返回 500。
		if route == routeRunReconcile && (scope.ctx.Err() != nil ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			scope.writeReconciliationError(err)
			return scope, false
		}
		scope.writeAuthenticationError(err, auth.LoginResult{})
		return scope, false
	}
	ctx, err := auth.WithIdentity(scope.ctx, identity)
	if err != nil {
		closeUnreadBody(scope.recorder, r)
		scope.writeAuthenticationError(err, auth.LoginResult{})
		return scope, false
	}
	if _, err := auth.Authorize(ctx, operation); err != nil {
		closeUnreadBody(scope.recorder, r)
		scope.writeAuthenticationError(err, auth.LoginResult{})
		return scope, false
	}
	scope.ctx = ctx
	return scope, true
}

// businessRouteOperation 给出业务路径允许的方法和该方法对应的最低权限操作。
// 方法检查先于认证；未知方法返回允许列表，供 405 响应使用。
func businessRouteOperation(route routeKind, method string) (allow string, operation auth.Operation, ok bool) {
	switch route {
	case routeAgent:
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationRunAgent, true
	case routeConversations:
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationCreateConversation, true
	case routeConversation:
		if method != http.MethodGet {
			return http.MethodGet, "", false
		}
		return http.MethodGet, auth.OperationReadConversation, true
	case routeMessages:
		switch method {
		case http.MethodGet:
			return "GET, POST", auth.OperationReadMessages, true
		case http.MethodPost:
			return "GET, POST", auth.OperationAppendMessage, true
		}
		return "GET, POST", "", false
	case routeRuns:
		switch method {
		case http.MethodGet:
			return "GET, POST", auth.OperationReadRun, true
		case http.MethodPost:
			return "GET, POST", auth.OperationCreateRun, true
		}
		return "GET, POST", "", false
	case routeRun:
		if method != http.MethodGet {
			return http.MethodGet, "", false
		}
		return http.MethodGet, auth.OperationReadRun, true
	case routeRunReconcile:
		// 核对可能写入失败终态，不能沿用 Viewer 可用的详情读取权限。
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationReconcileIssueRun, true
	case routeRunCancel:
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationCancelRun, true
	case routeTeamMembers:
		switch method {
		case http.MethodGet:
			return "GET, POST", auth.OperationReadTeamMembers, true
		case http.MethodPost:
			return "GET, POST", auth.OperationManageTeamMembers, true
		}
		return "GET, POST", "", false
	case routeTeamMemberSetRole, routeTeamMemberRemove:
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationManageTeamMembers, true
	case routeApprovals:
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationRequestCreateIssue, true
	case routeApproval:
		if method != http.MethodGet {
			return http.MethodGet, "", false
		}
		return http.MethodGet, auth.OperationReadApproval, true
	case routeApprovalApprove, routeApprovalReject:
		if method != http.MethodPost {
			return http.MethodPost, "", false
		}
		return http.MethodPost, auth.OperationDecideApproval, true
	}
	return "", "", false
}
