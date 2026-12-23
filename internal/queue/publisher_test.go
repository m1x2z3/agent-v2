package queue

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
)

type publisherStoreFake struct {
	envelope       store.AsyncPublishEnvelope
	state          store.AsyncPublishState
	loadErr        error
	claimErr       error
	stateErr       error
	publishedErr   error
	unknownErr     error
	claimed        bool
	claimCalls     int
	stateCalls     int
	publishedCalls int
	unknownCalls   int
}

func (f *publisherStoreFake) LoadAsyncPublishEnvelope(context.Context, string, string) (store.AsyncPublishEnvelope, error) {
	if f.loadErr != nil {
		return store.AsyncPublishEnvelope{}, f.loadErr
	}
	if f.state.Status != store.AsyncDispatchStatusPending || f.state.AttemptedAt != nil {
		return store.AsyncPublishEnvelope{}, store.ErrAsyncRunNotPublishable
	}
	return f.envelope, nil
}

func (f *publisherStoreFake) ClaimAsyncPublishAttempt(context.Context, string, string) (time.Time, bool, error) {
	f.claimCalls++
	if f.claimErr != nil {
		return time.Time{}, false, f.claimErr
	}
	if f.claimed {
		return time.Time{}, false, nil
	}
	f.claimed = true
	attempted := time.Date(2026, time.December, 21, 2, 0, 0, 0, time.UTC)
	f.state.AttemptedAt = &attempted
	return attempted, true, nil
}

func (f *publisherStoreFake) GetAsyncPublishState(context.Context, string, string) (store.AsyncPublishState, error) {
	f.stateCalls++
	if f.stateErr != nil {
		return store.AsyncPublishState{}, f.stateErr
	}
	return f.state, nil
}

func (f *publisherStoreFake) MarkAsyncRunPublished(_ context.Context, _, _, streamID string) (bool, error) {
	f.publishedCalls++
	if f.publishedErr != nil {
		return false, f.publishedErr
	}
	f.state.Status = store.AsyncDispatchStatusPublished
	f.state.StreamID = streamID
	published := time.Date(2026, time.December, 21, 2, 0, 1, 0, time.UTC)
	f.state.PublishedAt = &published
	return true, nil
}

func (f *publisherStoreFake) MarkAsyncRunUnknown(context.Context, string, string) (bool, error) {
	f.unknownCalls++
	if f.unknownErr != nil {
		return false, f.unknownErr
	}
	f.state.Status = store.AsyncDispatchStatusUnknown
	return true, nil
}

type redisScriptFake struct {
	id     string
	err    error
	calls  int
	script string
	keys   []string
	args   []any
}

func (f *redisScriptFake) Eval(_ context.Context, script string, keys []string, args ...any) (string, error) {
	f.calls++
	f.script = script
	f.keys = append([]string(nil), keys...)
	f.args = append([]any(nil), args...)
	return f.id, f.err
}

func validPublisherEnvelope() store.AsyncPublishEnvelope {
	return store.AsyncPublishEnvelope{
		TenantID: "tenant-a", RunID: "run-a", ConversationID: "conversation-a",
		UserMessageID: "message-a", RequestID: "request-a", CreatedBy: "user-a",
		Mode: store.RunModeAuto, Model: "model-a",
		ConfigVersionID: "cfg_00000000-0000-4000-8000-000000000001", ConfigRevision: 1,
		ConfigManifestHash: strings.Repeat("c", 64), ContractVersion: AsyncContractVersion,
		DeadlineAt:  time.Date(2026, time.December, 21, 3, 0, 0, 0, time.UTC),
		ProfileHash: strings.Repeat("a", 64), InputHash: strings.Repeat("b", 64),
		ExecutionVersion: 0,
	}
}

func newPublisherForTest(st *publisherStoreFake, redis *redisScriptFake) *Publisher {
	publisher, err := NewPublisher(st, redis, "agent-v2:async-runs")
	if err != nil {
		panic(err)
	}
	return publisher
}

func TestPublisherPublishesFixedEnvelope(t *testing.T) {
	st := &publisherStoreFake{envelope: validPublisherEnvelope(), state: store.AsyncPublishState{
		Status: store.AsyncDispatchStatusPending,
	}}
	redis := &redisScriptFake{id: "1710000000000-0"}
	publisher := newPublisherForTest(st, redis)

	result, err := publisher.PublishAsyncRun(context.Background(), PublishAsyncRunParams{
		TenantID: "tenant-a", RunID: "run-a",
	})
	if err != nil || result.Status != PublishStatusConfirmed || result.StreamID != redis.id {
		t.Fatalf("PublishAsyncRun() = %+v, %v", result, err)
	}
	if redis.calls != 1 || st.claimCalls != 1 || st.publishedCalls != 1 || st.unknownCalls != 0 {
		t.Fatalf("calls = redis:%d claim:%d published:%d unknown:%d", redis.calls, st.claimCalls, st.publishedCalls, st.unknownCalls)
	}
	if len(redis.keys) != 2 || redis.keys[1] != "agent-v2:async-runs" ||
		!strings.HasPrefix(redis.keys[0], asyncPublicationKeyPrefix) {
		t.Fatalf("keys = %#v", redis.keys)
	}
	fields := make([]string, len(redis.args))
	for i, arg := range redis.args {
		fields[i] = arg.(string)
	}
	if got := strings.Join(fields, "|"); strings.Contains(got, "Question") ||
		strings.Contains(got, "prompt") || strings.Contains(got, "idempotency") ||
		strings.Contains(got, "password") {
		t.Fatalf("sensitive field leaked: %q", got)
	}
	want := []string{
		"schema_version", "2", "tenant_id", "tenant-a", "run_id", "run-a",
		"conversation_id", "conversation-a", "user_message_id", "message-a",
		"request_id", "request-a", "created_by", "user-a", "mode", "auto",
		"model", "model-a", "config_version_id", "cfg_00000000-0000-4000-8000-000000000001",
		"config_revision", "1", "config_manifest_hash", strings.Repeat("c", 64),
		"async_contract_version", "1",
		"async_deadline_at", "2026-12-21T03:00:00Z",
		"async_profile_hash", strings.Repeat("a", 64),
		"async_input_hash", strings.Repeat("b", 64), "execution_version", "0",
	}
	if strings.Join(fields, "|") != strings.Join(want, "|") {
		t.Fatalf("fields = %#v, want %#v", fields, want)
	}
}

func TestPublisherReplaysPublishedAndUnknownWithoutRedis(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   store.AsyncPublishState
		want    PublishStatus
		wantErr error
	}{
		{
			name: "published", state: store.AsyncPublishState{
				Status: store.AsyncDispatchStatusPublished, StreamID: "1710000000000-0",
				AttemptedAt: timePtr(time.Unix(1, 0)), PublishedAt: timePtr(time.Unix(2, 0)),
			}, want: PublishStatusAlreadyPublished,
		},
		{
			name: "unknown", state: store.AsyncPublishState{
				Status: store.AsyncDispatchStatusUnknown, AttemptedAt: timePtr(time.Unix(1, 0)),
			}, wantErr: ErrAsyncPublishUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &publisherStoreFake{state: tc.state, envelope: validPublisherEnvelope()}
			redis := &redisScriptFake{id: "1710000000000-0"}
			result, err := newPublisherForTest(st, redis).PublishAsyncRun(context.Background(), PublishAsyncRunParams{
				TenantID: "tenant-a", RunID: "run-a",
			})
			if result.Status != tc.want || !errors.Is(err, tc.wantErr) || redis.calls != 0 {
				t.Fatalf("result = %+v, err = %v, redis calls = %d", result, err, redis.calls)
			}
		})
	}
}

func TestPublisherMarksUnknownAfterRedisFailure(t *testing.T) {
	st := &publisherStoreFake{envelope: validPublisherEnvelope(), state: store.AsyncPublishState{
		Status: store.AsyncDispatchStatusPending,
	}}
	redis := &redisScriptFake{err: errors.New("private redis diagnostic")}
	result, err := newPublisherForTest(st, redis).PublishAsyncRun(context.Background(), PublishAsyncRunParams{
		TenantID: "tenant-a", RunID: "run-a",
	})
	if !errors.Is(err, ErrAsyncPublishUnknown) || result != (PublishAsyncRunResult{}) ||
		st.unknownCalls != 1 || strings.Contains(err.Error(), "private redis diagnostic") {
		t.Fatalf("result = %+v, err = %v, unknown calls = %d", result, err, st.unknownCalls)
	}
}

func TestPublisherDoesNotRepublishAfterAttemptWasClaimed(t *testing.T) {
	attempted := time.Unix(1, 0)
	st := &publisherStoreFake{
		envelope: validPublisherEnvelope(),
		state: store.AsyncPublishState{
			Status: store.AsyncDispatchStatusPending, AttemptedAt: &attempted,
		},
	}
	redis := &redisScriptFake{id: "1710000000000-0"}
	result, err := newPublisherForTest(st, redis).PublishAsyncRun(context.Background(), PublishAsyncRunParams{
		TenantID: "tenant-a", RunID: "run-a",
	})
	if !errors.Is(err, ErrAsyncPublishUnknown) || result != (PublishAsyncRunResult{}) || redis.calls != 0 {
		t.Fatalf("result = %+v, err = %v, redis calls = %d", result, err, redis.calls)
	}
}

func TestValidateStreamIDMatchesRedisFormat(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		ok   bool
	}{
		{name: "valid", id: "1710000000000-0", ok: true},
		{name: "missing left part", id: "-0"},
		{name: "missing right part", id: "1710000000000-"},
		{name: "multiple separators", id: "1710000000000-0-1"},
		{name: "letters", id: "1710000000000-a"},
		{name: "unicode", id: "1710000000000-零"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStreamID(tc.id)
			if (err == nil) != tc.ok {
				t.Fatalf("validateStreamID(%q) error = %v, want valid = %v", tc.id, err, tc.ok)
			}
		})
	}
}

func timePtr(value time.Time) *time.Time {
	return &value
}
