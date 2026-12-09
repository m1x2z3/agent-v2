package main

// 真实 PostgreSQL + 真实命令进程 + HTTP Fake，不是 Ollama 联合验收。
// 未设置 DATABASE_TEST_URL 时跳过；所有表只在独立 schema 内创建。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

type cliDatabase struct {
	dsn   string
	probe *pgx.Conn
}

func testDatabase(t *testing.T) *cliDatabase {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if raw == "" {
		t.Skip("DATABASE_TEST_URL is not set; real database/CLI verification skipped")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Fragment != "" {
		t.Fatal("DATABASE_TEST_URL must be a local PostgreSQL URL")
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		t.Fatal("test database must use loopback")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		t.Fatal("invalid test database parameters")
	}
	for key, values := range q {
		if (key != "sslmode" && key != "connect_timeout") || len(values) != 1 {
			t.Fatal("test database only allows sslmode/connect_timeout parameters")
		}
	}
	// 不允许 PGSERVICE/PGOPTIONS 等改变隔离边界；测试用 URL 显式指定主机。
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") {
			t.Setenv(key, "")
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal("generate schema failed")
	}
	schema := "test_cli_" + hex.EncodeToString(random[:])
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal("connect to test database failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := probe.Close(ctx); err != nil {
			t.Error("close test connection failed")
		}
	})
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := probe.Exec(ctx, "create schema "+quoted); err != nil {
		t.Fatal("create isolated schema failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := probe.Exec(ctx, "drop schema "+quoted+" cascade"); err != nil {
			t.Error("drop isolated schema failed")
		}
	})
	// 不在 fixture 里迁移，必须由命令入口完成。
	return &cliDatabase{dsn: u.String(), probe: probe}
}

func (db *cliDatabase) snapshot(t *testing.T) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var result []string
	for _, table := range []string{
		"schema_migrations", "documents", "document_versions", "chunks",
		"conversations", "agent_runs", "messages", "tool_calls", "users", "tenants", "memberships",
	} {
		var value string
		if err := db.probe.QueryRow(ctx, "select coalesce(jsonb_agg(to_jsonb(t) order by to_jsonb(t)::text),'[]'::jsonb)::text from "+
			pgx.Identifier{table}.Sanitize()+" t").Scan(&value); err != nil {
			t.Fatal("read snapshot failed")
		}
		result = append(result, value)
	}
	return result
}

func (db *cliDatabase) assertNoDocuments(t *testing.T) {
	t.Helper()
	var count int
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.probe.QueryRow(ctx, `select count(*) from documents`).Scan(&count); err != nil || count != 0 {
		t.Fatal("preflight wrote business data")
	}
}

func successSummary(t *testing.T, output, status string) string {
	t.Helper()
	pattern := regexp.MustCompile(`^status=(created|updated|reactivated|unchanged) version_id=([0-9a-f]{64}) chunks=([1-9][0-9]*)\n$`)
	match := pattern.FindStringSubmatch(output)
	if len(match) != 4 || match[1] != status {
		t.Fatalf("unexpected success summary: %q", output)
	}
	return match[2]
}

// prepareCLIIdentity 迁移隔离 schema 并写入 CLI Token 对应的用户、团队和成员。
func prepareCLIIdentity(t *testing.T, db *cliDatabase, role string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, store.Config{DSN: db.dsn, Timeout: 10 * time.Second, MaxConns: 2})
	if err != nil {
		t.Fatal("open store for CLI fixtures failed")
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal("migrate CLI fixtures failed")
	}
	t.Setenv("AUTH_JWT_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32))))
	jwtConfig, err := config.LoadJWT()
	if err != nil {
		t.Fatal("load CLI jwt config failed")
	}
	manager, err := auth.NewTokenManager(jwtConfig)
	if err != nil {
		t.Fatal("build CLI token manager failed")
	}
	token, err := manager.Sign("cli-user", "local")
	if err != nil {
		t.Fatal("sign CLI token failed")
	}
	if _, err := db.probe.Exec(ctx, `insert into users(id,username,password_hash) values ('cli-user','cli-user','fixture-hash')`); err != nil {
		t.Fatal("insert CLI user failed")
	}
	if _, err := db.probe.Exec(ctx, `insert into tenants(id,name,created_by) values ('local','Local','cli-user')`); err != nil {
		t.Fatal("insert CLI tenant failed")
	}
	if _, err := db.probe.Exec(ctx, `insert into memberships(user_id,tenant_id,role) values ('cli-user','local',$1)`, role); err != nil {
		t.Fatal("insert CLI membership failed")
	}
	t.Setenv("AGENT_ACCESS_TOKEN", token)
}

func TestIntegrationCLILifecycle(t *testing.T) {
	db := testDatabase(t)
	f := newFake(t, "")
	isolateConfig(t, db.dsn, f.server.URL)
	prepareCLIIdentity(t, db, "maintainer")
	path := writeFixture(t, testSecret+".MD", "# "+testSecret+"\r\n正文\r\n")
	invoke := func(status string) string {
		t.Helper()
		var out, diag bytes.Buffer
		if code := execute(context.Background(), []string{"-id", testSecret, "-file", path}, &out, &diag); code != 0 || diag.Len() != 0 {
			t.Fatalf("CLI failed: code=%d diagnostic=%s", code, diag.String())
		}
		assertSafe(t, out.String(), path, db.dsn)
		return successSummary(t, out.String(), status)
	}
	first := invoke("created")
	if f.calls.Load() != 2 {
		t.Fatal("initial inference not executed")
	}
	var tenant, id, content, format string
	if err := db.probe.QueryRow(t.Context(), `select tenant_id,document_id,content,format from document_versions where id=$1`, first).
		Scan(&tenant, &id, &content, &format); err != nil {
		t.Fatal("read CLI version failed")
	}
	if tenant != "local" || id != testSecret || content != "# "+testSecret+"\r\n正文\r\n" || format != "markdown" {
		t.Fatal("tenant, ID, format or source bytes changed")
	}
	before := db.snapshot(t)
	if replay := invoke("unchanged"); replay != first || !reflect.DeepEqual(before, db.snapshot(t)) || f.calls.Load() != 2 {
		t.Fatal("replay performed model calls or writes")
	}
	if err := os.WriteFile(path, []byte("# changed\nnew source"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := invoke("updated")
	if first == second || f.calls.Load() != 4 {
		t.Fatal("update did not generate a new version")
	}
	if err := os.WriteFile(path, []byte("# "+testSecret+"\r\n正文\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if restored := invoke("reactivated"); restored != first || f.calls.Load() != 4 {
		t.Fatal("historical reuse regenerated embeddings")
	}
	// 输出失败发生在成功发布之后；必须失败退出，但不能假称数据库未变化。
	for _, writer := range []io.Writer{failingWriter{}, failingWriter{short: true}} {
		var diag bytes.Buffer
		if code := execute(context.Background(), []string{"-id", "output-failure", "-file", path}, writer, &diag); code != 1 ||
			!strings.Contains(diag.String(), "publication succeeded but summary output failed") {
			t.Fatal("summary failure lost committed-state warning")
		}
		assertSafe(t, diag.String(), path, db.dsn)
	}
	var persisted int
	if err := db.probe.QueryRow(t.Context(), `select count(*) from documents where tenant_id='local' and id='output-failure'`).Scan(&persisted); err != nil || persisted != 1 {
		t.Fatal("output failure test must prove publication actually succeeded")
	}
	for _, table := range []string{"conversations", "messages", "agent_runs", "tool_calls"} {
		var count int
		if err := db.probe.QueryRow(t.Context(), "select count(*) from "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil || count != 0 {
			t.Fatal("document CLI affected conversation data")
		}
	}
}

func TestIntegrationCLIPreflightAndFailures(t *testing.T) {
	db := testDatabase(t)
	normal := newFake(t, "")
	isolateConfig(t, db.dsn, normal.server.URL)
	prepareCLIIdentity(t, db, "maintainer")
	path := writeFixture(t, testSecret+".txt", testSecret)
	t.Run("invalid input", func(t *testing.T) {
		invalid := writeFixture(t, "invalid.txt", "\x00")
		if err := run(context.Background(), []string{"-id", "doc", "-file", invalid}, io.Discard); err == nil {
			t.Fatal("invalid input accepted")
		}
		db.assertNoDocuments(t)
	})
	t.Run("invalid configuration", func(t *testing.T) {
		t.Setenv("DOCUMENT_IMPORT_TIMEOUT", testSecret)
		var out bytes.Buffer
		err := run(context.Background(), []string{"-id", "doc", "-file", path}, &out)
		if err == nil || out.Len() != 0 || !strings.Contains(err.Error(), "load configuration") {
			t.Fatal("invalid config accepted")
		}
		db.assertNoDocuments(t)
		assertSafe(t, err.Error())
	})
	t.Run("connection failure", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "invalid-"+testSecret)
		err := run(context.Background(), []string{"-id", "doc", "-file", path}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "open database") {
			t.Fatal("invalid database accepted")
		}
		assertSafe(t, err.Error())
		db.assertNoDocuments(t)
	})
	if err := run(context.Background(), []string{"-id", "doc", "-file", path}, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := db.snapshot(t)
	t.Run("total budget includes database open", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			close(entered)
			<-release
		}()
		t.Cleanup(func() {
			close(release)
			_ = listener.Close()
		})
		t.Setenv("DATABASE_URL", "postgres://"+listener.Addr().String()+"/unused?sslmode=disable")
		t.Setenv("DOCUMENT_IMPORT_TIMEOUT", "200ms")
		t.Setenv("DATABASE_TIMEOUT", "5s")
		calls := normal.calls.Load()
		start := time.Now()
		var out, diag bytes.Buffer
		code := execute(context.Background(), []string{"-id", "doc", "-file", path}, &out, &diag)
		if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "open database: timed out") ||
			time.Since(start) > 2*time.Second || normal.calls.Load() != calls {
			t.Fatal("preparation did not honor the total budget")
		}
		select {
		case <-entered:
		default:
			t.Fatal("database open was not attempted")
		}
	})
	for _, mode := range []string{"digest", "later failure", "block"} {
		t.Run(mode, func(t *testing.T) {
			f := newFake(t, mode)
			t.Setenv("EMBEDDING_BASE_URL", f.server.URL)
			t.Setenv("DOCUMENT_IMPORT_TIMEOUT", "1s")
			source := strings.Repeat("# heading\n"+testSecret+"\n", 17)
			candidate := writeFixture(t, "candidate.md", source)
			var out, diag bytes.Buffer
			code := execute(context.Background(), []string{"-id", "doc", "-file", candidate}, &out, &diag)
			want := map[string]string{"digest": "EMBEDDING_MODEL_MISMATCH", "later failure": "EMBEDDING_RATE_LIMITED", "block": "timed out"}[mode]
			if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), want) {
				t.Fatalf("failure exit/category incorrect: code=%d diagnostic=%s", code, diag.String())
			}
			if !reflect.DeepEqual(before, db.snapshot(t)) {
				t.Fatal("failed CLI changed existing rows")
			}
			assertSafe(t, diag.String(), candidate, db.dsn)
		})
	}
	t.Run("incompatible model", func(t *testing.T) {
		t.Setenv("EMBEDDING_DIMENSIONS", "768")
		var out, diag bytes.Buffer
		if execute(context.Background(), []string{"-id", "doc", "-file", path}, &out, &diag) != 1 || out.Len() != 0 ||
			!strings.Contains(diag.String(), "incompatible import configuration") {
			t.Fatal("invalid model configuration accepted")
		}
		if !reflect.DeepEqual(before, db.snapshot(t)) {
			t.Fatal("incompatible model changed data")
		}
	})
}

func buildCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "docs-import")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const goBinary = "/Users/mengxiangzhi/sdk/go1.25.1/bin/go"
	cmd := exec.CommandContext(ctx, goBinary, "build", "-race", "-o", binary, ".")
	cmd.Env = append(os.Environ(), "GOROOT="+filepath.Dir(filepath.Dir(goBinary)))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build CLI failed: %v\n%s", err, output)
	}
	return binary
}

func processEnv(dsn, upstream string) []string {
	// 白名单环境和空工作目录：不继承本机 .env、密钥、PGSERVICE 或代理。
	return []string{
		"DATABASE_URL=" + dsn, "DATABASE_TIMEOUT=3s", "DATABASE_MAX_CONNS=2",
		"EMBEDDING_BASE_URL=" + upstream, "EMBEDDING_MODEL=bge-m3:latest",
		"EMBEDDING_MODEL_DIGEST=" + testDigest, "EMBEDDING_DIMENSIONS=1024", "EMBEDDING_TIMEOUT=30s",
		"DOCUMENT_IMPORT_TIMEOUT=40s", "LLM_BASE_URL=invalid-" + testSecret, "LLM_API_KEY=" + testSecret,
		"AUTH_JWT_SECRET=" + os.Getenv("AUTH_JWT_SECRET"), "AGENT_ACCESS_TOKEN=" + os.Getenv("AGENT_ACCESS_TOKEN"),
		"GORACE=halt_on_error=1",
	}
}

func TestIntegrationCLIProcessAndSignals(t *testing.T) {
	db := testDatabase(t)
	prepareCLIIdentity(t, db, "maintainer")
	binary := buildCLI(t)
	normal := newFake(t, "")
	path := writeFixture(t, testSecret+".markdown", "# "+testSecret+"\nbody")
	for _, status := range []string{"created", "unchanged"} {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.CommandContext(ctx, binary, "-id", testSecret, "-file", path)
		cmd.Dir = t.TempDir()
		cmd.Env = processEnv(db.dsn, normal.server.URL)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		cancel()
		if err != nil || diag.Len() != 0 {
			t.Fatalf("CLI child failed: %v", err)
		}
		successSummary(t, out.String(), status)
		assertSafe(t, out.String(), path)
	}
	if normal.embeds.Load() != 1 {
		t.Fatal("new process replay called model")
	}
	t.Run("closed stdout pipe", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal("create output pipe failed")
		}
		if err := reader.Close(); err != nil {
			t.Fatal("close pipe reader failed")
		}
		defer func() {
			if err := writer.Close(); err != nil {
				t.Error("close pipe writer failed")
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-id", "pipe-failure", "-file", path)
		cmd.Dir = t.TempDir()
		cmd.Env = processEnv(db.dsn, normal.server.URL)
		var diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = writer, &diag
		err = cmd.Run()
		var exited *exec.ExitError
		if !errors.As(err, &exited) || exited.ExitCode() != 1 ||
			!strings.Contains(diag.String(), "publication succeeded but summary output failed") {
			t.Fatal("broken pipe did not return a controlled publication warning")
		}
		assertSafe(t, diag.String(), path, db.dsn)
		var count int
		if err := db.probe.QueryRow(t.Context(), "select count(*) from documents where id='pipe-failure' and tenant_id='local'").
			Scan(&count); err != nil || count != 1 {
			t.Fatal("pipe failure test did not preserve successful publication")
		}
	})
	// 真正的子进程错误退出码，而非仅测试 run 的 error 返回。
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cmd := exec.CommandContext(ctx, binary, "-id", "bad/id", "-file", path)
	cmd.Dir = t.TempDir()
	cmd.Env = processEnv(db.dsn, normal.server.URL)
	output, err := cmd.CombinedOutput()
	cancel()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || bytes.Contains(output, []byte("status=")) {
		t.Fatal("invalid arguments did not exit 1 without summary")
	}
	assertSafe(t, string(output), path)
	before := db.snapshot(t)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(fmt.Sprint(sig), func(t *testing.T) {
			f := newFake(t, "block")
			childCtx, childCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer childCancel()
			cmd := exec.CommandContext(childCtx, binary, "-id", "signal-candidate", "-file", path)
			cmd.Dir = t.TempDir()
			cmd.Env = processEnv(db.dsn, f.server.URL)
			var out, diag bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &diag
			if err := cmd.Start(); err != nil {
				t.Fatal("start CLI child failed")
			}
			done := make(chan struct{})
			var waitErr error
			go func() { waitErr = cmd.Wait(); close(done) }()
			t.Cleanup(func() {
				childCancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("CLI child did not exit after cancellation")
				}
			})
			select {
			case <-f.entered:
			case <-done:
				t.Fatal("CLI exited before signal barrier")
			case <-childCtx.Done():
				t.Fatal("CLI never reached model barrier")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal("send cancellation signal failed")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("CLI did not cancel promptly")
			}
			var exited *exec.ExitError
			if !errors.As(waitErr, &exited) || exited.ExitCode() != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "canceled") {
				t.Fatalf("signal did not produce controlled failure: err=%v diagnostic=%s", waitErr, diag.String())
			}
			assertSafe(t, diag.String(), path)
			if !reflect.DeepEqual(before, db.snapshot(t)) {
				t.Fatal("canceled child persisted data")
			}
		})
	}
}
