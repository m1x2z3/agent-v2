package llm

import "fmt"

// Code 是稳定的错误码。调用方按 Code 分支处理，不要依赖错误文本。
type Code string

const (
	// CodeInvalidRequest 表示本地参数不合法，请求没有发往上游。
	CodeInvalidRequest Code = "LLM_INVALID_REQUEST"
	// CodeCanceled 表示调用方主动取消。
	CodeCanceled Code = "LLM_CANCELED"
	// CodeTimeout 表示客户端超时、调用方 Deadline 或上游 408。
	CodeTimeout Code = "LLM_TIMEOUT"
	// CodeTransport 表示 DNS、连接、TLS 等传输层失败。
	CodeTransport Code = "LLM_TRANSPORT"
	// CodeAuth 表示上游返回 401 或 403。
	CodeAuth Code = "LLM_AUTH"
	// CodeRateLimited 表示上游返回 429。
	CodeRateLimited Code = "LLM_RATE_LIMITED"
	// CodeUpstream 表示除上述状态码外的非 200 响应。
	CodeUpstream Code = "LLM_UPSTREAM"
	// CodeInvalidResponse 表示 200 但响应过大、JSON 非法或缺少必要内容。
	CodeInvalidResponse Code = "LLM_INVALID_RESPONSE"
)

// Error 是 Chat 运行期对外暴露的稳定错误。
//
// 错误文本只由固定描述构成，不包含 API Key、请求 Header 或上游响应正文；
// 底层原因（例如 context.Canceled）通过 Unwrap 保留，供 errors.Is 判断。
type Error struct {
	// Code 是稳定错误码。
	Code Code
	// HTTPStatus 是上游返回的状态码，没有 HTTP 响应时为 0。
	HTTPStatus int

	message string
	cause   error
}

// Error 实现 error 接口。
func (e *Error) Error() string {
	if e.HTTPStatus != 0 {
		return fmt.Sprintf("llm: %s (http %d): %s", e.Code, e.HTTPStatus, e.message)
	}
	return fmt.Sprintf("llm: %s: %s", e.Code, e.message)
}

// Unwrap 返回底层原因，使 errors.Is 可以判断 context.Canceled 等哨兵。
func (e *Error) Unwrap() error { return e.cause }
