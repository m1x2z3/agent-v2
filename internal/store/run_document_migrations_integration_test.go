package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIntegrationRunDocumentMigrationUpgradeAndRollback(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	core, docs := documentMigrationFiles(t)
	history := map[string]string{"0001_core.sql": core, "0002_documents.sql": docs}
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err != nil {
		t.Fatal(err)
	}
	createTestConversation(t, st, testLocalTenant, "history", "")
	if _, err := st.AppendMessage(ctx, AppendMessageParams{
		TenantID: testLocalTenant, ConversationID: "history", ID: "assistant", Role: MessageRoleAssistant, Content: "历史答案",
	}); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"running", "succeeded", "failed", "canceled"} {
		assistant, code := "", ""
		if status == "succeeded" {
			assistant = "assistant"
		}
		if status == "failed" || status == "canceled" {
			code = "AGENT_FAILED"
		}
		insertRunFixture(t, st, "history", status, status, assistant, code, "", "")
	}
	mustExec(t, st, `insert into tool_calls (tenant_id,run_id,id,sequence,tool_name,arguments,output)
		values ('local','succeeded','tool',1,'fixture','{}','{}')`)
	seedDocumentSchema(t, st, "local", "guide", strings.Repeat("a", 64))
	snapshot := func() []string {
		t.Helper()
		var result []string
		for _, table := range []string{
			"conversations", "messages", "agent_runs", "tool_calls", "documents", "document_versions", "chunks", "schema_migrations",
		} {
			where := ""
			if table == "schema_migrations" {
				where = " where version <= 2"
			}
			var value string
			if err := st.pool.QueryRow(ctx,
				"select coalesce(jsonb_agg(to_jsonb(t)-'mode'-'document_answer' order by to_jsonb(t)::text), '[]'::jsonb)::text from "+table+" t"+where,
			).Scan(&value); err != nil {
				t.Fatal("cannot snapshot history")
			}
			result = append(result, value)
		}
		return result
	}
	before := snapshot()
	script, err := fs.ReadFile(embeddedMigrations, "migrations/0003_document_answer.sql")
	if err != nil {
		t.Fatal(err)
	}
	history["0003_document_answer.sql"] = string(script) + "\nselect * from missing_run_migration_probe;"
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err == nil {
		t.Fatal("injected migration failure was ignored")
	}
	var addedColumns int
	if err := st.pool.QueryRow(ctx, `select count(*) from information_schema.columns
		where table_schema=current_schema() and table_name='agent_runs' and column_name in ('mode','document_answer')`,
	).Scan(&addedColumns); err != nil || addedColumns != 0 || countMigrations(t, st) != 2 {
		t.Fatalf("failed migration left columns or version: columns=%d err=%v", addedColumns, err)
	}
	if !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("failed migration changed historical data")
	}
	// 固定验证 v2 -> v3；后续身份迁移不应改变本用例的版本数和验证范围。
	history["0003_document_answer.sql"] = string(script)
	for i := 0; i < 2; i++ {
		if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err != nil {
			t.Fatal(err)
		}
		if countMigrations(t, st) != 3 || !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("upgrade or rerun modified existing data or migration history")
		}
	}
	for _, status := range []RunStatus{RunStatusRunning, RunStatusSucceeded, RunStatusFailed, RunStatusCanceled} {
		got, err := st.GetRunResult(ctx, testLocalTenant, string(status))
		if err != nil || got.Run.Mode != RunModeAuto || got.Run.DocumentAnswer != nil || got.Run.Status != status {
			t.Fatalf("historical run compatibility: status=%s err=%v", status, err)
		}
	}
	p := startRunParams("history", "unused", "问题")
	p.IdempotencyKey = "key_succeeded"
	if got, created, err := st.StartRun(ctx, p); err != nil || created || got.ID != "succeeded" || got.Mode != RunModeAuto {
		t.Fatalf("historical default-mode replay failed: %v", err)
	}
}

func TestIntegrationRunDocumentMigrationConstraints(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "constraints", "constraints")
	if _, err := st.AppendMessage(context.Background(), AppendMessageParams{
		TenantID: testLocalTenant, ConversationID: run.ConversationID, ID: "assistant",
		Role: MessageRoleAssistant, Content: "答案",
	}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"auto", "documents", "invalid"} {
		for _, status := range []string{"running", "succeeded", "failed", "canceled"} {
			for _, raw := range []any{nil, "null", "{}", "[]", `"text"`} {
				t.Run(fmt.Sprintf("%s/%s/%v", mode, status, raw), func(t *testing.T) {
					ctx, tx := documentTestTx(t, st)
					_, err := tx.Exec(ctx, `update agent_runs set mode=$1,status=$2,document_answer=$3,
						assistant_message_id=case when $2='succeeded' then 'assistant' else null end,
						finished_at=case when $2='running' then null else now() end,
						error_code=case when $2 in ('failed','canceled') then 'AGENT_FAILED' else null end
						where id=$4`, mode, status, raw, run.ID)
					needObject := mode == "documents" && status == "succeeded"
					valid := mode != "invalid" && (needObject && raw == "{}" || !needObject && raw == nil)
					if valid {
						if err != nil {
							t.Fatalf("valid mode/status shape rejected: %v", err)
						}
					} else {
						var pgErr *pgconn.PgError
						if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
							t.Fatalf("expected check violation, got %v", err)
						}
					}
					// 每个子用例回滚到同一个 running 基线；只验证约束，不写入损坏快照。
					if err := tx.Rollback(ctx); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
}
