package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// 请求处理共用的稳定错误码。
const (
	codeUnsupportedMedia = "UNSUPPORTED_MEDIA_TYPE"
	codeRequestTooLarge  = "REQUEST_TOO_LARGE"
	codeInvalidRequest   = "INVALID_REQUEST"
	codeInternalError    = "INTERNAL_ERROR"
	codeRequestCanceled  = "REQUEST_CANCELED"
	codeRequestTimeout   = "REQUEST_TIMEOUT"
)

// requestIDHeader 是 request ID 的响应头名称，成功与错误响应共用。
const requestIDHeader = "X-Request-ID"

// requestOptions 是一次 JSON POST 请求的公共参数。
type requestOptions struct {
	// timeout 是本请求的总预算；不同路由使用不同的上限。
	timeout time.Duration
	// msg 是结束日志的 msg 字段。
	msg string
}

// requestScope 持有一次请求的 recorder、日志状态、request ID 与请求 Context。
//
// 由 JSON 请求、查询请求或生产门禁创建，调用方必须 defer scope.finish()：
// 无论成功、失败还是提前返回，都只写一条结束日志。
type requestScope struct {
	handler   *Handler
	recorder  *statusRecorder
	state     *requestLog
	requestID string
	ctx       context.Context
	cancel    context.CancelFunc
	start     time.Time
}

// beginJSONRequest 完成 JSON POST 路由共用的前置流程：
//
//  1. 包装 ResponseWriter 并准备结束日志状态；
//  2. 生成 request ID（失败直接 500）；
//  3. 校验方法（405 + Allow）与 Content-Type（415）；
//  4. 建立请求 deadline，并给真实连接设置读 deadline。
//
// ok=false 表示已经写出响应，调用方返回即可；finish 仍需执行以产生结束日志。
func (h *Handler) beginJSONRequest(w http.ResponseWriter, r *http.Request, opts requestOptions) (*requestScope, bool) {
	recorder := &statusRecorder{ResponseWriter: w}
	scope := &requestScope{
		handler:  h,
		recorder: recorder,
		state:    &requestLog{msg: opts.msg},
		start:    time.Now(),
	}

	requestID, err := h.newRequestID()
	if err != nil {
		// 该分支发生在方法/Content-Type 校验与读 deadline 之前：如果请求声明了
		// body 但还没读，net/http 的自动 drain 会让这个 500 迟迟发不出去。
		closeUnreadBody(recorder, r)
		scope.state.code = codeInternalError
		writeError(recorder, http.StatusInternalServerError, "", "", codeInternalError, "could not generate request id")
		return scope, false
	}
	scope.requestID = requestID
	scope.state.requestID = requestID
	recorder.Header().Set(requestIDHeader, requestID)

	if r.Method != http.MethodPost {
		recorder.Header().Set("Allow", http.MethodPost)
		closeUnreadBody(recorder, r)
		scope.state.code = codeMethodNotAllowed
		writeError(recorder, http.StatusMethodNotAllowed, requestID, "", codeMethodNotAllowed, "method not allowed")
		return scope, false
	}

	if !isJSONContentType(r.Header.Get("Content-Type")) {
		closeUnreadBody(recorder, r)
		scope.state.code = codeUnsupportedMedia
		writeError(recorder, http.StatusUnsupportedMediaType, requestID, "", codeUnsupportedMedia, "content type must be application/json")
		return scope, false
	}

	deadline := time.Now().Add(opts.timeout)
	scope.ctx, scope.cancel = context.WithDeadline(r.Context(), deadline)

	// 派生 Context 不会中断已经阻塞的网络 Read，必须同时给连接设置读超时，
	// 否则 body 读取可以无限期拖住这个请求，整请求预算形同虚设。
	// Recorder 等不支持设置 deadline 的写入方会返回错误，此时只影响单元测试。
	//
	// 这里刻意不在请求结束时清零：如果 body 没读完（读超时/取消），服务端在写响应
	// 前会尝试 drain 剩余 body，清零会让它重新无限等待，客户端永远收不到 504。
	// 保留下来的 deadline 最多只影响同一连接上后续请求的空闲时长（超时后关闭连接）。
	_ = http.NewResponseController(recorder.ResponseWriter).SetReadDeadline(deadline)

	return scope, true
}

// prepareAuthenticatedJSON 在已认证的生产 scope 上补做 JSON POST 的
// Content-Type 检查与连接读 deadline；沿用认证前建立的整请求预算。
func (h *Handler) prepareAuthenticatedJSON(scope *requestScope, r *http.Request) bool {
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		closeUnreadBody(scope.recorder, r)
		scope.state.code = codeUnsupportedMedia
		writeError(scope.recorder, http.StatusUnsupportedMediaType, scope.requestID, "",
			codeUnsupportedMedia, "content type must be application/json")
		return false
	}
	// 使用实际 Context deadline，包含父请求可能更短的截止时间，不重新计时。
	if deadline, ok := scope.ctx.Deadline(); ok {
		_ = http.NewResponseController(scope.recorder.ResponseWriter).SetReadDeadline(deadline)
	}
	return true
}

// prepareAuthenticatedQuery 在已认证的生产 scope 上补做 GET 查询的
// 空 body 检查；查询继续使用认证前建立的预算。
func (h *Handler) prepareAuthenticatedQuery(scope *requestScope, r *http.Request) bool {
	if r.ContentLength != 0 {
		closeUnreadBody(scope.recorder, r)
		scope.writeQueryError(store.ErrInvalidInput)
		return false
	}
	return true
}

// requireIdentity 从本次请求 Context 读取可信身份；缺失时按未认证拒绝。
// 生产请求由认证门禁写入身份，业务 Handler 不自行解析 Token 或回退 local。
func (s *requestScope) requireIdentity() (auth.CurrentIdentity, bool) {
	identity, ok := auth.IdentityFromContext(s.ctx)
	if !ok {
		s.writeAuthenticationError(auth.ErrUnauthenticated, auth.LoginResult{})
		return auth.CurrentIdentity{}, false
	}
	return identity, true
}

// finish 释放请求 Context 并写出唯一的结束日志。
func (s *requestScope) finish() {
	if s.cancel != nil {
		s.cancel()
	}
	s.state.status = s.recorder.status
	s.state.duration = time.Since(s.start)
	s.handler.logRequest(s.state)
}

// closeUnreadBody 在请求声明了 body、但本路由不消费它时声明连接即将关闭。
//
// net/http 在 handler 返回后会尝试 drain 最多 256 KiB 的剩余 body 以便复用连接；
// 这些路径没有读超时，慢速客户端会让已经生成的响应迟迟发不出去。显式
// Connection: close 会让服务端跳过 drain，直接发送响应并关闭连接。
// 没有 body 的请求（ContentLength == 0）不受影响，keep-alive 保持原样。
func closeUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		w.Header().Set("Connection", "close")
	}
}

// beginQueryRequest 完成 GET 查询的前置流程。
// 查询不读取 body，也不设置连接读 deadline；有声明的 body 在早返回时关闭连接。
func (h *Handler) beginQueryRequest(w http.ResponseWriter, r *http.Request, msg, allow string) (*requestScope, bool) {
	scope := &requestScope{
		handler: h, recorder: &statusRecorder{ResponseWriter: w},
		state: &requestLog{msg: msg}, start: time.Now(),
	}
	scope.recorder.Header().Set("Cache-Control", "no-store")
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
	if r.Method != http.MethodGet {
		closeUnreadBody(scope.recorder, r)
		scope.recorder.Header().Set("Allow", allow)
		scope.state.code = codeMethodNotAllowed
		writeError(scope.recorder, http.StatusMethodNotAllowed, requestID, "", codeMethodNotAllowed, "method not allowed")
		return scope, false
	}
	if r.ContentLength != 0 {
		closeUnreadBody(scope.recorder, r)
		scope.writeQueryError(store.ErrInvalidInput)
		return scope, false
	}
	scope.ctx, scope.cancel = context.WithTimeout(r.Context(), h.config.PersistenceTimeout)
	return scope, true
}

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

// requestLog 汇总一次请求的结束日志字段。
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
