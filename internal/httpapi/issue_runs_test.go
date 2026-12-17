package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

type draftIdentity struct {
	identityServiceFunc
	checks, denyAt int
}

func (d *draftIdentity) Recheck(ctx context.Context) (auth.CurrentIdentity, error) {
	d.checks++
	if d.checks == d.denyAt {
		return auth.CurrentIdentity{}, auth.ErrPermissionDenied
	}
	return d.Authenticate(ctx, "owner")
}

type draftHTTPStore struct {
	*fakeConversationStore
	pauses, needs, failures int
	pause                   store.PauseIssueRunParams
	failure                 store.FailIssueDraftParams
	writeErr                error
}

func (s *draftHTTPStore) PauseIssueRun(_ context.Context, p store.PauseIssueRunParams, _ io.Reader) (store.Approval, error) {
	s.pauses++
	s.pause = p
	return store.Approval{ApprovalID: "apr_test", Status: store.ApprovalStatusPending, ExpiresAt: conversationTestTime.Add(24 * time.Hour), BindingHash: "private-hash", Title: p.Title}, s.writeErr
}

func (s *draftHTTPStore) FinishIssueDraftNeedInput(_ context.Context, p store.IssueDraftNeedInputParams) error {
	s.needs++
	s.getResult.Run = store.Run{ID: p.RunID, Mode: store.RunModeCreateIssue, Status: store.RunStatusNeedInput, FinishedAt: &conversationTestTime, TokenUsage: p.TokenUsage}
	return s.writeErr
}

func (s *draftHTTPStore) FailIssueDraft(_ context.Context, p store.FailIssueDraftParams) error {
	s.failures++
	s.failure = p
	return s.writeErr
}

func TestIssueRunHTTPBoundary(t *testing.T) {
	const path = "/conversations/conv_1/runs"
	const body = `{"question":" private-question ","mode":"create_issue","approver_user_id":"reviewer"}`
	const proposal = `{"action":"propose_issue","arguments":{"title":"private-title","description":"private-description","kind":"bug"}}`
	setup := func(t *testing.T, reply string) (http.Handler, *draftHTTPStore, *draftIdentity, *fakeModel, *lockedBuffer) {
		t.Helper()
		s := &draftHTTPStore{fakeConversationStore: newFakeConversationStore()}
		c, model := newExecutingRunHandler(t, s.fakeConversationStore, reply)
		login := loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
			return auth.LoginResult{}, auth.ErrInvalidCredentials
		})
		id := &draftIdentity{identityServiceFunc: func(_ context.Context, token string) (auth.CurrentIdentity, error) {
			if token != "owner" {
				return auth.CurrentIdentity{}, auth.ErrUnauthenticated
			}
			return auth.CurrentIdentity{UserID: token, Membership: store.Membership{TenantID: "team", Role: store.RoleDeveloper}}, nil
		}}
		logger, logs := capturedLogger()
		h, err := NewAuthenticationHandler(login, id, s, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, c.agent, logger, handlerTestConfig(time.Minute))
		if err != nil {
			t.Fatal("申请路由初始化失败")
		}
		t.Cleanup(func() {
			if strings.Contains(logs.String(), "private-") {
				t.Error("结束日志泄露输入或提案")
			}
		})
		return h, s, id, model, logs
	}
	t.Run("gate", func(t *testing.T) {
		h, s, id, model, _ := setup(t, proposal)
		for _, tc := range []struct {
			url, raw string
			status   int
		}{
			{path + "?", body, 400}, {path + "?x=1", body, 400}, {"/agent", body, 400},
			{path, `{"question":"q","mode":"create_issue"}`, 400},
			{path, `{"question":"q","mode":"create_issue","approver_user_id":null}`, 400},
			{path, `{"question":"q","approver_user_id":null}`, 400},
			{path, strings.Replace(body, "create_issue", "documents", 1), 400},
			{path, strings.Replace(body, "create_issue", "auto", 1), 400},
			{path, strings.Replace(body, "create_issue", "unknown", 1), 400},
			{path, body[:len(body)-1] + `,"approved":true}`, 400},
			{path, body[:len(body)-1] + `,"approver_user_id":"other"}`, 400},
			{path, strings.Replace(body, "reviewer", "owner", 1), 403},
			{path, strings.Replace(body, "reviewer", strings.Repeat("a", 4097), 1), 400},
			{path, strings.Replace(body, "private-question", strings.Repeat("题", 4001), 1), 400},
			{path, body + strings.Repeat(" ", 16384), 413},
		} {
			rec := approvalHTTPCall(h, "POST", tc.url, "owner", tc.raw, "private-key")
			if rec.Code != tc.status || strings.Contains(rec.Body.String(), "private-") {
				t.Fatalf("非法输入状态 %d，预期 %d", rec.Code, tc.status)
			}
		}
		if approvalHTTPCall(h, "POST", path, "owner", body, "a", "b").Code != 400 {
			t.Fatal("接受重复幂等头")
		}
		// 伪造 Context 不得替代认证；裸组件即使有身份也没有生产申请入口。
		ctx, err := auth.WithIdentity(t.Context(), httpTestIdentity())
		if err != nil {
			t.Fatal("测试身份无效")
		}
		req := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(idempotencyKeyHeader, "private-key")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatal("伪造身份绕过认证")
		}
		bare, bareModel := newExecutingRunHandler(t, s.fakeConversationStore, proposal)
		if postRun(t, bare, path, "private-key", body).Code != 503 || bareModel.callCount() != 0 || s.startCount() != 0 || model.callCount() != 0 || id.checks != 0 {
			t.Fatal("无效申请触发业务调用")
		}
	})
	for _, name := range []string{"proposal", "need_input", "before", "after", "model_error", "lost_start", "lost_pause", "lost_need", "lost_failure", "local_timeout", "replay"} {
		t.Run(name, func(t *testing.T) {
			reply := proposal
			switch name {
			case "need_input", "lost_need":
				reply = `{"action":"need_input"}`
			case "model_error", "lost_failure":
				reply = `{"action":"private-invalid"}`
			}
			h, s, id, model, logs := setup(t, reply)
			status, calls, checks, pauses, needs, fails := 202, 1, 2, 1, 0, 0
			code := ""
			unknown := errors.Join(store.ErrRunCommitUnknown, context.DeadlineExceeded)
			switch name {
			case "proposal":
			case "need_input":
				status, pauses, needs = 201, 0, 1
			case "before":
				id.denyAt = 1
				status, calls, checks, pauses, fails, code = 403, 0, 1, 0, 1, codePermissionDenied
			case "after":
				id.denyAt = 2
				status, pauses, fails, code = 403, 0, 1, codePermissionDenied
			case "model_error":
				status, checks, pauses, fails, code = 502, 1, 0, 1, codeAgentFailed
			case "lost_start":
				s.startErr = unknown
				status, calls, checks, pauses, code = 500, 0, 0, 0, codeRunCommitUnknown
			case "lost_pause":
				s.writeErr = unknown
				status, code = 500, codeRunCommitUnknown
			case "lost_need":
				s.writeErr = unknown
				status, pauses, needs, code = 500, 0, 1, codeRunCommitUnknown
			case "lost_failure":
				s.writeErr = unknown
				status, checks, pauses, fails, code = 500, 1, 0, 1, codeRunCommitUnknown
			case "local_timeout":
				s.startErr = context.DeadlineExceeded
				status, calls, checks, pauses, code = 500, 0, 0, 0, codeRunPersistenceFailed
			case "replay":
				s.startReplay = &store.Run{ID: "run_test", Mode: store.RunModeCreateIssue, Status: store.RunStatusRunning}
				s.getResult.Run = store.Run{ID: "run_test", Mode: store.RunModeCreateIssue, Status: store.RunStatusPendingVerification, Approval: &store.RunApproval{Status: store.ApprovalStatusApproved}}
				status, calls, checks, pauses = 200, 0, 0, 0
			}
			raw := body
			if name == "proposal" {
				raw = strings.Replace(body, "private-question", strings.Repeat("题", 4000), 1)
				raw += strings.Repeat(" ", 16384-len(raw))
			}
			rec := approvalHTTPCall(h, "POST", path, "owner", raw, "private-key")
			if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "private-") || len(logLines(t, logs)) != 1 {
				t.Fatalf("状态或脱敏不符：%d，预期 %d", rec.Code, status)
			}
			p, ok := s.lastStarted()
			if !ok || p.UserID != "owner" || p.TenantID != "team" || p.ApproverUserID != "reviewer" || p.ParentDeadline.IsZero() || s.startCount() != 1 || model.callCount() != calls || id.checks != checks || s.pauses != pauses || s.needs != needs || s.failures != fails || s.failCount()+s.finishCount() != 0 {
				t.Fatal("身份、期限、模型调用或专用收尾次数不符")
			}
			if code != "" {
				var v errorResponse
				if json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Error.Code != code || name == "lost_start" && v.RunID != "" {
					t.Fatal("错误分类或候选 ID 泄露")
				}
				if name == "model_error" && (s.failure.ErrorStage == "" || s.failure.ErrorOp == "") {
					t.Fatal("未保留模型错误阶段")
				}
				return
			}
			var v runResponse
			if json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Mode != "create_issue" || v.Created != (name != "replay") || v.ToolCalls == nil || len(v.ToolCalls) != 0 || v.Answer != "" || v.AssistantMessageID != "" || v.IssueID != "" {
				t.Fatal("未执行的申请投影错误")
			}
			switch name {
			case "proposal":
				if v.Status != "waiting_approval" || v.Approval == nil || v.Approval.Status != "pending" || v.FinishedAt != nil || v.TokenUsage == nil || s.pause.Title != "private-title" || s.pause.RunID != p.RunID || s.getResultCount() != 0 {
					t.Fatal("应只返回刚提交的挂单快照")
				}
			case "need_input":
				if v.Status != "need_input" || v.Approval != nil || v.FinishedAt == nil || v.TokenUsage == nil {
					t.Fatal("信息不足终态不符")
				}
			case "replay":
				if v.Status != "pending_verification" || v.Approval == nil || v.Approval.Status != "approved" || s.getResultCount() != 1 {
					t.Fatal("未按当前快照重放")
				}
			}
		})
	}
	t.Run("timeouts", func(t *testing.T) {
		timeout := context.DeadlineExceeded
		for _, tc := range []struct {
			err, parent error
			status      int
			code        string
		}{
			{timeout, nil, 504, codeRequestTimeout},
			{errors.Join(store.ErrWorkflowDecisionTimeout, timeout), nil, 500, codeInternalError},
			{errors.Join(store.ErrRunSnapshotTimeout, timeout), nil, 500, codeInternalError},
			{errors.Join(store.ErrWorkflowDecisionTimeout, timeout), timeout, 504, codeRequestTimeout},
			{errors.Join(store.ErrApprovalCommitUnknown, timeout), timeout, 500, codeApprovalCommitUnknown},
			{errors.Join(store.ErrApprovalExecutionUnconfirmed, store.ErrApprovalCommitUnknown, timeout), timeout, 500, codeApprovalExecutionUnconfirmed},
		} {
			if got := approvalFailureFor(tc.err, tc.parent); got.status != tc.status || got.code != tc.code {
				t.Fatal("审批超时优先级错误")
			}
		}
		if got := issueRunFailure(errors.Join(store.ErrRunCommitUnknown, timeout), timeout); got.status != 500 || got.code != codeRunCommitUnknown {
			t.Fatal("启动提交未知被父超时覆盖")
		}
	})
	t.Run("disconnected", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, tc := range []struct {
			code  string
			cause error
		}{
			{codeRequestCanceled, store.ErrRunSnapshotTimeout},
			{codeApprovalCommitUnknown, store.ErrApprovalCommitUnknown},
			{codeApprovalExecutionUnconfirmed, store.ErrApprovalExecutionUnconfirmed},
			{codeRunCommitUnknown, store.ErrRunCommitUnknown},
		} {
			rec := httptest.NewRecorder()
			s := &requestScope{ctx: ctx, recorder: &statusRecorder{ResponseWriter: rec}, state: &requestLog{}}
			err := errors.Join(tc.cause, context.Canceled)
			switch tc.cause {
			case store.ErrRunCommitUnknown:
				s.writeIssueRunError("run", err)
			case store.ErrRunSnapshotTimeout:
				s.writeQueryError(err)
			default:
				s.writeApprovalError(err)
			}
			if rec.Body.Len() != 0 || s.recorder.status != 0 || s.state.code != tc.code {
				t.Fatal("客户端断开后仍写响应或丢失提交分类")
			}
		}
	})
}
