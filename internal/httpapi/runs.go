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
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
)

// 创建 Run 的接口常量。
const (
	// idempotencyKeyHeader 是幂等键请求头，本阶段必填。
	idempotencyKeyHeader = "Idempotency-Key"
	// maxIdempotencyKeyBytes 是幂等键的最大字节数。
	maxIdempotencyKeyBytes = 128
	// codeIdempotencyConflict 表示同键被复用于不同会话、问题或模式。
	codeIdempotencyConflict = "IDEMPOTENCY_CONFLICT"
	// codeRunInProgress 表示重放时原 Run 仍处于 running。
	codeRunInProgress = "RUN_IN_PROGRESS"
	// codeConfigActivationUnavailable 表示当前没有可用于创建新 Run 的激活配置。
	codeConfigActivationUnavailable = "CONFIG_ACTIVATION_UNAVAILABLE"
	// codeRunPersistenceFailed 表示收尾/读取结果未能持久化。
	codeRunPersistenceFailed = "RUN_PERSISTENCE_FAILED"
	codeRunCommitUnknown     = "RUN_COMMIT_UNKNOWN"
)

// runRequest 用 RawMessage 保留原始类型，便于拒绝 null 与非 string。
type runRequest struct {
	Question       json.RawMessage `json:"question"`
	Mode           json.RawMessage `json:"mode"`
	ApproverUserID json.RawMessage `json:"approver_user_id"`
	Execution      json.RawMessage `json:"execution"`
}

type runExecution string

const (
	runExecutionSync  runExecution = "sync"
	runExecutionAsync runExecution = "async"
)

// issueDraftRunStore 是 create_issue 专用能力；由 *store.Store 实现，旧 Fake 不必实现。
type issueDraftRunStore interface {
	FinishIssueDraftNeedInput(context.Context, store.IssueDraftNeedInputParams) error
	FailIssueDraft(context.Context, store.FailIssueDraftParams) error
	PauseIssueRun(context.Context, store.PauseIssueRunParams, io.Reader) (store.Approval, error)
}

type runApprovalResponse struct {
	ApprovalID string    `json:"approval_id"`
	Status     string    `json:"status"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// toolCallResponse 是一条工具调用的响应表示。
type toolCallResponse struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// tokenUsageResponse 是 token 计量的响应表示。
type tokenUsageResponse struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// runResponse 是创建/重放/终态快照的响应体。
type runResponse struct {
	RequestID          string                  `json:"request_id"`
	OriginalRequestID  string                  `json:"original_request_id"`
	RunID              string                  `json:"run_id"`
	ConversationID     string                  `json:"conversation_id"`
	UserMessageID      string                  `json:"user_message_id"`
	AssistantMessageID string                  `json:"assistant_message_id,omitempty"`
	Status             string                  `json:"status"`
	Model              string                  `json:"model"`
	Created            bool                    `json:"created"`
	Answer             string                  `json:"answer,omitempty"`
	AnalysisSummary    string                  `json:"analysis_summary,omitempty"`
	ToolCalls          []toolCallResponse      `json:"tool_calls"`
	TokenUsage         *tokenUsageResponse     `json:"token_usage,omitempty"`
	ErrorCode          string                  `json:"error_code,omitempty"`
	ErrorStage         string                  `json:"error_stage,omitempty"`
	ErrorOp            string                  `json:"error_op,omitempty"`
	CreatedAt          time.Time               `json:"created_at"`
	FinishedAt         *time.Time              `json:"finished_at,omitempty"`
	Mode               string                  `json:"mode,omitempty"`
	DocumentAnswer     *documentAnswerResponse `json:"document_answer,omitempty"`
	Approval           *runApprovalResponse    `json:"approval,omitempty"`
	IssueID            string                  `json:"issue_id,omitempty"`
	Async              *asyncRunResponse       `json:"async,omitempty"`
}

// asyncRunResponse 只暴露客户端需要的投递状态和截止时间。
//
// profile/input 摘要、发布尝试时间和 Stream ID 均属于内部事实，不进入 HTTP 响应。
type asyncRunResponse struct {
	DispatchStatus string    `json:"dispatch_status"`
	DeadlineAt     time.Time `json:"deadline_at"`
}

// parseRunExecution 严格解析异步开关：缺省等同 sync，只有两个小写字符串合法。
func parseRunExecution(raw json.RawMessage) (runExecution, *requestProblem) {
	if len(raw) == 0 {
		return runExecutionSync, nil
	}
	if isJSONNull(raw) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "execution must be sync or async"}
	}
	var execution string
	if json.Unmarshal(raw, &execution) != nil {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "execution must be sync or async"}
	}
	switch runExecution(execution) {
	case runExecutionSync, runExecutionAsync:
		return runExecution(execution), nil
	default:
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "execution must be sync or async"}
	}
}

// handleCancelRun 取消当前用户仍处于 queued 的异步 Run，并返回取消后的安全快照。
//
// 请求不带正文和查询参数；Store 在事务内再次核对租户、成员、所有者、异步绑定和状态，
// 只有成功提交 canceled 终态后才返回 200。
func (h *Handler) handleCancelRun(scope *requestScope, r *http.Request, runID string) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 {
		scope.state.code = codeInvalidRequest
		writeError(scope.recorder, http.StatusBadRequest, scope.requestID, runID,
			codeInvalidRequest, "cancel request must not have a body or query")
		return
	}
	scope.state.runID = runID
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}
	cancelStore, ok := h.store.(asyncCancelStore)
	if !ok {
		scope.state.code = codeAsyncNotReady
		writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, runID,
			codeAsyncNotReady, "async run cancellation is not ready")
		return
	}
	run, err := cancelStore.CancelAsyncRun(scope.ctx, store.CancelAsyncRunParams{
		TenantID: identity.Membership.TenantID, UserID: identity.UserID, RunID: runID,
	})
	if err != nil {
		scope.state.err = err
		switch {
		case errors.Is(err, context.Canceled):
			scope.state.code = codeRequestCanceled
		case errors.Is(err, context.DeadlineExceeded):
			scope.state.code = codeRequestTimeout
			writeError(scope.recorder, http.StatusGatewayTimeout, scope.requestID, runID,
				codeRequestTimeout, "the request timed out")
		case errors.Is(err, store.ErrRunNotFound):
			scope.state.code = codeRunNotFound
			writeError(scope.recorder, http.StatusNotFound, scope.requestID, runID,
				codeRunNotFound, "run not found")
		case errors.Is(err, store.ErrAsyncRunNotCancellable):
			scope.state.code = codeAsyncRunNotCancellable
			writeError(scope.recorder, http.StatusConflict, scope.requestID, runID,
				codeAsyncRunNotCancellable, "async run cannot be canceled")
		case errors.Is(err, store.ErrInvalidInput):
			scope.state.code = codeInvalidRequest
			writeError(scope.recorder, http.StatusBadRequest, scope.requestID, runID,
				codeInvalidRequest, "invalid request")
		case errors.Is(err, store.ErrTeamMemberOperatorUnauthenticated):
			scope.state.code = codeUnauthenticated
			scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
			writeError(scope.recorder, http.StatusUnauthorized, scope.requestID, runID,
				codeUnauthenticated, "authentication required")
		case errors.Is(err, store.ErrTeamMemberTenantAccessDenied):
			scope.state.code = codeTenantAccessDenied
			writeError(scope.recorder, http.StatusForbidden, scope.requestID, runID,
				codeTenantAccessDenied, "tenant access denied")
		case errors.Is(err, store.ErrTeamMemberPermissionDenied):
			scope.state.code = codePermissionDenied
			writeError(scope.recorder, http.StatusForbidden, scope.requestID, runID,
				codePermissionDenied, "permission denied")
		case errors.Is(err, store.ErrRunCommitUnknown):
			scope.state.code = codeRunCommitUnknown
			writeError(scope.recorder, http.StatusInternalServerError, scope.requestID, runID,
				codeRunCommitUnknown, "run outcome is unknown; check the run status")
		default:
			scope.state.code = codeInternalError
			writeError(scope.recorder, http.StatusInternalServerError, scope.requestID, runID,
				codeInternalError, "could not cancel the run")
		}
		return
	}
	writeJSON(scope.recorder, http.StatusOK, runResponseFromResult(scope.requestID, false,
		store.RunResult{Run: run}))
}

// question 解析必填的 question：必须是 string、去空白后非空、≤4000 runes、无 NUL。
func (p runRequest) question() (string, *requestProblem) {
	if len(p.Question) == 0 {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is required"}
	}
	if isJSONNull(p.Question) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must be a string"}
	}

	var question string
	if err := json.Unmarshal(p.Question, &question); err != nil {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must be a string"}
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must not be empty"}
	}
	if !validText(question) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question contains invalid characters"}
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is too long"}
	}
	return question, nil
}

// parseIdempotencyKey 校验请求头：去空白后 1~128 字节，且全部是可见 ASCII。
func parseIdempotencyKey(raw string) (string, *requestProblem) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "idempotency key is required"}
	}
	if len(key) > maxIdempotencyKeyBytes {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "idempotency key is too long"}
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "idempotency key must be visible ASCII"}
		}
	}
	return key, nil
}

// serveCreateRun 处理 POST /conversations/{conversation_id}/runs。
//
// 新创建的 Run 在当前请求内同步执行 Agent 并收尾；幂等重放只读取原结果。
func (h *Handler) serveCreateRun(w http.ResponseWriter, r *http.Request, conversationID string) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.AgentRequestTimeout, msg: "run request"})
	defer scope.finish()
	if !ok {
		return
	}
	h.handleCreateRun(scope, r, conversationID, nil)
}

// handleCreateRun 在已认证的生产 scope 上执行；身份缺失时按未认证拒绝。
func (h *Handler) handleCreateRun(scope *requestScope, r *http.Request, conversationID string, drafts issueDraftRunStore) {
	w := scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx
	// 读取认证身份：团队和用户只能来自认证 Context。
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	// 校验幂等键：无效请求不进入后续创建和执行。
	idempotencyKey, problem := parseIdempotencyKey(r.Header.Get(idempotencyKeyHeader))
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, false)
		return
	}

	// 解析请求体：拒绝未知、重复和尾随字段，避免参数歧义。
	var payload runRequest
	consumed, problem := readStrictJSONObject(ctx, scope.recorder.ResponseWriter, r, &payload)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, consumed)
		return
	}

	// 解析并校验 question：执行、落库和重放使用同一份文本。
	question, problem := payload.question()
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}
	// 解析 mode：create_issue 只对持久化 Run 开放。
	mode, problem := parseRunModeForRun(payload.Mode)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}
	// 解析审批人：只有 create_issue 允许该字段。
	approverUserID, problem := parseApproverForRun(payload.ApproverUserID, mode)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}
	execution, problem := parseRunExecution(payload.Execution)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}
	// 检查自审和申请权限：写申请必须由另一名有资格的人审批。
	if mode == store.RunModeCreateIssue {
		if r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values(idempotencyKeyHeader)) != 1 {
			h.writePersistenceProblem(w, r, state, requestID, &requestProblem{
				status: http.StatusBadRequest, code: codeInvalidRequest, message: "invalid workflow request",
			}, true)
			return
		}
		if approverUserID == identity.UserID {
			state.code = codeApprovalSelf
			writeError(w, http.StatusForbidden, requestID, "", codeApprovalSelf, "self approval is forbidden")
			return
		}
		if _, err := auth.Authorize(ctx, auth.OperationRequestCreateIssue); err != nil {
			scope.writeAuthenticationError(err, auth.LoginResult{})
			return
		}
	}
	if execution == runExecutionAsync {
		// 异步分支只负责受理和投递；模型执行由 Worker 读取 queued Run 后完成。
		h.handleAsyncCreateRun(scope, identity, conversationID, idempotencyKey, question, mode, approverUserID)
		return
	}
	// 检查模型是否已配置：无模型时不创建必然失败的 Run。
	if h.agent == nil {
		state.code = codeModelNotConfigured
		writeError(w, http.StatusServiceUnavailable, requestID, "", codeModelNotConfigured, "model is not configured")
		return
	}
	if mode == store.RunModeCreateIssue && (drafts == nil || h.issueRechecker == nil || h.approvalDecisions == nil) {
		state.code = codeAuthorizationNotReady
		writeError(w, http.StatusServiceUnavailable, requestID, "", codeAuthorizationNotReady, "issue workflow is not ready")
		return
	}

	// 生成 Run 和消息 ID：重放命中时不会使用这些候选值。
	runID, err := h.newRunID()
	if err != nil {
		h.writeRunIDFailure(w, state, requestID, "could not generate run id")
		return
	}
	userMessageID, err := h.newMessageID()
	if err != nil {
		h.writeRunIDFailure(w, state, requestID, "could not generate message id")
		return
	}
	var assistantMessageID string
	if mode != store.RunModeCreateIssue {
		assistantMessageID, err = h.newMessageID()
		if err != nil {
			h.writeRunIDFailure(w, state, requestID, "could not generate message id")
			return
		}
	}

	// 获取父请求期限：草拟不能超过本次申请请求的剩余预算。
	parentDeadline, ok := ctx.Deadline()
	if !ok {
		parentDeadline = time.Now().Add(h.config.AgentRequestTimeout)
	}
	// 创建 Run、写用户消息并处理幂等：三者必须在同一事务完成。
	run, created, err := h.store.StartRun(ctx, store.StartRunParams{
		TenantID:       identity.Membership.TenantID,
		UserID:         identity.UserID,
		ConversationID: conversationID,
		RunID:          runID,
		UserMessageID:  userMessageID,
		RequestID:      requestID,
		IdempotencyKey: idempotencyKey,
		// Store 在同一事务中读取激活配置并写入快照；这里的启动模型仅保留为兼容入参，
		// 实际执行必须使用 StartRun 返回的不可变快照。
		Model:          h.config.RunModel,
		Question:       question,
		Mode:           mode,
		ApproverUserID: approverUserID,
		ParentDeadline: parentDeadline,
	})
	if err != nil {
		if mode == store.RunModeCreateIssue {
			scope.writeIssueRunError("", err)
			return
		}
		h.writeRunError(w, state, requestID, err)
		return
	}
	state.runID = run.ID

	// 处理幂等重放：只读原状态，不重新调用模型。
	if !created {
		h.serveRunReplay(scope, identity, run)
		return
	}
	// 执行 create_issue 草拟分支：只停在 waiting_approval 或 need_input。
	if mode == store.RunModeCreateIssue {
		h.handleIssueDraftRun(scope, drafts, identity, run, question, approverUserID)
		return
	}

	// 执行 auto/documents Agent：旧的只读执行路径。
	agentResult, err := h.executeAgent(ctx, question, mode, run.Model)
	if err != nil {
		// 收尾失败的 Run：先持久化失败终态，再返回错误。
		h.finishFailedRun(w, state, requestID, ctx, identity, run, err)
		return
	}

	toolCalls := finishToolCalls(agentResult.ToolCalls)
	usage := tokenUsageFromAgent(agentResult.Usage)

	// 规范化回答和摘要：首次响应与重放保持一致。
	answer := strings.TrimSpace(agentResult.Answer.Answer)
	summary := strings.TrimSpace(agentResult.Analysis.Summary)

	// 保存成功结果：答案、工具、用量和终态在同一事务提交。
	finished, err := h.store.FinishRun(context.WithoutCancel(ctx), store.FinishRunParams{
		TenantID:           identity.Membership.TenantID,
		UserID:             identity.UserID,
		RunID:              run.ID,
		AssistantMessageID: assistantMessageID,
		Answer:             answer,
		AnalysisSummary:    summary,
		ToolCalls:          toolCalls,
		TokenUsage:         usage,
		Mode:               mode,
		DocumentAnswer:     documentAnswerForStore(agentResult.DocumentAnswer),
	})
	if err != nil {
		// 返回持久化失败：结果不确定时不自动 FailRun。
		state.code = codeRunPersistenceFailed
		writeError(w, http.StatusInternalServerError, requestID, run.ID,
			codeRunPersistenceFailed, "could not persist the run result")
		return
	}

	// 返回创建成功的响应：只有成功落库后才写 201。
	state.toolCalls = len(toolCalls)
	state.counted = true

	writeJSON(w, http.StatusCreated, runResponseFromFinish(
		requestID, finished, answer, summary, toolCalls,
	))
}

// handleIssueDraftRun 只执行一次草拟，并按结果收尾为 need_input 或 waiting_approval。
func (h *Handler) handleIssueDraftRun(scope *requestScope, draftStore issueDraftRunStore, identity auth.CurrentIdentity, run store.Run, question, approverUserID string) {
	ctx, w, requestID := scope.ctx, scope.recorder, scope.requestID
	// 只在确认尚未挂单且父请求还有预算时尝试一次条件收尾。提交未知绝不能补写。
	closeFailed := func(failure agentFailure) bool {
		if ctx.Err() != nil {
			scope.writeIssueRunError(run.ID, ctx.Err())
			return false
		}
		err := draftStore.FailIssueDraft(ctx, store.FailIssueDraftParams{
			TenantID: identity.Membership.TenantID, UserID: identity.UserID, RunID: run.ID,
			ErrorCode: failure.Code, ErrorStage: failure.Stage, ErrorOp: failure.Op,
		})
		if err != nil {
			scope.writeIssueRunError(run.ID, err)
			return false
		}
		return true
	}
	draft, err := h.agent.PrepareIssueDraftWithModel(ctx, h.issueRechecker, question, run.Model)
	if err != nil {
		failure := classifyAgentFailure(ctx, err)
		if failure.Status == 0 && ctx.Err() == nil {
			failure.Status, failure.Code, failure.Message = http.StatusInternalServerError, codeInternalError, "could not complete the request"
		}
		if !closeFailed(failure) {
			return
		}
		if failure.Status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		scope.state.code = failure.Code
		writeError(w, failure.Status, requestID, run.ID, failure.Code, failure.Message)
		return
	}
	switch {
	case draft.NeedInput != nil && draft.ApprovalRequired == nil:
		err = draftStore.FinishIssueDraftNeedInput(ctx, store.IssueDraftNeedInputParams{
			TenantID: identity.Membership.TenantID, UserID: identity.UserID, RunID: run.ID,
			TokenUsage: tokenUsageFromAgent(draft.NeedInput.Usage),
		})
	case draft.ApprovalRequired != nil && draft.NeedInput == nil:
		usage := tokenUsageFromAgent(draft.ApprovalRequired.Usage)
		var approval store.Approval
		approval, err = draftStore.PauseIssueRun(ctx, store.PauseIssueRunParams{
			TenantID: identity.Membership.TenantID, UserID: identity.UserID, RunID: run.ID,
			ApproverUserID: approverUserID, Title: draft.ApprovalRequired.Title,
			Description: draft.ApprovalRequired.Description, Kind: store.IssueKind(draft.ApprovalRequired.Kind),
			TokenUsage: usage,
		}, rand.Reader)
		if err == nil {
			// 首次响应只反映已提交的挂单快照。此时审批人可能已经通过其他请求做出决定。
			run.Status, run.TokenUsage = store.RunStatusWaitingApproval, usage
			run.Approval = &store.RunApproval{
				ApprovalID: approval.ApprovalID, Status: approval.Status, ExpiresAt: approval.ExpiresAt,
			}
			writeJSON(w, http.StatusAccepted, runResponseFromResult(requestID, true, store.RunResult{Run: run}))
			return
		}
	default:
		err = store.ErrInvalidApprovalData
	}
	if err != nil {
		failure := issueRunFailure(err, ctx.Err())
		if failure.code != codeRunCommitUnknown && !errors.Is(err, store.ErrIssueRunNotWaiting) &&
			!errors.Is(err, store.ErrIssueDraftExpired) && !errors.Is(err, store.ErrInvalidApprovalData) &&
			!closeFailed(agentFailure{Code: failure.code}) {
			return
		}
		scope.writeIssueRunError(run.ID, err)
		return
	}
	result, err := h.store.GetRunResult(ctx, identity.Membership.TenantID, identity.UserID, run.ID)
	if err != nil {
		scope.writeIssueRunError(run.ID, err)
		return
	}
	writeJSON(w, http.StatusCreated, runResponseFromResult(requestID, true, result))
}

func issueRunFailure(err, parentErr error) approvalHTTPFailure {
	switch {
	case errors.Is(err, store.ErrRunCommitUnknown), errors.Is(err, store.ErrApprovalCommitUnknown):
		return approvalHTTPFailure{500, codeRunCommitUnknown, "run outcome is unknown; check the original conversation"}
	case parentErr != nil:
		return approvalFailureFor(err, parentErr)
	case errors.Is(err, store.ErrRunDraftBudget), errors.Is(err, store.ErrIssueDraftExpired):
		return approvalHTTPFailure{504, codeRequestTimeout, "the request timed out"}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return approvalHTTPFailure{500, codeRunPersistenceFailed, "could not persist the run result"}
	case errors.Is(err, store.ErrIdempotencyConflict):
		return approvalHTTPFailure{409, codeIdempotencyConflict, "idempotency key was reused for a different request"}
	case errors.Is(err, store.ErrConversationNotFound):
		return approvalHTTPFailure{404, codeConversationNotFound, "conversation not found"}
	case errors.Is(err, store.ErrRunNotFound):
		return approvalHTTPFailure{404, codeRunNotFound, "run not found"}
	case errors.Is(err, store.ErrApprovalRequesterUnavailable):
		return approvalHTTPFailure{403, codePermissionDenied, "permission denied"}
	case errors.Is(err, store.ErrConfigActivationNotFound):
		return approvalHTTPFailure{503, codeConfigActivationUnavailable, "configuration activation is unavailable"}
	default:
		return approvalFailureFor(err, nil)
	}
}

func (scope *requestScope) writeIssueRunError(runID string, err error) {
	failure := issueRunFailure(err, scope.ctx.Err())
	scope.state.err, scope.state.code = err, failure.code
	if failure.status == 0 || errors.Is(scope.ctx.Err(), context.Canceled) {
		return
	}
	if failure.status == http.StatusUnauthorized {
		scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeError(scope.recorder, failure.status, scope.requestID, runID, failure.code, failure.message)
}

// serveRunReplay 处理 created=false：running 返回 409，终态读取并返回原结果。
func (h *Handler) serveRunReplay(scope *requestScope, identity auth.CurrentIdentity, run store.Run) {
	w, state, requestID, ctx := scope.recorder, scope.state, scope.requestID, scope.ctx
	if run.Mode != store.RunModeCreateIssue && run.Status == store.RunStatusRunning {
		state.code = codeRunInProgress
		writeError(w, http.StatusConflict, requestID, run.ID, codeRunInProgress, "the run is still in progress")
		return
	}

	result, err := h.store.GetRunResult(ctx, identity.Membership.TenantID, identity.UserID, run.ID)
	if err != nil {
		if run.Mode == store.RunModeCreateIssue {
			scope.writeIssueRunError(run.ID, err)
			return
		}
		h.writeRunPersistenceError(w, state, requestID, run.ID, err)
		return
	}
	if result.Run.Status == store.RunStatusRunning {
		state.code = codeRunInProgress
		writeError(w, http.StatusConflict, requestID, run.ID, codeRunInProgress, "the run is still in progress")
		return
	}

	writeJSON(w, http.StatusOK, runResponseFromResult(requestID, false, result))
}

// finishFailedRun 收尾失败的 Run：取消不写响应，其余先落库再返回稳定错误。
func (h *Handler) finishFailedRun(w http.ResponseWriter, state *requestLog, requestID string, ctx context.Context, identity auth.CurrentIdentity, run store.Run, runErr error) {
	failure := classifyAgentFailure(ctx, runErr)

	if failure.Status == 0 {
		// 客户端取消：尽量写 canceled，但不写虚构响应。
		state.code = codeRequestCanceled
		if err := h.persistFailedRun(ctx, identity, run, failure); err != nil {
			state.err = err
		}
		return
	}

	if err := h.persistFailedRun(ctx, identity, run, failure); err != nil {
		state.err = err
		state.code = codeRunPersistenceFailed
		writeError(w, http.StatusInternalServerError, requestID, run.ID,
			codeRunPersistenceFailed, "could not persist the run result")
		return
	}

	state.code = failure.Code
	writeError(w, failure.Status, requestID, run.ID, failure.Code, failure.Message)
}

// persistFailedRun 用脱离请求取消的 Context 写入 failed/canceled 终态。
func (h *Handler) persistFailedRun(ctx context.Context, identity auth.CurrentIdentity, run store.Run, failure agentFailure) error {
	status := store.RunStatusFailed
	code := failure.Code
	if failure.Status == 0 {
		status = store.RunStatusCanceled
		code = codeRequestCanceled
	}

	_, err := h.store.FailRun(context.WithoutCancel(ctx), store.FailRunParams{
		TenantID:   identity.Membership.TenantID,
		UserID:     identity.UserID,
		RunID:      run.ID,
		Status:     status,
		ErrorCode:  code,
		ErrorStage: failure.Stage,
		ErrorOp:    failure.Op,
	})
	return err
}

// writeRunIDFailure 统一处理候选实体 ID 生成失败。
func (h *Handler) writeRunIDFailure(w http.ResponseWriter, state *requestLog, requestID, message string) {
	state.code = codeInternalError
	writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, message)
}

// writeRunPersistenceError 映射读取/写入 Run 结果时的持久化错误。
func (h *Handler) writeRunPersistenceError(w http.ResponseWriter, state *requestLog, requestID, runID string, err error) {
	state.err = err

	if errors.Is(err, context.Canceled) {
		state.code = codeRequestCanceled
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		state.code = codeRequestTimeout
		writeError(w, http.StatusGatewayTimeout, requestID, runID, codeRequestTimeout, "the request timed out")
		return
	}

	state.code = codeRunPersistenceFailed
	writeError(w, http.StatusInternalServerError, requestID, runID,
		codeRunPersistenceFailed, "could not load the run result")
}

// runResponseFromFinish 用成功收尾后的 Run 与 Agent 结果构造响应。
func runResponseFromFinish(
	requestID string,
	finished store.Run,
	answer, summary string,
	toolCalls []store.FinishToolCallParams,
) runResponse {
	response := runResponse{
		RequestID:          requestID,
		OriginalRequestID:  finished.RequestID,
		RunID:              finished.ID,
		ConversationID:     finished.ConversationID,
		UserMessageID:      finished.UserMessageID,
		AssistantMessageID: finished.AssistantMessageID,
		Status:             string(finished.Status),
		Model:              finished.Model,
		Created:            true,
		Answer:             answer,
		AnalysisSummary:    summary,
		ToolCalls:          toolCallResponsesFromFinish(toolCalls),
		TokenUsage:         tokenUsageResponseOf(finished.TokenUsage),
		CreatedAt:          finished.CreatedAt,
		FinishedAt:         finished.FinishedAt,
	}
	response.Async = asyncRunResponseOf(finished.Async)
	response.setDocumentAnswer(finished)
	return response
}

// runResponseFromResult 用存储的完整结果构造重放响应。
func runResponseFromResult(requestID string, created bool, result store.RunResult) runResponse {
	response := runResponse{
		RequestID:          requestID,
		OriginalRequestID:  result.Run.RequestID,
		RunID:              result.Run.ID,
		ConversationID:     result.Run.ConversationID,
		UserMessageID:      result.Run.UserMessageID,
		AssistantMessageID: result.Run.AssistantMessageID,
		Status:             string(result.Run.Status),
		Model:              result.Run.Model,
		Created:            created,
		Answer:             result.Answer,
		AnalysisSummary:    result.Run.AnalysisSummary,
		ToolCalls:          toolCallResponses(result.ToolCalls),
		TokenUsage:         tokenUsageResponseOf(result.Run.TokenUsage),
		ErrorCode:          result.Run.ErrorCode,
		ErrorStage:         result.Run.ErrorStage,
		ErrorOp:            result.Run.ErrorOp,
		CreatedAt:          result.Run.CreatedAt,
		FinishedAt:         result.Run.FinishedAt,
	}
	response.Async = asyncRunResponseOf(result.Run.Async)
	if result.Run.Mode == store.RunModeCreateIssue {
		response.Mode = string(result.Run.Mode)
		if result.Run.Status == store.RunStatusSucceeded {
			response.IssueID = result.IssueID
		}
		if result.Run.Approval != nil {
			response.Approval = &runApprovalResponse{ApprovalID: result.Run.Approval.ApprovalID,
				Status: string(result.Run.Approval.Status), ExpiresAt: result.Run.Approval.ExpiresAt.UTC()}
		}
	}
	response.setDocumentAnswer(result.Run)
	return response
}

// asyncRunResponseOf 把持久化的异步快照压缩成安全的 HTTP 投影。
func asyncRunResponseOf(snapshot *store.AsyncExecutionSnapshot) *asyncRunResponse {
	if snapshot == nil {
		return nil
	}
	return &asyncRunResponse{
		DispatchStatus: string(snapshot.DispatchStatus),
		DeadlineAt:     snapshot.DeadlineAt.UTC(),
	}
}

// 首次响应、GET 和重放都以 Store 返回的模式与快照为准；auto 不新增响应字段。
// 文档失败/运行中只标识模式，不把部分执行元数据包装成成功结果。
func (r *runResponse) setDocumentAnswer(run store.Run) {
	if run.Mode == store.RunModeDocuments {
		r.Mode = string(run.Mode)
		if run.Status == store.RunStatusSucceeded {
			r.DocumentAnswer = documentAnswerFromStore(run.DocumentAnswer)
		}
	}
}

// toolCallResponses 从存储模型构造工具响应；没有工具时返回空数组而不是 null。
func toolCallResponses(calls []store.ToolCall) []toolCallResponse {
	out := make([]toolCallResponse, 0, len(calls))
	for _, call := range calls {
		out = append(out, toolCallResponse{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return out
}

// toolCallResponsesFromFinish 从收尾参数构造工具响应。
func toolCallResponsesFromFinish(calls []store.FinishToolCallParams) []toolCallResponse {
	out := make([]toolCallResponse, 0, len(calls))
	for _, call := range calls {
		out = append(out, toolCallResponse{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return out
}

// tokenUsageResponseOf 把存储用量转成响应；nil 表示没有完整计量。
func tokenUsageResponseOf(usage *store.TokenUsage) *tokenUsageResponse {
	if usage == nil {
		return nil
	}
	return &tokenUsageResponse{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	}
}

// finishToolCalls 把 Agent 工具记录转换为收尾参数。
func finishToolCalls(calls []agent.ToolCall) []store.FinishToolCallParams {
	out := make([]store.FinishToolCallParams, 0, len(calls))
	for _, call := range calls {
		out = append(out, store.FinishToolCallParams{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return out
}

// tokenUsageFromAgent 把 Agent 汇总计量转换为 Store 参数。
func tokenUsageFromAgent(usage *llm.Usage) *store.TokenUsage {
	if usage == nil {
		return nil
	}
	return &store.TokenUsage{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	}
}

// writeRunError 把 StartRun 错误映射为稳定的 HTTP 响应。
func (h *Handler) writeRunError(w http.ResponseWriter, state *requestLog, requestID string, err error) {
	state.err = err

	switch {
	case errors.Is(err, context.Canceled):
		state.code = codeRequestCanceled
	case errors.Is(err, context.DeadlineExceeded):
		state.code = codeRequestTimeout
		writeError(w, http.StatusGatewayTimeout, requestID, "", codeRequestTimeout, "the request timed out")
	case errors.Is(err, store.ErrConversationNotFound):
		state.code = codeConversationNotFound
		writeError(w, http.StatusNotFound, requestID, "", codeConversationNotFound, "conversation not found")
	case errors.Is(err, store.ErrApprovalApproverUnavailable):
		state.code = codeApproverNotAvailable
		writeError(w, http.StatusNotFound, requestID, "", codeApproverNotAvailable, "approver is not available")
	case errors.Is(err, store.ErrApprovalRequesterUnavailable):
		state.code = codePermissionDenied
		writeError(w, http.StatusForbidden, requestID, "", codePermissionDenied, "requester is not eligible")
	case errors.Is(err, store.ErrApprovalSelfApproval):
		state.code = codeApprovalSelf
		writeError(w, http.StatusForbidden, requestID, "", codeApprovalSelf, "self approval is forbidden")
	case errors.Is(err, store.ErrRunDraftBudget):
		state.code = codeRequestTimeout
		writeError(w, http.StatusGatewayTimeout, requestID, "", codeRequestTimeout, "the request timed out")
	case errors.Is(err, store.ErrIdempotencyConflict):
		state.code = codeIdempotencyConflict
		writeError(w, http.StatusConflict, requestID, "", codeIdempotencyConflict,
			"idempotency key was reused for a different request")
	case errors.Is(err, store.ErrInvalidInput):
		state.code = codeInvalidRequest
		writeError(w, http.StatusBadRequest, requestID, "", codeInvalidRequest, "invalid request")
	case errors.Is(err, store.ErrConfigActivationNotFound):
		state.code = codeConfigActivationUnavailable
		writeError(w, http.StatusServiceUnavailable, requestID, "", codeConfigActivationUnavailable,
			"configuration activation is unavailable")
	default:
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not create the run")
	}
}
