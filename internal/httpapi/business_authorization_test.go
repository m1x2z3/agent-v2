package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

func TestBusinessAuthorizationPipeline(t *testing.T) {
	identity := identityServiceFunc(func(_ context.Context, token string) (auth.CurrentIdentity, error) {
		role := store.RoleViewer
		if token == "developer-token" {
			role = store.RoleDeveloper
		}
		if token != "viewer-token" && token != "developer-token" {
			return auth.CurrentIdentity{}, auth.ErrUnauthenticated
		}
		return auth.CurrentIdentity{
			UserID: "user-1", Username: "tester",
			Membership: store.Membership{TenantID: "local", TenantName: "team", Role: role},
		}, nil
	})
	fake := newFakeConversationStore()
	fake.conversationResult = store.Conversation{ID: "conv_1", Title: "title"}
	logger, logs := capturedLogger()
	h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		return auth.LoginResult{}, auth.ErrInvalidCredentials
	}), identity, fake, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name, method, path, token, body string
		status                          int
		code                            string
	}{
		{"missing token", http.MethodGet, "/conversations/conv_1", "", "", 401, codeUnauthenticated},
		{"invalid token", http.MethodGet, "/conversations/conv_1", "bad-token", "", 401, codeUnauthenticated},
		{"viewer read", http.MethodGet, "/conversations/conv_1", "viewer-token", "", 200, ""},
		{"viewer reconcile", http.MethodPost, reconcileTestPath, "viewer-token", "{}", 403, codePermissionDenied},
		{"viewer create", http.MethodPost, "/conversations", "viewer-token", "{}", 403, codePermissionDenied},
		{"developer create", http.MethodPost, "/conversations", "developer-token", "{}", 201, ""},
		{"developer agent without model", http.MethodPost, "/agent", "developer-token", `{"question":"hi"}`, 503, codeModelNotConfigured},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(tc.method, tc.path, tc.token, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.code != "" {
				requireErrorCode(t, rec, tc.code)
			}
			if rec.Header().Get(requestIDHeader) == "" {
				t.Fatal("missing request ID")
			}
		})
	}
	if strings.Contains(logs.String(), "viewer-token") || strings.Contains(logs.String(), "developer-token") {
		t.Fatal("log leaked bearer token")
	}
	var lines int
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line != "" {
			lines++
		}
	}
	if lines != len(cases) {
		t.Fatalf("log lines = %d, want one per request (%d)", lines, len(cases))
	}
}
