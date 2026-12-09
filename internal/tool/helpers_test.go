package tool

import (
	"context"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

// testIdentity 是工具测试统一使用的可信身份；默认 Developer 覆盖时间与检索工具。
func testIdentity() auth.CurrentIdentity {
	return auth.CurrentIdentity{
		UserID: "user-1", Username: "tester",
		Membership: store.Membership{TenantID: "local", TenantName: "team", Role: store.RoleDeveloper},
	}
}

// authedContext 返回带可信身份的请求 Context。
func authedContext() context.Context {
	ctx, _ := auth.WithIdentity(context.Background(), testIdentity())
	return ctx
}

// testRechecker 模拟每次执行前返回同一当前身份；真实实现由 auth.IdentityService 查库。
type testRechecker struct{}

func (testRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return testIdentity(), nil
}
