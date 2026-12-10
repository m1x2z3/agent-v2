package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// testIdentity 是 Agent 测试统一使用的可信身份。
func testIdentity() auth.CurrentIdentity {
	return auth.CurrentIdentity{
		UserID: "user-1", Username: "tester",
		Membership: store.Membership{TenantID: "tenant-1", TenantName: "team", Role: store.RoleDeveloper},
	}
}

// withTestIdentity 在既有 Context 上附加可信身份，保留取消和截止时间。
func withTestIdentity(ctx context.Context) context.Context {
	authed, err := auth.WithIdentity(ctx, testIdentity())
	if err != nil {
		// 已取消的测试 Context 不能附加身份，交给 Run 的取消检查保留分类。
		return ctx
	}
	return authed
}

// authedContext 返回带可信身份的请求 Context。
func authedContext() context.Context {
	ctx, _ := auth.WithIdentity(context.Background(), testIdentity())
	return ctx
}

// testRechecker 模拟工具执行前的身份复查。
type testRechecker struct{}

func (testRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return testIdentity(), nil
}

// newTestExecutor 构造带身份复查依赖的工具执行器。
func newTestExecutor(searcher *document.Searcher) *tool.Executor {
	return tool.NewExecutor(searcher, testRechecker{}, nil, nil, nil)
}

// newModelAccessSearcher 构造带团队外发白名单的检索器，供模型路径测试使用。
func newModelAccessSearcher(t *testing.T, st *store.Store, cfg embedding.Config, timeout time.Duration) *document.Searcher {
	t.Helper()
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST",
		`[{"tenant_id":"tenant-1","document_id":"doc-1","version_id":"`+strings.Repeat("a", 64)+`"}]`)
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	searcher, err := document.NewSearcherWithModelAccess(st, cfg, timeout, loaded.DocumentModelAccessAllowlist)
	if err != nil {
		t.Fatal(err)
	}
	return searcher
}
