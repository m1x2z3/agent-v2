package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIntegrationCancelAsyncRunPreservesDispatchFacts(t *testing.T) {
	// 在真实 PostgreSQL 中分别构造 pending、published、unknown，确认取消只改业务终态。
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	prepareAsyncRunFixture(t, st)
	ctx := context.Background()

	for _, dispatch := range []AsyncDispatchStatus{
		AsyncDispatchStatusPending, AsyncDispatchStatusPublished, AsyncDispatchStatusUnknown,
	} {
		t.Run(string(dispatch), func(t *testing.T) {
			// 先持久化对应投递事实，再取消并读取数据库，核对所有 async_* 字段保持不变。
			conversationID := "cancel_" + string(dispatch)
			createTestConversation(t, st, testLocalTenant, conversationID, "")
			params := asyncRunParams(conversationID, "cancel_"+string(dispatch), RunModeAuto)
			created, ok, err := st.StartAsyncRun(ctx, params)
			if err != nil || !ok {
				t.Fatalf("StartAsyncRun = (%+v, %v, %v)", created, ok, err)
			}
			if dispatch != AsyncDispatchStatusPending {
				attempted, claimed, err := st.ClaimAsyncPublishAttempt(ctx, testLocalTenant, created.ID)
				if err != nil || !claimed || attempted.IsZero() {
					t.Fatalf("ClaimAsyncPublishAttempt = (%v, %v, %v)", attempted, claimed, err)
				}
				if dispatch == AsyncDispatchStatusPublished {
					if marked, err := st.MarkAsyncRunPublished(ctx, testLocalTenant, created.ID, "1710000000000-0"); err != nil || !marked {
						t.Fatalf("MarkAsyncRunPublished = (%v, %v)", marked, err)
					}
				} else if marked, err := st.MarkAsyncRunUnknown(ctx, testLocalTenant, created.ID); err != nil || !marked {
					t.Fatalf("MarkAsyncRunUnknown = (%v, %v)", marked, err)
				}
			}

			canceled, err := st.CancelAsyncRun(ctx, CancelAsyncRunParams{
				TenantID: testLocalTenant, UserID: testUserID, RunID: created.ID,
			})
			if err != nil || canceled.Status != RunStatusCanceled ||
				canceled.ErrorCode != "ASYNC_RUN_CANCELED" ||
				canceled.Async == nil || canceled.Async.DispatchStatus != dispatch {
				t.Fatalf("CancelAsyncRun = (%+v, %v), want canceled/%s", canceled, err, dispatch)
			}

			var status string
			var streamID *string
			var attemptedAt, publishedAt *time.Time
			if err := st.pool.QueryRow(ctx, `
				select status, async_stream_id, async_dispatch_attempted_at, async_published_at
				from agent_runs where tenant_id=$1 and id=$2`, testLocalTenant, created.ID).
				Scan(&status, &streamID, &attemptedAt, &publishedAt); err != nil {
				t.Fatalf("read canceled run: %v", err)
			}
			if status != string(RunStatusCanceled) ||
				(dispatch == AsyncDispatchStatusPending && (streamID != nil || attemptedAt != nil || publishedAt != nil)) ||
				(dispatch == AsyncDispatchStatusPublished && (streamID == nil || attemptedAt == nil || publishedAt == nil)) ||
				(dispatch == AsyncDispatchStatusUnknown && (streamID != nil || attemptedAt == nil || publishedAt != nil)) {
				t.Fatalf("canceled row status=%s stream=%v attempted=%v published=%v", status, streamID, attemptedAt, publishedAt)
			}
			if _, err := st.CancelAsyncRun(ctx, CancelAsyncRunParams{
				TenantID: testLocalTenant, UserID: testUserID, RunID: created.ID,
			}); !errors.Is(err, ErrAsyncRunNotCancellable) {
				t.Fatalf("repeat cancellation = %v, want ErrAsyncRunNotCancellable", err)
			}
		})
	}
}

func TestIntegrationCancelAsyncRunRejectsOtherStatesAndOwners(t *testing.T) {
	// 他人不能探测或取消该 Run；一旦 Worker 已领取，取消必须被状态边界拒绝。
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	prepareAsyncRunFixture(t, st)
	ctx := context.Background()
	createTestConversation(t, st, testLocalTenant, "cancel_states", "")

	params := asyncRunParams("cancel_states", "cancel-state", RunModeAuto)
	created, ok, err := st.StartAsyncRun(ctx, params)
	if err != nil || !ok {
		t.Fatalf("StartAsyncRun = (%+v, %v, %v)", created, ok, err)
	}
	if _, err := st.CancelAsyncRun(ctx, CancelAsyncRunParams{
		TenantID: testLocalTenant, UserID: "reviewer", RunID: created.ID,
	}); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("other owner cancellation = %v, want ErrRunNotFound", err)
	}

	if _, _, err := st.ClaimAsyncPublishAttempt(ctx, testLocalTenant, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkAsyncRunPublished(ctx, testLocalTenant, created.ID, "1710000000000-0"); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimAsyncRun(ctx, AsyncWorkerClaimParams{
		TenantID: testLocalTenant, RunID: created.ID, ConversationID: created.ConversationID,
		UserMessageID: created.UserMessageID, RequestID: created.RequestID, CreatedBy: testUserID,
		Mode: created.Mode, Model: created.Model, ContractVersion: 1, DeadlineAt: created.Async.DeadlineAt,
		ProfileHash: created.Async.ProfileHash, InputHash: created.Async.InputHash, StreamID: "1710000000000-0",
		ConfigVersionID: created.Config.VersionID, ConfigRevision: created.Config.Revision,
		ConfigManifestHash: created.Config.ManifestHash,
	})
	if err != nil || !claimed.Claimed {
		t.Fatalf("ClaimAsyncRun = (%+v, %v), want claimed", claimed, err)
	}
	if _, err := st.CancelAsyncRun(ctx, CancelAsyncRunParams{
		TenantID: testLocalTenant, UserID: testUserID, RunID: created.ID,
	}); !errors.Is(err, ErrAsyncRunNotCancellable) {
		t.Fatalf("running cancellation = %v, want ErrAsyncRunNotCancellable", err)
	}

	if strings.Contains(created.String()+created.GoString(), params.Question) {
		t.Fatal("Run formatting leaked question")
	}
}
