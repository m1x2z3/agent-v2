package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type httpLogSource func(context.Context, store.SearchErrorLogsParams) ([]store.ErrorLog, error)

func (f httpLogSource) SearchErrorLogs(ctx context.Context, p store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
	return f(ctx, p)
}

type httpLogApproval func(string, string, string) bool

func (f httpLogApproval) IsApproved(tenant, id, hash string) bool { return f(tenant, id, hash) }

func TestErrorLogHTTPAndRunBoundaries(t *testing.T) {
	for _, path := range []string{"/agent", "/conversations/conv/runs"} {
		for _, tc := range []struct {
			name   string
			status int
			code   string
		}{
			{"approved", 200, ""}, {"empty", 200, ""}, {"denied", 403, codeModelAccessNotApproved},
			{"database", 500, codeInternalError}, {"invalid-row", 500, codeInternalError},
			{"query-timeout", 500, codeInternalError}, {"approval-timeout", 500, codeInternalError},
			{"downgraded", 403, codePermissionDenied}, {"disabled", 401, codeUnauthenticated}, {"removed", 403, codeTenantAccessDenied},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				reads, queries := 0, 0
				identity, err := auth.NewIdentityService(businessIdentityStoreFunc(func(context.Context, string, string) (store.UserIdentity, error) {
					reads++
					id := httpTestIdentity()
					id.Membership.Role = store.RoleMaintainer
					if reads > 1 && tc.name == "downgraded" {
						id.Membership.Role = store.RoleDeveloper
					}
					if reads > 1 && tc.name == "removed" {
						return store.UserIdentity{UserID: id.UserID}, nil
					}
					return store.UserIdentity{UserID: id.UserID, Disabled: reads > 1 && tc.name == "disabled", Membership: &id.Membership}, nil
				}), businessVerifier{})
				if err != nil {
					t.Fatal(err)
				}
				item := errorlog.DemoLogs("local")[0]
				item.Message = "private-log-message"
				var opCtx context.Context
				source := httpLogSource(func(ctx context.Context, p store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
					queries++
					opCtx = ctx
					if p.TenantID != "local" {
						t.Fatal("untrusted tenant")
					}
					switch tc.name {
					case "empty":
						return nil, nil
					case "database":
						return nil, errors.New("private-database-diagnostic")
					case "invalid-row":
						return nil, store.ErrInvalidErrorLogData
					case "query-timeout":
						<-ctx.Done()
					}
					return []store.ErrorLog{item}, nil
				})
				approval := httpLogApproval(func(string, string, string) bool {
					if tc.name == "approval-timeout" {
						<-opCtx.Done()
						return false
					}
					return tc.name != "denied"
				})
				budget := time.Second
				if strings.Contains(tc.name, "timeout") {
					budget = 10 * time.Millisecond
				}
				reader, err := errorlog.NewReader(source, approval, budget)
				if err != nil {
					t.Fatal(err)
				}
				replies := []string{`{"summary":"合成摘要"}`, `{"action":"call_tool","tool_name":"search_error_logs","arguments":{"start_time":"2026-12-01T00:00:00Z","end_time":"2026-12-07T00:00:00Z","limit":1}}`, `{"action":"answer"}`, `{"answer":"合成回答"}`}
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
				runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, nil, nil, reader))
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
				req := httptest.NewRequest("POST", path, strings.NewReader(`{"question":"private-question","mode":"auto"}`))
				req.Header.Set("Authorization", "Bearer private-token")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "private-key")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				status := tc.status
				run := path != "/agent"
				if run && status == 200 {
					status = 201
				}
				if rec.Code != status {
					t.Fatalf("status=%d want=%d", rec.Code, status)
				}
				denied := tc.name == "downgraded" || tc.name == "disabled" || tc.name == "removed"
				if reads != 2 || (queries == 0) != denied {
					t.Fatal("identity not rechecked before query")
				}
				mu.Lock()
				captured := strings.Join(requests, "\n")
				mu.Unlock()
				if strings.Contains(captured, item.Message) != (tc.name == "approved") {
					t.Fatal("unapproved content reached model")
				}
				if tc.status == 200 {
					if model.callCount() != 4 {
						t.Fatal("success did not complete cycle")
					}
					if run {
						p, ok := st.lastFinish()
						if !ok || len(p.ToolCalls) != 1 || st.failCount() != 0 {
							t.Fatal("tool snapshot missing")
						}
					}
				} else {
					requireErrorCode(t, rec, tc.code)
					if model.callCount() != 2 || st.finishCount() != 0 || strings.Contains(rec.Body.String(), item.Message) {
						t.Fatal("failure reached answer or leaked")
					}
					if run {
						p, ok := st.lastFail()
						if !ok || p.Status != store.RunStatusFailed || p.ErrorCode != tc.code || p.ErrorStage != "tool" || p.ErrorOp != "execute" || st.lastFailContext().Err() != nil {
							t.Fatal("failure not finalized safely")
						}
					}
				}
				if !run && (st.startCount() != 0 || st.finishCount() != 0 || st.failCount() != 0) {
					t.Fatal("transient request persisted run")
				}
				for _, secret := range []string{item.Message, "private-database-diagnostic", "private-question", "private-token", "private-key", "合成回答"} {
					if strings.Contains(logs.String(), secret) {
						t.Fatal("diagnostic leaked")
					}
				}
			})
		}
	}
}

func TestErrorLogRequestContextClassification(t *testing.T) {
	err := &agent.StageError{Stage: agent.StageTool, Op: "execute", Err: errors.Join(errorlog.ErrSearchTimeout, context.DeadlineExceeded)}
	if failure := classifyAgentFailure(t.Context(), err); failure.Status != 500 || failure.Code != codeInternalError {
		t.Fatal("local timeout became request timeout")
	}
	expired, stop := context.WithDeadline(t.Context(), time.Time{})
	defer stop()
	if failure := classifyAgentFailure(expired, err); failure.Status != 504 || failure.Code != codeRequestTimeout {
		t.Fatal("request timeout lost priority")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if failure := classifyAgentFailure(canceled, errorlog.ErrModelAccessNotApproved); failure.Status != 0 || failure.Code != codeRequestCanceled {
		t.Fatal("canceled request wrote denial")
	}
}

type httpLogIdentity struct{ auth.CurrentIdentity }

func (i httpLogIdentity) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return i.CurrentIdentity, nil
}

func TestErrorLogRequestEndFinalizesRun(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancel"}[canceled], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			queries := 0
			reader, err := errorlog.NewReader(httpLogSource(func(queryCtx context.Context, _ store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
				queries++
				if canceled {
					cancel()
				}
				<-queryCtx.Done()
				return errorlog.DemoLogs("local")[:1], nil
			}), httpLogApproval(func(string, string, string) bool { return true }), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			model, client := newFakeModel(t, `{"summary":"合成摘要"}`, `{"action":"call_tool","tool_name":"search_error_logs","arguments":{"start_time":"2026-12-01T00:00:00Z","end_time":"2026-12-07T00:00:00Z"}}`)
			identity := httpTestIdentity()
			identity.Membership.Role = store.RoleMaintainer
			runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, httpLogIdentity{identity}, nil, nil, reader))
			if err != nil {
				t.Fatal(err)
			}
			st := newFakeConversationStore()
			h, err := newComponentHandler(runner, st, discardLogger(), handlerTestConfig(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			ctx, err = auth.WithIdentity(ctx, identity)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/conversations/conv/runs", strings.NewReader(`{"question":"合成问题"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "log-end-key")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if queries != 1 || model.callCount() != 2 || st.finishCount() != 0 {
				t.Fatal("request ended outside log query or generated answer")
			}
			p, ok := st.lastFail()
			if !ok || p.ErrorStage != "tool" || p.ErrorOp != "execute" || st.lastFailContext().Err() != nil {
				t.Fatal("failure cleanup inherited cancellation")
			}
			if canceled {
				if rec.Body.Len() != 0 || p.Status != store.RunStatusCanceled || p.ErrorCode != codeRequestCanceled {
					t.Fatal("cancel wrote response or wrong terminal state")
				}
			} else if rec.Code != 504 || p.Status != store.RunStatusFailed || p.ErrorCode != codeRequestTimeout {
				t.Fatal("request timeout not finalized")
			}
		})
	}
}
