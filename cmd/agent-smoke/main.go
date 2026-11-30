// Command agent-smoke 真实执行一次「分析 + 回答」两段结构化链路。
//
// 它只做一件事：读配置、构造客户端与 Agent、发一个问题、打印结构化结果。
// 不启动 HTTP 服务、不调用工具，也不是后续阶段的通用 CLI。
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
	"agent-v2/internal/config"
	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
)

// defaultQuestion 是 smoke 默认问题。
const defaultQuestion = "用一句话说明为什么结构化输出便于程序校验"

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

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// 缺少 API Key 等配置问题在这里失败，不会发起任何网络请求。
	client, err := llm.NewClient(cfg.LLM)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	chain, err := agent.New(ctx, client)
	if err != nil {
		return err
	}

	result, err := chain.Run(ctx, trimmed)
	if err != nil {
		return err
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
