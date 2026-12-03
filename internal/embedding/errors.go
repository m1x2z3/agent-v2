package embedding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Code 表示稳定的错误分类，调用方不应依赖错误文本进行判断。
type Code string

const (
	CodeInvalidRequest  Code = "EMBEDDING_INVALID_REQUEST"
	CodeCanceled        Code = "EMBEDDING_CANCELED"
	CodeTimeout         Code = "EMBEDDING_TIMEOUT"
	CodeTransport       Code = "EMBEDDING_TRANSPORT"
	CodeAuth            Code = "EMBEDDING_AUTH"
	CodeRateLimited     Code = "EMBEDDING_RATE_LIMITED"
	CodeUpstream        Code = "EMBEDDING_UPSTREAM"
	CodeInvalidResponse Code = "EMBEDDING_INVALID_RESPONSE"
	CodeModelMismatch   Code = "EMBEDDING_MODEL_MISMATCH"
)

// Error 只公开受控的诊断信息。内部原因可通过 Unwrap 检查，
// 但不得单独写入日志。
type Error struct {
	Code       Code
	HTTPStatus int
	message    string
	cause      error
}

func (e *Error) Error() string {
	if e.HTTPStatus != 0 {
		return fmt.Sprintf("embedding: %s (http %d): %s", e.Code, e.HTTPStatus, e.message)
	}
	return fmt.Sprintf("embedding: %s: %s", e.Code, e.message)
}

// GoString 防止诊断格式化输出泄露内部错误原因。
func (e *Error) GoString() string { return e.Error() }

func (e *Error) Unwrap() error { return e.cause }

func newError(code Code, status int, message string, cause error) *Error {
	return &Error{Code: code, HTTPStatus: status, message: message, cause: cause}
}

func contextError(ctx context.Context) error {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return newError(CodeCanceled, 0, "request was canceled", context.Canceled)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return newError(CodeTimeout, 0, "request timed out", context.DeadlineExceeded)
	default:
		return nil
	}
}

func transportError(ctx context.Context, err error) error {
	if ctxErr := contextError(ctx); ctxErr != nil {
		return ctxErr
	}
	return newError(CodeTransport, 0, "transport failure", err)
}

func statusError(status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return newError(CodeAuth, status, "authentication failed", nil)
	case http.StatusRequestTimeout:
		return newError(CodeTimeout, status, "upstream reported a timeout", nil)
	case http.StatusTooManyRequests:
		return newError(CodeRateLimited, status, "upstream rate limited the request", nil)
	default:
		return newError(CodeUpstream, status, "upstream returned an unexpected status", nil)
	}
}
