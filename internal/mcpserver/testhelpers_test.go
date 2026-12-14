package mcpserver

import (
	"context"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

const testMCPSecret = "bWNwLXRlc3Qtc2VjcmV0LW11c3QtYmUtMzItYnl0ZXM="

func testMCPConfig() auth.MCPJWTConfig {
	return auth.MCPJWTConfig{
		Secret:   testMCPSecret,
		Issuer:   "test-mcp",
		Audience: "test-mcp-audience",
	}
}

func testMCPManager(t *testing.T) *auth.MCPTokenManager {
	t.Helper()
	m, err := auth.NewMCPTokenManager(testMCPConfig())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type fakeIdentityStore struct {
	disabled bool
	noMember bool
	role     store.MembershipRole
}

func (f fakeIdentityStore) GetUserIdentity(_ context.Context, userID, tenantID string) (store.UserIdentity, error) {
	u := store.UserIdentity{UserID: userID, Username: "synthetic-user"}
	if f.disabled {
		u.Disabled = true
	}
	if !f.noMember {
		role := f.role
		if role == "" {
			role = store.RoleDeveloper
		}
		u.Membership = &store.Membership{TenantID: tenantID, Role: role}
	}
	return u, nil
}

func testIdentity(t *testing.T, store auth.IdentityStore) *auth.IdentityService {
	t.Helper()
	identity, err := auth.NewIdentityService(store, testMCPManager(t))
	if err != nil {
		t.Fatal(err)
	}
	return identity
}

type fakeRechecker struct {
	role store.MembershipRole
}

func (f fakeRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	role := f.role
	if role == "" {
		role = store.RoleDeveloper
	}
	return auth.CurrentIdentity{
		UserID: "user", Username: "synthetic-user",
		Membership: store.Membership{TenantID: "team", Role: role},
	}, nil
}

type fakeIssueStore struct {
	item *store.Issue
	err  error
}

func (f fakeIssueStore) GetIssue(context.Context, string, string) (store.Issue, error) {
	if f.err != nil {
		return store.Issue{}, f.err
	}
	if f.item == nil {
		return store.Issue{}, store.ErrIssueNotFound
	}
	return *f.item, nil
}

type fakeAccess bool

func (a fakeAccess) IsApproved(string, string, string) bool { return bool(a) }

func testIssueReader(t *testing.T, item *store.Issue, approved bool) *issue.Reader {
	t.Helper()
	r, err := issue.NewReader(fakeIssueStore{item: item}, fakeAccess(approved), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testExecutor(t *testing.T, role store.MembershipRole, item *store.Issue, approved bool) *tool.Executor {
	t.Helper()
	return tool.NewExecutor(nil, fakeRechecker{role: role}, testIssueReader(t, item, approved), nil, nil)
}

func validTestIssue() *store.Issue {
	return &store.Issue{
		TenantID: "team", IssueID: "ISSUE-001", Title: "Synthetic", Description: "Synthetic body",
		Kind: store.IssueKindBug, Status: store.IssueStatusOpen,
	}
}
