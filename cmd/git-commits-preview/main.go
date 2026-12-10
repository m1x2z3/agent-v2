// Command git-commits-preview 是当前团队 Admin 的本机只读预览入口。
// 它只从进程环境读取 AGENT_ACCESS_TOKEN，团队来自可信身份，仓库 ID 必填。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/store"
)

const (
	defaultPreviewLimit = 5
	maxPreviewLimit     = 20
)

const usage = `usage:
  git-commits-preview -repository-id <id> [-limit 5]
AGENT_ACCESS_TOKEN must be provided in the process environment.
Only the current team's Admin may preview an enabled repository.
No approval is required to preview; output does not grant model egress.
`

type arguments struct {
	repositoryID string
	limit        int
}

func main() {
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	if err := run(ctx, args, output); err != nil {
		if _, writeErr := fmt.Fprintln(diagnostics, "git-commits-preview:", err); writeErr != nil {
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
		return commandError("start preview", err)
	}

	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return commandError("load jwt configuration", err)
	}
	token := strings.TrimSpace(os.Getenv("AGENT_ACCESS_TOKEN"))
	if token == "" {
		return errors.New("AGENT_ACCESS_TOKEN is required")
	}

	// 认证/查库沿用数据库预算，Git 读取另受 GIT_READ_TIMEOUT 约束。
	ctx, cancel := context.WithTimeout(ctx, cfg.Database.Timeout+cfg.GitReadTimeout)
	defer cancel()

	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return commandError("open database", err)
	}
	defer st.Close()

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
		return commandError("authenticate", err)
	}
	ctx, err = auth.WithIdentity(ctx, identity)
	if err != nil {
		return commandError("attach identity", err)
	}
	// Admin 检查必须在任何仓库查询或 Git 读取前完成。
	if _, err := auth.Authorize(ctx, auth.OperationPreviewRecentCommits); err != nil {
		return commandError("authorize preview", err)
	}

	client, err := gitrepo.NewClient("")
	if err != nil {
		return errors.New("git executable is unavailable")
	}
	// 预览复用 Reader 的查库、目录身份复查和 main 快照，但不检查外发批准。
	reader, err := gitrepo.NewReader(st, client, nil, cfg.GitReadTimeout)
	if err != nil {
		return errors.New("configure commit reader failed")
	}
	result, err := reader.PreviewRecentCommits(ctx, identity.Membership.TenantID, p.repositoryID, p.limit)
	if errors.Is(err, gitrepo.ErrRepositoryUnavailable) {
		return errors.New("repository not found")
	}
	if err != nil {
		return commandError("read commits", err)
	}

	// 候选与工具摘要使用同一提交 ID；候选不等于批准，不写配置、不调用模型。
	outputValue := previewOutput{
		SchemaVersion: 1,
		DataSource:    "local_git",
		Branch:        "main",
		RepositoryID:  result.RepositoryID,
		Commits:       make([]previewCommit, 0, len(result.Commits)),
		Candidates:    make([]previewCandidate, 0, len(result.Commits)),
	}
	for _, commit := range result.Commits {
		outputValue.Commits = append(outputValue.Commits, previewCommit{
			CommitID: commit.ID, Subject: commit.Subject,
			CommittedAt: commit.CommittedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
		outputValue.Candidates = append(outputValue.Candidates, previewCandidate{
			TenantID: identity.Membership.TenantID, RepositoryID: result.RepositoryID, CommitID: commit.ID,
		})
	}
	encoded, err := json.Marshal(outputValue)
	if err != nil {
		return errors.New("encode preview failed")
	}
	encoded = append(encoded, '\n')
	written, err := output.Write(encoded)
	if err != nil {
		return errors.New("preview completed but output failed")
	}
	if written != len(encoded) {
		return errors.New("preview completed but output was truncated")
	}
	return nil
}

type previewCommit struct {
	CommitID    string `json:"commit_id"`
	Subject     string `json:"subject"`
	CommittedAt string `json:"committed_at"`
}

type previewCandidate struct {
	TenantID     string `json:"tenant_id"`
	RepositoryID string `json:"repository_id"`
	CommitID     string `json:"commit_id"`
}

type previewOutput struct {
	SchemaVersion int                `json:"schema_version"`
	DataSource    string             `json:"data_source"`
	Branch        string             `json:"branch"`
	RepositoryID  string             `json:"repository_id"`
	Commits       []previewCommit    `json:"commits"`
	Candidates    []previewCandidate `json:"candidates"`
}

func parseArguments(args []string) (arguments, error) {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
		return arguments{}, flag.ErrHelp
	}
	flags := flag.NewFlagSet("git-commits-preview", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var repositoryID, rawLimit string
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
	add("repository-id", &repositoryID)
	add("limit", &rawLimit)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return arguments{}, flag.ErrHelp
		}
		return arguments{}, errors.New("invalid arguments; use -help")
	}
	if flags.NArg() != 0 {
		return arguments{}, errors.New("positional arguments are not allowed")
	}
	if !validRepositoryID(repositoryID) {
		return arguments{}, errors.New("a valid repository-id is required")
	}
	limit := defaultPreviewLimit
	if rawLimit != "" {
		value, err := strconv.Atoi(rawLimit)
		if err != nil || value < 1 || value > maxPreviewLimit {
			return arguments{}, errors.New("limit must be an integer between 1 and 20")
		}
		limit = value
	}
	return arguments{repositoryID: repositoryID, limit: limit}, nil
}

func validRepositoryID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	c := value[0]
	if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func commandError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%s failed", op)
}

func writeText(output io.Writer, text string) error {
	if _, err := io.WriteString(output, text); err != nil {
		return errors.New("write output failed")
	}
	return nil
}
