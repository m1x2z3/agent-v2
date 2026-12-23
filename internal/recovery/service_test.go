package recovery

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/queue"
	"agent-v2/internal/store"
)

type recoveryStoreFake struct {
	snapshot     store.AsyncRecoverySnapshot
	snapshotErr  error
	running      []store.AsyncRecoveryRunTarget
	cases        []store.AsyncRecoveryCaseParams
	caseID       string
	confirmCalls int
	resolveCalls int
	confirmErr   error
	upsertErr    error
	resolveErr   error
}

func (f *recoveryStoreFake) GetAsyncRecoverySnapshot(context.Context, string, string) (store.AsyncRecoverySnapshot, error) {
	return f.snapshot, f.snapshotErr
}
func (f *recoveryStoreFake) ListAsyncRecoveryRunning(context.Context) ([]store.AsyncRecoveryRunTarget, error) {
	return f.running, nil
}
func (f *recoveryStoreFake) ConfirmAsyncPublishFromEvidence(context.Context, string, string, string) (bool, error) {
	f.confirmCalls++
	return true, f.confirmErr
}
func (f *recoveryStoreFake) UpsertAsyncRecoveryCase(_ context.Context, params store.AsyncRecoveryCaseParams) (store.AsyncRecoveryCase, error) {
	f.cases = append(f.cases, params)
	if f.upsertErr != nil {
		return store.AsyncRecoveryCase{}, f.upsertErr
	}
	return store.AsyncRecoveryCase{CaseID: f.caseID}, nil
}
func (f *recoveryStoreFake) ResolveAsyncRecoveryCase(context.Context, string) (bool, error) {
	f.resolveCalls++
	return true, f.resolveErr
}

type recoveryRedisFake struct {
	marker       string
	markerFound  bool
	markerErr    error
	message      queue.RedisStreamMessage
	messageFound bool
	messageErr   error
	pending      []queue.RedisPendingMessage
	pendingErr   error
	acked        bool
	ackErr       error
	ackCalls     int
}

func (f *recoveryRedisFake) GetPublicationMarker(context.Context, string, string) (string, bool, error) {
	return f.marker, f.markerFound, f.markerErr
}
func (f *recoveryRedisFake) ReadStreamEntry(context.Context, string, string) (queue.RedisStreamMessage, bool, error) {
	return f.message, f.messageFound, f.messageErr
}
func (f *recoveryRedisFake) ListPendingMessages(context.Context, string, string, int) ([]queue.RedisPendingMessage, error) {
	return f.pending, f.pendingErr
}
func (f *recoveryRedisFake) AckConsumerMessage(context.Context, string, string, string) (bool, error) {
	f.ackCalls++
	return f.acked, f.ackErr
}

type recoveryPublisherFake struct {
	result queue.PublishAsyncRunResult
	err    error
	calls  int
}

func (f *recoveryPublisherFake) PublishAsyncRun(context.Context, queue.PublishAsyncRunParams) (queue.PublishAsyncRunResult, error) {
	f.calls++
	return f.result, f.err
}

func recoverySnapshot(status store.RunStatus, dispatch store.AsyncDispatchStatus) store.AsyncRecoverySnapshot {
	deadline := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	return store.AsyncRecoverySnapshot{
		TenantID: "tenant-a", RunID: "run-a", ConversationID: "conversation-a",
		UserMessageID: "message-a", RequestID: "request-a", CreatedBy: "user-a",
		Status: status, Mode: store.RunModeAuto, Model: "model-a",
		ConfigVersionID: "cfg_00000000-0000-4000-8000-000000000001", ConfigRevision: 1,
		ConfigManifestHash: strings.Repeat("c", 64),
		ExecutionVersion:   0, CreatedAt: time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC),
		Async: &store.AsyncExecutionSnapshot{
			ContractVersion: queue.AsyncContractVersion, DeadlineAt: deadline,
			ProfileHash: strings.Repeat("a", 64), InputHash: strings.Repeat("b", 64),
			DispatchStatus: dispatch, AttemptedAt: recoveryTimePtr(deadline),
		},
	}
}

func recoveryTimePtr(value time.Time) *time.Time {
	return &value
}

func recoveryMessage(snapshot store.AsyncRecoverySnapshot, streamID string) queue.RedisStreamMessage {
	entry := queue.RedisStreamMessage{ID: streamID, Fields: []queue.RedisStreamField{
		recoveryField("schema_version", "2"), recoveryField("tenant_id", snapshot.TenantID),
		recoveryField("run_id", snapshot.RunID), recoveryField("conversation_id", snapshot.ConversationID),
		recoveryField("user_message_id", snapshot.UserMessageID), recoveryField("request_id", snapshot.RequestID),
		recoveryField("created_by", snapshot.CreatedBy), recoveryField("mode", string(snapshot.Mode)),
		recoveryField("model", snapshot.Model), recoveryField("async_contract_version", "1"),
		recoveryField("config_version_id", snapshot.ConfigVersionID),
		recoveryField("config_revision", "1"),
		recoveryField("config_manifest_hash", snapshot.ConfigManifestHash),
		recoveryField("async_deadline_at", snapshot.Async.DeadlineAt.Format(time.RFC3339Nano)),
		recoveryField("async_profile_hash", snapshot.Async.ProfileHash),
		recoveryField("async_input_hash", snapshot.Async.InputHash), recoveryField("execution_version", "0"),
	}}
	return entry
}

func recoveryField(key, value string) queue.RedisStreamField {
	return queue.RedisStreamField{Key: key, Value: value}
}

func newRecoveryServiceForTest(st *recoveryStoreFake, redis *recoveryRedisFake, publisher *recoveryPublisherFake) *Service {
	service, err := NewService(st, redis, publisher, "stream", 10)
	if err != nil {
		panic(err)
	}
	return service
}

func TestReconcilePublishConfirmsOnlyCompleteEvidence(t *testing.T) {
	snapshot := recoverySnapshot(store.RunStatusQueued, store.AsyncDispatchStatusUnknown)
	redis := &recoveryRedisFake{
		marker: "1710000000000-0", markerFound: true,
		message: recoveryMessage(snapshot, "1710000000000-0"), messageFound: true,
	}
	st := &recoveryStoreFake{snapshot: snapshot}

	result, err := newRecoveryServiceForTest(st, redis, &recoveryPublisherFake{}).ReconcilePublish(context.Background(), "tenant-a", "run-a")
	if err != nil || !result.Confirmed || st.confirmCalls != 1 || len(st.cases) != 1 ||
		st.cases[0].Kind != store.AsyncRecoveryPublicationConfirmed {
		t.Fatalf("result = %+v, err = %v, confirms = %d, cases = %+v", result, err, st.confirmCalls, st.cases)
	}
}

func TestReconcilePublishWithoutEvidenceRecordsCase(t *testing.T) {
	snapshot := recoverySnapshot(store.RunStatusQueued, store.AsyncDispatchStatusPending)
	st := &recoveryStoreFake{snapshot: snapshot}
	redis := &recoveryRedisFake{}

	result, err := newRecoveryServiceForTest(st, redis, &recoveryPublisherFake{}).ReconcilePublish(context.Background(), "tenant-a", "run-a")
	if err != nil || result.Confirmed || len(st.cases) != 1 ||
		st.cases[0].Kind != store.AsyncRecoveryPublishUnconfirmed {
		t.Fatalf("result = %+v, err = %v, cases = %+v", result, err, st.cases)
	}
}

func TestScanPendingThresholdAndRunningWithoutPending(t *testing.T) {
	snapshot := recoverySnapshot(store.RunStatusRunning, store.AsyncDispatchStatusPublished)
	snapshot.Async.StreamID = "1710000000000-0"
	redis := &recoveryRedisFake{
		pending: []queue.RedisPendingMessage{{StreamID: snapshot.Async.StreamID, Idle: 2 * time.Minute, Deliveries: 2}},
		message: recoveryMessage(snapshot, snapshot.Async.StreamID), messageFound: true,
	}
	st := &recoveryStoreFake{
		snapshot: snapshot,
		running:  []store.AsyncRecoveryRunTarget{{TenantID: "tenant-b", RunID: "run-b"}},
	}

	result, err := newRecoveryServiceForTest(st, redis, &recoveryPublisherFake{}).ScanPending(context.Background(), "group", time.Minute)
	if err != nil || result.Recorded != 2 || result.WorkerWithoutPending != 1 || len(st.cases) != 2 {
		t.Fatalf("result = %+v, err = %v, cases = %+v", result, err, st.cases)
	}
}

func TestAckTerminalResolvesOnlyAfterACK(t *testing.T) {
	snapshot := recoverySnapshot(store.RunStatusSucceeded, store.AsyncDispatchStatusPublished)
	snapshot.Async.StreamID = "1710000000000-0"
	st := &recoveryStoreFake{snapshot: snapshot, caseID: "case-a"}
	redis := &recoveryRedisFake{
		pending: []queue.RedisPendingMessage{{StreamID: snapshot.Async.StreamID, Idle: time.Minute, Deliveries: 1}},
		message: recoveryMessage(snapshot, snapshot.Async.StreamID), messageFound: true, acked: true,
	}

	result, err := newRecoveryServiceForTest(st, redis, &recoveryPublisherFake{}).AckTerminal(context.Background(), "tenant-a", "run-a", "group")
	if err != nil || !result.Acked || redis.ackCalls != 1 || st.resolveCalls != 1 {
		t.Fatalf("result = %+v, err = %v, ack calls = %d, resolve calls = %d", result, err, redis.ackCalls, st.resolveCalls)
	}
}

func TestAckTerminalLeavesCaseOpenWhenACKNotConfirmed(t *testing.T) {
	snapshot := recoverySnapshot(store.RunStatusSucceeded, store.AsyncDispatchStatusPublished)
	snapshot.Async.StreamID = "1710000000000-0"
	st := &recoveryStoreFake{snapshot: snapshot, caseID: "case-a"}
	redis := &recoveryRedisFake{
		pending: []queue.RedisPendingMessage{{StreamID: snapshot.Async.StreamID}},
		message: recoveryMessage(snapshot, snapshot.Async.StreamID), messageFound: true,
	}

	result, err := newRecoveryServiceForTest(st, redis, &recoveryPublisherFake{}).AckTerminal(context.Background(), "tenant-a", "run-a", "group")
	if err != nil || result.Acked || st.resolveCalls != 0 {
		t.Fatalf("result = %+v, err = %v, resolve calls = %d", result, err, st.resolveCalls)
	}
}

func TestPublishUnattemptedRejectsAlreadyAttemptedAndUnknown(t *testing.T) {
	snapshot := recoverySnapshot(store.RunStatusQueued, store.AsyncDispatchStatusUnknown)
	publisher := &recoveryPublisherFake{}
	st := &recoveryStoreFake{snapshot: snapshot}

	_, err := newRecoveryServiceForTest(st, &recoveryRedisFake{}, publisher).PublishUnattempted(context.Background(), "tenant-a", "run-a")
	if !errors.Is(err, ErrRecoveryPublishTarget) || publisher.calls != 0 {
		t.Fatalf("error = %v, publisher calls = %d", err, publisher.calls)
	}
}
