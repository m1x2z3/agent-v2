// Command server 启动 agent-v2 的 HTTP 服务。
//
// 启动顺序：配置及 JWT 校验 -> PostgreSQL 连接与迁移 -> 认证入口/Agent 装配 -> HTTP 监听。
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
	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/httpapi"
	"agent-v2/internal/issue"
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

// buildAgent 装配生产 Agent；模型未配置时返回 nil，认证与查询能力不受影响。
//
// 未配置模型时返回 nil（不构造模型客户端或检索器、不发起网络请求），
// 执行接口返回 MODEL_NOT_CONFIGURED；认证与授权查询继续使用正式业务链路。
func buildAgent(ctx context.Context, cfg config.Config, st *store.Store, identity tool.IdentityRechecker, logger *slog.Logger) (*agent.Agent, error) {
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
	// 模型外发检索只能命中当前团队的批准版本，未批准时按许可不足拒绝。
	searcher, err := document.NewSearcherWithModelAccess(
		st, cfg.Embedding, cfg.DocumentSearchTimeout, cfg.DocumentModelAccessAllowlist)
	if err != nil {
		return nil, fmt.Errorf("build document searcher: %w", err)
	}
	// Issue 工具同样只读取当前团队；Reader 的查询与校验共享数据库单次预算。
	issueReader, err := issue.NewReader(st, cfg.IssueModelAccessAllowlist, cfg.Database.Timeout)
	if err != nil {
		return nil, fmt.Errorf("build issue reader: %w", err)
	}
	// Git 工具不按启动时仓库数量决定是否公布；空表仍暴露静态定义，调用时查库。
	// Git 可执行文件是装配依赖，缺失时启动失败，避免公布一个无法执行的工具。
	gitClient, err := gitrepo.NewClient("")
	if err != nil {
		return nil, fmt.Errorf("build git client: %w", err)
	}
	commitsReader, err := gitrepo.NewReader(
		st, gitClient, cfg.GitModelAccessAllowlist, cfg.GitReadTimeout)
	if err != nil {
		return nil, fmt.Errorf("build commit reader: %w", err)
	}
	// 日志 Reader 只持有查库依赖、总预算和只读白名单；不按启动时日志数量公布工具。
	errorLogReader, err := errorlog.NewReader(
		st, cfg.ErrorLogModelAccessAllowlist, cfg.ErrorLogSearchTimeout)
	if err != nil {
		return nil, fmt.Errorf("build error log reader: %w", err)
	}
	// 工具执行前会用同一身份服务重新查询当前账号、成员和角色。
	runner, err := agent.New(ctx, client, tool.NewExecutor(
		searcher, identity, issueReader, commitsReader, errorLogReader))
	if err != nil {
		return nil, fmt.Errorf("build agent: %w", err)
	}

	return runner, nil
}

// run 启动 HTTP 服务并阻塞，直到收到 SIGINT/SIGTERM 或监听失败。
//
// 返回 nil 表示按信号正常退出；返回错误表示配置、监听或优雅退出失败。
// 启动顺序固定为：配置及 JWT 校验 -> 数据库连接与迁移 -> 认证入口 -> HTTP 监听。
func run(logger *slog.Logger) error {
	// 配置：进程环境变量 > 项目根目录 .env > 代码默认值。
	// 这一层只解析与校验，不建立任何连接；失败直接放弃启动。
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// 认证服务器必须显式加载签名配置；缺失或非法时在连库/迁移前拒绝，
	// 不能退回仅健康检查模式，更不能提供默认密钥或关闭认证开关。
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return err
	}
	tokenManager, err := auth.NewTokenManager(jwtConfig)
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

	// 迁移：依次创建核心表、文档表与身份表，文档迁移要求事先安装 public.vector 0.8.7；
	// 重复启动按版本号与 checksum 跳过。失败同样在监听前返回。
	if err := storeDB.Migrate(ctx); err != nil {
		return err
	}
	logger.Info("database migrated")

	// 只向登录服务注入身份读取能力；共享保护组件，不为每次请求重置额度。
	// 认证通过后，业务请求复用同一 scope 进入 Store 与 Agent。
	login, err := auth.NewLoginService(storeDB, tokenManager, auth.NewLoginGuard())
	if err != nil {
		return err
	}
	identity, err := auth.NewIdentityService(storeDB, tokenManager)
	if err != nil {
		return err
	}
	// 模型未配置时 agentRunner 为 nil：认证与查询仍可用，执行请求返回 MODEL_NOT_CONFIGURED。
	agentRunner, err := buildAgent(ctx, cfg, storeDB, identity, logger)
	if err != nil {
		return err
	}
	handler, err := httpapi.NewAuthenticationHandler(login, identity, storeDB, agentRunner, logger,
		httpapi.HandlerConfig{
			AgentRequestTimeout: cfg.AgentRequestTimeout,
			// 持久化请求复用文档检索预算作为上限，均远小于整请求预算。
			PersistenceTimeout: cfg.DocumentSearchTimeout,
			RunModel:           cfg.LLM.Model,
		})
	if err != nil {
		return err
	}

	server := &http.Server{
		// 监听地址（HTTP_ADDR），默认 127.0.0.1:18080；配置加载时已限制为数字回环地址。
		Addr: cfg.HTTPAddr,
		// 当前开放 /health、/auth/login 和 /auth/me；已注册业务路径仍统一返回 503。
		Handler: handler,
		// 只等待请求头读完（HTTP_READ_HEADER_TIMEOUT，默认 5s），
		// 登录 body 另受固定 5 秒整请求预算保护；不读取 body 的路径按需关闭连接。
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
