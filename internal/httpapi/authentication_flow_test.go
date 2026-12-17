package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

// Fake 仅替代身份存储；密码、JWT、服务与 HTTP 路由都使用生产实现。
type authenticationFixture struct {
	mu                                    sync.Mutex
	user                                  store.UserCredentials
	members                               []store.Membership
	userCalls, memberCalls, identityCalls int
	lastUser, lastTenant                  string
}

func (f *authenticationFixture) GetUserByUsername(_ context.Context, name string) (store.UserCredentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userCalls++
	if name != "synthetic-user" {
		return store.UserCredentials{}, store.ErrUserNotFound
	}
	return f.user, nil
}
func (f *authenticationFixture) ListUserMemberships(context.Context, string) ([]store.Membership, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memberCalls++
	return append([]store.Membership(nil), f.members...), nil
}
func (f *authenticationFixture) GetUserIdentity(_ context.Context, user, tenant string) (store.UserIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identityCalls++
	f.lastUser, f.lastTenant = user, tenant
	result := store.UserIdentity{UserID: f.user.ID, Username: "synthetic-user", Disabled: f.user.Disabled}
	for _, member := range f.members {
		if member.TenantID == tenant {
			copy := member
			result.Membership = &copy
		}
	}
	return result, nil
}
func (f *authenticationFixture) mutate(disabled bool, members ...store.Membership) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.user.Disabled = disabled
	f.members = append([]store.Membership(nil), members...)
}
func (f *authenticationFixture) reads() int { f.mu.Lock(); defer f.mu.Unlock(); return f.identityCalls }

func TestAuthenticationDebugFlow(t *testing.T) {
	const password = "synthetic-password-123"
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := auth.NewTokenManager(auth.JWTConfig{Secret: secret, Issuer: "test", Audience: "test"})
	if err != nil {
		t.Fatal(err)
	}
	a := store.Membership{TenantID: "team-a", TenantName: "private-team-a", Role: store.RoleAdmin}
	b := store.Membership{TenantID: "team-b", TenantName: "private-team-b", Role: store.RoleViewer}
	fixture := &authenticationFixture{user: store.UserCredentials{ID: "user-a", PasswordHash: hash}}
	fixture.mutate(false, a, b)
	login, err := auth.NewLoginService(fixture, manager, auth.NewLoginGuard())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewIdentityService(fixture, manager)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	handler, err := NewAuthenticationHandler(login, identity, newFakeConversationStore(), &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, slog.New(slog.NewJSONHandler(&logs, nil)), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, token string, status int) map[string]any {
		t.Helper()
		logs.Reset()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("X-Tenant-ID", "team-b")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("期望状态 %d，实际 %d", status, rec.Code)
		}
		var result map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal("响应不是 JSON")
		}
		if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Request-ID") == "" || result["request_id"] != rec.Header().Get("X-Request-ID") {
			t.Fatal("响应关联或缓存策略错误")
		}
		if strings.Count(strings.TrimSpace(logs.String()), "\n") != 0 || logs.Len() == 0 {
			t.Fatal("应恰好一条结束日志")
		}
		for _, value := range []string{password, hash, secret, "synthetic-user", "private-team-a", "private-team-b", token} {
			if value != "" && strings.Contains(logs.String(), value) {
				t.Fatal("日志泄露身份或凭据")
			}
		}
		if status == 401 && strings.HasPrefix(path, "/auth/me") && rec.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatal("缺少认证 challenge")
		}
		if status != 200 && result["access_token"] != nil {
			t.Fatal("失败响应包含凭证")
		}
		return result
	}
	loginBody := func(password, tenant string) string {
		data, err := json.Marshal(map[string]string{"username": "synthetic-user", "password": password, "tenant_id": tenant})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	request("POST", "/auth/login", loginBody("wrong-password-123", ""), "", 401)
	if fixture.memberCalls != 0 {
		t.Fatal("错误密码读取了团队")
	}
	options := request("POST", "/auth/login", loginBody(password, ""), "", 409)
	if teams, ok := options["tenants"].([]any); !ok || len(teams) != 2 {
		t.Fatal("本人团队选项错误")
	}
	foreign := request("POST", "/auth/login", loginBody(password, "team-c"), "", 403)
	if foreign["tenants"] != nil {
		t.Fatal("拒绝响应泄露团队选项")
	}
	logged := request("POST", "/auth/login", loginBody(password, "team-a"), "", 200)
	tokenA, ok := logged["access_token"].(string)
	if !ok || tokenA == "" {
		t.Fatal("未签发凭证")
	}
	if logged["expires_in"] != float64(3600) || logged["token_type"] != "Bearer" || logged["role"] != "admin" {
		t.Fatal("登录契约错误")
	}
	signed, err := manager.Verify(tokenA)
	if err != nil || signed.UserID != "user-a" || signed.TenantID != "team-a" {
		t.Fatal("签发身份错误")
	}
	checkIdentity := func(token, tenant, role string) {
		t.Helper()
		result := request("GET", "/auth/me?tenant_id=team-b&user_id=forged", "", token, 200)
		team, ok := result["tenant"].(map[string]any)
		if !ok || team["id"] != tenant || result["role"] != role || fixture.lastUser != "user-a" || fixture.lastTenant != tenant {
			t.Fatal("身份未绑定签名及当前成员状态")
		}
	}
	checkIdentity(tokenA, "team-a", "admin")
	fixture.mutate(false, b)
	request("GET", "/auth/me", "", tokenA, 403)
	a.Role = store.RoleDeveloper
	fixture.mutate(false, a, b)
	checkIdentity(tokenA, "team-a", "developer")
	fixture.mutate(true, b)
	request("GET", "/auth/me", "", tokenA, 401)
	fixture.mutate(false, a, b)
	checkIdentity(tokenA, "team-a", "developer")
	second := request("POST", "/auth/login", loginBody(password, "team-b"), "", 200)
	tokenB, ok := second["access_token"].(string)
	if !ok {
		t.Fatal("第二团队未签发")
	}
	checkIdentity(tokenB, "team-b", "viewer")
	checkIdentity(tokenA, "team-a", "developer")
	// 修改有效载荷并保留原签名，证明是密码学校验拒绝，不是字段无效导致拒绝。
	parts := strings.Split(tokenA, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	claims["tenant_id"] = "team-b"
	payload, err = json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	parts[1] = base64.RawURLEncoding.EncodeToString(payload)
	before := fixture.reads()
	request("GET", "/auth/me", "", strings.Join(parts, "."), 401)
	request("GET", "/auth/me?access_token="+tokenA, "", "", 401)
	for _, duplicate := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: "access_token", Value: tokenA})
		if duplicate {
			req.Header["Authorization"] = []string{"Bearer " + tokenA, "Bearer " + tokenB}
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatal("Cookie 或重复凭证被接受")
		}
	}
	if fixture.reads() != before {
		t.Fatal("不可信凭证触发查库")
	}
	// 业务路径现在会认证；无模型配置时认证通过后返回 MODEL_NOT_CONFIGURED。
	request("POST", "/agent", `{"question":"private-question"}`, tokenA, 503)
}

type loginServiceFunc func(context.Context, auth.LoginInput) (auth.LoginResult, error)

func (f loginServiceFunc) Login(ctx context.Context, in auth.LoginInput) (auth.LoginResult, error) {
	return f(ctx, in)
}

type identityServiceFunc func(context.Context, string) (auth.CurrentIdentity, error)

func (f identityServiceFunc) Authenticate(ctx context.Context, token string) (auth.CurrentIdentity, error) {
	return f(ctx, token)
}

func TestAuthenticationHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"credentials", auth.ErrInvalidCredentials, 401, "INVALID_CREDENTIALS"},
		{"unauthenticated", auth.ErrUnauthenticated, 401, "UNAUTHENTICATED"},
		{"denied", auth.ErrTenantAccessDenied, 403, "TENANT_ACCESS_DENIED"},
		{"input", auth.ErrInvalidPassword, 400, "INVALID_REQUEST"},
		{"limit", &auth.LoginLimitError{RetryAfter: 7}, 429, "LOGIN_RATE_LIMITED"},
		{"internal", errors.New("private-cause"), 500, "INTERNAL_ERROR"},
		{"deadline", context.DeadlineExceeded, 504, "REQUEST_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			handler, err := NewAuthenticationHandler(
				loginServiceFunc(func(ctx context.Context, _ auth.LoginInput) (auth.LoginResult, error) {
					if _, ok := ctx.Deadline(); !ok {
						t.Error("缺少请求预算")
					}
					return auth.LoginResult{AccessToken: "private-token"}, tc.err
				}),
				identityServiceFunc(func(context.Context, string) (auth.CurrentIdentity, error) { return auth.CurrentIdentity{}, tc.err }),
				newFakeConversationStore(), &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, slog.New(slog.NewJSONHandler(&logs, nil)), handlerTestConfig(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/auth/login", "/auth/me"} {
				method, body := "GET", ""
				if path == "/auth/login" {
					method, body = "POST", `{"username":"tester","password":"synthetic-password-123"}`
				}
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer synthetic")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
					t.Fatalf("错误映射不符: %d", rec.Code)
				}
				if tc.status == 429 && rec.Header().Get("Retry-After") != "7" {
					t.Fatal("重试时间错误")
				}
				if strings.Contains(rec.Body.String(), "private-") || strings.Contains(logs.String(), "private-") {
					t.Fatal("错误泄密")
				}
			}
		})
	}
}

func TestAuthenticationTransportValidation(t *testing.T) {
	calls := 0
	login := loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		calls++
		return auth.LoginResult{}, nil
	})
	identity := identityServiceFunc(func(context.Context, string) (auth.CurrentIdentity, error) {
		calls++
		return auth.CurrentIdentity{}, nil
	})
	handler, err := NewAuthenticationHandler(login, identity, newFakeConversationStore(), &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{}`, `null`, `[]`, `{"username":null,"password":"synthetic-password-123"}`,
		`{"username":"tester","password":123}`, `{"username":"tester","password":"synthetic-password-123","tenant_id":null}`,
		`{"username":"tester","password":"synthetic-password-123","extra":1}`,
		`{"username":"tester","username":"other","password":"synthetic-password-123"}`,
		`{"username":"tester","password":"synthetic-password-123"} {}`,
	} {
		req := httptest.NewRequest("POST", "/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("非法 JSON 状态 %d", rec.Code)
		}
	}
	for _, path := range []string{"/auth/login", "/auth/me"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("PUT", path, nil))
		want := "GET"
		if path == "/auth/login" {
			want = "POST"
		}
		if rec.Code != 405 || rec.Header().Get("Allow") != want {
			t.Fatal("方法边界错误")
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/me", strings.NewReader("body")))
	if rec.Code != 400 || calls != 0 {
		t.Fatal("拒绝前调用业务服务")
	}
	for _, header := range []http.Header{
		{}, {"Authorization": {}}, {"Authorization": {"Bearer x", "Bearer y"}},
		{"Authorization": {"Bearer x"}, "authorization": {"Bearer y"}},
		{"Authorization": {"Bearer  x"}}, {"Authorization": {"Bearer x,y"}}, {"Authorization": {"Basic x"}},
		{"Authorization": {"Bearer x="}}, {"Authorization": {"Bearer " + strings.Repeat("a", auth.MaxTokenBytes+1)}},
	} {
		if _, err := bearerToken(header); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatal("非法 Authorization 被接受")
		}
	}
	if token, err := bearerToken(http.Header{"authorization": {"bEaReR a.b-c_d"}}); err != nil || token != "a.b-c_d" {
		t.Fatal("合法 Authorization 被拒绝")
	}
	if _, err := NewAuthenticationHandler(nil, identity, newFakeConversationStore(), &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, nil, handlerTestConfig(time.Minute)); err == nil {
		t.Fatal("缺登录依赖被接受")
	}
	if _, err := NewAuthenticationHandler(login, nil, newFakeConversationStore(), &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, nil, handlerTestConfig(time.Minute)); err == nil {
		t.Fatal("缺身份依赖被接受")
	}
}
