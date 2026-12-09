package store

// StartRun 的真实 PostgreSQL 集成测试：原子性、幂等、冲突与并发。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// startRunParams 构造一组测试参数。
func startRunParams(conversationID, key, question string) StartRunParams {
	return StartRunParams{
		TenantID:       testLocalTenant,
		UserID:         testUserID,
		ConversationID: conversationID,
		RunID:          "run_" + key,
		UserMessageID:  "msg_" + key,
		RequestID:      "req_" + key,
		IdempotencyKey: key,
		Model:          "deepseek-chat",
		Question:       question,
	}
}

func TestIntegrationStartRunCreatesMessageAndRun(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_run", "")

	run, created, err := st.StartRun(ctx, startRunParams("conv_run", "k1", "请分析构建失败"))
	if err != nil {
		t.Fatalf("StartRun() error = %v, want nil", err)
	}
	if !created {
		t.Fatal("created = false, want true")
	}
	if run.Status != RunStatusRunning || run.Model != "deepseek-chat" || run.RequestID != "req_k1" {
		t.Fatalf("run = %+v, want running with original fields", run)
	}

	var role, content string
	var sequence int64
	if err := st.pool.QueryRow(ctx, `
		select sequence, role, content from messages
		where tenant_id = $1 and conversation_id = $2 and id = $3`,
		testLocalTenant, "conv_run", run.UserMessageID,
	).Scan(&sequence, &role, &content); err != nil {
		t.Fatalf("query message: %v", err)
	}
	if sequence != 1 || role != "user" || content != "请分析构建失败" {
		t.Fatalf("message = (%d, %s, %q), want (1, user, question)", sequence, role, content)
	}

	var finishedAt, assistantID *string
	if err := st.pool.QueryRow(ctx, `
		select finished_at::text, assistant_message_id from agent_runs
		where tenant_id = $1 and id = $2`,
		testLocalTenant, run.ID,
	).Scan(&finishedAt, &assistantID); err != nil {
		t.Fatalf("query run: %v", err)
	}
	if finishedAt != nil || assistantID != nil {
		t.Fatalf("finished_at=%v assistant=%v, want both NULL", finishedAt, assistantID)
	}
}

func TestIntegrationStartRunReplaysIdenticalRequest(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_replay", "")

	first, created, err := st.StartRun(ctx, startRunParams("conv_replay", "k1", "  问题  "))
	if err != nil || !created {
		t.Fatalf("first StartRun = (%v, %v), want (nil, true)", err, created)
	}

	// 第一次创建会推进 updated_at；重放必须保持这次之后的值。
	var beforeReplay time.Time
	if err := st.pool.QueryRow(ctx,
		`select updated_at from conversations where tenant_id=$1 and id=$2`,
		testLocalTenant, "conv_replay",
	).Scan(&beforeReplay); err != nil {
		t.Fatalf("query updated_at: %v", err)
	}

	// 重放：新候选 ID、不同 Model、问题首尾空白规范化后仍视为同一请求。
	replayParams := startRunParams("conv_replay", "k1", "问题")
	replayParams.Model = "another-model"

	replayed, created, err := st.StartRun(ctx, replayParams)
	if err != nil {
		t.Fatalf("replay StartRun() error = %v, want nil", err)
	}
	if created {
		t.Fatal("replay created = true, want false")
	}
	if replayed.ID != first.ID || replayed.UserMessageID != first.UserMessageID ||
		replayed.RequestID != first.RequestID || !replayed.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("replay = %+v, want the original run %+v", replayed, first)
	}
	if replayed.Model != "deepseek-chat" {
		t.Fatalf("model = %q, want the original model", replayed.Model)
	}

	var messages, runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`, testLocalTenant, "conv_replay").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs where tenant_id=$1`, testLocalTenant).Scan(&runs)
	if messages != 1 || runs != 1 {
		t.Fatalf("messages=%d runs=%d, want 1 and 1", messages, runs)
	}

	var updatedAt time.Time
	_ = st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`, testLocalTenant, "conv_replay").Scan(&updatedAt)
	if !updatedAt.Equal(beforeReplay) {
		t.Fatalf("updated_at = %v, want unchanged %v", updatedAt, beforeReplay)
	}
}

func TestIntegrationStartRunRejectsPayloadMismatch(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_a", "")
	convB := createTestConversation(t, st, testLocalTenant, "conv_b", "")

	first, created, err := st.StartRun(ctx, startRunParams("conv_a", "k1", "问题一"))
	if err != nil || !created {
		t.Fatalf("first StartRun error=%v created=%v", err, created)
	}

	// 同 key 换问题。
	if _, _, err := st.StartRun(ctx, startRunParams("conv_a", "k1", "问题二")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different question error = %v, want ErrIdempotencyConflict", err)
	}

	// 同 key 换会话。
	if _, _, err := st.StartRun(ctx, startRunParams("conv_b", "k1", "问题一")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different conversation error = %v, want ErrIdempotencyConflict", err)
	}

	// 原记录不变；conv_b 没有消息，updated_at 不变。
	var runID string
	var messages int
	_ = st.pool.QueryRow(ctx, `select id from agent_runs where tenant_id=$1 and idempotency_key=$2`, testLocalTenant, "k1").Scan(&runID)
	if runID != first.ID {
		t.Fatalf("run id = %q, want %q", runID, first.ID)
	}
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`, testLocalTenant, "conv_b").Scan(&messages)
	if messages != 0 {
		t.Fatalf("conv_b messages = %d, want 0", messages)
	}

	var updatedB time.Time
	_ = st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`, testLocalTenant, "conv_b").Scan(&updatedB)
	if !updatedB.Equal(convB.UpdatedAt) {
		t.Fatalf("conv_b updated_at changed to %v", updatedB)
	}
}

func TestIntegrationStartRunDifferentKeySameQuestion(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_two", "")

	first, _, err := st.StartRun(ctx, startRunParams("conv_two", "k1", "同一个问题"))
	if err != nil {
		t.Fatalf("first StartRun error = %v", err)
	}
	second, created, err := st.StartRun(ctx, startRunParams("conv_two", "k2", "同一个问题"))
	if err != nil {
		t.Fatalf("second StartRun error = %v", err)
	}
	if !created || second.ID == first.ID {
		t.Fatalf("second run = %+v created=%v, want a new run", second, created)
	}

	var secondSequence int64
	_ = st.pool.QueryRow(ctx, `select sequence from messages where tenant_id=$1 and conversation_id=$2 and id=$3`,
		testLocalTenant, "conv_two", second.UserMessageID).Scan(&secondSequence)
	if secondSequence != 2 {
		t.Fatalf("second message sequence = %d, want 2", secondSequence)
	}
}

func TestIntegrationStartRunRequestIDConflictRollsBack(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_req", "")

	first := startRunParams("conv_req", "k1", "问题")
	if _, _, err := st.StartRun(ctx, first); err != nil {
		t.Fatalf("first StartRun error = %v", err)
	}

	// 不同幂等键复用 request ID：必须安全失败，不留下孤立用户消息。
	second := startRunParams("conv_req", "k2", "问题")
	second.RequestID = first.RequestID
	if _, _, err := st.StartRun(ctx, second); err == nil {
		t.Fatal("StartRun() with reused request id error = nil, want an error")
	}

	var messages, runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`, testLocalTenant, "conv_req").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs where tenant_id=$1`, testLocalTenant).Scan(&runs)
	if messages != 1 || runs != 1 {
		t.Fatalf("messages=%d runs=%d, want 1 and 1 after rollback", messages, runs)
	}
}

func TestIntegrationStartRunConversationNotFound(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)

	if _, _, err := st.StartRun(ctx, startRunParams("conv_missing", "k1", "问题")); !errors.Is(err, ErrConversationNotFound) {
		t.Fatalf("missing conversation error = %v, want ErrConversationNotFound", err)
	}

	// 跨租户同 ID 也不可见。
	createTestConversation(t, st, testLocalTenant, "conv_owner", "")
	params := startRunParams("conv_owner", "k2", "问题")
	params.TenantID = "other"
	if _, _, err := st.StartRun(ctx, params); !errors.Is(err, ErrConversationNotFound) {
		t.Fatalf("cross tenant error = %v, want ErrConversationNotFound", err)
	}

	var runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if runs != 0 {
		t.Fatalf("runs = %d, want 0", runs)
	}
}

func TestIntegrationStartRunConcurrentSameKey(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_same_key", "")

	const total = 20
	var wg sync.WaitGroup
	results := make(chan struct {
		run     Run
		created bool
		err     error
	}, total)

	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, created, err := st.StartRun(context.Background(), startRunParams("conv_same_key", "k1", "同一个问题"))
			results <- struct {
				run     Run
				created bool
				err     error
			}{run, created, err}
		}()
	}
	wg.Wait()
	close(results)

	createdCount := 0
	ids := map[string]struct{}{}
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent StartRun error = %v, want nil", result.err)
		}
		if result.created {
			createdCount++
		}
		ids[result.run.ID] = struct{}{}
	}
	if createdCount != 1 {
		t.Fatalf("created count = %d, want 1", createdCount)
	}
	if len(ids) != 1 {
		t.Fatalf("run ids = %v, want a single id", ids)
	}

	var messages, runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`, testLocalTenant, "conv_same_key").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if messages != 1 || runs != 1 {
		t.Fatalf("messages=%d runs=%d, want 1 and 1", messages, runs)
	}
}

func TestIntegrationStartRunConcurrentDifferentKeys(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_keys", "")

	const total = 20
	var wg sync.WaitGroup
	errs := make(chan error, total)

	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			_, _, err := st.StartRun(context.Background(), startRunParams("conv_keys", fmt.Sprintf("k%02d", index), "问题"))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent StartRun error = %v, want nil", err)
		}
	}

	rows, err := st.pool.Query(ctx, `
		select sequence from messages where tenant_id=$1 and conversation_id=$2 order by sequence`,
		testLocalTenant, "conv_keys")
	if err != nil {
		t.Fatalf("query sequences: %v", err)
	}
	defer rows.Close()

	var sequences []int64
	for rows.Next() {
		var sequence int64
		if err := rows.Scan(&sequence); err != nil {
			t.Fatalf("scan sequence: %v", err)
		}
		sequences = append(sequences, sequence)
	}
	if len(sequences) != total {
		t.Fatalf("messages = %d, want %d", len(sequences), total)
	}
	for i, got := range sequences {
		if got != int64(i+1) {
			t.Fatalf("sequences = %v, want 1..%d", sequences, total)
		}
	}

	var runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if runs != total {
		t.Fatalf("runs = %d, want %d", runs, total)
	}
}

func TestIntegrationStartRunDifferentConversationsSameKey(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_left", "")
	createTestConversation(t, st, testLocalTenant, "conv_right", "")

	type result struct {
		run Run
		err error
	}
	results := make(chan result, 2)

	for _, convID := range []string{"conv_left", "conv_right"} {
		go func(convID string) {
			run, _, err := st.StartRun(context.Background(), startRunParams(convID, "shared-key", "同一个问题"))
			results <- result{run, err}
		}(convID)
	}

	var successes, conflicts int
	for i := 0; i < 2; i++ {
		res := <-results
		switch {
		case res.err == nil:
			successes++
		case errors.Is(res.err, ErrIdempotencyConflict):
			conflicts++
		default:
			t.Fatalf("unexpected error = %v", res.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d, want 1 and 1", successes, conflicts)
	}

	var runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if runs != 1 {
		t.Fatalf("runs = %d, want 1", runs)
	}
}

func TestIntegrationStartRunTenantsAreIndependent(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_t", "")
	createTestConversation(t, st, "other", "conv_t", "")

	localParams := startRunParams("conv_t", "same-key", "问题")
	localParams.TenantID = testLocalTenant
	otherParams := startRunParams("conv_t", "same-key", "问题")
	otherParams.TenantID = "other"

	if _, created, err := st.StartRun(ctx, localParams); err != nil || !created {
		t.Fatalf("local StartRun error=%v created=%v", err, created)
	}
	if _, created, err := st.StartRun(ctx, otherParams); err != nil || !created {
		t.Fatalf("other tenant StartRun error=%v created=%v", err, created)
	}

	var runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if runs != 2 {
		t.Fatalf("runs = %d, want 2", runs)
	}
}

func TestIntegrationStartRunWaitsForConversationLock(t *testing.T) {
	st, schema := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_lock", "")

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
	if _, err := tx.Exec(ctx, `select id from conversations where tenant_id=$1 and id=$2 for update`,
		testLocalTenant, "conv_lock"); err != nil {
		t.Fatalf("lock conversation: %v", err)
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

	if _, _, err := shortStore.StartRun(ctx, startRunParams("conv_lock", "k1", "问题")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}

	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback holder tx: %v", err)
	}

	// 解锁后同一个 Store 能继续。
	if _, created, err := st.StartRun(ctx, startRunParams("conv_lock", "k1", "问题")); err != nil || !created {
		t.Fatalf("retry StartRun error=%v created=%v", err, created)
	}
}

func TestIntegrationStartRunCanceledContextWritesNothing(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	conv := createTestConversation(t, st, testLocalTenant, "conv_cancel", "")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, err := st.StartRun(canceled, startRunParams("conv_cancel", "k1", "问题")); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}

	var messages, runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`, testLocalTenant, "conv_cancel").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if messages != 0 || runs != 0 {
		t.Fatalf("messages=%d runs=%d, want 0 and 0", messages, runs)
	}

	var updatedAt time.Time
	_ = st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`, testLocalTenant, "conv_cancel").Scan(&updatedAt)
	if !updatedAt.Equal(conv.UpdatedAt) {
		t.Fatalf("updated_at changed to %v, want %v", updatedAt, conv.UpdatedAt)
	}
}

func TestIntegrationReplayAfterConflict(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_rc", "")

	first, created, err := st.StartRun(ctx, startRunParams("conv_rc", "k1", "问题"))
	if err != nil || !created {
		t.Fatalf("first StartRun error=%v created=%v", err, created)
	}

	// 同会话同问题：直接重放。
	replayed, created, err := st.replayAfterConflict(ctx, startRunParams("conv_rc", "k1", "问题"))
	if err != nil {
		t.Fatalf("replayAfterConflict() error = %v, want nil", err)
	}
	if created || replayed.ID != first.ID {
		t.Fatalf("replayed = %+v created=%v, want original run and created=false", replayed, created)
	}

	// 换问题或换会话：冲突。
	if _, _, err := st.replayAfterConflict(ctx, startRunParams("conv_rc", "k1", "另一个问题")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different question error = %v, want ErrIdempotencyConflict", err)
	}
	createTestConversation(t, st, testLocalTenant, "conv_other", "")
	if _, _, err := st.replayAfterConflict(ctx, startRunParams("conv_other", "k1", "问题")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different conversation error = %v, want ErrIdempotencyConflict", err)
	}

	// 键不存在：安全失败，不返回 ErrInvalidInput。
	if _, _, err := st.replayAfterConflict(ctx, startRunParams("conv_rc", "missing-key", "问题")); err == nil {
		t.Fatal("replayAfterConflict(missing key) error = nil, want an error")
	}
}

func TestIntegrationStartRunRollsBackOnDuplicateMessageID(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_dup", "")

	// 先占用消息 ID，让 StartRun 的消息插入失败。
	if _, err := st.AppendMessage(ctx, AppendMessageParams{
		TenantID:       testLocalTenant,
		UserID:         testUserID,
		ConversationID: "conv_dup",
		ID:             "msg_dup",
		Role:           MessageRoleUser,
		Content:        "占位",
	}); err != nil {
		t.Fatalf("AppendMessage() error = %v", err)
	}

	var before time.Time
	if err := st.pool.QueryRow(ctx,
		`select updated_at from conversations where tenant_id=$1 and id=$2`,
		testLocalTenant, "conv_dup",
	).Scan(&before); err != nil {
		t.Fatalf("query updated_at: %v", err)
	}

	params := startRunParams("conv_dup", "k1", "问题")
	params.UserMessageID = "msg_dup"
	if _, _, err := st.StartRun(ctx, params); err == nil {
		t.Fatal("StartRun() error = nil, want a duplicate message id error")
	}

	var messages, runs int
	_ = st.pool.QueryRow(ctx, `select count(*) from messages where tenant_id=$1 and conversation_id=$2`, testLocalTenant, "conv_dup").Scan(&messages)
	_ = st.pool.QueryRow(ctx, `select count(*) from agent_runs`).Scan(&runs)
	if messages != 1 || runs != 0 {
		t.Fatalf("messages=%d runs=%d, want 1 and 0", messages, runs)
	}

	var after time.Time
	_ = st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`, testLocalTenant, "conv_dup").Scan(&after)
	if !after.Equal(before) {
		t.Fatalf("updated_at = %v, want rollback to %v", after, before)
	}
}

// insertRunFixture 直接插入一条终态/中间态 Run，供只读模型测试使用。
func insertRunFixture(
	t *testing.T,
	st *Store,
	conversationID, runID, status string,
	assistantMessageID string,
	errorCode string,
	errorStage string,
	errorOp string,
) {
	t.Helper()

	tenantID := testLocalTenant

	// 先写触发 Run 的 user 消息，满足外键。
	if _, err := st.AppendMessage(context.Background(), AppendMessageParams{
		TenantID:       tenantID,
		UserID:         testUserID,
		ConversationID: conversationID,
		ID:             "msg_" + runID,
		Role:           MessageRoleUser,
		Content:        "问题",
	}); err != nil {
		t.Fatalf("append fixture user message: %v", err)
	}

	var assistant any
	if assistantMessageID != "" {
		assistant = assistantMessageID
	}
	var code, stage, op any
	if errorCode != "" {
		code = errorCode
	}
	if errorStage != "" {
		stage = errorStage
	}
	if errorOp != "" {
		op = errorOp
	}

	if _, err := st.pool.Exec(context.Background(), `
		insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, assistant_message_id,
			 request_id, idempotency_key, status, model, analysis_summary,
			 error_code, error_stage, error_op, created_by,
			 prompt_tokens, completion_tokens, total_tokens, finished_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,10,5,15,
		        case when $8 = 'running' then null else now() end)`,
		tenantID, runID, conversationID, "msg_"+runID, assistant,
		"req_"+runID, "key_"+runID, status, "deepseek-chat", "摘要",
		code, stage, op, testUserID,
	); err != nil {
		t.Fatalf("insert run fixture: %v", err)
	}
}

func TestIntegrationGetRunResultSucceeded(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_get", "")

	if _, err := st.AppendMessage(ctx, AppendMessageParams{
		TenantID: testLocalTenant,
		UserID:   testUserID, ConversationID: "conv_get",
		ID: "msg_answer", Role: MessageRoleAssistant, Content: "最终答案",
	}); err != nil {
		t.Fatalf("append assistant message: %v", err)
	}

	insertRunFixture(t, st, "conv_get", "run_get", "succeeded", "msg_answer", "", "", "")

	for i, content := range []string{`{"a":1}`, `{"b":2}`} {
		if _, err := st.pool.Exec(ctx, `
			insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
			values ($1,$2,$3,$4,$5,$6,$6)`,
			testLocalTenant, "run_get", fmt.Sprintf("tool_%d", i+1), i+1,
			"get_current_time", content,
		); err != nil {
			t.Fatalf("insert tool call: %v", err)
		}
	}

	result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, "run_get")
	if err != nil {
		t.Fatalf("GetRunResult() error = %v, want nil", err)
	}
	if result.Answer != "最终答案" {
		t.Fatalf("Answer = %q, want the assistant message", result.Answer)
	}
	if result.Run.Status != RunStatusSucceeded || result.Run.AssistantMessageID != "msg_answer" {
		t.Fatalf("Run = %+v", result.Run)
	}
	if result.Run.AnalysisSummary != "摘要" || result.Run.Model != "deepseek-chat" {
		t.Fatalf("summary/model = %+v", result.Run)
	}
	if result.Run.TokenUsage == nil || *result.Run.TokenUsage != (TokenUsage{10, 5, 15}) {
		t.Fatalf("TokenUsage = %+v, want {10 5 15}", result.Run.TokenUsage)
	}
	if result.Run.FinishedAt == nil {
		t.Fatal("FinishedAt = nil, want a timestamp")
	}
	if len(result.ToolCalls) != 2 || result.ToolCalls[0].Sequence != 1 || result.ToolCalls[1].Sequence != 2 {
		t.Fatalf("ToolCalls = %+v, want ordered 1,2", result.ToolCalls)
	}
	if result.ToolCalls[0].ToolName != "get_current_time" {
		t.Fatalf("ToolName = %q", result.ToolCalls[0].ToolName)
	}

	// 返回的 RawMessage 不能与数据库/后续查询共享底层数组。
	if len(result.ToolCalls[0].Arguments) == 0 {
		t.Fatal("ToolCall arguments are empty")
	}
	result.ToolCalls[0].Arguments[0] = 'X'

	again, err := st.GetRunResult(ctx, testLocalTenant, testUserID, "run_get")
	if err != nil {
		t.Fatalf("second GetRunResult() error = %v", err)
	}
	if again.ToolCalls[0].Arguments[0] == 'X' {
		t.Fatal("ToolCall arguments share the same underlying array")
	}
}

func TestIntegrationGetRunResultTerminalStates(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_terminal", "")

	insertRunFixture(t, st, "conv_terminal", "run_failed", "failed", "", "AGENT_FAILED", "analysis", "model")
	insertRunFixture(t, st, "conv_terminal", "run_canceled", "canceled", "", "REQUEST_CANCELED", "", "")

	for _, tc := range []struct {
		runID     string
		wantCode  string
		wantStage string
	}{
		{"run_failed", "AGENT_FAILED", "analysis"},
		{"run_canceled", "REQUEST_CANCELED", ""},
	} {
		t.Run(tc.runID, func(t *testing.T) {
			result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, tc.runID)
			if err != nil {
				t.Fatalf("GetRunResult() error = %v", err)
			}
			if result.Answer != "" || len(result.ToolCalls) != 0 {
				t.Fatalf("Answer/ToolCalls = %q/%d, want empty", result.Answer, len(result.ToolCalls))
			}
			if result.Run.ErrorCode != tc.wantCode || result.Run.ErrorStage != tc.wantStage {
				t.Fatalf("error fields = %+v, want code=%q stage=%q", result.Run, tc.wantCode, tc.wantStage)
			}
			if result.Run.FinishedAt == nil {
				t.Fatal("FinishedAt = nil for a terminal run")
			}
		})
	}
}

func TestIntegrationGetRunResultRunningAndCrossTenant(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_running", "")

	run, _, err := st.StartRun(ctx, startRunParams("conv_running", "k1", "问题"))
	if err != nil {
		t.Fatalf("StartRun() error = %v", err)
	}

	result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, run.ID)
	if err != nil {
		t.Fatalf("GetRunResult(running) error = %v", err)
	}
	if result.Answer != "" || len(result.ToolCalls) != 0 || result.Run.TokenUsage != nil {
		t.Fatalf("running result = %+v, want empty answer/tools/usage", result)
	}

	if _, err := st.GetRunResult(ctx, "other", testUserID, run.ID); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("cross tenant error = %v, want ErrRunNotFound", err)
	}
	if _, err := st.GetRunResult(ctx, testLocalTenant, testUserID, "run_missing"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("missing run error = %v, want ErrRunNotFound", err)
	}
}

func TestIntegrationGetRunResultPartialTokensFail(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	mustMigrate(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_tokens", "")

	insertRunFixture(t, st, "conv_tokens", "run_partial", "running", "", "", "", "")
	if _, err := st.pool.Exec(ctx,
		`update agent_runs
		 set prompt_tokens = 1, completion_tokens = null, total_tokens = null
		 where tenant_id=$1 and id=$2`,
		testLocalTenant, "run_partial"); err != nil {
		t.Fatalf("update partial tokens: %v", err)
	}

	if _, err := st.GetRunResult(ctx, testLocalTenant, testUserID, "run_partial"); err == nil {
		t.Fatal("GetRunResult() error = nil, want an inconsistent token error")
	}
}
