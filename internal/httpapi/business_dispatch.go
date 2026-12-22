package httpapi

import (
	"net/http"

	"agent-v2/internal/store"
)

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
			// 只有已完成认证和角色检查的生产请求才能获得挂单能力。
			drafts, _ := h.store.(issueDraftRunStore)
			h.handleCreateRun(scope, r, id, drafts)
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
	case routeRunReconcile:
		// 复用认证时建立的持久化预算，核对不依赖模型或审批恢复流程。
		scope.state.msg = "run reconciliation"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		h.handleReconcileIssueRun(scope, r, id)
	case routeRunCancel:
		scope.state.msg = "run cancellation"
		h.handleCancelRun(scope, r, id)
	case routeTeamMembers:
		if r.Method == http.MethodGet {
			scope.state.msg = "team members query"
			if !h.prepareAuthenticatedQuery(scope, r) {
				return
			}
			h.handleListTeamMembers(scope, r)
			return
		}
		scope.state.msg = "team member add"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		h.handleAddTeamMember(scope, r)
	case routeApprovals:
		scope.state.msg = "approval create"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		h.serveCreateApproval(scope, r)
	case routeApproval:
		scope.state.msg = "approval query"
		if !h.prepareAuthenticatedQuery(scope, r) {
			return
		}
		h.serveGetApproval(scope, r, id)
	case routeApprovalApprove, routeApprovalReject:
		scope.state.msg = "approval decision"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		decision := store.ApprovalStatusApproved
		if route == routeApprovalReject {
			decision = store.ApprovalStatusRejected
		}
		h.serveDecideApproval(scope, r, id, decision)
	case routeTeamMemberSetRole, routeTeamMemberRemove:
		scope.state.msg = "team member change"
		if !h.prepareAuthenticatedJSON(scope, r) {
			return
		}
		if route == routeTeamMemberSetRole {
			h.handleSetTeamMemberRole(scope, r)
			return
		}
		h.handleRemoveTeamMember(scope, r)
	}
}
