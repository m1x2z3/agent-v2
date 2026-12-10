// Command error-logs-seed 由当前团队 Admin 导入固定错误日志样例。
// 它只从进程环境读取 AGENT_ACCESS_TOKEN，不迁移数据库、不修改批准、不调用模型。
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
	"agent-v2/internal/errorlog"
	"agent-v2/internal/store"
)

const (
	maxSeedOutputBytes = 256 << 10
	usage              = "usage: error-logs-seed\n\n从进程环境读取 AGENT_ACCESS_TOKEN，导入 error-log-demo-v1 并输出批准候选。\n"
)

var errSeedOutputTooLarge = errors.New("candidate output exceeds 256 KiB")

type seedCandidate struct {
	TenantID    string `json:"tenant_id"`
	LogID       string `json:"log_id"`
	ContentHash string `json:"content_hash"`
}

type seedOutput struct {
	DatasetVersion string          `json:"dataset_version"`
	StartTime      string          `json:"start_time"`
	EndTime        string          `json:"end_time"`
	Inserted       int             `json:"inserted"`
	Skipped        int             `json:"skipped"`
	Candidates     []seedCandidate `json:"candidates"`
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
		if _, writeErr := fmt.Fprintln(diagnostics, "error-logs-seed:", err); writeErr != nil {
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
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
		return writeText(output, usage)
	}
	if len(args) != 0 {
		return errors.New("invalid arguments; error-logs-seed accepts no arguments")
	}
	if err := ctx.Err(); err != nil {
		return commandError("start seed", err)
	}
	token := strings.TrimSpace(os.Getenv("AGENT_ACCESS_TOKEN"))
	if token == "" {
		return errors.New("AGENT_ACCESS_TOKEN is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return commandError("load jwt configuration", err)
	}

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
	if _, err := auth.Authorize(ctx, auth.OperationSeedErrorLogs); err != nil {
		return commandError("authorize seed", err)
	}
	tenantID := identity.Membership.TenantID
	logs := errorlog.DemoLogs(tenantID)
	if len(logs) != errorlog.DemoLogCount {
		return errors.New("demo dataset is incomplete")
	}

	candidates := make([]seedCandidate, 0, len(logs))
	for _, log := range logs {
		hash, err := store.ErrorLogContentHash(log)
		if err != nil {
			return errors.New("compute candidate hash failed")
		}
		candidates = append(candidates, seedCandidate{TenantID: tenantID, LogID: log.LogID, ContentHash: hash})
	}
	startTime := errorlog.DemoStartTime().UTC().Format("2006-01-02T15:04:05Z")
	endTime := errorlog.DemoEndTime().UTC().Format("2006-01-02T15:04:05Z")
	// 写事务前用实际团队 ID 和 500 项候选做一次完整大小预检；
	// inserted/skipped 取最大三位数，预留实际计数编码长度。
	_, err = encodeSeedOutput(seedOutput{
		DatasetVersion: errorlog.DemoDatasetVersion, StartTime: startTime, EndTime: endTime,
		Inserted: errorlog.DemoLogCount, Skipped: errorlog.DemoLogCount, Candidates: candidates,
	})
	if errors.Is(err, errSeedOutputTooLarge) {
		return errSeedOutputTooLarge
	}
	if err != nil {
		return errors.New("precheck candidate output failed")
	}

	ctx, cancel := context.WithTimeout(ctx, cfg.Database.Timeout)
	defer cancel()
	result, err := st.SeedErrorLogs(ctx, tenantID, logs)
	if err != nil {
		return classifySeedError(err)
	}
	if ctx.Err() != nil || result.Inserted < 0 || result.Skipped < 0 ||
		result.Inserted+result.Skipped != errorlog.DemoLogCount {
		return errors.New("seed committed but output failed")
	}
	actual, err := encodeSeedOutput(seedOutput{
		DatasetVersion: errorlog.DemoDatasetVersion, StartTime: startTime, EndTime: endTime,
		Inserted: result.Inserted, Skipped: result.Skipped, Candidates: candidates,
	})
	// 编码也消耗预算，只有完整编码及末尾换行通过大小和取消检查后才发布候选。
	if err != nil || ctx.Err() != nil {
		return errors.New("seed committed but output failed")
	}
	if written, err := output.Write(actual); err != nil || written != len(actual) {
		return errors.New("seed committed but output failed")
	}
	return nil
}

func encodeSeedOutput(value seedOutput) ([]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, '\n')
	if len(encoded) > maxSeedOutputBytes {
		return nil, errSeedOutputTooLarge
	}
	return encoded, nil
}

func classifySeedError(err error) error {
	switch {
	// COMMIT 发出后发生超时/断线，不能以普通取消掩盖提交结果不确定。
	case errors.Is(err, store.ErrErrorLogSeedCommitUnknown):
		return errors.New("seed commit outcome is unknown; verify state before retrying")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return commandError("import error logs", err)
	case errors.Is(err, store.ErrErrorLogSeedConflict):
		return errors.New("existing error log content differs from the demo dataset; no rows were changed")
	case errors.Is(err, store.ErrErrorLogSeedTenantNotFound):
		return errors.New("current team does not exist")
	case errors.Is(err, store.ErrInvalidInput), errors.Is(err, store.ErrInvalidErrorLogData):
		return errors.New("seed data or current identity is invalid")
	default:
		return errors.New("import error logs failed")
	}
}

func commandError(op string, err error) error {
	// CLI 只输出安全分类，不能把包含数据库诊断的 Join/包装链拼到 stderr。
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", op, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, context.DeadlineExceeded)
	}
	return fmt.Errorf("%s failed", op)
}

func writeText(output io.Writer, text string) error {
	if written, err := io.WriteString(output, text); err != nil || written != len(text) {
		return errors.New("write output failed")
	}
	return nil
}
