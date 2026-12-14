// Command mcp-server 启动独立的 MCP Server。
//
// 启动顺序：MCP/API 配置校验 -> MCP 专用验签器 -> PostgreSQL 连接与迁移 ->
// get_issue 工具装配 -> HTTP 监听。数据库是必需依赖；失败时在监听前退出。
// 本进程不读取 API JWT，也不接入现有 Agent。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpserver"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("mcp server stopped with error", "error", err)
		os.Exit(1)
	}
}

// run 启动独立 MCP HTTP 服务，直到收到 SIGINT/SIGTERM 或监听失败。
func run(logger *slog.Logger) error {
	// 通用配置只提供数据库、Issue 外发白名单和关闭超时；不加载 API JWT。
	appConfig, err := config.Load()
	if err != nil {
		return err
	}
	mcpConfig, err := config.LoadMCP()
	if err != nil {
		return err
	}
	// MCP 使用独立密钥、Issuer 和 Audience；不能复用 API TokenManager。
	tokenManager, err := auth.NewMCPTokenManager(mcpConfig.JWT)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 数据库连接失败时不监听端口；错误不包含 DSN 或密码。
	storeDB, err := store.Open(ctx, appConfig.Database)
	if err != nil {
		return err
	}
	defer storeDB.Close()
	if err := storeDB.Migrate(ctx); err != nil {
		return err
	}
	logger.Info("database migrated")

	// Token 只验证身份；每个请求的账号、团队成员和角色仍由 IdentityService 查库。
	identity, err := auth.NewIdentityService(storeDB, tokenManager)
	if err != nil {
		return err
	}
	// 只装配 Issue Reader 和 get_issue；不公布文档、Git 或错误日志工具。
	issueReader, err := issue.NewReader(storeDB, appConfig.IssueModelAccessAllowlist, appConfig.Database.Timeout)
	if err != nil {
		return err
	}
	executor := tool.NewExecutor(nil, identity, issueReader, nil, nil)
	handler, err := mcpserver.NewHandler(identity, executor)
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              mcpConfig.Addr,
		Handler:           handler,
		ReadHeaderTimeout: appConfig.ReadHeaderTimeout,
		// 与 API 服务一致：net/http 内部错误也写结构化日志。
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	serveErr := make(chan error, 1)
	logger.Info("mcp server starting", "addr", mcpConfig.Addr)
	go func() {
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("listen on %s: %w", mcpConfig.Addr, err)
	case <-ctx.Done():
	}

	logger.Info("shutdown signal received", "shutdown_timeout", appConfig.ShutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), appConfig.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	logger.Info("mcp server stopped")
	return nil
}
