// Package httpapi 提供本服务的 HTTP 入口。
//
// 本阶段只有健康检查一个路由，因此直接按请求逐个判断，不引入路由表、中间件
// 或配置依赖，Handler 可以在 httptest 中直接使用。
package httpapi

import (
	"encoding/json"
	"net/http"
)

// 稳定的错误码。客户端按 code 分支处理，message 只用于人阅读。
const (
	codeNotFound         = "NOT_FOUND"
	codeMethodNotAllowed = "METHOD_NOT_ALLOWED"
)

// 本阶段唯一的健康检查路径，精确匹配，"/health/" 不属于它。
const healthPath = "/health"

// healthResponse 是 GET /health 的响应体。
type healthResponse struct {
	Status string `json:"status"`
}

// errorResponse 是统一的错误响应体。
type errorResponse struct {
	Error errorDetail `json:"error"`
}

// errorDetail 只包含稳定错误码和可读信息，不暴露内部堆栈。
type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// NewHandler 返回服务的根 Handler。
//
// Handler 不读取全局配置、不写日志，也不访问任何外部依赖：
// /health 只表示 HTTP 进程可以响应，不代表模型或数据库健康。
func NewHandler() http.Handler {
	return http.HandlerFunc(serve)
}

func serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != healthPath {
		writeJSON(w, http.StatusNotFound, errorResponse{
			Error: errorDetail{Code: codeNotFound, Message: "route not found"},
		})
		return
	}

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
