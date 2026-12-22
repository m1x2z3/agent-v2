// Command async-recovery 提供可信本机使用的异步故障核对入口。
//
// 它不接受业务 Token，不自动执行数据库迁移，也不提供未知结果重试、
// running 接管、强制成功或强制失败操作。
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
	"strings"
	"syscall"
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/queue"
	"agent-v2/internal/recovery"
	"agent-v2/internal/store"
)

const usage = `usage:
  async-recovery scan [-idle-threshold <duration>]
  async-recovery reconcile -tenant-id <id> -run-id <id>
  async-recovery inspect -tenant-id <id> -run-id <id>
  async-recovery publish-unattempted -tenant-id <id> -run-id <id>
  async-recovery ack-terminal -tenant-id <id> -run-id <id>
`

func main() {
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	if err := run(ctx, args, output); err != nil {
		_, _ = fmt.Fprintln(diagnostics, "async-recovery:", err)
		return 1
	}
	return 0
}

type arguments struct {
	command       string
	tenantID      string
	runID         string
	idleThreshold time.Duration
}

func run(ctx context.Context, args []string, output io.Writer) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	parsed, err := parseArguments(args)
	if errors.Is(err, flag.ErrHelp) {
		_, writeErr := io.WriteString(output, usage)
		return writeErr
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return errors.New("load configuration failed")
	}
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return errors.New("open database failed")
	}
	defer st.Close()
	redisClient := queue.NewRedisClient(cfg.Redis)
	defer redisClient.Close()
	publisher, err := queue.NewPublisher(st, redisClient, cfg.Redis.Stream)
	if err != nil {
		return errors.New("configure publisher failed")
	}
	service, err := recovery.NewService(st, redisClient, publisher, cfg.Redis.Stream, cfg.Redis.RecoveryPendingLimit)
	if err != nil {
		return errors.New("configure recovery service failed")
	}
	switch parsed.command {
	case "scan":
		idleThreshold := cfg.Redis.RecoveryIdleThreshold
		if parsed.idleThreshold > 0 {
			idleThreshold = parsed.idleThreshold
		}
		result, err := service.ScanPending(ctx, cfg.Redis.WorkerGroup, idleThreshold)
		if err != nil {
			return err
		}
		return writeJSON(output, result)
	case "reconcile":
		result, err := service.ReconcilePublish(ctx, parsed.tenantID, parsed.runID)
		if err != nil {
			return err
		}
		return writeJSON(output, result)
	case "inspect":
		snapshot, err := st.GetAsyncRecoverySnapshot(ctx, parsed.tenantID, parsed.runID)
		if err != nil {
			return err
		}
		return writeJSON(output, snapshot)
	case "publish-unattempted":
		result, err := service.PublishUnattempted(ctx, parsed.tenantID, parsed.runID)
		if err != nil {
			return err
		}
		return writeJSON(output, result)
	case "ack-terminal":
		result, err := service.AckTerminal(ctx, parsed.tenantID, parsed.runID, cfg.Redis.WorkerGroup)
		if err != nil {
			return err
		}
		return writeJSON(output, result)
	default:
		return errors.New("invalid command")
	}
}

func parseArguments(args []string) (arguments, error) {
	if len(args) == 0 {
		return arguments{}, errors.New("command is required")
	}
	command := args[0]
	if command == "-h" || command == "--help" {
		return arguments{}, flag.ErrHelp
	}
	if !validCommand(command) {
		return arguments{}, errors.New("invalid command")
	}
	flags := flag.NewFlagSet("async-recovery "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	out := arguments{command: command}
	var seenTenant, seenRun, seenIdle bool
	flags.Func("tenant-id", "target tenant", func(value string) error {
		if seenTenant {
			return errors.New("duplicate tenant-id")
		}
		seenTenant = true
		out.tenantID = value
		return nil
	})
	flags.Func("run-id", "target run", func(value string) error {
		if seenRun {
			return errors.New("duplicate run-id")
		}
		seenRun = true
		out.runID = value
		return nil
	})
	flags.Func("idle-threshold", "pending observation threshold", func(value string) error {
		if seenIdle {
			return errors.New("duplicate idle-threshold")
		}
		seenIdle = true
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed <= 0 {
			return errors.New("idle-threshold must be positive")
		}
		out.idleThreshold = parsed
		return nil
	})
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return arguments{}, flag.ErrHelp
		}
		return arguments{}, errors.New("invalid arguments")
	}
	if flags.NArg() != 0 {
		return arguments{}, errors.New("positional arguments are not allowed")
	}
	needsTarget := command != "scan"
	if needsTarget && (strings.TrimSpace(out.tenantID) == "" || strings.TrimSpace(out.runID) == "") {
		return arguments{}, errors.New("tenant-id and run-id are required")
	}
	if command == "scan" && (seenTenant || seenRun) {
		return arguments{}, errors.New("scan does not accept tenant-id or run-id")
	}
	return out, nil
}

func validCommand(value string) bool {
	switch value {
	case "scan", "reconcile", "inspect", "publish-unattempted", "ack-terminal":
		return true
	default:
		return false
	}
}

func writeJSON(output io.Writer, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return errors.New("encode output failed")
	}
	encoded = append(encoded, '\n')
	written, err := output.Write(encoded)
	if err != nil || written != len(encoded) {
		return errors.New("write output failed")
	}
	return nil
}
