package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// identityReadChecks 同时用于真实数据库和前置校验；任何失败都必须返回零值而非部分身份。
func identityReadChecks() map[string]func(context.Context, *Store) error {
	return map[string]func(context.Context, *Store) error{
		"get user by username": func(ctx context.Context, st *Store) error {
			got, err := st.GetUserByUsername(ctx, "member")
			if err != nil && got != (UserCredentials{}) {
				return errors.New("credentials returned partial data on error")
			}
			return err
		},
		"list user memberships": func(ctx context.Context, st *Store) error {
			got, err := st.ListUserMemberships(ctx, "member")
			if err != nil && got != nil {
				return errors.New("memberships returned partial data on error")
			}
			return err
		},
		"get user identity": func(ctx context.Context, st *Store) error {
			got, err := st.GetUserIdentity(ctx, "member", "local")
			if err != nil && got != (UserIdentity{}) {
				return errors.New("identity returned partial data on error")
			}
			return err
		},
	}
}

func TestIdentityReadsValidateInputs(t *testing.T) {
	for _, username := range []string{"", "ab", strings.Repeat("a", 65), "Member", " member", "member ",
		"a b", "a\tb", "ab\n", "a\x7fb", "a\x00b", "a\xffb", "用户名"} {
		got, err := noPoolStore().GetUserByUsername(context.Background(), username)
		requireQueryInputError(t, err, "username")
		if got != (UserCredentials{}) {
			t.Fatal("invalid username returned credentials")
		}
	}
	for _, username := range []string{"abc", strings.Repeat("a", 64), "a'b", "user+tag@example.test"} {
		_, err := noPoolStore().GetUserByUsername(context.Background(), username)
		requireQueryFailure(t, err, "store: get user by username failed")
	}
	for _, id := range []string{"", " \t\n", "private\x00", "private\xff"} {
		list, err := noPoolStore().ListUserMemberships(context.Background(), id)
		requireQueryInputError(t, err, "user_id")
		if list != nil {
			t.Fatal("invalid user ID returned memberships")
		}
		got, err := noPoolStore().GetUserIdentity(context.Background(), id, "local")
		requireQueryInputError(t, err, "user_id")
		if got != (UserIdentity{}) {
			t.Fatal("invalid user ID returned identity")
		}
		_, err = noPoolStore().GetUserIdentity(context.Background(), "member", id)
		requireQueryInputError(t, err, "tenant_id")
	}
}

func TestIdentityReadsHandleStoreAndContext(t *testing.T) {
	for op, read := range identityReadChecks() {
		t.Run(op, func(t *testing.T) {
			for _, st := range []*Store{nil, {}, noPoolStore()} {
				requireQueryFailure(t, read(context.Background(), st), "store: "+op+" failed")
				for _, expired := range []bool{false, true} {
					ctx, cancel := queryTestContext(expired)
					err := read(ctx, st)
					cancel()
					want := context.Canceled
					if expired {
						want = context.DeadlineExceeded
					}
					if !errors.Is(err, want) || err.Error() != "store: "+op+": "+want.Error() {
						t.Fatal("identity read lost context classification or leaked input")
					}
				}
			}
		})
	}
}

func TestMembershipColumnsValidateShape(t *testing.T) {
	id, name, role := "local", "团队", "admin"
	for mask := 0; mask < 8; mask++ {
		var tenantID, tenantName, memberRole *string
		if mask&1 != 0 {
			tenantID = &id
		}
		if mask&2 != 0 {
			tenantName = &name
		}
		if mask&4 != 0 {
			memberRole = &role
		}
		got, err := membershipFromColumns(tenantID, tenantName, memberRole)
		switch mask {
		case 0:
			if err != nil || got != nil {
				t.Fatal("absent membership must be nil without an error")
			}
		case 7:
			if err != nil || got == nil || *got != (Membership{TenantID: id, TenantName: name, Role: RoleAdmin}) {
				t.Fatal("complete membership rejected")
			}
		default:
			if !errors.Is(err, ErrInvalidIdentityData) || got != nil {
				t.Fatal("partially missing membership was accepted")
			}
		}
	}
	for _, role := range []string{"viewer", "developer", "maintainer", "admin", "", "Admin", "root", "private-role"} {
		got, err := membershipFromColumns(&id, &name, &role)
		valid := role == "viewer" || role == "developer" || role == "maintainer" || role == "admin"
		if valid {
			if err != nil || got == nil || string(got.Role) != role {
				t.Fatal("valid role changed during decoding")
			}
		} else if !errors.Is(err, ErrInvalidIdentityData) || got != nil || strings.Contains(err.Error(), role) && role != "" {
			t.Fatal("invalid role was accepted or exposed")
		}
	}
}

func TestUserCredentialsAreRedacted(t *testing.T) {
	credentials := UserCredentials{ID: "private-id", Username: "private-name", PasswordHash: "private-hash", Disabled: true}
	for _, value := range []any{credentials, &credentials} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			if got := fmt.Sprintf(format, value); strings.Contains(got, "private-") {
				t.Fatal("formatted credentials leaked a field")
			}
		}
		body, err := json.Marshal(value)
		if err != nil || string(body) != "{}" {
			t.Fatal("credentials must not be JSON serialized")
		}
		var text, jsonLog bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("test", "credentials", value)
		slog.New(slog.NewJSONHandler(&jsonLog, nil)).Info("test", "credentials", value)
		if strings.Contains(text.String()+jsonLog.String(), "private-") {
			t.Fatal("structured logging exposed credentials")
		}
	}
	// 反向断言证明脱敏没有把业务实际需要的哈希或状态清空。
	if credentials.PasswordHash != "private-hash" || !credentials.Disabled {
		t.Fatal("redaction changed in-memory credentials")
	}
}

func TestIdentityReadsRejectNonpositiveTimeout(t *testing.T) {
	// 非 nil 连接池无需建立连接：零预算必须在查询之前拒绝。
	for _, timeout := range []time.Duration{0, -time.Second} {
		for op, read := range identityReadChecks() {
			st := &Store{pool: &pgxpool.Pool{}, timeout: timeout}
			requireQueryFailure(t, read(context.Background(), st), "store: "+op+" failed")
		}
	}
}
