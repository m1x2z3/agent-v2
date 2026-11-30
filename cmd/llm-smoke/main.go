// Command llm-smoke 手动验证一次真实的 OpenAI 兼容模型调用。
//
// 它只做一件事：读配置、构造客户端、发送一条消息、打印结果。
// 不启动 HTTP 服务、不调用工具，也不作为后续阶段的通用 CLI。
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

	"agent-v2/internal/config"
	"agent-v2/internal/llm"
)

// defaultPrompt 是 smoke 默认发送的消息。
const defaultPrompt = "请只回复：模型调用成功"

func main() {
	if err := run(); err != nil {
		// 错误文本由 config/llm 生成，已保证不含 API Key、请求头或响应正文。
		fmt.Fprintln(os.Stderr, "llm-smoke:", err)
		os.Exit(1)
	}
}

func run() error {
	prompt := flag.String("prompt", defaultPrompt, "发送给模型的用户消息")
	flag.Parse()

	content := strings.TrimSpace(*prompt)
	if content == "" {
		return errors.New("-prompt must not be empty")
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

	reply, err := client.Chat(ctx, []llm.Message{{Role: llm.RoleUser, Content: content}})
	if err != nil {
		// *llm.Error 的文本形如 "llm: LLM_AUTH (http 401): authentication failed"，
		// 已经包含稳定错误码与状态码，且不含敏感内容。
		return err
	}

	// stdout 只放模型文本，方便脚本取用；诊断信息走 stderr。
	fmt.Println(reply.Content)

	fmt.Fprintf(os.Stderr, "model=%s\n", reply.Model)
	return nil
}
