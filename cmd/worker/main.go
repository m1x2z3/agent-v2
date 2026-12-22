// Command worker 启动异步 Run Worker。
//
// 启动顺序：配置/JWT -> PostgreSQL 连接与迁移 -> 身份/Agent 装配 ->
// Redis Consumer Group 确认 -> 单条消息消费。Worker 不监听 HTTP，也不接收请求凭证。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/llm"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/queue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	if err := run(logger); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("worker stopped with error", "error", err)
		os.Exit(1)
	}
}

// run 装配独立 Worker 并阻塞消费；取消只停止拉取，不猜测在途 Run 的结果。
func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.Redis.ValidateWorker(); err != nil {
		return err
	}
	asyncConfig, err := config.LoadAsyncConfig()
	if err != nil {
		return err
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return err
	}
	tokenManager, err := auth.NewTokenManager(jwtConfig)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.LLM.APIKey) == "" {
		return errors.New("worker: LLM_API_KEY must be configured")
	}
	mcpConfig, err := config.LoadMCPClient()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	identity, err := auth.NewIdentityService(st, tokenManager)
	if err != nil {
		return err
	}
	runner, err := buildAgent(ctx, cfg, st, identity, mcpConfig)
	if err != nil {
		return err
	}
	asyncProfile, err := config.NewAsyncProfileProvider(asyncConfig.ProfileVersion, cfg.LLM.Model)
	if err != nil {
		return err
	}
	redis := queue.NewRedisClient(cfg.Redis)
	defer redis.Close()
	worker, err := queue.NewWorker(redis, st, cfg.Redis.Stream, cfg.Redis.WorkerGroup, cfg.Redis.WorkerName,
		cfg.Redis.WorkerBlock, runner, identity, asyncProfile)
	if err != nil {
		return err
	}
	logger.Info("async worker starting", "stream", cfg.Redis.Stream, "group", cfg.Redis.WorkerGroup)
	err = worker.Run(ctx)
	if errors.Is(err, context.Canceled) {
		logger.Info("async worker stopped")
		return nil
	}
	return err
}

// buildAgent 装配与 HTTP 服务一致的 Agent/MCP 边界，不复用 HTTP Handler 或请求 Context。
func buildAgent(ctx context.Context, cfg config.Config, st *store.Store, identity *auth.IdentityService,
	mcpConfig config.MCPClientConfig) (*agent.Agent, error) {
	client, err := llm.NewClient(cfg.LLM)
	if err != nil {
		return nil, fmt.Errorf("worker: build llm client: %w", err)
	}
	gitClient, err := gitrepo.NewClient("")
	if err != nil {
		return nil, fmt.Errorf("worker: build git client: %w", err)
	}
	commitsReader, err := gitrepo.NewReader(st, gitClient, cfg.GitModelAccessAllowlist, cfg.GitReadTimeout)
	if err != nil {
		return nil, fmt.Errorf("worker: build commit reader: %w", err)
	}
	errorLogReader, err := errorlog.NewReader(st, cfg.ErrorLogModelAccessAllowlist, cfg.ErrorLogSearchTimeout)
	if err != nil {
		return nil, fmt.Errorf("worker: build error log reader: %w", err)
	}
	local := tool.NewExecutor(nil, identity, nil, commitsReader, errorLogReader)
	mcpTokenManager, err := auth.NewMCPTokenManager(mcpConfig.JWT)
	if err != nil {
		return nil, fmt.Errorf("worker: build MCP token manager: %w", err)
	}
	delegation, err := auth.NewMCPDelegation(identity, mcpTokenManager)
	if err != nil {
		return nil, fmt.Errorf("worker: build MCP delegation: %w", err)
	}
	mcpRunner, err := mcpclient.NewClient("http://"+mcpConfig.Addr+"/mcp", mcpConfig.CallTimeout)
	if err != nil {
		return nil, fmt.Errorf("worker: build MCP client: %w", err)
	}
	runner, err := agent.NewWithMCP(ctx, client, local, mcpRunner, delegation)
	if err != nil {
		return nil, fmt.Errorf("worker: build agent: %w", err)
	}
	return runner, nil
}
