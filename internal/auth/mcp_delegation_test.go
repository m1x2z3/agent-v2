package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
)

type delegationIdentityStore struct {
	role store.MembershipRole
}

func (s delegationIdentityStore) GetUserIdentity(_ context.Context, userID, tenantID string) (store.UserIdentity, error) {
	return store.UserIdentity{
		UserID: userID, Username: "synthetic-user",
		Membership: &store.Membership{TenantID: tenantID, Role: s.role},
	}, nil
}

func TestDelegateGetIssueUsesTrustedExpiryAndRole(t *testing.T) {
	now := time.Unix(1800000000, 0)
	manager, err := newMCPTokenManager(testMCPJWTConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	identityService, err := NewIdentityService(delegationIdentityStore{role: store.RoleDeveloper}, verifierFunc(func(string) (TokenIdentity, error) {
		return TokenIdentity{}, errors.New("verifier should not be called by Recheck")
	}))
	if err != nil {
		t.Fatal(err)
	}
	delegation, err := NewMCPDelegation(identityService, manager)
	if err != nil {
		t.Fatal(err)
	}
	loginExpiry := now.Add(2 * time.Minute)
	ctx, err := WithIdentity(context.Background(), CurrentIdentity{
		UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleDeveloper},
		ExpiresAt: loginExpiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	delegated, err := delegation.DelegateGetIssue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if delegated.ExpiresAt.After(loginExpiry) || !delegated.ExpiresAt.Equal(loginExpiry) {
		t.Fatalf("expiry = %v, login expiry = %v", delegated.ExpiresAt, loginExpiry)
	}
	got, err := manager.Verify(delegated.AccessToken)
	if err != nil || got.UserID != "user" || got.TenantID != "team" {
		t.Fatalf("verify = %+v, %v", got, err)
	}
	raw, err := json.Marshal(delegated)
	if err != nil || strings.Contains(string(raw)+fmt.Sprintf("%+v %#v", delegated, delegated), delegated.AccessToken) {
		t.Fatal("委派凭证未脱敏")
	}
}

type timedIdentityStore struct {
	now   *time.Time
	delay time.Duration
}

func (s timedIdentityStore) GetUserIdentity(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
	*s.now = s.now.Add(s.delay)
	return delegationIdentityStore{role: store.RoleDeveloper}.GetUserIdentity(ctx, user, tenant)
}

func TestDelegationExpiryDuringRecheck(t *testing.T) {
	for _, tc := range []struct {
		remaining, delay, want time.Duration
	}{
		{time.Hour, time.Second, 301 * time.Second},
		{2 * time.Minute, time.Second, 2 * time.Minute},
		{time.Second, 0, time.Second},
		{time.Second, time.Millisecond, 0},
		{time.Second, time.Second, 0},
	} {
		start := time.Unix(1800000000, 0)
		now := start
		manager, err := newMCPTokenManager(testMCPJWTConfig(), func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		ids, err := NewIdentityService(timedIdentityStore{&now, tc.delay}, manager)
		if err != nil {
			t.Fatal(err)
		}
		d, err := NewMCPDelegation(ids, manager)
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := WithIdentity(t.Context(), CurrentIdentity{UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleViewer}, ExpiresAt: start.Add(tc.remaining)})
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.DelegateGetIssue(ctx)
		if tc.want == 0 {
			if !errors.Is(err, ErrUnauthenticated) || got != (MCPDelegatedToken{}) {
				t.Fatal("到期后仍返回凭证")
			}
			continue
		}
		if err != nil || !got.ExpiresAt.Equal(start.Add(tc.want)) {
			t.Fatal("签发期限不正确")
		}
		// 用验签器和可控时钟核对真正签入的 exp，而非只检查返回的时间。
		now = got.ExpiresAt.Add(-time.Millisecond)
		if _, err := manager.Verify(got.AccessToken); err != nil {
			t.Fatal(err)
		}
		now = got.ExpiresAt
		if _, err := manager.Verify(got.AccessToken); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("实际凭证超出期限")
		}
	}
}

func TestDelegateGetIssueRejectsMissingExpiryViewerAndExpired(t *testing.T) {
	now := time.Unix(1800000000, 0)
	manager, err := newMCPTokenManager(testMCPJWTConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	identityService, err := NewIdentityService(delegationIdentityStore{role: store.RoleViewer}, verifierFunc(func(string) (TokenIdentity, error) {
		return TokenIdentity{}, errors.New("unused")
	}))
	if err != nil {
		t.Fatal(err)
	}
	delegation, err := NewMCPDelegation(identityService, manager)
	if err != nil {
		t.Fatal(err)
	}
	viewer := CurrentIdentity{UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleViewer}, ExpiresAt: now.Add(time.Minute)}
	ctx, _ := WithIdentity(context.Background(), viewer)
	if _, err := delegation.DelegateGetIssue(ctx); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("viewer error = %v", err)
	}
	for _, expiry := range []time.Time{{}, now, now.Add(500 * time.Millisecond)} {
		ctx, _ := WithIdentity(context.Background(), CurrentIdentity{UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleViewer}, ExpiresAt: expiry})
		if _, err := delegation.DelegateGetIssue(ctx); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("expiry %v error = %v", expiry, err)
		}
	}
	if _, err := NewMCPDelegation(nil, manager); !errors.Is(err, ErrMCPDelegation) {
		t.Fatalf("nil identity error = %v", err)
	}
}
