package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/issue"
	"agent-v2/internal/llm"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// /agent 与 Run 执行共用的稳定错误码。
const (
	codeModelNotConfigured     = "MODEL_NOT_CONFIGURED"
	codeRateLimited            = "LLM_RATE_LIMITED"
	codeAgentFailed            = "AGENT_FAILED"
	codeModelAccessNotApproved = "MODEL_ACCESS_NOT_APPROVED"
)

// maxQuestionRunes 是 question 去空白后的最大字符数。
const maxQuestionRunes = 4000

// ---------------------------------------------------------------------------
// 请求与响应 DTO
// ---------------------------------------------------------------------------

// agentRequest 是 POST /agent 的请求体。
type agentRequest struct {
	Question string          `json:"question"`
	Mode     json.RawMessage `json:"mode"`
}

// toolCall 是响应里的单条工具轨迹，字段名与 agent.ToolCall 对齐。
type toolCall struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// agentResponse 是 POST /agent 的成功响应体。
type agentResponse struct {
	RequestID      string                  `json:"request_id"`
	RunID          string                  `json:"run_id"`
	Answer         string                  `json:"answer"`
	ToolCalls      []toolCall              `json:"tool_calls"`
	Mode           string                  `json:"mode,omitempty"`
	DocumentAnswer *documentAnswerResponse `json:"document_answer,omitempty"`
}

// ---------------------------------------------------------------------------
// 请求编排
// ---------------------------------------------------------------------------

// serveAgent 处理 POST /agent。
//
// 处理顺序固定为：request ID → 方法 → Content-Type → 请求体与 Question 校验
// → 模型是否配置 → run ID → 调用 Agent。这样同一个非法请求不会因为是否配置
// 模型而得到不同结果。
func (h *Handler) serveAgent(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.AgentRequestTimeout, msg: "agent request"})
	defer scope.finish()
	if !ok {
		return
	}
	h.handleAgent(scope, r)
}

// handleAgent 在已认证的生产 scope 上执行；身份缺失时按未认证拒绝。
func (h *Handler) handleAgent(scope *requestScope, r *http.Request) {
	w := scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx
	// 身份只从请求 Context 读取；Agent 入口和工具执行都会再次检查权限。
	_, ok := scope.requireIdentity()
	if !ok {
		return
	}

	// MaxBytesReader 通过内部接口在写入方上做 requestTooLarge 标记，
	// 必须传原始 ResponseWriter；recorder 会遮住该标记，导致服务端不知道
	// 请求体超限、无法按原生方式关闭连接。
	question, mode, bodyConsumed, problem := decodeAgentRequest(ctx, scope.recorder.ResponseWriter, r)
	if problem != nil {
		if !bodyConsumed {
			closeUnreadBody(w, r)
		}
		state.code = problem.code
		if problem.status == 0 {
			// 读取期间客户端断开：没有响应接收方，不写虚构状态码。
			return
		}
		writeError(w, problem.status, requestID, "", problem.code, problem.message)
		return
	}

	if h.agent == nil {
		state.code = codeModelNotConfigured
		writeError(w, http.StatusServiceUnavailable, requestID, "", codeModelNotConfigured, "model is not configured")
		return
	}

	runID, err := h.newRunID()
	if err != nil {
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not generate run id")
		return
	}
	state.runID = runID

	result, err := h.executeAgent(ctx, question, mode)
	if err != nil {
		state.err = err

		status, code, message := classifyAgentError(ctx, err)
		state.code = code
		if status == 0 {
			// 客户端已断开或主动取消：没有响应接收方，不写虚构状态码。
			return
		}
		writeError(w, status, requestID, runID, code, message)
		return
	}

	state.toolCalls = len(result.ToolCalls)
	state.counted = true

	response := agentResponse{
		RequestID: requestID,
		RunID:     runID,
		Answer:    result.Answer.Answer,
		ToolCalls: toToolCalls(result.ToolCalls),
	}
	if mode == store.RunModeDocuments {
		response.Mode = string(mode)
		response.DocumentAnswer = documentAnswerFromAgent(result.DocumentAnswer)
	}
	writeJSON(w, http.StatusOK, response)
}

// ---------------------------------------------------------------------------
// 请求校验
// ---------------------------------------------------------------------------

// decodeAgentRequest 有界、严格地解析请求体并校验 Question 和模式。
//
// ctx 是本请求的总预算：读取期间客户端断开映射为「不写响应」，预算到期映射为
// 504，两者都不应该变成 400。
func decodeAgentRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) (string, store.RunMode, bool, *requestProblem) {
	var payload agentRequest
	consumed, problem := readStrictJSONObject(ctx, w, r, &payload)
	if problem != nil {
		return "", "", consumed, problem
	}

	question := strings.TrimSpace(payload.Question)
	if question == "" {
		return "", "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must not be empty"}
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		return "", "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is too long"}
	}

	mode, problem := parseRunMode(payload.Mode)
	return question, mode, true, problem
}

// executeAgent 只接受已校验的模式；两个 HTTP 入口都在模型配置检查之后调用。
// 文档模式直接进入固定文档链，不经过自动工具决策，也不在失败后回退。
func (h *Handler) executeAgent(ctx context.Context, question string, mode store.RunMode, model ...string) (agent.Result, error) {
	selectedModel := ""
	if len(model) > 0 {
		selectedModel = model[0]
	}
	switch mode {
	case store.RunModeDocuments:
		return h.agent.RunDocumentsWithModel(ctx, question, selectedModel)
	case store.RunModeAuto:
		return h.agent.RunWithModel(ctx, question, selectedModel)
	default:
		return agent.Result{}, store.ErrInvalidInput
	}
}

// parseRunMode 不修剪或宽松匹配；RawMessage 让省略与显式 null 保持可区分。
func parseRunMode(raw json.RawMessage) (store.RunMode, *requestProblem) {
	if len(raw) == 0 {
		return store.RunModeAuto, nil
	}
	var mode store.RunMode
	if isJSONNull(raw) || json.Unmarshal(raw, &mode) != nil ||
		(mode != store.RunModeAuto && mode != store.RunModeDocuments) {
		return "", &requestProblem{
			status: http.StatusBadRequest, code: codeInvalidRequest, message: "mode must be auto or documents",
		}
	}
	return mode, nil
}

// ---------------------------------------------------------------------------
// 错误映射
// ---------------------------------------------------------------------------

// classifyAgentError 把 Agent 错误映射成稳定的 (HTTP 状态, code, message)。
//
// status 为 0 表示客户端已取消、不应写响应。
//
// 必须传入本次请求的 Context：工具自身有 2 秒预算，它的 DeadlineExceeded 只代表
// 工具失败，不代表整请求超时。只有请求 Context 自己到期才映射 504。
// agentFailure 是 /agent 与 runs 共享的失败分类结果。
//
// Status 为 0 表示客户端已取消：不写响应，只记录日志。
type agentFailure struct {
	Status  int
	Code    string
	Message string
	Stage   string
	Op      string
}

// classifyAgentFailure 把 Agent 错误映射为稳定的 HTTP 状态、code 与 Stage/Op。
//
// 请求级结束优先：客户端取消不写响应，请求预算到期才是整请求 504。
func classifyAgentFailure(ctx context.Context, err error) agentFailure {
	failure := agentFailure{
		Status:  http.StatusBadGateway,
		Code:    codeAgentFailed,
		Message: "agent request failed",
	}

	var stageErr *agent.StageError
	if errors.As(err, &stageErr) {
		failure.Stage = string(stageErr.Stage)
		failure.Op = stageErr.Op
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			return agentFailure{
				Status: 0,
				Code:   codeRequestCanceled,
				Stage:  failure.Stage,
				Op:     failure.Op,
			}
		}
		return agentFailure{
			Status:  http.StatusGatewayTimeout,
			Code:    codeRequestTimeout,
			Message: "the request timed out",
			Stage:   failure.Stage,
			Op:      failure.Op,
		}
	}

	if errors.Is(err, context.Canceled) {
		return agentFailure{
			Status: 0,
			Code:   codeRequestCanceled,
			Stage:  failure.Stage,
			Op:     failure.Op,
		}
	}

	// 仓库不存在、停用或跨团队与角色不足使用同一 403，避免泄露仓库是否存在。
	if errors.Is(err, gitrepo.ErrRepositoryUnavailable) {
		return agentFailure{
			Status: http.StatusForbidden, Code: codePermissionDenied,
			Message: "permission denied", Stage: failure.Stage, Op: failure.Op,
		}
	}
	// 任一提交未获团队/仓库批准是稳定 403；不能返回部分提交或伪装成未找到。
	if errors.Is(err, gitrepo.ErrModelAccessNotApproved) {
		return agentFailure{
			Status: http.StatusForbidden, Code: codeModelAccessNotApproved,
			Message: "model access is not approved", Stage: failure.Stage, Op: failure.Op,
		}
	}
	// Git 局部预算耗尽、查库/目录/解析故障都是内部错误；整请求超时已在上方优先处理。
	if errors.Is(err, gitrepo.ErrGitReadTimeout) || errors.Is(err, tool.ErrCommitLookupFailed) {
		return agentFailure{
			Status: http.StatusInternalServerError, Code: codeInternalError,
			Message: "could not complete the request", Stage: failure.Stage, Op: failure.Op,
		}
	}

	// 日志外发未批准是稳定 403；局部预算/查询/行校验故障是内部错误。
	if errors.Is(err, errorlog.ErrModelAccessNotApproved) {
		return agentFailure{
			Status: http.StatusForbidden, Code: codeModelAccessNotApproved,
			Message: "model access is not approved", Stage: failure.Stage, Op: failure.Op,
		}
	}
	if errors.Is(err, errorlog.ErrSearchTimeout) || errors.Is(err, tool.ErrErrorLogSearchFailed) {
		return agentFailure{
			Status: http.StatusInternalServerError, Code: codeInternalError,
			Message: "could not complete the request", Stage: failure.Stage, Op: failure.Op,
		}
	}

	// Issue 外发未批准是稳定 403；查询/存量数据故障是内部错误，不能伪装成模型故障。
	if errors.Is(err, issue.ErrModelAccessNotApproved) {
		return agentFailure{
			Status: http.StatusForbidden, Code: codeModelAccessNotApproved,
			Message: "model access is not approved", Stage: failure.Stage, Op: failure.Op,
		}
	}
	if errors.Is(err, tool.ErrIssueLookupFailed) {
		return agentFailure{
			Status: http.StatusInternalServerError, Code: codeInternalError,
			Message: "could not complete the request", Stage: failure.Stage, Op: failure.Op,
		}
	}

	// MCP 委派/客户端错误必须先于通用分支分类，避免局部取消被误报为客户端取消，
	// 也避免远端内部故障被伪装成协议错误。
	switch {
	case errors.Is(err, mcpclient.ErrExpiredCredential):
		return agentFailure{
			Status: http.StatusUnauthorized, Code: codeUnauthenticated, Message: "authentication required",
			Stage: failure.Stage, Op: failure.Op,
		}
	case errors.Is(err, mcpclient.ErrRemoteInternal),
		errors.Is(err, mcpclient.ErrInvalidClientConfig),
		errors.Is(err, auth.ErrMCPDelegation),
		errors.Is(err, auth.ErrMCPTokenLifetime),
		errors.Is(err, auth.ErrTokenManager),
		errors.Is(err, auth.ErrTokenSigning),
		errors.Is(err, auth.ErrInvalidTokenIdentity):
		return agentFailure{
			Status: http.StatusInternalServerError, Code: codeInternalError,
			Message: "could not complete the request", Stage: failure.Stage, Op: failure.Op,
		}
	}

	// 身份、成员关系或角色在本次执行中失效：返回稳定的 401/403，不归为上游故障。
	switch {
	case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, agent.ErrIssueDraftIdentityChanged):
		return agentFailure{
			Status: http.StatusUnauthorized, Code: codeUnauthenticated, Message: "authentication required",
			Stage: failure.Stage, Op: failure.Op,
		}
	case errors.Is(err, auth.ErrTenantAccessDenied):
		return agentFailure{
			Status: http.StatusForbidden, Code: codeTenantAccessDenied, Message: "tenant access denied",
			Stage: failure.Stage, Op: failure.Op,
		}
	case errors.Is(err, auth.ErrPermissionDenied):
		return agentFailure{
			Status: http.StatusForbidden, Code: codePermissionDenied, Message: "permission denied",
			Stage: failure.Stage, Op: failure.Op,
		}
	case errors.Is(err, document.ErrModelAccessNotApproved):
		return agentFailure{
			Status: http.StatusForbidden, Code: "MODEL_ACCESS_NOT_APPROVED", Message: "document model access not approved",
			Stage: failure.Stage, Op: failure.Op,
		}
	case errors.Is(err, auth.ErrIdentityOperation), errors.Is(err, auth.ErrIdentityService), errors.Is(err, auth.ErrIdentityContext):
		return agentFailure{
			Status: http.StatusInternalServerError, Code: codeInternalError, Message: "identity check failed",
			Stage: failure.Stage, Op: failure.Op,
		}
	}

	var llmErr *llm.Error
	if errors.As(err, &llmErr) {
		switch llmErr.Code {
		case llm.CodeCanceled:
			return agentFailure{
				Status: 0,
				Code:   codeRequestCanceled,
				Stage:  failure.Stage,
				Op:     failure.Op,
			}
		case llm.CodeTimeout:
			return agentFailure{
				Status:  http.StatusGatewayTimeout,
				Code:    codeRequestTimeout,
				Message: "the model request timed out",
				Stage:   failure.Stage,
				Op:      failure.Op,
			}
		case llm.CodeRateLimited:
			return agentFailure{
				Status:  http.StatusTooManyRequests,
				Code:    codeRateLimited,
				Message: "the model rate limited the request",
				Stage:   failure.Stage,
				Op:      failure.Op,
			}
		}
	}

	return failure
}

// classifyAgentError 保留原有签名，供 /agent 使用。
func classifyAgentError(ctx context.Context, err error) (int, string, string) {
	failure := classifyAgentFailure(ctx, err)
	return failure.Status, failure.Code, failure.Message
}

// toToolCalls 把 Agent 的工具轨迹映射成响应 DTO；没有工具时返回空切片而不是 nil，
// 保证 JSON 里是 []。
func toToolCalls(calls []agent.ToolCall) []toolCall {
	converted := make([]toolCall, 0, len(calls))
	for _, call := range calls {
		converted = append(converted, toolCall{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return converted
}

// parseRunModeForRun 与 /agent 的 parseRunMode 分开：只有持久化 Run 接受 create_issue。
// parseRunModeForRun 解析 POST /conversations/{id}/runs 的 mode 字段，
// 允许 auto、documents、create_issue。
func parseRunModeForRun(raw json.RawMessage) (store.RunMode, *requestProblem) {
	if len(raw) == 0 {
		return store.RunModeAuto, nil
	}
	var mode store.RunMode
	if isJSONNull(raw) || json.Unmarshal(raw, &mode) != nil ||
		(mode != store.RunModeAuto && mode != store.RunModeDocuments && mode != store.RunModeCreateIssue) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "mode must be auto, documents or create_issue"}
	}
	return mode, nil
}

// parseApproverForRun 只接受 create_issue 的精确候选 ID；旧模式即使传 null 也拒绝。
func parseApproverForRun(raw json.RawMessage, mode store.RunMode) (string, *requestProblem) {
	if mode != store.RunModeCreateIssue {
		if len(raw) != 0 {
			return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "approver_user_id is only allowed for create_issue"}
		}
		return "", nil
	}
	if len(raw) == 0 || isJSONNull(raw) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "approver_user_id is required"}
	}
	var id string
	if json.Unmarshal(raw, &id) != nil || !validTeamMemberHTTPID(id) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "approver_user_id is invalid"}
	}
	return id, nil
}
