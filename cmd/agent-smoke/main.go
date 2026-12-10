// Command agent-smoke 真实执行一次「分析 + 决策 + 回答」的结构化链路。
//
// 它读取进程环境中的 AGENT_ACCESS_TOKEN，验签并复查当前身份后执行一次 Agent；
// 不启动 HTTP 服务，也不是后续阶段的通用 CLI。Token 不从命令行或 .env 补齐。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

// defaultQuestion 是 smoke 默认问题。
//
// 选一条会走工具路径的题：不带参数运行时就能直接看到 tool_calls 输出，
// 也印证「时间来自工具而不是模型编造」。
const defaultQuestion = "请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "agent-smoke:", describe(err))
		os.Exit(1)
	}
}

func run() error {
	question := flag.String("question", defaultQuestion, "发送给 Agent 的用户问题")
	flag.Parse()

	trimmed := strings.TrimSpace(*question)
	if trimmed == "" {
		return errors.New("-question must not be empty")
	}

	// Token 只来自进程环境；不从命令行参数或 .env 补齐，也不记录原值。
	token := strings.TrimSpace(os.Getenv("AGENT_ACCESS_TOKEN"))
	if token == "" {
		return errors.New("AGENT_ACCESS_TOKEN is required")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 验签与当前身份查询复用服务端组件；smoke 不自动迁移数据库。
	tokenManager, err := auth.NewTokenManager(jwtConfig)
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()

	identityService, err := auth.NewIdentityService(st, tokenManager)
	if err != nil {
		return err
	}
	identity, err := identityService.Authenticate(ctx, token)
	if err != nil {
		return err
	}
	ctx, err = auth.WithIdentity(ctx, identity)
	if err != nil {
		return err
	}
	if _, err := auth.Authorize(ctx, auth.OperationRunAgent); err != nil {
		return err
	}

	// 缺少 API Key 等配置问题在这里失败，不会发起任何网络请求。
	client, err := llm.NewClient(cfg.LLM)
	if err != nil {
		return err
	}

	// smoke 只演示时间工具；检索依赖为 nil，不提供内置文档搜索。
	// 工具执行前会使用同一身份复查依赖重新查询当前角色。
	chain, err := agent.New(ctx, client, tool.NewExecutor(nil, identityService, nil, nil, nil))
	if err != nil {
		return err
	}

	result, err := chain.Run(ctx, trimmed)
	if err != nil {
		return err
	}

	// 先打印工具轨迹：真实演示时能直接看到工具确实被执行过。
	if len(result.ToolCalls) == 0 {
		fmt.Println("tool_calls: (none)")
	} else {
		for i, call := range result.ToolCalls {
			fmt.Printf("tool_calls[%d]: name=%s arguments=%s output=%s\n",
				i, call.ToolName, string(call.Arguments), string(call.Output))
		}
	}

	fmt.Printf("summary: %s\n", result.Analysis.Summary)
	fmt.Printf("answer: %s\n", result.Answer.Answer)

	// 这是配置里的模型名，不是上游返回值，别混为一谈。
	fmt.Fprintf(os.Stderr, "configured_model=%s\n", cfg.LLM.Model)
	return nil
}

// describe 输出阶段、操作与稳定错误分类，不输出原始模型内容或密钥。
//
// agent.StageError 的文本已包含阶段与操作；这里再补一个可机读的分类，
// 让失败原因不必靠解析自然语言判断。
func describe(err error) string {
	classification := classify(err)
	if classification == "" {
		return err.Error()
	}
	return "class=" + classification + " " + err.Error()
}

// classify 按稳定错误判断顺序给出可机读分类。
func classify(err error) string {
	switch {
	case errors.Is(err, agent.ErrEmptyQuestion):
		return "empty_question"
	case errors.Is(err, structuredoutput.ErrInvalidSemantics):
		return "invalid_semantics"
	case errors.Is(err, structuredoutput.ErrInvalidJSON):
		return "invalid_json"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}

	var apiErr *llm.Error
	if errors.As(err, &apiErr) {
		return "llm_" + string(apiErr.Code)
	}

	return ""
}
