// Command git-repositories-admin 是可信本机 Owner 的仓库登记与启停入口。
// 它持有数据库凭证和本机目录访问权，不使用业务 Token，也不是普通团队 Admin 的自助接口。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"agent-v2/internal/config"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/store"
)

const usage = `usage:
  git-repositories-admin register -repository-id <id> -tenant-id <id> -name <name> -path <absolute>
  git-repositories-admin set-status -repository-id <id> -tenant-id <id> -status <enabled|disabled>
The target database must already be migrated.
No AGENT_ACCESS_TOKEN is read; repository registration never grants model egress.
`

type arguments struct {
	command      string
	repositoryID string
	tenantID     string
	name         string
	path         string
	status       string
}

func main() {
	// 断管作为输出失败处理，保留“已提交但输出失败”的诊断机会。
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	if err := run(ctx, args, output); err != nil {
		if _, writeErr := fmt.Fprintln(diagnostics, "git-repositories-admin:", err); writeErr != nil {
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
	p, err := parseArguments(args)
	if errors.Is(err, flag.ErrHelp) {
		return writeText(output, usage)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return commandError("start repository command", err)
	}

	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	// 登记同时做 Git 检查和数据库写入，预算叠加；启停只查数据库。
	budget := cfg.Database.Timeout
	if p.command == "register" {
		budget += cfg.GitReadTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return commandError("open database", err)
	}
	defer st.Close()

	switch p.command {
	case "register":
		return registerRepository(ctx, st, p, output)
	case "set-status":
		return setRepositoryStatus(ctx, st, p, output)
	default:
		return errors.New("unknown subcommand; use -help")
	}
}

func registerRepository(ctx context.Context, st *store.Store, p arguments, output io.Writer) error {
	client, err := gitrepo.NewClient("")
	if err != nil {
		return errors.New("git executable is unavailable")
	}
	// 目录规范化、Git 边界和身份读取都在 SQL 写事务外完成。
	inspected, err := gitrepo.InspectRepository(ctx, client, p.path)
	if err != nil {
		return inspectError(ctx, err)
	}
	result, err := st.RegisterGitRepository(ctx, store.GitRepositoryRegistration{
		RepositoryID:      p.repositoryID,
		TenantID:          p.tenantID,
		Name:              p.name,
		LocalPath:         inspected.CanonicalPath,
		DirectoryIdentity: inspected.DirectoryIdentity,
	})
	if err != nil {
		return storeError(ctx, err)
	}
	status := "unchanged"
	if result.Created {
		status = "created"
	}
	if err := writeText(output, status+"\n"); err != nil {
		// 数据库已提交或已确认无变化；不能描述成回滚，重试仍幂等。
		return errors.New("repository change committed but status output failed; retry is safe")
	}
	return nil
}

func setRepositoryStatus(ctx context.Context, st *store.Store, p arguments, output io.Writer) error {
	enabled := p.status == "enabled"
	if err := st.SetGitRepositoryEnabled(ctx, p.tenantID, p.repositoryID, enabled); err != nil {
		return storeError(ctx, err)
	}
	if err := writeText(output, "updated\n"); err != nil {
		return errors.New("repository status committed but output failed; retry is safe")
	}
	return nil
}

func parseArguments(args []string) (arguments, error) {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
		return arguments{}, flag.ErrHelp
	}
	if len(args) == 0 {
		return arguments{}, errors.New("a subcommand is required; use -help")
	}
	p := arguments{command: args[0]}
	flags := flag.NewFlagSet("git-repositories-admin", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	add := func(name string, target *string) {
		seen := false
		flags.Func(name, name, func(value string) error {
			if seen {
				return errors.New("duplicate argument")
			}
			seen, *target = true, value
			return nil
		})
	}
	switch p.command {
	case "register":
		add("repository-id", &p.repositoryID)
		add("tenant-id", &p.tenantID)
		add("name", &p.name)
		add("path", &p.path)
	case "set-status":
		add("repository-id", &p.repositoryID)
		add("tenant-id", &p.tenantID)
		add("status", &p.status)
	default:
		return arguments{}, errors.New("unknown subcommand; use -help")
	}
	// 原始 flag 错误可能带出误传的路径或 ID；只输出固定文本。
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return arguments{}, flag.ErrHelp
		}
		return arguments{}, errors.New("invalid arguments; use -help")
	}
	if flags.NArg() != 0 {
		return arguments{}, errors.New("positional arguments are not allowed")
	}
	switch p.command {
	case "register":
		if strings.TrimSpace(p.repositoryID) == "" || strings.TrimSpace(p.tenantID) == "" ||
			strings.TrimSpace(p.name) == "" || strings.TrimSpace(p.path) == "" {
			return arguments{}, errors.New("repository-id, tenant-id, name and path are required")
		}
	case "set-status":
		if strings.TrimSpace(p.repositoryID) == "" || strings.TrimSpace(p.tenantID) == "" {
			return arguments{}, errors.New("repository-id and tenant-id are required")
		}
		if p.status != "enabled" && p.status != "disabled" {
			return arguments{}, errors.New("status must be enabled or disabled")
		}
	}
	return p, nil
}

// inspectError 只返回固定分类，不回显路径或 Git 诊断。
func inspectError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return commandError("inspect repository", err)
	case errors.Is(err, gitrepo.ErrInvalidDirectory):
		return errors.New("path is not a usable directory")
	case errors.Is(err, gitrepo.ErrRepositoryIncomplete):
		return errors.New("repository is incomplete or linked")
	case errors.Is(err, gitrepo.ErrInvalidRepository):
		return errors.New("path is not a valid standalone repository")
	default:
		return errors.New("inspect repository failed")
	}
}

func storeError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return commandError("repository database operation", err)
	case errors.Is(err, store.ErrInvalidInput):
		return errors.New("invalid repository metadata")
	case errors.Is(err, store.ErrGitRepositoryConflict):
		return errors.New("conflicting repository registration")
	case errors.Is(err, store.ErrGitRepositoryTenantNotFound):
		return errors.New("tenant does not exist")
	case errors.Is(err, store.ErrGitRepositoryNotFound):
		return errors.New("repository not found")
	default:
		return errors.New("repository database operation failed")
	}
}

func commandError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%s failed", op)
}

func writeText(output io.Writer, text string) error {
	n, err := io.WriteString(output, text)
	if err != nil {
		return err
	}
	// 输出不完整也必须报错；调用者据此说明数据库已提交，不能误报成功或回滚。
	if n != len(text) {
		return io.ErrShortWrite
	}
	return nil
}
