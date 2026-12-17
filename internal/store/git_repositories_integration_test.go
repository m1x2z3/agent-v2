package store

import (
	"context"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func gitRepositoryStore(t *testing.T) *Store {
	t.Helper()
	st, _ := newIntegrationStore(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('repo-owner','repo-owner','test-only');
		insert into tenants(id,name,created_by) values('team-a','A','repo-owner'),('team-b','B','repo-owner')`)
	return st
}

func TestIntegrationGitRepositoryLifecycle(t *testing.T) {
	st := gitRepositoryStore(t)
	p := gitRegistrationFixture()
	ctx := t.Context()
	result, err := st.RegisterGitRepository(ctx, p)
	if err != nil || !result.Created {
		t.Fatalf("登记失败: %v", err)
	}
	before, err := st.GetEnabledGitRepository(ctx, p.TenantID, p.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	result, err = st.RegisterGitRepository(ctx, p)
	after, readErr := st.GetEnabledGitRepository(ctx, p.TenantID, p.RepositoryID)
	if err != nil || readErr != nil || result.Created || !reflect.DeepEqual(before, after) {
		t.Fatal("重复登记不幂等")
	}
	for _, other := range []GitRepositoryRegistration{
		{"repo-b", "team-a", "B", "/synthetic/b", "1:3"},
		{"repo-c", "team-b", "C", "/synthetic/c", "1:4"},
	} {
		if _, err := st.RegisterGitRepository(ctx, other); err != nil {
			t.Fatal("多团队/多仓库登记失败", err)
		}
	}
	for _, pair := range [][2]string{{"team-a", "repo-c"}, {"team-b", "repo-a"}, {"team-a", "absent"}} {
		if _, err := st.GetEnabledGitRepository(ctx, pair[0], pair[1]); !errors.Is(err, ErrGitRepositoryNotFound) {
			t.Fatal("越权或不存在读取未隔离")
		}
	}
	for _, mutate := range []func(*GitRepositoryRegistration){
		func(p *GitRepositoryRegistration) { p.Name = "changed" },
		func(p *GitRepositoryRegistration) { p.TenantID = "team-b" },
		func(p *GitRepositoryRegistration) { p.RepositoryID = "new-id" },
		func(p *GitRepositoryRegistration) { p.RepositoryID = "new-id"; p.LocalPath = "/another" },
	} {
		changed := p
		mutate(&changed)
		if _, err := st.RegisterGitRepository(ctx, changed); !errors.Is(err, ErrGitRepositoryConflict) {
			t.Fatalf("冲突未拒绝: %v", err)
		}
	}
	unknown := GitRepositoryRegistration{"new-id", "absent", "New", "/new", "2:3"}
	if _, err := st.RegisterGitRepository(ctx, unknown); !errors.Is(err, ErrGitRepositoryTenantNotFound) {
		t.Fatal("不存在团队被隐式创建")
	}
	for range 2 {
		if err := st.SetGitRepositoryEnabled(ctx, "team-a", "repo-a", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.RegisterGitRepository(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetEnabledGitRepository(ctx, "team-a", "repo-a"); !errors.Is(err, ErrGitRepositoryNotFound) {
		t.Fatal("重复登记恢复了停用仓库")
	}
	if err := st.SetGitRepositoryEnabled(ctx, "team-b", "repo-a", true); !errors.Is(err, ErrGitRepositoryNotFound) {
		t.Fatal("跨团队启用成功")
	}
	if err := st.SetGitRepositoryEnabled(ctx, "team-a", "repo-a", true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetEnabledGitRepository(ctx, "team-a", "repo-a"); err != nil {
		t.Fatal("重新启用不可见")
	}
}

func TestIntegrationGitRepositoryConcurrentRegistration(t *testing.T) {
	st := gitRepositoryStore(t)
	type outcome struct {
		result GitRepositoryRegisterResult
		err    error
	}
	start, done := make(chan struct{}), make(chan outcome, 8)
	for range 8 {
		go func() {
			<-start
			r, e := st.RegisterGitRepository(t.Context(), gitRegistrationFixture())
			done <- outcome{r, e}
		}()
	}
	close(start)
	created := 0
	for range 8 {
		r := <-done
		if r.err != nil {
			t.Error(r.err)
		}
		if r.result.Created {
			created++
		}
	}
	var count int
	if err := st.pool.QueryRow(t.Context(), "select count(*) from git_repositories").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if created != 1 || count != 1 {
		t.Fatalf("并发登记重复: created=%d rows=%d", created, count)
	}
}

func TestIntegrationGitRepositoryFailures(t *testing.T) {
	st := gitRepositoryStore(t)
	p := gitRegistrationFixture()
	if _, err := st.RegisterGitRepository(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	// 独立事务锁住表，制造真正的 Store 局部超时，不依赖 sleep 猜测 SQL 时序。
	tx, err := st.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), "lock table git_repositories in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	old := st.timeout
	st.timeout = 30 * time.Millisecond
	_, err = st.GetEnabledGitRepository(t.Context(), "team-a", "repo-a")
	st.timeout = old
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("数据库期限丢失: %v", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, st, `update git_repositories set local_path='relative-private-path'`)
	if _, err := st.GetEnabledGitRepository(t.Context(), "team-a", "repo-a"); !errors.Is(err, ErrInvalidGitRepositoryData) {
		t.Fatal("脏记录被返回")
	}
	mustExec(t, st, "drop table git_repositories")
	_, err = st.GetEnabledGitRepository(t.Context(), "team-a", "repo-a")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" || strings.Contains(err.Error(), "does not exist") {
		t.Fatal("数据库故障分类或脱敏失败")
	}
}

func TestIntegrationGitRepositoryMigrationUpgrade(t *testing.T) {
	st, _ := newIntegrationStore(t)
	files, err := migrationFS()
	if err != nil {
		t.Fatal(err)
	}
	ms, err := loadMigrations(files)
	if err != nil {
		t.Fatal(err)
	}
	history := map[string]string{}
	for _, m := range ms {
		if m.version < 7 {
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
	mustExec(t, st, `insert into users(id,username,password_hash) values('old-user','old-user','test-only');
		insert into tenants(id,name,created_by) values('old-team','Old','old-user')`)
	snapshot := func() string {
		var value string
		if err := st.pool.QueryRow(t.Context(), `select jsonb_build_object(
			'users',(select jsonb_agg(to_jsonb(u)) from users u),
			'tenants',(select jsonb_agg(to_jsonb(t)) from tenants t),
			'migrations',(select jsonb_agg(to_jsonb(m) order by version) from schema_migrations m where version<7))::text`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := snapshot()
	raw, err := fs.ReadFile(files, "0007_git_repositories.sql")
	if err != nil {
		t.Fatal(err)
	}
	history["0007_git_repositories.sql"] = string(raw) + "\nselect * from nonexistent_git_probe;"
	if err := migrate(t.Context(), st.pool, st.timeout, mapFSOf(history)); err == nil {
		t.Fatal("故障迁移成功")
	}
	if tableExistsIn(t, st, "git_repositories") || countMigrations(t, st) != 6 || snapshot() != before {
		t.Fatal("失败迁移未完整回滚")
	}
	for range 2 {
		if err := st.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := st.pool.QueryRow(t.Context(), "select count(*) from git_repositories").Scan(&n); err != nil || n != 0 {
			t.Fatal("迁移插入了默认仓库")
		}
		if countMigrations(t, st) != expectedMigrationCount || snapshot() != before {
			t.Fatal("升级改变已有业务数据")
		}
	}
}

func TestIntegrationGitRepositoryConstraints(t *testing.T) {
	st := gitRepositoryStore(t)
	insert := func(p GitRepositoryRegistration) error {
		_, err := st.pool.Exec(t.Context(), `insert into git_repositories(repository_id,tenant_id,name,local_path,directory_identity) values($1,$2,$3,$4,$5)`,
			p.RepositoryID, p.TenantID, p.Name, p.LocalPath, p.DirectoryIdentity)
		return err
	}
	for _, mutate := range []func(*GitRepositoryRegistration){
		func(p *GitRepositoryRegistration) { p.RepositoryID = "INVALID" },
		func(p *GitRepositoryRegistration) { p.TenantID = "missing" },
		func(p *GitRepositoryRegistration) { p.Name = strings.Repeat("文", 201) },
		func(p *GitRepositoryRegistration) { p.LocalPath = strings.Repeat("x", 2049) },
		func(p *GitRepositoryRegistration) { p.DirectoryIdentity = "bad" },
	} {
		p := gitRegistrationFixture()
		mutate(&p)
		if insert(p) == nil {
			t.Fatal("数据库约束未生效")
		}
	}
	p := gitRegistrationFixture()
	if err := insert(p); err != nil {
		t.Fatal(err)
	}
	if insert(p) == nil {
		t.Fatal("主键未生效")
	}
	p.RepositoryID = "alias"
	if insert(p) == nil {
		t.Fatal("路径唯一约束未生效")
	}
	p.LocalPath = "/other"
	if insert(p) == nil {
		t.Fatal("目录身份唯一约束未生效")
	}
	if _, err := st.pool.Exec(t.Context(), "delete from tenants where id='team-a'"); err == nil {
		t.Fatal("删除团队级联删除仓库")
	}
}
