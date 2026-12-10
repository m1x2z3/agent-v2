package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/embedding"

	"agent-v2/internal/agent"

	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// httpTestIdentity 是组件测试统一使用的可信身份。
func httpTestIdentity() auth.CurrentIdentity {
	return auth.CurrentIdentity{
		UserID: "user-1", Username: "tester",
		Membership: store.Membership{TenantID: "local", TenantName: "team", Role: store.RoleDeveloper},
	}
}

// serveWithIdentity 只在测试中给组件请求注入可信身份，模拟生产门禁写入的 Context。
func (h *Handler) serveWithIdentity(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.WithIdentity(r.Context(), httpTestIdentity())
	if err != nil {
		h.ServeHTTP(w, r)
		return
	}
	h.ServeHTTP(w, r.WithContext(ctx))
}

type testRechecker struct{}

func (testRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return httpTestIdentity(), nil
}

func testToolExecutor(searcher *document.Searcher) *tool.Executor {
	return tool.NewExecutor(searcher, testRechecker{}, nil, nil, nil)
}

// newTestHandler 构造带测试身份的组件 Handler，避免每个用例重复注入 Context。
func newComponentHandler(
	agentRunner *agent.Agent,
	persistence persistenceStore,
	logger *slog.Logger,
	config HandlerConfig,
) (*Handler, error) {
	h, err := newHandler(agentRunner, persistence, logger, config)
	if err != nil {
		return nil, err
	}
	return h, nil
}

// newTestSearcher 构造带外发白名单的检索器，供模型检索路径测试使用。
func newTestSearcher(t *testing.T, st *store.Store, cfg embedding.Config, timeout time.Duration) *document.Searcher {
	t.Helper()
	if os.Getenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST") == "" {
		t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST",
			`[{"tenant_id":"local","document_id":"doc-1","version_id":"`+strings.Repeat("a", 64)+`"}]`)
	}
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
