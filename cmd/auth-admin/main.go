// Command auth-admin 提供可信本机操作者使用的账号与历史归属维护入口，不是 HTTP 授权接口。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode/utf8"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/store"
)

const usage = `usage:
  auth-admin bootstrap -username <name> -tenant-name <name>
  auth-admin create-user -username <name>
  auth-admin create-tenant -tenant-id <id> -tenant-name <name> -created-by <user-id>
  auth-admin set-membership -user-id <id> -tenant-id <id> -role <viewer|developer|maintainer|admin>
  auth-admin remove-membership -user-id <id> -tenant-id <id>
  auth-admin set-user-status -user-id <id> -status <enabled|disabled>
  auth-admin claim-local-conversations
Only bootstrap/create-user read AUTH_ADMIN_PASSWORD from the process environment.
The target database must already be migrated.
claim-local-conversations assigns unclaimed local conversations and runs to the initial Owner.
`

type arguments struct {
	command    string
	username   string
	tenantName string
	userID     string
	tenantID   string
	createdBy  string
	role       string
	status     string
}

// isUserCreationCommand 仅判断命令类型，不创建账号或产生其他副作用。
func (p arguments) isUserCreationCommand() bool {
	return p.command == "bootstrap" || p.command == "create-user"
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
		if _, writeErr := fmt.Fprintln(diagnostics, "auth-admin:", err); writeErr != nil {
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
		if err := writeText(output, usage); err != nil {
			return commandError("write help", err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return commandError("start account command", err)
	}
	// 仅建账号需要密码；团队、成员、状态和历史认领不得被残留的密码环境变量影响。
	var password string
	if p.isUserCreationCommand() {
		// 必须直接读取进程环境，不能从 .env 补齐，也不记录或修剪密码。
		var ok bool
		password, ok = os.LookupEnv("AUTH_ADMIN_PASSWORD")
		if !ok {
			return errors.New("AUTH_ADMIN_PASSWORD is required in the process environment")
		}
		if err := auth.ValidatePassword(password); err != nil {
			return commandError("validate password", err)
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Database.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return commandError("before identity operation", err)
	}
	var hash, userID string
	if p.isUserCreationCommand() {
		// 哈希在连接和事务之前计算；同步计算结束后检查取消，避免继续写库。
		hash, err = auth.HashPassword(password)
		if err != nil {
			return commandError("hash password", err)
		}
		if err := ctx.Err(); err != nil {
			return commandError("after password hashing", err)
		}
		var randomID [16]byte
		if _, err := io.ReadFull(rand.Reader, randomID[:]); err != nil {
			return commandError("generate user ID", err)
		}
		userID = hex.EncodeToString(randomID[:])
	}
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return commandError("open database", err)
	}
	defer st.Close()
	// 维护命令不自动迁移，也不创建测试账号；目标库必须先完成既有迁移。
	status := "created"
	var claimed store.ConversationClaimResult
	switch p.command {
	case "bootstrap":
		err = st.BootstrapOwner(ctx, store.BootstrapOwnerParams{
			UserID: userID, Username: p.username, PasswordHash: hash, TenantName: p.tenantName,
		})
	case "create-user":
		err = st.CreateUser(ctx, store.CreateUserParams{
			UserID: userID, Username: p.username, PasswordHash: hash,
		})
	case "create-tenant":
		err = st.CreateTenant(ctx, store.CreateTenantParams{
			TenantID: p.tenantID, Name: p.tenantName, CreatedBy: p.createdBy,
		})
	case "set-membership":
		status = "updated"
		err = st.SetMembership(ctx, p.userID, p.tenantID, store.MembershipRole(p.role))
	case "remove-membership":
		status = "removed"
		err = st.RemoveMembership(ctx, p.userID, p.tenantID)
	case "set-user-status":
		status = "updated"
		err = st.SetUserDisabled(ctx, p.userID, p.status == "disabled")
	case "claim-local-conversations":
		// Store 固定从 local 团队读取初始 Owner；命令不选择目标用户、不重试。
		status = "claimed"
		claimed, err = st.ClaimLocalConversations(ctx)
	}
	if err != nil {
		return commandError(p.command, err)
	}
	// 此时提交已经成功，不因迟到取消改称失败回滚；仅账号创建返回生成的 ID，
	// 其他维护不回显用户提供的标识、名称或角色。updated 也包含重复设置成功。
	result := struct {
		Status        string `json:"status"`
		UserID        string `json:"user_id,omitempty"`
		Conversations *int64 `json:"conversations,omitempty"`
		Runs          *int64 `json:"runs,omitempty"`
	}{Status: status, UserID: userID}
	if p.command == "claim-local-conversations" {
		// 用指针保留重复认领的零数量，其他命令保持原有响应字段，不输出归属 ID。
		result.Conversations, result.Runs = &claimed.Conversations, &claimed.Runs
	}
	data, err := json.Marshal(result)
	if err != nil {
		return commandError("operation committed but result encoding failed; verify state before retrying", err)
	}
	if err := writeText(output, string(data)+"\n"); err != nil {
		return commandError("operation committed but output failed; verify state before retrying", err)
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
	flags := flag.NewFlagSet("auth-admin", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	// 每个命令仅注册自己的参数；统一拒绝重复项，避免最后一个值悄悄覆盖前值。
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
	case "bootstrap":
		add("username", &p.username)
		add("tenant-name", &p.tenantName)
	case "create-user":
		add("username", &p.username)
	case "create-tenant":
		add("tenant-id", &p.tenantID)
		add("tenant-name", &p.tenantName)
		add("created-by", &p.createdBy)
	case "set-membership":
		add("user-id", &p.userID)
		add("tenant-id", &p.tenantID)
		add("role", &p.role)
	case "remove-membership":
		add("user-id", &p.userID)
		add("tenant-id", &p.tenantID)
	case "set-user-status":
		add("user-id", &p.userID)
		add("status", &p.status)
	case "claim-local-conversations":
		// 不注册目标参数，误传 user-id、tenant-id 或 created-by 会在连接前拒绝。
	default:
		return arguments{}, errors.New("unknown subcommand; use -help")
	}
	// 原始 flag 错误可能带出误传的密码；只输出固定文本。
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return arguments{}, flag.ErrHelp
		}
		return arguments{}, errors.New("invalid arguments; use -help")
	}
	if flags.NArg() != 0 {
		return arguments{}, errors.New("positional arguments are not allowed")
	}
	if p.isUserCreationCommand() {
		var err error
		p.username, err = auth.NormalizeUsername(p.username)
		if err != nil {
			return arguments{}, commandError("normalize username", err)
		}
	}
	if (p.command == "bootstrap" || p.command == "create-tenant") && !validIdentityText(p.tenantName) {
		return arguments{}, errors.New("a valid nonempty tenant-name is required")
	}
	switch p.command {
	case "create-tenant":
		if !validIdentityText(p.tenantID) || !validIdentityText(p.createdBy) {
			return arguments{}, errors.New("valid tenant-id and created-by are required")
		}
	case "set-membership", "remove-membership":
		if !validIdentityText(p.userID) || !validIdentityText(p.tenantID) {
			return arguments{}, errors.New("valid user-id and tenant-id are required")
		}
	case "set-user-status":
		if !validIdentityText(p.userID) {
			return arguments{}, errors.New("a valid user-id is required")
		}
		if p.status != "enabled" && p.status != "disabled" {
			return arguments{}, errors.New("status must be enabled or disabled")
		}
	}
	if p.command == "set-membership" {
		switch store.MembershipRole(p.role) {
		case store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
		default:
			return arguments{}, errors.New("role must be viewer, developer, maintainer or admin")
		}
	}
	return p, nil
}

func validIdentityText(value string) bool {
	// 只检查，不把带空格的 ID 修剪成另一个用户或团队；与 Store 的基本形状一致。
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func writeText(output io.Writer, text string) error {
	n, err := io.WriteString(output, text)
	if err != nil {
		return err
	}
	if n != len(text) {
		return io.ErrShortWrite
	}
	return nil
}

type cliError struct {
	op    string
	cause error
}

func (e *cliError) Error() string    { return e.op + ": " + errorCategory(e.cause) }
func (e *cliError) GoString() string { return e.Error() }
func (e *cliError) Unwrap() error    { return e.cause }

func commandError(op string, cause error) error { return &cliError{op: op, cause: cause} }

func errorCategory(err error) string {
	// 结果未知可以同时携带取消/超时，必须优先提示核对数据库，不能误导自动重试。
	for _, entry := range []struct {
		target  error
		message string
	}{
		{store.ErrIdentityCommitUnknown, "commit outcome unknown; verify database state before retrying"},
		{store.ErrConversationClaimCommitUnknown, "commit outcome unknown; verify database state before retrying"},
		{store.ErrConversationOwnershipConflict, "conversation ownership conflict"},
		{store.ErrConversationClaimIdempotencyConflict, "conversation claim idempotency conflict"},
		{store.ErrIdentityAlreadyInitialized, "identity already initialized"},
		{store.ErrIdentityNotInitialized, "identity is not initialized; bootstrap first"},
		{store.ErrIdentityConflict, "identity conflict"},
		{store.ErrUserNotFound, "user not found"},
		{store.ErrTenantNotFound, "tenant not found"},
		{store.ErrMembershipNotFound, "membership not found"},
		{store.ErrInvalidIdentityData, "invalid identity data"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timed out"},
		{auth.ErrInvalidUsername, "invalid username"},
		{auth.ErrInvalidPassword, "invalid password"},
		{auth.ErrPasswordRandom, "password salt generation failed"},
		{store.ErrInvalidInput, "invalid input"},
	} {
		if errors.Is(err, entry.target) {
			return entry.message
		}
	}
	// 配置、随机源、数据库和输出原始错误都不回显，仅通过固定操作名定位阶段。
	return "operation failed"
}
