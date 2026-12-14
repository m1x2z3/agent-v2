package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 包括工具 JSON 被 MCP TextContent 再编码的开销；不改变工具自身的 64 KiB 上限。
const maxMCPResponseBodyBytes = 512 << 10

var errProtocolResponse = errors.New("mcpserver: invalid protocol response")

// protocolResponse 只缓冲当前无状态 JSON 响应，不支持 SSE/Flush 或绕过缓冲直写连接。
// 协议解析错误可能携带原始参数，必须在任何字节出站前完成脱敏。
type protocolResponse struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	overflow bool
}

func (w *protocolResponse) Header() http.Header { return w.header }

func (w *protocolResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *protocolResponse) Write(data []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.overflow || len(data) > maxMCPResponseBodyBytes-w.body.Len() {
		// SDK 仍可完成本次请求的清理；不向其反复返回写入错误或保留超限正文。
		w.overflow = true
		w.body.Reset()
		return len(data), nil
	}
	return w.body.Write(data)
}

func withSafeProtocolResponse(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := &protocolResponse{header: make(http.Header)}
		next.ServeHTTP(response, r)
		// 到期或取消后不交付成功业务结果；连接写期限可能已过，不强行再写错误。
		if err := r.Context().Err(); err != nil {
			return
		}
		if response.overflow {
			writeAuthError(w, http.StatusInternalServerError, codeInternalError, "protocol response too large")
			return
		}
		status := response.status
		if status == 0 {
			status = http.StatusOK
		}
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", "POST")
		}
		body := response.body.Bytes()
		if len(body) != 0 {
			safe, err := safeProtocolJSON(body)
			if err != nil {
				if status < 400 {
					// 成功响应必须是 SDK 的 JSON；异常输出不能当作成功或直接透传。
					writeAuthError(w, http.StatusInternalServerError, codeInternalError, "invalid protocol response")
					return
				}
				// SDK 的 HTTP 层还会输出纯文本错误，包括 Host、参数头和解析诊断。
				// 保留状态码但只返回标准文案，不复用原始文本。
				writeAuthError(w, status, "MCP_PROTOCOL_ERROR", http.StatusText(status))
				return
			}
			body = safe
		}
		if len(body) > maxMCPResponseBodyBytes {
			writeAuthError(w, http.StatusInternalServerError, codeInternalError, "protocol response too large")
			return
		}
		// 缓冲结果的校验和脱敏也消耗预算。定时器可能尚未调度，写出前再核对绝对期限。
		deadline, bounded := r.Context().Deadline()
		if r.Context().Err() != nil || bounded && !time.Now().Before(deadline) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
}

// safeProtocolJSON 仅转换 SDK 已生成的响应，不实现请求解析或工具分发。
// 旧协议批量响应逐项处理；成功结果保持原样，错误只保留关联 ID、错误码及安全文案。
func safeProtocolJSON(raw []byte) ([]byte, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errProtocolResponse
	}
	if raw[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(raw, &batch); err != nil || len(batch) == 0 {
			return nil, errProtocolResponse
		}
		for index, item := range batch {
			safe, err := safeProtocolMessage(item)
			if err != nil {
				return nil, err
			}
			batch[index] = safe
		}
		return json.Marshal(batch)
	}
	return safeProtocolMessage(raw)
}

func safeProtocolMessage(raw []byte) ([]byte, error) {
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.JSONRPC != "2.0" {
		return nil, errProtocolResponse
	}
	if envelope.Error == nil {
		if len(envelope.Result) == 0 {
			return nil, errProtocolResponse
		}
		return raw, nil
	}
	protocolError := map[string]any{
		"code": envelope.Error.Code, "message": protocolErrorMessage(envelope.Error.Code),
	}
	if envelope.Error.Code == mcp.CodeUnsupportedProtocolVersion {
		// 版本协商依赖 supported；从可信 SDK 目录构造，不回传输入版本或任意 data。
		protocolError["data"] = mcp.UnsupportedProtocolVersionData{Supported: mcp.SupportedProtocolVersions()}
	}
	return json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": envelope.ID, "error": protocolError,
	})
}

func protocolErrorMessage(code int) string {
	switch code {
	case -32700:
		return "parse error"
	case -32600:
		return "invalid request"
	case -32601:
		return "method not found"
	case -32602:
		return "invalid parameters"
	case -32603:
		return "internal error"
	case mcp.CodeHeaderMismatch:
		return "protocol header mismatch"
	case mcp.CodeUnsupportedProtocolVersion:
		return "unsupported protocol version"
	default:
		return "protocol request failed"
	}
}
