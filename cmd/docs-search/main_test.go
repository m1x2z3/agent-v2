package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	testDigest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	testSecret = "private-search-sensitive-value"
)

func isolateConfig(t *testing.T, dsn, upstream string) {
	t.Helper()
	t.Chdir(t.TempDir())
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") {
			t.Setenv(key, "")
		}
	}
	for _, key := range []string{"HTTP_ADDR", "HTTP_READ_HEADER_TIMEOUT", "HTTP_SHUTDOWN_TIMEOUT",
		"AGENT_REQUEST_TIMEOUT", "DOCUMENT_IMPORT_TIMEOUT", "DOCUMENT_SEARCH_TIMEOUT",
		"DATABASE_TIMEOUT", "DATABASE_MAX_CONNS", "LLM_TIMEOUT"} {
		t.Setenv(key, "")
	}
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("EMBEDDING_BASE_URL", upstream)
	t.Setenv("EMBEDDING_MODEL", "bge-m3:latest")
	t.Setenv("EMBEDDING_MODEL_DIGEST", testDigest)
	t.Setenv("EMBEDDING_DIMENSIONS", "1024")
	t.Setenv("EMBEDDING_TIMEOUT", "5s")
	// 检索入口不应构造对话客户端或向其发送文档。
	t.Setenv("LLM_BASE_URL", "invalid-"+testSecret)
	t.Setenv("LLM_API_KEY", testSecret)
}

func assertSafe(t *testing.T, text string) {
	t.Helper()
	for _, marker := range []string{testSecret, "postgres://", "postgresql://"} {
		if strings.Contains(text, marker) {
			t.Fatal("diagnostic leaked sensitive fixture data")
		}
	}
}

func invalidArguments() [][]string {
	return [][]string{
		nil, {"-query"}, {"-limit"}, {"-limit", "1"}, {"-query", ""},
		{"-query", " \t\u3000"}, {"-query", "\xff" + testSecret},
		{"-query", "\x00" + testSecret}, {"-query", strings.Repeat("中", 201)},
		{"-query", strings.Repeat(" ", document.MaxSearchQueryBytes) + "x"},
		{"-query", testSecret, "-limit", "0"}, {"-query", testSecret, "-limit", "21"},
		{"-query", testSecret, "-limit", "-1"}, {"-query", testSecret, "-limit", "1.5"},
		{"-query", testSecret, "-limit", strings.Repeat("9", 100)},
		{"-query", testSecret, "-limit", testSecret},
		{"-query", testSecret, "-query", "other"}, {"-query", testSecret, "-limit", "1", "-limit", "2"},
		{"-query", testSecret, "-tenant", "other"}, {"-" + testSecret},
		{"-query", testSecret, testSecret}, {testSecret, "-query", "question"},
	}
}

func TestArguments(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		query string
		limit int
	}{
		{[]string{"-query", " \t问题\u3000"}, "问题", 5},
		{[]string{"-query=" + testSecret, "-limit=1"}, testSecret, 1},
		{[]string{"-limit", "20", "--query", strings.Repeat("中", 200)}, strings.Repeat("中", 200), 20},
		{[]string{"-query", strings.Repeat(" ", document.MaxSearchQueryBytes-1) + "x"}, "x", 5},
	} {
		query, limit, err := parseArguments(tc.args)
		if err != nil || query != tc.query || limit != tc.limit {
			t.Fatal("valid query, normalization or limit changed")
		}
	}
	for _, args := range invalidArguments() {
		_, _, err := parseArguments(args)
		if err == nil || errors.Is(err, flag.ErrHelp) {
			t.Fatal("invalid arguments accepted")
		}
		assertSafe(t, err.Error())
	}
}

// 真实监听器统计连接，确保预检查不是只避免推理而仍然打开了数据库。
func connectionCounter(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	count := &atomic.Int32{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			if err := conn.Close(); err != nil {
				t.Error("close unexpected connection failed")
			}
		}
	}()
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error("close connection counter failed")
		}
		<-done
	})
	return "postgres://" + listener.Addr().String() + "/unused?sslmode=disable", count
}

func TestPreflightMakesNoConnections(t *testing.T) {
	dsn, connections := connectionCounter(t)
	f := newFake(t, "")
	isolateConfig(t, dsn, f.server.URL)
	// 故意破坏 .env；若错误输入仍加载配置，错误阶段断言就会失败。
	if err := os.WriteFile(".env", []byte(`BROKEN="`+testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range invalidArguments() {
		var out, diag bytes.Buffer
		if execute(context.Background(), args, &out, &diag) != 1 || out.Len() != 0 || diag.Len() == 0 ||
			strings.Contains(diag.String(), "load configuration") {
			t.Fatal("invalid input did not stop before configuration")
		}
		assertSafe(t, diag.String())
	}
	for _, args := range [][]string{{"-h"}, {"--help"}} {
		var out, diag bytes.Buffer
		if execute(context.Background(), args, &out, &diag) != 0 || out.String() != usage || diag.Len() != 0 {
			t.Fatal("help loaded configuration or returned incorrect output")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, diag bytes.Buffer
	if execute(ctx, []string{"-query", testSecret}, &out, &diag) != 1 || out.Len() != 0 ||
		!strings.Contains(diag.String(), "canceled") {
		t.Fatal("canceled input reached configuration")
	}
	if connections.Load() != 0 || f.calls.Load() != 0 {
		t.Fatal("preflight connected to database or model")
	}
}

func TestTotalBudgetIncludesDatabaseOpen(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	// 接受连接但不回复 PostgreSQL 握手，确定性阻塞在 Open 而非查询或模型阶段。
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Error("close stalled database connection failed")
			}
		}()
		close(entered)
		<-release
	}()
	t.Cleanup(func() {
		close(release)
		if err := listener.Close(); err != nil {
			t.Error("close stalled database listener failed")
		}
		<-done
	})
	f := newFake(t, "")
	isolateConfig(t, "postgres://"+listener.Addr().String()+"/unused?sslmode=disable", f.server.URL)
	t.Setenv("AGENT_ACCESS_TOKEN", "synthetic-token")
	t.Setenv("AUTH_JWT_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32))))
	t.Setenv("DOCUMENT_SEARCH_TIMEOUT", "200ms")
	t.Setenv("DATABASE_TIMEOUT", "5s")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	var out, diag bytes.Buffer
	if execute(ctx, []string{"-query", testSecret}, &out, &diag) != 1 || out.Len() != 0 ||
		!strings.Contains(diag.String(), "open database: timed out") || f.calls.Load() != 0 ||
		time.Since(start) > 2*time.Second {
		t.Fatal("database open did not honor the CLI total budget")
	}
	select {
	case <-entered:
	default:
		t.Fatal("timeout probe never reached the database handshake")
	}
	assertSafe(t, diag.String())
}

type failingWriter struct {
	short bool
	calls int
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.short {
		return len(p) - 1, nil
	}
	return 0, errors.New(testSecret)
}

func TestResultEncoding(t *testing.T) {
	for _, hits := range [][]store.DocumentSearchHit{nil, {}} {
		var out bytes.Buffer
		if err := writeResults(context.Background(), &out, hits); err != nil || out.String() != "{\"hits\":[]}\n" {
			t.Fatal("empty results must encode as an array")
		}
	}
	hit := store.DocumentSearchHit{
		DocumentID: "doc", VersionID: testDigest, Sequence: 2, HeadingPath: []string{"标题", "二级"},
		StartByte: 13, EndByte: 15, StartLine: 3, EndLine: 4,
		Content: testSecret + "\n\"<>&" + strings.Repeat("中", 1200), Distance: 0.25,
	}
	var out bytes.Buffer
	if err := writeResults(context.Background(), &out, []store.DocumentSearchHit{hit}); err != nil {
		t.Fatal(err)
	}
	var decoded map[string][]map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || len(decoded) != 1 || len(decoded["hits"]) != 1 {
		t.Fatal("invalid JSON envelope")
	}
	want := map[string]any{
		"document_id": hit.DocumentID, "version_id": hit.VersionID, "sequence": float64(2),
		"heading_path": []any{"标题", "二级"}, "start_byte": float64(13), "end_byte": float64(15),
		"start_line": float64(3), "end_line": float64(4), "content": hit.Content, "distance": 0.25,
	}
	if !reflect.DeepEqual(decoded["hits"][0], want) {
		t.Fatal("result fields, full content or JSON escaping changed")
	}
	out.Reset()
	withoutHeading := hit
	withoutHeading.HeadingPath = nil
	if err := writeResults(context.Background(), &out, []store.DocumentSearchHit{withoutHeading}); err != nil ||
		!bytes.Contains(out.Bytes(), []byte(`"heading_path":[]`)) {
		t.Fatal("missing heading path must encode as an empty array")
	}
	// 正常行后出现不可编码值也不能先写出前面的命中。
	for _, distance := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		bad := hit
		bad.Distance = distance
		out.Reset()
		err := writeResults(context.Background(), &out, []store.DocumentSearchHit{hit, bad})
		if err == nil || out.Len() != 0 || !strings.Contains(err.Error(), "encode search results") {
			t.Fatal("encoding failure returned partial JSON")
		}
		assertSafe(t, err.Error())
	}
}

func TestOutputAndErrorCategories(t *testing.T) {
	for _, short := range []bool{false, true} {
		w := &failingWriter{short: short}
		err := writeResults(context.Background(), w, nil)
		if err == nil || w.calls != 1 || (short && !errors.Is(err, io.ErrShortWrite)) {
			t.Fatal("output failure ignored or retried")
		}
		assertSafe(t, fmt.Sprintf("%v %+v %#v", err, err, err))
		var diag bytes.Buffer
		if execute(context.Background(), []string{"-h"}, &failingWriter{short: short}, &diag) != 1 {
			t.Fatal("help output failure ignored")
		}
		assertSafe(t, diag.String())
	}
	if execute(context.Background(), nil, io.Discard, &failingWriter{}) != 1 {
		t.Fatal("stderr failure returned success")
	}
	if err := run(nil, nil, io.Discard); !errors.Is(err, document.ErrSearchContext) {
		t.Fatal("nil context accepted")
	}
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{context.Canceled, "canceled"}, {context.DeadlineExceeded, "timed out"},
		{document.ErrSearchConfig, "incompatible search configuration"},
		{document.ErrSearchContext, "context is required"},
		{document.ErrInvalidSearchQuery, "invalid query"},
		{document.ErrInvalidSearchLimit, "invalid limit"},
		{document.ErrInvalidSearchTenant, "invalid tenant"},
		{document.ErrEmbeddingBatch, "invalid embedding batch"},
		{store.ErrInvalidInput, "invalid input"},
		{&pgconn.PgError{Code: "42P01", Message: testSecret}, "database schema is not ready"},
		{&pgconn.PgError{Code: "42501", Message: testSecret}, "database operation failed"},
		{&embedding.Error{Code: embedding.CodeRateLimited}, "EMBEDDING_RATE_LIMITED"},
		{&embedding.Error{Code: embedding.Code(testSecret)}, "operation failed"},
	} {
		err := commandError("search documents", errors.Join(tc.cause, errors.New(testSecret)))
		if !errors.Is(err, tc.cause) || !strings.Contains(err.Error(), tc.want) {
			t.Fatal("error classification or original cause lost")
		}
		assertSafe(t, fmt.Sprintf("%v %+v %#v", err, err, err))
	}
	modelErr := &embedding.Error{Code: embedding.CodeAuth}
	var got *embedding.Error
	if !errors.As(commandError("search documents", modelErr), &got) || got != modelErr {
		t.Fatal("model error cause lost")
	}
}

type fakeModel struct {
	server  *httptest.Server
	calls   atomic.Int32
	embeds  atomic.Int32
	entered chan struct{}
}

func newFake(t *testing.T, mode string) *fakeModel {
	t.Helper()
	f := &fakeModel{entered: make(chan struct{}, 1)}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			digest := testDigest
			if mode == "digest" {
				digest = strings.Repeat("a", 64)
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]string{
				"name": "bge-m3:latest", "digest": digest,
			}}}); err != nil && r.Context().Err() == nil {
				t.Error("write fake tags failed")
			}
		case "/api/embed":
			f.embeds.Add(1)
			var request struct {
				Model    string   `json:"model"`
				Input    []string `json:"input"`
				Truncate *bool    `json:"truncate"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				request.Model != "bge-m3:latest" || request.Truncate == nil || *request.Truncate ||
				!reflect.DeepEqual(request.Input, []string{testSecret}) {
				t.Error("CLI changed the query, called another model or sent multiple inputs")
				w.WriteHeader(400)
				return
			}
			if mode == "block" {
				select {
				case f.entered <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
				case <-time.After(20 * time.Second):
					t.Error("blocked model request was not canceled")
				}
				return
			}
			if mode == "rate" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, testSecret)
				return
			}
			vector := make([]float32, 1024)
			vector[0] = 1
			if err := json.NewEncoder(w).Encode(map[string]any{
				"model": "bge-m3:latest", "embeddings": [][]float32{vector},
			}); err != nil && r.Context().Err() == nil {
				t.Error("write fake embedding failed")
			}
		default:
			t.Error("unexpected endpoint, possibly a dialogue model call")
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}
