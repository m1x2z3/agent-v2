package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

const (
	codeApprovalNotFound             = "APPROVAL_NOT_FOUND"
	codeApprovalBindingMismatch      = "APPROVAL_BINDING_MISMATCH"
	codeApprovalAlreadyDecided       = "APPROVAL_ALREADY_DECIDED"
	codeApprovalExpired              = "APPROVAL_EXPIRED"
	codeApprovalPrecondition         = "APPROVAL_PRECONDITION_FAILED"
	codeApprovalSelf                 = "SELF_APPROVAL_FORBIDDEN"
	codeApproverNotAvailable         = "APPROVER_NOT_AVAILABLE"
	codeApprovalCommitUnknown        = "APPROVAL_COMMIT_UNKNOWN"
	codeApprovalExecutionUnconfirmed = "APPROVAL_EXECUTION_UNCONFIRMED"
	approvalRiskHigh                 = "high"
)

// approvalStore 是审批 HTTP 层需要的最小能力；不得为 nil 时放行。
type approvalStore interface {
	CreateApproval(context.Context, store.CreateApprovalRequest, io.Reader) (store.CreateApprovalResult, error)
	GetApproval(context.Context, string, string, string) (store.Approval, error)
}

// approvalDecisionRunner 是决定路由的唯一入口；不再直接调用 Store.DecideApproval。
type approvalDecisionRunner interface {
	Run(context.Context, agent.ApprovalDecisionInput) (agent.ApprovalDecisionOutput, error)
}

type createApprovalHTTPRequest struct {
	ApproverUserID string          `json:"approver_user_id"`
	Arguments      json.RawMessage `json:"arguments"`
}

type decideApprovalHTTPRequest struct {
	BindingHash string `json:"binding_hash"`
}

type approvalSummaryResponse struct {
	ApprovalID string     `json:"approval_id"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	DecidedAt  *time.Time `json:"decided_at"`
}

type approvalCreateResponse struct {
	RequestID string                  `json:"request_id"`
	Created   bool                    `json:"created"`
	Approval  approvalSummaryResponse `json:"approval"`
}

type approvalDecideResponse struct {
	RequestID string                  `json:"request_id"`
	Changed   bool                    `json:"changed"`
	Approval  approvalSummaryResponse `json:"approval"`
}

type approvalProposalResponse struct {
	OperationID   string  `json:"operation_id"`
	ToolName      string  `json:"tool_name"`
	ToolVersion   int     `json:"tool_version"`
	TargetKind    string  `json:"target_kind"`
	RequireAbsent bool    `json:"require_absent"`
	IssueID       string  `json:"issue_id"`
	Title         string  `json:"title"`
	Description   string  `json:"description"`
	Kind          string  `json:"kind"`
	InitialStatus string  `json:"initial_status"`
	Assignee      *string `json:"assignee"`
	Risk          string  `json:"risk"`
}

type approvalDetailResponse struct {
	RequestID string         `json:"request_id"`
	Approval  approvalDetail `json:"approval"`
}

type approvalDetail struct {
	approvalSummaryResponse
	Source           string                   `json:"source,omitempty"`
	ExecutionVersion int                      `json:"execution_version,omitempty"`
	RiskNotice       string                   `json:"risk_notice,omitempty"`
	TenantID         string                   `json:"tenant_id"`
	RequesterUserID  string                   `json:"requester_user_id"`
	ApproverUserID   string                   `json:"approver_user_id"`
	DecidedBy        *string                  `json:"decided_by"`
	BindingHash      string                   `json:"binding_hash"`
	Proposal         approvalProposalResponse `json:"proposal"`
}

func summarizeApproval(approval store.Approval) approvalSummaryResponse {
	return approvalSummaryResponse{
		ApprovalID: approval.ApprovalID, Status: string(approval.Status),
		CreatedAt: approval.CreatedAt.UTC(), ExpiresAt: approval.ExpiresAt.UTC(),
		DecidedAt: utcTimePointer(approval.DecidedAt),
	}
}

func detailApproval(approval store.Approval) approvalDetail {
	detail := approvalDetail{
		approvalSummaryResponse: summarizeApproval(approval),
		TenantID:                approval.TenantID, RequesterUserID: approval.RequesterUserID,
		ApproverUserID: approval.ApproverUserID, DecidedBy: approval.DecidedBy,
		BindingHash: approval.BindingHash,
		Proposal: approvalProposalResponse{
			OperationID: approval.OperationID, ToolName: approval.ToolName,
			ToolVersion: approval.ToolVersion, TargetKind: approval.TargetKind,
			RequireAbsent: approval.RequireAbsent, IssueID: approval.IssueID,
			Title: approval.Title, Description: approval.Description,
			Kind: string(approval.Kind), InitialStatus: string(approval.InitialStatus),
			Assignee: approval.Assignee, Risk: approvalRiskHigh,
		},
	}
	if approval.RunID != nil {
		detail.Source = "workflow"
		detail.ExecutionVersion = approval.ExecutionVersion
		detail.RiskNotice = "同意会触发创建本地 Issue。"
	}
	return detail
}

func utcTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	utc := value.UTC()
	return &utc
}

func (h *Handler) serveCreateApproval(scope *requestScope, r *http.Request) {
	if h.approvals == nil {
		scope.state.code = codeAuthorizationNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, "", codeAuthorizationNotReady, "approval store is not ready")
		return
	}
	if r.URL.RawQuery != "" {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "query parameters are not allowed"}, false)
		return
	}
	// 创建必须恰好一个 Idempotency-Key；重复同值也必须拒绝，不能使用 Header.Get 折叠。
	values := r.Header.Values(idempotencyKeyHeader)
	if len(values) != 1 {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "exactly one idempotency key is required"}, false)
		return
	}
	key, problem := parseIdempotencyKey(values[0])
	if problem != nil {
		scope.writeApprovalProblem(r, problem, false)
		return
	}
	var request createApprovalHTTPRequest
	consumed, problem := readStrictJSONObject(scope.ctx, scope.recorder, r, &request)
	if problem != nil {
		scope.writeApprovalProblem(r, problem, consumed)
		return
	}
	if !validTeamMemberHTTPID(request.ApproverUserID) {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid approver"}, true)
		return
	}
	args, err := tool.ParseCreateIssueArguments(request.Arguments)
	if err != nil {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid arguments"}, true)
		return
	}
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	result, err := h.approvals.CreateApproval(scope.ctx, store.CreateApprovalRequest{
		TenantID: identity.Membership.TenantID, RequesterUserID: identity.UserID,
		ApproverUserID: request.ApproverUserID, RequestKey: key,
		Title: args.Title, Description: args.Description, Kind: args.Kind,
	}, rand.Reader)
	if err != nil {
		scope.writeApprovalError(err)
		return
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	writeJSON(scope.recorder, status, approvalCreateResponse{
		RequestID: scope.requestID, Created: result.Created, Approval: summarizeApproval(result.Approval),
	})
}

func (h *Handler) serveGetApproval(scope *requestScope, r *http.Request, approvalID string) {
	// 只按路径定位原单，拒绝通过正文或查询参数指定其他身份或资源。
	if h.approvals == nil {
		scope.state.code = codeAuthorizationNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, "", codeAuthorizationNotReady, "approval store is not ready")
		return
	}
	if r.URL.RawQuery != "" || r.ContentLength != 0 {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request must not have a body or query"}, false)
		return
	}
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	// Store 按当前团队和登录人复查参与关系，成功后才能返回完整提案。
	approval, err := h.approvals.GetApproval(scope.ctx, identity.Membership.TenantID, approvalID, identity.UserID)
	if err != nil {
		scope.writeApprovalError(err)
		return
	}
	writeJSON(scope.recorder, http.StatusOK, approvalDetailResponse{
		RequestID: scope.requestID, Approval: detailApproval(approval),
	})
}

func (h *Handler) serveDecideApproval(scope *requestScope, r *http.Request, approvalID string, decision store.ApprovalStatus) {
	// 决定方向来自路由，请求体只接收审批人核对过的原单摘要。
	if h.approvals == nil {
		scope.state.code = codeAuthorizationNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, "", codeAuthorizationNotReady, "approval store is not ready")
		return
	}
	if r.URL.RawQuery != "" {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "query parameters are not allowed"}, false)
		return
	}
	var request decideApprovalHTTPRequest
	consumed, problem := readStrictJSONObject(scope.ctx, scope.recorder, r, &request)
	if problem != nil {
		scope.writeApprovalProblem(r, problem, consumed)
		return
	}
	if !validBindingHTTPHash(request.BindingHash) {
		scope.writeApprovalProblem(r, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid binding hash"}, true)
		return
	}
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	if h.approvalDecisions == nil {
		scope.state.code = codeAuthorizationNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, "", codeAuthorizationNotReady, "approval decision runner is not ready")
		return
	}
	// 用登录身份提交决定。只有首次批准 Workflow 单才可能继续执行创建。
	result, err := h.approvalDecisions.Run(scope.ctx, agent.ApprovalDecisionInput{
		TenantID: identity.Membership.TenantID, ApprovalID: approvalID,
		ApproverUserID: identity.UserID, BindingHash: request.BindingHash, Decision: decision,
	})
	if err != nil {
		scope.writeApprovalError(err)
		return
	}
	// changed 只表示本次改变了决定，不向审批人返回申请人的执行快照。
	writeJSON(scope.recorder, http.StatusOK, approvalDecideResponse{
		RequestID: scope.requestID, Changed: result.Changed, Approval: summarizeApproval(result.Approval),
	})
}

func validApprovalHTTPID(value string) bool {
	if len(value) != len("apr_")+32 || !strings.HasPrefix(value, "apr_") {
		return false
	}
	for i := len("apr_"); i < len(value); i++ {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}

func validBindingHTTPHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := range value {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}

func (scope *requestScope) writeApprovalProblem(r *http.Request, problem *requestProblem, consumed bool) {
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

func (scope *requestScope) writeApprovalError(err error) {
	failure := approvalFailureFor(err, scope.ctx.Err())
	scope.state.code = failure.code
	// 决定或执行未确认仍须记录原分类，但连接已断开时不再尝试返回错误体。
	if failure.status == 0 || errors.Is(scope.ctx.Err(), context.Canceled) {
		return
	}
	if failure.status == http.StatusUnauthorized {
		scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeError(scope.recorder, failure.status, scope.requestID, "", failure.code, failure.message)
}

type approvalHTTPFailure struct {
	status  int
	code    string
	message string
}

func approvalFailureFor(err, ctxErr error) approvalHTTPFailure {
	// B 也复用了审批提交原语，必须先保留 A 已明确批准这一事实。
	if errors.Is(err, store.ErrApprovalExecutionUnconfirmed) {
		return approvalHTTPFailure{status: http.StatusInternalServerError, code: codeApprovalExecutionUnconfirmed,
			message: "approval recorded; execution needs verification"}
	}
	// 提交未知优先于超时/取消，提示核对，不自动重试。
	if errors.Is(err, store.ErrApprovalCommitUnknown) {
		return approvalHTTPFailure{status: http.StatusInternalServerError, code: codeApprovalCommitUnknown, message: "approval outcome is unknown"}
	}
	if errors.Is(ctxErr, context.Canceled) {
		return approvalHTTPFailure{code: codeRequestCanceled}
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return approvalHTTPFailure{status: http.StatusGatewayTimeout, code: codeRequestTimeout, message: "the request timed out"}
	}
	switch {
	case errors.Is(err, store.ErrApprovalSelfApproval):
		return approvalHTTPFailure{status: http.StatusForbidden, code: codeApprovalSelf, message: "self approval is forbidden"}
	case errors.Is(err, store.ErrApprovalApproverUnavailable):
		return approvalHTTPFailure{status: http.StatusNotFound, code: codeApproverNotAvailable, message: "approver is not available"}
	case errors.Is(err, store.ErrTeamMemberOperatorUnauthenticated), errors.Is(err, auth.ErrUnauthenticated):
		return approvalHTTPFailure{status: http.StatusUnauthorized, code: codeUnauthenticated, message: "authentication required"}
	case errors.Is(err, store.ErrTeamMemberTenantAccessDenied):
		return approvalHTTPFailure{status: http.StatusForbidden, code: codeTenantAccessDenied, message: "tenant access denied"}
	case errors.Is(err, store.ErrTeamMemberPermissionDenied), errors.Is(err, auth.ErrPermissionDenied):
		return approvalHTTPFailure{status: http.StatusForbidden, code: codePermissionDenied, message: "permission denied"}
	case errors.Is(err, store.ErrApprovalNotFound):
		return approvalHTTPFailure{status: http.StatusNotFound, code: codeApprovalNotFound, message: "approval not found"}
	case errors.Is(err, store.ErrApprovalIdempotencyConflict):
		return approvalHTTPFailure{status: http.StatusConflict, code: codeIdempotencyConflict, message: "idempotency conflict"}
	case errors.Is(err, store.ErrApprovalBindingMismatch):
		return approvalHTTPFailure{status: http.StatusConflict, code: codeApprovalBindingMismatch, message: "approval binding mismatch"}
	case errors.Is(err, store.ErrApprovalAlreadyDecided):
		return approvalHTTPFailure{status: http.StatusConflict, code: codeApprovalAlreadyDecided, message: "approval already decided"}
	case errors.Is(err, store.ErrApprovalExpired):
		return approvalHTTPFailure{status: http.StatusConflict, code: codeApprovalExpired, message: "approval expired"}
	case errors.Is(err, store.ErrApprovalPreconditionFailed):
		return approvalHTTPFailure{status: http.StatusConflict, code: codeApprovalPrecondition, message: "approval precondition failed"}
	case errors.Is(err, store.ErrInvalidInput):
		return approvalHTTPFailure{status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid approval request"}
	case errors.Is(err, store.ErrInvalidApprovalData), errors.Is(err, store.ErrApprovalIDGeneration),
		errors.Is(err, store.ErrRunSnapshotTimeout), errors.Is(err, store.ErrWorkflowDecisionTimeout):
		return approvalHTTPFailure{status: http.StatusInternalServerError, code: codeInternalError, message: "could not complete the request"}
	case errors.Is(err, context.Canceled):
		return approvalHTTPFailure{code: codeRequestCanceled}
	case errors.Is(err, context.DeadlineExceeded):
		return approvalHTTPFailure{status: http.StatusGatewayTimeout, code: codeRequestTimeout, message: "the request timed out"}
	default:
		return approvalHTTPFailure{status: http.StatusInternalServerError, code: codeInternalError, message: "could not complete the request"}
	}
}
