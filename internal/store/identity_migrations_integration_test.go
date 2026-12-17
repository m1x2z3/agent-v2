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

// seedIdentitySchema 只在隔离测试库插入夹具，不实现 Owner 初始化或密码计算。
func seedIdentitySchema(t *testing.T, st *Store) {
	t.Helper()
	mustExec(t, st, `insert into users (id,username,password_hash)
		values ('owner','owner','fixture-hash'), ('member','member','fixture-hash')`)
	mustExec(t, st, `insert into tenants (id,name,created_by)
		values ('local','本地团队','owner'), ('other','另一个团队','owner')`)
	mustExec(t, st, `insert into memberships (user_id,tenant_id,role)
		values ('owner','local','admin'), ('member','local','viewer'), ('member','other','developer')`)
}

func TestIntegrationIdentitySchemaRoundTrip(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	// 已有身份数据时再次迁移也不能清空、覆盖账号或修改成员关系。
	mustMigrate(t, st)
	ctx := t.Context()
	var username, hash, name, creator, role string
	var disabled bool
	var created, updated time.Time
	if err := st.pool.QueryRow(ctx, `select u.username,u.password_hash,u.disabled,
		u.created_at,u.updated_at,t.name,t.created_by,m.role
		from users u join memberships m on m.user_id=u.id
		join tenants t on t.id=m.tenant_id where u.id='owner' and t.id='local'`,
	).Scan(&username, &hash, &disabled, &created, &updated, &name, &creator, &role); err != nil {
		t.Fatal("cannot read identity fixture")
	}
	if username != "owner" || hash != "fixture-hash" || disabled || created.IsZero() ||
		updated.Before(created) || name != "本地团队" || creator != "owner" || role != "admin" {
		t.Fatal("identity defaults or round trip mismatch")
	}
	var count int
	if err := st.pool.QueryRow(ctx, `select count(*) from memberships where user_id='member'`).Scan(&count); err != nil || count != 2 {
		t.Fatal("one user must be able to join multiple teams")
	}
	for _, table := range []string{"tenants", "memberships"} {
		if err := st.pool.QueryRow(ctx, `select count(*) from `+table+
			` where created_at is null or updated_at is null or updated_at < created_at`,
		).Scan(&count); err != nil || count != 0 {
			t.Fatal("identity timestamps were not initialized")
		}
	}
	// 角色变化与账号禁用是独立状态；不自动更换团队创建者或删除成员。
	mustExec(t, st, `update users set disabled=true where id='owner'`)
	for _, allowed := range []string{"viewer", "developer", "maintainer", "admin"} {
		if _, err := st.pool.Exec(ctx, `update memberships set role=$1 where user_id='owner'`, allowed); err != nil {
			t.Fatal("valid role change rejected")
		}
	}
	mustExec(t, st, `delete from memberships where user_id='owner'`)
	if err := st.pool.QueryRow(ctx, `select created_by from tenants where id='local'`).Scan(&creator); err != nil || creator != "owner" {
		t.Fatal("membership removal changed the recorded creator")
	}
}

func TestIntegrationIdentitySchemaConstraints(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	type constraintCase struct {
		name, sql, code string
		args            []any
	}
	cases := []constraintCase{
		{"null user id", `insert into users(id,username,password_hash) values (null,'new','hash')`, "23502", nil},
		{"blank user id", `update users set id=' ' where id='member'`, "23514", nil},
		{"null username", `update users set username=null where id='member'`, "23502", nil},
		{"duplicate username", `insert into users(id,username,password_hash) values ('new','owner','hash')`, "23505", nil},
		{"duplicate user id", `insert into users(id,username,password_hash) values ('owner','different','hash')`, "23505", nil},
		{"empty hash", `update users set password_hash='' where id='member'`, "23514", nil},
		{"blank hash", `update users set password_hash=' ' where id='member'`, "23514", nil},
		{"null hash", `update users set password_hash=null where id='member'`, "23502", nil},
		{"null disabled", `update users set disabled=null where id='member'`, "23502", nil},
		{"null user created time", `update users set created_at=null where id='member'`, "23502", nil},
		{"null user updated time", `update users set updated_at=null where id='member'`, "23502", nil},
		{"null tenant id", `insert into tenants(id,name,created_by) values (null,'name','owner')`, "23502", nil},
		{"blank tenant id", `insert into tenants(id,name,created_by) values (' ','name','owner')`, "23514", nil},
		{"duplicate tenant", `insert into tenants(id,name,created_by) values ('local','name','owner')`, "23505", nil},
		{"empty tenant name", `update tenants set name='' where id='local'`, "23514", nil},
		{"null tenant name", `update tenants set name=null where id='local'`, "23502", nil},
		{"missing creator", `insert into tenants(id,name,created_by) values ('new','name','absent')`, "23503", nil},
		{"null creator", `update tenants set created_by=null where id='local'`, "23502", nil},
		{"null tenant created time", `update tenants set created_at=null where id='local'`, "23502", nil},
		{"null tenant updated time", `update tenants set updated_at=null where id='local'`, "23502", nil},
		{"duplicate membership", `insert into memberships(user_id,tenant_id,role) values ('member','local','admin')`, "23505", nil},
		{"missing user", `insert into memberships(user_id,tenant_id,role) values ('absent','local','viewer')`, "23503", nil},
		{"missing tenant", `insert into memberships(user_id,tenant_id,role) values ('member','absent','viewer')`, "23503", nil},
		{"null user", `insert into memberships(user_id,tenant_id,role) values (null,'local','viewer')`, "23502", nil},
		{"null tenant", `insert into memberships(user_id,tenant_id,role) values ('member',null,'viewer')`, "23502", nil},
		{"null role", `update memberships set role=null where user_id='member'`, "23502", nil},
		{"missing role", `insert into memberships(user_id,tenant_id) values ('owner','other')`, "23502", nil},
		{"null membership created time", `update memberships set created_at=null where user_id='member'`, "23502", nil},
		{"null membership updated time", `update memberships set updated_at=null where user_id='member'`, "23502", nil},
		{"delete creator", `delete from users where id='owner'`, "23503", nil},
		{"delete member", `delete from users where id='member'`, "23503", nil},
		{"delete tenant", `delete from tenants where id='local'`, "23503", nil},
	}
	for _, invalid := range []string{"", "ab", strings.Repeat("a", 65), "Owner", "a b", " ab", "ab ", "a\tb", "ab\n", "a\x7fb", "用户甲"} {
		cases = append(cases, constraintCase{"invalid username",
			`update users set username=$1 where id='member'`, "23514", []any{invalid}})
	}
	for _, invalid := range []string{"", "owner", "Admin", " viewer", "unknown"} {
		cases = append(cases, constraintCase{"invalid role",
			`update memberships set role=$1 where user_id='member'`, "23514", []any{invalid}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 每个失败语句使用独立事务，回滚后下一例仍看到同一份合法基线。
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal("cannot begin identity constraint probe")
			}
			defer func() {
				cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
					t.Error("cannot rollback identity constraint probe")
				}
			}()
			_, err = tx.Exec(ctx, tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.code {
				t.Fatalf("expected SQLSTATE %s, got error type %T", tc.code, err)
			}
		})
	}
	// 精确边界与合法标点不能被收紧为未约定的“仅字母数字”账号。
	for _, valid := range []string{"abc", strings.Repeat("a", 64), "user.name+tag@example.test", "!~a"} {
		if _, err := st.pool.Exec(t.Context(), `update users set username=$1 where id='member'`, valid); err != nil {
			t.Fatal("valid username boundary rejected")
		}
	}
}

func TestIntegrationIdentityMigrationUpgradeAndRollback(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := t.Context()
	history := make(map[string]string)
	for _, name := range []string{"0001_core.sql", "0002_documents.sql", "0003_document_answer.sql"} {
		script, err := fs.ReadFile(embeddedMigrations, "migrations/"+name)
		if err != nil {
			t.Fatal("cannot read historical migration")
		}
		history[name] = string(script)
	}
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err != nil {
		t.Fatal("cannot prepare v3 schema")
	}
	// 全部旧业务表保留关联夹具；身份迁移不能要求旧 local 数据已经有身份归属。
	mustExec(t, st, `insert into conversations(tenant_id,id,title) values ('local','history','fixture')`)
	mustExec(t, st, `insert into messages(tenant_id,conversation_id,id,sequence,role,content)
		values ('local','history','message',1,'user','fixture')`)
	mustExec(t, st, `insert into agent_runs
		(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,status,model,mode)
		values ('local','run','history','message','request','key','running','fake','documents')`)
	mustExec(t, st, `insert into tool_calls(tenant_id,run_id,id,sequence,tool_name,arguments,output)
		values ('local','run','tool',1,'fixture','{}','{}')`)
	seedDocumentSchema(t, st, "local", "guide", strings.Repeat("a", 64))
	// 排序后的整行 JSON 同时覆盖内容、时间戳和向量；只排除即将新增的版本 4 记录。
	// 比较时不输出快照正文，避免失败诊断泄露业务字段。
	snapshot := func() []string {
		t.Helper()
		var result []string
		for _, table := range []string{
			"conversations", "messages", "agent_runs", "tool_calls",
			"documents", "document_versions", "chunks", "schema_migrations",
		} {
			where := ""
			if table == "schema_migrations" {
				where = " where version <= 3"
			}
			var row string
			// 只比较 v3 已有列；升级新增的归属和 Workflow 列另验 SQL NULL。
			if err := st.pool.QueryRow(ctx, `select coalesce(jsonb_agg(to_jsonb(t)-'created_by'-'approver_user_id'-'draft_deadline_at'-'execution_version'
				order by to_jsonb(t)::text),'[]'::jsonb)::text from `+table+" t"+where,
			).Scan(&row); err != nil {
				t.Fatal("cannot snapshot v3 data")
			}
			result = append(result, row)
		}
		return result
	}
	before := snapshot()
	script, err := fs.ReadFile(embeddedMigrations, "migrations/0004_identity.sql")
	if err != nil {
		t.Fatal("cannot read identity migration")
	}
	// 仅在内存副本末尾注入错误，验证三张表及版本记录在同一事务内回滚。
	history["0004_identity.sql"] = string(script) + "\nselect * from private_identity_migration_probe;"
	err = migrate(ctx, st.pool, st.timeout, mapFSOf(history))
	if err == nil || err.Error() != "store: migration 0004_identity.sql failed" {
		t.Fatal("injected migration failure was ignored or leaked database detail")
	}
	for _, table := range []string{"users", "tenants", "memberships"} {
		if tableExistsIn(t, st, table) {
			t.Fatal("failed identity migration left a table")
		}
	}
	if countMigrations(t, st) != 3 || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("failed identity migration changed history")
	}
	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatal("identity upgrade or repeat migration failed")
		}
		if countMigrations(t, st) != expectedMigrationCount || !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("identity migration changed v3 data or migration history")
		}
		var unchanged bool
		if st.pool.QueryRow(ctx, `select num_nonnulls(created_by,approver_user_id,draft_deadline_at,execution_version)=0
			from agent_runs where tenant_id='local' and id='run'`).Scan(&unchanged) != nil || !unchanged {
			t.Fatal("旧 Run 被错误认领或填入了审批字段")
		}
		for _, table := range []string{"users", "tenants", "memberships"} {
			var count int
			if err := st.pool.QueryRow(ctx, "select count(*) from "+table).Scan(&count); err != nil || count != 0 {
				t.Fatal("identity migration must create empty tables")
			}
		}
	}
}
