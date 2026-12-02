// Package httpapi 提供本服务的 HTTP 入口。
//
// GET /health 表示进程可以响应；POST /agent 执行临时请求；
// conversations 与 runs 路由负责持久化写入及只读查询。
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/jsonstrict"
	"agent-v2/internal/store"
)

// 路由层稳定错误码。客户端按 code 分支处理，message 只用于人阅读。
//
// /agent 专用的错误码定义在 agent.go，避免改一个接口的行为要跨文件找常量。
const (
	codeNotFound         = "NOT_FOUND"
	codeMethodNotAllowed = "METHOD_NOT_ALLOWED"
)

// 路由路径，精确匹配："/agent/" 与 "/agent/x" 都属于未注册路径。
const (
	healthPath        = "/health"
	agentPath         = "/agent"
	conversationsPath = "/conversations"
)

// requestIDHeader 是 request ID 的响应头名称，成功与错误响应共用。
const requestIDHeader = "X-Request-ID"

// healthResponse 是 GET /health 的响应体。
type healthResponse struct {
	Status string `json:"status"`
}

// errorResponse 是统一的错误响应体。
//
// request_id / run_id 只在 Agent 请求且已经生成时出现，健康检查与 404/405
// 保持原有结构。
type errorResponse struct {
	RequestID string      `json:"request_id,omitempty"`
	RunID     string      `json:"run_id,omitempty"`
	Error     errorDetail `json:"error"`
}

// errorDetail 只包含稳定错误码和可读信息，不暴露内部堆栈或上游响应。
type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// persistenceStore 是 HTTP 层需要的最小持久化能力。
//
// 只包含当前路由真实调用的方法，不是通用 DB interface；
// *store.Store 在生产中满足它，HTTP 单测使用确定性 Fake。
type persistenceStore interface {
	CreateConversation(context.Context, store.CreateConversationParams) (store.Conversation, error)
	AppendMessage(context.Context, store.AppendMessageParams) (store.Message, error)
	StartRun(context.Context, store.StartRunParams) (store.Run, bool, error)
	FinishRun(context.Context, store.FinishRunParams) (store.Run, error)
	FailRun(context.Context, store.FailRunParams) (store.Run, error)
	GetRunResult(context.Context, string, string) (store.RunResult, error)
	GetConversation(context.Context, string, string) (store.Conversation, error)
	ListMessages(context.Context, store.ListMessagesParams) (store.MessagePage, error)
	ListRuns(context.Context, store.ListRunsParams) ([]store.RunSummary, error)
}

// HandlerConfig 收敛持续增长的运行参数。
type HandlerConfig struct {
	// AgentRequestTimeout 是 POST /agent 的整请求上限。
	AgentRequestTimeout time.Duration
	// PersistenceTimeout 是会话/消息/Run 读写接口的整请求上限。
	PersistenceTimeout time.Duration
	// RunModel 是创建 Run 时写入数据库的模型名，来自服务端配置。
	RunModel string
}

// Handler 是服务的根 Handler。
type Handler struct {
	// agent 为 nil 表示模型未配置：影响执行请求，不影响健康检查和查询。
	agent *agent.Agent
	// store 是会话/消息/Run 的持久化入口，构造时保证非 nil。
	store persistenceStore
	// logger 用于每个请求的结束日志，构造时保证非 nil。
	logger *slog.Logger
	// config 是请求超时与 Run 模型等运行参数。
	config HandlerConfig

	// ID 生成函数私有化，仅同包测试替换，用于确定性覆盖随机源失败。
	newRequestID      func() (string, error)
	newRunID          func() (string, error)
	newConversationID func() (string, error)
	newMessageID      func() (string, error)
}

// NewHandler 返回服务的根 Handler。
//
// agentRunner 为 nil 表示未配置模型；logger 为 nil 时退回 slog.Default()，
// 避免调用方忘记传入时 panic；requestTimeout 必须大于 0，否则返回错误，
// 不隐藏第二个默认值。
func NewHandler(
	agentRunner *agent.Agent,
	persistence persistenceStore,
	logger *slog.Logger,
	config HandlerConfig,
) (*Handler, error) {
	if persistence == nil {
		return nil, errors.New("httpapi: persistence store must not be nil")
	}
	if config.AgentRequestTimeout <= 0 {
		return nil, errors.New("httpapi: agent request timeout must be greater than 0")
	}
	if config.PersistenceTimeout <= 0 {
		return nil, errors.New("httpapi: persistence timeout must be greater than 0")
	}
	config.RunModel = strings.TrimSpace(config.RunModel)
	if config.RunModel == "" || !validText(config.RunModel) {
		return nil, errors.New("httpapi: run model must be a non-empty valid text")
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Handler{
		agent:             agentRunner,
		store:             persistence,
		logger:            logger,
		config:            config,
		newRequestID:      newRequestID,
		newRunID:          newRunID,
		newConversationID: newConversationID,
		newMessageID:      newMessageID,
	}, nil
}

// readStrictJSONObject 有界、严格地读取并解析一个 JSON object 到 target。
//
// 规则与 /agent 一致：16 KiB 上限、合法 UTF-8、单个 JSON object、拒绝重复 key、
// 大小写变体与未知字段，并要求恰好一个 JSON 值。
//
// consumed 表示请求体是否已被完整读取；读取失败时为 false，调用方据此决定
// 要不要关闭未消费 body 的连接。
func readStrictJSONObject(ctx context.Context, w http.ResponseWriter, r *http.Request, target any) (consumed bool, problem *requestProblem) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// 连接读超时会让 net/http 取消请求 Context，所以「已取消」不能直接
			// 当成客户端断开：先看本请求自己的 deadline 是否已经过去。
			if errors.Is(ctxErr, context.DeadlineExceeded) || requestDeadlinePassed(ctx) {
				return false, &requestProblem{status: http.StatusGatewayTimeout, code: codeRequestTimeout, message: "the request timed out"}
			}
			return false, &requestProblem{status: 0, code: codeRequestCanceled}
		}

		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return false, &requestProblem{status: http.StatusRequestEntityTooLarge, code: codeRequestTooLarge, message: "request body is too large"}
		}
		return false, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "could not read request body"}
	}

	if !utf8.Valid(body) {
		return true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body must be valid UTF-8"}
	}

	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed[0] != '{' {
		return true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body must be a JSON object"}
	}

	// 重复 key 与大小写变体字段都不能进入业务：前者靠递归检查，后者靠精确字段名。
	if err := jsonstrict.Check(body); err != nil {
		return true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body is not valid JSON"}
	}

	if err := jsonstrict.CheckExactFields(body, target); err != nil {
		return true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body has an unknown field"}
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body is not valid JSON"}
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "request body must contain exactly one JSON value"}
	}

	return true, nil
}

// requestOptions 是一次 JSON POST 请求的公共参数。
type requestOptions struct {
	// timeout 是本请求的总预算；不同路由使用不同的上限。
	timeout time.Duration
	// msg 是结束日志的 msg 字段。
	msg string
}

// requestScope 持有一次请求的 recorder、日志状态、request ID 与请求 Context。
//
// 由 beginJSONRequest 或 beginQueryRequest 创建，调用方必须 defer scope.finish()：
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

// beginJSONRequest 完成三个 JSON POST 路由共用的前置流程：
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

// finish 释放请求 Context 并写出唯一的结束日志。
func (s *requestScope) finish() {
	if s.cancel != nil {
		s.cancel()
	}
	s.state.status = s.recorder.status
	s.state.duration = time.Since(s.start)
	s.handler.logRequest(s.state)
}

// ServeHTTP 按精确路径分发请求。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == healthPath:
		h.serveHealth(w, r)
	case r.URL.Path == agentPath:
		h.serveAgent(w, r)
	case r.URL.Path == conversationsPath:
		h.serveCreateConversation(w, r)
	default:
		if conversationID, resource, ok := conversationSubresourcePath(r.URL.Path); ok {
			switch resource {
			case conversationMessagesResource:
				if r.Method == http.MethodPost {
					h.serveCreateMessage(w, r, conversationID)
				} else {
					h.serveQueryMessages(w, r, conversationID)
				}
			case conversationRunsResource:
				if r.Method == http.MethodPost {
					h.serveCreateRun(w, r, conversationID)
				} else {
					h.serveQueryRuns(w, r, conversationID)
				}
			}
			return
		}
		if id, ok := queryDetailPath(r.URL.Path, conversationsPath); ok {
			h.serveQueryConversation(w, r, id)
			return
		}
		if id, ok := queryDetailPath(r.URL.Path, "/runs"); ok {
			h.serveQueryRun(w, r, id)
			return
		}
		closeUnreadBody(w, r)
		writeJSON(w, http.StatusNotFound, errorResponse{
			Error: errorDetail{Code: codeNotFound, Message: "route not found"},
		})
	}
}

// serveHealth 只表示 HTTP 进程可以响应，不检查模型或其它外部依赖。
func (h *Handler) serveHealth(w http.ResponseWriter, r *http.Request) {
	closeUnreadBody(w, r)

	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, errorResponse{
			Error: errorDetail{Code: codeMethodNotAllowed, Message: "method not allowed"},
		})
		return
	}

	writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

// writeJSON 写出 JSON 响应。编码结果末尾带一个换行，属于合法 JSON 文本。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	// 响应头已经写出，这里的编码错误只可能是数据本身不可序列化，
	// 本阶段的响应体都由本文件定义，不存在该情况。
	_ = json.NewEncoder(w).Encode(payload)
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

// writeError 写出统一错误结构；requestID / runID 为空时不输出对应字段。
func writeError(w http.ResponseWriter, status int, requestID, runID, code, message string) {
	if requestID != "" {
		w.Header().Set(requestIDHeader, requestID)
	}

	writeJSON(w, status, errorResponse{
		RequestID: requestID,
		RunID:     runID,
		Error:     errorDetail{Code: code, Message: message},
	})
}
