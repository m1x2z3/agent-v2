package document

// 本文件使用真实 PostgreSQL 和 HTTP Fake，不调用真实 Ollama。
// DATABASE_TEST_URL 未设置时明确跳过；每个测试只创建和清理自己的 schema。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

type importDatabase struct {
	store       *store.Store
	probe       *pgx.Conn
	application string
}

func newImportDatabase(t *testing.T) *importDatabase {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if raw == "" {
		t.Skip("DATABASE_TEST_URL is not set; real database verification skipped")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("DATABASE_TEST_URL must be a local PostgreSQL URL")
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatal("invalid DATABASE_TEST_URL")
	}
	local := func(host string) bool {
		ip := net.ParseIP(host)
		return host == "localhost" || (ip != nil && ip.IsLoopback())
	}
	if !local(u.Hostname()) || !local(cfg.Host) {
		t.Fatal("DATABASE_TEST_URL must use a loopback host")
	}
	for _, fallback := range cfg.Fallbacks {
		if !local(fallback.Host) {
			t.Fatal("DATABASE_TEST_URL fallback must use a loopback host")
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal("generate test schema failed")
	}
	schema := "test_import_" + hex.EncodeToString(random[:])
	cfg.RuntimeParams["search_path"] = schema
	cfg.RuntimeParams["application_name"] = schema + "_probe"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect to local test database failed")
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := probe.Close(cleanupCtx); err != nil {
			t.Error("close test probe failed")
		}
	})
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := probe.Exec(ctx, "create schema "+quoted); err != nil {
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if _, err := probe.Exec(cleanupCtx, "drop schema "+quoted+" cascade"); err != nil {
			t.Error("drop test schema failed")
		}
	})
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("application_name", schema)
	u.RawQuery = query.Encode()
	st, err := store.Open(ctx, store.Config{DSN: u.String(), Timeout: 5 * time.Second, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return &importDatabase{store: st, probe: probe, application: schema}
}

func (db *importDatabase) snapshot(t *testing.T, childrenOnly bool) []string {
	t.Helper()
	tables := []string{"documents", "document_versions", "chunks"}
	if childrenOnly {
		tables = tables[1:]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make([]string, 0, len(tables))
	for _, table := range tables {
		var rows string
		// 按完整行的 JSON 排序，快照包含时间戳、正文、标题路径和向量。
		err := db.probe.QueryRow(ctx, "select coalesce(jsonb_agg(to_jsonb(t) order by to_jsonb(t)::text),'[]'::jsonb)::text from "+
			pgx.Identifier{table}.Sanitize()+" t").Scan(&rows)
		if err != nil {
			t.Fatal("read test snapshot failed")
		}
		result = append(result, rows)
	}
	return result
}

func importSuccess(t *testing.T, i *Importer, tenant, id, source string, want store.DocumentPublishStatus) store.DocumentPublishResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := i.Import(ctx, tenant, id, source, FormatMarkdown)
	if err != nil || got.Status != want {
		t.Fatalf("import result=%+v error=%v want status=%s", got, err, want)
	}
	return got
}

func TestIntegrationImportLifecycle(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	source := importTestSource(33)
	first := importSuccess(t, i, "tenant-a", "doc", source, store.DocumentCreated)
	if first.ChunkCount != 33 || first.Revision != 1 || f.calls.Load() != 3 {
		t.Fatalf("wrong initial result or batch count: %+v", first)
	}
	// 直接查询三表，不能仅相信返回摘要；逐段比较真实存储的向量和源码位置。
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var content, model, digest, strategy string
	var dimensions int
	if err := db.probe.QueryRow(ctx, `select content,embedding_model,embedding_digest,embedding_dimensions,chunking_strategy
		from document_versions where tenant_id=$1 and document_id=$2 and id=$3`, "tenant-a", "doc", first.VersionID).
		Scan(&content, &model, &digest, &dimensions, &strategy); err != nil {
		t.Fatal("read published version failed")
	}
	if content != source || model != embeddingModel || digest != embeddingDigest || dimensions != embeddingDimensions || strategy != ChunkingStrategy {
		t.Fatal("persisted source or identity changed")
	}
	rows, err := db.probe.Query(ctx, `select sequence,heading_path,start_byte,end_byte,start_line,end_line,content,embedding::real[]
		from chunks where tenant_id=$1 and document_id=$2 and version_id=$3 order by sequence`, "tenant-a", "doc", first.VersionID)
	if err != nil {
		t.Fatal("query chunks failed")
	}
	defer rows.Close()
	chunks, err := Split(source, FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for rows.Next() {
		var c store.DocumentChunk
		if err := rows.Scan(&c.Sequence, &c.HeadingPath, &c.StartByte, &c.EndByte, &c.StartLine, &c.EndLine, &c.Content, &c.Embedding); err != nil {
			t.Fatal("scan chunk failed")
		}
		if count >= len(chunks) {
			t.Fatal("extra chunk persisted")
		}
		want := chunks[count]
		if c.Sequence != want.Sequence || !reflect.DeepEqual(c.HeadingPath, want.HeadingPath) ||
			c.StartByte != want.StartByte || c.EndByte != want.EndByte || c.StartLine != want.StartLine || c.EndLine != want.EndLine ||
			c.Content != want.Content || !reflect.DeepEqual(c.Embedding, importTestVector(want.Content)) {
			t.Fatalf("persisted chunk %d is incorrect", count+1)
		}
		count++
	}
	if rows.Err() != nil || count != 33 {
		t.Fatal("incomplete stored chunks")
	}
	before := db.snapshot(t, false)
	replay := importSuccess(t, i, "tenant-a", "doc", source, store.DocumentUnchanged)
	if replay.VersionID != first.VersionID || replay.Revision != 1 || f.calls.Load() != 3 || f.tags.Load() != 3 ||
		!reflect.DeepEqual(before, db.snapshot(t, false)) {
		t.Fatal("current-version replay performed model calls or writes")
	}
	second := importSuccess(t, i, "tenant-a", "doc", "# Changed\nnew source\n", store.DocumentUpdated)
	if second.Revision != 2 || second.VersionID == first.VersionID {
		t.Fatal("update did not create a new revision")
	}
	children := db.snapshot(t, true)
	// 故意让模型检查失败：历史和当前重用仍须成功，证明没有依赖模型在线。
	unavailable := newImportHTTPFake(t, importFakeOptions{badDigestAt: 1})
	reuse := testImporter(t, db.store, unavailable.config(), time.Minute)
	historical := importSuccess(t, reuse, "tenant-a", "doc", source, store.DocumentReactivated)
	if historical.Revision != 3 || historical.VersionID != first.VersionID || historical.ChunkCount != 33 ||
		unavailable.tags.Load() != 0 || !reflect.DeepEqual(children, db.snapshot(t, true)) {
		t.Fatal("historical reuse regenerated or modified immutable data")
	}
	importSuccess(t, reuse, "tenant-a", "doc", source, store.DocumentUnchanged)
	if unavailable.tags.Load() != 0 {
		t.Fatal("replay contacted model")
	}
	otherTenant := importSuccess(t, i, "tenant-b", "doc", source, store.DocumentCreated)
	otherDoc := importSuccess(t, i, "tenant-a", "other-doc", source, store.DocumentCreated)
	if otherTenant.VersionID != first.VersionID || otherDoc.VersionID != first.VersionID ||
		otherTenant.Revision != 1 || otherDoc.Revision != 1 || f.calls.Load() != 10 {
		t.Fatal("cross-tenant or cross-document reuse occurred")
	}
}

func TestIntegrationImportFailuresPreserveDatabase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opt   importFakeOptions
		code  embedding.Code
		calls int32
	}{
		{"later batch", importFakeOptions{failAt: 2}, embedding.CodeUpstream, 2},
		{"later digest", importFakeOptions{badDigestAt: 2}, embedding.CodeModelMismatch, 1},
		{"dimension", importFakeOptions{malformed: "dimension"}, embedding.CodeInvalidResponse, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newImportDatabase(t)
			normal := newImportHTTPFake(t, importFakeOptions{})
			i := testImporter(t, db.store, normal.config(), time.Minute)
			importSuccess(t, i, "local", "existing", "# Old\nprivate-source", store.DocumentCreated)
			before := db.snapshot(t, false)
			for _, id := range []string{"existing", "new"} {
				f := newImportHTTPFake(t, tc.opt)
				broken := testImporter(t, db.store, f.config(), time.Minute)
				got, err := broken.Import(context.Background(), "local", id, importTestSource(33), FormatMarkdown)
				assertImportFailed(t, got, err, nil)
				var modelErr *embedding.Error
				if !errors.As(err, &modelErr) || modelErr.Code != tc.code || f.calls.Load() != tc.calls {
					t.Fatal("lost error category or retried failed import")
				}
				if !reflect.DeepEqual(before, db.snapshot(t, false)) {
					t.Fatal("failed import changed database rows")
				}
			}
		})
	}
}

func TestIntegrationImportSplitAndReadFailures(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	before := db.snapshot(t, false)
	for _, tc := range []struct {
		source string
		want   error
	}{
		{"```\n" + strings.Repeat("x", MaxChunkBytes) + "\n```\n", ErrCodeBlockTooLarge},
		{strings.Repeat("# Heading\n", MaxChunks+1), ErrTooManyChunks},
	} {
		got, err := i.Import(context.Background(), "local", "doc", tc.source, FormatMarkdown)
		assertImportFailed(t, got, err, tc.want)
	}
	db.store.Close()
	got, err := i.Import(context.Background(), "local", "doc", "source", FormatText)
	assertImportFailed(t, got, err, nil)
	if f.tags.Load() != 0 || !reflect.DeepEqual(before, db.snapshot(t, false)) {
		t.Fatal("split/read failure performed inference or publication")
	}
}

func TestIntegrationImportCancellationAndTimeout(t *testing.T) {
	for _, mode := range []string{"cancel", "total timeout", "caller timeout", "batch timeout"} {
		t.Run(mode, func(t *testing.T) {
			db := newImportDatabase(t)
			normal := newImportHTTPFake(t, importFakeOptions{})
			importSuccess(t, testImporter(t, db.store, normal.config(), time.Minute), "local", "doc", "old source", store.DocumentCreated)
			before := db.snapshot(t, false)
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			total, batch := 10*time.Second, 5*time.Second
			if mode == "total timeout" {
				total = time.Second
			} else if mode == "caller timeout" {
				var deadlineCancel context.CancelFunc
				parent, deadlineCancel = context.WithTimeout(parent, time.Second)
				defer deadlineCancel()
			} else if mode == "batch timeout" {
				batch = 200 * time.Millisecond
			}
			f := newImportHTTPFake(t, importFakeOptions{beforeReply: func(call int, r *http.Request) {
				if call == 2 {
					if mode == "cancel" {
						cancel()
					}
					<-r.Context().Done()
				}
			}})
			cfg := f.config()
			cfg.Timeout = batch
			i := testImporter(t, db.store, cfg, total)
			started := time.Now()
			got, err := i.Import(parent, "local", "doc", importTestSource(33), FormatMarkdown)
			want := context.DeadlineExceeded
			code := embedding.CodeTimeout
			if mode == "cancel" {
				want, code = context.Canceled, embedding.CodeCanceled
			}
			assertImportFailed(t, got, err, want)
			var modelErr *embedding.Error
			if !errors.As(err, &modelErr) || modelErr.Code != code || f.calls.Load() != 2 {
				t.Fatal("cancellation did not interrupt the second batch as expected")
			}
			// 总预算/父预算为 1 秒，单批为 5 秒：不能把等到单批超时也算作总预算通过。
			if time.Since(started) > 3*time.Second {
				t.Fatal("import did not honor the shorter timeout budget")
			}
			if !reflect.DeepEqual(before, db.snapshot(t, false)) {
				t.Fatal("cancelled import changed database")
			}
		})
	}
}

func TestIntegrationImportNoTransactionDuringInference(t *testing.T) {
	for _, mode := range []string{"different target", "same target", "ABA"} {
		t.Run(mode, func(t *testing.T) {
			db := newImportDatabase(t)
			normal := newImportHTTPFake(t, importFakeOptions{})
			fast := testImporter(t, db.store, normal.config(), time.Minute)
			importSuccess(t, fast, "local", "doc", "original", store.DocumentCreated)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			f := newImportHTTPFake(t, importFakeOptions{beforeReply: func(call int, r *http.Request) {
				if call == 2 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
					}
				}
			}})
			slow := testImporter(t, db.store, f.config(), 10*time.Second)
			type outcome struct {
				result store.DocumentPublishResult
				err    error
			}
			done := make(chan outcome, 1)
			exited := make(chan struct{})
			ctx, cancel := context.WithCancel(context.Background())
			// 清理先取消并释放屏障，再等待工作结束，最后由 fixture 清理服务和数据库。
			t.Cleanup(func() {
				cancel()
				unblock()
				select {
				case <-exited:
				case <-time.After(10 * time.Second):
					t.Error("import worker did not stop during cleanup")
				}
			})
			source := importTestSource(33)
			go func() {
				defer close(exited)
				got, err := slow.Import(ctx, "local", "doc", source, FormatMarkdown)
				done <- outcome{got, err}
			}()
			select {
			case <-entered:
			case early := <-done:
				t.Fatalf("import ended before inference barrier: %v", early.err)
			case <-time.After(10 * time.Second):
				t.Fatal("inference barrier not reached")
			}
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer probeCancel()
			var connections, transactions int
			if err := db.probe.QueryRow(probeCtx, `select count(*),count(*) filter(where xact_start is not null)
				from pg_stat_activity where application_name=$1`, db.application).Scan(&connections, &transactions); err != nil {
				t.Fatal("inspect importer transactions failed")
			}
			if connections == 0 || transactions != 0 {
				t.Fatalf("expected existing idle pool with no transactions, connections=%d transactions=%d", connections, transactions)
			}
			// 模型仍阻塞时完成另一发布，证明未持有文档行锁；旧导入不能刷新快照覆盖新结果。
			target := "concurrent update"
			if mode == "same target" {
				target = source
			}
			winner := importSuccess(t, fast, "local", "doc", target, store.DocumentUpdated)
			if mode == "ABA" {
				winner = importSuccess(t, fast, "local", "doc", "original", store.DocumentReactivated)
			}
			before := db.snapshot(t, false)
			unblock()
			select {
			case got := <-done:
				if mode == "same target" {
					if got.err != nil || got.result.Status != store.DocumentUnchanged || got.result.VersionID != winner.VersionID || got.result.Revision != winner.Revision {
						t.Fatalf("same-target race result=%+v error=%v", got.result, got.err)
					}
				} else {
					assertImportFailed(t, got.result, got.err, store.ErrDocumentConflict)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("import did not finish after release")
			}
			if f.calls.Load() != 3 || !reflect.DeepEqual(before, db.snapshot(t, false)) {
				t.Fatal("stale importer retried or changed winner's database state")
			}
		})
	}
}

func TestIntegrationImportPublicationFailure(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	importSuccess(t, i, "local", "doc", "original", store.DocumentCreated)
	before := db.snapshot(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 故障仅注入本测试 schema，第二段写入失败应撤销已插入的版本和第一段。
	if _, err := db.probe.Exec(ctx, `
		create function reject_import_chunk() returns trigger language plpgsql as $$
		begin
			if NEW.sequence = 2 then
				raise exception 'private-source private-upstream-body' using errcode = '23514';
			end if;
			return NEW;
		end $$;
		create trigger reject_import_chunk before insert on chunks
		for each row execute function reject_import_chunk()`); err != nil {
		t.Fatal("create publication fault fixture failed")
	}
	got, err := i.Import(ctx, "local", "doc", importTestSource(17), FormatMarkdown)
	assertImportFailed(t, got, err, nil)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || errors.Is(err, store.ErrDocumentCommitUnknown) {
		t.Fatal("publication error classification lost")
	}
	if f.calls.Load() != 3 || !reflect.DeepEqual(before, db.snapshot(t, false)) {
		t.Fatal("publication failure retried or partially persisted data")
	}
}

func TestIntegrationImportConcurrentReuse(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	type outcome struct {
		result store.DocumentPublishResult
		err    error
	}
	done := make(chan outcome, 4)
	var workers sync.WaitGroup
	for n := 0; n < 4; n++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			got, err := i.Import(ctx, "local", "doc", "# 同一文档\n原文\n", FormatMarkdown)
			done <- outcome{got, err}
		}()
	}
	close(start)
	workers.Wait()
	close(done)
	created, unchanged := 0, 0
	for got := range done {
		if got.err != nil || got.result.Revision != 1 || got.result.ChunkCount != 1 {
			t.Fatalf("concurrent import result=%+v error=%v", got.result, got.err)
		}
		switch got.result.Status {
		case store.DocumentCreated:
			created++
		case store.DocumentUnchanged:
			unchanged++
		default:
			t.Fatal("unexpected concurrent status")
		}
	}
	if created != 1 || unchanged != 3 {
		t.Fatal("same importer did not converge on a single publication")
	}
	for _, table := range []string{"documents", "document_versions", "chunks"} {
		var count int
		if err := db.probe.QueryRow(ctx, "select count(*) from "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil || count != 1 {
			t.Fatal("concurrent import produced extra rows")
		}
	}
}

func TestIntegrationImportTimeoutDuringDatabaseRead(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), 200*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := db.probe.Begin(ctx)
	if err != nil {
		t.Fatal("begin lock fixture failed")
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error("rollback lock fixture failed")
		}
	}()
	if _, err := tx.Exec(ctx, "lock table documents in access exclusive mode"); err != nil {
		t.Fatal("lock document table failed")
	}
	got, err := i.Import(ctx, "local", "doc", "source", FormatText)
	assertImportFailed(t, got, err, context.DeadlineExceeded)
	if f.tags.Load() != 0 {
		t.Fatal("inference started after read timeout")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal("release lock fixture failed")
	}
	for _, snapshot := range db.snapshot(t, false) {
		if snapshot != "[]" {
			t.Fatal("read timeout persisted data")
		}
	}
}

func TestIntegrationImportTimeoutDuringPublication(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, db.store, f.config(), time.Minute)
	importSuccess(t, i, "local", "doc", "original", store.DocumentCreated)
	before := db.snapshot(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := db.probe.Begin(ctx)
	if err != nil {
		t.Fatal("begin publication lock fixture failed")
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error("rollback publication lock fixture failed")
		}
	}()
	if _, err := tx.Exec(ctx, `select id from documents where tenant_id='local' and id='doc' for update`); err != nil {
		t.Fatal("lock document row failed")
	}
	// 普通快照读不被行锁阻塞，模型也能成功；只有发布的 FOR UPDATE 需要等待。
	short := testImporter(t, db.store, f.config(), time.Second)
	got, err := short.Import(ctx, "local", "doc", "new source", FormatText)
	assertImportFailed(t, got, err, context.DeadlineExceeded)
	if f.calls.Load() != 2 || errors.Is(err, store.ErrDocumentCommitUnknown) {
		t.Fatal("expected a pre-commit publication timeout after inference")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal("release publication lock fixture failed")
	}
	if !reflect.DeepEqual(before, db.snapshot(t, false)) {
		t.Fatal("publication timeout changed database")
	}
	importSuccess(t, i, "local", "doc", "new source", store.DocumentUpdated)
}

func TestIntegrationImportSharesTotalBudgetAcrossBatches(t *testing.T) {
	db := newImportDatabase(t)
	f := newImportHTTPFake(t, importFakeOptions{beforeReply: func(call int, r *http.Request) {
		if call == 1 {
			// 首批消耗一部分总预算；第二批故意等待取消。
			timer := time.NewTimer(1500 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
			}
		} else {
			<-r.Context().Done()
		}
	}})
	cfg := f.config()
	cfg.Timeout = 10 * time.Second
	i := testImporter(t, db.store, cfg, 2500*time.Millisecond)
	start := time.Now()
	got, err := i.Import(context.Background(), "local", "doc", importTestSource(33), FormatMarkdown)
	assertImportFailed(t, got, err, context.DeadlineExceeded)
	// 若每批重置为 2.5 秒，至少耗时 4 秒；给正确实现留出 1 秒调度余量。
	if elapsed := time.Since(start); elapsed > 3500*time.Millisecond || f.calls.Load() != 2 {
		t.Fatalf("total budget was not shared: elapsed=%s calls=%d", elapsed, f.calls.Load())
	}
	for _, snapshot := range db.snapshot(t, false) {
		if snapshot != "[]" {
			t.Fatal("total timeout partially persisted data")
		}
	}
}
