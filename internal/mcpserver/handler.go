package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/tool"
)

const (
	serverName    = "agent-v2-mcp"
	serverVersion = "0.1.0"
	// mcpPath 是唯一注册的 MCP 端点；其它路径不进入鉴权或协议处理。
	mcpPath = "/mcp"
	// maxMCPRequestBodyBytes 限制单次 MCP 请求体；工具输出另有既有上限。
	maxMCPRequestBodyBytes = 256 << 10
	// mcpRequestTimeout 限制单次 MCP HTTP 请求，避免客户端无限占用连接。
	mcpRequestTimeout = 30 * time.Second
)

// Handler 是独立 MCP Server 的最小 HTTP 入口：只接受 /mcp，先认证再交给 SDK。
type Handler struct {
	http.Handler
}

// NewHandler 构造无状态 Streamable HTTP MCP Handler。
// identity 必须使用 MCP 专用 TokenManager；executor 必须保留既有身份复查和工具权限。
func NewHandler(identity *auth.IdentityService, executor *tool.Executor) (*Handler, error) {
	return newHandler(identity, executor, mcpRequestTimeout)
}

func newHandler(identity *auth.IdentityService, executor *tool.Executor, timeout time.Duration) (*Handler, error) {
	if identity == nil || executor == nil {
		return nil, errors.New("mcpserver: identity service and tool executor must not be nil")
	}
	authenticator, err := NewBearerAuth(identity)
	if err != nil {
		return nil, err
	}
	adapter, err := NewGetIssueAdapter(executor)
	if err != nil {
		return nil, err
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name: serverName, Version: serverVersion,
	}, nil)
	// 使用低层 AddTool 保留原始 Arguments，让 Executor 继续做严格 JSON 校验。
	server.AddTool(adapter.Tool(), adapter.Handler())
	// SDK 对旧协议会隔离连接根 Context 的取消；恢复本次 HTTP 请求的预算，
	// 同时保留 SDK 注入的值和显式协议取消，不将身份或取消状态跨请求缓存。
	server.AddReceivingMiddleware(requestLifetime)

	streamable := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless: true,
			// JSONResponse 避免为单次请求建立不必要的 SSE 流。
			JSONResponse: true,
			// 不向 SDK 注入 logger，避免请求参数、工具内容或底层诊断进入日志。
			Logger:                       nil,
			MaxRequestBodyBytes:          maxMCPRequestBodyBytes,
			PropagateRequestCancellation: true,
			// 保留 SDK 默认的本机 Host 防护，不关闭 DNS rebinding 检查。
		},
	)

	mux := http.NewServeMux()
	// 只有 /mcp 进入认证和协议处理；未知路径直接 404，不要求凭证。
	mux.Handle(mcpPath, authenticator.Middleware(withSafeProtocolResponse(streamable)))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	// 预算从入口开始，覆盖认证失败、未知路径以及认证后的协议处理。
	return &Handler{Handler: withTimeout(mux, timeout)}, nil
}

type requestContextKey struct{}

// requestLifetime 合并 HTTP 生命周期与 SDK Context，旧协议也不能脱离调用方继续工作。
func requestLifetime(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		httpCtx, ok := ctx.Value(requestContextKey{}).(context.Context)
		if !ok {
			// 只允许由本入口建立的生命周期；缺失时拒绝，而不是使用无期限 Context。
			return nil, errors.New("mcpserver: request context unavailable")
		}
		deadline, ok := httpCtx.Deadline()
		if !ok {
			return nil, errors.New("mcpserver: request deadline unavailable")
		}
		callCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		// 超时由上面的同一 Deadline 触发，保留 DeadlineExceeded 分类；
		// 主动取消则由 AfterFunc 传播。注册后再次检查，覆盖已取消的请求。
		stop := context.AfterFunc(httpCtx, func() {
			if errors.Is(httpCtx.Err(), context.Canceled) {
				cancel()
			}
		})
		defer stop()
		if err := httpCtx.Err(); err != nil {
			return nil, err
		}
		return next(callCtx, method, req)
	}
}

func withTimeout(next http.Handler, timeout time.Duration) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		// Context 只能通知已支持取消的读取；同时给连接设置读写 deadline，
		// 防止慢速客户端逐字节发送 body 或慢速读取响应，突破 30 秒预算。
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(deadline)
		_ = controller.SetWriteDeadline(deadline)
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, requestContextKey{}, ctx)))
	})
}
