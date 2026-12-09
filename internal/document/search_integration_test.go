package document

// 使用真实客户端、确定性 HTTP Fake 和 PostgreSQL 独立 schema。
// 不调用 Ollama；复用导入测试的环境隔离与清理设施，缺测试库时明确 Skip。
import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"agent-v2/internal/config"
	"agent-v2/internal/store"
)

func TestIntegrationSearchForModelAccess(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	version := importSuccess(t, i, "local", "doc", "approved-source", store.DocumentCreated)
	queries := newImportHTTPFake(t, importFakeOptions{})
	s := testSearcher(t, db.store, queries.config(), time.Minute)
	if _, err := s.SearchForModel(t.Context(), "local", "question", 1); !errors.Is(err, ErrModelAccessNotApproved) ||
		queries.calls.Load() != 0 || queries.tags.Load() != 0 {
		t.Fatal("无批准仍发起外部调用")
	}
	raw, err := json.Marshal([]map[string]string{{"tenant_id": "local", "document_id": "doc", "version_id": version.VersionID}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST", string(raw))
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	s, err = NewSearcherWithModelAccess(db.store, queries.config(), time.Minute, loaded.DocumentModelAccessAllowlist)
	if err != nil {
		t.Fatal(err)
	}
	hits, err := s.SearchForModel(t.Context(), "local", "approved-source", 1)
	if err != nil || len(hits) != 1 || hits[0].VersionID != version.VersionID {
		t.Fatal("批准检索失败")
	}
	if _, err := s.SearchForModel(t.Context(), " local ", "question", 1); !errors.Is(err, ErrModelAccessNotApproved) || queries.calls.Load() != 1 {
		t.Fatal("白名单按修剪后的团队匹配")
	}
	importSuccess(t, i, "local", "doc", "new-source", store.DocumentUpdated)
	hits, err = s.SearchForModel(t.Context(), "local", "question", 1)
	if err != nil || len(hits) != 0 {
		t.Fatal("版本更新后旧批准仍可读")
	}
	hits, err = s.Search(t.Context(), "local", "question", 1)
	if err != nil || len(hits) != 1 {
		t.Fatal("本地授权检索被外发白名单限制")
	}
	// 有批准时 SQL 故障必须返回错误，不能被伪装成无召回。
	db.store.Close()
	if _, err := s.SearchForModel(t.Context(), "local", "question", 1); err == nil {
		t.Fatal("数据库故障被吞掉")
	}
}

func searchSnapshot(t *testing.T, db *importDatabase) []string {
	t.Helper()
	result := db.snapshot(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, table := range []string{"conversations", "messages", "agent_runs", "tool_calls", "schema_migrations"} {
		var row string
		if err := db.probe.QueryRow(ctx, `select coalesce(jsonb_agg(to_jsonb(t) order by to_jsonb(t)::text),'[]'::jsonb)::text from `+
			pgx.Identifier{table}.Sanitize()+` t`).Scan(&row); err != nil {
			t.Fatal("read search snapshot failed")
		}
		result = append(result, row)
	}
	return result
}

func TestIntegrationSearchFlow(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	source := "# private-标题\nprivate-正文"
	version := importSuccess(t, i, "local", "target", source, store.DocumentCreated)
	importSuccess(t, i, "local", "other", "# Another\nother text", store.DocumentCreated)
	// 与目标完全相同的版本 ID 和向量，但租户不同，不能混进结果。
	importSuccess(t, i, "other-tenant", "target", source, store.DocumentCreated)
	chunks, err := Split(source, FormatMarkdown)
	if err != nil || len(chunks) != 1 {
		t.Fatal("search source fixture must yield one chunk")
	}
	c := chunks[0]
	want := store.DocumentSearchHit{
		DocumentID: "target", VersionID: version.VersionID, Sequence: c.Sequence,
		HeadingPath: c.HeadingPath, StartByte: c.StartByte, EndByte: c.EndByte,
		StartLine: c.StartLine, EndLine: c.EndLine, Content: c.Content,
	}
	queries := newImportHTTPFake(t, importFakeOptions{})
	s := testSearcher(t, db.store, queries.config(), time.Minute)
	before := searchSnapshot(t, db)
	for _, limit := range []int{1, 20} {
		hits, err := s.Search(context.Background(), "local", " \t"+source+"\u3000", limit)
		count := min(limit, 2)
		if err != nil || len(hits) != count {
			t.Fatalf("search count=%d err=%v", len(hits), err)
		}
		// 自检索距离应接近 0；浮点向量计算保留少量舍入误差。
		if math.Abs(hits[0].Distance) > 1e-6 {
			t.Fatal("search did not use the query vector returned by the model")
		}
		hits[0].Distance = 0
		if !reflect.DeepEqual(hits[0], want) {
			t.Fatal("search did not preserve document source metadata and content")
		}
	}
	for _, tenant := range []string{"missing", " local "} {
		hits, err := s.Search(context.Background(), tenant, source, 5)
		if err != nil || hits == nil || len(hits) != 0 {
			t.Fatal("missing tenant must produce a non-nil empty result without trimming identity")
		}
	}
	if queries.tags.Load() != 4 || queries.calls.Load() != 4 {
		t.Fatal("expected one identity check and one embedding call per search")
	}
	for _, batch := range queries.captured() {
		if !reflect.DeepEqual(batch, []string{source}) {
			t.Fatal("search altered, split or prefixed normalized query")
		}
	}
	if !reflect.DeepEqual(before, searchSnapshot(t, db)) {
		t.Fatal("search wrote business rows or migrations")
	}
}

func TestIntegrationSearchFailureBoundaries(t *testing.T) {
	db := newImportDatabase(t)
	seed := newImportHTTPFake(t, importFakeOptions{})
	importSuccess(t, testImporter(t, db.store, seed.config(), time.Minute),
		"local", "doc", "private-source", store.DocumentCreated)
	before := searchSnapshot(t, db)
	f := newImportHTTPFake(t, importFakeOptions{failAt: 1})
	s := testSearcher(t, db.store, f.config(), time.Minute)
	hits, err := s.Search(context.Background(), "local", "private-query", 5)
	assertSearchFailed(t, hits, err, nil)
	if !reflect.DeepEqual(before, searchSnapshot(t, db)) {
		t.Fatal("model failure changed database")
	}
	normal := newImportHTTPFake(t, importFakeOptions{})
	s = testSearcher(t, db.store, normal.config(), time.Minute)
	// 改名只用于本测试 schema 的故障注入；检索必须保留 SQLSTATE，不能自动建表。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.probe.Exec(ctx, "alter table chunks rename to private_search_chunks"); err != nil {
		t.Fatal("install missing-table fixture failed")
	}
	hits, err = s.Search(ctx, "local", "private-query", 5)
	assertSearchFailed(t, hits, err, nil)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" || normal.calls.Load() != 1 {
		t.Fatal("lost database error or wrong execution order")
	}
	if _, err := db.probe.Exec(ctx, "alter table private_search_chunks rename to chunks"); err != nil {
		t.Fatal("restore missing-table fixture failed")
	}
	if !reflect.DeepEqual(before, searchSnapshot(t, db)) {
		t.Fatal("database failure changed data or migrations")
	}
	// 故障消除后同一 Searcher 应可继续使用，不能缓存失败或复用上次查询状态。
	hits, err = s.Search(ctx, "local", "private-source", 1)
	if err != nil || len(hits) != 1 {
		t.Fatal("searcher did not recover after table restoration")
	}
	db.store.Close()
	hits, err = s.Search(ctx, "local", "private-source", 1)
	assertSearchFailed(t, hits, err, nil)
	if normal.calls.Load() != 3 || !reflect.DeepEqual(before, searchSnapshot(t, db)) {
		t.Fatal("closed-store search retried or wrote data")
	}
}

func TestIntegrationSearchNoTransactionDuringEmbedding(t *testing.T) {
	db := newImportDatabase(t)
	seed := newImportHTTPFake(t, importFakeOptions{})
	importSuccess(t, testImporter(t, db.store, seed.config(), time.Minute),
		"local", "doc", "private-source", store.DocumentCreated)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	f := newImportHTTPFake(t, importFakeOptions{beforeReply: func(_ int, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}})
	s := testSearcher(t, db.store, f.config(), 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan error, 1)
	exited := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		unblock()
		<-exited
	})
	go func() {
		defer close(exited)
		hits, err := s.Search(ctx, "local", "private-source", 1)
		if err == nil && len(hits) != 1 {
			err = errors.New("search did not return the fixture")
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("search never reached embedding barrier")
	}
	var transactions int
	if err := db.probe.QueryRow(ctx, `select count(*) from pg_stat_activity
		where application_name=$1 and xact_start is not null`, db.application).Scan(&transactions); err != nil {
		t.Fatal("inspect search transactions failed")
	}
	if transactions != 0 {
		t.Fatal("search held a database transaction during embedding")
	}
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("search did not finish after embedding release")
	}
}

func TestIntegrationSearchConcurrentReuse(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	sources := []string{"private-first", "private-second", "private-third"}
	for n, source := range sources {
		importSuccess(t, i, "local", "doc-"+string(rune('a'+n)), source, store.DocumentCreated)
	}
	queries := newImportHTTPFake(t, importFakeOptions{})
	s := testSearcher(t, db.store, queries.config(), time.Minute)
	before := searchSnapshot(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan error, 12)
	for n := range 12 {
		go func(n int) {
			<-start
			source := sources[n%len(sources)]
			hits, err := s.Search(ctx, "local", source, 1)
			if err == nil && (len(hits) != 1 || hits[0].Content != source || math.Abs(hits[0].Distance) > 1e-6) {
				err = errors.New("concurrent search mixed query vectors or results")
			}
			done <- err
		}(n)
	}
	close(start)
	// 收齐全部结果再返回，保证 Store 和 HTTP 服务清理时无在途检索。
	for range 12 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if queries.tags.Load() != 12 || queries.calls.Load() != 12 || !reflect.DeepEqual(before, searchSnapshot(t, db)) {
		t.Fatal("concurrent search retried, omitted identity checks or wrote data")
	}
}

func TestIntegrationSearchDatabaseBudgets(t *testing.T) {
	for _, mode := range []string{"cancel", "caller", "database", "shared total"} {
		t.Run(mode, func(t *testing.T) {
			db := newImportDatabase(t)
			before := searchSnapshot(t, db)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tx, err := db.probe.Begin(ctx)
			if err != nil {
				t.Fatal("begin search lock fixture failed")
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, "lock table chunks in access exclusive mode"); err != nil {
				t.Fatal("lock search table failed")
			}
			st := db.store
			if mode == "database" {
				// ConnString 保留最初解析的字符串，不含后续写入 RuntimeParams 的隔离设置。
				// 新连接池必须显式带上测试 schema，不能误查默认 schema。
				cfg := db.probe.Config()
				u, err := url.Parse(cfg.ConnString())
				if err != nil {
					t.Fatal("parse isolated search fixture URL failed")
				}
				values := u.Query()
				values.Set("search_path", cfg.RuntimeParams["search_path"])
				values.Set("application_name", db.application)
				u.RawQuery = values.Encode()
				st, err = store.Open(ctx, store.Config{DSN: u.String(), Timeout: time.Second, MaxConns: 2})
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
			}
			total := 8 * time.Second
			if mode == "shared total" {
				total = 2500 * time.Millisecond
			}
			f := newImportHTTPFake(t, importFakeOptions{beforeReply: func(_ int, r *http.Request) {
				if mode == "shared total" {
					// 先在模型端消耗 1.5 秒，再进入锁等待；数据库只能用剩余总预算。
					timer := time.NewTimer(1500 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-r.Context().Done():
					}
				}
			}})
			cfg := f.config()
			cfg.Timeout = 5 * time.Second
			s := testSearcher(t, st, cfg, total)
			requestCtx, stop := context.WithCancel(ctx)
			if mode == "caller" {
				stop()
				requestCtx, stop = context.WithTimeout(ctx, time.Second)
			}
			type outcome struct {
				hits []store.DocumentSearchHit
				err  error
			}
			done := make(chan outcome, 1)
			exited := make(chan struct{})
			defer func() {
				stop()
				<-exited
			}()
			started := time.Now()
			go func() {
				defer close(exited)
				hits, err := s.Search(requestCtx, "local", "private-query", 5)
				done <- outcome{hits, err}
			}()
			// 观察本 schema 中实际阻塞的 SELECT，确保验证的是数据库阶段而非模型超时。
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				if err := db.probe.QueryRow(ctx, `select exists(select 1 from pg_locks
					where relation='chunks'::regclass and mode='AccessShareLock' and not granted
					and pid<>pg_backend_pid())`).Scan(&waiting); err != nil {
					t.Fatal("inspect search lock wait failed")
				}
				if waiting {
					break
				}
				select {
				case early := <-done:
					t.Fatalf("search ended before database lock wait: %v", early.err)
				case <-ctx.Done():
					t.Fatal("search did not reach database")
				case <-ticker.C:
				}
			}
			want := error(context.DeadlineExceeded)
			if mode == "cancel" {
				stop()
				want = context.Canceled
			}
			select {
			case got := <-done:
				assertSearchFailed(t, got.hits, got.err, want)
				var failure *searchError
				if !errors.As(got.err, &failure) || failure.op != "search document chunks" {
					t.Fatal("expected timeout/cancellation from store")
				}
			case <-ctx.Done():
				t.Fatal("blocked search did not terminate")
			}
			if f.calls.Load() != 1 || f.tags.Load() != 1 {
				t.Fatal("search retried after database failure")
			}
			if mode == "shared total" && time.Since(started) > 3500*time.Millisecond {
				t.Fatal("search reset its total budget before querying the database")
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal("release search lock failed")
			}
			hits, err := s.Search(ctx, "local", "private-query", 5)
			if err != nil || hits == nil || len(hits) != 0 || !reflect.DeepEqual(before, searchSnapshot(t, db)) {
				t.Fatal("search failed to recover or changed database")
			}
		})
	}
}

func TestIntegrationSearchModelIdentityFiltering(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	importSuccess(t, i, "local", "doc", "private-source", store.DocumentCreated)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 固定模型检索不能读取不同摘要的当前版本，即使向量维度和内容都相同。
	if _, err := db.probe.Exec(ctx, "update document_versions set embedding_digest=$1", strings.Repeat("b", 64)); err != nil {
		t.Fatal("install incompatible identity fixture failed")
	}
	before := searchSnapshot(t, db)
	s := testSearcher(t, db.store, f.config(), time.Minute)
	hits, err := s.Search(ctx, "local", "private-source", 5)
	if err != nil || hits == nil || len(hits) != 0 || !reflect.DeepEqual(before, searchSnapshot(t, db)) {
		t.Fatal("search used an incompatible model identity or changed data")
	}
}
