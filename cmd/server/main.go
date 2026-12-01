// Command server 启动 agent-v2 的 HTTP 服务。
//
// 本阶段只提供健康检查，不连接模型、数据库或其他外部依赖。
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
	"agent-v2/internal/httpapi"
	"agent-v2/internal/llm"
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
// 未配置模型时返回 nil（不调用 llm.NewClient、不发起网络请求），
// 服务仍可启动，/health 返回 200、/agent 返回 503。
func buildAgent(cfg config.Config, logger *slog.Logger) (*agent.Agent, error) {
	if strings.TrimSpace(cfg.LLM.APIKey) == "" {
		logger.Info("model is not configured",
			"effect", "POST /agent returns 503 MODEL_NOT_CONFIGURED",
			"health", "GET /health still returns 200")
		return nil, nil
	}

	client, err := llm.NewClient(cfg.LLM)
	if err != nil {
		return nil, fmt.Errorf("build llm client: %w", err)
	}

	runner, err := agent.New(context.Background(), client)
	if err != nil {
		return nil, fmt.Errorf("build agent: %w", err)
	}

	return runner, nil
}

// run 启动 HTTP 服务并阻塞，直到收到 SIGINT/SIGTERM 或监听失败。
//
// 返回 nil 表示按信号正常退出；返回错误表示配置、监听或优雅退出失败。
func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	agentRunner, err := buildAgent(cfg, logger)
	if err != nil {
		return err
	}

	handler, err := httpapi.NewHandler(agentRunner, logger, cfg.AgentRequestTimeout)
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		// 让 net/http 的内部错误（例如 handler panic）也走结构化日志，
		// 否则会以标准库文本行写到 stderr，和其余日志格式不一致。
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	signalCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 通道留一个缓冲位：Shutdown 之后 ListenAndServe 必然返回 http.ErrServerClosed，
	// 退出路径上不必等待 goroutine 被调度。
	serveErr := make(chan error, 1)

	logger.Info("http server starting", "addr", cfg.HTTPAddr)

	go func() {
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		// 监听失败（例如端口被占用）不进入优雅退出。
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	case <-signalCtx.Done():
	}

	// 用 String() 输出 "10s" 这类可读形式；slog 的 JSON Handler 会把
	// time.Duration 直接编码成纳秒整数。
	logger.Info("shutdown signal received", "shutdown_timeout", cfg.ShutdownTimeout.String())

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
