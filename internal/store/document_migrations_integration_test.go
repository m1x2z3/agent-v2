package store

import (
	"context"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const documentTestDigest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"

func documentMigrationStore(t *testing.T) *Store {
	t.Helper()
	st, _ := newIntegrationStore(t)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func documentTestTx(t *testing.T, st *Store) (context.Context, pgx.Tx) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal("cannot begin document schema test")
	}
	t.Cleanup(func() {
		// 即使用例取消或失败，也必须在有限时间内清理自己的事务。
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error("cannot rollback document schema test")
		}
	})
	return ctx, tx
}

func requireDocumentSQLState(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected PostgreSQL SQLSTATE %s, got error type %T", code, err)
	}
	if pgErr.Code != code {
		t.Fatalf("SQLSTATE = %s, want %s", pgErr.Code, code)
	}
}

// seedDocumentSchema 仅为约束测试生成完整夹具，不实现业务发布或复用流程。
func seedDocumentSchema(t *testing.T, st *Store, tenant, document, version string) {
	t.Helper()
	ctx, tx := documentTestTx(t, st)
	if _, err := tx.Exec(ctx, `insert into documents (tenant_id, id, current_version_id)
		values ($1,$2,$3)`, tenant, document, version); err != nil {
		t.Fatal("cannot insert document fixture")
	}
	if _, err := tx.Exec(ctx, `insert into document_versions
		(tenant_id, document_id, id, format, content, file_hash, chunking_strategy,
		 embedding_model, embedding_digest, embedding_dimensions, chunk_count)
		values ($1,$2,$3,'text','x',$4,'markdown-text-v1','bge-m3:latest',$5,1024,1)`,
		tenant, document, version, strings.Repeat("d", 64), documentTestDigest); err != nil {
		t.Fatal("cannot insert version fixture")
	}
	vector := make([]float32, 1024)
	vector[0] = 1
	if _, err := tx.Exec(ctx, `insert into chunks
		(tenant_id, document_id, version_id, sequence, start_byte, end_byte,
		 start_line, end_line, content, embedding)
		values ($1,$2,$3,1,0,1,1,1,'x',$4::real[]::public.vector)`,
		tenant, document, version, vector); err != nil {
		t.Fatal("cannot insert chunk fixture")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("complete document fixture could not commit")
	}
}

func TestIntegrationDocumentSchemaRoundTrip(t *testing.T) {
	st := documentMigrationStore(t)
	version := strings.Repeat("a", 64)
	// 相同文档及版本 ID 可以存在于不同租户，各自有独立的数据和外键。
	seedDocumentSchema(t, st, "tenant-a", "doc-a", version)
	seedDocumentSchema(t, st, "tenant-b", "doc-a", version)
	var count int
	if err := st.pool.QueryRow(context.Background(), `select count(*) from documents`).Scan(&count); err != nil || count != 2 {
		t.Fatal("identical document IDs were not independent across tenants")
	}
	var revision int64
	var current, content string
	var heading []string
	var vector []float32
	var created, updated time.Time
	if err := st.pool.QueryRow(context.Background(), `select d.revision, d.current_version_id,
		d.created_at, d.updated_at, c.content, c.heading_path, c.embedding::real[]
		from documents d join chunks c on c.tenant_id=d.tenant_id and c.document_id=d.id
		and c.version_id=d.current_version_id where d.tenant_id=$1 and d.id=$2`,
		"tenant-a", "doc-a").Scan(&revision, &current, &created, &updated, &content, &heading, &vector); err != nil {
		t.Fatal("cannot read document fixture")
	}
	want := make([]float32, 1024)
	want[0] = 1
	if revision != 1 || current != version || created.IsZero() || updated.Before(created) ||
		content != "x" || len(heading) != 0 || !reflect.DeepEqual(vector, want) {
		t.Fatal("document defaults or 1024-dimensional round trip mismatch")
	}
}

func TestIntegrationDocumentCurrentVersionIsDeferred(t *testing.T) {
	st := documentMigrationStore(t)
	ctx, tx := documentTestTx(t, st)
	// INSERT 本身必须成功，直到 COMMIT 才因缺少版本失败，证明不是立即外键。
	if _, err := tx.Exec(ctx, `insert into documents (tenant_id,id,current_version_id)
		values ('tenant-a','unfinished',$1)`, strings.Repeat("a", 64)); err != nil {
		t.Fatal("current version foreign key was checked before commit")
	}
	requireDocumentSQLState(t, tx.Commit(ctx), "23503")
	var count int
	if err := st.pool.QueryRow(ctx, `select count(*) from documents where id='unfinished'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed commit left an unfinished document")
	}
}

func TestIntegrationDocumentSchemaConstraints(t *testing.T) {
	st := documentMigrationStore(t)
	seedDocumentSchema(t, st, "tenant-a", "doc-a", strings.Repeat("a", 64))
	seedDocumentSchema(t, st, "tenant-b", "doc-a", strings.Repeat("b", 64))
	seedDocumentSchema(t, st, "tenant-a", "doc-b", strings.Repeat("c", 64))
	// 每个修改在独立事务中回滚，SQLSTATE 必须匹配，不能把拼写或连接错误误算成拒绝成功。
	for _, tc := range []struct {
		name, table, assignment, code string
		value                         any
	}{
		{"blank tenant", "documents", "tenant_id=$1", "23514", " "},
		{"invalid document id", "documents", "id=$1", "23514", "bad/id"},
		{"long document id", "documents", "id=$1", "23514", strings.Repeat("a", 129)},
		{"null active version", "documents", "current_version_id=$1", "23502", nil},
		{"invalid active version", "documents", "current_version_id=$1", "23514", "short"},
		{"zero revision", "documents", "revision=$1", "23514", 0},
		{"negative revision", "documents", "revision=$1", "23514", -1},
		{"cross tenant active version", "documents", "current_version_id=$1", "23503", strings.Repeat("b", 64)},
		{"cross document active version", "documents", "current_version_id=$1", "23503", strings.Repeat("c", 64)},
		{"missing active version", "documents", "current_version_id=$1", "23503", strings.Repeat("f", 64)},
		{"invalid version id", "document_versions", "id=$1", "23514", "short"},
		{"missing parent tenant", "document_versions", "tenant_id=$1", "23503", "missing"},
		{"invalid format", "document_versions", "format=$1", "23514", "pdf"},
		{"blank original", "document_versions", "content=$1", "23514", " \n\t"},
		{"oversized original", "document_versions", "content=$1", "23514", strings.Repeat("x", (1<<20)+1)},
		{"invalid hash", "document_versions", "file_hash=$1", "23514", "short"},
		{"blank strategy", "document_versions", "chunking_strategy=$1", "23514", ""},
		{"blank model", "document_versions", "embedding_model=$1", "23514", ""},
		{"invalid digest", "document_versions", "embedding_digest=$1", "23514", strings.Repeat("g", 64)},
		{"wrong dimensions metadata", "document_versions", "embedding_dimensions=$1", "23514", 768},
		{"zero chunk count", "document_versions", "chunk_count=$1", "23514", 0},
		{"excess chunk count", "document_versions", "chunk_count=$1", "23514", 513},
		{"cross tenant chunk", "chunks", "tenant_id=$1", "23503", "tenant-b"},
		{"cross document chunk", "chunks", "document_id=$1", "23503", "doc-b"},
		{"missing version chunk", "chunks", "version_id=$1", "23503", strings.Repeat("f", 64)},
		{"zero sequence", "chunks", "sequence=$1", "23514", 0},
		{"excess sequence", "chunks", "sequence=$1", "23514", 513},
		{"null heading path", "chunks", "heading_path=$1::text[]", "23502", nil},
		{"null heading element", "chunks", "heading_path=$1::text[]", "23514", "{NULL}"},
		{"excess heading depth", "chunks", "heading_path=$1::text[]", "23514", "{a,b,c,d,e,f,g}"},
		{"negative byte start", "chunks", "start_byte=$1", "23514", -1},
		{"empty byte interval", "chunks", "end_byte=$1", "23514", 0},
		{"byte end exceeds file limit", "chunks", "end_byte=$1", "23514", (1 << 20) + 1},
		{"invalid start line", "chunks", "start_line=$1", "23514", 0},
		{"reversed lines", "chunks", "start_line=$1", "23514", 2},
		{"blank chunk", "chunks", "content=$1", "23514", " "},
		{"mismatched byte length", "chunks", "content=$1", "23514", "xx"},
		{"oversized chunk", "chunks", "content=$1,end_byte=4097", "23514", strings.Repeat("x", 4097)},
		{"null vector", "chunks", "embedding=$1::real[]::public.vector", "23502", nil},
		{"wrong vector dimensions", "chunks", "embedding=$1::real[]::public.vector", "22000", []float32{1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, tx := documentTestTx(t, st)
			key := "document_id"
			if tc.table == "documents" {
				key = "id"
			}
			tag, err := tx.Exec(ctx, "update "+tc.table+" set "+tc.assignment+
				" where tenant_id='tenant-a' and "+key+"='doc-a'", tc.value)
			if err == nil {
				if tag.RowsAffected() != 1 {
					t.Fatal("constraint probe did not update exactly one fixture")
				}
				err = tx.Commit(ctx)
			}
			requireDocumentSQLState(t, err, tc.code)
		})
	}
	for _, table := range []string{"documents", "document_versions", "chunks"} {
		t.Run("duplicate/"+table, func(t *testing.T) {
			ctx, tx := documentTestTx(t, st)
			_, err := tx.Exec(ctx, "insert into "+table+" select * from "+table+" limit 1")
			requireDocumentSQLState(t, err, "23505")
		})
	}
	// Chunk 没有被其他表引用；完整性由第 3 步发布流程保证，只检查有引用的父记录。
	for _, table := range []string{"documents", "document_versions"} {
		t.Run("delete referenced/"+table, func(t *testing.T) {
			ctx, tx := documentTestTx(t, st)
			_, err := tx.Exec(ctx, "delete from "+table+" where tenant_id='tenant-a'")
			if err == nil {
				err = tx.Commit(ctx)
			}
			requireDocumentSQLState(t, err, "23503")
		})
	}
}

func TestIntegrationDocumentSchemaForeignKeyMetadata(t *testing.T) {
	st := documentMigrationStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := st.pool.Query(ctx, `select c.conname, c.condeferrable, c.condeferred,
		c.confdeltype::text from pg_catalog.pg_constraint c
		join pg_catalog.pg_namespace n on n.oid=c.connamespace
		where n.nspname=current_schema() and c.conname in (
			'documents_current_version_fk','document_versions_document_fk','chunks_version_fk')`)
	if err != nil {
		t.Fatal("cannot inspect document foreign keys")
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var name, deleteAction string
		var deferrable, deferred bool
		if err := rows.Scan(&name, &deferrable, &deferred, &deleteAction); err != nil {
			t.Fatal("cannot decode document foreign key metadata")
		}
		wantDeferred := name == "documents_current_version_fk"
		if deferrable != wantDeferred || deferred != wantDeferred || deleteAction != "a" {
			t.Fatal("foreign key deferral or no-action delete policy differs from contract")
		}
		count++
	}
	if rows.Err() != nil || count != 3 {
		t.Fatal("document foreign key metadata is incomplete")
	}
}

func TestIntegrationDocumentSchemaBoundaryValues(t *testing.T) {
	st := documentMigrationStore(t)
	id := strings.Repeat("a", 128)
	seedDocumentSchema(t, st, "tenant-a", id, strings.Repeat("a", 64))
	ctx, tx := documentTestTx(t, st)
	if _, err := tx.Exec(ctx, `update document_versions set content=$1,chunk_count=512`,
		strings.Repeat("x", 1<<20)); err != nil {
		t.Fatal("exact document size/count limits were rejected")
	}
	if _, err := tx.Exec(ctx, `update chunks set sequence=512,heading_path='{a,b,c,d,e,f}',
		start_byte=1044480,end_byte=1048576,start_line=2,end_line=3,content=$1`,
		strings.Repeat("x", 4096)); err != nil {
		t.Fatal("exact chunk limits were rejected")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("valid row-level boundaries could not commit")
	}
}

func documentMigrationFiles(t *testing.T) (string, string) {
	t.Helper()
	core, err := fs.ReadFile(embeddedMigrations, "migrations/0001_core.sql")
	if err != nil {
		t.Fatal(err)
	}
	docs, err := fs.ReadFile(embeddedMigrations, "migrations/0002_documents.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(core), string(docs)
}

func TestIntegrationDocumentMigrationUpgradeAndRollback(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	core, docs := documentMigrationFiles(t)
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(map[string]string{"0001_core.sql": core})); err != nil {
		t.Fatal(err)
	}
	// 在 v1 表中留下真实关联数据，用整行快照检查升级前后内容、时间戳和旧迁移记录均不变。
	mustExec(t, st, `insert into conversations (tenant_id,id,title) values ('t','c','fixture')`)
	mustExec(t, st, `insert into messages (tenant_id,conversation_id,id,sequence,role,content)
		values ('t','c','m',1,'user','fixture')`)
	mustExec(t, st, `insert into agent_runs
		(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,status,model)
		values ('t','r','c','m','req','key','running','fake')`)
	mustExec(t, st, `insert into tool_calls (tenant_id,run_id,id,sequence,tool_name,arguments,output)
		values ('t','r','tc',1,'fake','{}','{}')`)
	snapshot := func() []string {
		t.Helper()
		var result []string
		for _, table := range []string{"conversations", "messages", "agent_runs", "tool_calls", "schema_migrations"} {
			where := ""
			if table == "schema_migrations" {
				where = " where version=1"
			}
			var value string
			if err := st.pool.QueryRow(ctx, "select row_to_json(t)::text from "+table+" t"+where).Scan(&value); err != nil {
				t.Fatal("cannot snapshot v1 rows")
			}
			result = append(result, value)
		}
		return result
	}
	before := snapshot()
	// 只在内存中的迁移副本末尾注入失败，验证三表 DDL 与版本记录一起回滚。
	broken := mapFSOf(map[string]string{
		"0001_core.sql":      core,
		"0002_documents.sql": docs + "\nselect * from missing_document_migration_probe;",
	})
	if err := migrate(ctx, st.pool, st.timeout, broken); err == nil {
		t.Fatal("injected migration failure was ignored")
	}
	for _, table := range []string{"documents", "document_versions", "chunks"} {
		if tableExistsIn(t, st, table) {
			t.Fatalf("failed migration left table %s", table)
		}
	}
	if countMigrations(t, st) != 1 || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("failed migration changed v1 data or recorded v2")
	}
	// 此用例固定验证 v1 -> v2，后续迁移不应改变这里的整行历史快照。
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(map[string]string{
		"0001_core.sql": core, "0002_documents.sql": docs,
	})); err != nil {
		t.Fatal(err)
	}
	if countMigrations(t, st) != 2 || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("successful migration changed v1 data or did not record v2")
	}
}

func TestIntegrationDocumentMigrationExtensionGuard(t *testing.T) {
	core, docs := documentMigrationFiles(t)
	for _, tc := range []struct{ name, from, to string }{
		{"missing extension", "e.extname = 'vector'", "e.extname = 'missing_document_test_extension'"},
		{"wrong version", "e.extversion = '0.8.7'", "e.extversion = '0.0.0'"},
		{"wrong schema", "n.nspname = 'public'", "n.nspname = 'missing_document_test_schema'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := newIntegrationStore(t)
			if strings.Count(docs, tc.from) != 1 {
				t.Fatal("guard injection no longer matches exactly one predicate")
			}
			// 不改 pg_catalog 或真实扩展：只替换内存迁移的匹配条件，单独标注为故障注入。
			files := mapFSOf(map[string]string{
				"0001_core.sql":      core,
				"0002_documents.sql": strings.Replace(docs, tc.from, tc.to, 1),
			})
			err := migrate(context.Background(), st.pool, st.timeout, files)
			if err == nil || err.Error() != "store: migration 0002_documents.sql requires vector 0.8.7 in public" {
				t.Fatal("extension prerequisite did not fail with the controlled diagnostic")
			}
			if countMigrations(t, st) != 1 {
				t.Fatal("extension failure recorded migration v2")
			}
			for _, table := range []string{"documents", "document_versions", "chunks"} {
				if tableExistsIn(t, st, table) {
					t.Fatalf("extension failure created %s", table)
				}
			}
			// 换回实际脚本必须成功，证明没有污染扩展或迁移状态。
			if err := st.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
