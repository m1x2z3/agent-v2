package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestConfigRedaction(t *testing.T) {
	const secret = "sk-store-probe-secret"
	cfg := Config{
		DSN:      "postgres://user:" + secret + "@127.0.0.1:5432/agent_v2?token=" + secret,
		Timeout:  10 * time.Second,
		MaxConns: 10,
	}

	for name, rendered := range map[string]string{
		"String":   cfg.String(),
		"GoString": cfg.GoString(),
	} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("%s() = %q, want no secret", name, rendered)
		}
		if strings.Contains(rendered, "postgres://") {
			t.Fatalf("%s() = %q, want no raw DSN", name, rendered)
		}
		if !strings.Contains(rendered, "DSN:set") {
			t.Fatalf("%s() = %q, want it to report DSN as set", name, rendered)
		}
	}

	unset := Config{Timeout: time.Second, MaxConns: 1}
	if got := unset.String(); !strings.Contains(got, "DSN:unset") {
		t.Fatalf("String() = %q, want DSN:unset", got)
	}
}

func TestConfigValidate(t *testing.T) {
	valid := Config{DSN: "postgres://localhost:5432/x", Timeout: time.Second, MaxConns: 1}
	if err := valid.validate(); err != nil {
		t.Fatalf("validate() error = %v, want nil", err)
	}

	cases := map[string]Config{
		"empty dsn":        {DSN: "   ", Timeout: time.Second, MaxConns: 1},
		"zero timeout":     {DSN: "postgres://localhost:5432/x", Timeout: 0, MaxConns: 1},
		"negative timeout": {DSN: "postgres://localhost:5432/x", Timeout: -time.Second, MaxConns: 1},
		"zero max conns":   {DSN: "postgres://localhost:5432/x", Timeout: time.Second, MaxConns: 0},
	}

	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if err := cfg.validate(); err == nil {
				t.Fatal("validate() error = nil, want an error")
			}
		})
	}
}

func validTestConfig(dsn string) Config {
	return Config{DSN: dsn, Timeout: 5 * time.Second, MaxConns: 3}
}

func TestOpenRejectsInvalidConfig(t *testing.T) {
	cases := map[string]Config{
		"empty dsn":          {DSN: "  ", Timeout: time.Second, MaxConns: 1},
		"zero timeout":       {DSN: "postgres://127.0.0.1:5432/x", Timeout: 0, MaxConns: 1},
		"zero max conns":     {DSN: "postgres://127.0.0.1:5432/x", Timeout: time.Second, MaxConns: 0},
		"negative max conns": {DSN: "postgres://127.0.0.1:5432/x", Timeout: time.Second, MaxConns: -2},
	}

	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Open(context.Background(), cfg); err == nil {
				t.Fatal("Open() error = nil, want an error")
			}
		})
	}
}

func TestOpenMalformedDSNDoesNotEcho(t *testing.T) {
	const secret = "sk-store-open-secret"

	cases := map[string]string{
		"unparsable": "://missing-scheme?token=" + secret,
		"userinfo":   "postgres://user:" + secret + "@127.0.0.1:5432/x\x7f",
	}

	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Open(context.Background(), validTestConfig(dsn))
			if err == nil {
				t.Fatal("Open() error = nil, want an error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error echoes the secret: %q", err)
			}
			if strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "missing-scheme") {
				t.Fatalf("error echoes the raw DSN: %q", err)
			}
		})
	}
}

func TestOpenUnreachableDoesNotEcho(t *testing.T) {
	_, err := Open(context.Background(), validTestConfig("postgres://user:secret@127.0.0.1:1/nope?sslmode=disable&connect_timeout=1"))
	if err == nil {
		t.Fatal("Open() error = nil, want an error")
	}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("error echoes connection details: %q", err)
	}
}

func TestOpenRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Open(ctx, validTestConfig("postgres://127.0.0.1:1/nope?sslmode=disable"))
	if err == nil {
		t.Fatal("Open() error = nil, want an error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
}

func testDSN(t *testing.T) string {
	t.Helper()

	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set")
	}
	return dsn
}

func TestOpenRealDatabase(t *testing.T) {
	dsn := testDSN(t)

	st, err := Open(context.Background(), validTestConfig(dsn))
	if err != nil {
		t.Fatalf("Open() error = %v, want nil", err)
	}
	t.Cleanup(st.Close)

	if got := st.pool.Stat().MaxConns(); got != 3 {
		t.Fatalf("MaxConns = %d, want 3", got)
	}

	if err := st.pool.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v, want nil", err)
	}

	st.Close()
	st.Close() // 重复关闭不应 panic
}

func TestLoadMigrationsOrder(t *testing.T) {
	files := fstest.MapFS{
		"0003_third.sql":  &fstest.MapFile{Data: []byte("select 3;")},
		"0001_first.sql":  &fstest.MapFile{Data: []byte("select 1;")},
		"0002_second.sql": &fstest.MapFile{Data: []byte("select 2;")},
		"notes.txt":       &fstest.MapFile{Data: []byte("ignored")},
	}

	migrations, err := loadMigrations(files)
	if err != nil {
		t.Fatalf("loadMigrations() error = %v, want nil", err)
	}
	if len(migrations) != 3 {
		t.Fatalf("migrations = %d, want 3", len(migrations))
	}
	for i, want := range []int64{1, 2, 3} {
		if migrations[i].version != want {
			t.Fatalf("migrations[%d].version = %d, want %d", i, migrations[i].version, want)
		}
	}
	if len(migrations[0].checksum) != 64 {
		t.Fatalf("checksum length = %d, want 64 hex chars", len(migrations[0].checksum))
	}
}

func TestLoadMigrationsRejectsInvalidInput(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"empty sql":           mapFSOf(map[string]string{"0001_empty.sql": "   \n\t"}),
		"missing name":        mapFSOf(map[string]string{"0001.sql": "select 1;"}),
		"uppercase name":      mapFSOf(map[string]string{"0001_Core.sql": "select 1;"}),
		"three digit version": mapFSOf(map[string]string{"001_core.sql": "select 1;"}),
		"non numeric version": mapFSOf(map[string]string{"abc_core.sql": "select 1;"}),
		"zero version":        mapFSOf(map[string]string{"0000_core.sql": "select 1;"}),
		"negative version":    mapFSOf(map[string]string{"-001_core.sql": "select 1;"}),
		"duplicate version": mapFSOf(map[string]string{
			"0001_first.sql":  "select 1;",
			"0001_second.sql": "select 2;",
		}),
	}

	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := loadMigrations(files); err == nil {
				t.Fatal("loadMigrations() error = nil, want an error")
			}
		})
	}
}

func mapFSOf(files map[string]string) fstest.MapFS {
	out := fstest.MapFS{}
	for name, content := range files {
		out[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return out
}

func TestMigrateRequiresStore(t *testing.T) {
	var st *Store
	if err := st.Migrate(context.Background()); err == nil {
		t.Fatal("Migrate() on nil store error = nil, want an error")
	}

	if err := migrate(context.Background(), nil, time.Second, mapFSOf(nil)); err == nil {
		t.Fatal("migrate(nil pool) error = nil, want an error")
	}
}

// 完整升级的预期版本独立于嵌入目录；部分升级和回滚仍断言各自的历史版本。
const expectedMigrationCount = 21

func TestEmbeddedMigrationsAreUsable(t *testing.T) {
	files, err := migrationFS()
	if err != nil {
		t.Fatalf("migrationFS() error = %v, want nil", err)
	}

	migrations, err := loadMigrations(files)
	if err != nil {
		t.Fatalf("loadMigrations(embedded) error = %v, want nil", err)
	}
	if len(migrations) != expectedMigrationCount {
		t.Fatalf("embedded migrations = %d, want %d", len(migrations), expectedMigrationCount)
	}
	if migrations[19].version != 20 || migrations[19].name != "0020_config_activation.sql" ||
		!strings.Contains(migrations[19].sql, "create table config_activation") ||
		!strings.Contains(migrations[19].sql, "config_activation_binding_guard") {
		t.Fatal("第二十项迁移必须创建受约束的全局配置激活指针")
	}
	if migrations[20].version != 21 || migrations[20].name != "0021_run_config_snapshots.sql" ||
		!strings.Contains(migrations[20].sql, "config_version_id") ||
		!strings.Contains(migrations[20].sql, "agent_runs_config_snapshot_guard") {
		t.Fatal("第二十一项迁移必须创建 Run 配置快照约束")
	}
	if migrations[18].version != 19 || migrations[18].name != "0019_config_versions.sql" ||
		!strings.Contains(migrations[18].sql, "create table config_versions") ||
		!strings.Contains(migrations[18].sql, "manifest        json not null") ||
		!strings.Contains(migrations[18].sql, "config_versions_manifest_hash_valid") {
		t.Fatal("第十九项迁移必须创建受约束的不可变配置版本表")
	}
	if migrations[17].version != 18 || migrations[17].name != "0018_async_recovery.sql" ||
		!strings.Contains(migrations[17].sql, "create table async_recovery_cases") ||
		!strings.Contains(migrations[17].sql, "async_recovery_kind_valid") {
		t.Fatal("第十八项迁移必须创建受约束的异步恢复记录表")
	}
	if migrations[16].version != 17 || migrations[16].name != "0017_async_api_cancel.sql" ||
		!strings.Contains(migrations[16].sql, "queued") ||
		!strings.Contains(migrations[16].sql, "canceled") {
		t.Fatal("第十七项迁移必须保护异步 queued 取消和投递事实")
	}
	if migrations[15].version != 16 || migrations[15].name != "0016_async_worker.sql" ||
		!strings.Contains(migrations[15].sql, "queued") ||
		!strings.Contains(migrations[15].sql, "running") {
		t.Fatal("第十六项迁移必须保护 Worker 领取和执行状态迁移")
	}
	if migrations[14].version != 15 || migrations[14].name != "0015_async_dispatch.sql" ||
		!strings.Contains(migrations[14].sql, "async_dispatch_attempted_at") ||
		!strings.Contains(migrations[14].sql, "async_published_at") {
		t.Fatal("第十五项迁移必须保护异步投递尝试和 published/unknown 事实")
	}
	if migrations[13].version != 14 || migrations[13].name != "0014_async_runs.sql" ||
		!strings.Contains(migrations[13].sql, "async_contract_version") ||
		!strings.Contains(migrations[13].sql, "tool_calls_queued_guard") ||
		!strings.Contains(migrations[13].sql, "create or replace function check_workflow_pair()") {
		t.Fatal("第十四项迁移必须创建异步 Run 快照并保护 queued 的工作流组合")
	}
	// 新迁移必须更新原有的延迟校验函数，不能删掉历史触发器的检查。
	if migrations[12].version != 13 || migrations[12].name != "0013_run_reconciliation.sql" ||
		!strings.Contains(migrations[12].sql, "create or replace function check_workflow_pair()") ||
		!strings.Contains(migrations[12].sql, "ISSUE_WRITE_NOT_COMMITTED") {
		t.Fatal("第十三项迁移必须支持已批准但确认未提交的 Run")
	}
	if migrations[11].version != 12 || migrations[11].name != "0012_run_approvals.sql" ||
		!strings.Contains(migrations[11].sql, "create constraint trigger workflow_run_pair") ||
		!strings.Contains(migrations[11].sql, "create constraint trigger workflow_approval_pair") {
		t.Fatal("第十二项迁移必须保护 Run 和审批的最终状态组合")
	}
	if migrations[10].version != 11 || migrations[10].name != "0011_approvals.sql" ||
		!strings.Contains(migrations[10].sql, "create table approvals") {
		t.Fatal("第十一项迁移必须创建审批表")
	}
	if migrations[9].version != 10 || migrations[9].name != "0010_issue_creation.sql" ||
		!strings.Contains(migrations[9].sql, "source") {
		t.Fatal("tenth migration must add issue creation source")
	}
	if migrations[8].version != 9 || migrations[8].name != "0009_memberships_tenant_index.sql" ||
		!strings.Contains(migrations[8].sql, "memberships_tenant_user_c_idx") {
		t.Fatal("ninth migration must create the team member index")
	}
	if migrations[7].version != 8 || migrations[7].name != "0008_error_logs.sql" ||
		!strings.Contains(migrations[7].sql, "create table error_logs") {
		t.Fatal("eighth migration must create error logs")
	}
	if migrations[6].version != 7 || migrations[6].name != "0007_git_repositories.sql" ||
		!strings.Contains(migrations[6].sql, "create table git_repositories") {
		t.Fatal("第七项迁移必须创建仓库表")
	}
	if migrations[5].version != 6 || migrations[5].name != "0006_issues.sql" ||
		!strings.Contains(migrations[5].sql, "create table issues") {
		t.Fatal("sixth migration must create issues")
	}
	if migrations[0].name != "0001_core.sql" {
		t.Fatalf("first migration = %s, want 0001_core.sql", migrations[0].name)
	}
	if !strings.Contains(migrations[0].sql, "create table if not exists conversations") {
		t.Fatal("0001_core.sql does not create conversations")
	}
	if migrations[1].version != 2 || migrations[1].name != "0002_documents.sql" {
		t.Fatal("second migration must be 0002_documents.sql")
	}
	if migrations[2].version != 3 || migrations[2].name != "0003_document_answer.sql" {
		t.Fatal("third migration must be 0003_document_answer.sql")
	}
	if migrations[3].version != 4 || migrations[3].name != "0004_identity.sql" {
		t.Fatal("fourth migration must be 0004_identity.sql")
	}
	for _, table := range []string{"documents", "document_versions", "chunks"} {
		if !strings.Contains(migrations[1].sql, "create table "+table+" (") {
			t.Fatalf("0002_documents.sql does not create %s", table)
		}
	}
	for _, table := range []string{"users", "tenants", "memberships"} {
		if !strings.Contains(migrations[3].sql, "create table "+table+" (") {
			t.Fatalf("0004_identity.sql does not create %s", table)
		}
	}
}
