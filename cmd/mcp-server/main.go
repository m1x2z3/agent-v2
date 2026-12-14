// Command mcp-server 启动独立的 MCP Server。
//
// 启动顺序：MCP/API 配置校验 -> MCP 专用验签器 -> PostgreSQL 连接与迁移 ->
// 文档/Issue/Git/日志四工具装配 -> HTTP 监听。数据库、Embedding 配置和 Git
// 可执行文件是装配依赖；失败时在监听前退出。本进程不读取 API JWT，也不接入 Agent。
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
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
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
	// 通用配置提供数据库、四项工具的读取与批准配置和关闭超时；不加载 API JWT。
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
	// 四个 MCP 工具都只通过 Executor 访问既有业务边界；不在此复制权限或查询逻辑。
	searcher, err := document.NewSearcherWithModelAccess(
		storeDB, appConfig.Embedding, appConfig.DocumentSearchTimeout, appConfig.DocumentModelAccessAllowlist)
	if err != nil {
		return fmt.Errorf("build document searcher: %w", err)
	}
	issueReader, err := issue.NewReader(storeDB, appConfig.IssueModelAccessAllowlist, appConfig.Database.Timeout)
	if err != nil {
		return err
	}
	// Git 可执行文件缺失时启动失败，避免公布无法执行的工具；启动不扫描仓库。
	gitClient, err := gitrepo.NewClient("")
	if err != nil {
		return fmt.Errorf("build git client: %w", err)
	}
	commitsReader, err := gitrepo.NewReader(storeDB, gitClient, appConfig.GitModelAccessAllowlist, appConfig.GitReadTimeout)
	if err != nil {
		return fmt.Errorf("build commit reader: %w", err)
	}
	errorLogReader, err := errorlog.NewReader(storeDB, appConfig.ErrorLogModelAccessAllowlist, appConfig.ErrorLogSearchTimeout)
	if err != nil {
		return fmt.Errorf("build error log reader: %w", err)
	}
	executor := tool.NewExecutor(searcher, identity, issueReader, commitsReader, errorLogReader)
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
