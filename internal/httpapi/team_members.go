package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"agent-v2/internal/store"
)

const (
	codeUserNotAvailable        = "USER_NOT_AVAILABLE"
	codeMembershipExists        = "MEMBERSHIP_EXISTS"
	codeMembershipNotFound      = "MEMBERSHIP_NOT_FOUND"
	codeSelfMembershipForbidden = "SELF_MEMBERSHIP_CHANGE_FORBIDDEN"
	codeMembershipCommitUnknown = "MEMBERSHIP_COMMIT_UNKNOWN"
	maxTeamMemberHTTPIDBytes    = 4096
	defaultTeamMemberPageLimit  = 20
	maxTeamMemberPageLimit      = 100
)

// teamMemberStore 是 HTTP 层需要的最小团队成员能力，必须显式注入。
type teamMemberStore interface {
	ListTeamMembers(context.Context, store.ListTeamMembersParams) (store.TeamMemberPage, error)
	AddTeamMember(context.Context, store.AddTeamMemberParams) (store.TeamMember, error)
	SetTeamMemberRole(context.Context, store.SetTeamMemberRoleParams) (store.TeamMember, error)
	RemoveTeamMember(context.Context, store.RemoveTeamMemberParams) error
}

type teamMemberResponse struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
}

type teamMembersResponse struct {
	RequestID       string               `json:"request_id"`
	Members         []teamMemberResponse `json:"members"`
	NextAfterUserID string               `json:"next_after_user_id"`
}

type teamMemberChangeResponse struct {
	RequestID string             `json:"request_id"`
	Member    teamMemberResponse `json:"member"`
}

type teamMemberRemoveResponse struct {
	RequestID string `json:"request_id"`
	Status    string `json:"status"`
}

type addTeamMemberRequest struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

type setTeamMemberRoleRequest struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

type removeTeamMemberRequest struct {
	UserID string `json:"user_id"`
}

func toTeamMemberResponse(member store.TeamMember) teamMemberResponse {
	return teamMemberResponse{
		UserID: member.UserID, Username: member.Username,
		Role: string(member.Role), Disabled: member.Disabled,
	}
}

func (h *Handler) handleListTeamMembers(scope *requestScope, r *http.Request) {
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	limit, after, err := parseTeamMembersQuery(r.URL.RawQuery)
	if err != nil {
		scope.writeTeamMemberProblem(r, &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid query parameters",
		}, true)
		return
	}
	page, err := h.members.ListTeamMembers(scope.ctx, store.ListTeamMembersParams{
		OperatorUserID: identity.UserID, TenantID: identity.Membership.TenantID,
		AfterUserID: after, Limit: limit,
	})
	if err != nil {
		scope.writeTeamMemberError(err)
		return
	}
	members := make([]teamMemberResponse, 0, len(page.Members))
	for _, member := range page.Members {
		members = append(members, toTeamMemberResponse(member))
	}
	writeJSON(scope.recorder, http.StatusOK, teamMembersResponse{
		RequestID: scope.requestID, Members: members, NextAfterUserID: page.NextAfterUserID,
	})
}

func (h *Handler) handleAddTeamMember(scope *requestScope, r *http.Request) {
	var request addTeamMemberRequest
	consumed, problem := readTeamMemberBody(scope, r, &request)
	if problem != nil {
		scope.writeTeamMemberProblem(r, problem, consumed)
		return
	}
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	if !validTeamMemberHTTPID(request.UserID) || !validTeamMemberRole(request.Role) {
		scope.writeTeamMemberProblem(r, &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid member fields",
		}, true)
		return
	}
	member, err := h.members.AddTeamMember(scope.ctx, store.AddTeamMemberParams{
		OperatorUserID: identity.UserID, TenantID: identity.Membership.TenantID,
		TargetUserID: request.UserID, Role: store.MembershipRole(request.Role),
	})
	if err != nil {
		scope.writeTeamMemberError(err)
		return
	}
	writeJSON(scope.recorder, http.StatusCreated, teamMemberChangeResponse{
		RequestID: scope.requestID, Member: toTeamMemberResponse(member),
	})
}

func (h *Handler) handleSetTeamMemberRole(scope *requestScope, r *http.Request) {
	var request setTeamMemberRoleRequest
	consumed, problem := readTeamMemberBody(scope, r, &request)
	if problem != nil {
		scope.writeTeamMemberProblem(r, problem, consumed)
		return
	}
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	if !validTeamMemberHTTPID(request.UserID) || !validTeamMemberRole(request.Role) {
		scope.writeTeamMemberProblem(r, &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid member fields",
		}, true)
		return
	}
	member, err := h.members.SetTeamMemberRole(scope.ctx, store.SetTeamMemberRoleParams{
		OperatorUserID: identity.UserID, TenantID: identity.Membership.TenantID,
		TargetUserID: request.UserID, Role: store.MembershipRole(request.Role),
	})
	if err != nil {
		scope.writeTeamMemberError(err)
		return
	}
	writeJSON(scope.recorder, http.StatusOK, teamMemberChangeResponse{
		RequestID: scope.requestID, Member: toTeamMemberResponse(member),
	})
}

func (h *Handler) handleRemoveTeamMember(scope *requestScope, r *http.Request) {
	var request removeTeamMemberRequest
	consumed, problem := readTeamMemberBody(scope, r, &request)
	if problem != nil {
		scope.writeTeamMemberProblem(r, problem, consumed)
		return
	}
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	if !validTeamMemberHTTPID(request.UserID) {
		scope.writeTeamMemberProblem(r, &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid member fields",
		}, true)
		return
	}
	if err := h.members.RemoveTeamMember(scope.ctx, store.RemoveTeamMemberParams{
		OperatorUserID: identity.UserID, TenantID: identity.Membership.TenantID,
		TargetUserID: request.UserID,
	}); err != nil {
		scope.writeTeamMemberError(err)
		return
	}
	writeJSON(scope.recorder, http.StatusOK, teamMemberRemoveResponse{
		RequestID: scope.requestID, Status: "removed",
	})
}

func readTeamMemberBody(scope *requestScope, r *http.Request, target any) (bool, *requestProblem) {
	// 写接口只接受 JSON 中的目标 ID 和角色；任何查询串都按参数错误拒绝，
	// 不静默忽略 tenant_id、role 等看似可以覆盖可信身份的参数。
	if r.URL.RawQuery != "" {
		return false, &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "query parameters are not allowed",
		}
	}
	return readStrictJSONObject(scope.ctx, scope.recorder, r, target)
}

func (scope *requestScope) writeTeamMemberProblem(r *http.Request, problem *requestProblem, consumed bool) {
	if problem == nil {
		return
	}
	scope.state.code = problem.code
	if problem.status == 0 {
		return
	}
	if !consumed {
		closeUnreadBody(scope.recorder, r)
	}
	writeError(scope.recorder, problem.status, scope.requestID, "", problem.code, problem.message)
}

// writeTeamMemberError 把 Store 分类映射为稳定 HTTP 响应；不输出用户标识或数据库诊断。
func (scope *requestScope) writeTeamMemberError(err error) {
	failure := teamMemberFailure(err, scope.ctx.Err())
	if failure.status == 0 {
		scope.state.code = failure.code
		return
	}
	scope.state.code = failure.code
	if failure.status == http.StatusUnauthorized {
		scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeError(scope.recorder, failure.status, scope.requestID, "", failure.code, failure.message)
}

type teamMemberHTTPFailure struct {
	status  int
	code    string
	message string
}

func teamMemberFailure(err, ctxErr error) teamMemberHTTPFailure {
	// 提交结果不确定优先于普通超时：提示查询状态，不自动重试或宣称回滚。
	if errors.Is(err, store.ErrTeamMemberCommitUnknown) {
		return teamMemberHTTPFailure{
			status: http.StatusInternalServerError, code: codeMembershipCommitUnknown,
			message: "membership change outcome is unknown",
		}
	}
	if errors.Is(ctxErr, context.Canceled) {
		return teamMemberHTTPFailure{code: codeRequestCanceled}
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return teamMemberHTTPFailure{
			status: http.StatusGatewayTimeout, code: codeRequestTimeout, message: "the request timed out",
		}
	}
	switch {
	case errors.Is(err, store.ErrTeamMemberOperatorUnauthenticated):
		return teamMemberHTTPFailure{status: http.StatusUnauthorized, code: codeUnauthenticated, message: "authentication required"}
	case errors.Is(err, store.ErrTeamMemberTenantAccessDenied):
		return teamMemberHTTPFailure{status: http.StatusForbidden, code: codeTenantAccessDenied, message: "tenant access denied"}
	case errors.Is(err, store.ErrTeamMemberPermissionDenied):
		return teamMemberHTTPFailure{status: http.StatusForbidden, code: codePermissionDenied, message: "permission denied"}
	case errors.Is(err, store.ErrTeamMemberUserUnavailable):
		return teamMemberHTTPFailure{status: http.StatusNotFound, code: codeUserNotAvailable, message: "user not available"}
	case errors.Is(err, store.ErrTeamMemberMembershipExists):
		return teamMemberHTTPFailure{status: http.StatusConflict, code: codeMembershipExists, message: "membership already exists"}
	case errors.Is(err, store.ErrTeamMemberMembershipNotFound):
		return teamMemberHTTPFailure{status: http.StatusNotFound, code: codeMembershipNotFound, message: "membership not found"}
	case errors.Is(err, store.ErrTeamMemberSelfChangeForbidden):
		return teamMemberHTTPFailure{status: http.StatusForbidden, code: codeSelfMembershipForbidden, message: "self membership change is forbidden"}
	case errors.Is(err, store.ErrInvalidInput):
		return teamMemberHTTPFailure{status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid member request"}
	case errors.Is(err, store.ErrInvalidTeamMemberData):
		return teamMemberHTTPFailure{status: http.StatusInternalServerError, code: codeInternalError, message: "could not complete the request"}
	case errors.Is(err, context.Canceled):
		return teamMemberHTTPFailure{code: codeRequestCanceled}
	case errors.Is(err, context.DeadlineExceeded):
		return teamMemberHTTPFailure{status: http.StatusGatewayTimeout, code: codeRequestTimeout, message: "the request timed out"}
	default:
		return teamMemberHTTPFailure{status: http.StatusInternalServerError, code: codeInternalError, message: "could not complete the request"}
	}
}

func validTeamMemberRole(value string) bool {
	switch store.MembershipRole(value) {
	case store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
		return true
	default:
		return false
	}
}

func validTeamMemberHTTPID(value string) bool {
	return len(value) <= maxTeamMemberHTTPIDBytes && strings.TrimSpace(value) != "" && validText(value)
}

func parseTeamMembersQuery(raw string) (limit int, afterUserID string, err error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return 0, "", store.ErrInvalidInput
	}
	limit = defaultTeamMemberPageLimit
	for key, entries := range values {
		if len(entries) != 1 || entries[0] == "" {
			return 0, "", store.ErrInvalidInput
		}
		switch key {
		case "limit":
			for i := 0; i < len(entries[0]); i++ {
				if entries[0][i] < '0' || entries[0][i] > '9' {
					return 0, "", store.ErrInvalidInput
				}
			}
			number, err := strconv.ParseInt(entries[0], 10, 64)
			if err != nil || number < 1 || number > maxTeamMemberPageLimit {
				return 0, "", store.ErrInvalidInput
			}
			limit = int(number)
		case "after_user_id":
			if !validTeamMemberHTTPID(entries[0]) {
				return 0, "", store.ErrInvalidInput
			}
			afterUserID = entries[0]
		default:
			return 0, "", store.ErrInvalidInput
		}
	}
	return limit, afterUserID, nil
}
