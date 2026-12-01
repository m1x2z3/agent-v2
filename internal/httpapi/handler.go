// Package httpapi 提供本服务的 HTTP 入口。
//
// 当前有两个路由：GET /health 只表示进程可以响应；POST /agent 同步执行一次
// Agent 请求，并带上服务端生成的 request ID 与 run ID。
package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"agent-v2/internal/agent"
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
	healthPath = "/health"
	agentPath  = "/agent"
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

// Handler 是服务的根 Handler。
type Handler struct {
	// agent 为 nil 表示模型未配置：只影响 POST /agent，不影响健康检查。
	agent *agent.Agent
	// logger 用于每个 Agent 请求的结束日志，构造时保证非 nil。
	logger *slog.Logger
	// requestTimeout 是单个 Agent 请求的整请求上限，构造时保证大于 0。
	requestTimeout time.Duration

	// ID 生成函数私有化，仅同包测试替换，用于确定性覆盖随机源失败。
	newRequestID func() (string, error)
	newRunID     func() (string, error)
}

// NewHandler 返回服务的根 Handler。
//
// agentRunner 为 nil 表示未配置模型；logger 为 nil 时退回 slog.Default()，
// 避免调用方忘记传入时 panic；requestTimeout 必须大于 0，否则返回错误，
// 不隐藏第二个默认值。
func NewHandler(agentRunner *agent.Agent, logger *slog.Logger, requestTimeout time.Duration) (*Handler, error) {
	if requestTimeout <= 0 {
		return nil, errors.New("httpapi: request timeout must be greater than 0")
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Handler{
		agent:          agentRunner,
		logger:         logger,
		requestTimeout: requestTimeout,
		newRequestID:   newRequestID,
		newRunID:       newRunID,
	}, nil
}

// ServeHTTP 按精确路径分发请求。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case healthPath:
		h.serveHealth(w, r)
	case agentPath:
		h.serveAgent(w, r)
	default:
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
