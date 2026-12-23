package queue

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/store"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

type workerRedisFake struct {
	message     RedisStreamMessage
	found       bool
	readErr     error
	ensureCalls int
	readCalls   int
	ackCalls    int
	acked       bool
	ackErr      error
	ackIDs      []string
	ackIDErr    error
}

func (f *workerRedisFake) EnsureConsumerGroup(context.Context, string, string) error {
	f.ensureCalls++
	return nil
}

func (f *workerRedisFake) ReadConsumerMessage(context.Context, string, string, string, time.Duration) (RedisStreamMessage, bool, error) {
	f.readCalls++
	return f.message, f.found, f.readErr
}

func (f *workerRedisFake) AckConsumerMessage(_ context.Context, _, _, id string) (bool, error) {
	f.ackCalls++
	f.ackIDs = append(f.ackIDs, id)
	if f.ackIDErr != nil {
		return false, f.ackIDErr
	}
	return f.acked, f.ackErr
}

func (f *workerRedisFake) PendingSummary(context.Context, string, string) (RedisPendingSummary, error) {
	return RedisPendingSummary{}, nil
}

type workerStoreFake struct {
	claim        store.AsyncWorkerClaimResult
	claimErr     error
	finish       store.FinishRunParams
	finishErr    error
	fail         store.FailRunParams
	failErr      error
	needInput    *store.IssueDraftNeedInputParams
	needInputErr error
	pause        *store.PauseIssueRunParams
	pauseErr     error
	issueFail    *store.FailIssueDraftParams
	issueFailErr error
}

func (f *workerStoreFake) ClaimAsyncRun(context.Context, store.AsyncWorkerClaimParams) (store.AsyncWorkerClaimResult, error) {
	return f.claim, f.claimErr
}
func (f *workerStoreFake) FinishRun(_ context.Context, p store.FinishRunParams) (store.Run, error) {
	f.finish = p
	return store.Run{}, f.finishErr
}
func (f *workerStoreFake) FailRun(_ context.Context, p store.FailRunParams) (store.Run, error) {
	f.fail = p
	return store.Run{}, f.failErr
}
func (f *workerStoreFake) FinishIssueDraftNeedInput(_ context.Context, p store.IssueDraftNeedInputParams) error {
	f.needInput = &p
	return f.needInputErr
}
func (f *workerStoreFake) FailIssueDraft(_ context.Context, p store.FailIssueDraftParams) error {
	f.issueFail = &p
	return f.issueFailErr
}
func (f *workerStoreFake) PauseIssueRun(_ context.Context, p store.PauseIssueRunParams, _ io.Reader) (store.Approval, error) {
	f.pause = &p
	return store.Approval{}, f.pauseErr
}

type workerAgentFake struct {
	autoResult agent.Result
	autoErr    error
	docResult  agent.Result
	docErr     error
	draft      agent.IssueDraftResult
	draftErr   error
	autoCalls  int
	docCalls   int
	draftCalls int
}

func (f *workerAgentFake) Run(context.Context, string) (agent.Result, error) {
	f.autoCalls++
	return f.autoResult, f.autoErr
}
func (f *workerAgentFake) RunWithModel(context.Context, string, string) (agent.Result, error) {
	f.autoCalls++
	return f.autoResult, f.autoErr
}
func (f *workerAgentFake) RunDocuments(context.Context, string) (agent.Result, error) {
	f.docCalls++
	return f.docResult, f.docErr
}
func (f *workerAgentFake) RunDocumentsWithModel(context.Context, string, string) (agent.Result, error) {
	f.docCalls++
	return f.docResult, f.docErr
}
func (f *workerAgentFake) PrepareIssueDraft(context.Context, tool.IdentityRechecker, string) (agent.IssueDraftResult, error) {
	f.draftCalls++
	return f.draft, f.draftErr
}
func (f *workerAgentFake) PrepareIssueDraftWithModel(context.Context, tool.IdentityRechecker, string, string) (agent.IssueDraftResult, error) {
	f.draftCalls++
	return f.draft, f.draftErr
}

type workerIdentityFake struct {
	identity     auth.CurrentIdentity
	err          error
	recheckCalls int
}

type workerProfileFake struct {
	hash string
	err  error
}

func (f *workerProfileFake) ProfileHash(store.RunMode) (string, error) {
	return f.hash, f.err
}

func (f *workerIdentityFake) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return f.identity, f.err
}
func (f *workerIdentityFake) RecheckBoundIdentity(context.Context, string, string, time.Time) (auth.CurrentIdentity, error) {
	f.recheckCalls++
	return f.identity, f.err
}

func workerIdentity() auth.CurrentIdentity {
	return auth.CurrentIdentity{
		UserID:     "user-a",
		Membership: store.Membership{TenantID: "tenant-a", Role: store.RoleDeveloper},
		ExpiresAt:  time.Now().Add(time.Minute),
	}
}

func workerEntry() RedisStreamMessage {
	fields := []RedisStreamField{
		{"schema_version", "2"}, {"tenant_id", "tenant-a"}, {"run_id", "run-a"},
		{"conversation_id", "conversation-a"}, {"user_message_id", "message-a"},
		{"request_id", "request-a"}, {"created_by", "user-a"}, {"mode", "auto"},
		{"model", "model-a"}, {"async_contract_version", "1"},
		{"config_version_id", "cfg_00000000-0000-4000-8000-000000000001"},
		{"config_revision", "1"},
		{"config_manifest_hash", strings.Repeat("c", 64)},
		{"async_deadline_at", time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)},
		{"async_profile_hash", strings.Repeat("a", 64)}, {"async_input_hash", strings.Repeat("b", 64)},
		{"execution_version", "0"},
	}
	return RedisStreamMessage{ID: "1710000000000-0", Fields: fields}
}

func newWorkerForTest(st *workerStoreFake, redis *workerRedisFake, runner *workerAgentFake, identity *workerIdentityFake) *Worker {
	worker, err := NewWorker(redis, st, "stream", "group", "consumer", time.Second, runner, identity,
		&workerProfileFake{hash: strings.Repeat("a", 64)})
	if err != nil {
		panic(err)
	}
	worker.random = strings.NewReader(strings.Repeat("x", 32))
	return worker
}

func claimedResult(mode store.RunMode) store.AsyncWorkerClaimResult {
	return store.AsyncWorkerClaimResult{
		Claimed: true,
		Status:  store.RunStatusRunning,
		Execution: &store.AsyncWorkerExecution{
			TenantID: "tenant-a", RunID: "run-a", ConversationID: "conversation-a",
			UserMessageID: "message-a", RequestID: "request-a", CreatedBy: "user-a",
			Mode: mode, Model: "model-a", Question: "question",
			ConfigVersionID: "cfg_00000000-0000-4000-8000-000000000001", ConfigRevision: 1,
			ConfigManifestHash: strings.Repeat("c", 64),
			DeadlineAt:         time.Now().Add(time.Minute), ProfileHash: strings.Repeat("a", 64),
			InputHash: strings.Repeat("b", 64), StreamID: "1710000000000-0",
		},
	}
}

func TestWorkerProcessMessageRejectsInvalidEntryWithoutACK(t *testing.T) {
	redis := &workerRedisFake{message: workerEntry(), acked: true}
	redis.message.Fields[0].Value = "2"
	st := &workerStoreFake{}
	worker := newWorkerForTest(st, redis, &workerAgentFake{}, &workerIdentityFake{identity: workerIdentity()})

	_, err := worker.ProcessMessage(context.Background(), redis.message)
	if !errors.Is(err, ErrWorkerMessage) || redis.ackCalls != 0 {
		t.Fatalf("ProcessMessage() error = %v, ack calls = %d", err, redis.ackCalls)
	}
}

func TestWorkerProcessMessageAlreadyHandledOnlyACKs(t *testing.T) {
	redis := &workerRedisFake{message: workerEntry(), acked: true}
	st := &workerStoreFake{claim: store.AsyncWorkerClaimResult{AlreadyHandled: true, Status: store.RunStatusSucceeded}}
	runner := &workerAgentFake{}
	worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})

	result, err := worker.ProcessMessage(context.Background(), redis.message)
	if err != nil || !result.Acked || runner.autoCalls != 0 || redis.ackCalls != 1 {
		t.Fatalf("result = %+v, err = %v, agent calls = %d, ack calls = %d", result, err, runner.autoCalls, redis.ackCalls)
	}
}

func TestWorkerProcessMessageRunsAutoAndACKsAfterFinish(t *testing.T) {
	redis := &workerRedisFake{message: workerEntry(), acked: true}
	st := &workerStoreFake{claim: claimedResult(store.RunModeAuto)}
	runner := &workerAgentFake{autoResult: agent.Result{Analysis: structAnalysis(), Answer: structAnswer()}}
	identity := &workerIdentityFake{identity: workerIdentity()}
	worker := newWorkerForTest(st, redis, runner, identity)

	result, err := worker.ProcessMessage(context.Background(), redis.message)
	if err != nil || !result.Acked || runner.autoCalls != 1 || st.finish.RunID != "run-a" ||
		st.finish.Mode != store.RunModeAuto || redis.ackCalls != 1 || identity.recheckCalls != 1 {
		t.Fatalf("result = %+v, err = %v, finish = %+v, agent calls = %d, ack calls = %d, rechecks = %d",
			result, err, st.finish, runner.autoCalls, redis.ackCalls, identity.recheckCalls)
	}
}

func TestWorkerDocumentsAndIssueDraftPaths(t *testing.T) {
	t.Run("documents", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: true}
		st := &workerStoreFake{claim: claimedResult(store.RunModeDocuments)}
		runner := &workerAgentFake{docResult: agent.Result{Analysis: structAnalysis(), Answer: structAnswer()}}
		worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})
		worker.ProcessMessage(context.Background(), redis.message)
		if runner.docCalls != 1 || st.finish.Mode != store.RunModeDocuments {
			t.Fatalf("documents calls = %d, finish mode = %q", runner.docCalls, st.finish.Mode)
		}
	})
	t.Run("need input", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: true}
		st := &workerStoreFake{claim: claimedResult(store.RunModeCreateIssue)}
		runner := &workerAgentFake{draft: agent.IssueDraftResult{NeedInput: &agent.IssueDraftClarification{}}}
		worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})
		worker.ProcessMessage(context.Background(), redis.message)
		if runner.draftCalls != 1 || st.needInput == nil || redis.ackCalls != 1 {
			t.Fatalf("draft calls = %d, need input = %v, ack calls = %d", runner.draftCalls, st.needInput, redis.ackCalls)
		}
	})
	t.Run("approval", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: true}
		st := &workerStoreFake{claim: claimedResult(store.RunModeCreateIssue)}
		st.claim.Execution.ApproverUserID = "approver-a"
		runner := &workerAgentFake{draft: agent.IssueDraftResult{ApprovalRequired: &agent.IssueDraftApproval{
			Title: "title", Description: "description", Kind: "bug",
		}}}
		worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})
		worker.ProcessMessage(context.Background(), redis.message)
		if st.pause == nil || st.pause.ApproverUserID != "approver-a" || redis.ackCalls != 1 {
			t.Fatalf("pause = %+v, ack calls = %d", st.pause, redis.ackCalls)
		}
	})
}

func TestWorkerDoesNotACKAfterFinishFailureOrACKFailure(t *testing.T) {
	t.Run("finish failure", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: true}
		st := &workerStoreFake{claim: claimedResult(store.RunModeAuto), finishErr: errors.New("finish failed")}
		worker := newWorkerForTest(st, redis, &workerAgentFake{autoResult: agent.Result{Analysis: structAnalysis(), Answer: structAnswer()}}, &workerIdentityFake{identity: workerIdentity()})
		if _, err := worker.ProcessMessage(context.Background(), redis.message); err == nil || redis.ackCalls != 0 {
			t.Fatalf("err = %v, ack calls = %d", err, redis.ackCalls)
		}
	})
	t.Run("ack failure", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: false}
		st := &workerStoreFake{claim: store.AsyncWorkerClaimResult{AlreadyHandled: true}}
		worker := newWorkerForTest(st, redis, &workerAgentFake{}, &workerIdentityFake{identity: workerIdentity()})
		if _, err := worker.ProcessMessage(context.Background(), redis.message); !errors.Is(err, ErrWorkerAck) {
			t.Fatalf("err = %v, want ErrWorkerAck", err)
		}
	})
}

func TestWorkerRunningClaimDoesNotExecuteOrACK(t *testing.T) {
	redis := &workerRedisFake{message: workerEntry(), acked: true}
	st := &workerStoreFake{claimErr: store.ErrAsyncRunInProgress}
	runner := &workerAgentFake{}
	worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})

	result, err := worker.ProcessMessage(context.Background(), redis.message)
	if !errors.Is(err, ErrWorkerRunning) || result.Status != WorkerMessageRunning ||
		runner.autoCalls != 0 || redis.ackCalls != 0 {
		t.Fatalf("result = %+v, err = %v, agent calls = %d, ack calls = %d",
			result, err, runner.autoCalls, redis.ackCalls)
	}
}

func TestWorkerIdentityFailureFailsAndACKsOnlyAfterDatabaseClose(t *testing.T) {
	for _, mode := range []store.RunMode{store.RunModeAuto, store.RunModeCreateIssue} {
		t.Run(string(mode), func(t *testing.T) {
			redis := &workerRedisFake{message: workerEntry(), acked: true}
			st := &workerStoreFake{claim: claimedResult(mode)}
			identity := &workerIdentityFake{err: errors.New("identity unavailable")}
			worker := newWorkerForTest(st, redis, &workerAgentFake{}, identity)

			result, err := worker.ProcessMessage(context.Background(), redis.message)
			if err != nil || !result.Acked || redis.ackCalls != 1 {
				t.Fatalf("result = %+v, err = %v, ack calls = %d", result, err, redis.ackCalls)
			}
			if mode == store.RunModeCreateIssue {
				if st.issueFail == nil || st.issueFail.ErrorCode != "ASYNC_IDENTITY_RECHECK_FAILED" {
					t.Fatalf("issue fail = %+v", st.issueFail)
				}
			} else if st.fail.ErrorCode != "ASYNC_IDENTITY_RECHECK_FAILED" {
				t.Fatalf("fail = %+v", st.fail)
			}
		})
	}
}

func TestWorkerProfileFailureDoesNotCallAgentAndACKsAfterFailureClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{name: "mismatch", code: "ASYNC_PROFILE_MISMATCH"},
		{name: "provider error", err: errors.New("profile unavailable"), code: "ASYNC_PROFILE_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 两种 profile 故障都必须先写固定失败证据，再 ACK，且不能进入 Agent。
			redis := &workerRedisFake{message: workerEntry(), acked: true}
			st := &workerStoreFake{claim: claimedResult(store.RunModeAuto)}
			runner := &workerAgentFake{}
			worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})
			worker.profile = &workerProfileFake{hash: strings.Repeat("c", 64), err: tc.err}

			result, err := worker.ProcessMessage(context.Background(), redis.message)
			if err != nil || !result.Acked || runner.autoCalls != 0 || redis.ackCalls != 1 ||
				st.fail.ErrorCode != tc.code || st.finish.RunID != "" {
				t.Fatalf("result = %+v, err = %v, agent calls = %d, ack calls = %d, fail = %+v, finish = %+v",
					result, err, runner.autoCalls, redis.ackCalls, st.fail, st.finish)
			}
		})
	}
}

func TestWorkerIssueDraftFailureDoesNotACKWhenFailureCloseFails(t *testing.T) {
	redis := &workerRedisFake{message: workerEntry(), acked: true}
	st := &workerStoreFake{
		claim:        claimedResult(store.RunModeCreateIssue),
		issueFailErr: errors.New("close failed"),
	}
	runner := &workerAgentFake{draftErr: errors.New("agent failed")}
	worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})

	_, err := worker.ProcessMessage(context.Background(), redis.message)
	if err == nil || redis.ackCalls != 0 || st.issueFail == nil {
		t.Fatalf("err = %v, ack calls = %d, issue fail = %+v", err, redis.ackCalls, st.issueFail)
	}
}

func TestWorkerACKUsesDecodedStreamID(t *testing.T) {
	redis := &workerRedisFake{message: workerEntry(), acked: true}
	st := &workerStoreFake{claim: store.AsyncWorkerClaimResult{AlreadyHandled: true}}
	worker := newWorkerForTest(st, redis, &workerAgentFake{}, &workerIdentityFake{identity: workerIdentity()})

	if _, err := worker.ProcessMessage(context.Background(), redis.message); err != nil {
		t.Fatalf("ProcessMessage() error = %v", err)
	}
	if len(redis.ackIDs) != 1 || redis.ackIDs[0] != redis.message.ID {
		t.Fatalf("ack IDs = %#v, want %q", redis.ackIDs, redis.message.ID)
	}
}

func TestWorkerDeadlineWritesFixedFailureBeforeACK(t *testing.T) {
	t.Run("standard", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: true}
		claim := claimedResult(store.RunModeAuto)
		claim.Execution.DeadlineAt = time.Now().Add(-time.Second)
		st := &workerStoreFake{claim: claim}
		runner := &workerAgentFake{autoResult: agent.Result{Analysis: structAnalysis(), Answer: structAnswer()}}
		worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})

		result, err := worker.ProcessMessage(context.Background(), redis.message)
		if err != nil || !result.Acked || st.fail.ErrorCode != "ASYNC_RUN_EXPIRED" ||
			st.finish.RunID != "" || redis.ackCalls != 1 {
			t.Fatalf("result = %+v, err = %v, fail = %+v, finish = %+v, ack calls = %d",
				result, err, st.fail, st.finish, redis.ackCalls)
		}
	})

	t.Run("issue draft", func(t *testing.T) {
		redis := &workerRedisFake{message: workerEntry(), acked: true}
		claim := claimedResult(store.RunModeCreateIssue)
		claim.Execution.DeadlineAt = time.Now().Add(-time.Second)
		st := &workerStoreFake{claim: claim}
		runner := &workerAgentFake{draft: agent.IssueDraftResult{NeedInput: &agent.IssueDraftClarification{}}}
		worker := newWorkerForTest(st, redis, runner, &workerIdentityFake{identity: workerIdentity()})

		result, err := worker.ProcessMessage(context.Background(), redis.message)
		if err != nil || !result.Acked || st.issueFail == nil ||
			st.issueFail.ErrorCode != "ASYNC_RUN_EXPIRED" || st.needInput != nil || redis.ackCalls != 1 {
			t.Fatalf("result = %+v, err = %v, issue fail = %+v, need input = %+v, ack calls = %d",
				result, err, st.issueFail, st.needInput, redis.ackCalls)
		}
	})
}

func structAnalysis() structuredoutput.TaskAnalysis {
	return structuredoutput.TaskAnalysis{Summary: "summary"}
}

func structAnswer() structuredoutput.FinalAnswer {
	return structuredoutput.FinalAnswer{Answer: "answer"}
}
