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

func errorLogSeeds(tenant string) []ErrorLog {
	logs := make([]ErrorLog, 500)
	for i := range logs {
		logs[i] = errorLogFixture()
		logs[i].TenantID, logs[i].LogID = tenant, fmt.Sprintf("LOG-%04d", i+1)
		logs[i].OccurredAt = logs[i].OccurredAt.Add(time.Duration(i/2) * 30 * time.Minute)
	}
	return logs
}

func errorLogQuery(tenant string) SearchErrorLogsParams {
	return SearchErrorLogsParams{TenantID: tenant, StartTime: errorLogFixture().OccurredAt, EndTime: errorLogFixture().OccurredAt.Add(7 * 24 * time.Hour), Limit: 20}
}

func TestIntegrationErrorLogSeedAndSearch(t *testing.T) {
	st := newIssueStore(t)
	for _, tenant := range []string{"issue-team", "other-team"} {
		seeds := errorLogSeeds(tenant)
		first, err := st.SeedErrorLogs(t.Context(), tenant, seeds)
		if err != nil || first != (ErrorLogSeedResult{Inserted: 500}) {
			t.Fatal("initial seed failed")
		}
		before, err := st.SearchErrorLogs(t.Context(), errorLogQuery(tenant))
		if err != nil {
			t.Fatal(err)
		}
		repeat, err := st.SeedErrorLogs(t.Context(), tenant, seeds)
		if err != nil || repeat != (ErrorLogSeedResult{Skipped: 500}) {
			t.Fatal("repeat not idempotent")
		}
		after, err := st.SearchErrorLogs(t.Context(), errorLogQuery(tenant))
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("repeat modified rows or timestamps")
		}
		if len(after) != 20 || after[0].LogID != "LOG-0500" || after[1].LogID != "LOG-0499" {
			t.Fatal("unstable order/limit")
		}
	}
	p := errorLogQuery("issue-team")
	p.EndTime = p.StartTime.Add(30 * time.Minute)
	got, err := st.SearchErrorLogs(t.Context(), p)
	if err != nil || len(got) != 2 || got[0].LogID != "LOG-0002" {
		t.Fatal("half-open range or duplicate events lost")
	}
	p.TenantID = "absent"
	if got, err := st.SearchErrorLogs(t.Context(), p); err != nil || got == nil || len(got) != 0 {
		t.Fatal("tenant isolation or empty contract broken")
	}
	p = errorLogQuery("issue-team")
	for _, keyword := range []string{"%", "_", "\\", "'", "synthetic", " timeout "} {
		p.Keyword = keyword
		if got, err := st.SearchErrorLogs(t.Context(), p); err != nil || len(got) != 0 {
			t.Fatal("keyword not literal/case sensitive")
		}
	}
	literal := errorLogFixture()
	literal.LogID = "LITERAL"
	literal.Message = " prefix %_\\' 中文 suffix "
	if _, err := st.SeedErrorLogs(t.Context(), literal.TenantID, []ErrorLog{literal}); err != nil {
		t.Fatal(err)
	}
	p.Keyword = " %_\\' 中文 "
	if got, err := st.SearchErrorLogs(t.Context(), p); err != nil || len(got) != 1 || got[0].LogID != "LITERAL" {
		t.Fatal("literal substring not preserved")
	}
	p.Keyword = ""
	p.Service = "other"
	if got, err := st.SearchErrorLogs(t.Context(), p); err != nil || len(got) != 0 {
		t.Fatal("service not exact")
	}
	p.Service = "auth-api"
	p.ErrorType = "other"
	if got, err := st.SearchErrorLogs(t.Context(), p); err != nil || len(got) != 0 {
		t.Fatal("error type not exact")
	}
	// 冲突批次中包含一个原本缺失的编号，证明不会部分插入；批次外记录不受影响。
	mustExec(t, st, `delete from error_logs where tenant_id='issue-team' and log_id='LOG-0500'`)
	seeds := errorLogSeeds("issue-team")
	seeds[0].Message = "changed"
	if _, err := st.SeedErrorLogs(t.Context(), "issue-team", seeds); !errors.Is(err, ErrErrorLogSeedConflict) {
		t.Fatal("conflict ignored")
	}
	var count int
	if err := st.pool.QueryRow(t.Context(), `select count(*) from error_logs where tenant_id='issue-team' and log_id like 'LOG-%'`).Scan(&count); err != nil || count != 499 {
		t.Fatal("partial batch survived conflict")
	}
	type outcome struct {
		result ErrorLogSeedResult
		err    error
	}
	done := make(chan outcome, 4)
	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			<-start
			r, err := st.SeedErrorLogs(t.Context(), "issue-team", errorLogSeeds("issue-team"))
			done <- outcome{r, err}
		}()
	}
	close(start)
	inserted, skipped := 0, 0
	for i := 0; i < 4; i++ {
		v := <-done
		if v.err != nil {
			t.Fatal(v.err)
		}
		inserted += v.result.Inserted
		skipped += v.result.Skipped
	}
	if inserted != 1 || skipped != 1999 {
		t.Fatal("concurrent seed not serialized")
	}
	if err := st.pool.QueryRow(t.Context(), `select count(*) from error_logs where tenant_id='issue-team'`).Scan(&count); err != nil || count != 501 {
		t.Fatal("outside-batch row changed")
	}
	for _, batch := range [][]ErrorLog{nil, errorLogSeeds("issue-team")[:1:1], errorLogSeeds("other-team"), append(errorLogSeeds("issue-team"), literal)} {
		if len(batch) == 1 {
			batch = append(batch, batch[0])
		}
		if _, err := st.SeedErrorLogs(t.Context(), "issue-team", batch); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("invalid batch accepted")
		}
	}
	if _, err := st.SeedErrorLogs(t.Context(), "absent", errorLogSeeds("absent")); !errors.Is(err, ErrErrorLogSeedTenantNotFound) {
		t.Fatal("missing tenant created")
	}
}

func TestIntegrationErrorLogFailures(t *testing.T) {
	st := newIssueStore(t)
	if _, err := st.SeedErrorLogs(t.Context(), "issue-team", []ErrorLog{errorLogFixture()}); err != nil {
		t.Fatal(err)
	}
	p := errorLogQuery("issue-team")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := st.SearchErrorLogs(ctx, p); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatal("canceled search succeeded")
	}
	tx, err := st.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `lock table error_logs in access exclusive mode`); err != nil {
		t.Fatal(err)
	}
	old := st.timeout
	st.timeout = 30 * time.Millisecond
	got, err := st.SearchErrorLogs(t.Context(), p)
	st.timeout = old
	if rollbackErr := tx.Rollback(t.Context()); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if got != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("database deadline became empty result")
	}
	mustExec(t, st, `alter table error_logs drop constraint error_logs_message_valid; update error_logs set message='';`)
	if got, err := st.SearchErrorLogs(t.Context(), p); !errors.Is(err, ErrInvalidErrorLogData) || got != nil {
		t.Fatal("invalid stored content exposed")
	}
	mustExec(t, st, `update error_logs set message='Synthetic'; alter table error_logs alter column created_at drop default;
		alter table error_logs alter column created_at type text using 'private-invalid'::text`)
	if got, err := st.SearchErrorLogs(t.Context(), p); err == nil || got != nil || strings.Contains(err.Error(), "private-") {
		t.Fatal("scan failure became success or leaked")
	}
	mustExec(t, st, `drop table error_logs`)
	_, err = st.SearchErrorLogs(t.Context(), p)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" || strings.Contains(err.Error(), "does not exist") {
		t.Fatal("database cause lost or exposed")
	}
}

func TestIntegrationErrorLogConstraintsAndRollback(t *testing.T) {
	st := newIssueStore(t)
	insert := func(v ErrorLog) error {
		_, err := st.pool.Exec(t.Context(), `insert into error_logs(tenant_id,log_id,occurred_at,service,error_type,message) values($1,$2,$3,$4,$5,$6)`, v.TenantID, v.LogID, v.OccurredAt, v.Service, v.ErrorType, v.Message)
		return err
	}
	for _, mutate := range []func(*ErrorLog){
		func(v *ErrorLog) { v.TenantID = "absent" }, func(v *ErrorLog) { v.LogID = "../bad" }, func(v *ErrorLog) { v.LogID = strings.Repeat("x", 65) },
		func(v *ErrorLog) { v.Service = "Upper" }, func(v *ErrorLog) { v.ErrorType = "_bad" },
		func(v *ErrorLog) { v.Message = " " }, func(v *ErrorLog) { v.Message = "a\nb" }, func(v *ErrorLog) { v.Message = strings.Repeat("x", 257) },
	} {
		v := errorLogFixture()
		mutate(&v)
		if insert(v) == nil {
			t.Fatal("invalid SQL row accepted")
		}
	}
	for _, stamp := range []string{"infinity", "-infinity", "10000-01-01T00:00:00Z", "0001-01-01 00:00:00+00 BC"} {
		if _, err := st.pool.Exec(t.Context(), `insert into error_logs(tenant_id,log_id,occurred_at,service,error_type,message) values('issue-team','BAD',$1::text::timestamptz,'a','b','c')`, stamp); err == nil {
			t.Fatal("unbounded database timestamp accepted")
		}
	}
	v := errorLogFixture()
	v.OccurredAt = time.Time{}
	if err := insert(v); err != nil {
		t.Fatal("legal lower year rejected")
	}
	if insert(v) == nil {
		t.Fatal("composite key accepted a duplicate")
	}
	// 数据库会话时区不应改变 UTC 年份范围；上界换算成本地时间后可能跨年。
	tx, err := st.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `set local time zone 'Asia/Shanghai'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `insert into error_logs(tenant_id,log_id,occurred_at,service,error_type,message)
		values('issue-team','MAX-YEAR','9999-12-31T23:59:59.999999Z','a','b','Synthetic')`); err != nil {
		t.Fatal("database session timezone rejected valid UTC upper year")
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	v.TenantID = "other-team"
	if insert(v) != nil {
		t.Fatal("same ID other team rejected")
	}
	if _, err := st.pool.Exec(t.Context(), `delete from tenants where id='other-team'`); err == nil {
		t.Fatal("tenant delete cascaded")
	}
	var definition string
	if err := st.pool.QueryRow(t.Context(), `select indexdef from pg_indexes where schemaname=current_schema() and indexname='error_logs_tenant_occurred_idx'`).Scan(&definition); err != nil || !strings.Contains(definition, `log_id COLLATE "C" DESC`) {
		t.Fatal("query index missing")
	}
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", deferred), func(t *testing.T) {
			db := newIssueStore(t)
			if deferred {
				mustExec(t, db, `alter table error_logs add constraint probe foreign key(service) references users(id) deferrable initially deferred`)
			} else {
				mustExec(t, db, `alter table error_logs add constraint probe check(log_id <> 'LOG-0001')`)
			}
			_, err := db.SeedErrorLogs(t.Context(), "issue-team", errorLogSeeds("issue-team"))
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || errors.Is(err, ErrErrorLogSeedCommitUnknown) {
				t.Fatal("known rollback misclassified")
			}
			var count int
			if err := db.pool.QueryRow(t.Context(), `select count(*) from error_logs`).Scan(&count); err != nil || count != 0 {
				t.Fatal("failed batch left records")
			}
		})
	}
}

func TestIntegrationErrorLogMigrationUpgrade(t *testing.T) {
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
		if m.version < 8 {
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
	mustExec(t, st, `insert into users(id,username,password_hash) values('old','old','synthetic');insert into tenants(id,name,created_by) values('old','old','old')`)
	snapshot := func() string {
		var value string
		if err := st.pool.QueryRow(t.Context(), `select jsonb_build_object('users',(select jsonb_agg(to_jsonb(u)) from users u),'tenants',(select jsonb_agg(to_jsonb(t)) from tenants t),'history',(select jsonb_agg(to_jsonb(m) order by version) from schema_migrations m where version<8))::text`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := snapshot()
	script, err := fs.ReadFile(files, "0008_error_logs.sql")
	if err != nil {
		t.Fatal(err)
	}
	history["0008_error_logs.sql"] = string(script) + "\nselect * from missing_probe;"
	if err := migrate(t.Context(), st.pool, st.timeout, mapFSOf(history)); err == nil {
		t.Fatal("bad migration succeeded")
	}
	if tableExistsIn(t, st, "error_logs") || countMigrations(t, st) != 7 || snapshot() != before {
		t.Fatal("failed migration changed old state")
	}
	for i := 0; i < 2; i++ {
		if err := st.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		if countMigrations(t, st) != expectedMigrationCount || snapshot() != before {
			t.Fatal("upgrade changed history")
		}
	}
	var count int
	if err := st.pool.QueryRow(t.Context(), `select count(*) from error_logs`).Scan(&count); err != nil || count != 0 {
		t.Fatal("migration seeded rows")
	}
}
