package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/llm"
	"agent-v2/internal/tool"
)

// /agent 专用的稳定错误码。路由层的 NOT_FOUND / METHOD_NOT_ALLOWED 在 handler.go。
const (
	codeUnsupportedMedia   = "UNSUPPORTED_MEDIA_TYPE"
	codeRequestTooLarge    = "REQUEST_TOO_LARGE"
	codeInvalidRequest     = "INVALID_REQUEST"
	codeModelNotConfigured = "MODEL_NOT_CONFIGURED"
	codeInternalError      = "INTERNAL_ERROR"
	codeRequestCanceled    = "REQUEST_CANCELED"
	codeRequestTimeout     = "REQUEST_TIMEOUT"
	codeRateLimited        = "LLM_RATE_LIMITED"
	codeAgentFailed        = "AGENT_FAILED"
)

const (
	// maxRequestBodyBytes 是 JSON POST 请求体的上限（16 KiB）。
	maxRequestBodyBytes = 16 << 10
	// maxQuestionRunes 是 question 去空白后的最大字符数。
	maxQuestionRunes = 4000
)

// ---------------------------------------------------------------------------
// 请求与响应 DTO
// ---------------------------------------------------------------------------

// agentRequest 是 POST /agent 的请求体。
type agentRequest struct {
	Question string `json:"question"`
}

// toolCall 是响应里的单条工具轨迹，字段名与 agent.ToolCall 对齐。
type toolCall struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// agentResponse 是 POST /agent 的成功响应体。
type agentResponse struct {
	RequestID string     `json:"request_id"`
	RunID     string     `json:"run_id"`
	Answer    string     `json:"answer"`
	ToolCalls []toolCall `json:"tool_calls"`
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

	w = scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx

	// MaxBytesReader 通过内部接口在写入方上做 requestTooLarge 标记，
	// 必须传原始 ResponseWriter；recorder 会遮住该标记，导致服务端不知道
	// 请求体超限、无法按原生方式关闭连接。
	question, bodyConsumed, problem := decodeAgentQuestion(ctx, scope.recorder.ResponseWriter, r)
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

	result, err := h.agent.Run(ctx, question)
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

	writeJSON(w, http.StatusOK, agentResponse{
		RequestID: requestID,
		RunID:     runID,
		Answer:    result.Answer.Answer,
		ToolCalls: toToolCalls(result.ToolCalls),
	})
}

// ---------------------------------------------------------------------------
// 结束日志
// ---------------------------------------------------------------------------

// statusRecorder 记录实际写出的状态码；未写响应时保持 0（客户端取消）。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

// requestLog 汇总一个 Agent 请求的结束日志字段。
type requestLog struct {
	msg       string
	requestID string
	runID     string
	status    int
	duration  time.Duration
	code      string
	toolCalls int
	counted   bool
	err       error
}

// logRequest 写出唯一的结束日志。
//
// 只记录 ID、状态、耗时与安全分类；不记录 Question、Answer、Prompt、
// 工具参数或工具结果，也不记录原始错误文本。
func (h *Handler) logRequest(state *requestLog) {
	attributes := []any{
		"status", state.status,
		"duration_ms", state.duration.Milliseconds(),
	}
	if state.requestID != "" {
		attributes = append(attributes, "request_id", state.requestID)
	}
	if state.runID != "" {
		attributes = append(attributes, "run_id", state.runID)
	}
	if state.code != "" {
		attributes = append(attributes, "code", state.code)
	}
	if state.counted {
		attributes = append(attributes, "tool_call_count", state.toolCalls)
	}

	msg := state.msg
	if msg == "" {
		msg = "agent request"
	}
	h.logger.Info(msg, append(attributes, safeErrorAttributes(state.err)...)...)
}

// safeErrorAttributes 从已知错误类型里提取可记录的稳定分类。
func safeErrorAttributes(err error) []any {
	if err == nil {
		return nil
	}

	var attributes []any

	var stageErr *agent.StageError
	if errors.As(err, &stageErr) {
		attributes = append(attributes, "stage", string(stageErr.Stage), "op", stageErr.Op)
	}

	var llmErr *llm.Error
	if errors.As(err, &llmErr) {
		attributes = append(attributes, "llm_code", string(llmErr.Code))
	}

	switch {
	case errors.Is(err, tool.ErrUnknownTool):
		attributes = append(attributes, "tool_error", "unknown_tool")
	case errors.Is(err, tool.ErrInvalidArguments):
		attributes = append(attributes, "tool_error", "invalid_arguments")
	case errors.Is(err, tool.ErrToolFailed):
		attributes = append(attributes, "tool_error", "execution_failed")
	}

	return attributes
}

// ---------------------------------------------------------------------------
// 请求校验
// ---------------------------------------------------------------------------

// requestProblem 描述一次请求校验失败。
type requestProblem struct {
	status  int
	code    string
	message string
}

// decodeAgentQuestion 有界、严格地解析请求体并校验 Question。
//
// ctx 是本请求的总预算：读取期间客户端断开映射为「不写响应」，预算到期映射为
// 504，两者都不应该变成 400。
func decodeAgentQuestion(ctx context.Context, w http.ResponseWriter, r *http.Request) (string, bool, *requestProblem) {
	var payload agentRequest
	consumed, problem := readStrictJSONObject(ctx, w, r, &payload)
	if problem != nil {
		return "", consumed, problem
	}

	question := strings.TrimSpace(payload.Question)
	if question == "" {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must not be empty"}
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is too long"}
	}

	return question, true, nil
}

// requestDeadlinePassed 判断本请求的总预算是否已经用尽。
func requestDeadlinePassed(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// isJSONContentType 判断 Content-Type 的媒体类型是否为 application/json。
//
// 允许 charset 之类的合法媒体类型参数；缺失或无法解析都视为不支持。
func isJSONContentType(raw string) bool {
	if raw == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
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
