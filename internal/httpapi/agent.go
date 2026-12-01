package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/jsonstrict"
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
	// maxAgentBodyBytes 是 POST /agent 请求体的上限（16 KiB）。
	maxAgentBodyBytes = 16 << 10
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
	recorder := &statusRecorder{ResponseWriter: w}
	w = recorder

	state := &requestLog{}
	start := time.Now()
	defer func() {
		state.status = recorder.status
		state.duration = time.Since(start)
		h.logRequest(state)
	}()

	requestID, err := h.newRequestID()
	if err != nil {
		// 该分支发生在方法/Content-Type 校验与读 deadline 之前：如果请求声明了
		// body 但还没读，net/http 的自动 drain 会让这个 500 迟迟发不出去。
		closeUnreadBody(w, r)
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, "", "", codeInternalError, "could not generate request id")
		return
	}
	state.requestID = requestID
	w.Header().Set(requestIDHeader, requestID)

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		closeUnreadBody(w, r)
		state.code = codeMethodNotAllowed
		writeError(w, http.StatusMethodNotAllowed, requestID, "", codeMethodNotAllowed, "method not allowed")
		return
	}

	if !isJSONContentType(r.Header.Get("Content-Type")) {
		closeUnreadBody(w, r)
		state.code = codeUnsupportedMedia
		writeError(w, http.StatusUnsupportedMediaType, requestID, "", codeUnsupportedMedia, "content type must be application/json")
		return
	}

	deadline := time.Now().Add(h.requestTimeout)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	// 派生 Context 不会中断已经阻塞的网络 Read，必须同时给连接设置读超时，
	// 否则 body 读取可以无限期拖住这个请求，整请求预算形同虚设。
	// Recorder 等不支持设置 deadline 的写入方会返回错误，此时只影响单元测试。
	//
	// 这里刻意不在请求结束时清零：如果 body 没读完（读超时/取消），服务端在写响应
	// 前会尝试 drain 剩余 body，清零会让它重新无限等待，客户端永远收不到 504。
	// 保留下来的 deadline 最多只影响同一连接上后续请求的空闲时长（超时后关闭连接）。
	controller := http.NewResponseController(recorder.ResponseWriter)
	_ = controller.SetReadDeadline(deadline)

	// MaxBytesReader 通过内部接口在写入方上做 requestTooLarge 标记，
	// 必须传原始 ResponseWriter；recorder 会遮住该标记，导致服务端不知道
	// 请求体超限、无法按原生方式关闭连接。
	question, bodyConsumed, problem := decodeAgentQuestion(ctx, recorder.ResponseWriter, r)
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

	h.logger.Info("agent request", append(attributes, safeErrorAttributes(state.err)...)...)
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
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAgentBodyBytes))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// 连接读超时会让 net/http 取消请求 Context，所以「已取消」不能直接
			// 当成客户端断开：先看本请求自己的 deadline 是否已经过去。
			if errors.Is(ctxErr, context.DeadlineExceeded) || requestDeadlinePassed(ctx) {
				return "", false, &requestProblem{status: http.StatusGatewayTimeout, code: codeRequestTimeout, message: "the request timed out"}
			}
			return "", false, &requestProblem{status: 0, code: codeRequestCanceled}
		}

		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return "", false, &requestProblem{status: http.StatusRequestEntityTooLarge, code: codeRequestTooLarge, message: "request body is too large"}
		}
		return "", false, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "could not read request body"}
	}

	if !utf8.Valid(body) {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body must be valid UTF-8"}
	}

	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed[0] != '{' {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body must be a JSON object"}
	}

	// 重复 key 与大小写变体字段都不能进入模型：前者靠递归检查，后者靠精确字段名。
	if err := jsonstrict.Check(body); err != nil {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body is not valid JSON"}
	}

	var payload agentRequest
	if err := jsonstrict.CheckExactFields(body, &payload); err != nil {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body has an unknown field"}
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body is not valid JSON"}
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body must contain exactly one JSON value"}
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
func classifyAgentError(ctx context.Context, err error) (int, string, string) {
	// 请求级结束优先：客户端取消不写响应，请求预算到期才是整请求 504。
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			return 0, codeRequestCanceled, ""
		}
		return http.StatusGatewayTimeout, codeRequestTimeout, "the request timed out"
	}

	if errors.Is(err, context.Canceled) {
		return 0, codeRequestCanceled, ""
	}

	var llmErr *llm.Error
	if errors.As(err, &llmErr) {
		switch llmErr.Code {
		case llm.CodeCanceled:
			return 0, codeRequestCanceled, ""
		case llm.CodeTimeout:
			return http.StatusGatewayTimeout, codeRequestTimeout, "the model request timed out"
		case llm.CodeRateLimited:
			return http.StatusTooManyRequests, codeRateLimited, "the model rate limited the request"
		}
	}

	// 走到这里请求预算仍然存活：残留的 DeadlineExceeded 只可能来自工具自身预算，
	// 属于工具失败，不能冒充整请求超时。
	return http.StatusBadGateway, codeAgentFailed, "agent request failed"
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
