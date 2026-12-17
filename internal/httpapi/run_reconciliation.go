package httpapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"agent-v2/internal/store"
)

const codeRunNotReconcilable = "RUN_NOT_RECONCILABLE"

// 与 newRunID 的小写 UUID v4 格式一致，包含版本位和变体位。
var reconciliationRunID = regexp.MustCompile(`^` + runIDPrefix + `[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func runReconcilePath(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, runsPath+"/")
	if !ok {
		return "", false
	}
	id, action, found := strings.Cut(rest, "/")
	return id, found && action == "reconcile" && reconciliationRunID.MatchString(id)
}

type reconcileIssueRunResponse struct {
	RequestID string `json:"request_id"`
	RunID     string `json:"run_id"`
	Status    string `json:"status"`
	ErrorCode string `json:"error_code,omitempty"`
	Changed   bool   `json:"changed"`
}

func (h *Handler) handleReconcileIssueRun(scope *requestScope, r *http.Request, runID string) {
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	// 公共校验只检查首个媒体类型。核对不允许重复头，也不接受任何幂等键或查询串。
	if len(r.Header.Values("Content-Type")) != 1 {
		h.writePersistenceProblem(scope.recorder, r, scope.state, scope.requestID, &requestProblem{
			status: http.StatusUnsupportedMediaType, code: codeUnsupportedMedia, message: "exactly one content type is required",
		}, false)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values(idempotencyKeyHeader)) != 0 {
		h.writePersistenceProblem(scope.recorder, r, scope.state, scope.requestID, &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "query and idempotency key are not allowed",
		}, false)
		return
	}

	// 只允许一个空对象。核对依据原 Run 的持久化事实，不接收客户端提供的结论或指令。
	consumed, problem := readStrictJSONObject(scope.ctx, scope.recorder, r, &struct{}{})
	if problem != nil {
		h.writePersistenceProblem(scope.recorder, r, scope.state, scope.requestID, problem, consumed)
		return
	}

	// 团队和申请人只取自认证上下文。Store 复查当前资格和归属后才可记录 Run ID。
	// ReconcileIssueRun 用于核对原来的 Issue 是否创建成功，如果审批已过期且确认没有创建成功，
	// 就将 Run 标记为失败，整个过程不会重新创建 Issue。
	result, err := h.store.ReconcileIssueRun(scope.ctx, identity.Membership.TenantID, identity.UserID, runID)
	if err != nil {
		scope.writeReconciliationError(err)
		return
	}
	scope.state.runID = result.RunID
	// 只读结果从 Store 返回到写响应之间也可能过期。已明确提交的收尾保留原结论，
	// 但客户端断开时两种结果都不再写响应。
	if err := scope.ctx.Err(); err != nil && (!result.Changed || errors.Is(err, context.Canceled)) {
		scope.writeReconciliationError(err)
		return
	}

	// changed 只表示本次是否提交了收尾，不表示创建成功；失败码属于原 Run。
	response := reconcileIssueRunResponse{
		RequestID: scope.requestID, RunID: result.RunID, Status: string(result.Status), Changed: result.Changed,
	}
	if result.Status == store.RunStatusFailed {
		response.ErrorCode = result.ErrorCode
	}
	writeJSON(scope.recorder, http.StatusOK, response)
}

func (scope *requestScope) writeReconciliationError(err error) {
	scope.state.err = err
	status, code, message := http.StatusInternalServerError, codeInternalError, "could not reconcile the run"
	switch {
	case errors.Is(err, store.ErrRunCommitUnknown):
		// 提交确认丢失时保留未知分类，不能因同时超时而暗示事务已经回滚。
		code, message = codeRunCommitUnknown, "run outcome is unknown; check the original run"
	case errors.Is(scope.ctx.Err(), context.Canceled):
		scope.state.code = codeRequestCanceled
		return
	case errors.Is(scope.ctx.Err(), context.DeadlineExceeded):
		// 只认整请求的期限。数据库局部超时或取消与其他存储故障一样返回 500。
		status, code, message = http.StatusGatewayTimeout, codeRequestTimeout, "the request timed out"
	case errors.Is(err, store.ErrTeamMemberOperatorUnauthenticated):
		scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
		status, code, message = http.StatusUnauthorized, codeUnauthenticated, "authentication required"
	case errors.Is(err, store.ErrTeamMemberTenantAccessDenied):
		status, code, message = http.StatusForbidden, codeTenantAccessDenied, "tenant access denied"
	case errors.Is(err, store.ErrTeamMemberPermissionDenied):
		status, code, message = http.StatusForbidden, codePermissionDenied, "permission denied"
	case errors.Is(err, store.ErrRunNotFound):
		status, code, message = http.StatusNotFound, codeRunNotFound, "run not found"
	case errors.Is(err, store.ErrRunNotReconcilable):
		status, code, message = http.StatusConflict, codeRunNotReconcilable, "run is not reconcilable"
	case errors.Is(err, store.ErrInvalidInput):
		status, code, message = http.StatusBadRequest, codeInvalidRequest, "invalid request"
	}

	// 断开后只留下安全分类；错误分支不回显或记录未经确认归属的路径参数。
	scope.state.code = code
	if !errors.Is(scope.ctx.Err(), context.Canceled) {
		writeError(scope.recorder, status, scope.requestID, "", code, message)
	}
}
