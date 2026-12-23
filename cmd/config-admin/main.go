// Command config-admin 是可信本机配置维护入口。
// 它只维护不可变配置版本和当前激活指针，不负责迁移数据库。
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
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/store"
)

const (
	configScope      = "global"
	configCreatedBy  = "config-admin"
	defaultListLimit = 20
	maxManifestBytes = 64 * 1024
)

const usage = `usage:
  config-admin create -manifest-file <path>
  config-admin get -version-id <id>
  config-admin list [-limit <n>]
  config-admin activate -version-id <id>
  config-admin rollback -version-id <id>
The target database must already be migrated.
`

type arguments struct {
	command      string
	manifestFile string
	versionID    string
	limit        int
}

type preparedManifest struct {
	canonical []byte
	digest    string
}

type configVersionOutput struct {
	VersionID    string          `json:"version_id"`
	Revision     int64           `json:"revision"`
	Scope        string          `json:"scope"`
	Manifest     json.RawMessage `json:"manifest,omitempty"`
	ManifestHash string          `json:"manifest_hash"`
	CreatedAt    string          `json:"created_at"`
	CreatedBy    string          `json:"created_by"`
}

type configVersionSummaryOutput struct {
	VersionID    string `json:"version_id"`
	Revision     int64  `json:"revision"`
	Scope        string `json:"scope"`
	ManifestHash string `json:"manifest_hash"`
	CreatedAt    string `json:"created_at"`
	CreatedBy    string `json:"created_by"`
}

type configActivationOutput struct {
	Scope        string `json:"scope"`
	VersionID    string `json:"version_id"`
	Revision     int64  `json:"revision"`
	ManifestHash string `json:"manifest_hash"`
	ActivatedAt  string `json:"activated_at"`
	ActivatedBy  string `json:"activated_by"`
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
		if _, writeErr := fmt.Fprintln(diagnostics, "config-admin:", err); writeErr != nil {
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
		return commandError("start configuration command", err)
	}

	var manifest preparedManifest
	if p.command == "create" {
		// 先读取并规范化输入文件，非法 Manifest 在连接数据库前直接失败。
		raw, err := readManifestFile(ctx, p.manifestFile)
		if err != nil {
			return err
		}
		_, manifest.canonical, manifest.digest, err = config.ParseConfigManifest(raw)
		if err != nil {
			return errors.New("invalid configuration manifest")
		}
	}
	// 先加载共享配置，确保数据库 DSN、超时和连接数沿用项目统一校验规则。
	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	// 整个维护命令共用一个数据库超时预算，避免打开连接后重新计时。
	ctx, cancel := context.WithTimeout(ctx, cfg.Database.Timeout)
	defer cancel()

	// 只打开已存在的数据库连接，不自动迁移，防止维护命令改变目标库结构。
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return commandError("open database", err)
	}
	defer st.Close()

	// 子命令分别连接到版本维护或激活路径；rollback 与 activate 共享同一 Store 事务语义。
	switch p.command {
	case "create":
		return createConfigVersion(ctx, st, manifest, output)
	case "get":
		return getConfigVersion(ctx, st, p.versionID, output)
	case "list":
		return listConfigVersions(ctx, st, p.limit, output)
	case "activate", "rollback":
		return activateConfigVersion(ctx, st, p.command, p.versionID, output)
	default:
		return errors.New("unknown subcommand; use -help")
	}
}

func createConfigVersion(ctx context.Context, st *store.Store, manifest preparedManifest, output io.Writer) error {
	version, err := st.CreateConfigVersion(ctx, store.ConfigVersionParams{
		Scope:        configScope,
		Manifest:     manifest.canonical,
		ManifestHash: manifest.digest,
		CreatedBy:    configCreatedBy,
	})
	if err != nil {
		return configVersionError("create configuration version", err)
	}
	// 数据库已经提交；输出失败不能被描述成回滚，重试仍会按摘要得到冲突结果。
	if err := writeJSON(output, configVersionOutputFromValue(version)); err != nil {
		return errors.New("configuration version committed but output failed; verify state before retrying")
	}
	return nil
}

func getConfigVersion(ctx context.Context, st *store.Store, versionID string, output io.Writer) error {
	version, err := st.GetConfigVersion(ctx, configScope, versionID)
	if err != nil {
		return configVersionError("get configuration version", err)
	}
	if err := writeJSON(output, configVersionOutputFromValue(version)); err != nil {
		return errors.New("configuration version read but output failed")
	}
	return nil
}

func listConfigVersions(ctx context.Context, st *store.Store, limit int, output io.Writer) error {
	versions, err := st.ListConfigVersions(ctx, configScope, limit)
	if err != nil {
		return configVersionError("list configuration versions", err)
	}
	result := make([]configVersionSummaryOutput, 0, len(versions))
	for _, version := range versions {
		result = append(result, configVersionSummaryOutputFromValue(version))
	}
	if err := writeJSON(output, result); err != nil {
		return errors.New("configuration version list read but output failed")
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
	p := arguments{command: args[0], limit: defaultListLimit}
	flags := flag.NewFlagSet("config-admin", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	addString := func(name string, target *string) {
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
	case "create":
		addString("manifest-file", &p.manifestFile)
	case "get":
		addString("version-id", &p.versionID)
	case "list":
		seenLimit := false
		flags.Func("limit", "返回条数", func(value string) error {
			if seenLimit {
				return errors.New("duplicate argument")
			}
			parsed, err := strconv.Atoi(value)
			if err != nil {
				return errors.New("invalid limit")
			}
			seenLimit = true
			p.limit = parsed
			return nil
		})
	case "activate", "rollback":
		addString("version-id", &p.versionID)
	default:
		return arguments{}, errors.New("unknown subcommand; use -help")
	}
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
	case "create":
		// 创建命令只接受本地文件，解析后将规范字节和摘要一起交给 Store。
		if strings.TrimSpace(p.manifestFile) == "" {
			return arguments{}, errors.New("manifest-file is required")
		}
	case "get":
		// 查询前在命令层拒绝不符合 cfg_ 格式的输入，避免无效请求访问数据库。
		if !validConfigVersionID(p.versionID) {
			return arguments{}, errors.New("a valid version-id is required")
		}
	case "list":
		// 列表限制页大小，避免维护命令发起无界查询。
		if p.limit < 1 || p.limit > 100 {
			return arguments{}, errors.New("limit must be between 1 and 100")
		}
	case "activate", "rollback":
		// 激活和回滚都只能指向已有的 cfg_ 版本，不能从命令行传入 Manifest 或作用域。
		if !validConfigVersionID(p.versionID) {
			return arguments{}, errors.New("a valid version-id is required")
		}
	}
	return p, nil
}

func activateConfigVersion(ctx context.Context, st *store.Store, command, versionID string, output io.Writer) error {
	// Store 在事务中锁定目标版本和当前指针，保证激活结果始终绑定完整的 revision/hash。
	activation, err := st.ActivateConfigVersion(ctx, store.ConfigActivationParams{
		Scope:     configScope,
		VersionID: versionID,
		CreatedBy: configCreatedBy,
	})
	if err != nil {
		return configActivationError(command+" configuration", err)
	}
	// 只输出激活元数据，不输出 Manifest、Prompt、密钥或其他运行时敏感内容。
	if err := writeJSON(output, configActivationOutputFromValue(activation)); err != nil {
		return errors.New("configuration activation committed but output failed; verify state before retrying")
	}
	return nil
}

func readManifestFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, commandError("read manifest", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read manifest file")
	}
	defer file.Close()

	// 多读一个字节来区分“恰好达到上限”和“超过上限”，不把超大文件交给 JSON 解析器。
	raw, err := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	if err != nil {
		return nil, errors.New("cannot read manifest file")
	}
	if len(raw) > maxManifestBytes {
		return nil, errors.New("manifest file is too large")
	}
	return raw, nil
}

func validConfigVersionID(value string) bool {
	if len(value) != len("cfg_")+32 || !strings.HasPrefix(value, "cfg_") {
		return false
	}
	for _, c := range value[len("cfg_"):] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func configVersionOutputFromValue(value store.ConfigVersion) configVersionOutput {
	return configVersionOutput{
		VersionID:    value.VersionID,
		Revision:     value.Revision,
		Scope:        value.Scope,
		Manifest:     json.RawMessage(value.Manifest),
		ManifestHash: value.ManifestHash,
		CreatedAt:    value.CreatedAt.UTC().Format(time.RFC3339Nano),
		CreatedBy:    value.CreatedBy,
	}
}

func configVersionSummaryOutputFromValue(value store.ConfigVersionSummary) configVersionSummaryOutput {
	return configVersionSummaryOutput{
		VersionID:    value.VersionID,
		Revision:     value.Revision,
		Scope:        value.Scope,
		ManifestHash: value.ManifestHash,
		CreatedAt:    value.CreatedAt.UTC().Format(time.RFC3339Nano),
		CreatedBy:    value.CreatedBy,
	}
}

func writeJSON(output io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return errors.New("encode command result failed")
	}
	return writeText(output, string(data)+"\n")
}

func writeText(output io.Writer, text string) error {
	written, err := io.WriteString(output, text)
	if err != nil {
		return errors.New("write output failed")
	}
	if written != len(text) {
		return io.ErrShortWrite
	}
	return nil
}

func configVersionError(op string, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return commandError(op, err)
	case errors.Is(err, store.ErrInvalidConfigVersion):
		return errors.New("invalid configuration version")
	case errors.Is(err, store.ErrConfigVersionConflict):
		return errors.New("configuration version already exists")
	case errors.Is(err, store.ErrConfigVersionNotFound):
		return errors.New("configuration version not found")
	default:
		return errors.New(op + " failed")
	}
}

func configActivationError(op string, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return commandError(op, err)
	case errors.Is(err, store.ErrInvalidConfigActivation):
		return errors.New("invalid configuration activation")
	case errors.Is(err, store.ErrConfigVersionNotFound):
		return errors.New("configuration version not found")
	default:
		return errors.New(op + " failed")
	}
}

func configActivationOutputFromValue(value store.ConfigActivation) configActivationOutput {
	return configActivationOutput{
		Scope:        value.Scope,
		VersionID:    value.VersionID,
		Revision:     value.Revision,
		ManifestHash: value.ManifestHash,
		ActivatedAt:  value.ActivatedAt.UTC().Format(time.RFC3339Nano),
		ActivatedBy:  value.ActivatedBy,
	}
}

func commandError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%s failed", op)
}
