package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type httpIssueSource func(context.Context, string, string) (store.Issue, error)

func (f httpIssueSource) GetIssue(ctx context.Context, tenant, id string) (store.Issue, error) {
	return f(ctx, tenant, id)
}

type httpIssueApproval bool

func (a httpIssueApproval) IsApproved(string, string, string) bool { return bool(a) }

func TestIssueHTTPAndRunBoundaries(t *testing.T) {
	for _, path := range []string{"/agent", "/conversations/conv/runs"} {
		for _, tc := range []struct {
			name     string
			status   int
			code     string
			approved bool
			missing  bool
			dbErr    error
			late     bool
			role     store.MembershipRole
			disabled bool
			removed  bool
		}{
			{name: "approved", status: 200, approved: true},
			{name: "not found", status: 200, missing: true},
			{name: "not approved", status: 403, code: codeModelAccessNotApproved},
			{name: "database", status: 500, code: codeInternalError, dbErr: errors.New("private-db-detail")},
			{name: "invalid row", status: 500, code: codeInternalError, dbErr: store.ErrInvalidIssueData},
			{name: "local deadline", status: 500, code: codeInternalError, late: true, approved: true},
			{name: "role downgraded", status: 403, code: codePermissionDenied, role: store.RoleViewer, approved: true},
			{name: "disabled", status: 401, code: codeUnauthenticated, disabled: true, approved: true},
			{name: "membership removed", status: 403, code: codeTenantAccessDenied, removed: true, approved: true},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				reads, queries := 0, 0
				identities := businessIdentityStoreFunc(func(context.Context, string, string) (store.UserIdentity, error) {
					reads++
					id := httpTestIdentity()
					if reads > 1 {
						if tc.role != "" {
							id.Membership.Role = tc.role
						}
						if tc.removed {
							return store.UserIdentity{UserID: id.UserID}, nil
						}
					}
					return store.UserIdentity{UserID: id.UserID, Disabled: reads > 1 && tc.disabled, Membership: &id.Membership}, nil
				})
				identity, err := auth.NewIdentityService(identities, businessVerifier{})
				if err != nil {
					t.Fatal(err)
				}
				item := issue.DemoIssues("local")[0]
				item.Description = "private-issue-description"
				source := httpIssueSource(func(ctx context.Context, tenant, id string) (store.Issue, error) {
					queries++
					if tenant != "local" || id != "ISSUE-001" {
						t.Fatal("untrusted query identity")
					}
					if tc.late {
						<-ctx.Done()
					}
					if tc.missing {
						return store.Issue{}, store.ErrIssueNotFound
					}
					return item, tc.dbErr
				})
				budget := time.Second
				if tc.late {
					budget = 10 * time.Millisecond
				}
				reader, err := issue.NewReader(source, httpIssueApproval(tc.approved), budget)
				if err != nil {
					t.Fatal(err)
				}
				replies := []string{`{"summary":"合成摘要"}`, `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`, `{"action":"answer"}`, `{"answer":"合成回答"}`}
				model, client := newFakeModel(t, replies...)
				var mu sync.Mutex
				var requests []string
				model.responder = func(body []byte) (int, string) {
					mu.Lock()
					defer mu.Unlock()
					requests = append(requests, string(body))
					if len(requests) > len(replies) {
						return 500, `{}`
					}
					return 200, replies[len(requests)-1]
				}
				runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, reader, nil, nil))
				if err != nil {
					t.Fatal(err)
				}
				st := newFakeConversationStore()
				logger, logs := capturedLogger()
				h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
					return auth.LoginResult{}, auth.ErrInvalidCredentials
				}), identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, runner, logger, handlerTestConfig(5*time.Second))
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", path, strings.NewReader(`{"question":"查询合成工单","mode":"auto"}`))
				req.Header.Set("Authorization", "Bearer synthetic-token")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "private-idempotency-key")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				wantStatus := tc.status
				run := path != "/agent"
				if run && wantStatus == 200 {
					wantStatus = 201
				}
				if rec.Code != wantStatus {
					t.Fatalf("status=%d want=%d", rec.Code, wantStatus)
				}
				if reads != 2 {
					t.Fatal("tool did not recheck identity")
				}
				permissionFailure := tc.role != "" || tc.disabled || tc.removed
				if (queries == 0) != permissionFailure {
					t.Fatal("query occurred on denied identity, or was missing")
				}
				mu.Lock()
				captured := strings.Join(requests, "\n")
				mu.Unlock()
				found := tc.status == 200 && !tc.missing
				if strings.Contains(captured, item.Description) != found {
					t.Fatal("model content boundary violated")
				}
				if tc.status == 200 {
					if model.callCount() != 4 {
						t.Fatal("success did not finish tool cycle")
					}
					if run {
						p, ok := st.lastFinish()
						if !ok || len(p.ToolCalls) != 1 || st.failCount() != 0 {
							t.Fatal("successful tool not persisted")
						}
						var output struct {
							Found bool `json:"found"`
						}
						if err := json.Unmarshal(p.ToolCalls[0].Output, &output); err != nil || output.Found != found {
							t.Fatal("incorrect persisted tool result")
						}
					}
				} else {
					requireErrorCode(t, rec, tc.code)
					if model.callCount() != 2 || st.finishCount() != 0 || strings.Contains(rec.Body.String(), item.Description) {
						t.Fatal("failed tool reached answer or success persistence")
					}
					if run {
						p, ok := st.lastFail()
						if !ok || p.Status != store.RunStatusFailed || p.ErrorCode != tc.code || p.ErrorStage != "tool" || p.ErrorOp != "execute" {
							t.Fatal("failed Run classification lost")
						}
						if st.lastFailContext().Err() != nil {
							t.Fatal("cleanup inherited canceled context")
						}
					}
				}
				if !run && (st.startCount() != 0 || st.finishCount() != 0 || st.failCount() != 0) {
					t.Fatal("/agent wrote a Run")
				}
				for _, secret := range []string{item.Description, "private-db-detail", "synthetic-token", "private-idempotency-key", "查询合成工单", "合成回答"} {
					if strings.Contains(logs.String(), secret) {
						t.Fatal("request log leaked sensitive fixture")
					}
				}
			})
		}
	}
}

func TestIssueRequestContextWinsFailureClassification(t *testing.T) {
	err := &agent.StageError{Stage: agent.StageTool, Op: "execute", Err: errors.Join(tool.ErrIssueLookupFailed, context.DeadlineExceeded)}
	if failure := classifyAgentFailure(t.Context(), err); failure.Status != 500 || failure.Code != codeInternalError {
		t.Fatal("local deadline became request deadline")
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if failure := classifyAgentFailure(expired, err); failure.Status != 504 || failure.Code != codeRequestTimeout || failure.Stage != "tool" {
		t.Fatal("request deadline lost priority")
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if failure := classifyAgentFailure(canceled, issue.ErrModelAccessNotApproved); failure.Status != 0 || failure.Code != codeRequestCanceled {
		t.Fatal("canceled request wrote denial")
	}
}

func TestIssueRequestEndFinalizesRun(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancel"}[canceled], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			queries := 0
			reader, err := issue.NewReader(httpIssueSource(func(queryCtx context.Context, _, _ string) (store.Issue, error) {
				queries++
				if canceled {
					cancel()
				}
				// 只有真正进入 Issue 查询后才触发结束，避免测试误走认证或模型超时路径。
				<-queryCtx.Done()
				return issue.DemoIssues("local")[0], nil
			}), httpIssueApproval(true), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			model, client := newFakeModel(t, `{"summary":"合成摘要"}`, `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`)
			runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, testRechecker{}, reader, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			st := newFakeConversationStore()
			h, err := newComponentHandler(runner, st, discardLogger(), handlerTestConfig(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/conversations/conv/runs", strings.NewReader(`{"question":"合成问题"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "issue-end-key")
			rec := httptest.NewRecorder()
			h.serveWithIdentity(rec, req)
			if queries != 1 || model.callCount() != 2 || st.finishCount() != 0 {
				t.Fatal("request ended outside Issue query or reached answer")
			}
			p, ok := st.lastFail()
			if !ok || p.ErrorStage != "tool" || p.ErrorOp != "execute" || st.lastFailContext().Err() != nil {
				t.Fatal("failure cleanup lost stage or inherited cancellation")
			}
			if canceled {
				if rec.Body.Len() != 0 || p.Status != store.RunStatusCanceled || p.ErrorCode != codeRequestCanceled {
					t.Fatal("cancel wrote response or wrong terminal state")
				}
			} else {
				if rec.Code != 504 || p.Status != store.RunStatusFailed || p.ErrorCode != codeRequestTimeout {
					t.Fatal("deadline not finalized")
				}
				requireErrorCode(t, rec, codeRequestTimeout)
			}
		})
	}
}
