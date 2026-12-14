package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

func TestBearerAuthMiddleware(t *testing.T) {
	manager := testMCPManager(t)
	token, err := manager.Sign("user", "team", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	apiManager, err := auth.NewTokenManager(auth.JWTConfig{
		Secret: "k" + strings.Repeat("k", 43), Issuer: "api", Audience: "api-audience",
	})
	if err != nil {
		// 上面的 secret 不是标准 Base64 32 字节时改用合法值。
		apiSecret := "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
		apiManager, err = auth.NewTokenManager(auth.JWTConfig{Secret: apiSecret, Issuer: "api", Audience: "api-audience"})
		if err != nil {
			t.Fatal(err)
		}
	}
	apiToken, err := apiManager.Sign("user", "team")
	if err != nil {
		t.Fatal(err)
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := auth.IdentityFromContext(r.Context())
		if !ok {
			http.Error(w, "missing identity", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(identity.UserID + "/" + identity.Membership.TenantID))
	})
	for _, tc := range []struct {
		name       string
		store      fakeIdentityStore
		headers    []string
		wantStatus int
		wantCode   string
	}{
		{name: "valid", store: fakeIdentityStore{}, headers: []string{"Bearer " + token}, wantStatus: 200},
		{name: "missing", store: fakeIdentityStore{}, wantStatus: 401, wantCode: codeUnauthenticated},
		{name: "api", store: fakeIdentityStore{}, headers: []string{"Bearer " + apiToken}, wantStatus: 401, wantCode: codeUnauthenticated},
		{name: "duplicate", store: fakeIdentityStore{}, headers: []string{"Bearer " + token, "Bearer " + token}, wantStatus: 401, wantCode: codeUnauthenticated},
		{name: "scheme", store: fakeIdentityStore{}, headers: []string{"bearer " + token}, wantStatus: 200},
		{name: "disabled", store: fakeIdentityStore{disabled: true}, headers: []string{"Bearer " + token}, wantStatus: 401, wantCode: codeUnauthenticated},
		{name: "no-member", store: fakeIdentityStore{noMember: true}, headers: []string{"Bearer " + token}, wantStatus: 403, wantCode: codeTenantDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := testIdentity(t, tc.store)
			authn, err := NewBearerAuth(identity)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			for _, h := range tc.headers {
				req.Header.Add("Authorization", h)
			}
			rec := httptest.NewRecorder()
			authn.Middleware(next).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantStatus == 401 && rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("401 lacks WWW-Authenticate")
			}
			if tc.wantCode != "" {
				var payload struct {
					Error struct{ Code string } `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.Error.Code != tc.wantCode {
					t.Fatalf("error body = %s", rec.Body.String())
				}
			}
		})
	}
}

func TestBearerAuthRejectsNilAndMapsInternalErrors(t *testing.T) {
	if _, err := NewBearerAuth(nil); err == nil {
		t.Fatal("nil identity accepted")
	}
	authn, err := NewBearerAuth(testIdentity(t, fakeIdentityStore{}))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec := httptest.NewRecorder()
	// 无效 token 的失败不能泄露解析细节。
	req.Header.Set("Authorization", "Bearer not-a-jwt")
	authn.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("next called") })).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "jwt") {
		t.Fatalf("invalid token response = %d %s", rec.Code, rec.Body.String())
	}
	// 依赖返回未知错误按 500，不伪装成认证失败。
	broken, err := auth.NewIdentityService(brokenIdentityStore{}, testMCPManager(t))
	if err != nil {
		t.Fatal(err)
	}
	authn, _ = NewBearerAuth(broken)
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+mustSign(t, testMCPManager(t)))
	rec = httptest.NewRecorder()
	authn.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("next called") })).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("internal error status = %d", rec.Code)
	}
}

type brokenIdentityStore struct{}

func (brokenIdentityStore) GetUserIdentity(context.Context, string, string) (store.UserIdentity, error) {
	return store.UserIdentity{}, errors.New("synthetic database failure")
}

func mustSign(t *testing.T, manager *auth.MCPTokenManager) string {
	t.Helper()
	token, err := manager.Sign("user", "team", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return token
}
