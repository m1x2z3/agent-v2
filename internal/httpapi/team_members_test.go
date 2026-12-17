package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

type fakeTeamMemberStore struct {
	page       store.TeamMemberPage
	member     store.TeamMember
	listErr    error
	addErr     error
	roleErr    error
	removeErr  error
	lastList   store.ListTeamMembersParams
	lastAdd    store.AddTeamMemberParams
	lastRole   store.SetTeamMemberRoleParams
	lastRemove store.RemoveTeamMemberParams
}

func (f *fakeTeamMemberStore) ListTeamMembers(_ context.Context, p store.ListTeamMembersParams) (store.TeamMemberPage, error) {
	f.lastList = p
	return f.page, f.listErr
}
func (f *fakeTeamMemberStore) AddTeamMember(_ context.Context, p store.AddTeamMemberParams) (store.TeamMember, error) {
	f.lastAdd = p
	return f.member, f.addErr
}
func (f *fakeTeamMemberStore) SetTeamMemberRole(_ context.Context, p store.SetTeamMemberRoleParams) (store.TeamMember, error) {
	f.lastRole = p
	return f.member, f.roleErr
}
func (f *fakeTeamMemberStore) RemoveTeamMember(_ context.Context, p store.RemoveTeamMemberParams) error {
	f.lastRemove = p
	return f.removeErr
}

func newTeamMembersTestHandler(t *testing.T, members teamMemberStore) http.Handler {
	t.Helper()
	identity := identityServiceFunc(func(_ context.Context, token string) (auth.CurrentIdentity, error) {
		switch token {
		case "admin":
			return auth.CurrentIdentity{UserID: "admin", Membership: store.Membership{TenantID: "t1", Role: store.RoleAdmin}}, nil
		case "viewer":
			return auth.CurrentIdentity{UserID: "viewer", Membership: store.Membership{TenantID: "t1", Role: store.RoleViewer}}, nil
		default:
			return auth.CurrentIdentity{}, auth.ErrUnauthenticated
		}
	})
	login := loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		return auth.LoginResult{}, auth.ErrInvalidCredentials
	})
	h, err := NewAuthenticationHandler(login, identity, newFakeConversationStore(), members, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)), handlerTestConfig(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func teamRequest(t *testing.T, h http.Handler, method, path, token, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeTeamError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var payload errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode error: %v %s", err, rec.Body.String())
	}
	return payload.Error.Code
}

func assertTeamMemberWhitelist(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var response struct {
		Member map[string]json.RawMessage `json:"member"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Member) != 4 {
		t.Fatalf("member fields = %v", response.Member)
	}
	for _, field := range []string{"user_id", "username", "role", "disabled"} {
		if _, ok := response.Member[field]; !ok {
			t.Fatalf("member lacks %s", field)
		}
	}
}

func TestHTTPTeamMembersSuccess(t *testing.T) {
	fake := &fakeTeamMemberStore{
		page: store.TeamMemberPage{
			Members:         []store.TeamMember{{UserID: "admin", Username: "admin", Role: store.RoleAdmin}},
			NextAfterUserID: "admin",
		},
		member: store.TeamMember{UserID: "target", Username: "target", Role: store.RoleDeveloper},
	}
	h := newTeamMembersTestHandler(t, fake)

	rec := teamRequest(t, h, http.MethodGet, "/team/members?limit=10&after_user_id=before", "admin", "", "")
	var list teamMembersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || len(list.Members) != 1 || list.Members[0].UserID != "admin" ||
		list.Members[0].Role != "admin" || list.NextAfterUserID != "admin" || list.RequestID == "" {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if fake.lastList.OperatorUserID != "admin" || fake.lastList.TenantID != "t1" || fake.lastList.Limit != 10 || fake.lastList.AfterUserID != "before" {
		t.Fatalf("list params: %+v", fake.lastList)
	}
	rec = teamRequest(t, h, http.MethodGet, "/team/members", "admin", "", "")
	if rec.Code != http.StatusOK || fake.lastList.Limit != defaultTeamMemberPageLimit {
		t.Fatalf("default list: %d %+v", rec.Code, fake.lastList)
	}

	rec = teamRequest(t, h, http.MethodPost, "/team/members", "admin", "application/json", `{"user_id":"target","role":"developer"}`)
	if rec.Code != http.StatusCreated || fake.lastAdd.TargetUserID != "target" || fake.lastAdd.Role != store.RoleDeveloper ||
		fake.lastAdd.OperatorUserID != "admin" || fake.lastAdd.TenantID != "t1" {
		t.Fatalf("add: %d %+v %s", rec.Code, fake.lastAdd, rec.Body.String())
	}
	assertTeamMemberWhitelist(t, rec)

	fake.member.Role = store.RoleMaintainer
	rec = teamRequest(t, h, http.MethodPost, "/team/members/set-role", "admin", "application/json", `{"user_id":"target","role":"maintainer"}`)
	if rec.Code != http.StatusOK || fake.lastRole.TargetUserID != "target" || fake.lastRole.Role != store.RoleMaintainer ||
		fake.lastRole.OperatorUserID != "admin" || fake.lastRole.TenantID != "t1" {
		t.Fatalf("set role: %d %+v %s", rec.Code, fake.lastRole, rec.Body.String())
	}
	assertTeamMemberWhitelist(t, rec)

	rec = teamRequest(t, h, http.MethodPost, "/team/members/remove", "admin", "application/json", `{"user_id":"target"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"removed"`) ||
		fake.lastRemove.TargetUserID != "target" || fake.lastRemove.OperatorUserID != "admin" || fake.lastRemove.TenantID != "t1" {
		t.Fatalf("remove: %d %+v %s", rec.Code, fake.lastRemove, rec.Body.String())
	}
}

func TestHTTPTeamMembersStrictInput(t *testing.T) {
	fake := &fakeTeamMemberStore{}
	h := newTeamMembersTestHandler(t, fake)
	tooLarge := `{"user_id":"` + strings.Repeat("x", maxRequestBodyBytes) + `","role":"viewer"}`
	for _, tc := range []struct {
		name, body, contentType string
		status                  int
	}{
		{name: "unknown field", body: `{"user_id":"x","role":"viewer","extra":1}`, contentType: "application/json", status: 400},
		{name: "case variant", body: `{"User_ID":"x","role":"viewer"}`, contentType: "application/json", status: 400},
		{name: "bad role", body: `{"user_id":"x","role":"owner"}`, contentType: "application/json", status: 400},
		{name: "empty id", body: `{"user_id":"  ","role":"viewer"}`, contentType: "application/json", status: 400},
		{name: "missing id", body: `{"role":"viewer"}`, contentType: "application/json", status: 400},
		{name: "missing role", body: `{"user_id":"x"}`, contentType: "application/json", status: 400},
		{name: "null id", body: `{"user_id":null,"role":"viewer"}`, contentType: "application/json", status: 400},
		{name: "null role", body: `{"user_id":"x","role":null}`, contentType: "application/json", status: 400},
		{name: "wrong id type", body: `{"user_id":1,"role":"viewer"}`, contentType: "application/json", status: 400},
		{name: "wrong role type", body: `{"user_id":"x","role":true}`, contentType: "application/json", status: 400},
		{name: "missing media type", body: `{"user_id":"x","role":"viewer"}`, status: 415},
		{name: "duplicate", body: `{"user_id":"x","user_id":"y","role":"viewer"}`, contentType: "application/json", status: 400},
		{name: "trailing value", body: `{"user_id":"x","role":"viewer"} {}`, contentType: "application/json", status: 400},
		{name: "array", body: `[]`, contentType: "application/json", status: 400},
		{name: "empty", body: ``, contentType: "application/json", status: 400},
		{name: "invalid utf8", body: string([]byte{'{', '"', 0xff, '"', ':', '1', '}'}), contentType: "application/json", status: 400},
		{name: "too large", body: tooLarge, contentType: "application/json", status: 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := teamRequest(t, h, http.MethodPost, "/team/members", "admin", tc.contentType, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}

	for _, tc := range []struct{ path, body string }{
		{path: "/team/members?tenant_id=other", body: `{"user_id":"x","role":"viewer"}`},
		{path: "/team/members/set-role?role=viewer", body: `{"user_id":"x","role":"viewer"}`},
		{path: "/team/members/remove?unexpected=1&unexpected=2", body: `{"user_id":"x"}`},
	} {
		rec := teamRequest(t, h, http.MethodPost, tc.path, "admin", "application/json", tc.body)
		if rec.Code != http.StatusBadRequest || decodeTeamError(t, rec) != codeInvalidRequest {
			t.Fatalf("write query %s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	if fake.lastAdd.TargetUserID != "" || fake.lastRole.TargetUserID != "" || fake.lastRemove.TargetUserID != "" {
		t.Fatal("invalid requests reached the member store")
	}

	rec := teamRequest(t, h, http.MethodGet, "/team/members", "admin", "application/json", "body")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET body: %d", rec.Code)
	}
	rec = teamRequest(t, h, http.MethodGet, "/team/members/set-role", "admin", "", "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("method: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestParseTeamMembersQuery(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		limit int
		after string
	}{
		{raw: "", limit: 20},
		{raw: "limit=1", limit: 1},
		{raw: "limit=100", limit: 100},
		{raw: "after_user_id=a%2Fb", limit: 20, after: "a/b"},
	} {
		limit, after, err := parseTeamMembersQuery(tc.raw)
		if err != nil || limit != tc.limit || after != tc.after {
			t.Fatalf("parse %q = %d %q %v", tc.raw, limit, after, err)
		}
	}
	for _, raw := range []string{
		"unknown=1", "Limit=1", "limit=1&limit=2", "after_user_id=a&after_user_id=b",
		"limit=", "after_user_id=", "limit=0", "limit=101", "limit=-1", "limit=1.0", "limit=+1",
		"after_user_id=%00", "after_user_id=%FF", "after_user_id=%", "after_user_id=" + strings.Repeat("x", 4097),
	} {
		if _, _, err := parseTeamMembersQuery(raw); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("parse %q: %v", raw, err)
		}
	}
}

func TestHTTPTeamMemberErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{name: "operator disabled", err: store.ErrTeamMemberOperatorUnauthenticated, status: 401, code: codeUnauthenticated},
		{name: "membership removed", err: store.ErrTeamMemberTenantAccessDenied, status: 403, code: codeTenantAccessDenied},
		{name: "role denied", err: store.ErrTeamMemberPermissionDenied, status: 403, code: codePermissionDenied},
		{name: "user unavailable", err: store.ErrTeamMemberUserUnavailable, status: 404, code: codeUserNotAvailable},
		{name: "membership missing", err: store.ErrTeamMemberMembershipNotFound, status: 404, code: codeMembershipNotFound},
		{name: "self change", err: store.ErrTeamMemberSelfChangeForbidden, status: 403, code: codeSelfMembershipForbidden},
		{name: "invalid input", err: store.ErrInvalidInput, status: 400, code: codeInvalidRequest},
		{name: "stored data", err: store.ErrInvalidTeamMemberData, status: 500, code: codeInternalError},
		{name: "deadline", err: context.DeadlineExceeded, status: 504, code: codeRequestTimeout},
		{name: "private database error", err: errors.New("db-private"), status: 500, code: codeInternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTeamMemberStore{listErr: tc.err}
			h := newTeamMembersTestHandler(t, fake)
			rec := teamRequest(t, h, http.MethodGet, "/team/members", "admin", "", "")
			if rec.Code != tc.status || decodeTeamError(t, rec) != tc.code || strings.Contains(rec.Body.String(), "db-private") {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if tc.status == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("401 lacks Bearer challenge")
			}
		})
	}

	fake := &fakeTeamMemberStore{addErr: store.ErrTeamMemberMembershipExists}
	h := newTeamMembersTestHandler(t, fake)
	rec := teamRequest(t, h, http.MethodPost, "/team/members", "admin", "application/json", `{"user_id":"x","role":"viewer"}`)
	if rec.Code != http.StatusConflict || decodeTeamError(t, rec) != codeMembershipExists {
		t.Fatalf("duplicate: %d %s", rec.Code, rec.Body.String())
	}
	fake.addErr = errors.Join(store.ErrTeamMemberCommitUnknown, context.DeadlineExceeded)
	rec = teamRequest(t, h, http.MethodPost, "/team/members", "admin", "application/json", `{"user_id":"x","role":"viewer"}`)
	if rec.Code != http.StatusInternalServerError || decodeTeamError(t, rec) != codeMembershipCommitUnknown {
		t.Fatalf("commit unknown priority: %d %s", rec.Code, rec.Body.String())
	}
	if failure := teamMemberFailure(context.Canceled, context.Canceled); failure.status != 0 || failure.code != codeRequestCanceled {
		t.Fatalf("cancellation = %+v", failure)
	}
	if failure := teamMemberFailure(errors.Join(store.ErrTeamMemberCommitUnknown, context.DeadlineExceeded), context.DeadlineExceeded); failure.code != codeMembershipCommitUnknown {
		t.Fatalf("request deadline hid commit unknown: %+v", failure)
	}
}

func TestHTTPTeamMembersAuthorization(t *testing.T) {
	fake := &fakeTeamMemberStore{}
	h := newTeamMembersTestHandler(t, fake)
	for _, methodPath := range [][2]string{{http.MethodGet, "/team/members"}, {http.MethodPost, "/team/members"}, {http.MethodPost, "/team/members/set-role"}, {http.MethodPost, "/team/members/remove"}} {
		body := ""
		contentType := ""
		if methodPath[0] == http.MethodPost {
			body = `{"user_id":"x","role":"viewer"}`
			contentType = "application/json"
		}
		rec := teamRequest(t, h, methodPath[0], methodPath[1], "viewer", contentType, body)
		if rec.Code != http.StatusForbidden || decodeTeamError(t, rec) != codePermissionDenied {
			t.Fatalf("viewer %s %s: %d", methodPath[0], methodPath[1], rec.Code)
		}
	}
	rec := teamRequest(t, h, http.MethodGet, "/team/members", "", "", "")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}
}

func TestAuthenticationHandlerRequiresTeamMemberStore(t *testing.T) {
	login := loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		t.Fatal("构造处理器不应调用登录服务")
		return auth.LoginResult{}, nil
	})
	identity := identityServiceFunc(func(context.Context, string) (auth.CurrentIdentity, error) {
		t.Fatal("构造处理器不应调用身份服务")
		return auth.CurrentIdentity{}, nil
	})
	// 其余依赖和配置保持有效，确保失败只由缺少成员 Store 引起。
	h, err := NewAuthenticationHandler(login, identity, newFakeConversationStore(), nil, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, nil,
		handlerTestConfig(time.Second))
	if h != nil || err == nil || err.Error() != "httpapi: team member store must not be nil" {
		t.Fatalf("缺少成员 Store：handler=%T err=%v", h, err)
	}
	// Agent 仍是可选依赖；补齐成员 Store 后，无模型也能正常装配。
	h, err = NewAuthenticationHandler(login, identity, newFakeConversationStore(), &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, nil,
		handlerTestConfig(time.Second))
	if h == nil || err != nil {
		t.Fatalf("依赖齐全但未配置模型：handler=%T err=%v", h, err)
	}
}
