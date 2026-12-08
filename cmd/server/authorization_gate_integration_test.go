package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"agent-v2/internal/store"
)

// skipBusinessHTTPAcceptance 保留旧业务验收和断言，只暂停当前不能通过生产入口执行的用例。
func skipBusinessHTTPAcceptance(t *testing.T) {
	t.Helper()
	t.Skip("第四周第一阶段暂时关闭业务 HTTP，待下一阶段隔离完成后恢复")
}

// TestIntegrationAuthorizationGate 使用真实服务进程及隔离 PostgreSQL，模型仅为零调用探针。
func TestIntegrationAuthorizationGate(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set; real process/PostgreSQL gate verification not run")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	var children []*restartProcess
	fixtures, observer, isolatedDSN := restartDatabase(t, dsn, &children)
	if err := fixtures.Migrate(t.Context()); err != nil {
		t.Fatal("migrate isolated gate fixtures failed")
	}
	if _, err := fixtures.CreateConversation(t.Context(), store.CreateConversationParams{
		TenantID: "local", ID: "private-gate-conversation", Title: "private-gate-title",
	}); err != nil {
		t.Fatal("create gate fixture conversation failed")
	}
	if _, err := fixtures.AppendMessage(t.Context(), store.AppendMessageParams{
		TenantID: "local", ConversationID: "private-gate-conversation", ID: "private-gate-message",
		Role: store.MessageRoleUser, Content: "private-gate-content",
	}); err != nil {
		t.Fatal("create gate fixture message failed")
	}
	before := restartDBSnapshot(t, observer)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)
	binary := buildRestartServer(t)
	for _, key := range []string{"", restartKey} {
		name := "without model key"
		if key != "" {
			name = "with model key"
		}
		t.Run(name, func(t *testing.T) {
			// 故意给出客户端无法接受的模型身份：生产若仍构造 Searcher，将无法就绪。
			process := startRestartServer(t, &children, binary, isolatedDSN, upstream.URL, key, restartModel,
				"EMBEDDING_BASE_URL="+upstream.URL, "EMBEDDING_MODEL=private-disabled-model",
				"EMBEDDING_MODEL_DIGEST=private-invalid-digest")
			api := newRestartAPI(t, process.url)
			for _, path := range []string{
				"/agent", "/conversations", "/conversations/private-gate-conversation",
				"/conversations/private-gate-conversation/messages", "/conversations/private-gate-conversation/runs",
				"/conversations/missing", "/runs/private-gate-run",
				"/conversations/private-gate-conversation?tenant_id=foreign",
			} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					var payload map[string]any
					if method == http.MethodPost {
						payload = map[string]any{"question": "private-gate-question", "mode": "documents"}
					}
					result := api.request(t, method, path, restartIdem, payload, 503)
					restartErrorCode(t, result, "AUTHORIZATION_NOT_READY")
				}
			}
			for _, path := range []string{"/health", "/auth/login", "/auth/me", "/agent/", "/unknown"} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, process.url+path, nil)
				if err != nil {
					t.Fatal("construct gate probe failed")
				}
				response, err := api.client.Do(req)
				if err != nil {
					t.Fatal("gate probe transport failed")
				}
				var result map[string]any
				decodeErr := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&result)
				closeErr := response.Body.Close()
				if decodeErr != nil || closeErr != nil {
					t.Fatal("read gate probe response failed")
				}
				if path == "/health" {
					if response.StatusCode != 200 || result["status"] != "ok" {
						t.Fatal("health probe failed")
					}
				} else {
					want := 404
					if path == "/auth/login" {
						want = 405
					}
					if path == "/auth/me" {
						want = 401
					}
					if response.StatusCode != want {
						t.Fatal("authentication or unknown route status mismatch")
					}
				}
			}
			process.stop(t)
			restartEqual(t, "gate must leave database unchanged", restartDBSnapshot(t, observer), before)
			if upstreamCalls.Load() != 0 {
				t.Fatal("restricted process contacted a model endpoint")
			}
			data, overflow := process.logs.snapshot()
			if overflow {
				t.Fatal("gate logs overflowed")
			}
			if err := restartLogSafety(data, []string{
				dsn, isolatedDSN, restartKey, restartIdem, "private-gate-",
				"private-disabled-model", "private-invalid-digest", "foreign",
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
