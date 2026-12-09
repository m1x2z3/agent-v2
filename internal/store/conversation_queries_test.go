package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestConversationQueriesRejectInvalidIDs(t *testing.T) {
	cases := map[string]string{
		"empty": "", "blank": " \t\n", "nul": "secret\x00id", "utf8": "secret\xffid",
	}
	for name, value := range cases {
		for _, field := range []string{"tenant_id", "conversation_id"} {
			t.Run(name+"/"+field, func(t *testing.T) {
				tenant, conversation := "local", "conv_1"
				if field == "tenant_id" {
					tenant = value
				} else {
					conversation = value
				}
				st := noPoolStore()
				_, err := st.GetConversation(context.Background(), tenant, testUserID, conversation)
				requireQueryInputError(t, err, field)
				_, err = st.ListMessages(context.Background(), ListMessagesParams{
					TenantID: tenant,
					UserID:   testUserID, ConversationID: conversation, Limit: 20,
				})
				requireQueryInputError(t, err, field)
			})
		}
	}
}

func TestListMessagesRejectsInvalidBounds(t *testing.T) {
	for _, limit := range []int{-1, 0, 101, math.MaxInt} {
		_, err := noPoolStore().ListMessages(context.Background(), ListMessagesParams{
			TenantID: "local", UserID: testUserID, ConversationID: "conv_1", Limit: limit,
		})
		requireQueryInputError(t, err, "limit")
	}
	_, err := noPoolStore().ListMessages(context.Background(), ListMessagesParams{
		TenantID: "local", UserID: testUserID, ConversationID: "conv_1", Limit: 20, AfterSequence: -1,
	})
	requireQueryInputError(t, err, "after_sequence")
}

func TestConversationQueriesAcceptValidInputBeforePool(t *testing.T) {
	_, err := noPoolStore().GetConversation(context.Background(), " local ", testUserID, " conv_secret ")
	requireQueryFailure(t, err, "store: get conversation failed")
	for _, limit := range []int{1, 20, 100} {
		for _, after := range []int64{0, 1, math.MaxInt64} {
			page, err := noPoolStore().ListMessages(context.Background(), ListMessagesParams{
				TenantID: " local ", UserID: testUserID, ConversationID: " conv_secret ", Limit: limit, AfterSequence: after,
			})
			requireQueryFailure(t, err, "store: list messages failed")
			if page.Messages != nil || page.HasMore || page.NextAfterSequence != 0 {
				t.Fatalf("failed read returned a page: %+v", page)
			}
		}
	}
}

func TestConversationQueriesHonorContext(t *testing.T) {
	for _, expired := range []bool{false, true} {
		ctx, cancel := queryTestContext(expired)
		st := noPoolStore()
		want := context.Canceled
		if expired {
			want = context.DeadlineExceeded
		}
		conversation, err := st.GetConversation(ctx, "local", testUserID, "conv_secret")
		if !errors.Is(err, want) || conversation != (Conversation{}) {
			t.Fatalf("GetConversation = (%+v, %v), want zero result and %v", conversation, err, want)
		}
		_, err = st.ListMessages(ctx, ListMessagesParams{
			TenantID: "local", UserID: testUserID, ConversationID: "conv_secret", Limit: 20,
		})
		if !errors.Is(err, want) {
			t.Fatalf("ListMessages error = %v, want %v", err, want)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("context error leaked input: %v", err)
		}
		// Invalid parameters remain distinguishable even on a canceled request.
		_, err = st.ListMessages(ctx, ListMessagesParams{
			TenantID: "local", UserID: testUserID, ConversationID: "conv_1", Limit: 0,
		})
		requireQueryInputError(t, err, "limit")
		cancel()
	}
}

func requireQueryInputError(t *testing.T, err error, field string) {
	t.Helper()
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("error = %v, want ErrInvalidInput for %s", err, field)
	}
	if want := "store: invalid input: " + field; err.Error() != want {
		t.Fatalf("error = %q, want %q without input values", err, want)
	}
}

func requireQueryFailure(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want || errors.Is(err, ErrInvalidInput) {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func queryTestContext(expired bool) (context.Context, context.CancelFunc) {
	if expired {
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx, cancel
}
