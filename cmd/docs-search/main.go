// Command docs-search 使用进程环境中的 AGENT_ACCESS_TOKEN 校验身份，
// 只读检索该身份所属团队的当前文档片段；Token 不从参数或 .env 补齐。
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

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5/pgconn"
)

const usage = "usage: docs-search -query <question> [-limit <1-20>]\n"

func main() {
	// 断管应由输出错误处理，不能让 SIGPIPE 绕过统一退出码和脱敏诊断。
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	if err := run(ctx, args, output); err != nil {
		// stderr 失败也只返回失败，不将诊断混入业务 JSON。
		// 根 Context 可能已取消，诊断仍有独立的一秒预算；stderr 满管道也不能卡住退出。
		diagnosticCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if writeErr := writeOnce(diagnosticCtx, diagnostics, []byte(fmt.Sprintln("docs-search:", err))); writeErr != nil {
			return 1
		}
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, output io.Writer) error {
	if ctx == nil {
		return document.ErrSearchContext
	}
	query, limit, err := parseArguments(args)
	if errors.Is(err, flag.ErrHelp) {
		if err := writeOnce(ctx, output, []byte(usage)); err != nil {
			return commandError("write help", err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return commandError("start search", err)
	}
	// Token 只来自进程环境；未授权命令在配置、数据库或 Embedding 之前失败。
	token := strings.TrimSpace(os.Getenv("AGENT_ACCESS_TOKEN"))
	if token == "" {
		return errors.New("AGENT_ACCESS_TOKEN is required")
	}
	// 帮助和非法输入均在配置加载前结束，避免无效请求触发数据库或模型连接。
	cfg, err := config.Load()
	if err != nil {
		return commandError("load configuration", err)
	}
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		return commandError("load jwt configuration", err)
	}
	// 总预算从打开数据库前开始；检索器只能使用父 Context 剩余的时间。
	ctx, cancel := context.WithTimeout(ctx, cfg.DocumentSearchTimeout)
	defer cancel()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return commandError("open database", err)
	}
	defer st.Close()
	// 搜索不能迁移或补建文档表；数据库准备由既有迁移/导入流程负责。
	// 验签并查询当前身份；团队只能来自可信身份，不使用硬编码 local。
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
	if _, err := auth.Authorize(ctx, auth.OperationSearchDocuments); err != nil {
		return commandError("authorize search", err)
	}
	searcher, err := document.NewSearcher(st, cfg.Embedding, cfg.DocumentSearchTimeout)
	if err != nil {
		return commandError("configure searcher", err)
	}
	hits, err := searcher.Search(ctx, identity.Membership.TenantID, query, limit)
	if err != nil {
		return commandError("search documents", err)
	}
	return writeResults(ctx, output, hits)
}

func parseArguments(args []string) (query string, limit int, err error) {
	flags := flag.NewFlagSet("docs-search", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	limit = 5
	seenQuery, seenLimit := false, false
	flags.Func("query", "检索问题", func(value string) error {
		if seenQuery {
			return errors.New("duplicate query")
		}
		seenQuery, query = true, value
		return nil
	})
	flags.Func("limit", "返回片段数量，默认 5", func(value string) error {
		if seenLimit {
			return errors.New("duplicate limit")
		}
		seenLimit = true
		var err error
		limit, err = strconv.Atoi(value)
		return err
	})
	// flag 错误可能携带问题或误传的密钥，不能直接输出其正文。
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", 0, flag.ErrHelp
		}
		return "", 0, errors.New("invalid arguments; use -query and optional -limit")
	}
	if flags.NArg() != 0 {
		return "", 0, errors.New("positional arguments are not allowed")
	}
	query, err = document.NormalizeSearchQuery(query)
	if err != nil {
		return "", 0, err
	}
	if err := document.ValidateSearchLimit(limit); err != nil {
		return "", 0, err
	}
	return query, limit, nil
}

// CLI 的输出命名只在入口映射，不让持久化类型承担展示契约。
type searchHit struct {
	DocumentID  string   `json:"document_id"`
	VersionID   string   `json:"version_id"`
	Sequence    int      `json:"sequence"`
	HeadingPath []string `json:"heading_path"`
	StartByte   int      `json:"start_byte"`
	EndByte     int      `json:"end_byte"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
	Content     string   `json:"content"`
	Distance    float64  `json:"distance"`
}

func writeResults(ctx context.Context, output io.Writer, hits []store.DocumentSearchHit) error {
	result := struct {
		Hits []searchHit `json:"hits"`
	}{Hits: make([]searchHit, 0, len(hits))}
	for _, hit := range hits {
		path := hit.HeadingPath
		if path == nil {
			path = []string{}
		}
		result.Hits = append(result.Hits, searchHit{
			DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
			HeadingPath: path, StartByte: hit.StartByte, EndByte: hit.EndByte,
			StartLine: hit.StartLine, EndLine: hit.EndLine, Content: hit.Content, Distance: hit.Distance,
		})
	}
	// 先完整编码再输出：编码失败时 stdout 必须为空，不暴露半个成功结果。
	data, err := json.Marshal(result)
	if err != nil {
		return commandError("encode search results", err)
	}
	if err := writeOnce(ctx, output, append(data, '\n')); err != nil {
		return commandError("write search results", err)
	}
	return nil
}

func writeOnce(ctx context.Context, output io.Writer, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if file, ok := output.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeNamedPipe != 0 {
			return writePipe(ctx, file, data)
		}
	}
	n, err := output.Write(data)
	return writeOutcome(ctx, n, len(data), err)
}

func writeOutcome(ctx context.Context, n, size int, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(ctxErr, err)
	}
	// 写失败或短写只报告一次，不重试；已写入管道的字节无法撤回。
	if err != nil {
		return err
	}
	if n != size {
		return io.ErrShortWrite
	}
	return nil
}

func writePipe(ctx context.Context, source *os.File, data []byte) (retErr error) {
	raw, err := source.SyscallConn()
	if err != nil {
		return err
	}
	fd, flags := -1, uintptr(0)
	var setupErr error
	// 不调用 source.Fd()：它可能将原本可轮询的文件切回阻塞模式。
	// dup 只转移临时描述符的所有权，不能关闭调用方的 stdout/stderr。
	if err := raw.Control(func(sourceFD uintptr) {
		var errno syscall.Errno
		flags, _, errno = syscall.Syscall(syscall.SYS_FCNTL, sourceFD, syscall.F_GETFL, 0)
		if errno != 0 {
			setupErr = errno
			return
		}
		fd, setupErr = syscall.Dup(int(sourceFD))
	}); err != nil {
		return err
	}
	if setupErr != nil {
		return setupErr
	}
	syscall.CloseOnExec(fd)
	// 继承的 stdout 通常是阻塞描述符。先置非阻塞再 NewFile，使管道进入 Go poller，
	// 否则单纯关闭 Context 或设置 deadline 不能打断底层阻塞 Write。
	if err := syscall.SetNonblock(fd, true); err != nil {
		return errors.Join(err, syscall.Close(fd))
	}
	pipe := os.NewFile(uintptr(fd), "docs-search-output")
	defer func() {
		// dup 共享文件状态标志：先停止所有回调/写入，再恢复原模式，最后关闭临时句柄。
		retErr = errors.Join(retErr, syscall.SetNonblock(fd, flags&syscall.O_NONBLOCK != 0), pipe.Close())
	}()
	if err := pipe.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		done <- pipe.SetWriteDeadline(time.Now())
	})
	n, err := pipe.Write(data)
	// stop 不等待正在运行的回调；显式会合后才能复原描述符并返回，避免竞态和残留协程。
	if !stop() {
		err = errors.Join(err, <-done)
	}
	return writeOutcome(ctx, n, len(data), err)
}

// 保留 Is/As 所需原因，但不格式化问题、数据库配置或供应商响应。
type cliError struct {
	op    string
	cause error
}

func (e *cliError) Error() string    { return e.op + ": " + errorCategory(e.cause) }
func (e *cliError) GoString() string { return e.Error() }
func (e *cliError) Unwrap() error    { return e.cause }

func commandError(op string, cause error) error { return &cliError{op: op, cause: cause} }

func errorCategory(err error) string {
	for _, entry := range []struct {
		target  error
		message string
	}{
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timed out"},
		{document.ErrSearchConfig, "incompatible search configuration"},
		{document.ErrSearchContext, "context is required"},
		{document.ErrInvalidSearchQuery, "invalid query"},
		{document.ErrInvalidSearchLimit, "invalid limit"},
		{document.ErrInvalidSearchTenant, "invalid tenant"},
		{document.ErrEmbeddingBatch, "invalid embedding batch"},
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
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "42P01" {
			return "database schema is not ready; run the existing migration/import flow first"
		}
		return "database operation failed"
	}
	// 未知原因不回显正文，仍通过固定 op 区分配置、连接、编码和输出故障。
	return "operation failed"
}
