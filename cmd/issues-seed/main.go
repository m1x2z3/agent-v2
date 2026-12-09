// Command issues-seed 使用进程环境中的 AGENT_ACCESS_TOKEN 认证，
// 把固定的 issue-demo-v1 演示数据导入当前团队的数据库，并输出白名单候选。
//
// 它不迁移数据库、不创建账号/团队、不读取外部文件、不接受目标团队或 Token 参数，
// 也不修改任何外发配置；候选仍需 Owner 人工检查后另行批准并重启。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/issue"
	"agent-v2/internal/store"
)

const usage = "usage: issues-seed\n\n从进程环境读取 AGENT_ACCESS_TOKEN，导入 issue-demo-v1 并输出白名单候选。\n"

// 成功输出只包含数据集版本、写入统计和候选；不输出正文、Token 或连接信息。
type seedSummary struct {
	DatasetVersion string      `json:"dataset_version"`
	Inserted       int         `json:"inserted"`
	Skipped        int         `json:"skipped"`
	Candidates     []candidate `json:"candidates"`
}

type candidate struct {
	TenantID    string `json:"tenant_id"`
	IssueID     string `json:"issue_id"`
	ContentHash string `json:"content_hash"`
}

func main() {
	// 断管应作为输出错误返回，不能被 SIGPIPE 直接终止而丢失提交状态说明。
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	if err := run(ctx, args, output); err != nil {
		if _, writeErr := fmt.Fprintln(diagnostics, "issues-seed:", err); writeErr != nil {
			return 1
		}
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, output io.Writer) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start seed: %w", err)
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		return writeText(output, usage)
	}
	if len(args) != 0 {
		// 不回显未知参数，避免把误传的 Token 或路径写入诊断。
		return errors.New("invalid arguments; issues-seed accepts no arguments")
	}

	// Token 只来自进程环境；不从命令行或 .env 补齐。
	token := strings.TrimSpace(os.Getenv("AGENT_ACCESS_TOKEN"))
	if token == "" {
		return errors.New("AGENT_ACCESS_TOKEN is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return fmt.Errorf("load jwt configuration: %w", err)
	}

	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer st.Close()

	// 复用服务端验签与当前身份查询；团队和角色只来自数据库结果。
	tokenManager, err := auth.NewTokenManager(jwtConfig)
	if err != nil {
		return errors.New("configure token verifier failed")
	}
	identityService, err := auth.NewIdentityService(st, tokenManager)
	if err != nil {
		return errors.New("configure identity service failed")
	}
	identity, err := identityService.Authenticate(ctx, token)
	if err != nil {
		return fmt.Errorf("authenticate: %w", err)
	}
	ctx, err = auth.WithIdentity(ctx, identity)
	if err != nil {
		return fmt.Errorf("attach identity: %w", err)
	}
	if _, err := auth.Authorize(ctx, auth.OperationSeedIssues); err != nil {
		return fmt.Errorf("authorize seed: %w", err)
	}

	issues := issue.DemoIssues(identity.Membership.TenantID)
	if len(issues) != issue.DemoIssueCount {
		return errors.New("demo dataset is incomplete")
	}
	result, err := st.SeedIssues(ctx, identity.Membership.TenantID, issues)
	if err != nil {
		return classifySeedError(err)
	}

	// 候选复用与读取、种子相同的哈希规则；不把 Issue 正文写入输出。
	candidates := make([]candidate, 0, len(issues))
	for _, item := range issues {
		hash, err := store.IssueContentHash(item)
		if err != nil {
			return errors.New("compute candidate hash failed")
		}
		candidates = append(candidates, candidate{
			TenantID: identity.Membership.TenantID, IssueID: item.IssueID, ContentHash: hash,
		})
	}
	encoded, err := json.Marshal(seedSummary{
		DatasetVersion: issue.DemoDatasetVersion,
		Inserted:       result.Inserted,
		Skipped:        result.Skipped,
		Candidates:     candidates,
	})
	if err != nil {
		return errors.New("encode seed summary failed")
	}
	// 导入已提交；之后的输出失败不能描述成回滚，提示核对状态后幂等重跑。
	if _, err := output.Write(append(encoded, '\n')); err != nil {
		return errors.New("seed committed but summary output failed; verify state before retrying")
	}
	return nil
}

// classifySeedError 只返回固定安全分类；不输出数据库诊断、内容或已有行信息。
func classifySeedError(err error) error {
	switch {
	case errors.Is(err, store.ErrIssueSeedCommitUnknown):
		return errors.New("seed commit outcome is unknown; verify state before retrying")
	case errors.Is(err, store.ErrIssueSeedConflict):
		return errors.New("existing issue content differs from the demo dataset; no rows were changed")
	case errors.Is(err, store.ErrIssueSeedTenantNotFound):
		return errors.New("current team does not exist")
	case errors.Is(err, store.ErrInvalidIssueData):
		return errors.New("stored issue data is invalid")
	case errors.Is(err, store.ErrInvalidInput):
		return errors.New("demo dataset or current identity is invalid")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("import issues: %w", err)
	default:
		return errors.New("import issues failed")
	}
}

func writeText(output io.Writer, text string) error {
	if _, err := io.WriteString(output, text); err != nil {
		return errors.New("write output failed")
	}
	return nil
}
