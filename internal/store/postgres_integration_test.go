package store

// 真实 PostgreSQL 集成测试：仅当 DATABASE_TEST_URL 非空时运行。
//
// 为避免误删开发数据：
//   - 只接受回环地址；
//   - 每个测试使用唯一 schema，所有对象落在该 schema；
//   - 结束时只 DROP 该 schema，不触碰 public。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// integrationDSN 返回经回环校验的测试连接串；未设置时跳过。
func integrationDSN(t *testing.T) string {
	t.Helper()

	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set")
	}

	if err := loopbackDSNError(dsn); err != nil {
		t.Fatalf("DATABASE_TEST_URL: %v", err)
	}
	return dsn
}

// loopbackDSNError 校验测试 DSN 只指向本机，避免误删远程数据。
func loopbackDSNError(dsn string) error {
	parsed, err := url.Parse(dsn)
	if err != nil {
		return errors.New("is not a valid URL")
	}
	switch parsed.Hostname() {
	case "127.0.0.1", "::1", "localhost":
		return nil
	}
	return fmt.Errorf("must point to a loopback host, got %q", parsed.Hostname())
}

// uniqueSchema 生成只含小写字母、数字和下划线的唯一 schema 名。
func uniqueSchema(t *testing.T) string {
	t.Helper()

	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return "test_" + hex.EncodeToString(raw)
}

// dsnWithSchema 把 search_path 指向测试 schema。
func dsnWithSchema(t *testing.T, dsn, schema string) string {
	t.Helper()

	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// newIntegrationStore 创建唯一 schema 和指向它的 Store；清理顺序为
// Store.Close → DROP SCHEMA。
func newIntegrationStore(t *testing.T) (*Store, string) {
	t.Helper()

	baseDSN := integrationDSN(t)
	schema := uniqueSchema(t)

	admin, err := pgx.Connect(context.Background(), baseDSN)
	if err != nil {
		t.Fatalf("connect to create schema: %v", err)
	}
	if _, err := admin.Exec(context.Background(), `create schema "`+schema+`"`); err != nil {
		_ = admin.Close(context.Background())
		t.Fatalf("create schema: %v", err)
	}
	_ = admin.Close(context.Background())

	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), baseDSN)
		if err != nil {
			t.Errorf("cleanup: connect: %v", err)
			return
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(context.Background(), `drop schema "`+schema+`" cascade`); err != nil {
			t.Errorf("cleanup: drop schema %s: %v", schema, err)
		}
	})

	st, err := Open(context.Background(), Config{
		DSN:      dsnWithSchema(t, baseDSN, schema),
		Timeout:  10 * time.Second,
		MaxConns: 4,
	})
	if err != nil {
		t.Fatalf("Open() error = %v, want nil", err)
	}
	t.Cleanup(st.Close)

	return st, schema
}

func TestIntegrationMigrateCreatesCoreTables(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	// search_path 必须真正指向测试 schema。
	var searchPath string
	if err := st.pool.QueryRow(ctx, "show search_path").Scan(&searchPath); err != nil {
		t.Fatalf("show search_path: %v", err)
	}
	if !strings.Contains(searchPath, "test_") {
		t.Fatalf("search_path = %q, want the test schema", searchPath)
	}

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() error = %v, want nil", err)
	}

	for _, table := range []string{
		"conversations", "messages", "agent_runs", "tool_calls", "schema_migrations",
		"documents", "document_versions", "chunks",
		"users", "tenants", "memberships", "error_logs", "approvals", "async_recovery_cases", "config_versions", "config_activation",
	} {
		if !tableExistsIn(t, st, table) {
			t.Fatalf("table %s was not created", table)
		}
	}

	// 已知版本逐条核对，不能依赖无 ORDER BY 的 QueryRow 恰好返回版本 1。
	for i, wantName := range []string{"0001_core.sql", "0002_documents.sql", "0003_document_answer.sql", "0004_identity.sql", "0005_business_ownership.sql", "0006_issues.sql", "0007_git_repositories.sql", "0008_error_logs.sql", "0009_memberships_tenant_index.sql", "0010_issue_creation.sql", "0011_approvals.sql", "0012_run_approvals.sql", "0013_run_reconciliation.sql", "0014_async_runs.sql", "0015_async_dispatch.sql", "0016_async_worker.sql", "0017_async_api_cancel.sql", "0018_async_recovery.sql", "0019_config_versions.sql", "0020_config_activation.sql", "0021_run_config_snapshots.sql"} {
		var name string
		var checksumLen int
		if err := st.pool.QueryRow(ctx,
			"select name, length(checksum) from schema_migrations where version = $1", i+1,
		).Scan(&name, &checksumLen); err != nil {
			t.Fatalf("read migration %d: %v", i+1, err)
		}
		if name != wantName || checksumLen != 64 {
			t.Fatalf("migration %d name/checksum length = %s/%d, want %s/64", i+1, name, checksumLen, wantName)
		}
	}

	// 重复迁移：成功且版本数不变。
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() error = %v, want nil", err)
	}
	var count int
	if err := st.pool.QueryRow(ctx, "select count(*) from schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != expectedMigrationCount {
		t.Fatalf("applied migrations = %d, want %d", count, expectedMigrationCount)
	}
}

func TestIntegrationMigrateConcurrent(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	baseDSN := integrationDSN(t)
	var schema string
	if err := st.pool.QueryRow(ctx, "select current_schema()").Scan(&schema); err != nil {
		t.Fatalf("current_schema: %v", err)
	}

	// t.Fatalf 不能在工作 goroutine 里调用，DSN 先在测试 goroutine 里算好。
	concurrentDSN := dsnWithSchema(t, baseDSN, schema)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			other, err := Open(context.Background(), Config{
				DSN:      concurrentDSN,
				Timeout:  10 * time.Second,
				MaxConns: 2,
			})
			if err != nil {
				errs <- err
				return
			}
			defer other.Close()
			errs <- other.Migrate(context.Background())
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Migrate() error = %v, want nil", err)
		}
	}

	var count int
	if err := st.pool.QueryRow(ctx, "select count(*) from schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != expectedMigrationCount {
		t.Fatalf("applied migrations = %d, want %d", count, expectedMigrationCount)
	}
	for _, table := range []string{"tool_calls", "documents", "document_versions", "chunks", "users", "tenants", "memberships", "approvals", "async_recovery_cases", "config_versions"} {
		if !tableExistsIn(t, st, table) {
			t.Fatalf("%s was not created by concurrent migration", table)
		}
	}
}

func TestIntegrationMigrateRollsBackOnError(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	files := mapFSOf(map[string]string{
		"0001_broken.sql": "create table broken_table (id int); select * from missing_table;",
	})

	if err := migrate(ctx, st.pool, 10*time.Second, files); err == nil {
		t.Fatal("migrate() error = nil, want an error")
	}
	if tableExistsIn(t, st, "broken_table") {
		t.Fatal("broken_table should have been rolled back")
	}
	if tableExistsIn(t, st, "schema_migrations") {
		if count := countMigrations(t, st); count != 0 {
			t.Fatalf("applied migrations = %d, want 0", count)
		}
	}
}

func TestIntegrationMigrateRejectsModifiedHistory(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() error = %v, want nil", err)
	}

	modified := mapFSOf(map[string]string{
		"0001_core.sql": "create table should_not_exist (id int);",
	})
	if err := migrate(ctx, st.pool, 10*time.Second, modified); err == nil {
		t.Fatal("migrate() error = nil, want a checksum mismatch error")
	}
	if tableExistsIn(t, st, "should_not_exist") {
		t.Fatal("modified migration SQL must not be executed")
	}
}

func TestIntegrationMigrateHonorsCanceledContext(t *testing.T) {
	st, _ := newIntegrationStore(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// 用空的迁移集合确认入口先于建表就检查 Context。
	err := migrate(ctx, st.pool, 10*time.Second, mapFSOf(nil))
	if err == nil {
		t.Fatal("migrate() with canceled context error = nil, want an error")
	}
}

func TestIntegrationConstraints(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v, want nil", err)
	}

	// 准备合法数据：用户、conversation + user message + running run。
	mustExec(t, st, `insert into users(id,username,password_hash) values ('test-user','test-user','fixture-hash')`)
	mustExec(t, st, `insert into conversations (tenant_id, id, created_by) values ('t1', 'c1', 'test-user')`)
	mustExec(t, st, `insert into messages (tenant_id, conversation_id, id, sequence, role, content)
		values ('t1', 'c1', 'm1', 1, 'user', 'hello')`)
	mustExec(t, st, `insert into agent_runs
		(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by)
		values ('t1', 'r1', 'c1', 'm1', 'req1', 'idem1', 'running', 'model-x', 'test-user')`)

	// 合法收尾：succeeded + assistant 消息。
	mustExec(t, st, `insert into messages (tenant_id, conversation_id, id, sequence, role, content)
		values ('t1', 'c1', 'm2', 2, 'assistant', 'world')`)
	mustExec(t, st, `update agent_runs set status = 'succeeded', assistant_message_id = 'm2',
		finished_at = now(), prompt_tokens = 10, completion_tokens = 5, total_tokens = 15
		where tenant_id = 't1' and id = 'r1'`)
	mustExec(t, st, `insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
		values ('t1', 'r1', 'tc1', 1, 'get_current_time', '{"a":1}', '{"b":2}')`)

	reject := []struct {
		name string
		sql  string
		code string // 期望的 PostgreSQL SQLSTATE，避免把其他错误当成约束生效
	}{
		{"duplicate idempotency key", `insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by)
			values ('t1', 'r2', 'c1', 'm1', 'req2', 'idem1', 'running', 'model-x', 'test-user')`, "23505"},
		{"cross tenant conversation", `insert into messages (tenant_id, conversation_id, id, sequence, role, content)
			values ('t2', 'c1', 'm9', 1, 'user', 'x')`, "23503"},
		{"invalid role", `insert into messages (tenant_id, conversation_id, id, sequence, role, content)
			values ('t1', 'c1', 'm3', 3, 'system', 'x')`, "23514"},
		{"blank content", `insert into messages (tenant_id, conversation_id, id, sequence, role, content)
			values ('t1', 'c1', 'm4', 4, 'user', '   ')`, "23514"},
		{"duplicate message sequence", `insert into messages (tenant_id, conversation_id, id, sequence, role, content)
			values ('t1', 'c1', 'm5', 1, 'user', 'x')`, "23505"},
		{"invalid status", `insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by)
			values ('t1', 'r3', 'c1', 'm1', 'req3', 'idem3', 'queued', 'model-x', 'test-user')`, "23514"},
		{"succeeded without assistant", `insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by, finished_at)
			values ('t1', 'r4', 'c1', 'm1', 'req4', 'idem4', 'succeeded', 'model-x', 'test-user', now())`, "23514"},
		{"failed without error code", `insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by, finished_at)
			values ('t1', 'r5', 'c1', 'm1', 'req5', 'idem5', 'failed', 'model-x', 'test-user', now())`, "23514"},
		{"running with finished_at", `insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by, finished_at)
			values ('t1', 'r6', 'c1', 'm1', 'req6', 'idem6', 'running', 'model-x', 'test-user', now())`, "23514"},
		{"negative tokens", `update agent_runs set prompt_tokens = -1 where tenant_id = 't1' and id = 'r1'`, "23514"},
		{"non object arguments", `insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
			values ('t1', 'r1', 'tc2', 2, 'tool', '[1]', '{"b":2}')`, "23514"},
		{"duplicate tool sequence", `insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
			values ('t1', 'r1', 'tc3', 1, 'tool', '{}', '{}')`, "23505"},
		{"cross tenant run", `insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, created_by)
			values ('t2', 'r9', 'c1', 'm1', 'req9', 'idem9', 'running', 'model-x', 'test-user')`, "23503"},
		{"cross tenant tool call", `insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
			values ('t2', 'r1', 'tc9', 1, 'tool', '{}', '{}')`, "23503"},
		{"non object output", `insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
			values ('t1', 'r1', 'tc4', 3, 'tool', '{}', '[1]')`, "23514"},
	}

	for _, tc := range reject {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.pool.Exec(ctx, tc.sql)
			if err == nil {
				t.Fatalf("constraint %q was not enforced", tc.name)
			}

			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("error = %v, want a PostgreSQL error", err)
			}
			if pgErr.Code != tc.code {
				t.Fatalf("SQLSTATE = %s (%s), want %s", pgErr.Code, pgErr.Message, tc.code)
			}
		})
	}
}

func TestIntegrationStoreReopenOtherSchema(t *testing.T) {
	baseDSN := integrationDSN(t)
	first, firstSchema := newIntegrationStore(t)
	ctx := context.Background()

	if err := first.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() error = %v, want nil", err)
	}
	first.Close()

	// 同一个数据库的另一独立 schema 可以重新 Open 并迁移。
	schema := uniqueSchema(t)
	admin, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := admin.Exec(ctx, `create schema "`+schema+`"`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	_ = admin.Close(ctx)

	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), baseDSN)
		if err != nil {
			t.Errorf("cleanup: connect: %v", err)
			return
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(context.Background(), `drop schema "`+schema+`" cascade`); err != nil {
			t.Errorf("cleanup: drop schema %s: %v", schema, err)
		}
	})

	second, err := Open(ctx, Config{DSN: dsnWithSchema(t, baseDSN, schema), Timeout: 10 * time.Second, MaxConns: 2})
	if err != nil {
		t.Fatalf("second Open() error = %v, want nil", err)
	}
	t.Cleanup(second.Close)

	if err := second.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() error = %v, want nil", err)
	}
	if !tableExistsIn(t, second, "conversations") {
		t.Fatalf("second schema missing conversations; first schema was %s", firstSchema)
	}
}

func mustExec(t *testing.T, st *Store, sql string) {
	t.Helper()

	if _, err := st.pool.Exec(context.Background(), sql); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func tableExistsIn(t *testing.T, st *Store, table string) bool {
	t.Helper()

	var exists bool
	err := st.pool.QueryRow(context.Background(),
		"select exists (select 1 from information_schema.tables where table_schema = current_schema() and table_name = $1)",
		table,
	).Scan(&exists)
	if err != nil {
		t.Fatalf("check table %s: %v", table, err)
	}
	return exists
}

func countMigrations(t *testing.T, st *Store) int {
	t.Helper()

	var count int
	if err := st.pool.QueryRow(context.Background(), "select count(*) from schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	return count
}

func TestLoopbackGuard(t *testing.T) {
	allowed := []string{
		"postgres://localhost:5432/x",
		"postgres://127.0.0.1:5432/x",
		"postgres://[::1]:5432/x",
	}
	for _, dsn := range allowed {
		if err := loopbackDSNError(dsn); err != nil {
			t.Fatalf("loopbackDSNError(%q) = %v, want nil", dsn, err)
		}
	}

	rejected := []string{
		"postgres://example.com:5432/x",
		"postgres://10.0.0.5:5432/x",
		"://bad",
	}
	for _, dsn := range rejected {
		if err := loopbackDSNError(dsn); err == nil {
			t.Fatalf("loopbackDSNError(%q) = nil, want an error", dsn)
		}
	}
}

func TestIntegrationMigrateEmptyDirectory(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	if err := migrate(ctx, st.pool, 10*time.Second, mapFSOf(nil)); err != nil {
		t.Fatalf("migrate(empty) error = %v, want nil", err)
	}
	if !tableExistsIn(t, st, "schema_migrations") {
		t.Fatal("schema_migrations was not created for an empty migration set")
	}
	if count := countMigrations(t, st); count != 0 {
		t.Fatalf("applied migrations = %d, want 0", count)
	}
}

func TestIntegrationMigrateRejectsRenamedMigration(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v, want nil", err)
	}

	// 与已应用版本内容相同、但文件名不同：必须拒绝。
	embedded, err := migrationFS()
	if err != nil {
		t.Fatalf("migrationFS() error = %v", err)
	}
	applied, err := loadMigrations(embedded)
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}

	renamed := mapFSOf(map[string]string{"0001_renamed.sql": applied[0].sql})
	if err := migrate(ctx, st.pool, 10*time.Second, renamed); err == nil {
		t.Fatal("migrate(renamed) error = nil, want a name mismatch error")
	}
}

func TestIntegrationMigrateWaitsForLockDeadline(t *testing.T) {
	baseDSN := integrationDSN(t)
	st, _ := newIntegrationStore(t)
	ctx := context.Background()

	// 另一条独立连接持会话级 advisory lock，模拟「另一个进程正在迁移」。
	holder, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect holder: %v", err)
	}
	defer func() { _ = holder.Close(ctx) }()

	if _, err := holder.Exec(ctx, "select pg_advisory_lock($1)", migrateLockKey); err != nil {
		t.Fatalf("acquire holder lock: %v", err)
	}

	// 短超时下必须按 deadline 失败，而不是无限等待。
	err = migrate(ctx, st.pool, 300*time.Millisecond, mapFSOf(nil))
	if err == nil {
		t.Fatal("migrate() with a held lock error = nil, want a deadline error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}

	// 释放锁后同一 Store 必须能继续正常迁移，证明没有遗留连接或阻塞。
	if _, err := holder.Exec(ctx, "select pg_advisory_unlock($1)", migrateLockKey); err != nil {
		t.Fatalf("release holder lock: %v", err)
	}
	_ = holder.Close(ctx)

	if err := migrate(ctx, st.pool, 10*time.Second, mapFSOf(nil)); err != nil {
		t.Fatalf("migrate() after unlock error = %v, want nil", err)
	}
	if !tableExistsIn(t, st, "schema_migrations") {
		t.Fatal("schema_migrations was not created after the lock was released")
	}
}
