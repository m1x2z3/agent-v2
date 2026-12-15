// Package mcpclient 封装 API 进程到独立 MCP Server 的受限 HTTP 调用。
package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/jsonstrict"
)

const (
	// 仅接受这些边界；更小的工具级限制由上层继续收紧。
	maxResponseHeaderBytes = 32 << 10
	maxResponseBodyBytes   = 256 << 10
	maxMCPTokenBytes       = 4 << 10
)

var (
	ErrInvalidEndpoint     = errors.New("mcpclient: invalid endpoint")
	ErrUnexpectedTarget    = errors.New("mcpclient: unexpected request target")
	ErrResponseTooLarge    = errors.New("mcpclient: response exceeds limit")
	ErrCompressedResponse  = errors.New("mcpclient: compressed response is not accepted")
	ErrRedirect            = errors.New("mcpclient: redirect is not accepted")
	ErrTransportTerminated = errors.New("mcpclient: transport already terminated")
	// ErrTransientTransport 表示首次准备阶段可识别的连接中断；是否重建由上层决定。
	ErrTransientTransport = errors.New("mcpclient: transient transport failure")
)

// Transport 固定目标、按调用注入专用凭证，并拒绝代理、重定向和压缩响应。
// 每次工具调用单独构造，终止错误只对本次调用生效。
type Transport struct {
	endpointScheme string
	endpointHost   string
	endpointPort   string
	endpointPath   string
	accessToken    string
	expectedTool   string
	base           *http.Transport
	operation      context.Context

	mu             sync.Mutex
	allowLegacy    bool
	listSent       bool
	callSent       bool
	terminal       error
	terminalStatus int
	terminalCode   string
}

func (*Transport) String() string   { return "mcpclient.Transport{redacted}" }
func (*Transport) GoString() string { return "mcpclient.Transport{redacted}" }

// NewTransport 只接受固定回环数字地址和固定 /mcp 路径。
// accessToken 是本次调用的 MCP 专用 Token，不保存到共享客户端。
func NewTransport(endpoint, accessToken string) (*Transport, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		parsed.Scheme != "http" || parsed.Path != "/mcp" || parsed.RawPath != "" {
		return nil, ErrInvalidEndpoint
	}
	addr, err := netip.ParseAddrPort(parsed.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return nil, ErrInvalidEndpoint
	}
	if accessToken == "" || len(accessToken) > maxMCPTokenBytes {
		return nil, ErrInvalidEndpoint
	}
	// 不读取 HTTP_PROXY/HTTPS_PROXY，也不自动协商压缩。
	base := &http.Transport{
		Proxy:                  nil,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &Transport{
		endpointScheme: parsed.Scheme,
		endpointHost:   parsed.Hostname(),
		endpointPort:   parsed.Port(),
		endpointPath:   parsed.Path,
		accessToken:    accessToken,
		base:           base,
	}, nil
}

// HTTPClient 返回不跟随重定向、不带 Cookie Jar 的 Client。
// Transport 本身也会拒绝 3xx，避免 SDK 或默认 Client 改变目标。
func (t *Transport) HTTPClient() *http.Client {
	return &http.Client{
		Transport: t,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirect
		},
	}
}

// RoundTrip 在每次实际出站前核对目标并注入本次专用 Bearer。
// 任何失败都会记录本次 Transport 的终止原因，后续请求不再出站。
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t == nil || t.base == nil {
		closeRequestBody(req)
		return nil, ErrUnexpectedTarget
	}
	if req == nil || req.URL == nil {
		closeRequestBody(req)
		return nil, t.fail(ErrUnexpectedTarget)
	}
	if err := t.validateRequest(req); err != nil {
		closeRequestBody(req)
		return nil, t.fail(err)
	}

	// 用 SDK 自己的解码器辨认出站方法；不依赖只有新协议才携带的 Mcp-Method。
	rpc, err := decodeOutgoingRPC(req)
	if err != nil {
		closeRequestBody(req)
		return nil, t.fail(err)
	}
	if err := t.beforeSend(rpc); err != nil {
		closeRequestBody(req)
		return nil, err
	}
	ctx := req.Context()
	// SDK 的清理请求可能另起 Context，不能让响应读取越过本次操作的总期限。
	if t.operation != nil {
		timed, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(t.operation, cancel)
		defer stop()
		defer cancel()
		ctx = timed
	}
	clone := req.Clone(ctx)
	// 不转发 API Authorization、Cookie、幂等键或其他入站头。
	clone.Header.Del("Authorization")
	clone.Header.Del("Cookie")
	clone.Header.Del("Idempotency-Key")
	clone.Header.Del("X-Idempotency-Key")
	clone.Header.Del("Accept-Encoding")
	clone.Header.Set("Authorization", "Bearer "+t.accessToken)
	// 使用 URL 中的固定 Host，不接受调用方改写 Host 字段。
	clone.Host = ""

	resp, err := t.base.RoundTrip(clone)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		// SDK 也可能在 Connect 返回前自行关闭会话。DELETE 不参与主故障分类。
		if rpc == nil {
			return nil, ErrRemoteCall
		}
		return nil, t.fail(classifyTransportError(err))
	}
	data, err := readResponse(resp)
	if err != nil {
		if rpc == nil {
			return nil, ErrRemoteCall
		}
		// 已收到的拒绝/协议状态优先于后续读错误，不能让一个 401/429/5xx
		// 因为正文中途断开而变成可重建的连接故障。
		if errors.Is(err, ErrRedirect) || errors.Is(err, ErrCompressedResponse) || errors.Is(err, ErrResponseTooLarge) {
			return nil, t.fail(err)
		}
		if isTerminalHTTPFailure(resp.StatusCode) {
			t.recordTerminalStatus(resp.StatusCode, "")
			return nil, t.fail(ErrRemoteCall)
		}
		// 只有正常响应的正文中断才允许重建；400/404 不属于正常响应。
		if resp.StatusCode != http.StatusOK && errors.Is(err, ErrTransientTransport) {
			return nil, t.fail(ErrRemoteCall)
		}
		return nil, t.fail(err)
	}
	if err := t.checkResponse(rpc, resp.StatusCode, data); err != nil {
		if rpc == nil {
			return nil, err
		}
		return nil, t.fail(err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

func (t *Transport) validateRequest(req *http.Request) error {
	if req.URL.Scheme != t.endpointScheme || req.URL.Hostname() != t.endpointHost ||
		req.URL.Port() != t.endpointPort || req.URL.EscapedPath() != t.endpointPath ||
		req.URL.RawQuery != "" || req.URL.ForceQuery || req.URL.Fragment != "" || req.URL.User != nil || req.URL.Opaque != "" {
		return ErrUnexpectedTarget
	}
	for key := range req.Header {
		if strings.HasPrefix(strings.ToLower(key), "mcp-param-") {
			return ErrToolCatalog
		}
	}
	return nil
}

// decodeOutgoingRPC 解析 SDK 即将发出的 JSON-RPC 请求，供发送前检查方法、
// 工具名和请求 ID；不修改原始请求体，也不执行工具。
func decodeOutgoingRPC(req *http.Request) (*jsonrpc.Request, error) {
	if req.Method == http.MethodDelete {
		return nil, nil // 旧会话的关闭请求没有 JSON-RPC 正文。
	}
	if req.Method != http.MethodPost || req.GetBody == nil {
		return nil, ErrUnexpectedTarget
	}
	// SDK 用 bytes.Reader 创建请求，读取副本不影响真正发送的 Body。
	body, err := req.GetBody()
	if err != nil {
		return nil, ErrUnexpectedTarget
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, (256<<10)+1))
	if err != nil || len(data) > 256<<10 {
		return nil, ErrUnexpectedTarget
	}
	msg, err := jsonrpc.DecodeMessage(data)
	rpc, ok := msg.(*jsonrpc.Request)
	if err != nil || !ok {
		return nil, ErrUnexpectedTarget
	}
	return rpc, nil
}

func (t *Transport) beforeSend(rpc *jsonrpc.Request) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.terminal != nil {
		return ErrTransportTerminated
	}
	if t.operation != nil {
		if err := operationError(t.operation); err != nil {
			return err
		}
	}
	if rpc == nil {
		return nil
	}
	// 在交给底层连接之前占用本次机会。响应丢失也不能重新列目录或重发工具。
	switch rpc.Method {
	case "initialize":
		if !t.allowLegacy {
			return ErrTransportTerminated
		}
		t.allowLegacy = false
	case "tools/list":
		if t.listSent || t.callSent {
			t.terminal = ErrCallAlreadySent
			return ErrCallAlreadySent
		}
		t.listSent = true
	case "tools/call":
		if t.callSent {
			t.terminal = ErrCallAlreadySent
			return ErrCallAlreadySent
		}
		// Transport 与 SDK 使用同一工具选择，防止目录/调用被替换。
		if t.expectedTool != "" {
			var params struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(rpc.Params, &params) != nil || params.Name != t.expectedTool {
				return ErrToolCatalog
			}
		}
		t.callSent = true
	}
	return nil
}

// 原始响应在这里统一关闭。先完整读取上限加一字节，再把经过检查的副本交给 SDK，
// 防止分块超限、读取中断或重复字段被 SDK 当成可回退的发现失败。
func readResponse(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, ErrRedirect
	}
	for _, encoding := range resp.Header.Values("Content-Encoding") {
		if encoding != "" && !strings.EqualFold(strings.TrimSpace(encoding), "identity") {
			return nil, ErrCompressedResponse
		}
	}
	if resp.ContentLength > maxResponseBodyBytes {
		return nil, ErrResponseTooLarge
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || kind != "application/json" || len(resp.Header.Values("Content-Type")) != 1 {
			return nil, ErrInvalidRemoteResult
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return nil, classifyTransportError(err)
	}
	if len(data) > maxResponseBodyBytes {
		return nil, ErrResponseTooLarge
	}
	if len(data) > 0 && (!utf8.Valid(data) || jsonstrict.Check(data) != nil) {
		return nil, ErrInvalidRemoteResult
	}
	return data, nil
}

// isTerminalHTTPFailure 表示该 HTTP 状态已经是本次 MCP 调用的明确上游失败，
// 后续读错误不能把它改判为可重建连接故障。200 是成功；400/404 属于 SDK
// 协议协商或普通路由失败路径，也不进入这个“终止失败”分支。
func isTerminalHTTPFailure(status int) bool {
	return status != http.StatusOK && status != http.StatusBadRequest && status != http.StatusNotFound
}

// 状态和已验证的错误码必须来自同一响应，不能由后续请求补写。
func (t *Transport) recordTerminalStatus(status int, code string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.terminal == nil {
		t.terminal = ErrRemoteCall
		t.terminalStatus = status
		t.terminalCode = code
	}
}

func (t *Transport) checkResponse(req *jsonrpc.Request, status int, data []byte) error {
	if req == nil || !req.IsCall() {
		if (status == http.StatusAccepted || status == http.StatusNoContent) && len(data) == 0 {
			return nil
		}
		// 旧协议初始化通知也会经过认证入口；只有 DELETE 清理失败不参与主错误分类。
		if req != nil && status >= http.StatusBadRequest {
			t.recordTerminalStatus(status, errorCode(data))
			return ErrRemoteCall
		}
		return ErrInvalidRemoteResult
	}
	// HTTP 入口错误不是协议降级信号。仅保存完整、已知外形的错误码，不保留正文。
	if isTerminalHTTPFailure(status) {
		t.recordTerminalStatus(status, errorCode(data))
		return ErrRemoteCall
	}
	msg, err := jsonrpc.DecodeMessage(data)
	resp, ok := msg.(*jsonrpc.Response)
	if err != nil || !ok || resp.ID != req.ID {
		return ErrInvalidRemoteResult
	}
	if resp.Error != nil && len(resp.Result) != 0 {
		return ErrInvalidRemoteResult
	}
	if resp.Error == nil && (status != http.StatusOK || len(resp.Result) == 0 || resp.Result[0] != '{') {
		return ErrInvalidRemoteResult
	}
	if req.Method == "server/discover" {
		return t.checkDiscovery(resp)
	}
	if req.Method == "tools/call" && resp.Error == nil {
		return validateCallStatus(resp.Result)
	}
	// SDK 会先过滤非法参数头注解，必须在过滤前检查数量和唯一性。
	// 否则两个同名工具中恰好一个被过滤时，客户端将误以为原始目录无重复。
	if req.Method == "tools/list" && resp.Error == nil {
		var page mcp.ListToolsResult
		if json.Unmarshal(resp.Result, &page) != nil {
			return ErrInvalidRemoteResult
		}
		return validateCatalogFor(&page, t.expectedTool)
	}
	return nil
}

// SDK 将 isError:null 解码为 false。先区分缺省与显式非布尔值，
// 拒绝大小写变体，避免状态被忽略；其余字段（包括元数据）仍交给 SDK。
func validateCallStatus(result json.RawMessage) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(result, &fields) != nil {
		return ErrInvalidRemoteResult
	}
	for key, value := range fields {
		if !strings.EqualFold(key, "isError") {
			continue
		}
		if key != "isError" || (string(value) != "true" && string(value) != "false") {
			return ErrInvalidRemoteResult
		}
	}
	return nil
}

// SDK 对任意发现失败都可能尝试 initialize。只有明确不支持发现方法或协商到
// 旧版本才开放这一次回退；真正的版本选择、握手和会话仍由 SDK 完成。
func (t *Transport) checkDiscovery(resp *jsonrpc.Response) error {
	var versions []string
	if resp.Error != nil {
		var wire *jsonrpc.Error
		if !errors.As(resp.Error, &wire) {
			return ErrInvalidRemoteResult
		}
		switch wire.Code {
		case jsonrpc.CodeMethodNotFound:
			versions = []string{"2025-11-25"}
		case mcp.CodeUnsupportedProtocolVersion:
			var data mcp.UnsupportedProtocolVersionData
			if json.Unmarshal(wire.Data, &data) != nil {
				return ErrInvalidRemoteResult
			}
			versions = data.Supported
		default:
			return ErrRemoteCall
		}
	} else {
		var result mcp.DiscoverResult
		if json.Unmarshal(resp.Result, &result) != nil || result.Capabilities == nil {
			return ErrInvalidRemoteResult
		}
		versions = result.SupportedVersions
	}
	for _, version := range mcp.SupportedProtocolVersions() {
		if slices.Contains(versions, version) {
			t.mu.Lock()
			t.allowLegacy = version < "2026-07-28"
			t.mu.Unlock()
			return nil
		}
	}
	return ErrInvalidRemoteResult
}

func (t *Transport) terminalFailure() (int, string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.terminalStatus, t.terminalCode, t.terminal
}

func (t *Transport) fail(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.terminal == nil {
		t.terminal = err
	}
	return t.terminal
}

// CloseIdleConnections 释放本 Transport 自己的连接，不影响全局客户端。
func (t *Transport) CloseIdleConnections() {
	if t != nil && t.base != nil {
		t.base.CloseIdleConnections()
	}
}

func closeRequestBody(req *http.Request) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
}

// classifyTransportError 在脱敏前保留有限的可重建类别；只接受明确的连接拒绝、
// 重置、管道关闭和响应体意外中断。超时、TLS、DNS、协议与目标错误不重建。
func classifyTransportError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if transientTransportError(err) {
		return ErrTransientTransport
	}
	// 不把底层 URL、代理或 TLS 诊断交给上层或日志。
	return errors.New("mcpclient: transport failed")
}

func transientTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed)
}
