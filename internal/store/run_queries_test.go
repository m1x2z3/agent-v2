package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestListRunsRejectsInvalidInput(t *testing.T) {
	cases := map[string]struct {
		mutate func(*ListRunsParams)
		field  string
	}{
		"empty tenant": {func(p *ListRunsParams) { p.TenantID = "" }, "tenant_id"},
		"blank tenant": {func(p *ListRunsParams) { p.TenantID = " \t" }, "tenant_id"},
		"nul tenant": {func(p *ListRunsParams) {
			p.TenantID = "secret\x00tenant"
		}, "tenant_id"},
		"utf8 tenant": {func(p *ListRunsParams) { p.TenantID = "secret\xff" }, "tenant_id"},
		"empty conversation": {func(p *ListRunsParams) {
			p.ConversationID = ""
		}, "conversation_id"},
		"blank conversation": {func(p *ListRunsParams) {
			p.ConversationID = " \t"
		}, "conversation_id"},
		"nul conversation": {func(p *ListRunsParams) {
			p.ConversationID = "secret\x00conv"
		}, "conversation_id"},
		"utf8 conversation": {func(p *ListRunsParams) {
			p.ConversationID = "secret\xff"
		}, "conversation_id"},
		"zero limit":     {func(p *ListRunsParams) { p.Limit = 0 }, "limit"},
		"negative limit": {func(p *ListRunsParams) { p.Limit = -1 }, "limit"},
		"large limit":    {func(p *ListRunsParams) { p.Limit = 101 }, "limit"},
		"max int limit":  {func(p *ListRunsParams) { p.Limit = math.MaxInt }, "limit"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			params := ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "conv_1", Limit: 20}
			tc.mutate(&params)
			runs, err := noPoolStore().ListRuns(context.Background(), params)
			requireQueryInputError(t, err, tc.field)
			if runs != nil {
				t.Fatalf("invalid input returned runs: %+v", runs)
			}
		})
	}
}

func TestListRunsAcceptsValidInputBeforePool(t *testing.T) {
	for _, limit := range []int{1, 20, 100} {
		runs, err := noPoolStore().ListRuns(context.Background(), ListRunsParams{
			TenantID: " local ", UserID: testUserID, ConversationID: " conv_secret ", Limit: limit,
		})
		requireQueryFailure(t, err, "store: list runs failed")
		if runs != nil {
			t.Fatalf("failed read returned runs: %+v", runs)
		}
	}
}

func TestListRunsHonorsContext(t *testing.T) {
	for _, expired := range []bool{false, true} {
		ctx, cancel := queryTestContext(expired)
		want := context.Canceled
		if expired {
			want = context.DeadlineExceeded
		}
		params := ListRunsParams{TenantID: "local", UserID: testUserID, ConversationID: "conv_secret", Limit: 20}
		runs, err := noPoolStore().ListRuns(ctx, params)
		if !errors.Is(err, want) || runs != nil {
			t.Fatalf("ListRuns = (%+v, %v), want nil and %v", runs, err, want)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("context error leaked input: %v", err)
		}
		params.Limit = 0
		_, err = noPoolStore().ListRuns(ctx, params)
		requireQueryInputError(t, err, "limit")
		cancel()
	}
}
