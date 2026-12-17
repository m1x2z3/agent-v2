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
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
	"agent-v2/internal/tool"
)

type httpCommitSource func(context.Context, string, string) (store.GitRepository, error)

func (f httpCommitSource) GetEnabledGitRepository(ctx context.Context, tenant, id string) (store.GitRepository, error) {
	return f(ctx, tenant, id)
}

type httpCommitApproval bool

func (a httpCommitApproval) IsApproved(string, string, string) bool { return bool(a) }

func TestCommitsHTTPAndRunBoundaries(t *testing.T) {
	dir := testutil.Repository(t, "private-commit-title")
	meta, err := gitrepo.ResolveDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	git, err := gitrepo.NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/agent", "/conversations/conv/runs"} {
		for _, tc := range []struct {
			name                                       string
			status                                     int
			code                                       string
			approved, missing, late, disabled, removed bool
			role                                       store.MembershipRole
			dbErr                                      error
		}{
			{name: "success", status: 200, approved: true},
			{name: "unapproved", status: 403, code: codeModelAccessNotApproved},
			{name: "unavailable", status: 403, code: codePermissionDenied, missing: true},
			{name: "database", status: 500, code: codeInternalError, dbErr: errors.New("private-db-detail")},
			{name: "local budget", status: 500, code: codeInternalError, late: true},
			{name: "store deadline", status: 500, code: codeInternalError, dbErr: context.DeadlineExceeded},
			{name: "role downgraded", status: 403, code: codePermissionDenied, role: store.RoleViewer},
			{name: "disabled", status: 401, code: codeUnauthenticated, disabled: true},
			{name: "removed", status: 403, code: codeTenantAccessDenied, removed: true},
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
				source := httpCommitSource(func(ctx context.Context, tenant, id string) (store.GitRepository, error) {
					queries++
					if tenant != "local" || id != "repo" {
						t.Fatal("可信身份错误")
					}
					if tc.late {
						<-ctx.Done()
						return store.GitRepository{}, ctx.Err()
					}
					if tc.missing {
						return store.GitRepository{}, store.ErrGitRepositoryNotFound
					}
					return store.GitRepository{RepositoryID: "repo", TenantID: "local", LocalPath: dir, DirectoryIdentity: meta.Identity, Enabled: true}, tc.dbErr
				})
				budget := 5 * time.Second
				if tc.late {
					budget = 10 * time.Millisecond
				}
				reader, err := gitrepo.NewReader(source, git, httpCommitApproval(tc.approved), budget)
				if err != nil {
					t.Fatal(err)
				}
				replies := []string{`{"summary":"合成查询"}`, `{"action":"call_tool","tool_name":"list_recent_commits","arguments":{"repository_id":"repo"}}`, `{"action":"answer"}`, `{"answer":"合成回答"}`}
				model, client := newFakeModel(t, replies...)
				var mu sync.Mutex
				var requests []string
				model.responder = func(raw []byte) (int, string) {
					mu.Lock()
					defer mu.Unlock()
					requests = append(requests, string(raw))
					if len(requests) > len(replies) {
						return 500, `{}`
					}
					return 200, replies[len(requests)-1]
				}
				runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, nil, reader, nil))
				if err != nil {
					t.Fatal(err)
				}
				st := newFakeConversationStore()
				logger, logs := capturedLogger()
				h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
					return auth.LoginResult{}, auth.ErrInvalidCredentials
				}), identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, runner, logger, handlerTestConfig(10*time.Second))
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", path, strings.NewReader(`{"question":"private-question","mode":"auto"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer synthetic-token")
				req.Header.Set("Idempotency-Key", "private-key")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				want := tc.status
				run := path != "/agent"
				if run && want == 200 {
					want = 201
				}
				if rec.Code != want {
					t.Fatalf("status=%d want=%d", rec.Code, want)
				}
				if reads != 2 {
					t.Fatal("工具没有重新检查身份")
				}
				denied := tc.role != "" || tc.disabled || tc.removed
				if (queries == 0) != denied {
					t.Fatal("身份拒绝仍查询仓库")
				}
				mu.Lock()
				captured := strings.Join(requests, "\n")
				mu.Unlock()
				if strings.Contains(captured, "private-commit-title") != (tc.status == 200) {
					t.Fatal("未批准内容到达模型或成功内容缺失")
				}
				if tc.status == 200 {
					if model.callCount() != 4 {
						t.Fatal("成功链未完成")
					}
					if run {
						p, ok := st.lastFinish()
						if !ok || len(p.ToolCalls) != 1 {
							t.Fatal("没有工具快照")
						}
						var out map[string]any
						if err := json.Unmarshal(p.ToolCalls[0].Output, &out); err != nil || out["repository_id"] != "repo" {
							t.Fatal("快照仓库 ID 丢失")
						}
					}
				} else {
					requireErrorCode(t, rec, tc.code)
					if model.callCount() != 2 || st.finishCount() != 0 {
						t.Fatal("失败工具仍继续回答")
					}
					if run {
						p, ok := st.lastFail()
						if !ok || p.Status != store.RunStatusFailed || p.ErrorCode != tc.code || p.ErrorStage != "tool" {
							t.Fatal("失败 Run 收尾错误")
						}
					}
					if strings.Contains(rec.Body.String(), "private-commit-title") {
						t.Fatal("错误响应泄露提交")
					}
				}
				for _, secret := range []string{dir, "private-commit-title", "private-question", "private-key", "synthetic-token", "private-db-detail"} {
					if strings.Contains(logs.String(), secret) {
						t.Fatal("日志泄露测试敏感值")
					}
				}
			})
		}
	}
}
