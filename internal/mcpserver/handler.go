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
	// mcpReadTimeout 限制请求体读取，包括未认证请求；避免慢读长期占用连接。
	mcpReadTimeout = 30 * time.Second
	// mcpExecutionTimeout 覆盖认证、工具执行和写出响应，允许文档等长操作。
	mcpExecutionTimeout = 5 * time.Minute
)

// Handler 是独立 MCP Server 的最小 HTTP 入口：只接受 /mcp，先认证再交给 SDK。
type Handler struct {
	http.Handler
}

// mcpTool 是 Handler 注册工具所需的最小接口；四个适配器均实现。
type mcpTool interface {
	Tool() *mcp.Tool
	Handler() mcp.ToolHandler
}

// NewHandler 构造无状态 Streamable HTTP MCP Handler。
// identity 必须使用 MCP 专用 TokenManager；executor 必须保留既有身份复查和工具权限。
func NewHandler(identity *auth.IdentityService, executor *tool.Executor) (*Handler, error) {
	return newHandlerWithLimits(identity, executor, mcpReadTimeout, mcpExecutionTimeout)
}

// newHandler 保留第二阶段测试使用的统一短预算入口；生产入口使用 newHandlerWithLimits。
func newHandler(identity *auth.IdentityService, executor *tool.Executor, timeout time.Duration) (*Handler, error) {
	return newHandlerWithLimits(identity, executor, timeout, timeout)
}

func newHandlerWithLimits(identity *auth.IdentityService, executor *tool.Executor, readTimeout, executionTimeout time.Duration) (*Handler, error) {
	if identity == nil || executor == nil {
		return nil, errors.New("mcpserver: identity service and tool executor must not be nil")
	}
	authenticator, err := NewBearerAuth(identity)
	if err != nil {
		return nil, err
	}
	// 按 Executor 实际装配的依赖注册工具；生产入口装配四项，测试可只装配 Issue。
	available := make(map[string]bool)
	for _, definition := range executor.Definitions() {
		available[definition.Name] = true
	}
	issueAdapter, err := NewGetIssueAdapter(executor)
	if err != nil {
		return nil, err
	}
	docsAdapter, err := NewSearchProjectDocsAdapter(executor)
	if err != nil {
		return nil, err
	}
	commitsAdapter, err := NewListRecentCommitsAdapter(executor)
	if err != nil {
		return nil, err
	}
	logsAdapter, err := NewSearchErrorLogsAdapter(executor)
	if err != nil {
		return nil, err
	}
	tools := []struct {
		name    string
		adapter mcpTool
	}{
		{tool.NameSearchProjectDocs, docsAdapter},
		{tool.NameGetIssue, issueAdapter},
		{tool.NameListRecentCommits, commitsAdapter},
		{tool.NameSearchErrorLogs, logsAdapter},
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name: serverName, Version: serverVersion,
	}, nil)
	// 使用低层 AddTool 保留原始 Arguments，让 Executor 继续做严格 JSON 校验。
	for _, item := range tools {
		if available[item.name] {
			server.AddTool(item.adapter.Tool(), item.adapter.Handler())
		}
	}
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
	// 读取与执行/写响应使用独立预算：读取从入口开始最多 30 秒，
	// 执行和写出可在认证后继续到 5 分钟，并由认证后的 Token 到期时间进一步收紧。
	return &Handler{Handler: withLifecycle(mux, readTimeout, executionTimeout)}, nil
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

// withLifecycle 从 HTTP 入口建立两个独立期限：读取期限只覆盖 body 读取，
// 执行/写响应期限覆盖认证、协议处理和结果写出。认证后还会按凭证 exp 收紧。
func withLifecycle(next http.Handler, readTimeout, executionTimeout time.Duration) http.Handler {
	if readTimeout <= 0 {
		readTimeout = mcpReadTimeout
	}
	if executionTimeout <= 0 {
		executionTimeout = mcpExecutionTimeout
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), executionTimeout)
		defer cancel()
		executionDeadline, _ := ctx.Deadline()
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(readTimeout))
		_ = controller.SetWriteDeadline(executionDeadline)
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, requestContextKey{}, ctx)))
	})
}

// tightenRequestLifetime 在认证后把执行与写响应期限收紧到父期限和凭证 exp 的较早值。
// 读取期限已经由入口设置，不能因为认证后延长期限而放宽慢读防护。
func tightenRequestLifetime(ctx context.Context, w http.ResponseWriter, expiresAt time.Time) (context.Context, context.CancelFunc) {
	deadline := expiresAt
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}
	tightened, cancel := context.WithDeadline(ctx, deadline)
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	return context.WithValue(tightened, requestContextKey{}, tightened), cancel
}
