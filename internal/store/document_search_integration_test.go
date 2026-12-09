package store

// 本文件使用真实 PostgreSQL/pgvector 和确定性向量，不调用 Embedding 服务。
// 故障注入、测试数据和 DDL 均限定在自动清理的独立 schema 中。
import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func documentSearchVector(axis int, value float32) []float32 {
	vector := make([]float32, documentDimensions)
	vector[axis] = value
	return vector
}

func TestIntegrationModelAccessFiltersBeforeTopK(t *testing.T) {
	st, _ := documentStore(t)
	approved := documentParams(t, "approved-source")
	approved.Version.Chunks[0].Embedding = documentSearchVector(0, -1)
	publishDocument(t, st, approved, DocumentCreated, 1)
	blocked := documentParams(t, "unapproved-nearer-source")
	blocked.DocumentID = "blocked"
	publishDocument(t, st, blocked, DocumentCreated, 1)
	foreign := approved
	foreign.TenantID = "other-team"
	publishDocument(t, st, foreign, DocumentCreated, 1)
	query := documentSearchParams()
	p := SearchModelChunksParams{
		TenantID: query.TenantID, Embedding: query.Embedding, EmbeddingModel: query.EmbeddingModel,
		EmbeddingDigest: query.EmbeddingDigest, EmbeddingDimensions: query.EmbeddingDimensions, Limit: 1,
		AllowedVersions: []DocumentVersionRef{{DocumentID: approved.DocumentID, VersionID: approved.VersionID}},
	}
	hits, err := st.SearchModelDocumentChunks(t.Context(), p)
	if err != nil || len(hits) != 1 || hits[0].DocumentID != approved.DocumentID || hits[0].Distance != 2 {
		t.Fatalf("未在 Top-K 前过滤未批准候选: %v", err)
	}
	updated := documentParams(t, "updated-source")
	updated.DocumentID, updated.ExpectedRevision = approved.DocumentID, 1
	publishDocument(t, st, updated, DocumentUpdated, 2)
	hits, err = st.SearchModelDocumentChunks(t.Context(), p)
	if err != nil || len(hits) != 0 {
		t.Fatal("新版本沿用了旧批准或回退旧版本")
	}
	p.AllowedVersions[0].VersionID = updated.VersionID
	hits, err = st.SearchModelDocumentChunks(t.Context(), p)
	if err != nil || len(hits) != 1 || hits[0].VersionID != updated.VersionID {
		t.Fatal("新版本批准未生效")
	}
	p.TenantID = "other-team"
	hits, err = st.SearchModelDocumentChunks(t.Context(), p)
	if err != nil || len(hits) != 0 {
		t.Fatal("跨团队版本混入结果")
	}
	p.AllowedVersions = nil
	if _, err := st.SearchModelDocumentChunks(t.Context(), p); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("空批准列表未拒绝")
	}
}

func documentSearchExpected(p PublishDocumentParams, index int, distance float64) DocumentSearchHit {
	c := p.Version.Chunks[index]
	heading := append([]string{}, c.HeadingPath...)
	return DocumentSearchHit{
		DocumentID: p.DocumentID, VersionID: p.VersionID, Sequence: c.Sequence,
		HeadingPath: heading, StartByte: c.StartByte, EndByte: c.EndByte,
		StartLine: c.StartLine, EndLine: c.EndLine, Content: c.Content, Distance: distance,
	}
}

func requireDocumentSearch(t *testing.T, st *Store, p SearchDocumentChunksParams, want []DocumentSearchHit) {
	t.Helper()
	got, err := st.SearchDocumentChunks(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !reflect.DeepEqual(got, want) {
		t.Fatal("search result differs in order, distance, source metadata or content")
	}
}

func TestIntegrationDocumentSearchDistanceAndOrder(t *testing.T) {
	st, _ := documentStore(t)
	documents := make(map[string]PublishDocumentParams)
	// 逆序插入同距文档，要求结果按 C 排序，不依赖插入顺序或数据库默认排序规则。
	for _, id := range []string{"a", "_", "A", "Z"} {
		p := documentParams(t, "# private-标题\r\nprivate-正文")
		p.DocumentID = id
		for i := range p.Version.Chunks {
			p.Version.Chunks[i].HeadingPath = []string{"private-标题"}
			p.Version.Chunks[i].Embedding = documentSearchVector(1, 4)
			if id == "Z" {
				p.Version.Chunks[i].Embedding = documentSearchVector(0, 3)
			}
		}
		if id == "a" {
			p.Version.Chunks[1].Embedding = documentSearchVector(0, -5)
		}
		publishDocument(t, st, p, DocumentCreated, 1)
		documents[id] = p
	}
	want := []DocumentSearchHit{
		documentSearchExpected(documents["Z"], 0, 0), documentSearchExpected(documents["Z"], 1, 0),
		documentSearchExpected(documents["A"], 0, 1), documentSearchExpected(documents["A"], 1, 1),
		documentSearchExpected(documents["_"], 0, 1), documentSearchExpected(documents["_"], 1, 1),
		documentSearchExpected(documents["a"], 0, 1), documentSearchExpected(documents["a"], 1, 2),
	}
	query := documentSearchParams()
	query.Embedding[0] = 2
	before := slices.Clone(query.Embedding)
	for _, limit := range []int{1, 5, 20} {
		query.Limit = limit
		requireDocumentSearch(t, st, query, want[:min(limit, len(want))])
	}
	if !slices.Equal(query.Embedding, before) {
		t.Fatal("search mutated the caller's vector")
	}
	// 返回的标题路径属于本次结果，修改它不能影响下一次读取或数据库内容。
	hits, err := st.SearchDocumentChunks(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	hits[0].HeadingPath[0] = "changed"
	requireDocumentSearch(t, st, query, want)
}

func TestIntegrationDocumentSearchFiltersBeforeLimit(t *testing.T) {
	st, _ := documentStore(t)
	query := documentSearchParams()
	query.Limit = 1
	requireDocumentSearch(t, st, query, []DocumentSearchHit{})
	eligible := documentParams(t, "private-same-content")
	eligible.Version.Chunks[0].Embedding = documentSearchVector(0, -1)
	publishDocument(t, st, eligible, DocumentCreated, 1)

	// 不合格候选距离都是 0，合格候选距离为 2；先取 Top-K 再过滤会丢掉合格候选。
	// 不同租户故意使用完全相同的文档/版本 ID，检验三表联接是否完整限定归属。
	for _, tenant := range []string{"tenant-b", " tenant-a ", "private-' OR true --"} {
		p := documentParams(t, eligible.Version.Content)
		p.TenantID = tenant
		publishDocument(t, st, p, DocumentCreated, 1)
		otherQuery := query
		otherQuery.TenantID = tenant
		requireDocumentSearch(t, st, otherQuery, []DocumentSearchHit{documentSearchExpected(p, 0, 0)})
	}
	for _, kind := range []string{"model", "digest", "dimensions"} {
		p := documentParams(t, eligible.Version.Content)
		p.DocumentID = kind
		switch kind {
		case "model":
			p.Version.Key.EmbeddingModel = "private-other-model"
		case "digest":
			p.Version.Key.EmbeddingDigest = strings.Repeat("b", 64)
		}
		rekeyDocument(t, &p)
		publishDocument(t, st, p, DocumentCreated, 1)
	}
	// 正常 schema 禁止非 1024 维元数据；仅移除隔离夹具的约束来验证查询过滤条件。
	mustExec(t, st, `alter table document_versions drop constraint document_versions_dimensions_valid;
		update document_versions set embedding_dimensions=768 where document_id='dimensions'`)
	requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(eligible, 0, 2)})
	query.Limit = 20
	requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(eligible, 0, 2)})

	// 身份字段按原值匹配，SQL 特殊字符不能改变查询语义，错误模型也不能退回其他模型。
	for _, field := range []string{"tenant", "model", "digest"} {
		p := query
		switch field {
		case "tenant":
			p.TenantID = "' OR true --"
		case "model":
			p.EmbeddingModel = " bge-m3:latest "
		case "digest":
			p.EmbeddingDigest = strings.Repeat("c", 64)
		}
		requireDocumentSearch(t, st, p, []DocumentSearchHit{})
	}
}

func TestIntegrationDocumentSearchVersionLifecycle(t *testing.T) {
	st, _ := documentStore(t)
	a := documentParams(t, "private-old")
	b := documentParams(t, "private-new")
	b.Version.Chunks[0].Embedding = documentSearchVector(0, -1)
	query := documentSearchParams()
	query.Limit = 1
	publishDocument(t, st, a, DocumentCreated, 1)
	requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(a, 0, 0)})
	b.ExpectedRevision = 1
	publishDocument(t, st, b, DocumentUpdated, 2)
	// 旧版更近也不能挤占当前版本；恢复历史后又只能读取恢复的那一版。
	requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(b, 0, 2)})
	replay := a
	replay.Version, replay.ExpectedRevision = nil, 2
	publishDocument(t, st, replay, DocumentReactivated, 3)
	requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(a, 0, 0)})
	c := documentParams(t, "private-incompatible-current")
	c.ExpectedRevision = 3
	c.Version.Key.EmbeddingModel = "private-new-model"
	rekeyDocument(t, &c)
	publishDocument(t, st, c, DocumentUpdated, 4)
	requireDocumentSearch(t, st, query, []DocumentSearchHit{})
	query.EmbeddingModel = c.Version.Key.EmbeddingModel
	requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(c, 0, 0)})
}

// 比较全部业务表和迁移表的完整行，包含时间戳与向量，而不只比较记录数量。
func documentSearchSnapshot(t *testing.T, st *Store) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var snapshot []string
	for _, table := range []string{
		"conversations", "messages", "agent_runs", "tool_calls", "schema_migrations",
		"documents", "document_versions", "chunks",
		"users", "tenants", "memberships",
	} {
		var rows string
		err := st.pool.QueryRow(ctx, `select coalesce(jsonb_agg(row order by row::text collate "C"),'[]'::jsonb)::text
			from (select to_jsonb(t) as row from `+pgx.Identifier{table}.Sanitize()+` t) s`).Scan(&rows)
		if err != nil {
			t.Fatal("cannot snapshot search fixture")
		}
		snapshot = append(snapshot, rows)
	}
	return snapshot
}

func TestIntegrationDocumentSearchLimitAndReadOnly(t *testing.T) {
	st, _ := documentStore(t)
	runningRunFixture(t, st, "search-read-only", "private-idempotency")
	p := documentParams(t, strings.Repeat("private-line\n", 23))
	for i := range p.Version.Chunks {
		p.Version.Chunks[i].Embedding = documentSearchVector(0, 1)
	}
	publishDocument(t, st, p, DocumentCreated, 1)
	before := documentSearchSnapshot(t, st)
	query := documentSearchParams()
	query.Limit = 20
	want := make([]DocumentSearchHit, 20)
	for i := range want {
		want[i] = documentSearchExpected(p, i, 0)
	}
	requireDocumentSearch(t, st, query, want)
	query.Limit = 1
	requireDocumentSearch(t, st, query, want[:1])
	query.TenantID = "missing"
	requireDocumentSearch(t, st, query, []DocumentSearchHit{})
	query.Limit = 21
	hits, err := st.SearchDocumentChunks(context.Background(), query)
	assertDocumentSearchError(t, hits, err, ErrInvalidInput)
	if !reflect.DeepEqual(before, documentSearchSnapshot(t, st)) {
		t.Fatal("search changed business data or migrations")
	}
}

func TestIntegrationDocumentSearchConcurrentSnapshots(t *testing.T) {
	st, _ := documentStore(t)
	a := documentParams(t, "private-old-first\nprivate-old-second")
	b := documentParams(t, "private-new-first\nprivate-new-second\nprivate-new-third")
	publishDocument(t, st, a, DocumentCreated, 1)
	wantA := []DocumentSearchHit{documentSearchExpected(a, 0, 0), documentSearchExpected(a, 1, 1)}
	wantB := []DocumentSearchHit{
		documentSearchExpected(b, 0, 0), documentSearchExpected(b, 1, 1), documentSearchExpected(b, 2, 1),
	}
	query := documentSearchParams()
	vector := slices.Clone(query.Embedding)
	start := make(chan struct{})
	errs := make(chan error, 5)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for revision := int64(1); revision <= 30; revision++ {
			p := a
			if revision%2 == 1 {
				p = b
			}
			p.ExpectedRevision = revision
			// 第一次发布新版本，随后只恢复已有版本，覆盖两种真实写入路径。
			if revision > 1 {
				p.Version = nil
			}
			if _, err := st.PublishDocumentVersion(context.Background(), p); err != nil {
				errs <- err
				return
			}
		}
	}()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 40 {
				hits, err := st.SearchDocumentChunks(context.Background(), query)
				if err != nil {
					errs <- err
					return
				}
				if !reflect.DeepEqual(hits, wantA) && !reflect.DeepEqual(hits, wantB) {
					errs <- errors.New("search returned a partial or mixed-version snapshot")
					return
				}
			}
		}()
	}
	close(start)
	// 收齐所有 goroutine 后再报告失败，保证测试清理时连接池不再被使用。
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if !slices.Equal(query.Embedding, vector) {
		t.Fatal("concurrent queries mutated shared input")
	}
	requireDocumentSearch(t, st, query, wantA)
}

func TestIntegrationDocumentSearchDatabaseFailures(t *testing.T) {
	t.Run("missing tables without migration", func(t *testing.T) {
		st, _ := newIntegrationStore(t)
		hits, err := st.SearchDocumentChunks(context.Background(), documentSearchParams())
		assertDocumentSearchError(t, hits, err, nil)
		requireDocumentSQLState(t, err, "42P01")
		for _, table := range []string{"schema_migrations", "documents", "document_versions", "chunks"} {
			if tableExistsIn(t, st, table) {
				t.Fatal("search unexpectedly created a table")
			}
		}
	})
	t.Run("closed pool", func(t *testing.T) {
		st, _ := documentStore(t)
		st.Close()
		hits, err := st.SearchDocumentChunks(context.Background(), documentSearchParams())
		assertDocumentSearchError(t, hits, err, nil)
	})
	t.Run("nonfinite distance after valid row", func(t *testing.T) {
		st, _ := documentStore(t)
		p := documentParams(t, "private-valid\nprivate-zero")
		publishDocument(t, st, p, DocumentCreated, 1)
		// 绕过发布校验，注入零向量；pgvector 的余弦距离为 NaN，排在正常行后面。
		if _, err := st.pool.Exec(context.Background(), `update chunks set embedding=$1::real[]::public.vector
			where sequence=2`, make([]float32, documentDimensions)); err != nil {
			t.Fatal("cannot inject zero-vector fixture")
		}
		query := documentSearchParams()
		query.Limit = 1
		requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(p, 0, 0)})
		query.Limit = 2
		hits, err := st.SearchDocumentChunks(context.Background(), query)
		assertDocumentSearchError(t, hits, err, nil)
		if !strings.Contains(err.Error(), "validate document search distance") {
			t.Fatal("probe did not reach distance validation")
		}
	})
	t.Run("scan failure after valid row", func(t *testing.T) {
		st, _ := documentStore(t)
		p := documentParams(t, "private-valid\nprivate-invalid")
		publishDocument(t, st, p, DocumentCreated, 1)
		// 只放宽测试表的非空约束，使第二行无法扫描到 string；第一行仍完整可读。
		mustExec(t, st, `alter table chunks alter column content drop not null;
			update chunks set content=null where sequence=2`)
		query := documentSearchParams()
		query.Limit = 1
		requireDocumentSearch(t, st, query, []DocumentSearchHit{documentSearchExpected(p, 0, 0)})
		query.Limit = 2
		hits, err := st.SearchDocumentChunks(context.Background(), query)
		assertDocumentSearchError(t, hits, err, nil)
		var scanErr pgx.ScanArgError
		if !errors.As(err, &scanErr) || scanErr.FieldName != "content" {
			t.Fatal("search did not preserve the scan error")
		}
	})
	t.Run("server error retains cause but hides data", func(t *testing.T) {
		st, _ := documentStore(t)
		p := documentParams(t, "private-body")
		publishDocument(t, st, p, DocumentCreated, 1)
		// 同名视图模拟读取期间的数据库异常，不给生产查询添加测试注入点。
		mustExec(t, st, `alter table chunks rename to search_chunks_fixture;
			create function search_fail_distance() returns public.vector language plpgsql as $$
			begin raise exception 'private-body private-vector postgres://private-dsn' using errcode='22000'; end $$;
			create view chunks as select tenant_id,document_id,version_id,sequence,heading_path,
				start_byte,end_byte,start_line,end_line,content,search_fail_distance() as embedding
			from search_chunks_fixture`)
		hits, err := st.SearchDocumentChunks(context.Background(), documentSearchParams())
		assertDocumentSearchError(t, hits, err, nil)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "22000" || !strings.Contains(pgErr.Message, "private-body") {
			t.Fatal("search did not preserve the injected PostgreSQL cause")
		}
	})
}

func TestIntegrationDocumentSearchCancellationAndRecovery(t *testing.T) {
	for _, mode := range []string{"cancel", "request timeout", "store timeout"} {
		t.Run(mode, func(t *testing.T) {
			st, _ := documentStore(t)
			p := documentParams(t, "private-content")
			publishDocument(t, st, p, DocumentCreated, 1)
			before := documentSearchSnapshot(t, st)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			holder, err := st.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Release()
			tx, err := holder.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, "lock table chunks in access exclusive mode"); err != nil {
				t.Fatal(err)
			}
			reader := &Store{pool: st.pool, timeout: 5 * time.Second}
			timeout := 5 * time.Second
			if mode == "store timeout" {
				reader.timeout = time.Second
			} else if mode == "request timeout" {
				timeout = time.Second
			}
			requestCtx, stop := context.WithTimeout(ctx, timeout)
			done := make(chan error, 1)
			completed := make(chan struct{})
			var hits []DocumentSearchHit
			go func() {
				defer close(completed)
				var err error
				hits, err = reader.SearchDocumentChunks(requestCtx, documentSearchParams())
				done <- err
			}()
			defer func() {
				stop()
				<-completed
			}()
			// 先观察真实锁等待，再取消；避免靠 Sleep 猜测查询是否已经到达数据库。
			waitForQueryLock(t, ctx, holder.Conn(), "chunks", done)
			want := context.DeadlineExceeded
			if mode == "cancel" {
				stop()
				want = context.Canceled
			}
			select {
			case err := <-done:
				assertDocumentSearchError(t, hits, err, want)
			case <-ctx.Done():
				t.Fatal("blocked search did not terminate")
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			requireDocumentSearch(t, reader, documentSearchParams(), []DocumentSearchHit{documentSearchExpected(p, 0, 0)})
			if !reflect.DeepEqual(before, documentSearchSnapshot(t, st)) {
				t.Fatal("failed or recovered search changed data")
			}
		})
	}
}
