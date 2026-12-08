package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"agent-v2/internal/store"
)

type loginStoreStub struct {
	user                   store.UserCredentials
	members                []store.Membership
	userErr, memberErr     error
	userCalls, memberCalls int
	username               string
	onUser, onMembers      func()
}

func (s *loginStoreStub) GetUserByUsername(_ context.Context, name string) (store.UserCredentials, error) {
	s.userCalls++
	s.username = name
	if s.onUser != nil {
		s.onUser()
	}
	return s.user, s.userErr
}
func (s *loginStoreStub) ListUserMemberships(_ context.Context, _ string) ([]store.Membership, error) {
	s.memberCalls++
	if s.onMembers != nil {
		s.onMembers()
	}
	return s.members, s.memberErr
}

type signerFunc func(string, string) (string, error)

func (f signerFunc) Sign(user, tenant string) (string, error) { return f(user, tenant) }

func TestLoginBranches(t *testing.T) {
	hash, err := HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("private-upstream-error")
	a := store.Membership{TenantID: "a", TenantName: "A", Role: store.RoleAdmin}
	b := store.Membership{TenantID: "b", TenantName: "B", Role: store.RoleViewer}
	for _, tc := range []struct {
		name                              string
		members                           []store.Membership
		tenant, password                  string
		disabled                          bool
		userErr, memberErr, signErr, want error
		memberCalls, signCalls            int
	}{
		{name: "single", members: []store.Membership{a}, password: testPassword, memberCalls: 1, signCalls: 1},
		{name: "select", members: []store.Membership{a, b}, tenant: "b", password: testPassword, memberCalls: 1, signCalls: 1},
		{name: "options", members: []store.Membership{a, b}, password: testPassword, want: ErrTenantSelectionRequired, memberCalls: 1},
		{name: "zero", password: testPassword, want: ErrTenantAccessDenied, memberCalls: 1},
		{name: "foreign", members: []store.Membership{a}, tenant: "b", password: testPassword, want: ErrTenantAccessDenied, memberCalls: 1},
		{name: "wrong", password: "wrong-password-123", want: ErrInvalidCredentials},
		{name: "missing", password: testPassword, userErr: store.ErrUserNotFound, want: ErrInvalidCredentials},
		{name: "disabled", password: testPassword, disabled: true, want: ErrInvalidCredentials},
		{name: "read-error", password: testPassword, userErr: fault, want: fault},
		{name: "member-error", password: testPassword, memberErr: fault, want: fault, memberCalls: 1},
		{name: "deleted", password: testPassword, memberErr: store.ErrUserNotFound, want: ErrInvalidCredentials, memberCalls: 1},
		{name: "sign-error", members: []store.Membership{a}, password: testPassword, signErr: fault, want: fault, memberCalls: 1, signCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &loginStoreStub{user: store.UserCredentials{ID: "user", PasswordHash: hash, Disabled: tc.disabled}, members: tc.members, userErr: tc.userErr, memberErr: tc.memberErr}
			signs := 0
			s, err := NewLoginService(st, signerFunc(func(user, tenant string) (string, error) {
				signs++
				if user != "user" || (tenant != "a" && tenant != "b") {
					t.Error("签发身份错误")
				}
				return "synthetic-token", tc.signErr
			}), NewLoginGuard())
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Login(t.Context(), LoginInput{Username: " Tester ", Password: tc.password, TenantID: tc.tenant})
			if !errors.Is(err, tc.want) || st.memberCalls != tc.memberCalls || signs != tc.signCalls {
				t.Fatalf("结果或调用次数错误: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "private-") {
				t.Fatal("错误泄密")
			}
			if tc.want == nil && (got.AccessToken == "" || got.Username != "tester") {
				t.Fatal("成功字段缺失")
			}
			if tc.want != nil && got.AccessToken != "" {
				t.Fatal("失败返回凭证")
			}
			if tc.want == ErrTenantSelectionRequired {
				got.Tenants[0].TenantName = "changed"
				if st.members[0].TenantName != "A" {
					t.Fatal("选项没有复制")
				}
			} else if len(got.Tenants) != 0 {
				t.Fatal("非选团队错误泄露成员")
			}
			if st.username != "tester" || s.guard.active != 0 {
				t.Fatal("规范化或释放错误")
			}
		})
	}
}

func TestLoginCancellationKeepsSlotUntilHashEnds(t *testing.T) {
	st := &loginStoreStub{user: store.UserCredentials{ID: "user", PasswordHash: placeholderPasswordHash}}
	s, err := NewLoginService(st, signerFunc(func(string, string) (string, error) { t.Error("取消仍签发"); return "", nil }), NewLoginGuard())
	if err != nil {
		t.Fatal(err)
	}
	entered, finish, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	s.verifyPassword = func(string, string) (bool, error) { close(entered); <-finish; return true, nil }
	ctx, cancel := context.WithCancel(t.Context())
	go func() { _, err := s.Login(ctx, LoginInput{Username: "tester", Password: testPassword}); done <- err }()
	<-entered
	cancel()
	s.guard.mu.Lock()
	active := s.guard.active
	s.guard.mu.Unlock()
	if active != 1 {
		t.Error("计算尚未结束就释放了名额")
	}
	close(finish)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("未保留取消错误")
	}
	if s.guard.active != 0 || st.memberCalls != 0 {
		t.Fatal("取消后的副作用或名额泄漏")
	}
}

func TestLoginInputAndFaultBoundaries(t *testing.T) {
	st := &loginStoreStub{user: store.UserCredentials{ID: "user", PasswordHash: "broken"}}
	s, err := NewLoginService(st, signerFunc(func(string, string) (string, error) { return "", nil }), NewLoginGuard())
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []LoginInput{
		{Username: "x", Password: testPassword}, {Username: "tester", Password: "short"}, {Username: "tester", Password: testPassword, TenantID: "\x00"},
	} {
		if _, err := s.Login(t.Context(), input); err == nil {
			t.Fatal("非法输入未拒绝")
		}
	}
	if st.userCalls != 0 {
		t.Fatal("非法输入仍读库")
	}
	if _, err := s.Login(t.Context(), LoginInput{Username: "tester", Password: testPassword}); !errors.Is(err, ErrInvalidPasswordHash) {
		t.Fatal("损坏哈希被当成密码错误")
	}
	if _, err := NewLoginService(nil, nil, nil); !errors.Is(err, ErrLoginService) {
		t.Fatal(err)
	}
	var empty *LoginService
	if _, err := empty.Login(t.Context(), LoginInput{}); !errors.Is(err, ErrLoginService) {
		t.Fatal(err)
	}
}

func TestLoginMissingDisabledAndLimitDoNotBypassWork(t *testing.T) {
	for _, missing := range []bool{true, false} {
		st := &loginStoreStub{user: store.UserCredentials{ID: "user", PasswordHash: "stored-hash", Disabled: true}}
		if missing {
			st.userErr = store.ErrUserNotFound
		}
		s, err := NewLoginService(st, signerFunc(func(string, string) (string, error) { t.Error("无效身份被签发"); return "", nil }), NewLoginGuard())
		if err != nil {
			t.Fatal(err)
		}
		hashCalls := 0
		s.verifyPassword = func(_ string, encoded string) (bool, error) {
			hashCalls++
			want := "stored-hash"
			if missing {
				want = placeholderPasswordHash
			}
			if encoded != want {
				t.Error("占位或存储哈希来源错误")
			}
			return true, nil
		}
		for range 5 {
			result, err := s.Login(t.Context(), LoginInput{Username: "tester", Password: testPassword})
			if !errors.Is(err, ErrInvalidCredentials) || result.AccessToken != "" {
				t.Fatal("无效账号被登录")
			}
		}
		var limit *LoginLimitError
		if _, err := s.Login(t.Context(), LoginInput{Username: "tester", Password: testPassword}); !errors.As(err, &limit) {
			t.Fatal("第六次未限流")
		}
		if st.userCalls != 5 || hashCalls != 5 || st.memberCalls != 0 || s.guard.active != 0 {
			t.Fatal("密码计算或限流后调用次数错误")
		}
	}
}

func TestLoginCancellationAtDependencyBoundaries(t *testing.T) {
	for _, stage := range []string{"before", "credentials", "members", "sign"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			st := &loginStoreStub{user: store.UserCredentials{ID: "user", PasswordHash: "synthetic"}, members: []store.Membership{{TenantID: "team"}}}
			if stage == "before" {
				cancel()
			}
			if stage == "credentials" {
				st.onUser = cancel
			}
			if stage == "members" {
				st.onMembers = cancel
			}
			signs := 0
			s, err := NewLoginService(st, signerFunc(func(string, string) (string, error) { signs++; cancel(); return "private-token", nil }), NewLoginGuard())
			if err != nil {
				t.Fatal(err)
			}
			s.verifyPassword = func(string, string) (bool, error) { return true, nil }
			got, err := s.Login(ctx, LoginInput{Username: "tester", Password: testPassword})
			if !errors.Is(err, context.Canceled) || got.AccessToken != "" || s.guard.active != 0 {
				t.Fatal("取消结果未丢弃")
			}
			if stage != "sign" && signs != 0 {
				t.Fatal("取消仍签发")
			}
			if stage == "sign" && signs != 1 {
				t.Fatal("未覆盖签发期间取消")
			}
		})
	}
}
