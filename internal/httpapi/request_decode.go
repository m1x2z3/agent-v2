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

	"agent-v2/internal/jsonstrict"
)

// maxRequestBodyBytes 是 JSON POST 请求体的上限（16 KiB）。
const maxRequestBodyBytes = 16 << 10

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

// requestProblem 描述一次请求校验失败。
type requestProblem struct {
	status  int
	code    string
	message string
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

// validText 判断字符串能否作为 PostgreSQL text 保存：
// 必须是合法 UTF-8，且不能包含 NUL（text 不允许 0x00）。
func validText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// isJSONNull 判断原始 JSON 值是否为 null。
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// invalidType 返回字段类型错误；只暴露字段名。
func invalidType(field string) *requestProblem {
	return &requestProblem{
		status:  http.StatusBadRequest,
		code:    codeInvalidRequest,
		message: field + " must be a string",
	}
}
