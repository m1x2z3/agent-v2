package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func newIssueStore(t *testing.T) *Store {
	t.Helper()
	st, _ := newIntegrationStore(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('issue-user','issue-user','test-only');
		insert into tenants(id,name,created_by) values('issue-team','Issue team','issue-user'),('other-team','Other','issue-user')`)
	return st
}

func TestIntegrationIssueSeedAndQuery(t *testing.T) {
	st := newIssueStore(t)
	ctx := t.Context()
	item := issueFixture()
	first, err := st.SeedIssues(ctx, item.TenantID, []Issue{item})
	if err != nil || first != (IssueSeedResult{Inserted: 1}) {
		t.Fatalf("first seed: %v", err)
	}
	before, err := st.GetIssue(ctx, item.TenantID, item.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := st.SeedIssues(ctx, item.TenantID, []Issue{item})
	if err != nil || repeat != (IssueSeedResult{Skipped: 1}) {
		t.Fatalf("repeat: %v", err)
	}
	after, err := st.GetIssue(ctx, item.TenantID, item.IssueID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("idempotent seed changed row/timestamps")
	}
	other := item
	other.TenantID, other.Title = "other-team", "Other synthetic title"
	if _, err := st.SeedIssues(ctx, other.TenantID, []Issue{other}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetIssue(ctx, item.TenantID, item.IssueID)
	if err != nil || got.Title != item.Title {
		t.Fatal("other tenant contaminated row")
	}
	for _, pair := range [][2]string{{"unknown-team", item.IssueID}, {item.TenantID, "ISSUE-999"}, {" issue-team ", item.IssueID}} {
		if got, err := st.GetIssue(ctx, pair[0], pair[1]); !errors.Is(err, ErrIssueNotFound) || got != (Issue{}) {
			t.Fatal("missing or exact tenant lookup failed")
		}
	}
	newItem := item
	newItem.IssueID = "ISSUE-002"
	conflict := item
	conflict.Title = "changed"
	if _, err := st.SeedIssues(ctx, item.TenantID, []Issue{newItem, conflict}); !errors.Is(err, ErrIssueSeedConflict) {
		t.Fatal("conflict was not rejected")
	}
	if _, err := st.GetIssue(ctx, item.TenantID, newItem.IssueID); !errors.Is(err, ErrIssueNotFound) {
		t.Fatal("partial insertion survived conflict")
	}
	got, err = st.GetIssue(ctx, item.TenantID, item.IssueID)
	if err != nil || !reflect.DeepEqual(before, got) {
		t.Fatal("conflict changed old row")
	}
	for _, seeds := range [][]Issue{{item, item}, {other}} {
		if _, err := st.SeedIssues(ctx, item.TenantID, seeds); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("duplicate or foreign seed accepted")
		}
	}
	missing := item
	missing.TenantID = "absent"
	if _, err := st.SeedIssues(ctx, "absent", []Issue{missing}); !errors.Is(err, ErrIssueSeedTenantNotFound) {
		t.Fatal("missing tenant created implicitly")
	}
}

func TestIntegrationIssueConcurrentSeed(t *testing.T) {
	st := newIssueStore(t)
	type outcome struct {
		result IssueSeedResult
		err    error
	}
	start, done := make(chan struct{}), make(chan outcome, 4)
	for i := 0; i < 4; i++ {
		go func() {
			<-start
			result, err := st.SeedIssues(t.Context(), "issue-team", []Issue{issueFixture()})
			done <- outcome{result, err}
		}()
	}
	close(start)
	inserted, skipped := 0, 0
	for i := 0; i < 4; i++ {
		got := <-done
		if got.err != nil {
			t.Errorf("concurrent seed failed: %v", got.err)
		}
		inserted += got.result.Inserted
		skipped += got.result.Skipped
	}
	if inserted != 1 || skipped != 3 {
		t.Fatalf("inserted/skipped=%d/%d", inserted, skipped)
	}
}

func TestIntegrationIssueQueryErrors(t *testing.T) {
	st := newIssueStore(t)
	if _, err := st.SeedIssues(t.Context(), "issue-team", []Issue{issueFixture()}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][2]string{{"", "ISSUE-001"}, {"issue-team", "../private"}, {"issue-team", strings.Repeat("x", 65)}} {
		if _, err := st.GetIssue(t.Context(), args[0], args[1]); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("invalid query accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := st.GetIssue(ctx, "issue-team", "ISSUE-001"); !errors.Is(err, context.Canceled) {
		t.Fatal("query cancellation lost")
	}
	// 通过独立事务持锁制造真正的数据库等待，验证 Store 预算及底层错误链。
	tx, err := st.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `lock table issues in access exclusive mode`); err != nil {
		t.Fatal(err)
	}
	oldTimeout := st.timeout
	st.timeout = 30 * time.Millisecond
	_, queryErr := st.GetIssue(t.Context(), "issue-team", "ISSUE-001")
	st.timeout = oldTimeout
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(queryErr, context.DeadlineExceeded) {
		t.Fatalf("query deadline lost: %v", queryErr)
	}
	mustExec(t, st, `alter table issues drop constraint issues_kind_valid;
		update issues set kind='private-invalid-kind'`)
	if got, err := st.GetIssue(t.Context(), "issue-team", "ISSUE-001"); !errors.Is(err, ErrInvalidIssueData) || got != (Issue{}) {
		t.Fatal("invalid stored data exposed")
	}
	mustExec(t, st, `drop table issues`)
	_, err = st.GetIssue(t.Context(), "issue-team", "ISSUE-001")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Fatal("query cause not retained")
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "does not exist") {
		t.Fatal("database diagnostic exposed")
	}
}

func TestIntegrationIssueSeedDatabaseRollback(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			st := newIssueStore(t)
			if deferred {
				mustExec(t, st, `alter table issues add constraint issue_probe foreign key (assignee) references users(id) deferrable initially deferred`)
			} else {
				mustExec(t, st, `alter table issues add constraint issue_probe check (issue_id <> 'ISSUE-001')`)
			}
			_, err := st.SeedIssues(t.Context(), "issue-team", []Issue{issueFixture()})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || errors.Is(err, ErrIssueSeedCommitUnknown) {
				t.Fatal("known rollback misclassified")
			}
			var count int
			if err := st.pool.QueryRow(t.Context(), `select count(*) from issues`).Scan(&count); err != nil || count != 0 {
				t.Fatal("failed transaction left rows")
			}
			// 非 nil error 时结果计数不作为已提交事实，CLI 必须先检查错误。
		})
	}
}

func TestIntegrationIssueMigrationConstraints(t *testing.T) {
	st := newIssueStore(t)
	item := issueFixture()
	insert := func(v Issue) error {
		_, err := st.pool.Exec(t.Context(), `insert into issues(tenant_id,issue_id,title,description,kind,status,assignee,source) values($1,$2,$3,$4,$5,$6,$7,'seed')`,
			v.TenantID, v.IssueID, v.Title, v.Description, v.Kind, v.Status, v.Assignee)
		return err
	}
	for name, mutate := range map[string]func(*Issue){
		"id": func(v *Issue) { v.IssueID = "bad/id" }, "long id": func(v *Issue) { v.IssueID = strings.Repeat("a", 65) },
		"title blank": func(v *Issue) { v.Title = " " }, "long title": func(v *Issue) { v.Title = strings.Repeat("文", 201) },
		"description blank": func(v *Issue) { v.Description = "" }, "long description": func(v *Issue) { v.Description = strings.Repeat("文", 1366) },
		"kind": func(v *Issue) { v.Kind = "other" }, "status": func(v *Issue) { v.Status = "other" },
		"assignee": func(v *Issue) { v.Assignee = strings.Repeat("人", 65) }, "foreign key": func(v *Issue) { v.TenantID = "absent" },
	} {
		t.Run(name, func(t *testing.T) {
			v := item
			mutate(&v)
			if insert(v) == nil {
				t.Fatal("invalid database row accepted")
			}
		})
	}
	if err := insert(item); err != nil {
		t.Fatal(err)
	}
	if insert(item) == nil {
		t.Fatal("duplicate tenant/id accepted")
	}
	other := item
	other.TenantID = "other-team"
	if err := insert(other); err != nil {
		t.Fatal("same id in another team rejected")
	}
	if _, err := st.pool.Exec(t.Context(), `delete from tenants where id='issue-team'`); err == nil {
		t.Fatal("tenant deletion cascaded")
	}
}

func TestIntegrationIssueMigrationUpgradeRollback(t *testing.T) {
	st, _ := newIntegrationStore(t)
	files, err := migrationFS()
	if err != nil {
		t.Fatal(err)
	}
	migrations, err := loadMigrations(files)
	if err != nil {
		t.Fatal(err)
	}
	history := map[string]string{}
	for _, m := range migrations {
		if m.version < 6 {
			// 校验和基于原始文件字节，不能用解析后修剪过的 SQL 重建历史。
			raw, err := fs.ReadFile(files, m.name)
			if err != nil {
				t.Fatal(err)
			}
			history[m.name] = string(raw)
		}
	}
	if err := migrate(t.Context(), st.pool, st.timeout, mapFSOf(history)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('old-user','old-user','synthetic');
		insert into tenants(id,name,created_by) values('old-team','old-team','old-user')`)
	snapshot := func() string {
		var value string
		if err := st.pool.QueryRow(t.Context(), `select jsonb_build_object(
			'users',(select jsonb_agg(to_jsonb(u)) from users u),
			'tenants',(select jsonb_agg(to_jsonb(t)) from tenants t),
			'versions',(select jsonb_agg(to_jsonb(m) order by version) from schema_migrations m where version<6))::text`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := snapshot()
	script, err := fs.ReadFile(files, "0006_issues.sql")
	if err != nil {
		t.Fatal(err)
	}
	history["0006_issues.sql"] = string(script) + "\nselect * from private_issue_migration_probe;"
	if err := migrate(t.Context(), st.pool, st.timeout, mapFSOf(history)); err == nil {
		t.Fatal("injected migration succeeded")
	}
	if tableExistsIn(t, st, "issues") || countMigrations(t, st) != 5 || before != snapshot() {
		t.Fatal("failed migration changed prior data/history")
	}
	for i := 0; i < 2; i++ {
		if err := st.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := st.pool.QueryRow(t.Context(), `select count(*) from issues`).Scan(&count); err != nil || count != 0 {
			t.Fatal("migration inserted seed data")
		}
		if countMigrations(t, st) != expectedMigrationCount || before != snapshot() {
			t.Fatal("upgrade changed prior rows")
		}
	}
}
