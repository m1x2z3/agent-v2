package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestIntegrationConversationQueriesIsolation(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	ctx := context.Background()
	for _, tenant := range []string{"local", "other"} {
		want := createTestConversation(t, st, tenant, "shared", tenant+" title")
		message := appendTestMessage(t, st, tenant, "shared", "shared_message", tenant+" content")
		if _, err := st.GetConversation(ctx, " "+tenant+" ", testUserID, "shared"); !errors.Is(err, ErrConversationNotFound) {
			t.Fatal("团队身份被修剪后匹配")
		}
		got, err := st.GetConversation(ctx, tenant, testUserID, " shared ")
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != want.ID || got.Title != want.Title || !got.CreatedAt.Equal(want.CreatedAt) {
			t.Fatalf("conversation = %+v, want original metadata %+v", got, want)
		}
		var updatedAt time.Time
		if err := st.pool.QueryRow(ctx, `select updated_at from conversations where tenant_id=$1 and id=$2`,
			tenant, "shared").Scan(&updatedAt); err != nil {
			t.Fatal(err)
		}
		if !got.UpdatedAt.Equal(updatedAt) {
			t.Fatalf("updated_at = %v, want stored value %v", got.UpdatedAt, updatedAt)
		}
		page, err := st.ListMessages(ctx, ListMessagesParams{TenantID: tenant,
			UserID: testUserID, ConversationID: "shared", Limit: 20})
		if err != nil || !equalQueryMessages(page.Messages, []Message{message}) {
			t.Fatalf("page = %+v, error = %v, want only tenant's message %+v", page, err, message)
		}
	}
	// Recheck local after both tenants exist, including identical business IDs.
	page, err := st.ListMessages(ctx, ListMessagesParams{TenantID: "local",
		UserID: testUserID, ConversationID: "shared", Limit: 20})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].Content != "local content" {
		t.Fatalf("local page = %+v, error = %v", page, err)
	}
	createTestConversation(t, st, "other", "private", "other only")
	for _, id := range []string{"private", "missing"} {
		if _, err := st.GetConversation(ctx, "local", testUserID, id); !errors.Is(err, ErrConversationNotFound) {
			t.Fatalf("GetConversation(%s) error = %v, want not found", id, err)
		}
		page, err := st.ListMessages(ctx, ListMessagesParams{TenantID: "local",
			UserID: testUserID, ConversationID: id, Limit: 20})
		if !errors.Is(err, ErrConversationNotFound) || page.Messages != nil {
			t.Fatalf("ListMessages(%s) = %+v, %v, want no result and not found", id, page, err)
		}
	}
	createTestConversation(t, st, "local", "empty", "")
	for _, after := range []int64{0, 10, math.MaxInt64} {
		page, err := st.ListMessages(ctx, ListMessagesParams{
			TenantID: "local",
			UserID:   testUserID, ConversationID: "empty", Limit: 20, AfterSequence: after,
		})
		if err != nil || page.Messages == nil || len(page.Messages) != 0 ||
			page.HasMore || page.NextAfterSequence != after {
			t.Fatalf("empty page after %d = %+v, error = %v", after, page, err)
		}
	}
}

func TestIntegrationListMessagesPagination(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	createTestConversation(t, st, "local", "messages", "")
	ctx := context.Background()
	want := make([]Message, 0, 101)
	for i := 1; i <= 101; i++ {
		role := MessageRoleUser
		if i%2 == 0 {
			role = MessageRoleAssistant
		}
		message, err := st.AppendMessage(ctx, AppendMessageParams{
			TenantID: "local",
			UserID:   testUserID, ConversationID: "messages", ID: fmt.Sprintf("m_%03d", i),
			Role: role, Content: fmt.Sprintf("content %d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Reverse pairs of timestamps: equal timestamps and timestamp order must
		// both be irrelevant to the sequence-based pagination contract.
		message.CreatedAt = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i/2) * time.Second)
		if _, err := st.pool.Exec(ctx, `update messages set created_at=$1 where tenant_id=$2 and conversation_id=$3 and id=$4`,
			message.CreatedAt, "local", "messages", message.ID); err != nil {
			t.Fatal(err)
		}
		want = append(want, message)
	}
	for _, tc := range []struct {
		name       string
		after      int64
		limit      int
		start, end int
		more       bool
	}{
		{"one", 0, 1, 0, 1, true},
		{"maximum", 0, 100, 0, 100, true},
		{"exact_limit", 1, 100, 1, 101, false},
		{"last", 100, 20, 100, 101, false},
		{"at_end", 101, 20, 101, 101, false},
		{"past_end", 200, 20, 101, 101, false},
		{"max_cursor", math.MaxInt64, 100, 101, 101, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := st.ListMessages(ctx, ListMessagesParams{
				TenantID: "local",
				UserID:   testUserID, ConversationID: "messages", AfterSequence: tc.after, Limit: tc.limit,
			})
			if err != nil {
				t.Fatal(err)
			}
			next := tc.after
			if tc.end > tc.start {
				next = want[tc.end-1].Sequence
			}
			if !equalQueryMessages(page.Messages, want[tc.start:tc.end]) ||
				page.HasMore != tc.more || page.NextAfterSequence != next {
				t.Fatalf("unexpected page after=%d limit=%d: %+v", tc.after, tc.limit, page)
			}
		})
	}
	var collected []Message
	var cursor int64
	for n := 0; n < 10; n++ {
		page, err := st.ListMessages(ctx, ListMessagesParams{
			TenantID: "local",
			UserID:   testUserID, ConversationID: "messages", AfterSequence: cursor, Limit: 17,
		})
		if err != nil {
			t.Fatal(err)
		}
		collected = append(collected, page.Messages...)
		cursor = page.NextAfterSequence
		if !page.HasMore {
			break
		}
	}
	if !equalQueryMessages(collected, want) {
		t.Fatal("page traversal duplicated, omitted, reordered, or changed messages")
	}
	collected[0].Content = "caller mutation"
	again, err := st.ListMessages(ctx, ListMessagesParams{TenantID: "local",
		UserID: testUserID, ConversationID: "messages", Limit: 1})
	if err != nil || len(again.Messages) != 1 || again.Messages[0].Content != want[0].Content {
		t.Fatalf("caller mutation affected subsequent query: %+v, %v", again, err)
	}
	newMessage := appendTestMessage(t, st, "local", "messages", "new", "new content")
	page, err := st.ListMessages(ctx, ListMessagesParams{
		TenantID: "local",
		UserID:   testUserID, ConversationID: "messages", AfterSequence: cursor, Limit: 17,
	})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].ID != newMessage.ID ||
		page.NextAfterSequence != newMessage.Sequence || page.HasMore {
		t.Fatalf("append after last page = %+v, %v", page, err)
	}
}

func equalQueryMessages(a, b []Message) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return slices.EqualFunc(a, b, func(x, y Message) bool {
		sameTime := x.CreatedAt.Equal(y.CreatedAt)
		x.CreatedAt, y.CreatedAt = time.Time{}, time.Time{}
		return sameTime && x == y
	})
}

// queryReadChecks exercise all three public reads without using testing.Fatal
// inside the goroutine used by the lock-wait tests.
func queryReadChecks() map[string]func(context.Context, *Store) error {
	return map[string]func(context.Context, *Store) error{
		"conversation": func(ctx context.Context, st *Store) error {
			result, err := st.GetConversation(ctx, "local", testUserID, "query")
			if err != nil && result != (Conversation{}) {
				return fmt.Errorf("conversation returned partial data on error")
			}
			return err
		},
		"messages": func(ctx context.Context, st *Store) error {
			result, err := st.ListMessages(ctx, ListMessagesParams{TenantID: "local",
				UserID: testUserID, ConversationID: "query", Limit: 20})
			if err != nil && (result.Messages != nil || result.HasMore || result.NextAfterSequence != 0) {
				return fmt.Errorf("messages returned partial data on error")
			}
			return err
		},
		"runs": func(ctx context.Context, st *Store) error {
			result, err := st.ListRuns(ctx, ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "query", Limit: 20})
			if err != nil && result != nil {
				return fmt.Errorf("runs returned partial data on error")
			}
			return err
		},
	}
}

func TestIntegrationQueriesCancelAndTimeout(t *testing.T) {
	for _, target := range []struct{ method, table string }{
		{"conversation", "conversations"},
		{"messages", "conversations"},
		{"messages", "messages"},
		{"runs", "conversations"},
		{"runs", "agent_runs"},
	} {
		for _, mode := range []string{"cancel", "store_timeout", "request_timeout"} {
			t.Run(target.method+"/"+target.table+"/"+mode, func(t *testing.T) {
				st, _ := newIntegrationStore(t)
				mustMigrate(t, st)
				runningRunFixture(t, st, "query", "lock")
				before := queryBusinessSnapshot(t, st)
				ctx, cleanup := context.WithTimeout(context.Background(), 10*time.Second)
				defer cleanup()
				holder, err := st.pool.Acquire(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer holder.Release()
				tx, err := holder.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, "lock table "+pgx.Identifier{target.table}.Sanitize()+" in access exclusive mode"); err != nil {
					t.Fatal(err)
				}
				reader := &Store{pool: st.pool, timeout: 5 * time.Second}
				if mode == "store_timeout" {
					reader.timeout = time.Second
				}
				requestTimeout := 5 * time.Second
				if mode == "request_timeout" {
					requestTimeout = time.Second
				}
				requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
				defer cancel()
				done := make(chan error, 1)
				completed := make(chan struct{})
				read := queryReadChecks()[target.method]
				go func() {
					defer close(completed)
					done <- read(requestCtx, reader)
				}()
				defer func() {
					cancel()
					select {
					case <-completed:
					case <-time.After(5 * time.Second):
						t.Error("query goroutine did not exit after cancellation")
					}
				}()
				waitForQueryLock(t, ctx, holder.Conn(), target.table, done)
				want := context.DeadlineExceeded
				if mode == "cancel" {
					cancel()
					want = context.Canceled
				}
				select {
				case err := <-done:
					if !errors.Is(err, want) {
						t.Fatalf("blocked query error = %v, want %v", err, want)
					}
				case <-ctx.Done():
					t.Fatal("query did not terminate within the test deadline")
				}
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := read(ctx, reader); err != nil {
					t.Fatalf("same Store failed after unlocking: %v", err)
				}
				if after := queryBusinessSnapshot(t, st); after != before {
					t.Fatal("canceled/timed-out or retried query changed business data")
				}
			})
		}
	}
}

func waitForQueryLock(t *testing.T, ctx context.Context, holder *pgx.Conn, table string, done <-chan error) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		// The relation resolves in this test's unique schema. No global activity
		// or another test's blocked statement can satisfy the assertion.
		if err := holder.QueryRow(ctx, `
			select exists (
				select 1 from pg_locks
				where relation = $1::regclass and mode = 'AccessShareLock' and not granted
				  and pid <> pg_backend_pid()
			)`, table).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("query ended before an actual lock wait was observed: %v", err)
		case <-ctx.Done():
			t.Fatal("did not observe a blocked SELECT")
		case <-ticker.C:
		}
	}
}

// Compare full rows, not just counts, to detect timestamp or status mutations.
func queryBusinessSnapshot(t *testing.T, st *Store) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var snapshot string
	err := st.pool.QueryRow(ctx, `
		select jsonb_build_object(
			'conversations', (select coalesce(jsonb_agg(to_jsonb(c) order by tenant_id, id), '[]'::jsonb) from conversations c),
			'messages', (select coalesce(jsonb_agg(to_jsonb(m) order by tenant_id, conversation_id, sequence), '[]'::jsonb) from messages m),
			'agent_runs', (select coalesce(jsonb_agg(to_jsonb(r) order by tenant_id, id), '[]'::jsonb) from agent_runs r),
			'tool_calls', (select coalesce(jsonb_agg(to_jsonb(t) order by tenant_id, run_id, sequence), '[]'::jsonb) from tool_calls t)
		)::text`).Scan(&snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestIntegrationQueryErrorsAreSafe(t *testing.T) {
	for _, tc := range []struct{ method, table, column string }{
		{"conversation", "conversations", "title"},
		{"messages", "messages", "content"},
		{"runs", "agent_runs", "model"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			st, _ := newIntegrationStore(t)
			mustMigrate(t, st)
			runningRunFixture(t, st, "query", "safe")
			ctx := context.Background()
			before := queryBusinessSnapshot(t, st)
			oldName := pgx.Identifier{tc.column}.Sanitize()
			table := pgx.Identifier{tc.table}.Sanitize()
			// Fault injection is restricted to this test's schema, never public.
			if _, err := st.pool.Exec(ctx, "alter table "+table+" rename column "+oldName+" to query_secret_column"); err != nil {
				t.Fatal(err)
			}
			err := queryReadChecks()[tc.method](ctx, st)
			operation := map[string]string{"conversation": "get conversation", "messages": "list messages", "runs": "list runs"}[tc.method]
			requireQueryFailure(t, err, "store: "+operation+" failed")
			if _, err := st.pool.Exec(ctx, "alter table "+table+" rename column query_secret_column to "+oldName); err != nil {
				t.Fatal(err)
			}
			if err := queryReadChecks()[tc.method](ctx, st); err != nil {
				t.Fatalf("read after repair: %v", err)
			}
			if after := queryBusinessSnapshot(t, st); after != before {
				t.Fatal("failed read changed business data")
			}
		})
	}
}
