package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"agent-v2/internal/embedding"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	smokeDigest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	smokeSecret = "private-smoke-secret"
)

func isolateConfig(t *testing.T, baseURL string) {
	t.Helper()
	// 使用空工作目录和显式环境配置，不读取开发者的 .env 或连接真实外部服务。
	t.Chdir(t.TempDir())
	for _, key := range []string{
		"HTTP_ADDR", "HTTP_READ_HEADER_TIMEOUT", "HTTP_SHUTDOWN_TIMEOUT", "AGENT_REQUEST_TIMEOUT",
		"DATABASE_TIMEOUT", "DATABASE_MAX_CONNS", "LLM_TIMEOUT",
	} {
		t.Setenv(key, "")
	}
	// 不可用的数据库、对话模型地址不应影响 smoke，证明此入口只调用 Embedding。
	t.Setenv("DATABASE_URL", "invalid-"+smokeSecret)
	t.Setenv("LLM_BASE_URL", "invalid-"+smokeSecret)
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("LLM_MODEL", "unused")
	t.Setenv("EMBEDDING_BASE_URL", baseURL)
	t.Setenv("EMBEDDING_MODEL", "bge-m3:latest")
	t.Setenv("EMBEDDING_MODEL_DIGEST", smokeDigest)
	t.Setenv("EMBEDDING_DIMENSIONS", "3")
	t.Setenv("EMBEDDING_TIMEOUT", "5s")
}

func fakeOllama(t *testing.T, mode string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/tags":
			if r.Method != http.MethodGet {
				t.Error("expected GET for model check")
			}
			digest := smokeDigest
			if mode == "mismatch" {
				digest = strings.Repeat("a", 64)
			}
			fmt.Fprintf(w, `{"models":[{"name":"bge-m3:latest","digest":%q}]}`, digest)
		case "/api/embed":
			var request struct {
				Model    string   `json:"model"`
				Input    []string `json:"input"`
				Truncate *bool    `json:"truncate"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if r.Method != http.MethodPost || request.Model != "bge-m3:latest" ||
				len(request.Input) != 2 || request.Truncate == nil || *request.Truncate {
				t.Error("smoke did not send the expected batch")
			}
			if mode == "rate limited" {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, smokeSecret)
				return
			}
			fmt.Fprint(w, `{"model":"bge-m3:latest","embeddings":[[1,0,0],[0,1,0]]}`)
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server, calls
}

func TestSmokeSuccess(t *testing.T) {
	server, calls := fakeOllama(t, "success")
	isolateConfig(t, server.URL)
	var output bytes.Buffer
	if err := run(context.Background(), nil, &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "embedding_ok vectors=2 dimensions=3\n" || calls.Load() != 2 {
		t.Fatalf("unexpected summary or request count: %q / %d", output.String(), calls.Load())
	}
}

func TestSmokeFailurePaths(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		code  embedding.Code
		calls int32
	}{
		{"mismatch", embedding.CodeModelMismatch, 1},
		{"rate limited", embedding.CodeRateLimited, 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			server, calls := fakeOllama(t, tc.mode)
			isolateConfig(t, server.URL)
			var output bytes.Buffer
			err := run(context.Background(), nil, &output)
			var classified *embedding.Error
			if !errors.As(err, &classified) || classified.Code != tc.code {
				t.Fatalf("unexpected failure: %v", err)
			}
			if output.Len() != 0 || calls.Load() != tc.calls || strings.Contains(err.Error(), smokeSecret) {
				t.Fatal("failure leaked output or made unexpected requests")
			}
		})
	}
}

func TestSmokePreflightFailuresMakeNoRequests(t *testing.T) {
	for _, mode := range []string{"arguments", "numeric config", "client config", "canceled", "malformed dotenv"} {
		t.Run(mode, func(t *testing.T) {
			server, calls := fakeOllama(t, "success")
			isolateConfig(t, server.URL)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var args []string
			switch mode {
			case "arguments":
				args = []string{"--" + smokeSecret}
			case "numeric config":
				t.Setenv("EMBEDDING_DIMENSIONS", smokeSecret)
			case "client config":
				t.Setenv("EMBEDDING_MODEL_DIGEST", smokeSecret)
			case "canceled":
				cancel()
			case "malformed dotenv":
				if err := os.WriteFile(filepath.Join(".", ".env"), []byte(`EMBEDDING_MODEL="`+smokeSecret), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			err := run(ctx, args, &output)
			if err == nil || output.Len() != 0 || calls.Load() != 0 {
				t.Fatal("preflight failure was ignored or contacted upstream")
			}
			if strings.Contains(err.Error(), smokeSecret) {
				t.Fatal("preflight error leaked sensitive input")
			}
			if mode == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation classification was lost")
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New(smokeSecret)
}

func TestSmokeOutputFailure(t *testing.T) {
	server, _ := fakeOllama(t, "success")
	isolateConfig(t, server.URL)
	err := run(context.Background(), nil, failingWriter{})
	if err == nil || err.Error() != "cannot write verification summary" {
		t.Fatalf("output failure must return a safe error: %v", err)
	}
}

func TestDatabaseURLGuard(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	for _, dsn := range []string{
		"postgres://localhost/test?sslmode=disable",
		"postgresql://127.0.0.1/test?connect_timeout=2",
		"postgres://[::1]:5432/test",
	} {
		if _, err := parseDatabaseConfig(dsn); err != nil {
			t.Fatalf("valid loopback URL rejected: %v", err)
		}
	}
	for _, dsn := range []string{
		"", "invalid-" + smokeSecret, "https://localhost/test", "postgres://remote/test",
		"postgres://127.0.0.1,remote/test", "postgres://localhost/",
		"postgres://localhost/test#", "postgres://localhost/test?host=remote",
		"postgres://localhost/test?service=" + smokeSecret,
		"postgres://localhost/test?options=" + smokeSecret,
		"postgres://localhost/test?search_path=public",
		"postgres://localhost/test?sslmode=disable&sslmode=require",
		"postgres://localhost/test?sslmode=%zz",
		"postgres://localhost/test?connect_timeout=" + smokeSecret,
	} {
		_, err := parseDatabaseConfig(dsn)
		if err == nil || strings.Contains(err.Error(), smokeSecret) {
			t.Fatal("invalid URL accepted or leaked through diagnostics")
		}
	}
	t.Setenv("PGSERVICE", smokeSecret)
	if _, err := parseDatabaseConfig("postgres://localhost/test"); err == nil || strings.Contains(err.Error(), smokeSecret) {
		t.Fatal("service override must be rejected without echoing its value")
	}
}

func TestDatabaseConfigIgnoresRuntimeOverrides(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGOPTIONS", "-c search_path=unexpected")
	t.Setenv("PGHOST", "remote.example")
	cfg, err := parseDatabaseConfig("postgres://127.0.0.1/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "127.0.0.1" || len(cfg.RuntimeParams) != 0 {
		t.Fatal("inherited configuration bypassed probe isolation")
	}
}

func TestDatabasePreflightStopsBeforeModel(t *testing.T) {
	server, calls := fakeOllama(t, "success")
	isolateConfig(t, server.URL)
	var output bytes.Buffer
	err := run(context.Background(), []string{"-check-db"}, &output)
	if err == nil || calls.Load() != 0 || output.Len() != 0 || strings.Contains(err.Error(), smokeSecret) {
		t.Fatal("invalid database URL did not fail safely before inference")
	}
}

func TestDatabaseErrorsAreSafe(t *testing.T) {
	for _, cause := range []error{
		errors.New(smokeSecret),
		&pgconn.PgError{Code: "22000", Message: smokeSecret, Detail: smokeSecret},
		&pgconn.PgError{Code: smokeSecret, Message: smokeSecret},
	} {
		err := databaseError(context.Background(), "insert temporary vector", cause)
		if strings.Contains(err.Error(), smokeSecret) {
			t.Fatal("database error leaked server data")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(databaseError(ctx, "connect", errors.New(smokeSecret)), context.Canceled) {
		t.Fatal("database cancellation cause was lost")
	}
}
