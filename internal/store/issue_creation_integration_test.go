package store

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestIntegrationCreateIssue(t *testing.T) {
	integrationDSN(t)
	t.Run("idempotency and conflicts", testIssueIdempotencyAndConflicts)
	t.Run("permission and reconcile", testIssuePermissionAndReconcile)
	t.Run("mixed sources", testIssueMixedSources)
	t.Run("constraints", testIssueCreationConstraints)
	t.Run("upgrade", testIssueCreationUpgrade)
	t.Run("invalid stored data", testIssueInvalidEvidence)
	t.Run("revocation", testIssueRevocation)
	t.Run("locks", testIssueCreationLocks)
	t.Run("concurrency", testIssueCreationConcurrency)
	t.Run("lost acknowledgement", testIssueLostAcknowledgement)
	t.Run("database failures", testIssueCreationDatabaseFailures)
}

func newIssueCreationFixture(t *testing.T) (*Store, CreateIssueRequest) {
	t.Helper()
	st := newIssueStore(t)
	mustExec(t, st, `insert into tenants(id,name,created_by) values('local','Local','issue-user');
		insert into memberships(user_id,tenant_id,role) values
		('issue-user','issue-team','developer'), ('issue-user','other-team','maintainer')`)
	return st, createIssueFixtureRequest("op_"+strings.Repeat("a", 32), "NEW-"+strings.Repeat("b", 32))
}

// 事务所有者只存在于测试。写入、提交共用预算；失败和清理异常均不得交付暂定结果。
func createIssueInTx(t *testing.T, st *Store, req CreateIssueRequest) (CreateIssueResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), st.timeout)
	defer cancel()
	tx, err := st.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return CreateIssueResult{}, createIssueError(ctx, "begin issue creation", err)
	}
	return runCreateIssueTx(ctx, tx, req)
}

func runCreateIssueTx(ctx context.Context, tx pgx.Tx, req CreateIssueRequest) (result CreateIssueResult, err error) {
	defer cleanupCreateIssueTx(tx, &result, &err)
	result, err = createIssueTx(ctx, tx, req)
	if err != nil {
		return CreateIssueResult{}, err
	}
	if err := commitCreateIssue(ctx, tx); err != nil {
		return CreateIssueResult{}, err
	}
	return result, nil
}

func cleanupCreateIssueTx(tx pgx.Tx, result *CreateIssueResult, retErr *error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		*result = CreateIssueResult{}
		*retErr = errors.Join(*retErr, createIssueError(ctx, "rollback issue creation", err))
	}
}

func reconcileIssueInTx(t *testing.T, st *Store, req CreateIssueRequest) (result CreateIssueResult, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), st.timeout)
	defer cancel()
	tx, err := st.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return CreateIssueResult{}, createIssueError(ctx, "begin issue reconciliation", err)
	}
	defer cleanupCreateIssueTx(tx, &result, &err)
	return reconcileCreateIssue(ctx, tx, req)
}

func requireIssueDenied(t *testing.T, st *Store, req CreateIssueRequest, want error) {
	t.Helper()
	for _, run := range []func(*testing.T, *Store, CreateIssueRequest) (CreateIssueResult, error){createIssueInTx, reconcileIssueInTx} {
		if got, err := run(t, st, req); !errors.Is(err, want) || got != (CreateIssueResult{}) {
			t.Fatal("write or read-only reconciliation returned a result or wrong denial")
		}
	}
}

func requireIssueCount(t *testing.T, st *Store, want int) {
	t.Helper()
	var count int
	if err := st.pool.QueryRow(t.Context(), `select count(*) from issues`).Scan(&count); err != nil || count != want {
		t.Fatalf("unexpected issue count: got %d, want %d", count, want)
	}
}

func testIssueIdempotencyAndConflicts(t *testing.T) {
	st, req := newIssueCreationFixture(t)
	issueID := req.IssueID
	first, err := createIssueInTx(t, st, req)
	if err != nil || !first.Inserted || first.IssueID != issueID || first.CreatedAt.IsZero() {
		t.Fatal("first creation failed")
	}
	var source, createdBy string
	if err := st.pool.QueryRow(t.Context(), `select source, created_by from issues where tenant_id=$1 and issue_id=$2`, req.TenantID, issueID).Scan(&source, &createdBy); err != nil || source != "created" || createdBy != req.CreatedBy {
		t.Fatal("created source not persisted")
	}
	// 释放池中旧连接，验证重放依赖持久化证据而非进程内连接状态。
	st.pool.Reset()
	replay, err := createIssueInTx(t, st, req)
	if err != nil || replay.Inserted || replay.IssueID != issueID || !replay.CreatedAt.Equal(first.CreatedAt) {
		t.Fatal("replay changed original result")
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('another-user','another-user','test-only');
		insert into memberships(user_id,tenant_id,role) values('another-user','issue-team','admin')`)
	for name, change := range map[string]func(*CreateIssueRequest){
		"creator":     func(r *CreateIssueRequest) { r.CreatedBy = "another-user" },
		"number":      func(r *CreateIssueRequest) { r.IssueID = "NEW-" + strings.Repeat("c", 32) },
		"title":       func(r *CreateIssueRequest) { r.Title += " " },
		"description": func(r *CreateIssueRequest) { r.Description += " " },
		"kind":        func(r *CreateIssueRequest) { r.Kind = IssueKindRequirement },
	} {
		t.Run(name, func(t *testing.T) {
			changed := req
			change(&changed)
			requireIssueDenied(t, st, changed, ErrCreateIssueOperationConflict)
		})
	}
	changed := req
	changed.Status = IssueStatusClosed
	requireIssueDenied(t, st, changed, ErrInvalidInput)
	changed = req
	changed.ToolVersion++
	requireIssueDenied(t, st, changed, ErrCreateIssueUnsupportedVersion)
	other := createIssueFixtureRequest("op_"+strings.Repeat("c", 32), issueID)
	if got, err := createIssueInTx(t, st, other); !errors.Is(err, ErrCreateIssueTargetConflict) || got != (CreateIssueResult{}) {
		t.Fatal("occupied target not rejected")
	}
	if got, err := st.GetIssue(t.Context(), req.TenantID, issueID); !errors.Is(err, ErrIssueNotSeed) || got != (Issue{}) {
		t.Fatal("created issue visible to seed reader")
	}
	if got, err := reconcileIssueInTx(t, st, req); err != nil || got != replay {
		t.Fatal("conflicts changed original evidence")
	}
	other.IssueID = "NEW-" + strings.Repeat("c", 32)
	if got, err := createIssueInTx(t, st, other); err != nil || !got.Inserted {
		t.Fatal("same content with independent keys incorrectly deduplicated")
	}
	req.TenantID = "other-team"
	if got, err := reconcileIssueInTx(t, st, req); !errors.Is(err, ErrCreateIssueReconcileUnconfirmed) || got != (CreateIssueResult{}) {
		t.Fatal("cross-team result disclosed")
	}
	if got, err := createIssueInTx(t, st, req); err != nil || !got.Inserted {
		t.Fatal("other team could not reuse both keys")
	}
	requireIssueCount(t, st, 3)
}

func testIssuePermissionAndReconcile(t *testing.T) {
	st := newIssueStore(t)
	mustExec(t, st, `insert into memberships(user_id,tenant_id,role) values('issue-user','issue-team','viewer')`)
	req := createIssueFixtureRequest("op_"+strings.Repeat("d", 32), "NEW-"+strings.Repeat("e", 32))
	requireIssueDenied(t, st, req, ErrCreateIssuePermissionDenied)
	mustExec(t, st, `update memberships set role='admin' where user_id='issue-user' and tenant_id='issue-team'`)
	first, err := createIssueInTx(t, st, req)
	if err != nil || !first.Inserted {
		t.Fatal("eligible creator denied after promotion")
	}
	reconciled, err := reconcileIssueInTx(t, st, req)
	if err != nil || reconciled.Inserted || reconciled.IssueID != first.IssueID || !reconciled.CreatedAt.Equal(first.CreatedAt) {
		t.Fatal("read-only reconciliation lost original result")
	}
	missing := req
	missing.OperationID = "op_" + strings.Repeat("f", 32)
	if got, err := reconcileIssueInTx(t, st, missing); !errors.Is(err, ErrCreateIssueReconcileUnconfirmed) || got != (CreateIssueResult{}) {
		t.Fatal("missing operation must remain unconfirmed")
	}
	missing.CreatedBy = "absent"
	requireIssueDenied(t, st, missing, ErrCreateIssueIdentityUnavailable)
	missing = req
	missing.TenantID = "absent"
	requireIssueDenied(t, st, missing, ErrCreateIssueTenantUnavailable)
	requireIssueCount(t, st, 1)
}

func testIssueMixedSources(t *testing.T) {
	st, req := newIssueCreationFixture(t)
	ctx := t.Context()
	seed := issueFixture()
	if _, err := st.SeedIssues(ctx, req.TenantID, []Issue{seed}); err != nil {
		t.Fatal("seed setup failed")
	}
	first, err := createIssueInTx(t, st, req)
	if err != nil || !first.Inserted {
		t.Fatal("creation alongside seed failed")
	}
	if got, err := st.SeedIssues(ctx, req.TenantID, []Issue{seed}); err != nil || got != (IssueSeedResult{Skipped: 1}) {
		t.Fatal("unrelated created row prevented reimport")
	}
	next := seed
	next.IssueID = "NEW-" + strings.Repeat("c", 32)
	if got, err := st.SeedIssues(ctx, req.TenantID, []Issue{seed, next}); err != nil || got != (IssueSeedResult{Inserted: 1, Skipped: 1}) {
		t.Fatal("unrelated new seed rejected")
	}
	other := createIssueFixtureRequest("op_"+strings.Repeat("d", 32), next.IssueID)
	if got, err := createIssueInTx(t, st, other); !errors.Is(err, ErrCreateIssueTargetConflict) || got != (CreateIssueResult{}) {
		t.Fatal("seed target overwritten")
	}
	// 即使六个字段完全相同，created 也不是可跳过的种子。
	collision := Issue{TenantID: req.TenantID, IssueID: req.IssueID, Title: req.Title,
		Description: req.Description, Kind: req.Kind, Status: req.Status}
	next.IssueID = "ISSUE-002"
	got, err := st.SeedIssues(ctx, req.TenantID, []Issue{seed, next, collision})
	if !errors.Is(err, ErrIssueSeedConflict) || got != (IssueSeedResult{}) {
		t.Fatal("collision must roll back the entire batch with zero counts")
	}
	if _, err := st.GetIssue(ctx, req.TenantID, next.IssueID); !errors.Is(err, ErrIssueNotFound) {
		t.Fatal("partial batch survived collision")
	}
	first.Inserted = false
	if replay, err := reconcileIssueInTx(t, st, req); err != nil || replay != first {
		t.Fatal("collision changed created record")
	}
	requireIssueCount(t, st, 3)
	mustExec(t, st, `alter table issues drop constraint issues_source_valid;
		alter table issues drop constraint issues_creation_metadata;
		update issues set source='unknown' where issue_id='ISSUE-001'`)
	if got, err := st.GetIssue(ctx, req.TenantID, seed.IssueID); !errors.Is(err, ErrInvalidIssueData) || got != (Issue{}) {
		t.Fatal("unknown source exposed as seed")
	}
}

func testIssueCreationConstraints(t *testing.T) {
	st, req := newIssueCreationFixture(t)
	if _, err := createIssueInTx(t, st, req); err != nil {
		t.Fatal("valid created row rejected")
	}
	const metadata = "issues_creation_metadata"
	for _, tc := range []struct {
		name, change, code, constraint string
	}{
		{"null version", "create_tool_version=null", "23514", metadata},
		{"unsupported version", "create_tool_version=2", "23514", metadata},
		{"short number", "issue_id='NEW-'", "23514", metadata},
		{"uppercase number", "issue_id='NEW-'||repeat('A',32)", "23514", metadata},
		{"closed", "status='closed'", "23514", metadata},
		{"assigned", "assignee='someone'", "23514", metadata},
		{"empty assignee", "assignee=''", "23514", metadata},
		{"null creator", "created_by=null", "23514", metadata},
		{"null operation", "create_operation_id=null", "23514", metadata},
		{"seed with metadata", "source='seed'", "23514", metadata},
		{"missing creator", "created_by='absent'", "23503", "issues_created_by_fk"},
		{"bad operation", "create_operation_id='op_bad'", "23514", "issues_create_operation_valid"},
		{"null source", "source=null", "23502", ""},
		{"bad source", "source='other'", "23514", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 变更表达式全部来自上面的固定夹具；每例使用独立、必回滚的事务。
			ctx, tx := documentTestTx(t, st)
			_, err := tx.Exec(ctx, `update issues set `+tc.change)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.code || tc.constraint != "" && pgErr.ConstraintName != tc.constraint {
				t.Fatal("database did not enforce expected constraint")
			}
		})
	}
	_, err := st.pool.Exec(t.Context(), `insert into issues(tenant_id,issue_id,title,description,kind,status,source,created_by,create_operation_id,create_tool_version)
		select tenant_id, $1, title, description, kind, status, source, created_by, create_operation_id, create_tool_version from issues`,
		"NEW-"+strings.Repeat("c", 32))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "issues_tenant_operation_uidx" {
		t.Fatal("team operation uniqueness not enforced")
	}
	_, err = st.pool.Exec(t.Context(), `insert into issues(tenant_id,issue_id,title,description,kind,status)
		select tenant_id, 'ISSUE-002', title, description, kind, status from issues`)
	if !errors.As(err, &pgErr) || pgErr.Code != "23502" || pgErr.ColumnName != "source" {
		t.Fatal("source must not have an implicit default")
	}
}

func testIssueCreationUpgrade(t *testing.T) {
	st, _ := newIntegrationStore(t)
	files, err := migrationFS()
	if err != nil {
		t.Fatal("missing embedded migrations")
	}
	versions, err := loadMigrations(files)
	if err != nil {
		t.Fatal("unreadable migrations")
	}
	history := map[string]string{}
	for _, m := range versions {
		if m.version < 10 {
			raw, err := fs.ReadFile(files, m.name)
			if err != nil {
				t.Fatal("missing historical migration")
			}
			history[m.name] = string(raw)
		}
	}
	ctx := t.Context()
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err != nil || countMigrations(t, st) != 9 {
		t.Fatal("baseline migration failed")
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('issue-user','issue-user','test-only');
		insert into tenants(id,name,created_by) values('issue-team','Issue team','issue-user')`)
	seed := issueFixture()
	seed.Status = IssueStatusClosed
	hash, err := IssueContentHash(seed)
	if err != nil {
		t.Fatal("invalid old fixture")
	}
	_, err = st.pool.Exec(ctx, `insert into issues(tenant_id,issue_id,title,description,kind,status,assignee)
		values($1,$2,$3,$4,$5,$6,$7)`, seed.TenantID, seed.IssueID, seed.Title, seed.Description, seed.Kind, seed.Status, seed.Assignee)
	if err != nil {
		t.Fatal("old seed insert failed")
	}
	snapshot := func() string {
		var v string
		if err := st.pool.QueryRow(ctx, `select (to_jsonb(i)-'source'-'created_by'-'create_tool_version'-'create_operation_id')::text from issues i`).Scan(&v); err != nil {
			t.Fatal("old data snapshot failed")
		}
		return v
	}
	before := snapshot()
	const name = "0010_issue_creation.sql"
	script, err := fs.ReadFile(files, name)
	if err != nil {
		t.Fatal("missing target migration")
	}
	history[name] = string(script) + "\nselect 1/0;"
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err == nil || countMigrations(t, st) != 9 || snapshot() != before {
		t.Fatal("injected failure did not roll back migration")
	}
	for range 2 {
		if err := st.Migrate(ctx); err != nil || countMigrations(t, st) != expectedMigrationCount || snapshot() != before {
			t.Fatal("upgrade changed old data or migration history")
		}
		var valid bool
		if err := st.pool.QueryRow(ctx, `select source='seed' and created_by is null and create_operation_id is null and create_tool_version is null from issues`).Scan(&valid); err != nil || !valid {
			t.Fatal("incorrect source backfill")
		}
		got, err := st.GetIssue(ctx, seed.TenantID, seed.IssueID)
		after, hashErr := IssueContentHash(got)
		if err != nil || hashErr != nil || after != hash {
			t.Fatal("upgrade changed old approval hash")
		}
	}
}

func testIssueInvalidEvidence(t *testing.T) {
	st, req := newIssueCreationFixture(t)
	if _, err := createIssueInTx(t, st, req); err != nil {
		t.Fatal("creation setup failed")
	}
	// 在隔离 schema 内临时去掉约束制造损坏行，单独证明 Go 层也会拒绝。
	for name, change := range map[string]string{
		"empty assignee": "assignee=''", "assigned": "assignee='someone'",
		"version": "create_tool_version=null", "creator": "created_by=null",
		"status": "status='closed'", "number": "issue_id='NEW-'", "title": "title=chr(9)",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, tx := documentTestTx(t, st)
			if _, err := tx.Exec(ctx, `alter table issues drop constraint issues_creation_metadata; update issues set `+change); err != nil {
				t.Fatal("invalid evidence setup failed")
			}
			for _, run := range []func(context.Context, pgx.Tx, CreateIssueRequest) (CreateIssueResult, error){createIssueTx, reconcileCreateIssue} {
				if got, err := run(ctx, tx, req); !errors.Is(err, ErrInvalidIssueData) || got != (CreateIssueResult{}) {
					t.Fatal("invalid stored evidence treated as valid or normal conflict")
				}
			}
		})
	}
}
