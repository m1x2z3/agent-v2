package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func createQueryRun(t *testing.T, st *Store, tenant, conversation, key string, status RunStatus) Run {
	t.Helper()
	params := startRunParams(conversation, key, "query fixture")
	params.TenantID = tenant
	params.Model = tenant + "-model"
	run, created, err := st.StartRun(context.Background(), params)
	if err != nil || !created {
		t.Fatalf("create query run: created=%v error=%v", created, err)
	}
	switch status {
	case RunStatusSucceeded:
		finish := finishParams(run)
		finish.TenantID = tenant
		run, err = st.FinishRun(context.Background(), finish)
	case RunStatusFailed, RunStatusCanceled:
		code := "AGENT_FAILED"
		if status == RunStatusCanceled {
			code = "REQUEST_CANCELED"
		}
		run, err = st.FailRun(context.Background(), FailRunParams{
			TenantID: tenant,
			UserID:   testUserID, RunID: run.ID, Status: status, ErrorCode: code,
			ErrorStage: "analysis", ErrorOp: "model",
		})
	case RunStatusRunning:
	default:
		t.Fatalf("unsupported fixture status %q", status)
	}
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestIntegrationListRunsStatesOrderAndReadOnly(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	createTestConversation(t, st, "local", "query", "query title")
	ctx := context.Background()
	base := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	var expected []RunSummary
	for i, status := range []RunStatus{RunStatusSucceeded, RunStatusFailed, RunStatusCanceled, RunStatusRunning} {
		run := createQueryRun(t, st, "local", "query", fmt.Sprintf("%d", i), status)
		// The failed and canceled runs tie; the run ID must break that tie.
		createdAt := base.Add(time.Duration((i+1)/2) * time.Second)
		if _, err := st.pool.Exec(ctx, `update agent_runs set created_at=$1 where tenant_id=$2 and id=$3`,
			createdAt, "local", run.ID); err != nil {
			t.Fatal(err)
		}
		expected = append([]RunSummary{{
			ID: run.ID, Status: status, Model: run.Model, ErrorCode: run.ErrorCode,
			CreatedAt: createdAt, FinishedAt: run.FinishedAt,
		}}, expected...)
	}
	before := queryBusinessSnapshot(t, st)
	if _, err := st.ListRuns(ctx, ListRunsParams{TenantID: " local ", UserID: testUserID, ConversationID: "query", Limit: 100}); !errors.Is(err, ErrConversationNotFound) {
		t.Fatal("团队身份被修剪后匹配")
	}
	got, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local",
		UserID: testUserID, ConversationID: " query ", Limit: 100})
	if err != nil || !equalRunSummaries(got, expected) {
		t.Fatalf("runs = %+v, error=%v, want %+v", got, err, expected)
	}
	for _, run := range got {
		result, err := st.GetRunResult(ctx, "local", testUserID, run.ID)
		if err != nil || result.Run.Status != run.Status || result.Run.Model != run.Model ||
			result.Run.ErrorCode != run.ErrorCode || !equalQueryTime(result.Run.FinishedAt, run.FinishedAt) {
			t.Fatalf("summary/detail mismatch for %s: %+v, %v", run.ID, result, err)
		}
	}
	// Concurrent reuse must neither share mutable result storage nor write rows.
	var wg sync.WaitGroup
	failures := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, read := range queryReadChecks() {
				if err := read(ctx, st); err != nil {
					failures <- err
					return
				}
			}
			runs, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "query", Limit: 100})
			if err != nil || !equalRunSummaries(runs, expected) {
				failures <- fmt.Errorf("concurrent ListRuns mismatch: %v", err)
				return
			}
			runs[0].Model = "caller mutation"
			*runs[1].FinishedAt = time.Time{}
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	again, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "query", Limit: 100})
	if err != nil || !equalRunSummaries(again, expected) {
		t.Fatalf("later read changed: %+v, %v", again, err)
	}
	if after := queryBusinessSnapshot(t, st); after != before {
		t.Fatal("queries changed business rows, timestamps, status, or tool data")
	}
}

func equalQueryTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func equalRunSummaries(a, b []RunSummary) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return slices.EqualFunc(a, b, func(x, y RunSummary) bool {
		return x.ID == y.ID && x.Status == y.Status && x.Model == y.Model &&
			x.ErrorCode == y.ErrorCode && x.CreatedAt.Equal(y.CreatedAt) &&
			equalQueryTime(x.FinishedAt, y.FinishedAt)
	})
}

func TestIntegrationListRunsLimitAndIsolation(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	ctx := context.Background()
	createTestConversation(t, st, "local", "query", "")
	createTestConversation(t, st, "local", "empty", "")
	createTestConversation(t, st, "local", "unrelated", "")
	createTestConversation(t, st, "other", "query", "")
	createTestConversation(t, st, "other", "private", "")
	for i := 0; i < 101; i++ {
		createQueryRun(t, st, "local", "query", fmt.Sprintf("%03d", i), RunStatusRunning)
	}
	createQueryRun(t, st, "other", "query", "100", RunStatusFailed)
	createQueryRun(t, st, "local", "unrelated", "unrelated", RunStatusRunning)
	createQueryRun(t, st, "other", "private", "private", RunStatusRunning)
	// All 101 records have the same timestamp, so LIMIT cannot hide an unstable tie order.
	if _, err := st.pool.Exec(ctx, `update agent_runs set created_at=$1 where tenant_id=$2 and conversation_id=$3`,
		time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), "local", "query"); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 20, 100} {
		runs, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "query", Limit: limit})
		if err != nil || len(runs) != limit {
			t.Fatalf("limit %d: len=%d error=%v", limit, len(runs), err)
		}
		for i, run := range runs {
			if run.ID != fmt.Sprintf("run_%03d", 100-i) || run.Model != "local-model" ||
				run.Status != RunStatusRunning || run.ErrorCode != "" || run.FinishedAt != nil {
				t.Fatalf("limit %d index %d: unexpected summary %+v", limit, i, run)
			}
		}
	}
	other, err := st.ListRuns(ctx, ListRunsParams{TenantID: "other",
		UserID: testUserID, ConversationID: "query", Limit: 100})
	if err != nil || len(other) != 1 || other[0].ID != "run_100" || other[0].Model != "other-model" ||
		other[0].Status != RunStatusFailed || other[0].ErrorCode != "AGENT_FAILED" {
		t.Fatalf("other tenant query = %+v, %v", other, err)
	}
	empty, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "empty", Limit: 100})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty conversation = %+v, %v", empty, err)
	}
	for _, id := range []string{"private", "missing"} {
		runs, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: id, Limit: 100})
		if !errors.Is(err, ErrConversationNotFound) || runs != nil {
			t.Fatalf("%s: runs=%+v error=%v, want nil and not found", id, runs, err)
		}
	}
}
