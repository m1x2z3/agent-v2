package main

// 本文件使用真实 PostgreSQL、真实 CLI 子进程和确定性 HTTP Fake，不调用 Ollama。
// 未配置测试库时明确跳过；迁移和种子数据只由夹具在独立 schema 中准备。
import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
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
	schema := "test_search_cli_" + hex.EncodeToString(random[:])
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var count int
	if err := db.probe.QueryRow(ctx, `select count(*) from documents`).Scan(&count); err != nil || count != 0 {
		t.Fatal("search unexpectedly wrote documents")
	}
}

// prepareCLIIdentity 迁移 schema 并写入 CLI Token 对应的用户、团队和成员。
func prepareCLIIdentity(t *testing.T, db *cliDatabase) {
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
	if _, err := db.probe.Exec(ctx, `insert into users(id,username,password_hash) values ('cli-user','cli-user','fixture-hash') on conflict (id) do nothing`); err != nil {
		t.Fatal("insert CLI user failed")
	}
	if _, err := db.probe.Exec(ctx, `insert into tenants(id,name,created_by) values ('local','Local','cli-user') on conflict (id) do nothing`); err != nil {
		t.Fatal("insert CLI tenant failed")
	}
	if _, err := db.probe.Exec(ctx, `insert into memberships(user_id,tenant_id,role) values ('cli-user','local','developer') on conflict do nothing`); err != nil {
		t.Fatal("insert CLI membership failed")
	}
	t.Setenv("AGENT_ACCESS_TOKEN", token)
}

func (db *cliDatabase) prepare(t *testing.T, seed bool) []searchHit {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, store.Config{DSN: db.dsn, Timeout: 5 * time.Second, MaxConns: 2})
	if err != nil {
		t.Fatal("open fixture store failed")
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal("prepare fixture schema failed")
	}
	want := make([]searchHit, 0)
	if !seed {
		return want
	}
	// 使用真实发布契约持久化固定向量；这里不调用模型，避免将种子准备混作检索验证。
	for n := range 8 {
		tenant, id := "local", fmt.Sprintf("doc-%d", n)
		digest := testDigest
		if n == 6 {
			tenant, id = "other", "doc-0"
		}
		if n == 7 {
			digest = strings.Repeat("a", 64)
		}
		source := "# " + testSecret + "\r\n" + strings.Repeat("正文", 100) + "\n"
		chunks, err := document.Split(source, document.FormatMarkdown)
		if err != nil || len(chunks) != 1 {
			t.Fatal("fixture must contain one complete chunk")
		}
		c := chunks[0]
		hash := sha256.Sum256([]byte(source))
		key := store.DocumentVersionKey{
			FileHash: hex.EncodeToString(hash[:]), Format: document.FormatMarkdown,
			ChunkingStrategy: "cli-fixture", EmbeddingModel: "bge-m3:latest",
			EmbeddingDigest: digest, EmbeddingDimensions: 1024,
		}
		versionID, err := key.ID()
		if err != nil {
			t.Fatal("fixture version ID invalid")
		}
		vector := make([]float32, 1024)
		vector[0] = 1
		result, err := st.PublishDocumentVersion(ctx, store.PublishDocumentParams{
			TenantID: tenant, DocumentID: id, VersionID: versionID,
			Version: &store.NewDocumentVersion{Key: key, Content: source, Chunks: []store.DocumentChunk{{
				Sequence: c.Sequence, HeadingPath: c.HeadingPath,
				StartByte: c.StartByte, EndByte: c.EndByte, StartLine: c.StartLine, EndLine: c.EndLine,
				Content: c.Content, Embedding: vector,
			}}},
		})
		if err != nil || result.Status != store.DocumentCreated {
			t.Fatal("publish fixture failed")
		}
		if n < 6 {
			want = append(want, searchHit{
				DocumentID: id, VersionID: versionID, Sequence: c.Sequence, HeadingPath: c.HeadingPath,
				StartByte: c.StartByte, EndByte: c.EndByte, StartLine: c.StartLine, EndLine: c.EndLine,
				Content: c.Content, Distance: 0,
			})
		}
	}
	return want
}

func assertResults(t *testing.T, data []byte, want []searchHit) {
	t.Helper()
	var result struct {
		Hits []searchHit `json:"hits"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || result.Hits == nil || !reflect.DeepEqual(result.Hits, want) {
		t.Fatal("CLI JSON lost ordering, full content, source metadata or filtering")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		t.Fatal("stdout contains data beyond one JSON result")
	}
}

func TestIntegrationCLIFailures(t *testing.T) {
	db := testDatabase(t)
	normal := newFake(t, "")
	isolateConfig(t, db.dsn, normal.server.URL)
	prepareCLIIdentity(t, db)
	args := []string{"-query", testSecret}
	for _, tc := range []struct{ name, key, value, want string }{
		{"invalid config", "DOCUMENT_SEARCH_TIMEOUT", testSecret, "load configuration"},
		{"connection failure", "DATABASE_URL", "invalid-" + testSecret, "open database"},
		{"incompatible model", "EMBEDDING_DIMENSIONS", "768", "incompatible search configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			calls := normal.calls.Load()
			var out, diag bytes.Buffer
			if execute(context.Background(), args, &out, &diag) != 1 || out.Len() != 0 ||
				!strings.Contains(diag.String(), tc.want) || normal.calls.Load() != calls {
				t.Fatal("configuration/connection failure did not stop before model request")
			}
			assertSafe(t, diag.String())
			db.assertNoDocuments(t)
		})
	}
	db.prepare(t, true)
	before := db.snapshot(t)
	for _, tc := range []struct{ mode, want string }{
		{"digest", "EMBEDDING_MODEL_MISMATCH"}, {"rate", "EMBEDDING_RATE_LIMITED"}, {"block", "timed out"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newFake(t, tc.mode)
			t.Setenv("EMBEDDING_BASE_URL", f.server.URL)
			t.Setenv("DOCUMENT_SEARCH_TIMEOUT", "300ms")
			var out, diag bytes.Buffer
			if execute(context.Background(), args, &out, &diag) != 1 || out.Len() != 0 ||
				!strings.Contains(diag.String(), tc.want) {
				t.Fatalf("model failure exit/category incorrect: %s", diag.String())
			}
			wantCalls := int32(2)
			if tc.mode == "digest" {
				wantCalls = 1
			}
			if f.calls.Load() != wantCalls {
				t.Fatal("CLI retried or continued after model mismatch")
			}
			assertSafe(t, diag.String())
			if !reflect.DeepEqual(before, db.snapshot(t)) {
				t.Fatal("failed search changed database")
			}
		})
	}
	for _, short := range []bool{false, true} {
		var diag bytes.Buffer
		w := &failingWriter{short: short}
		calls := normal.embeds.Load()
		if execute(context.Background(), args, w, &diag) != 1 || w.calls != 1 ||
			!strings.Contains(diag.String(), "write search results") || normal.embeds.Load() != calls+1 {
			t.Fatal("output failure ignored or search retried")
		}
		assertSafe(t, diag.String())
	}
	if !reflect.DeepEqual(before, db.snapshot(t)) {
		t.Fatal("output failure changed database")
	}
}

func buildCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "docs-search")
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
	// 空工作目录与白名单环境防止子进程继承真实密钥、.env、代理或 PG 配置。
	return []string{
		"DATABASE_URL=" + dsn, "DATABASE_TIMEOUT=3s", "DATABASE_MAX_CONNS=2",
		"EMBEDDING_BASE_URL=" + upstream, "EMBEDDING_MODEL=bge-m3:latest",
		"EMBEDDING_MODEL_DIGEST=" + testDigest, "EMBEDDING_DIMENSIONS=1024", "EMBEDDING_TIMEOUT=30s",
		"DOCUMENT_SEARCH_TIMEOUT=40s", "LLM_BASE_URL=invalid-" + testSecret, "LLM_API_KEY=" + testSecret,
		"AUTH_JWT_SECRET=" + os.Getenv("AUTH_JWT_SECRET"), "AGENT_ACCESS_TOKEN=" + os.Getenv("AGENT_ACCESS_TOKEN"),
		"GORACE=halt_on_error=1",
	}
}

func TestIntegrationCLIProcess(t *testing.T) {
	db := testDatabase(t)
	prepareCLIIdentity(t, db)
	binary := buildCLI(t)
	normal := newFake(t, "")
	invoke := func(args []string, wantCode int, diagnostic string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir, cmd.Env = t.TempDir(), processEnv(db.dsn, normal.server.URL)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		if wantCode == 0 {
			if err != nil || diag.Len() != 0 {
				t.Fatalf("CLI child failed: %v", err)
			}
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != wantCode || out.Len() != 0 ||
				!strings.Contains(diag.String(), diagnostic) {
				t.Fatal("CLI child exit/output/category incorrect")
			}
		}
		assertSafe(t, diag.String())
		return out.Bytes()
	}
	if string(invoke([]string{"-h"}, 0, "")) != usage || normal.calls.Load() != 0 {
		t.Fatal("child help returned wrong output or called model")
	}
	invoke([]string{"-query", testSecret, "-tenant", testSecret}, 1, "invalid arguments")
	if normal.calls.Load() != 0 {
		t.Fatal("invalid child arguments called model")
	}
	db.assertNoDocuments(t)
	empty := db.prepare(t, false)
	beforeEmpty := db.snapshot(t)
	assertResults(t, invoke([]string{"-query", testSecret}, 0, ""), empty)
	if !reflect.DeepEqual(beforeEmpty, db.snapshot(t)) {
		t.Fatal("empty search changed database")
	}
	want := db.prepare(t, true)
	before := db.snapshot(t)
	// 每次都启动新进程，种子发布连接已关闭；不能依赖进程内缓存。
	for _, tc := range []struct {
		args  []string
		count int
	}{
		{[]string{"-query", " \t" + testSecret + "\u3000"}, 5},
		{[]string{"-query", testSecret, "-limit", "1"}, 1},
		{[]string{"-query", testSecret, "-limit", "20"}, 6},
	} {
		calls := normal.embeds.Load()
		assertResults(t, invoke(tc.args, 0, ""), want[:tc.count])
		if normal.embeds.Load() != calls+1 || !reflect.DeepEqual(before, db.snapshot(t)) {
			t.Fatal("search skipped embedding, retried or wrote database")
		}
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
		cmd := exec.CommandContext(ctx, binary, "-query", testSecret)
		cmd.Dir, cmd.Env = t.TempDir(), processEnv(db.dsn, normal.server.URL)
		var diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = writer, &diag
		err = cmd.Run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(diag.String(), "write search results") {
			t.Fatal("broken pipe was not a controlled failure")
		}
		assertSafe(t, diag.String())
	})
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(fmt.Sprint(sig), func(t *testing.T) {
			f := newFake(t, "block")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, "-query", testSecret)
			cmd.Dir, cmd.Env = t.TempDir(), processEnv(db.dsn, f.server.URL)
			var out, diag bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &diag
			if err := cmd.Start(); err != nil {
				t.Fatal("start child failed")
			}
			done := make(chan struct{})
			var waitErr error
			go func() { waitErr = cmd.Wait(); close(done) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("CLI child did not exit after cancellation")
				}
			})
			select {
			case <-f.entered:
			case <-done:
				t.Fatal("child exited before model barrier")
			case <-ctx.Done():
				t.Fatal("child never reached model barrier")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal("send signal failed")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("child did not cancel promptly")
			}
			var exit *exec.ExitError
			if !errors.As(waitErr, &exit) || exit.ExitCode() != 1 || out.Len() != 0 ||
				!strings.Contains(diag.String(), "canceled") || f.embeds.Load() != 1 {
				t.Fatal("signal did not stop search with a controlled failure")
			}
			assertSafe(t, diag.String())
		})
	}
	if !reflect.DeepEqual(before, db.snapshot(t)) {
		t.Fatal("child failure or cancellation changed database")
	}
}
