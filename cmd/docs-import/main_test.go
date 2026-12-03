package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

const (
	testDigest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	testSecret = "private-cli-sensitive-value"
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
		"AGENT_REQUEST_TIMEOUT", "DOCUMENT_IMPORT_TIMEOUT", "DATABASE_TIMEOUT", "DATABASE_MAX_CONNS",
		"LLM_TIMEOUT"} {
		t.Setenv(key, "")
	}
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("EMBEDDING_BASE_URL", upstream)
	t.Setenv("EMBEDDING_MODEL", "bge-m3:latest")
	t.Setenv("EMBEDDING_MODEL_DIGEST", testDigest)
	t.Setenv("EMBEDDING_DIMENSIONS", "1024")
	t.Setenv("EMBEDDING_TIMEOUT", "5s")
	// 故意配置不可构造的对话客户端；该入口不应读取或调用它。
	t.Setenv("LLM_BASE_URL", "invalid-"+testSecret)
	t.Setenv("LLM_API_KEY", testSecret)
	t.Setenv("LLM_MODEL", testSecret)
}

func writeFixture(t *testing.T, name, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal("write test file failed")
	}
	return path
}

func assertSafe(t *testing.T, text string, extra ...string) {
	t.Helper()
	for _, marker := range append([]string{testSecret, "postgres://", "postgresql://"}, extra...) {
		if marker != "" && strings.Contains(text, marker) {
			t.Fatal("output leaked sensitive fixture data")
		}
	}
}

func TestArguments(t *testing.T) {
	for _, id := range []string{"A.b_0-9", strings.Repeat("a", 128)} {
		gotID, path, err := parseArguments([]string{"-id=" + id, "-file", "input.MD"})
		if err != nil || gotID != id || path != "input.MD" {
			t.Fatal("valid arguments rejected")
		}
	}
	for _, args := range [][]string{
		nil, {"-id"}, {"-file"}, {"-id", "doc"}, {"-file", "input.txt"},
		{"-id", "", "-file", "input.txt"}, {"-id", "doc", "-file", ""},
		{"-id", "中文", "-file", "input.txt"}, {"-id", "a/b", "-file", "input.txt"},
		{"-id", "a b", "-file", "input.txt"}, {"-id", strings.Repeat("a", 129), "-file", "input.txt"},
		{"-id", "doc", "-file", "input.txt", testSecret},
		{"-id", "doc", "-file", "input.txt", "-tenant", testSecret},
		{"-" + testSecret}, {"-id", "doc", "-id", "other", "-file", "input.txt"},
		{"-id", "doc", "-file", "input.txt", "-file", testSecret},
	} {
		_, _, err := parseArguments(args)
		if err == nil || errors.Is(err, flag.ErrHelp) {
			t.Fatal("invalid arguments accepted")
		}
		assertSafe(t, err.Error())
	}
}

func TestReadFile(t *testing.T) {
	for _, tc := range []struct{ name, source, format string }{
		{"input.md", "# 标题\r\n正文🙂\r\n", document.FormatMarkdown},
		{"input.MARKDOWN", "# 标题\r\n", document.FormatMarkdown},
		{"input.TXT", "# 原样保留\r\n", document.FormatText},
		{"limit.txt", strings.Repeat("x", document.MaxSourceBytes), document.FormatText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFixture(t, tc.name, tc.source)
			got, format, err := readFile(context.Background(), path)
			if err != nil || got != tc.source || format != tc.format {
				t.Fatal("source bytes, format or size boundary changed")
			}
		})
	}
	for _, tc := range []struct {
		name, source string
		want         error
	}{
		{"input.html", "source", document.ErrUnsupportedFormat},
		{"empty.txt", "", document.ErrInvalidSource},
		{"blank.txt", " \t\r\n\u3000", document.ErrInvalidSource},
		{"nul.txt", "private\x00" + testSecret, document.ErrInvalidSource},
		{"utf8.txt", "\xff" + testSecret, document.ErrInvalidSource},
		{"large.txt", strings.Repeat("x", document.MaxSourceBytes+1), document.ErrSourceTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFixture(t, tc.name, tc.source)
			got, format, err := readFile(context.Background(), path)
			if got != "" || format != "" || !errors.Is(err, tc.want) {
				t.Fatalf("invalid file accepted or misclassified: %v", err)
			}
			assertSafe(t, fmt.Sprintf("%#v", err), path)
		})
	}
}

func TestSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	regular := writeFixture(t, "source.txt", "source")
	for _, kind := range []string{"directory", "fifo", "socket", "symlink-fifo", "missing", "symlink-regular"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(dir, kind+".txt")
			switch kind {
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			case "socket":
				l, err := net.Listen("unix", path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := l.Close(); err != nil {
						t.Error(err)
					}
				})
			case "symlink-fifo":
				fifo := filepath.Join(dir, "target-fifo.txt")
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(fifo, path); err != nil {
					t.Fatal(err)
				}
			case "symlink-regular":
				if err := os.Symlink(regular, path); err != nil {
					t.Fatal(err)
				}
			}
			source, _, err := readFile(context.Background(), path)
			if kind == "symlink-regular" {
				if err != nil || source != "source" {
					t.Fatal("regular target rejected")
				}
			} else if err == nil || source != "" {
				t.Fatal("nonregular file accepted")
			} else {
				assertSafe(t, fmt.Sprintf("%+v %#v", err, err), path)
			}
		})
	}
}

type countingReader struct{ n int }

func (r *countingReader) Read(p []byte) (int, error) {
	for n := range p {
		p[n] = 'x'
	}
	r.n += len(p)
	return len(p), nil
}

type failedReader struct{}

func (failedReader) Read([]byte) (int, error) { return 0, errors.New(testSecret) }

func TestReadSourceBounded(t *testing.T) {
	r := &countingReader{}
	source, err := readSource(r)
	if source != "" || !errors.Is(err, document.ErrSourceTooLarge) || r.n != document.MaxSourceBytes+1 {
		t.Fatal("reader did not enforce max-plus-one independently of stat")
	}
	_, err = readSource(failedReader{})
	if err == nil {
		t.Fatal("read error swallowed")
	}
	assertSafe(t, fmt.Sprintf("%v %+v %#v", err, err, err))
}

// 真实监听器只统计意外连接；输入错误必须连数据库都不接触，而不只是模型零请求。
func connectionCounter(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	count := &atomic.Int32{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			if err := c.Close(); err != nil {
				t.Error("close unexpected connection failed")
			}
		}
	}()
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error("close counter failed")
		}
		<-done
	})
	return "postgres://" + l.Addr().String() + "/unused?sslmode=disable", count
}

func TestPreflightMakesNoConnections(t *testing.T) {
	dsn, connections := connectionCounter(t)
	f := newFake(t, "")
	isolateConfig(t, dsn, f.server.URL)
	t.Setenv("DATABASE_TIMEOUT", "100ms")
	// 若提前加载配置就会失败，用错误阶段断言检测顺序，而不是仅断言返回非 nil。
	if err := os.WriteFile(".env", []byte(`BROKEN="`+testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		args     []string
		canceled bool
	}{
		{"bad flags", []string{"-" + testSecret}, false},
		{"bad id", []string{"-id", "bad/id", "-file", "missing.txt"}, false},
		{"missing file", []string{"-id", "doc", "-file", filepath.Join(t.TempDir(), testSecret+".txt")}, false},
		{"invalid source", []string{"-id", "doc", "-file", writeFixture(t, "invalid.txt", "\x00"+testSecret)}, false},
		{"unsupported", []string{"-id", "doc", "-file", writeFixture(t, "bad.html", "source")}, false},
		{"canceled", []string{"-id", "doc", "-file", writeFixture(t, "valid.txt", "source")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			var out, diag bytes.Buffer
			if code := execute(ctx, tc.args, &out, &diag); code != 1 || out.Len() != 0 || diag.Len() == 0 {
				t.Fatal("preflight exit/output incorrect")
			}
			if strings.Contains(diag.String(), "load configuration") || connections.Load() != 0 || f.calls.Load() != 0 {
				t.Fatal("input failure did not precede configuration and networking")
			}
			assertSafe(t, diag.String())
		})
	}
	for _, args := range [][]string{{"-h"}, {"--help"}} {
		var out, diag bytes.Buffer
		if code := execute(context.Background(), args, &out, &diag); code != 0 || out.String() != usage || diag.Len() != 0 {
			t.Fatal("help failed or loaded configuration")
		}
	}
}

type failingWriter struct{ short bool }

func (w failingWriter) Write(p []byte) (int, error) {
	if w.short {
		return len(p) - 1, nil
	}
	return 0, errors.New(testSecret)
}

func TestOutputAndErrorCategories(t *testing.T) {
	for _, w := range []io.Writer{failingWriter{}, failingWriter{short: true}} {
		var diag bytes.Buffer
		if execute(context.Background(), []string{"-h"}, w, &diag) != 1 {
			t.Fatal("help output failure ignored")
		}
		assertSafe(t, diag.String())
	}
	if execute(context.Background(), nil, io.Discard, failingWriter{}) != 1 {
		t.Fatal("stderr failure returned success")
	}
	if err := run(nil, nil, io.Discard); err == nil {
		t.Fatal("nil context accepted")
	}
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{errors.Join(store.ErrDocumentCommitUnknown, context.DeadlineExceeded), "commit outcome unknown"},
		{errors.Join(store.ErrDocumentCommitUnknown, context.Canceled), "commit outcome unknown"},
		{store.ErrDocumentConflict, "document revision conflict"},
		{context.Canceled, "canceled"}, {context.DeadlineExceeded, "timed out"},
		{document.ErrCodeBlockTooLarge, "code block exceeds chunk limit"},
		{document.ErrTooManyChunks, "chunk count exceeds limit"},
		{document.ErrInvalidSource, "invalid source"},
		{document.ErrSourceTooLarge, "source exceeds size limit"},
		{document.ErrUnsupportedFormat, "unsupported format"},
		{document.ErrSourcePosition, "invalid source position"},
		{document.ErrImportConfig, "incompatible import configuration"},
		{document.ErrEmbeddingBatch, "invalid embedding batch"},
		{store.ErrDocumentRevisionLimit, "document revision limit reached"},
		{store.ErrDocumentVersionMissing, "document version data missing"},
		{store.ErrInvalidInput, "invalid input"},
		{&embedding.Error{Code: embedding.CodeRateLimited}, "EMBEDDING_RATE_LIMITED"},
		{&embedding.Error{Code: embedding.Code(testSecret)}, "operation failed"},
	} {
		cause := errors.Join(tc.cause, errors.New(testSecret))
		err := commandError("import document", cause)
		if !errors.Is(err, tc.cause) || !strings.Contains(err.Error(), tc.want) {
			t.Fatal("classification or original cause lost")
		}
		assertSafe(t, fmt.Sprintf("%v %+v %#v", err, err, err))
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
			if err := json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]string{"name": "bge-m3:latest", "digest": digest}}}); err != nil && r.Context().Err() == nil {
				t.Error("write fake tags failed")
			}
		case "/api/embed":
			call := f.embeds.Add(1)
			var request struct {
				Model    string   `json:"model"`
				Input    []string `json:"input"`
				Truncate *bool    `json:"truncate"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != "bge-m3:latest" || request.Truncate == nil || *request.Truncate {
				t.Error("unexpected model request")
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
			if mode == "rate" || (mode == "later failure" && call == 2) {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, testSecret)
				return
			}
			vectors := make([][]float32, len(request.Input))
			for n := range vectors {
				vectors[n] = make([]float32, 1024)
				vectors[n][0] = 1
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"model": "bge-m3:latest", "embeddings": vectors}); err != nil && r.Context().Err() == nil {
				t.Error("write fake embeddings failed")
			}
		default:
			t.Error("unexpected endpoint, possibly a dialogue model call")
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}
