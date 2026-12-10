package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/embedding"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

func agentBuildConfig(url string) config.Config {
	return config.Config{
		LLM: llm.Config{BaseURL: url + "/v1", APIKey: "private-key", Model: "test-model", Timeout: time.Second},
		Embedding: embedding.Config{
			BaseURL: url, Model: "bge-m3:latest",
			Digest:     "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab",
			Dimensions: 1024, Timeout: time.Second,
		},
		DocumentSearchTimeout: time.Minute,
		// Issue Reader 使用数据库单次预算；Git Reader 使用 Git 预算。
		// 测试夹具给出正超时，不连接数据库、不读取仓库。
		Database:              store.Config{Timeout: time.Second},
		GitReadTimeout:        time.Second,
		ErrorLogSearchTimeout: time.Second,
	}
}

func TestRunRejectsInvalidHTTPAddrBeforeDatabase(t *testing.T) {
	for _, addr := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "localhost:8080", "127.0.0.1:65536"} {
		t.Run(addr, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HTTP_ADDR", addr)
			// 故意设置无效 DSN：若地址校验被挪到连库之后，返回的将是数据库错误，
			// 本断言会失败；用例不需要连接真实数据库或读取项目 .env。
			t.Setenv("DATABASE_URL", "private-invalid-database")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			err := run(logger)
			if err == nil || !strings.Contains(err.Error(), "HTTP_ADDR") {
				t.Fatalf("expected HTTP address rejection before database setup, got %v", err)
			}
			if strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), "private-invalid-database") {
				t.Fatal("startup error leaked configuration")
			}
		})
	}
}

func TestBuildAgentDoesNotProbeDependencies(t *testing.T) {
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer fake.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := agentBuildConfig(fake.URL)
	runner, err := buildAgent(context.Background(), cfg, &store.Store{}, nil, logger)
	if err != nil || runner == nil || calls.Load() != 0 {
		t.Fatal("construction probed external dependencies")
	}
	// 无 Key 时甚至不校验 Searcher 的模型身份或 Store，健康与查询不依赖它。
	cfg.LLM.APIKey = " \t "
	cfg.Embedding.Model = "private-invalid"
	runner, err = buildAgent(context.Background(), cfg, nil, nil, logger)
	if err != nil || runner != nil || calls.Load() != 0 {
		t.Fatal("unconfigured agent constructed a searcher")
	}
}

func TestBuildAgentRejectsInvalidSearchConfiguration(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, field := range []string{"store", "model", "digest", "dimensions", "url", "timeout", "embedding timeout"} {
		t.Run(field, func(t *testing.T) {
			cfg := agentBuildConfig("http://127.0.0.1:1")
			st := &store.Store{}
			switch field {
			case "store":
				st = nil
			case "model":
				cfg.Embedding.Model = "private-model"
			case "digest":
				cfg.Embedding.Digest = strings.Repeat("b", 64)
			case "dimensions":
				cfg.Embedding.Dimensions = 768
			case "url":
				cfg.Embedding.BaseURL = "https://private-host"
			case "timeout":
				cfg.DocumentSearchTimeout = 0
			case "embedding timeout":
				cfg.Embedding.Timeout = 0
			}
			runner, err := buildAgent(context.Background(), cfg, st, nil, logger)
			if runner != nil || err == nil || strings.Contains(err.Error(), "private-") {
				t.Fatal("invalid search configuration accepted or leaked")
			}
		})
	}
}

func TestBuildAgentWiresSearchDependency(t *testing.T) {
	var modelCalls, searchCalls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			content := `{"summary":"检索文档"}`
			switch modelCalls.Add(1) {
			case 1:
			case 2:
				content = `{"action":"call_tool","tool_name":"search_project_docs","arguments":{"query":"private-query"}}`
			default:
				t.Error("model continued after search failure")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}},
			})
		case "/api/tags":
			searchCalls.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Error("unexpected upstream request")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := agentBuildConfig(fake.URL)
	cfg.DocumentModelAccessAllowlist = testModelAccessAllowlist(t)
	runner, err := buildAgent(context.Background(), cfg, &store.Store{}, testRechecker{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	// 供应商身份查询在访问 Store 前失败，能以零数据库依赖证明 server 的真实接线。
	ctx, err := auth.WithIdentity(context.Background(), auth.CurrentIdentity{
		UserID: "user-1", Username: "tester",
		Membership: store.Membership{TenantID: "local", TenantName: "team", Role: store.RoleDeveloper},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(ctx, "请检索文档")
	var modelErr *embedding.Error
	if !errors.Is(err, tool.ErrToolFailed) || !errors.As(err, &modelErr) ||
		modelErr.Code != embedding.CodeRateLimited || modelCalls.Load() != 2 || searchCalls.Load() != 1 ||
		result.Answer.Answer != "" || result.ToolCalls != nil {
		t.Fatal("server did not wire the configured searcher or failed to stop after tool failure")
	}
}

type testRechecker struct{}

func (testRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return auth.CurrentIdentity{
		UserID: "user-1", Username: "tester",
		Membership: store.Membership{TenantID: "local", TenantName: "team", Role: store.RoleDeveloper},
	}, nil
}

// testModelAccessAllowlist 从环境加载一份批准当前测试团队的版本。
func testModelAccessAllowlist(t *testing.T) *config.DocumentModelAccessAllowlist {
	t.Helper()
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST",
		`[{"tenant_id":"local","document_id":"doc-1","version_id":"`+strings.Repeat("a", 64)+`"}]`)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg.DocumentModelAccessAllowlist
}
