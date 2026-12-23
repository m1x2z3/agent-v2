package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func prepareAsyncRunFixture(t *testing.T, st *Store) {
	t.Helper()

	// 先建立真实账号、团队和成员角色，StartAsyncRun 会在事务内重新锁定并校验这些关系。
	mustExec(t, st, `
		insert into users(id,username,password_hash) values
			('test-user','test-user','fixture-hash'),
			('reviewer','reviewer','fixture-hash');
		insert into tenants(id,name,created_by) values ('local','Local','test-user');
		insert into memberships(user_id,tenant_id,role) values
			('test-user','local','developer'),
			('reviewer','local','maintainer')`)
}

func asyncRunParams(conversationID, key string, mode RunMode) StartAsyncRunParams {
	// 这些参数模拟可信服务端快照；调用方不能直接指定异步状态、输入摘要或投递事实。
	params := StartAsyncRunParams{
		TenantID:       testLocalTenant,
		UserID:         testUserID,
		ConversationID: conversationID,
		RunID:          "async_" + key,
		UserMessageID:  "msg_" + key,
		RequestID:      "req_" + key,
		IdempotencyKey: key,
		Model:          "deepseek-chat",
		Question:       "请分析异步任务",
		Mode:           mode,
		Execution: AsyncExecutionParams{
			ContractVersion:     asyncContractVersion,
			ProfileHash:         strings.Repeat("a", asyncProfileHashLength),
			TaskBudget:          5 * time.Minute,
			CredentialExpiresAt: time.Now().UTC().Add(time.Hour),
		},
	}
	if mode == RunModeCreateIssue {
		params.RunID = "run_00000000-0000-4000-8000-000000000001"
		params.ApproverUserID = "reviewer"
	}
	return params
}

func TestIntegrationAsyncRunCreatesAndReplays(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	prepareAsyncRunFixture(t, st)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		mode RunMode
	}{
		{"auto", RunModeAuto},
		{"documents", RunModeDocuments},
		{"create_issue", RunModeCreateIssue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 每种业务模式都必须只落一条用户消息和一条 queued Run，create_issue 不能提前生成审批单。
			key := "async_" + tc.name
			conversationID := "conv_" + tc.name
			createTestConversation(t, st, testLocalTenant, conversationID, "")
			params := asyncRunParams(conversationID, key, tc.mode)
			first, created, err := st.StartAsyncRun(ctx, params)
			if err != nil || !created {
				t.Fatalf("first StartAsyncRun = (%+v, %v, %v), want created", first, created, err)
			}
			if first.Status != RunStatusQueued || first.Mode != tc.mode || first.Async == nil ||
				first.Async.DispatchStatus != AsyncDispatchStatusPending ||
				first.Async.ProfileHash != params.Execution.ProfileHash {
				t.Fatalf("first run = %+v, want queued/pending async snapshot", first)
			}
			if tc.mode == RunModeCreateIssue &&
				(first.DraftDeadlineAt == nil || !first.DraftDeadlineAt.Equal(first.Async.DeadlineAt) || first.ExecutionVersion != 1) {
				t.Fatalf("create_issue async workflow fields = %+v", first)
			}

			// 重放允许更换调用方候选 ID、模型和服务端快照，但不能刷新原期限、消息或持久化摘要。
			replay := params
			replay.RunID, replay.UserMessageID, replay.RequestID = "unused", "unused-msg", "unused-req"
			replay.Model = "another-model"
			replay.Execution.ProfileHash = strings.Repeat("b", asyncProfileHashLength)
			replayed, created, err := st.StartAsyncRun(ctx, replay)
			if err != nil || created || replayed.ID != first.ID ||
				!replayed.CreatedAt.Equal(first.CreatedAt) ||
				!replayed.Async.DeadlineAt.Equal(first.Async.DeadlineAt) ||
				replayed.Async.ProfileHash != first.Async.ProfileHash ||
				replayed.Async.InputHash != first.Async.InputHash {
				t.Fatalf("replay = (%+v, %v, %v), changed original snapshot", replayed, created, err)
			}

			var messages, runs, approvals, tools, issues int
			if err := st.pool.QueryRow(ctx,
				`select count(*) from messages where tenant_id=$1 and conversation_id=$2`,
				testLocalTenant, conversationID).Scan(&messages); err != nil {
				t.Fatalf("count messages: %v", err)
			}
			if err := st.pool.QueryRow(ctx,
				`select count(*) from agent_runs where tenant_id=$1 and conversation_id=$2`,
				testLocalTenant, conversationID).Scan(&runs); err != nil {
				t.Fatalf("count agent_runs: %v", err)
			}
			for query, target := range map[string]*int{
				"approvals":  &approvals,
				"tool_calls": &tools,
				"issues":     &issues,
			} {
				if err := st.pool.QueryRow(ctx, "select count(*) from "+query).Scan(target); err != nil {
					t.Fatalf("count %s: %v", query, err)
				}
			}
			if messages != 1 || runs != 1 || approvals != 0 || tools != 0 || issues != 0 {
				t.Fatalf("persisted counts = messages:%d runs:%d approvals:%d tools:%d issues:%d",
					messages, runs, approvals, tools, issues)
			}

			// 详情读取必须保留 queued 和内部快照；列表只返回元数据，不把 queued 派生成失败。
			result, err := st.GetRunResult(ctx, testLocalTenant, testUserID, first.ID)
			if err != nil || result.Run.Status != RunStatusQueued || result.Run.Async == nil ||
				result.Answer != "" || len(result.ToolCalls) != 0 {
				t.Fatalf("GetRunResult = (%+v, %v), want queued without result", result, err)
			}
			summaries, err := st.ListRuns(ctx, ListRunsParams{
				TenantID: testLocalTenant, UserID: testUserID, ConversationID: conversationID, Limit: 10,
			})
			if err != nil || len(summaries) != 1 || summaries[0].Status != RunStatusQueued {
				t.Fatalf("ListRuns = (%+v, %v), want one queued summary", summaries, err)
			}
		})
	}
}

func TestIntegrationAsyncRunConflictsAndQueuedGuards(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	prepareAsyncRunFixture(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_conflict", "")
	ctx := context.Background()

	asyncParams := asyncRunParams("conv_conflict", "same-key", RunModeAuto)
	asyncRun, created, err := st.StartAsyncRun(ctx, asyncParams)
	if err != nil || !created {
		t.Fatalf("async StartAsyncRun = (%+v, %v, %v)", asyncRun, created, err)
	}

	// 同一租户、用户和幂等键不能在同步与异步两种执行方式之间互相重放。
	syncParams := startRunParams("conv_conflict", "same-key", asyncParams.Question)
	if _, _, err := st.StartRun(ctx, syncParams); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("sync replay of async key = %v, want ErrIdempotencyConflict", err)
	}

	syncFirst := startRunParams("conv_conflict", "sync-first", "同步问题")
	if _, created, err := st.StartRun(ctx, syncFirst); err != nil || !created {
		t.Fatalf("sync-first StartRun = (%v, %v)", err, created)
	}
	asyncConflict := asyncRunParams("conv_conflict", "sync-first", RunModeAuto)
	asyncConflict.RunID = "async_sync_first"
	asyncConflict.UserMessageID = "msg_async_sync_first"
	asyncConflict.RequestID = "req_async_sync_first"
	asyncConflict.Question = syncFirst.Question
	if _, _, err := st.StartAsyncRun(ctx, asyncConflict); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("async replay of sync key = %v, want ErrIdempotencyConflict", err)
	}

	// 既有同步收尾入口只能锁定 running，因此 queued 不会被写入助手、工具或失败结果。
	finish := finishParams(asyncRun)
	finish.Mode = RunModeAuto
	if _, err := st.FinishRun(ctx, finish); !errors.Is(err, ErrRunNotRunning) {
		t.Fatalf("FinishRun(queued) = %v, want ErrRunNotRunning", err)
	}
	if _, err := st.FailRun(ctx, FailRunParams{
		TenantID: testLocalTenant, UserID: testUserID, RunID: asyncRun.ID,
		Status: RunStatusFailed, ErrorCode: "ASYNC_FAILED", ErrorStage: "test", ErrorOp: "test",
	}); !errors.Is(err, ErrRunNotRunning) {
		t.Fatalf("FailRun(queued) = %v, want ErrRunNotRunning", err)
	}

	// 子表触发器单独保护 queued 父行，防止绕过 Run CHECK 直接写入工具记录。
	_, err = st.pool.Exec(ctx, `
		insert into tool_calls(tenant_id,run_id,id,sequence,tool_name,arguments,output)
		values ($1,$2,'tool_1',1,'test','{}','{}')`, testLocalTenant, asyncRun.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("tool call on queued run = %v, want SQLSTATE 23514", err)
	}

	// 异步快照和 queued 状态在本阶段不可直接改写，数据库触发器必须拒绝状态跳转。
	_, err = st.pool.Exec(ctx, `update agent_runs set status='running' where tenant_id=$1 and id=$2`,
		testLocalTenant, asyncRun.ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("queued status transition = %v, want SQLSTATE 23514", err)
	}
}

func TestIntegrationAsyncRunReplayAfterWorkerClaim(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	prepareAsyncRunFixture(t, st)
	createTestConversation(t, st, testLocalTenant, "conv_replay_running", "")
	ctx := context.Background()

	// 先创建并完成真实投递事实，确保 Worker 只能领取 published Run。
	params := asyncRunParams("conv_replay_running", "replay-running", RunModeAuto)
	created, ok, err := st.StartAsyncRun(ctx, params)
	if err != nil || !ok {
		t.Fatalf("StartAsyncRun = (%+v, %v, %v)", created, ok, err)
	}
	if _, claimed, err := st.ClaimAsyncPublishAttempt(ctx, testLocalTenant, created.ID); err != nil || !claimed {
		t.Fatalf("ClaimAsyncPublishAttempt = (%v, %v)", claimed, err)
	}
	if marked, err := st.MarkAsyncRunPublished(ctx, testLocalTenant, created.ID, "1710000000000-0"); err != nil || !marked {
		t.Fatalf("MarkAsyncRunPublished = (%v, %v)", marked, err)
	}
	claimed, err := st.ClaimAsyncRun(ctx, AsyncWorkerClaimParams{
		TenantID:        testLocalTenant,
		RunID:           created.ID,
		ConversationID:  created.ConversationID,
		UserMessageID:   created.UserMessageID,
		RequestID:       created.RequestID,
		CreatedBy:       testUserID,
		Mode:            created.Mode,
		Model:           created.Model,
		ContractVersion: asyncContractVersion,
		DeadlineAt:      created.Async.DeadlineAt,
		ProfileHash:     created.Async.ProfileHash,
		InputHash:       created.Async.InputHash,
		ConfigVersionID: created.Config.VersionID, ConfigRevision: created.Config.Revision,
		ConfigManifestHash: created.Config.ManifestHash,
		StreamID:           "1710000000000-0",
	})
	if err != nil || !claimed.Claimed {
		t.Fatalf("ClaimAsyncRun = (%+v, %v), want running", claimed, err)
	}

	// 领取后用同一幂等请求重试，必须返回原 running Run，而不能误报幂等冲突。
	replayed, createdAgain, err := st.StartAsyncRun(ctx, params)
	if err != nil || createdAgain || replayed.ID != created.ID || replayed.Status != RunStatusRunning ||
		replayed.Async == nil || replayed.Async.DispatchStatus != AsyncDispatchStatusPublished {
		t.Fatalf("running replay = (%+v, %v, %v), want original running async run", replayed, createdAgain, err)
	}
}
