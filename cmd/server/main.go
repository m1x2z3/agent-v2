// Command server 启动 agent-v2 的 HTTP 服务。
//
// 启动顺序：配置 -> PostgreSQL 连接与迁移 -> Agent/检索器（可选）-> HTTP 监听。
// 数据库是必需依赖：连接或迁移失败时服务在监听端口前退出。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"agent-v2/internal/agent"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/httpapi"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("server stopped with error", "error", err)
		os.Exit(1)
	}
}

// buildAgent 在配置了 API Key 时构造一次 Agent。
//
// 未配置模型时返回 nil（不构造模型客户端或检索器、不发起网络请求），
// 服务仍可启动，/health 返回 200，/agent 与 POST /conversations/{id}/runs
// 返回 503 MODEL_NOT_CONFIGURED。
func buildAgent(ctx context.Context, cfg config.Config, st *store.Store, logger *slog.Logger) (*agent.Agent, error) {
	if strings.TrimSpace(cfg.LLM.APIKey) == "" {
		logger.Info("model is not configured",
			"effect", "POST /agent and POST /conversations/{id}/runs return 503 MODEL_NOT_CONFIGURED",
			"health", "GET /health still returns 200")
		return nil, nil
	}

	client, err := llm.NewClient(cfg.LLM)
	if err != nil {
		return nil, fmt.Errorf("build llm client: %w", err)
	}

	// 只校验检索配置，不探测 Ollama；离线只在模型实际选择搜索时影响请求。
	searcher, err := document.NewSearcher(st, cfg.Embedding, cfg.DocumentSearchTimeout)
	if err != nil {
		return nil, fmt.Errorf("build document searcher: %w", err)
	}
	runner, err := agent.New(ctx, client, tool.NewExecutor(searcher))
	if err != nil {
		return nil, fmt.Errorf("build agent: %w", err)
	}

	return runner, nil
}

// run 启动 HTTP 服务并阻塞，直到收到 SIGINT/SIGTERM 或监听失败。
//
// 返回 nil 表示按信号正常退出；返回错误表示配置、监听或优雅退出失败。
// 启动顺序固定为：配置 -> 数据库连接与迁移 -> Agent/检索器（可选）-> HTTP 监听。
func run(logger *slog.Logger) error {
	// 配置：进程环境变量 > 项目根目录 .env > 代码默认值。
	// 这一层只解析与校验，不建立任何连接；失败直接放弃启动。
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// 信号上下文：SIGINT/SIGTERM 会取消后续启动步骤（连库、迁移），
	// 也让下面的 select 进入优雅退出分支。defer stop 负责注销信号处理器。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 数据库连接：按 DATABASE_MAX_CONNS 建连接池，并用 DATABASE_TIMEOUT
	// 做一次 Ping。失败即返回，服务不会进入监听状态；
	// 错误只含固定描述，不回显 DSN、密码或原始解析错误。
	storeDB, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	// 连接池必须在 HTTP 优雅退出之后释放：先让在途请求结束，再 Close。
	defer storeDB.Close()

	// 迁移：依次创建核心表与文档表，文档迁移要求事先安装 public.vector 0.8.7；
	// 重复启动按版本号与 checksum 跳过。失败同样在监听前返回。
	if err := storeDB.Migrate(ctx); err != nil {
		return err
	}
	logger.Info("database migrated")

	// 检索器复用已准备好的 Store；构造失败时 defer 仍释放连接池，不进入监听。
	// 无 Key 时不构造 Agent/Searcher，但健康检查和持久化查询仍可使用。
	agentRunner, err := buildAgent(ctx, cfg, storeDB, logger)
	if err != nil {
		return err
	}

	// HTTP 处理链：NewHandler 校验 AGENT_REQUEST_TIMEOUT 必须大于 0；
	// 该值同时约束请求体读取与 Agent 执行的总预算。
	handler, err := httpapi.NewHandler(agentRunner, storeDB, logger, httpapi.HandlerConfig{
		AgentRequestTimeout: cfg.AgentRequestTimeout,
		PersistenceTimeout:  cfg.Database.Timeout,
		RunModel:            cfg.LLM.Model,
	})
	if err != nil {
		return err
	}

	server := &http.Server{
		// 监听地址（HTTP_ADDR），默认 :8080。
		Addr: cfg.HTTPAddr,
		// 复用上面的根 Handler：/health 与 POST /agent。
		Handler: handler,
		// 只等待请求头读完（HTTP_READ_HEADER_TIMEOUT，默认 5s），
		// 防止慢速连接长期占住 goroutine；请求体读取由 /agent 的
		// 连接读 deadline 单独约束（见 httpapi/agent.go）。
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		// 让 net/http 的内部错误（例如 handler panic）也走结构化日志，
		// 否则会以标准库文本行写到 stderr，和其余日志格式不一致。
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	// 通道留一个缓冲位：Shutdown 之后 ListenAndServe 必然返回 http.ErrServerClosed，
	// 退出路径上不必等待 goroutine 被调度。
	serveErr := make(chan error, 1)

	logger.Info("http server starting", "addr", cfg.HTTPAddr)

	go func() {
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		// 监听失败（例如端口被占用）不进入优雅退出；此时连接池由
		// 前面的 defer 释放。
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	case <-ctx.Done():
	}

	// 用 String() 输出 "10s" 这类可读形式；slog 的 JSON Handler 会把
	// time.Duration 直接编码成纳秒整数。
	logger.Info("shutdown signal received", "shutdown_timeout", cfg.ShutdownTimeout.String())

	// 优雅退出上限（HTTP_SHUTDOWN_TIMEOUT，默认 10s）：在此时间内等待
	// 在途 HTTP 请求完成；超时则返回错误，连接池仍由 defer 释放。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}

	// Shutdown 返回后 ListenAndServe 已经结束；取回结果以区分“正常关闭”和
	// 与信号同时发生的监听错误。
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}

	logger.Info("http server stopped")
	return nil
}
