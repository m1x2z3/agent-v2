package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// 夹具只对精确身份键、团队键和批准三元组返回数据，不能用固定身份掩盖 Context 丢失。
type authorizationFixture struct {
	mu              sync.Mutex
	role            store.MembershipRole
	noMember        bool
	disabled        bool
	revokeOnRecheck bool
	identityCalls   int
	issueCalls      int
	approvalCalls   int
	approved        bool
	lookupErr       error
	identityErr     error
}

func (f *authorizationFixture) GetUserIdentity(_ context.Context, userID, tenantID string) (store.UserIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identityCalls++
	if f.identityErr != nil {
		return store.UserIdentity{}, f.identityErr
	}
	if userID != "user" {
		return store.UserIdentity{}, store.ErrUserNotFound
	}
	current := store.UserIdentity{UserID: userID, Username: "synthetic-user", Disabled: f.disabled}
	if (tenantID == "team" || tenantID == "other-team") && !f.noMember {
		role := f.role
		if f.revokeOnRecheck && f.identityCalls >= 2 {
			role = store.RoleViewer
		}
		current.Membership = &store.Membership{TenantID: tenantID, Role: role}
	}
	return current, nil
}

func (f *authorizationFixture) GetIssue(_ context.Context, tenantID, issueID string) (store.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueCalls++
	if f.lookupErr != nil {
		return store.Issue{}, f.lookupErr
	}
	if tenantID != "team" || issueID != "ISSUE-001" {
		return store.Issue{}, store.ErrIssueNotFound
	}
	return *validTestIssue(), nil
}

func (f *authorizationFixture) IsApproved(tenantID, issueID, hash string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approvalCalls++
	expected, err := store.IssueContentHash(*validTestIssue())
	return err == nil && f.approved && tenantID == "team" && issueID == "ISSUE-001" && hash == expected
}

func TestMCPIdentityRecheckAndTenantIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, tenant, code string
		role               store.MembershipRole
		noMember, disabled bool
		unapproved, revoke bool
		lookupErr          error
		identityErr        error
		status, queries    int
		found              bool
	}{
		{name: "developer", tenant: "team", role: store.RoleDeveloper, status: 200, queries: 1, found: true},
		{name: "maintainer", tenant: "team", role: store.RoleMaintainer, status: 200, queries: 1, found: true},
		{name: "admin", tenant: "team", role: store.RoleAdmin, status: 200, queries: 1, found: true},
		{name: "other-tenant", tenant: "other-team", role: store.RoleAdmin, status: 200, queries: 1},
		{name: "unknown-tenant", tenant: "unknown-team", role: store.RoleDeveloper, status: 403, code: codeTenantDenied},
		{name: "viewer", tenant: "team", role: store.RoleViewer, status: 200, code: codePermissionDenied},
		{name: "role-changed-between-checks", tenant: "team", role: store.RoleDeveloper, revoke: true, status: 200, code: codePermissionDenied},
		{name: "removed-member", tenant: "team", role: store.RoleDeveloper, noMember: true, status: 403, code: codeTenantDenied},
		{name: "disabled-user", tenant: "team", role: store.RoleDeveloper, disabled: true, status: 401, code: codeUnauthenticated},
		{name: "unapproved", tenant: "team", role: store.RoleDeveloper, unapproved: true, status: 200, queries: 1, code: codeModelNotApproved},
		{name: "lookup-failure", tenant: "team", role: store.RoleDeveloper, status: 200, queries: 1, code: codeIssueLookupFailed, lookupErr: errors.New("private-database-detail")},
		{name: "identity-failure", tenant: "team", role: store.RoleDeveloper, status: 500, code: codeInternalError, identityErr: errors.New("private-database-detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &authorizationFixture{
				role: tc.role, noMember: tc.noMember, disabled: tc.disabled,
				approved: !tc.unapproved, revokeOnRecheck: tc.revoke, lookupErr: tc.lookupErr, identityErr: tc.identityErr,
			}
			manager := testMCPManager(t)
			identity := testIdentity(t, fixture)
			reader, err := issue.NewReader(fixture, fixture, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			handler, err := NewHandler(identity, tool.NewExecutor(nil, identity, reader, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			token, err := manager.Sign("user", tc.tenant, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, mcpToolRequest(t, t.Context(), "2025-11-25", token, "ISSUE-001"))
			raw := rec.Body.String()
			if rec.Code != tc.status || strings.Contains(raw, "private-database-detail") || strings.Contains(raw, token) {
				t.Fatalf("unexpected or unsafe response: %d %s", rec.Code, raw)
			}
			if tc.status == 200 {
				var envelope struct {
					Result struct {
						IsError bool                    `json:"isError"`
						Content []struct{ Text string } `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || len(envelope.Result.Content) != 1 {
					t.Fatalf("invalid tool response: %s", raw)
				}
				text := envelope.Result.Content[0].Text
				if tc.code == "" {
					var output struct{ Found bool }
					if err := json.Unmarshal([]byte(text), &output); err != nil || output.Found != tc.found || envelope.Result.IsError {
						t.Fatalf("incorrect tenant result: %s", text)
					}
				} else if !envelope.Result.IsError || !strings.Contains(text, tc.code) {
					t.Fatalf("incorrect tool failure: %s", text)
				}
			} else if !strings.Contains(raw, tc.code) {
				t.Fatalf("incorrect authentication failure: %s", raw)
			}
			if !tc.found && strings.Contains(raw, "Synthetic body") {
				t.Fatal("rejected/unmatched query exposed Issue body")
			}
			fixture.mu.Lock()
			identityCalls, queries, approvals := fixture.identityCalls, fixture.issueCalls, fixture.approvalCalls
			fixture.mu.Unlock()
			if queries != tc.queries {
				t.Fatalf("query count=%d, want %d", queries, tc.queries)
			}
			if tc.status == 200 && identityCalls != 2 {
				t.Fatalf("tool did not recheck authenticated identity: calls=%d", identityCalls)
			}
			if tc.found && approvals != 1 {
				t.Fatal("successful call bypassed exact approval")
			}
		})
	}
}
