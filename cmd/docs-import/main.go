// Command docs-import 使用进程环境中的 AGENT_ACCESS_TOKEN 校验身份，
// 把一个本地普通文件导入该身份所属团队；Token 不从参数或 .env 补齐。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

const usage = "usage: docs-import -id <document-id> -file <path.md|path.markdown|path.txt>\n"

func main() {
	// 让管道关闭作为输出错误返回，而不是被 SIGPIPE 直接终止并丢失提交状态说明。
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	if err := run(ctx, args, output); err != nil {
		// stderr 不可写时同样返回失败；不尝试向 stdout 混入诊断。
		if _, writeErr := fmt.Fprintln(diagnostics, "docs-import:", err); writeErr != nil {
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
	id, path, err := parseArguments(args)
	if errors.Is(err, flag.ErrHelp) {
		if err := writeText(output, usage); err != nil {
			return commandError("write help", err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// Token 只来自进程环境；未授权命令在读取文件、配置与数据库之前失败。
	token := strings.TrimSpace(os.Getenv("AGENT_ACCESS_TOKEN"))
	if token == "" {
		return errors.New("AGENT_ACCESS_TOKEN is required")
	}
	source, format, err := readFile(ctx, path)
	if err != nil {
		return err
	}
	// 先完成文件输入检查，再加载配置与联网；失败参数不能触发 Embedding 或发布。
	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return commandError("load jwt configuration", err)
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.DocumentImportTimeout)
	defer cancel()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return commandError("open database", err)
	}
	defer st.Close()
	// 导入命令不再自动迁移；数据库结构由服务启动或既有流程准备。
	tokenManager, err := auth.NewTokenManager(jwtConfig)
	if err != nil {
		return commandError("configure token verifier", err)
	}
	identityService, err := auth.NewIdentityService(st, tokenManager)
	if err != nil {
		return commandError("configure identity service", err)
	}
	identity, err := identityService.Authenticate(ctx, token)
	if err != nil {
		return commandError("authenticate", err)
	}
	ctx, err = auth.WithIdentity(ctx, identity)
	if err != nil {
		return commandError("attach identity", err)
	}
	if _, err := auth.Authorize(ctx, auth.OperationImportDocuments); err != nil {
		return commandError("authorize import", err)
	}
	importer, err := document.NewImporter(st, cfg.Embedding, cfg.DocumentImportTimeout)
	if err != nil {
		return commandError("configure importer", err)
	}
	result, err := importer.Import(ctx, identity.Membership.TenantID, id, source, format)
	if err != nil {
		return commandError("import document", err)
	}
	// 发布已返回成功，之后的输出失败不能描述成回滚，也不再次检查迟到的取消。
	summary := fmt.Sprintf("status=%s version_id=%s chunks=%d\n", result.Status, result.VersionID, result.ChunkCount)
	if err := writeText(output, summary); err != nil {
		return commandError("publication succeeded but summary output failed; verify state before retrying", err)
	}
	return nil
}

func parseArguments(args []string) (id, path string, err error) {
	flags := flag.NewFlagSet("docs-import", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	// 不回显 flag 的原始错误，因为其中可能包含路径、未知参数或误传的密钥。
	seenID, seenFile := false, false
	flags.Func("id", "稳定文档 ID", func(value string) error {
		if seenID {
			return errors.New("duplicate id")
		}
		seenID, id = true, value
		return nil
	})
	flags.Func("file", "普通文件路径", func(value string) error {
		if seenFile {
			return errors.New("duplicate file")
		}
		seenFile, path = true, value
		return nil
	})
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", "", flag.ErrHelp
		}
		return "", "", errors.New("invalid arguments; use -id and -file")
	}
	if flags.NArg() != 0 || path == "" || !validDocumentID(id) {
		return "", "", errors.New("a 1-128 byte ASCII document ID and one file are required; ID allows letters, digits, dot, underscore and hyphen")
	}
	return id, path, nil
}

func validDocumentID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range []byte(id) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func readFile(ctx context.Context, path string) (source, format string, retErr error) {
	if err := ctx.Err(); err != nil {
		return "", "", commandError("read file", err)
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown":
		format = document.FormatMarkdown
	case ".txt":
		format = document.FormatText
	default:
		return "", "", document.ErrUnsupportedFormat
	}
	// O_NONBLOCK 避免打开 FIFO 时等待写端；对普通文件无影响。
	// 以打开后的描述符判断类型，不依赖可能在 open 前被替换的路径 stat。
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", "", commandError("open file", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			source, format = "", ""
			retErr = errors.Join(retErr, commandError("close file", err))
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return "", "", commandError("inspect file", err)
	}
	if !info.Mode().IsRegular() {
		return "", "", errors.New("input must be a regular file")
	}
	source, err = readSource(file)
	if err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", commandError("read file", err)
	}
	return source, format, nil
}

func readSource(reader io.Reader) (string, error) {
	// 不相信 stat 大小：读取时文件可能增长，多读一字节区分上限与超限。
	data, err := io.ReadAll(io.LimitReader(reader, document.MaxSourceBytes+1))
	if err != nil {
		return "", commandError("read file", err)
	}
	if len(data) > document.MaxSourceBytes {
		return "", document.ErrSourceTooLarge
	}
	source := string(data)
	if !utf8.ValidString(source) || strings.IndexByte(source, 0) >= 0 || strings.TrimSpace(source) == "" {
		return "", document.ErrInvalidSource
	}
	return source, nil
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

// 保留原始原因用于 errors.Is/As，但输出只允许固定诊断，不能格式化路径或上游正文。
type cliError struct {
	op    string
	cause error
}

func (e *cliError) Error() string {
	return e.op + ": " + errorCategory(e.cause)
}
func (e *cliError) GoString() string { return e.Error() }
func (e *cliError) Unwrap() error    { return e.cause }

func commandError(op string, cause error) error {
	return &cliError{op: op, cause: cause}
}

func errorCategory(err error) string {
	// 提交未知可以同时带有 deadline/cancel，必须优先保留未知结果语义。
	for _, entry := range []struct {
		target  error
		message string
	}{
		{store.ErrDocumentCommitUnknown, "commit outcome unknown; verify database state before retrying"},
		{store.ErrDocumentConflict, "document revision conflict"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timed out"},
		{document.ErrCodeBlockTooLarge, "code block exceeds chunk limit"},
		{document.ErrTooManyChunks, "chunk count exceeds limit"},
		{document.ErrInvalidSource, "invalid source"},
		{document.ErrSourceTooLarge, "source exceeds size limit"},
		{document.ErrUnsupportedFormat, "unsupported format"},
		{document.ErrSourcePosition, "invalid source position"},
		{document.ErrImportConfig, "incompatible import configuration"},
		{document.ErrEmbeddingBatch, "invalid embedding batch"},
		{store.ErrDocumentRevisionLimit, "document revision limit reached"},
		{store.ErrDocumentVersionMissing, "document version data missing"},
		{store.ErrInvalidInput, "invalid input"},
	} {
		if errors.Is(err, entry.target) {
			return entry.message
		}
	}
	var modelErr *embedding.Error
	if errors.As(err, &modelErr) {
		switch modelErr.Code {
		case embedding.CodeInvalidRequest, embedding.CodeCanceled, embedding.CodeTimeout,
			embedding.CodeTransport, embedding.CodeAuth, embedding.CodeRateLimited,
			embedding.CodeUpstream, embedding.CodeInvalidResponse, embedding.CodeModelMismatch:
			return string(modelErr.Code)
		}
	}
	// 文件系统、配置、数据库和输出错误仍有不同 op；不回显未知来源的错误正文。
	return "operation failed"
}
