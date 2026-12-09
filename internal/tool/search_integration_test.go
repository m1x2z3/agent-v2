package tool

// 本文件只用真实本机 PostgreSQL 和确定性 HTTP Fake，不调用真实 Ollama。
import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"agent-v2/internal/document"
	"agent-v2/internal/store"
)

// toolSearchDatabase 沿用现有集成测试的独立 schema 方式，不触碰开发库或 public 业务表。
func toolSearchDatabase(t *testing.T) (*store.Store, *pgx.Conn) {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if raw == "" {
		t.Skip("DATABASE_TEST_URL is not set; real tool search database verification not run")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("test database must be a local PostgreSQL URL")
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	local := func(host string) bool {
		ip := net.ParseIP(host)
		return host == "localhost" || (ip != nil && ip.IsLoopback())
	}
	if !local(u.Hostname()) || !local(cfg.Host) {
		t.Fatal("test database must be loopback")
	}
	for _, fallback := range cfg.Fallbacks {
		if !local(fallback.Host) {
			t.Fatal("test database fallback must be loopback")
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal("create test schema name failed")
	}
	schema := "test_tool_search_" + hex.EncodeToString(random[:])
	cfg.RuntimeParams["search_path"] = schema
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect test database failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := probe.Close(ctx); err != nil {
			t.Error("close database probe failed")
		}
	})
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := probe.Exec(ctx, "create schema "+quoted); err != nil {
		t.Fatal("create isolated schema failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := probe.Exec(ctx, "drop schema "+quoted+" cascade"); err != nil {
			t.Error("drop isolated schema failed")
		}
	})
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	st, err := store.Open(ctx, store.Config{DSN: u.String(), Timeout: 5 * time.Second, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return st, probe
}

func toolSearchSnapshot(t *testing.T, probe *pgx.Conn) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var snapshot []string
	for _, table := range []string{"documents", "document_versions", "chunks", "schema_migrations"} {
		var rows string
		if err := probe.QueryRow(ctx, `select coalesce(jsonb_agg(to_jsonb(t) order by to_jsonb(t)::text),'[]'::jsonb)::text from `+
			pgx.Identifier{table}.Sanitize()+` t`).Scan(&rows); err != nil {
			t.Fatal("read tool search snapshot failed")
		}
		snapshot = append(snapshot, rows)
	}
	return snapshot
}

func TestIntegrationSearchTool(t *testing.T) {
	st, probe := toolSearchDatabase(t)
	f := newSearchFake(t, nil)
	executor := searchTestExecutor(t, st, f, time.Minute)
	raw := json.RawMessage(`{"query":" \tprivate-query\u3000 "}`)
	result, err := executor.Invoke(authedContext(), NameSearchProjectDocs, raw)
	if err != nil || string(result.Output) != `{"documents":[],"truncated":false}` {
		t.Fatal("empty database must return an empty array without fallback")
	}
	importer, err := document.NewImporter(st, f.config(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var expected []DocumentHit
	var localVersions []store.DocumentVersionRef
	for _, tenant := range []string{"local", "other"} {
		for _, id := range []string{"a", "b", "c", "d"} {
			source := "# private-title\nprivate-content-" + id
			published, err := importer.Import(t.Context(), tenant, id, source, document.FormatMarkdown)
			if err != nil {
				t.Fatal(err)
			}
			chunks, err := document.Split(source, document.FormatMarkdown)
			if err != nil || len(chunks) != 1 {
				t.Fatal("fixture should yield exactly one chunk")
			}
			if tenant == "local" && id != "d" {
				localVersions = append(localVersions, store.DocumentVersionRef{DocumentID: id, VersionID: published.VersionID})
				c := chunks[0]
				expected = append(expected, DocumentHit{
					DocumentID: id, VersionID: published.VersionID, Sequence: c.Sequence,
					HeadingPath: c.HeadingPath, StartByte: c.StartByte, EndByte: c.EndByte,
					StartLine: c.StartLine, EndLine: c.EndLine, Content: c.Content, Distance: 0,
				})
			}
		}
	}
	// 模型外发只批准刚发布的 local 版本。
	entries := make([]string, 0, len(localVersions))
	for _, ref := range localVersions {
		entries = append(entries, fmt.Sprintf(`{"tenant_id":"local","document_id":%q,"version_id":%q}`, ref.DocumentID, ref.VersionID))
	}
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST", "["+strings.Join(entries, ",")+"]")
	executor = searchTestExecutor(t, st, f, time.Minute)

	before := toolSearchSnapshot(t, probe)
	tags, embeds := f.tags.Load(), f.embeds.Load()
	result, err = executor.Invoke(authedContext(), NameSearchProjectDocs, raw)
	var out SearchOutput
	if err != nil || json.Unmarshal(result.Output, &out) != nil || out.Truncated ||
		!reflect.DeepEqual(out.Documents, expected) || result.ToolName != NameSearchProjectDocs {
		t.Fatal("tool did not preserve top-3 ordering, tenant boundary or full provenance")
	}
	// 数据库仍有第四条候选，但没有因字节预算移除命中，所以 truncated 必须为 false。
	if f.tags.Load() != tags+1 || f.embeds.Load() != embeds+1 {
		t.Fatal("tool retried or skipped embedding identity check")
	}
	f.mu.Lock()
	inputOK := reflect.DeepEqual(f.inputs[len(f.inputs)-1], []string{"private-query"})
	f.mu.Unlock()
	if !inputOK {
		t.Fatal("tool altered the normalized single query")
	}
	// 复用同一执行器并修改上次返回值，验证结果没有被跨调用共享。
	result.Output[0] = 'x'
	done := make(chan error, 8)
	for range 8 {
		go func() {
			res, err := executor.Invoke(t.Context(), NameSearchProjectDocs, raw)
			var got SearchOutput
			if err == nil && (json.Unmarshal(res.Output, &got) != nil || !reflect.DeepEqual(got.Documents, expected)) {
				err = errors.New("concurrent tool result changed")
			}
			done <- err
		}()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if !reflect.DeepEqual(before, toolSearchSnapshot(t, probe)) {
		t.Fatal("document search modified documents or migrations")
	}
	// 在隔离 schema 内制造缺表：失败必须保留 SQLSTATE，不能返回空结果或自动迁移。
	if _, err := probe.Exec(t.Context(), "alter table chunks rename to private_chunks"); err != nil {
		t.Fatal("install missing-table fixture failed")
	}
	result, err = executor.Invoke(t.Context(), NameSearchProjectDocs, raw)
	requireToolError(t, err, ErrToolFailed)
	var pgErr *pgconn.PgError
	if result.Output != nil || !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Fatal("tool lost database failure or returned fallback")
	}
	if strings.Contains(fmt.Sprintf("%#v", err), "private-") {
		t.Fatal("database failure leaked tool data")
	}
	if _, err := probe.Exec(t.Context(), "alter table private_chunks rename to chunks"); err != nil {
		t.Fatal("restore fixture failed")
	}
	if !reflect.DeepEqual(before, toolSearchSnapshot(t, probe)) {
		t.Fatal("failed search changed stored data")
	}
}
