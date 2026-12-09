package store

// FinishRun / FailRun 的真实 PostgreSQL 集成测试。

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// runningRunFixture 创建会话、user 消息与 running Run。
func runningRunFixture(t *testing.T, st *Store, conversationID, key string) Run {
	t.Helper()

	createTestConversation(t, st, testLocalTenant, conversationID, "")
	run, created, err := st.StartRun(context.Background(), startRunParams(conversationID, key, "问题"))
	if err != nil || !created {
		t.Fatalf("StartRun() error=%v created=%v", err, created)
	}
	return run
}

// finishParams 构造一份成功收尾参数。
func finishParams(run Run) FinishRunParams {
	return FinishRunParams{
		TenantID:           testLocalTenant,
		UserID:             testUserID,
		RunID:              run.ID,
		AssistantMessageID: "msg_answer_" + run.ID,
		Answer:             "最终答案",
		AnalysisSummary:    "任务摘要",
		ToolCalls: []FinishToolCallParams{
			{ToolName: "get_current_time", Arguments: []byte(`{"timezone":"UTC"}`), Output: []byte(`{"time":"12:00"}`)},
			{ToolName: "search_project_docs", Arguments: []byte(`{"query":"x"}`), Output: []byte(`{"matches":[]}`)},
		},
		TokenUsage: &TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
}

func TestIntegrationFinishRunSucceeds(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_finish", "k1")

	params := finishParams(run)
	finished, err := st.FinishRun(ctx, params)
	if err != nil {
		t.Fatalf("FinishRun() error = %v, want nil", err)
	}
	if finished.Status != RunStatusSucceeded || finished.AssistantMessageID != params.AssistantMessageID {
		t.Fatalf("finished = %+v", finished)
	}
	if finished.FinishedAt == nil {
		t.Fatal("FinishedAt = nil, want a timestamp")
	}

	var sequence int64
	var role, content string
	if err := st.pool.QueryRow(ctx, `
		select sequence, role, content from messages
		where tenant_id=$1 and conversation_id=$2 and id=$3`,
		testLocalTenant, "conv_finish", params.AssistantMessageID,
	).Scan(&sequence, &role, &content); err != nil {
		t.Fatalf("query assistant message: %v", err)
	}
	if sequence != 2 || role != "assistant" || content != "最终答案" {
		t.Fatalf("assistant = (%d,%s,%q), want (2,assistant,answer)", sequence, role, content)
	}

	var status, summary string
	var prompt, completion, total int64
	var errorCode *string
	if err := st.pool.QueryRow(ctx, `
		select status, analysis_summary, prompt_tokens, completion_tokens, total_tokens, error_code
		from agent_runs where tenant_id=$1 and id=$2`,
		testLocalTenant, run.ID,
	).Scan(&status, &summary, &prompt, &completion, &total, &errorCode); err != nil {
		t.Fatalf("query run: %v", err)
	}
	if status != "succeeded" || summary != "任务摘要" || prompt != 10 || completion != 5 || total != 15 || errorCode != nil {
		t.Fatalf("run row = (%s,%q,%d,%d,%d,%v)", status, summary, prompt, completion, total, errorCode)
	}

	result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
	if err != nil {
		t.Fatalf("GetRunResult() error = %v", err)
	}
	if result.Answer != "最终答案" || len(result.ToolCalls) != 2 {
		t.Fatalf("result = %+v", result)
	}
	if result.ToolCalls[0].Sequence != 1 || result.ToolCalls[1].Sequence != 2 ||
		result.ToolCalls[0].ToolName != "get_current_time" ||
		string(result.ToolCalls[0].Arguments) != `{"timezone": "UTC"}` {
		t.Fatalf("tool calls = %+v", result.ToolCalls)
	}
	if result.Run.TokenUsage == nil || *result.Run.TokenUsage != (TokenUsage{10, 5, 15}) {
		t.Fatalf("TokenUsage = %+v", result.Run.TokenUsage)
	}
}

func TestIntegrationFinishRunWithoutTools(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_notools", "k1")

	params := finishParams(run)
	params.ToolCalls = nil
	params.TokenUsage = nil

	if _, err := st.FinishRun(ctx, params); err != nil {
		t.Fatalf("FinishRun() error = %v", err)
	}

	var tools int
	_ = st.pool.QueryRow(ctx, `select count(*) from tool_calls where tenant_id=$1 and run_id=$2`,
		testLocalTenant, run.ID).Scan(&tools)
	if tools != 0 {
		t.Fatalf("tool calls = %d, want 0", tools)
	}

	result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
	if err != nil {
		t.Fatalf("GetRunResult() error = %v", err)
	}
	if len(result.ToolCalls) != 0 || result.Run.TokenUsage != nil {
		t.Fatalf("result = %+v, want no tools and nil usage", result)
	}
}

func TestIntegrationFailRun(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)

	for _, tc := range []struct {
		name   string
		status RunStatus
		code   string
		stage  string
		op     string
	}{
		{"failed", RunStatusFailed, "AGENT_FAILED", "analysis", "model"},
		{"canceled", RunStatusCanceled, "REQUEST_CANCELED", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			convID := "conv_fail_" + tc.name
			run := runningRunFixture(t, st, convID, "k_"+tc.name)

			failed, err := st.FailRun(ctx, FailRunParams{
				TenantID: testLocalTenant,
				UserID:   testUserID, RunID: run.ID,
				Status: tc.status, ErrorCode: tc.code,
				ErrorStage: tc.stage, ErrorOp: tc.op,
			})
			if err != nil {
				t.Fatalf("FailRun() error = %v", err)
			}
			if failed.Status != tc.status || failed.ErrorCode != tc.code || failed.FinishedAt == nil {
				t.Fatalf("failed = %+v", failed)
			}

			var messages, tools int
			_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`,
				testLocalTenant, convID).Scan(&messages)
			_ = st.pool.QueryRow(ctx, `select count(*) from tool_calls where tenant_id=$1 and run_id=$2`,
				testLocalTenant, run.ID).Scan(&tools)
			if messages != 1 || tools != 0 {
				t.Fatalf("messages=%d tools=%d, want 1 and 0", messages, tools)
			}

			result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
			if err != nil {
				t.Fatalf("GetRunResult() error = %v", err)
			}
			if result.Answer != "" || len(result.ToolCalls) != 0 || result.Run.ErrorCode != tc.code {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestIntegrationCompletionRejectsNonRunning(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_state", "k1")

	params := finishParams(run)
	if _, err := st.FinishRun(ctx, params); err != nil {
		t.Fatalf("first FinishRun() error = %v", err)
	}

	// 重复收尾：哨兵，不覆盖。
	if _, err := st.FinishRun(ctx, params); !errors.Is(err, ErrRunNotRunning) {
		t.Fatalf("second FinishRun error = %v, want ErrRunNotRunning", err)
	}
	if _, err := st.FailRun(ctx, FailRunParams{
		TenantID: testLocalTenant,
		UserID:   testUserID, RunID: run.ID,
		Status: RunStatusFailed, ErrorCode: "AGENT_FAILED",
	}); !errors.Is(err, ErrRunNotRunning) {
		t.Fatalf("FailRun after success error = %v, want ErrRunNotRunning", err)
	}

	// 不存在与跨租户。
	if _, err := st.FinishRun(ctx, FinishRunParams{
		TenantID: testLocalTenant,
		UserID:   testUserID, RunID: "run_missing", AssistantMessageID: "msg_x",
		Answer: "答案", AnalysisSummary: "摘要",
	}); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("missing run error = %v, want ErrRunNotFound", err)
	}
	crossParams := finishParams(run)
	crossParams.TenantID = "other"
	if _, err := st.FinishRun(ctx, crossParams); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("cross tenant error = %v, want ErrRunNotFound", err)
	}
}

func TestIntegrationFinishRunRollsBackOnDuplicateAssistantID(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_dupmsg", "k1")

	if _, err := st.AppendMessage(ctx, AppendMessageParams{
		TenantID: testLocalTenant,
		UserID:   testUserID, ConversationID: "conv_dupmsg",
		ID: "msg_dup", Role: MessageRoleAssistant, Content: "已存在",
	}); err != nil {
		t.Fatalf("AppendMessage() error = %v", err)
	}

	var before time.Time
	_ = st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`,
		testLocalTenant, "conv_dupmsg").Scan(&before)

	params := finishParams(run)
	params.AssistantMessageID = "msg_dup"
	if _, err := st.FinishRun(ctx, params); err == nil {
		t.Fatal("FinishRun() error = nil, want a duplicate message id error")
	}

	var messages, tools int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`,
		testLocalTenant, "conv_dupmsg").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from tool_calls where tenant_id=$1 and run_id=$2`,
		testLocalTenant, run.ID).Scan(&tools)
	if messages != 2 || tools != 0 {
		t.Fatalf("messages=%d tools=%d, want 2 and 0", messages, tools)
	}

	var status string
	_ = st.pool.QueryRow(ctx, `select status from agent_runs where tenant_id=$1 and id=$2`,
		testLocalTenant, run.ID).Scan(&status)
	if status != "running" {
		t.Fatalf("status = %q, want running", status)
	}

	var after time.Time
	_ = st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`,
		testLocalTenant, "conv_dupmsg").Scan(&after)
	if !after.Equal(before) {
		t.Fatalf("updated_at = %v, want rollback to %v", after, before)
	}
}

func TestIntegrationFinishRunRollsBackOnToolConflict(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_duptool", "k1")

	// 预置 tool_2，让 FinishRun 的第二条工具插入冲突。
	if _, err := st.pool.Exec(ctx, `
		insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
		values ($1,$2,'tool_2',2,'preexisting','{}','{}')`,
		testLocalTenant, run.ID); err != nil {
		t.Fatalf("insert conflicting tool: %v", err)
	}

	params := finishParams(run)
	if _, err := st.FinishRun(ctx, params); err == nil {
		t.Fatal("FinishRun() error = nil, want a tool conflict error")
	}

	var messages, tools int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`,
		testLocalTenant, "conv_duptool").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from tool_calls where tenant_id=$1 and run_id=$2`,
		testLocalTenant, run.ID).Scan(&tools)
	if messages != 1 || tools != 1 {
		t.Fatalf("messages=%d tools=%d, want 1 and 1 (only the preexisting tool)", messages, tools)
	}

	var status string
	_ = st.pool.QueryRow(ctx, `select status from agent_runs where tenant_id=$1 and id=$2`,
		testLocalTenant, run.ID).Scan(&status)
	if status != "running" {
		t.Fatalf("status = %q, want running", status)
	}
}

func TestIntegrationConcurrentFinishRun(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_race", "k1")

	type outcome struct {
		err    error
		params FinishRunParams
	}
	results := make(chan outcome, 2)

	for i := 0; i < 2; i++ {
		go func(i int) {
			params := finishParams(run)
			params.AssistantMessageID = fmt.Sprintf("msg_answer_%d", i)
			_, err := st.FinishRun(context.Background(), params)
			results <- outcome{err, params}
		}(i)
	}

	successes, notRunning := 0, 0
	var winner FinishRunParams
	for i := 0; i < 2; i++ {
		res := <-results
		switch {
		case res.err == nil:
			successes++
			winner = res.params
		case errors.Is(res.err, ErrRunNotRunning):
			notRunning++
		default:
			t.Fatalf("unexpected error = %v", res.err)
		}
	}
	if successes != 1 || notRunning != 1 {
		t.Fatalf("successes=%d notRunning=%d, want 1 and 1", successes, notRunning)
	}

	var messages, tools int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`,
		testLocalTenant, "conv_race").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from tool_calls where tenant_id=$1 and run_id=$2`,
		testLocalTenant, run.ID).Scan(&tools)
	if messages != 2 || tools != 2 {
		t.Fatalf("messages=%d tools=%d, want 2 and 2", messages, tools)
	}

	var assistantID string
	_ = st.pool.QueryRow(ctx, `select assistant_message_id from agent_runs where tenant_id=$1 and id=$2`,
		testLocalTenant, run.ID).Scan(&assistantID)
	if assistantID != winner.AssistantMessageID {
		t.Fatalf("assistant id = %q, want the winner %q", assistantID, winner.AssistantMessageID)
	}
}

func TestIntegrationFinishAndFailRace(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_finishfail", "k1")

	type outcome struct {
		kind string
		err  error
	}
	results := make(chan outcome, 2)

	params := finishParams(run)
	go func() {
		_, err := st.FinishRun(context.Background(), params)
		results <- outcome{"finish", err}
	}()
	go func() {
		_, err := st.FailRun(context.Background(), FailRunParams{
			TenantID: testLocalTenant,
			UserID:   testUserID, RunID: run.ID,
			Status: RunStatusFailed, ErrorCode: "AGENT_FAILED",
		})
		results <- outcome{"fail", err}
	}()

	var winners []string
	losers := 0
	for i := 0; i < 2; i++ {
		res := <-results
		switch {
		case res.err == nil:
			winners = append(winners, res.kind)
		case errors.Is(res.err, ErrRunNotRunning):
			losers++
		default:
			t.Fatalf("unexpected error = %v", res.err)
		}
	}
	if len(winners) != 1 || losers != 1 {
		t.Fatalf("winners=%v losers=%d, want 1 winner", winners, losers)
	}

	var status string
	_ = st.pool.QueryRow(ctx, `select status from agent_runs where tenant_id=$1 and id=$2`,
		testLocalTenant, run.ID).Scan(&status)

	var messages, tools int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`,
		testLocalTenant, "conv_finishfail").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from tool_calls where tenant_id=$1 and run_id=$2`,
		testLocalTenant, run.ID).Scan(&tools)

	switch winners[0] {
	case "finish":
		if status != "succeeded" || messages != 2 || tools != 2 {
			t.Fatalf("finish won but status=%s messages=%d tools=%d", status, messages, tools)
		}
	case "fail":
		if status != "failed" || messages != 1 || tools != 0 {
			t.Fatalf("fail won but status=%s messages=%d tools=%d", status, messages, tools)
		}
	}
}

func TestIntegrationCompletionWaitsForRunLock(t *testing.T) {
	st, schema := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_lock_run", "k1")

	baseDSN := integrationDSN(t)
	holder, err := pgx.Connect(ctx, dsnWithSchema(t, baseDSN, schema))
	if err != nil {
		t.Fatalf("connect holder: %v", err)
	}
	defer func() { _ = holder.Close(context.Background()) }()

	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatalf("begin holder tx: %v", err)
	}
	if _, err := tx.Exec(ctx, `select id from agent_runs where tenant_id=$1 and id=$2 for update`,
		testLocalTenant, run.ID); err != nil {
		t.Fatalf("lock run: %v", err)
	}

	shortStore, err := Open(ctx, Config{
		DSN:      dsnWithSchema(t, baseDSN, schema),
		Timeout:  300 * time.Millisecond,
		MaxConns: 2,
	})
	if err != nil {
		t.Fatalf("Open(short timeout) error = %v", err)
	}
	defer shortStore.Close()

	if _, err := shortStore.FinishRun(ctx, finishParams(run)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FinishRun error = %v, want context.DeadlineExceeded", err)
	}

	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback holder tx: %v", err)
	}

	if _, err := st.FinishRun(ctx, finishParams(run)); err != nil {
		t.Fatalf("retry FinishRun error = %v", err)
	}
}

func TestIntegrationFinishRunNormalizesText(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	run := runningRunFixture(t, st, "conv_normalize", "k1")

	params := finishParams(run)
	params.Answer = "  答案  "
	params.AnalysisSummary = "  摘要  "
	params.ToolCalls = nil
	params.TokenUsage = nil

	finished, err := st.FinishRun(ctx, params)
	if err != nil {
		t.Fatalf("FinishRun() error = %v, want nil", err)
	}
	if finished.AnalysisSummary != "摘要" {
		t.Fatalf("finished summary = %q, want trimmed", finished.AnalysisSummary)
	}

	result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
	if err != nil {
		t.Fatalf("GetRunResult() error = %v", err)
	}
	if result.Answer != "答案" || result.Run.AnalysisSummary != "摘要" {
		t.Fatalf("persisted answer/summary = %q/%q, want trimmed", result.Answer, result.Run.AnalysisSummary)
	}
}
