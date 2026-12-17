package store

// 使用真实 PostgreSQL/pgvector 和确定性向量。所有对象仅在独立测试 schema，
// 不调用 Ollama，不在开发库创建文档或修改全局扩展。
import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func documentStore(t *testing.T) (*Store, string) {
	t.Helper()
	st, schema := newIntegrationStore(t)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st, schema
}

func publishDocument(t *testing.T, st *Store, p PublishDocumentParams, status DocumentPublishStatus, revision int64) DocumentPublishResult {
	t.Helper()
	result, err := st.PublishDocumentVersion(context.Background(), p)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if result.Status != status || result.Revision != revision || result.VersionID != p.VersionID || result.ChunkCount < 1 {
		t.Fatalf("unexpected publication summary: %#v", result)
	}
	return result
}

func documentState(t *testing.T, st *Store, p PublishDocumentParams) DocumentImportState {
	t.Helper()
	state, err := st.GetDocumentImportState(context.Background(), p.TenantID, p.DocumentID, p.VersionID)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// 比较完整行快照（包含时间和向量），错误只输出固定诊断，不打印数据。
func documentSnapshot(t *testing.T, st *Store, includeParent bool) string {
	t.Helper()
	var result string
	err := st.pool.QueryRow(context.Background(), `
		select jsonb_build_object(
		  'documents',case when $1 then
		    (select coalesce(jsonb_agg(to_jsonb(d) order by tenant_id,id),'[]') from documents d)
		    else '[]'::jsonb end,
		  'versions',(select coalesce(jsonb_agg(to_jsonb(v) order by tenant_id,document_id,id),'[]') from document_versions v),
		  'chunks',(select coalesce(jsonb_agg(to_jsonb(c) order by tenant_id,document_id,version_id,sequence),'[]') from chunks c)
		)::text`, includeParent).Scan(&result)
	if err != nil {
		t.Fatal("cannot read document snapshot")
	}
	return result
}

func TestIntegrationDocumentPublicationLifecycle(t *testing.T) {
	st, schema := documentStore(t)
	a := documentParams(t, "# 标题\r\n正文")
	a.Version.Chunks[0].HeadingPath = []string{"标题"}
	a.Version.Chunks[1].HeadingPath = []string{"标题"}
	if got := documentState(t, st, a); got != (DocumentImportState{}) {
		t.Fatalf("missing state = %#v", got)
	}
	result := publishDocument(t, st, a, DocumentCreated, 1)
	if result.ChunkCount != 2 {
		t.Fatal("wrong chunk count")
	}
	if got := documentState(t, st, a); got != (DocumentImportState{1, a.VersionID, 2, true, 2}) {
		t.Fatalf("state = %#v", got)
	}

	// 原文、元数据、向量、顺序与位置必须完整往返，不只检查记录数。
	var content, fileHash, model, digest string
	var dimensions int
	err := st.pool.QueryRow(context.Background(), `select content,file_hash,embedding_model,embedding_digest,embedding_dimensions
		from document_versions where tenant_id=$1 and document_id=$2 and id=$3`,
		a.TenantID, a.DocumentID, a.VersionID).Scan(&content, &fileHash, &model, &digest, &dimensions)
	if err != nil || content != a.Version.Content || fileHash != a.Version.Key.FileHash || model != a.Version.Key.EmbeddingModel ||
		digest != a.Version.Key.EmbeddingDigest || dimensions != 1024 {
		t.Fatal("version round trip mismatch")
	}
	rows, err := st.pool.Query(context.Background(), `select sequence,heading_path,start_byte,end_byte,start_line,end_line,content,embedding::real[]
		from chunks where tenant_id=$1 and document_id=$2 and version_id=$3 order by sequence`, a.TenantID, a.DocumentID, a.VersionID)
	if err != nil {
		t.Fatal("cannot read chunks")
	}
	var chunks []DocumentChunk
	for rows.Next() {
		var c DocumentChunk
		if err := rows.Scan(&c.Sequence, &c.HeadingPath, &c.StartByte, &c.EndByte, &c.StartLine, &c.EndLine, &c.Content, &c.Embedding); err != nil {
			rows.Close()
			t.Fatal("cannot scan chunks")
		}
		chunks = append(chunks, c)
	}
	rows.Close()
	if rows.Err() != nil || !reflect.DeepEqual(chunks, a.Version.Chunks) {
		t.Fatal("chunk round trip mismatch")
	}

	before := documentSnapshot(t, st, true)
	// 同版本不同向量也不能重写已发布内容；版本身份以固定来源契约为准。
	a.Version.Chunks[0].Embedding[0] = 2
	publishDocument(t, st, a, DocumentUnchanged, 1)
	if documentSnapshot(t, st, true) != before {
		t.Fatal("unchanged publication wrote data")
	}
	replay := a
	replay.Version = nil
	publishDocument(t, st, replay, DocumentUnchanged, 1)
	if documentSnapshot(t, st, true) != before {
		t.Fatal("nil-data replay wrote data")
	}

	b := documentParams(t, "second version")
	b.ExpectedRevision = 1
	publishDocument(t, st, b, DocumentUpdated, 2)
	if got := documentState(t, st, a); got != (DocumentImportState{2, b.VersionID, 1, true, 2}) {
		t.Fatalf("historical state = %#v", got)
	}
	children := documentSnapshot(t, st, false)
	replay.ExpectedRevision = 2
	publishDocument(t, st, replay, DocumentReactivated, 3)
	if documentSnapshot(t, st, false) != children {
		t.Fatal("reactivation rewrote immutable version/chunks")
	}

	// A -> B -> A 后，旧 revision=1 的写入仍必须失败。
	c := documentParams(t, "third version")
	c.ExpectedRevision = 1
	before = documentSnapshot(t, st, true)
	if result, err := st.PublishDocumentVersion(context.Background(), c); !errors.Is(err, ErrDocumentConflict) || result != (DocumentPublishResult{}) {
		t.Fatalf("ABA: %v", err)
	}
	if documentSnapshot(t, st, true) != before {
		t.Fatal("conflict wrote data")
	}
	c.ExpectedRevision = 3
	publishDocument(t, st, c, DocumentUpdated, 4)

	// 重新建立连接池后历史数据仍在；不是进程内缓存。
	st.Close()
	reopened, err := Open(context.Background(), Config{DSN: dsnWithSchema(t, integrationDSN(t), schema), Timeout: time.Second * 5, MaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := documentState(t, reopened, a); got != (DocumentImportState{4, c.VersionID, 1, true, 2}) {
		t.Fatalf("reopen state = %#v", got)
	}
}

func TestIntegrationDocumentPublicationTenantAndMissing(t *testing.T) {
	st, _ := documentStore(t)
	a := documentParams(t, "one")
	publishDocument(t, st, a, DocumentCreated, 1)
	other := a
	other.TenantID = "tenant-b"
	other.Version = nil
	if got := documentState(t, st, other); got != (DocumentImportState{}) {
		t.Fatal("cross-tenant read leaked existence")
	}
	before := documentSnapshot(t, st, true)
	if _, err := st.PublishDocumentVersion(context.Background(), other); !errors.Is(err, ErrDocumentVersionMissing) {
		t.Fatalf("cross-tenant reuse: %v", err)
	}
	other.TenantID = a.TenantID
	other.DocumentID = "other-guide"
	if got := documentState(t, st, other); got != (DocumentImportState{}) {
		t.Fatal("cross-document read leaked candidate")
	}
	if _, err := st.PublishDocumentVersion(context.Background(), other); !errors.Is(err, ErrDocumentVersionMissing) {
		t.Fatalf("cross-document reuse: %v", err)
	}
	other.ExpectedRevision = 1
	if _, err := st.PublishDocumentVersion(context.Background(), other); !errors.Is(err, ErrDocumentConflict) {
		t.Fatalf("missing expected document: %v", err)
	}
	if documentSnapshot(t, st, true) != before {
		t.Fatal("missing publication wrote data")
	}
	other.ExpectedRevision = 0
	other.Version = a.Version
	publishDocument(t, st, other, DocumentCreated, 1)
	other.DocumentID = a.DocumentID
	other.TenantID = "tenant-b"
	publishDocument(t, st, other, DocumentCreated, 1)
	changed := documentParams(t, "new")
	changed.ExpectedRevision = 1
	publishDocument(t, st, changed, DocumentUpdated, 2)
	if got := documentState(t, st, other); got.CurrentVersionID != a.VersionID || got.Revision != 1 {
		t.Fatal("cross-tenant write")
	}
}

func TestIntegrationDocumentPublicationConcurrent(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, same := range []bool{false, true} {
			name := "new"
			if existing {
				name = "existing"
			}
			if same {
				name += "/same"
			} else {
				name += "/different"
			}
			t.Run(name, func(t *testing.T) {
				st, _ := documentStore(t)
				a := documentParams(t, "A")
				b := documentParams(t, "B")
				if existing {
					publishDocument(t, st, documentParams(t, "original"), DocumentCreated, 1)
					a.ExpectedRevision, b.ExpectedRevision = 1, 1
				}
				if same {
					b = a
				}
				type outcome struct {
					result DocumentPublishResult
					err    error
				}
				results := make(chan outcome, 2)
				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, p := range []PublishDocumentParams{a, b} {
					wg.Add(1)
					go func(p PublishDocumentParams) {
						defer wg.Done()
						<-start
						result, err := st.PublishDocumentVersion(context.Background(), p)
						results <- outcome{result, err}
					}(p)
				}
				close(start)
				wg.Wait()
				close(results)
				writes, unchanged, conflicts := 0, 0, 0
				want := DocumentCreated
				if existing {
					want = DocumentUpdated
				}
				for got := range results {
					switch {
					case errors.Is(got.err, ErrDocumentConflict):
						conflicts++
					case got.err != nil:
						t.Fatalf("concurrent publish: %v", got.err)
					case got.result.Status == want:
						writes++
					case got.result.Status == DocumentUnchanged:
						unchanged++
					default:
						t.Fatalf("unexpected status %s", got.result.Status)
					}
				}
				if writes != 1 || (same && (unchanged != 1 || conflicts != 0)) || (!same && (unchanged != 0 || conflicts != 1)) {
					t.Fatalf("writes/unchanged/conflicts = %d/%d/%d", writes, unchanged, conflicts)
				}
				var versions, chunks int
				if err := st.pool.QueryRow(context.Background(), `select (select count(*) from document_versions),(select count(*) from chunks)`).Scan(&versions, &chunks); err != nil {
					t.Fatal("count failed")
				}
				wantCount := 1
				if existing {
					wantCount = 2
				}
				if versions != wantCount || chunks != wantCount {
					t.Fatal("concurrent publication left extra/partial data")
				}
			})
		}
	}
}

func TestIntegrationDocumentPublicationRollback(t *testing.T) {
	for _, atCommit := range []bool{false, true} {
		name := "chunk_write"
		if atCommit {
			name = "deferred_commit"
		}
		for _, existing := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/new", true: "/existing"}[existing], func(t *testing.T) {
				st, _ := documentStore(t)
				p := documentParams(t, "one\ntwo")
				if existing {
					publishDocument(t, st, documentParams(t, "old"), DocumentCreated, 1)
					p.ExpectedRevision = 1
				}
				before := documentSnapshot(t, st, true)
				// 仅测试 schema 内安装故障触发器，错误带敏感标记以核对脱敏。
				if atCommit {
					mustExec(t, st, `create function reject_document_commit() returns trigger language plpgsql as $$
						begin raise exception 'secret body and title' using errcode='23514'; end $$;
						create constraint trigger reject_document_commit after insert on document_versions
						deferrable initially deferred for each row execute function reject_document_commit()`)
				} else {
					mustExec(t, st, `create function reject_document_chunk() returns trigger language plpgsql as $$
						begin if new.sequence=2 then raise exception 'secret body and title' using errcode='23514'; end if; return new; end $$;
						create trigger reject_document_chunk before insert on chunks for each row execute function reject_document_chunk()`)
				}
				result, err := st.PublishDocumentVersion(context.Background(), p)
				var pgErr *pgconn.PgError
				if result != (DocumentPublishResult{}) || !errors.As(err, &pgErr) || pgErr.Code != "23514" || errors.Is(err, ErrDocumentCommitUnknown) {
					t.Fatalf("failure classification: %v", err)
				}
				if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "secret") {
					t.Fatal("leaked PostgreSQL message")
				}
				if documentSnapshot(t, st, true) != before {
					t.Fatal("failed publication left partial changes")
				}
			})
		}
	}
}

// 同一故障池的所有连接共用计数器，重连后重复提交也必须被发现。
type commitProbe struct {
	sent, confirmed atomic.Int32
}

func (p *commitProbe) exactlyOnce() bool {
	return p.sent.Load() == 1 && p.confirmed.Load() == 1
}

func TestCommitProbeCounts(t *testing.T) {
	for _, counts := range [][2]int32{{0, 0}, {1, 0}, {1, 1}, {2, 1}, {1, 2}, {2, 2}} {
		var p commitProbe
		p.sent.Add(counts[0])
		p.confirmed.Add(counts[1])
		if p.exactlyOnce() != (counts == [2]int32{1, 1}) {
			t.Fatal("未识别缺失或重复提交")
		}
	}
}

// 只在测试连接上丢弃 COMMIT 响应：服务器真实提交后读到 CommandComplete，
// 但给 pgx 返回 EOF，复现“提交已生效、客户端无法确认”，不修改生产代码。
type documentLostCommitConn struct {
	net.Conn
	pending  atomic.Bool
	observed *commitProbe
}

func (c *documentLostCommitConn) Write(data []byte) (int, error) {
	var commits int32
	for remaining := data; len(remaining) >= 5; {
		length := int(binary.BigEndian.Uint32(remaining[1:5]))
		if length < 4 || length+1 > len(remaining) {
			break
		}
		if remaining[0] == 'Q' && string(remaining[5:length+1]) == "commit\x00" {
			commits++
		}
		remaining = remaining[length+1:]
	}
	n, err := c.Conn.Write(data)
	if commits > 0 && err == nil && n == len(data) {
		c.observed.sent.Add(commits)
		c.pending.Store(true)
	}
	return n, err
}

func (c *documentLostCommitConn) Read(data []byte) (int, error) {
	if !c.pending.CompareAndSwap(true, false) {
		return c.Conn.Read(data)
	}
	// 消费完整响应直到 ReadyForQuery，再断开连接；不会把成功字节交给 pgx。
	for {
		var header [5]byte
		if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
			return 0, err
		}
		length := int(binary.BigEndian.Uint32(header[1:]))
		if length < 4 || length > 1<<20 {
			return 0, errors.New("invalid test protocol frame")
		}
		body := make([]byte, length-4)
		if _, err := io.ReadFull(c.Conn, body); err != nil {
			return 0, err
		}
		if header[0] == 'C' && string(body) == "COMMIT\x00" {
			c.observed.confirmed.Add(1)
		}
		if header[0] == 'Z' {
			_ = c.Conn.Close()
			return 0, io.EOF
		}
	}
}

func TestIntegrationDocumentPublicationLostCommitResponse(t *testing.T) {
	st, schema := documentStore(t)
	cfg, err := pgxpool.ParseConfig(dsnWithSchema(t, integrationDSN(t), schema))
	if err != nil {
		t.Fatal("cannot configure test pool")
	}
	// 协议故障注入只适用于本机无 TLS 连接；这不是生产连接配置。
	cfg.ConnConfig.TLSConfig = nil
	cfg.ConnConfig.Fallbacks = nil
	var observed commitProbe
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &documentLostCommitConn{Conn: conn, observed: &observed}, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal("cannot create fault pool")
	}
	fault := &Store{pool: pool, timeout: 5 * time.Second}
	defer fault.Close()
	p := documentParams(t, "committed despite missing acknowledgement")
	result, err := fault.PublishDocumentVersion(context.Background(), p)
	if !observed.exactlyOnce() {
		t.Fatal("目标 COMMIT 和成功帧必须各一次")
	}
	if !errors.Is(err, ErrDocumentCommitUnknown) || result != (DocumentPublishResult{}) {
		t.Fatalf("lost commit response: %v", err)
	}
	if got := documentState(t, st, p); got.CurrentVersionID != p.VersionID || got.Revision != 1 || !got.CandidateExists {
		t.Fatal("committed version was not visible")
	}
	before := documentSnapshot(t, st, true)
	p.Version = nil
	publishDocument(t, st, p, DocumentUnchanged, 1)
	if documentSnapshot(t, st, true) != before {
		t.Fatal("explicit retry duplicated committed data")
	}
}

func TestIntegrationDocumentPublicationTimeoutAndRecovery(t *testing.T) {
	st, _ := documentStore(t)
	a := documentParams(t, "old")
	publishDocument(t, st, a, DocumentCreated, 1)
	p := documentParams(t, "new")
	p.ExpectedRevision = 1
	_, holder := documentTestTx(t, st)
	if _, err := holder.Exec(context.Background(), `select id from documents where tenant_id=$1 and id=$2 for update`, p.TenantID, p.DocumentID); err != nil {
		t.Fatal("cannot hold row lock")
	}
	short := &Store{pool: st.pool, timeout: 100 * time.Millisecond}
	before := documentSnapshot(t, st, true)
	result, err := short.PublishDocumentVersion(context.Background(), p)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDocumentCommitUnknown) || result != (DocumentPublishResult{}) {
		t.Fatalf("lock timeout: %v", err)
	}
	if err := holder.Rollback(context.Background()); err != nil {
		t.Fatal("cannot release lock")
	}
	if documentSnapshot(t, st, true) != before {
		t.Fatal("lock timeout wrote data")
	}
	publishDocument(t, st, p, DocumentUpdated, 2)
	// 已取消的发布/查询必须保留分类，且不能发布第三版本。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p = documentParams(t, "third")
	p.ExpectedRevision = 2
	if _, err := st.PublishDocumentVersion(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel publish: %v", err)
	}
	if _, err := st.GetDocumentImportState(ctx, p.TenantID, p.DocumentID, p.VersionID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel query: %v", err)
	}
	if got := documentState(t, st, p); got.CandidateExists || got.Revision != 2 {
		t.Fatal("canceled publication changed state")
	}
}

func TestIntegrationDocumentPublicationRevisionLimit(t *testing.T) {
	st, _ := documentStore(t)
	a := documentParams(t, "old")
	publishDocument(t, st, a, DocumentCreated, 1)
	if _, err := st.pool.Exec(context.Background(), `update documents set revision=$1`, int64(math.MaxInt64)); err != nil {
		t.Fatal("cannot set boundary")
	}
	publishDocument(t, st, a, DocumentUnchanged, math.MaxInt64)
	b := documentParams(t, "new")
	b.ExpectedRevision = math.MaxInt64
	before := documentSnapshot(t, st, true)
	if _, err := st.PublishDocumentVersion(context.Background(), b); !errors.Is(err, ErrDocumentRevisionLimit) {
		t.Fatalf("revision overflow: %v", err)
	}
	if documentSnapshot(t, st, true) != before {
		t.Fatal("revision overflow wrote data")
	}
}

func TestIntegrationDocumentStateSnapshot(t *testing.T) {
	st, _ := documentStore(t)
	a, b := documentParams(t, "one"), documentParams(t, "two\nlines")
	publishDocument(t, st, a, DocumentCreated, 1)
	b.ExpectedRevision = 1
	publishDocument(t, st, b, DocumentUpdated, 2)
	a.Version, b.Version = nil, nil
	done := make(chan error, 1)
	go func() {
		for revision := int64(2); revision < 32; revision++ {
			p := a
			if revision%2 == 1 {
				p = b
			}
			p.ExpectedRevision = revision
			if _, err := st.PublishDocumentVersion(context.Background(), p); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	// 不在写 goroutine 运行期间 Fatal，保证退出前收齐结果并释放连接。
	for range 80 {
		state, err := st.GetDocumentImportState(context.Background(), a.TenantID, a.DocumentID, a.VersionID)
		if err != nil {
			t.Error(err)
			break
		}
		wantVersion, wantCount := b.VersionID, 2
		if state.Revision%2 == 1 {
			wantVersion, wantCount = a.VersionID, 1
		}
		if state.CurrentVersionID != wantVersion || state.CurrentChunkCount != wantCount || !state.CandidateExists || state.CandidateChunkCount != 1 {
			t.Error("mixed-snapshot state")
			break
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationDocumentPublicationBatchLimit(t *testing.T) {
	st, _ := documentStore(t)
	p := documentParams(t, strings.Repeat(strings.Repeat("x", 2047)+"\n", 512))
	result := publishDocument(t, st, p, DocumentCreated, 1)
	var count, minSequence, maxSequence, invalidDimensions int
	err := st.pool.QueryRow(context.Background(), `select count(*),min(sequence),max(sequence),
		count(*) filter (where public.vector_dims(embedding)<>1024) from chunks
		where tenant_id=$1 and document_id=$2 and version_id=$3`, p.TenantID, p.DocumentID, p.VersionID).
		Scan(&count, &minSequence, &maxSequence, &invalidDimensions)
	if err != nil || result.ChunkCount != 512 || count != 512 || minSequence != 1 || maxSequence != 512 || invalidDimensions != 0 {
		t.Fatal("maximum-size publication is incomplete")
	}
}

func TestIntegrationDocumentClosedPool(t *testing.T) {
	st, _ := documentStore(t)
	st.Close()
	p := documentParams(t, "content")
	if result, err := st.PublishDocumentVersion(context.Background(), p); err == nil || errors.Is(err, ErrDocumentCommitUnknown) || result != (DocumentPublishResult{}) {
		t.Fatalf("closed pool publish: %v", err)
	}
	if state, err := st.GetDocumentImportState(context.Background(), p.TenantID, p.DocumentID, p.VersionID); err == nil || state != (DocumentImportState{}) {
		t.Fatalf("closed pool query: %v", err)
	}
}

func TestIntegrationDocumentHistoricalConflictAndMissingData(t *testing.T) {
	st, _ := documentStore(t)
	a, b := documentParams(t, "a"), documentParams(t, "b")
	publishDocument(t, st, a, DocumentCreated, 1)
	b.ExpectedRevision = 1
	publishDocument(t, st, b, DocumentUpdated, 2)
	a.ExpectedRevision = 1
	a.Version = nil
	before := documentSnapshot(t, st, true)
	if _, err := st.PublishDocumentVersion(context.Background(), a); !errors.Is(err, ErrDocumentConflict) {
		t.Fatalf("stale history: %v", err)
	}
	missing := documentParams(t, "missing")
	missing.ExpectedRevision = 2
	missing.Version = nil
	if _, err := st.PublishDocumentVersion(context.Background(), missing); !errors.Is(err, ErrDocumentVersionMissing) {
		t.Fatalf("missing data: %v", err)
	}
	if documentSnapshot(t, st, true) != before {
		t.Fatal("failed history/missing-data publication wrote data")
	}
	a.ExpectedRevision = 2
	results := make(chan DocumentPublishResult, 2)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			result, err := st.PublishDocumentVersion(context.Background(), a)
			results <- result
			errs <- err
		}()
	}
	close(start)
	statuses := map[DocumentPublishStatus]int{}
	for range 2 {
		result := <-results
		err := <-errs
		if err != nil {
			t.Error(err)
		}
		statuses[result.Status]++
	}
	if statuses[DocumentReactivated] != 1 || statuses[DocumentUnchanged] != 1 || len(statuses) != 2 {
		t.Fatalf("historical race statuses = %v", statuses)
	}
}
