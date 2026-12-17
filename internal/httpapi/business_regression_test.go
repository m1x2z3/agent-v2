package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

func TestBusinessRequestBudget(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			var deadline time.Time
			identity := identityServiceFunc(func(ctx context.Context, _ string) (auth.CurrentIdentity, error) {
				var ok bool
				deadline, ok = ctx.Deadline()
				if !ok {
					t.Fatal("认证未继承整请求预算")
				}
				return httpTestIdentity(), nil
			})
			st := newFakeConversationStore()
			h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
				return auth.LoginResult{}, auth.ErrInvalidCredentials
			}), identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, discardLogger(), handlerTestConfig(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			path, body := "/conversations/probe", ""
			if method == http.MethodPost {
				path, body = "/conversations", "{}"
			}
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			// 更短父预算也必须保留，不能被配置超时延长。
			ctx, cancel := context.WithTimeout(req.Context(), 500*time.Millisecond)
			defer cancel()
			parentDeadline, _ := ctx.Deadline()
			req = req.WithContext(ctx)
			req.Header.Set("Authorization", "Bearer synthetic")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 200 && rec.Code != 201 {
				t.Fatalf("业务失败: %d", rec.Code)
			}
			if !deadline.Equal(parentDeadline) {
				t.Fatal("认证预算超出父预算")
			}
			if method == http.MethodPost {
				got, ok := st.createCtx.Deadline()
				if !ok || !got.Equal(deadline) {
					t.Fatal("POST 在认证后重新计算预算")
				}
			}
			for _, q := range st.queries() {
				got, ok := q.ctx.Deadline()
				if !ok || !got.Equal(deadline) || q.user != "user-1" || q.tenant != "local" {
					t.Fatal("业务查询未复用认证 deadline")
				}
			}
		})
	}
}

func TestBusinessAuthenticationExhaustsRequestBudget(t *testing.T) {
	st := newFakeConversationStore()
	identity := identityServiceFunc(func(ctx context.Context, _ string) (auth.CurrentIdentity, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("认证没有 deadline")
		}
		<-ctx.Done()
		// 即使依赖在截止后返回成功，业务也不能继续读取或调用模型。
		return httpTestIdentity(), nil
	})
	cfg := handlerTestConfig(time.Second)
	cfg.PersistenceTimeout = 10 * time.Millisecond
	h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		return auth.LoginResult{}, auth.ErrInvalidCredentials
	}), identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, discardLogger(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/conversations/id", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 504 || len(st.queries()) != 0 {
		t.Fatal("认证耗尽预算后仍进入业务")
	}
	requireErrorCode(t, rec, codeRequestTimeout)
}

type businessIdentityStoreFunc func(context.Context, string, string) (store.UserIdentity, error)

func (f businessIdentityStoreFunc) GetUserIdentity(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
	return f(ctx, user, tenant)
}

type businessVerifier struct{}

func (businessVerifier) Verify(string) (auth.TokenIdentity, error) {
	return auth.TokenIdentity{UserID: "user-1", TenantID: "local"}, nil
}

func TestBusinessToolRecheckFailureFinalizesRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		status  int
		code    string
	}{
		{"database", errors.New("private database diagnostic"), 500, codeInternalError},
		{"missing user", store.ErrUserNotFound, 401, codeUnauthenticated},
		{"removed member", nil, 403, codeTenantAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 正式入口首次认证成功；到工具执行前的第二次查库才发生权限变化/故障。
			reads := 0
			identities := businessIdentityStoreFunc(func(context.Context, string, string) (store.UserIdentity, error) {
				reads++
				if reads == 1 {
					id := httpTestIdentity()
					return store.UserIdentity{UserID: id.UserID, Membership: &id.Membership}, nil
				}
				return store.UserIdentity{UserID: "user-1"}, tc.failure
			})
			identity, err := auth.NewIdentityService(identities, businessVerifier{})
			if err != nil {
				t.Fatal(err)
			}
			model, client := newFakeModel(t,
				`{"summary":"摘要"}`, `{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
			)
			runner, err := agent.New(t.Context(), client, tool.NewExecutor(nil, identity, nil, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			st := newFakeConversationStore()
			h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
				return auth.LoginResult{}, auth.ErrInvalidCredentials
			}), identity, st, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, runner, discardLogger(), handlerTestConfig(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/conversations/conv/runs", strings.NewReader(`{"question":"现在几点"}`))
			req.Header.Set("Authorization", "Bearer synthetic")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "recheck-failure")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("状态=%d，期望=%d", rec.Code, tc.status)
			}
			requireErrorCode(t, rec, tc.code)
			if reads != 2 || model.callCount() != 2 || len(st.failCalls) != 1 || len(st.finishCalls) != 0 {
				t.Fatal("未在工具前拒绝并完成失败收尾")
			}
			if st.failCalls[0].ErrorCode != tc.code || st.failCalls[0].Status != store.RunStatusFailed {
				t.Fatal("持久化失败分类错误")
			}
		})
	}
	status, code, _ := classifyAgentError(t.Context(), document.ErrModelAccessNotApproved)
	if status != 403 || code != "MODEL_ACCESS_NOT_APPROVED" {
		t.Fatal("模型许可拒绝未单独分类")
	}
}
