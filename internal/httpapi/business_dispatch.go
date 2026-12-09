package httpapi

import "net/http"

// serveAuthenticatedBusiness 在方法检查、认证与角色检查通过后分发业务请求。
//
// 复用门禁创建的 scope：request ID、recorder、结束日志和请求 Context 都唯一，
// 不再为同一请求生成第二个 ID 或写第二条结束日志。
func (h *Handler) serveAuthenticatedBusiness(scope *requestScope, r *http.Request, route routeKind, id string) {
	if h.store == nil {
		scope.state.code = codeAuthorizationNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, "",
			codeAuthorizationNotReady, "business authorization is not ready")
		return
	}

	switch route {
	case routeAgent:
		scope.state.msg = "agent request"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		h.handleAgent(scope, r)
	case routeConversations:
		scope.state.msg = "conversation request"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		h.handleCreateConversation(scope, r)
	case routeMessages:
		if r.Method == http.MethodPost {
			scope.state.msg = "conversation request"
			if !h.prepareAuthenticatedJSON(scope, r) {
				return
			}
			h.handleCreateMessage(scope, r, id)
			return
		}
		scope.state.msg = "messages query"
		if !h.prepareAuthenticatedQuery(scope, r) {
			return
		}
		h.handleQueryMessages(scope, r, id)
	case routeRuns:
		if r.Method == http.MethodPost {
			scope.state.msg = "run request"
			if !h.prepareAuthenticatedJSON(scope, r) {
				return
			}
			h.handleCreateRun(scope, r, id)
			return
		}
		scope.state.msg = "runs query"
		if !h.prepareAuthenticatedQuery(scope, r) {
			return
		}
		h.handleQueryRuns(scope, r, id)
	case routeConversation:
		scope.state.msg = "conversation query"
		if !h.prepareAuthenticatedQuery(scope, r) {
			return
		}
		h.handleQueryConversation(scope, r, id)
	case routeRun:
		scope.state.msg = "run query"
		if !h.prepareAuthenticatedQuery(scope, r) {
			return
		}
		h.handleQueryRun(scope, r, id)
	}
}
