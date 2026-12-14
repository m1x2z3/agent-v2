package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"agent-v2/internal/store"
)

type identityStoreStub struct {
	value        store.UserIdentity
	err          error
	calls        int
	user, tenant string
	onRead       func()
}

func (s *identityStoreStub) GetUserIdentity(_ context.Context, user, tenant string) (store.UserIdentity, error) {
	s.calls++
	s.user, s.tenant = user, tenant
	if s.onRead != nil {
		s.onRead()
	}
	return s.value, s.err
}

func TestIdentityLifecycleWithControlledClock(t *testing.T) {
	now := time.Unix(1800000000, 0)
	m, err := newTokenManager(testJWTConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.Sign("user", "team")
	if err != nil {
		t.Fatal(err)
	}
	member := store.Membership{TenantID: "team", TenantName: "Synthetic", Role: store.RoleAdmin}
	st := &identityStoreStub{value: store.UserIdentity{UserID: "user", Username: "tester", Membership: &member}}
	service, err := NewIdentityService(st, m)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want error, role store.MembershipRole) {
		t.Helper()
		got, err := service.Authenticate(t.Context(), token)
		if !errors.Is(err, want) {
			t.Fatalf("身份错误分类不符: %v", err)
		}
		if want != nil {
			if got != (CurrentIdentity{}) {
				t.Fatal("失败返回部分身份")
			}
		} else if got.Membership.Role != role || st.user != "user" || st.tenant != "team" {
			t.Fatal("身份来源或角色不符")
		}
	}
	check(nil, store.RoleAdmin)
	st.value.Membership = nil
	check(ErrTenantAccessDenied, "")
	member.Role = store.RoleDeveloper
	st.value.Membership = &member
	check(nil, store.RoleDeveloper)
	st.value.Disabled = true
	st.value.Membership = nil
	check(ErrUnauthenticated, "")
	st.value.Disabled = false
	st.value.Membership = &member
	check(nil, store.RoleDeveloper)
	now = now.Add(3599 * time.Second)
	check(nil, store.RoleDeveloper)
	calls := st.calls
	now = now.Add(time.Second)
	check(ErrUnauthenticated, "")
	if st.calls != calls {
		t.Fatal("过期凭证仍然查库")
	}
}

type verifierFunc func(string) (TokenIdentity, error)

// 复查必须读取新状态，不能继续沿用 Context 中的旧角色，也不重新验签。
func TestRecheckCurrentIdentity(t *testing.T) {
	member := store.Membership{TenantID: " team ", Role: store.RoleAdmin}
	st := &identityStoreStub{value: store.UserIdentity{UserID: " user ", Membership: &member}}
	s, err := NewIdentityService(st, verifierFunc(func(string) (TokenIdentity, error) {
		t.Fatal("复查不应重新验签")
		return TokenIdentity{}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := WithIdentity(t.Context(), CurrentIdentity{UserID: " user ", Membership: member})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func()
		want   error
		role   store.MembershipRole
	}{
		{"initial", func() {}, nil, store.RoleAdmin},
		{"downgrade", func() { member.Role = store.RoleViewer }, nil, store.RoleViewer},
		{"removed", func() { st.value.Membership = nil }, ErrTenantAccessDenied, ""},
		{"disabled", func() { st.value.Disabled = true }, ErrUnauthenticated, ""},
		{"restored", func() { st.value.Disabled = false; st.value.Membership = &member; member.Role = store.RoleDeveloper }, nil, store.RoleDeveloper},
		{"database failure", func() { st.err = errors.New("private database diagnostic") }, ErrIdentityOperation, ""},
		{"bad tenant", func() { st.err = nil; member.TenantID = "team" }, ErrIdentityOperation, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.change()
			before := st.calls
			got, err := s.Recheck(ctx)
			if !errors.Is(err, tc.want) || st.calls != before+1 || st.user != " user " || st.tenant != " team " {
				t.Fatalf("复查分类、调用次数或身份键不符: %v", err)
			}
			if tc.want == nil && got.Membership.Role != tc.role {
				t.Fatal("未采用数据库当前角色")
			}
			if tc.want != nil && got != (CurrentIdentity{}) {
				t.Fatal("失败返回部分身份")
			}
		})
	}
	before := st.calls
	if _, err := s.Recheck(t.Context()); !errors.Is(err, ErrUnauthenticated) || st.calls != before {
		t.Fatal("缺少可信身份仍查库")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Recheck(canceled); !errors.Is(err, context.Canceled) || st.calls != before {
		t.Fatal("取消后仍查库")
	}
}

func (f verifierFunc) Verify(token string) (TokenIdentity, error) { return f(token) }

func TestIdentityFailuresAndCopies(t *testing.T) {
	fault := errors.New("private-database-error")
	member := store.Membership{TenantID: "team", Role: store.RoleViewer}
	for _, tc := range []struct {
		name                      string
		value                     store.UserIdentity
		storeErr, verifyErr, want error
	}{
		{"missing", store.UserIdentity{}, store.ErrUserNotFound, nil, ErrUnauthenticated},
		{"database", store.UserIdentity{}, fault, nil, fault},
		{"mismatch-user", store.UserIdentity{UserID: "other"}, nil, nil, store.ErrInvalidIdentityData},
		{"mismatch-team", store.UserIdentity{UserID: "user", Membership: &store.Membership{TenantID: "other"}}, nil, nil, store.ErrInvalidIdentityData},
		{"signature", store.UserIdentity{}, nil, ErrInvalidToken, ErrUnauthenticated},
		{"verifier-fault", store.UserIdentity{}, nil, fault, fault},
		{"success", store.UserIdentity{UserID: "user", Membership: &member}, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &identityStoreStub{value: tc.value, err: tc.storeErr}
			s, err := NewIdentityService(st, verifierFunc(func(string) (TokenIdentity, error) {
				return TokenIdentity{UserID: "user", TenantID: "team"}, tc.verifyErr
			}))
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Authenticate(t.Context(), "synthetic")
			if !errors.Is(err, tc.want) {
				t.Fatalf("分类错误: %v", err)
			}
			if tc.want != nil && got != (CurrentIdentity{}) {
				t.Fatal("失败返回身份")
			}
			if tc.verifyErr != nil && st.calls != 0 {
				t.Fatal("验签失败仍查库")
			}
			if err != nil && err.Error() == "private-database-error" {
				t.Fatal("原始错误泄露")
			}
			if tc.want == nil {
				got.Membership.Role = store.RoleAdmin
				if member.Role != store.RoleViewer {
					t.Fatal("结果共享成员指针")
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			before := st.calls
			if _, err := s.Authenticate(ctx, "synthetic"); !errors.Is(err, context.Canceled) || st.calls != before {
				t.Fatal("取消后仍查库")
			}
		})
	}
	if _, err := NewIdentityService(nil, nil); !errors.Is(err, ErrIdentityService) {
		t.Fatal(err)
	}
	var empty *IdentityService
	if _, err := empty.Authenticate(t.Context(), ""); !errors.Is(err, ErrIdentityService) {
		t.Fatal(err)
	}
}

func TestIdentityCancellationDuringDependencies(t *testing.T) {
	for _, stage := range []string{"verify", "read"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			st := &identityStoreStub{value: store.UserIdentity{UserID: "user", Membership: &store.Membership{TenantID: "team"}}}
			if stage == "read" {
				st.onRead = cancel
			}
			s, err := NewIdentityService(st, verifierFunc(func(string) (TokenIdentity, error) {
				if stage == "verify" {
					cancel()
				}
				return TokenIdentity{UserID: "user", TenantID: "team"}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Authenticate(ctx, "synthetic")
			if !errors.Is(err, context.Canceled) || got != (CurrentIdentity{}) {
				t.Fatal("取消后仍返回身份")
			}
			if stage == "verify" && st.calls != 0 {
				t.Fatal("验签期间取消仍查库")
			}
		})
	}
}
