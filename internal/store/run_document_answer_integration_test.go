package store

// 这些测试使用真实本机 PostgreSQL 的独立 schema，不调用 Embedding 或对话模型。
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func documentRunFixture(t *testing.T, st *Store, key string) (Run, StartRunParams) {
	t.Helper()
	createTestConversation(t, st, testLocalTenant, "conv_"+key, "")
	params := startRunParams("conv_"+key, key, "问题")
	params.Mode = RunModeDocuments
	run, created, err := st.StartRun(context.Background(), params)
	if err != nil || !created || run.Mode != RunModeDocuments {
		t.Fatalf("document StartRun: created=%v mode=%s err=%v", created, run.Mode, err)
	}
	return run, params
}

func documentFinishParams(run Run) FinishRunParams {
	p := finishParams(run)
	p.Mode, p.DocumentAnswer = RunModeDocuments, documentAnswerFixture()
	return p
}

// 包括时间戳、消息序号、工具与 token 的整行快照，用于断言失败/重放没有隐藏写入。
func snapshotRunTables(t *testing.T, st *Store) []string {
	t.Helper()
	var result []string
	for _, table := range []string{"conversations", "messages", "agent_runs", "tool_calls"} {
		var value string
		if err := st.pool.QueryRow(context.Background(),
			"select coalesce(jsonb_agg(to_jsonb(t) order by to_jsonb(t)::text), '[]'::jsonb)::text from "+table+" t",
		).Scan(&value); err != nil {
			t.Fatal("cannot snapshot run tables")
		}
		result = append(result, value)
	}
	return result
}

func TestIntegrationDocumentRunIdempotency(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	original, params := documentRunFixture(t, st, "idem")
	createTestConversation(t, st, testLocalTenant, "other", "")
	before := snapshotRunTables(t, st)
	for _, recovery := range []bool{false, true} {
		for _, change := range []string{"none", "mode", "question", "conversation"} {
			t.Run(fmt.Sprintf("recovery=%v/%s", recovery, change), func(t *testing.T) {
				p := params
				p.RunID, p.UserMessageID, p.RequestID = "unused_run", "unused_msg", "unused_req"
				switch change {
				case "mode":
					p.Mode = RunModeAuto
				case "question":
					p.Question = "另一个问题"
				case "conversation":
					p.ConversationID = "other"
				}
				call := st.StartRun
				if recovery {
					// 单独验证唯一键冲突回滚后的重查入口，避免仅覆盖正常读取分支。
					call = st.replayAfterConflict
				}
				got, created, err := call(context.Background(), p)
				if change == "none" {
					if err != nil || created || got.ID != original.ID || got.Mode != RunModeDocuments {
						t.Fatalf("replay failed: created=%v err=%v", created, err)
					}
				} else if !errors.Is(err, ErrIdempotencyConflict) || created || got.ID != "" {
					t.Fatalf("mismatch did not conflict: created=%v err=%v", created, err)
				}
				if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
					t.Fatal("replay or conflict wrote data")
				}
			})
		}
	}
	// 旧调用方省略模式仍然创建 auto，显式 auto 重放等价；切换 documents 必须冲突。
	auto := runningRunFixture(t, st, "auto_conv", "auto")
	if auto.Mode != RunModeAuto {
		t.Fatal("omitted mode did not default to auto")
	}
	p := startRunParams("auto_conv", "auto", "问题")
	p.Mode = RunModeAuto
	if got, created, err := st.StartRun(context.Background(), p); err != nil || created || got.ID != auto.ID {
		t.Fatalf("explicit auto replay: %v", err)
	}
	p.Mode = RunModeDocuments
	if _, _, err := st.StartRun(context.Background(), p); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("auto -> documents: %v", err)
	}
}

func TestIntegrationDocumentRunRoundTrip(t *testing.T) {
	st, schema := newIntegrationStore(t)
	mustMigrate(t, st)
	ctx := context.Background()
	for _, kind := range []string{"answered", "no_results", "insufficient_evidence", "size_limit"} {
		t.Run(kind, func(t *testing.T) {
			run, start := documentRunFixture(t, st, kind)
			p := documentFinishParams(run)
			if kind == "no_results" || kind == "insufficient_evidence" {
				p.DocumentAnswer = &DocumentAnswer{Status: "refused", Reason: kind, Citations: []DocumentCitation{}}
			}
			if kind == "size_limit" {
				p.DocumentAnswer.Citations[0].HeadingPath = []string{""}
				raw, err := encodeDocumentAnswer(p.DocumentAnswer)
				if err != nil {
					t.Fatal(err)
				}
				p.DocumentAnswer.Citations[0].HeadingPath[0] = strings.Repeat("x", maxDocumentAnswerBytes-len(raw))
			}
			want := cloneDocumentAnswer(p.DocumentAnswer)
			got, err := st.FinishRun(ctx, p)
			if err != nil || got.Mode != RunModeDocuments || !reflect.DeepEqual(got.DocumentAnswer, want) {
				t.Fatalf("finish snapshot: %v", err)
			}
			if kind == "answered" {
				p.DocumentAnswer.Citations[0].HeadingPath[0] = "changed"
				if !reflect.DeepEqual(got.DocumentAnswer, want) {
					t.Fatal("finish result shares input heading slice")
				}
				got.DocumentAnswer.Citations[0].HeadingPath[0] = "changed again"
			}
			// 关闭并重新打开同一 schema 的连接池，证明读取的是持久化数据。
			other, err := Open(ctx, Config{
				DSN: dsnWithSchema(t, integrationDSN(t), schema), Timeout: 10 * time.Second, MaxConns: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			before := snapshotRunTables(t, st)
			replayed, created, err := other.StartRun(ctx, start)
			if err != nil || created || replayed.ID != run.ID || replayed.Status != RunStatusSucceeded {
				t.Fatalf("completed replay: %v", err)
			}
			result, err := other.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
			if err != nil || !reflect.DeepEqual(result.Run.DocumentAnswer, want) ||
				result.Answer != p.Answer || !reflect.DeepEqual(result.Run.TokenUsage, p.TokenUsage) ||
				len(result.ToolCalls) != len(p.ToolCalls) {
				t.Fatalf("query round trip failed: %v", err)
			}
			if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
				t.Fatal("query or replay wrote data")
			}
			if _, err := other.GetRunResult(ctx, "another-tenant", testUserID, run.ID); !errors.Is(err, ErrRunNotFound) {
				t.Fatalf("cross tenant query: %v", err)
			}
		})
	}
	// 本 schema 从未导入文档；快照仍可读取，且当前文档版本变化不会触发重新检索。
	mustExec(t, st, `drop table chunks, documents, document_versions cascade`)
	if _, err := st.GetRunResult(ctx, testLocalTenant, testUserID, "run_answered"); err != nil {
		t.Fatalf("snapshot query unexpectedly depends on document tables: %v", err)
	}
}

func TestIntegrationDocumentRunRollbackAndFailure(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	ctx := context.Background()
	for _, failure := range []string{"wrong_mode", "auto_with_documents", "invalid_snapshot", "oversize", "tool_conflict", "update_failure", "canceled_context"} {
		t.Run(failure, func(t *testing.T) {
			var run Run
			if failure == "auto_with_documents" {
				run = runningRunFixture(t, st, "auto_conv", failure)
			} else {
				run, _ = documentRunFixture(t, st, failure)
			}
			p := documentFinishParams(run)
			callCtx := ctx
			switch failure {
			case "wrong_mode":
				p.Mode, p.DocumentAnswer = RunModeAuto, nil
			case "invalid_snapshot":
				p.DocumentAnswer.Citations[0].StartLine = 0
			case "oversize":
				p.DocumentAnswer.Citations[0].HeadingPath[0] = strings.Repeat("x", maxDocumentAnswerBytes)
			case "tool_conflict":
				// 第二条工具插入失败时，第一条工具和 assistant 消息也必须回滚。
				mustExec(t, st, `insert into tool_calls (tenant_id,run_id,id,sequence,tool_name,arguments,output)
					values ('local','run_tool_conflict','existing',2,'fixture','{}','{}')`)
			case "update_failure":
				// 在最后一条 UPDATE 注入数据库拒绝，证明消息、工具、Usage、快照原子提交。
				mustExec(t, st, `alter table agent_runs add constraint test_reject_finish
					check (id <> 'run_update_failure' or status <> 'succeeded')`)
				defer mustExec(t, st, `alter table agent_runs drop constraint test_reject_finish`)
			case "canceled_context":
				var cancel context.CancelFunc
				callCtx, cancel = context.WithCancel(ctx)
				cancel()
			}
			before := snapshotRunTables(t, st)
			if result, err := st.FinishRun(callCtx, p); err == nil || result.ID != "" {
				t.Fatalf("expected failure without partial result: %v", err)
			}
			if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
				t.Fatal("failed finish left partial data")
			}
		})
	}
	for _, status := range []RunStatus{RunStatusFailed, RunStatusCanceled} {
		run, _ := documentRunFixture(t, st, string(status))
		failed, err := st.FailRun(ctx, FailRunParams{
			TenantID: testLocalTenant,
			UserID:   testUserID, RunID: run.ID, Status: status, ErrorCode: "AGENT_FAILED",
		})
		if err != nil || failed.Mode != RunModeDocuments || failed.DocumentAnswer != nil {
			t.Fatalf("fail document run: %v", err)
		}
		result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
		if err != nil || result.Run.DocumentAnswer != nil || result.Answer != "" ||
			len(result.ToolCalls) != 0 || result.Run.TokenUsage != nil || result.Run.Status != status {
			t.Fatalf("failed run exposed partial result: %v", err)
		}
		if _, err := st.FinishRun(ctx, documentFinishParams(run)); !errors.Is(err, ErrRunNotRunning) {
			t.Fatalf("terminal run was overwritten: %v", err)
		}
	}
}

func TestIntegrationDocumentRunCorruptSnapshot(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	run, _ := documentRunFixture(t, st, "corrupt")
	if _, err := st.FinishRun(context.Background(), documentFinishParams(run)); err != nil {
		t.Fatal(err)
	}
	valid, err := encodeDocumentAnswer(documentAnswerFixture())
	if err != nil {
		t.Fatal(err)
	}
	oversize := documentAnswerFixture()
	oversize.Citations[0].HeadingPath[0] = strings.Repeat("x", maxDocumentAnswerBytes)
	large, err := json.Marshal(oversize)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{}`, `{"status":"refused","reason":"no_results","citations":null}`,
		strings.Replace(string(valid), `"start_byte":0,`, "", 1),
		strings.Replace(string(valid), `"start_byte":0`, `"Start_Byte":0`, 1),
		`{"status":"refused","reason":"no_results","citations":[],"secret":"private"}`, string(large),
	} {
		if _, err := st.pool.Exec(context.Background(),
			`update agent_runs set document_answer=$1 where id=$2`, raw, run.ID); err != nil {
			t.Fatal("failed to inject corrupt snapshot")
		}
		result, err := st.GetRunResult(context.Background(), testLocalTenant, testUserID, run.ID)
		if err == nil || !reflect.DeepEqual(result, RunResult{}) || strings.Contains(err.Error(), "private") {
			t.Fatalf("corrupt snapshot not rejected safely: %v", err)
		}
	}
}

func TestIntegrationDocumentRunTenantIsolation(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	ctx := context.Background()
	run, params := documentRunFixture(t, st, "tenants")
	createTestConversation(t, st, "other", params.ConversationID, "")
	// 相同会话 ID、Run ID 和幂等键在不同租户下独立；模式比较也不能跨租户读取。
	params.TenantID, params.Mode = "other", RunModeAuto
	other, created, err := st.StartRun(ctx, params)
	if err != nil || !created || other.Mode != RunModeAuto {
		t.Fatalf("another tenant could not independently create auto run: %v", err)
	}
	p := documentFinishParams(run)
	p.TenantID = "missing"
	before := snapshotRunTables(t, st)
	if _, err := st.FinishRun(ctx, p); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("missing tenant completion: %v", err)
	}
	p.TenantID = "other"
	if _, err := st.FinishRun(ctx, p); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("document result accepted for other tenant auto run: %v", err)
	}
	if !reflect.DeepEqual(before, snapshotRunTables(t, st)) {
		t.Fatal("wrong tenant or mode completion changed data")
	}
	p.TenantID = testLocalTenant
	if _, err := st.FinishRun(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRunResult(ctx, "other", testUserID, run.ID)
	if err != nil || got.Run.Mode != RunModeAuto || got.Run.Status != RunStatusRunning ||
		got.Run.DocumentAnswer != nil || got.Answer != "" {
		t.Fatalf("other tenant observed document result: %v", err)
	}
	first, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	first.Run.DocumentAnswer.Citations[0].HeadingPath[0] = "changed"
	second, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
	if err != nil || !reflect.DeepEqual(second.Run.DocumentAnswer, p.DocumentAnswer) {
		t.Fatalf("separate queries shared mutable snapshot: %v", err)
	}
}

func TestIntegrationDocumentRunConcurrentModes(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_modes", "")
	start := make(chan struct{})
	type outcome struct {
		run     Run
		created bool
		err     error
	}
	results := make(chan outcome, 2)
	for _, mode := range []RunMode{RunModeAuto, RunModeDocuments} {
		go func() {
			<-start
			p := startRunParams("conv_modes", "same", "问题")
			p.Mode = mode
			run, created, err := st.StartRun(context.Background(), p)
			results <- outcome{run, created, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if !first.created {
		first, second = second, first
	}
	if !first.created || first.err != nil || second.created || !errors.Is(second.err, ErrIdempotencyConflict) {
		t.Fatalf("concurrent modes: first=%v second=%v", first.err, second.err)
	}
	var messages int
	if err := st.pool.QueryRow(context.Background(), `select count(*) from messages`).Scan(&messages); err != nil || messages != 1 {
		t.Fatalf("concurrent mode conflict wrote duplicate messages: count=%d err=%v", messages, err)
	}
}

func TestIntegrationDocumentRunConcurrentCompletion(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("compete_with_failure=%v", fail), func(t *testing.T) {
			st, _ := newIntegrationStore(t)
			mustMigrate(t, st)
			run, _ := documentRunFixture(t, st, "race")
			start := make(chan struct{})
			errs := make(chan error, 2)
			for i := 0; i < 2; i++ {
				go func() {
					<-start
					var err error
					if i == 1 && fail {
						_, err = st.FailRun(context.Background(), FailRunParams{
							TenantID: testLocalTenant,
							UserID:   testUserID, RunID: run.ID, Status: RunStatusFailed, ErrorCode: "AGENT_FAILED",
						})
					} else {
						_, err = st.FinishRun(context.Background(), documentFinishParams(run))
					}
					errs <- err
				}()
			}
			close(start)
			first, second := <-errs, <-errs
			if first != nil {
				first, second = second, first
			}
			if first != nil || !errors.Is(second, ErrRunNotRunning) {
				t.Fatalf("completion winners: %v, %v", first, second)
			}
			got, err := st.GetRunResult(context.Background(), testLocalTenant, testUserID, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var messages int
			if err := st.pool.QueryRow(context.Background(), `select count(*) from messages`).Scan(&messages); err != nil {
				t.Fatal(err)
			}
			switch got.Run.Status {
			case RunStatusSucceeded:
				if messages != 2 || len(got.ToolCalls) != 2 || !reflect.DeepEqual(got.Run.DocumentAnswer, documentAnswerFixture()) {
					t.Fatal("successful winner lost or duplicated snapshot data")
				}
			case RunStatusFailed:
				if !fail || messages != 1 || len(got.ToolCalls) != 0 || got.Run.DocumentAnswer != nil {
					t.Fatal("failed winner retained partial success")
				}
			default:
				t.Fatal("run did not reach a terminal state")
			}
		})
	}
}
