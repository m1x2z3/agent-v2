package auth

import (
	"context"
	"errors"
	"testing"

	"agent-v2/internal/store"
)

func testCurrentIdentity() CurrentIdentity {
	return CurrentIdentity{
		UserID: "user-1", Username: "tester",
		Membership: store.Membership{TenantID: "team-1", TenantName: "Team", Role: store.RoleDeveloper},
	}
}

func TestWithIdentityRejectsNilCanceledAndInvalidIDs(t *testing.T) {
	if _, err := WithIdentity(nil, testCurrentIdentity()); !errors.Is(err, ErrIdentityContext) {
		t.Fatal("nil context accepted")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := WithIdentity(canceled, testCurrentIdentity()); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled context accepted")
	}
	for _, mutate := range []func(*CurrentIdentity){
		func(i *CurrentIdentity) { i.UserID = "" },
		func(i *CurrentIdentity) { i.Membership.TenantID = " " },
	} {
		identity := testCurrentIdentity()
		mutate(&identity)
		if _, err := WithIdentity(context.Background(), identity); !errors.Is(err, ErrInvalidCurrentIdentity) {
			t.Fatal("invalid identity accepted")
		}
	}
}

func TestIdentityFromContextReturnsValidatedCopy(t *testing.T) {
	identity := testCurrentIdentity()
	ctx, err := WithIdentity(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := IdentityFromContext(ctx)
	if !ok || got != identity {
		t.Fatal("identity round trip failed")
	}
	// 缺少身份不回退 local，也不从其他 value 读取。
	if _, ok := IdentityFromContext(context.Background()); ok {
		t.Fatal("missing identity accepted")
	}
	if _, ok := IdentityFromContext(nil); ok {
		t.Fatal("nil context accepted")
	}
}
