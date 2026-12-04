package document

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

// 使用真实客户端和确定性 HTTP 服务，不用接口 Fake 绕过协议校验。
type importHTTPFake struct {
	server *httptest.Server
	tags   atomic.Int32
	calls  atomic.Int32
	mu     sync.Mutex
	inputs [][]string
}

type importFakeOptions struct {
	badDigestAt int
	failAt      int
	malformed   string
	beforeReply func(int, *http.Request)
}

func newImportHTTPFake(t *testing.T, opt importFakeOptions) *importHTTPFake {
	t.Helper()
	f := &importHTTPFake{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/tags" && r.Method == http.MethodGet {
			digest := embeddingDigest
			if int(f.tags.Add(1)) == opt.badDigestAt {
				digest = strings.Repeat("a", 64)
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]string{
				"name": embeddingModel, "digest": digest,
			}}}); err != nil && r.Context().Err() == nil {
				t.Error("write fake model list failed")
			}
			return
		}
		if r.URL.Path != "/api/embed" || r.Method != http.MethodPost {
			t.Error("unexpected fake request")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Model    string   `json:"model"`
			Input    []string `json:"input"`
			Truncate *bool    `json:"truncate"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error("decode fake request failed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Model != embeddingModel || request.Truncate == nil || *request.Truncate {
			t.Error("model or truncation contract changed")
		}
		total := 0
		for _, input := range request.Input {
			total += len(input)
		}
		if len(request.Input) == 0 || len(request.Input) > 16 || total > 64<<10 {
			t.Error("batch exceeded request limits")
		}
		call := int(f.calls.Add(1))
		f.mu.Lock()
		f.inputs = append(f.inputs, request.Input)
		f.mu.Unlock()
		if opt.beforeReply != nil {
			opt.beforeReply(call, r)
		}
		if r.Context().Err() != nil {
			return
		}
		if call == opt.failAt {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("private-upstream-body"))
			return
		}
		vectors := make([][]float32, len(request.Input))
		for n, input := range request.Input {
			vectors[n] = importTestVector(input)
		}
		model := embeddingModel
		switch opt.malformed {
		case "model":
			model = "private-wrong-model"
		case "count":
			vectors = vectors[:len(vectors)-1]
		case "dimension":
			vectors[0] = vectors[0][:2]
		case "zero":
			vectors[0] = make([]float32, embeddingDimensions)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"model": model, "embeddings": vectors}); err != nil && r.Context().Err() == nil {
			t.Error("write fake embeddings failed")
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *importHTTPFake) config() embedding.Config {
	return embedding.Config{
		BaseURL: f.server.URL, Model: embeddingModel, Digest: embeddingDigest,
		Dimensions: embeddingDimensions, Timeout: 5 * time.Second,
	}
}

func (f *importHTTPFake) captured() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := make([][]string, len(f.inputs))
	for n := range f.inputs {
		result[n] = append([]string(nil), f.inputs[n]...)
	}
	return result
}

// 输入内容决定向量值，让乱序或错配能够被持久化断言识别。
func importTestVector(input string) []float32 {
	vector := make([]float32, embeddingDimensions)
	vector[0] = 1
	for n, b := range []byte(input) {
		vector[1+n%(embeddingDimensions-1)] += float32(b)
	}
	return vector
}

func importTestSource(count int) string {
	var b strings.Builder
	for n := 0; n < count; n++ {
		header := fmt.Sprintf("# Heading %02d\n", n)
		b.WriteString(header)
		b.WriteString(strings.Repeat("x", MaxChunkBytes-len(header)-1))
		b.WriteByte('\n')
	}
	return b.String()
}

func testImporter(t *testing.T, st *store.Store, cfg embedding.Config, timeout time.Duration) *Importer {
	t.Helper()
	i, err := NewImporter(st, cfg, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func TestImportConstructor(t *testing.T) {
	cfg := embedding.Config{
		BaseURL: "http://127.0.0.1:1", Model: embeddingModel, Digest: embeddingDigest,
		Dimensions: embeddingDimensions, Timeout: time.Second,
	}
	for _, field := range []string{"store", "timeout", "model", "digest", "dimensions", "url", "batch timeout"} {
		t.Run(field, func(t *testing.T) {
			c := cfg
			st, timeout := &store.Store{}, time.Minute
			switch field {
			case "store":
				st = nil
			case "timeout":
				timeout = 0
			case "model":
				c.Model = "private-model"
			case "digest":
				c.Digest = strings.Repeat("a", 64)
			case "dimensions":
				c.Dimensions = 768
			case "url":
				c.BaseURL = "https://private-url"
			case "batch timeout":
				c.Timeout = -time.Second
			}
			got, err := NewImporter(st, c, timeout)
			if got != nil || err == nil {
				t.Fatal("invalid configuration accepted")
			}
			assertImportErrorSafe(t, err)
		})
	}
	// 构造不能联网，允许客户端已有的首尾空白及摘要大小写归一化。
	cfg.Model = " " + cfg.Model + " "
	cfg.Digest = strings.ToUpper(cfg.Digest)
	testImporter(t, &store.Store{}, cfg, time.Minute)
}

func TestImportValidationBeforeIO(t *testing.T) {
	f := newImportHTTPFake(t, importFakeOptions{})
	i := testImporter(t, &store.Store{}, f.config(), time.Minute)
	for _, tc := range []struct {
		name, tenant, id, source, format string
		want                             error
	}{
		{"format", "local", "doc", "source", "html", ErrUnsupportedFormat},
		{"blank", "local", "doc", " \n", FormatText, ErrInvalidSource},
		{"nul", "local", "doc", "private-source\x00", FormatText, ErrInvalidSource},
		{"utf8", "local", "doc", "\xff", FormatText, ErrInvalidSource},
		{"size", "local", "doc", strings.Repeat("x", MaxSourceBytes+1), FormatText, ErrSourceTooLarge},
		{"tenant", "", "doc", "source", FormatText, store.ErrInvalidInput},
		{"tenant nul", "a\x00", "doc", "source", FormatText, store.ErrInvalidInput},
		{"id", "local", "../private-id", "source", FormatText, store.ErrInvalidInput},
		{"long id", "local", strings.Repeat("a", 129), "source", FormatText, store.ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := i.Import(context.Background(), tc.tenant, tc.id, tc.source, tc.format)
			assertImportFailed(t, got, err, tc.want)
		})
	}
	got, err := i.Import(nil, "local", "doc", "source", FormatText)
	assertImportFailed(t, got, err, ErrImportContext)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = i.Import(ctx, "local", "doc", "source", FormatText)
	assertImportFailed(t, got, err, context.Canceled)
	// 零 Store 会在查询时失败，仍然不能开始 Embedding。
	got, err = i.Import(context.Background(), "local", "doc", "source", FormatText)
	assertImportFailed(t, got, err, nil)
	if f.tags.Load() != 0 || f.calls.Load() != 0 {
		t.Fatal("invalid input or unavailable store contacted model")
	}
}

func TestImportEmbeddingBatches(t *testing.T) {
	for _, count := range []int{1, 16, 17, 33} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f := newImportHTTPFake(t, importFakeOptions{})
			i := testImporter(t, &store.Store{}, f.config(), time.Minute)
			chunks, err := Split(importTestSource(count), FormatMarkdown)
			if err != nil || len(chunks) != count {
				t.Fatalf("split fixture: count=%d err=%v", len(chunks), err)
			}
			got, err := i.embedChunks(context.Background(), chunks)
			if err != nil || len(got) != count {
				t.Fatalf("embed: count=%d err=%v", len(got), err)
			}
			seen := f.captured()
			if len(seen) != (count+15)/16 || int(f.tags.Load()) != len(seen) {
				t.Fatal("wrong batch count or missing per-batch digest check")
			}
			pos := 0
			for _, batch := range seen {
				for _, input := range batch {
					c := chunks[pos]
					want := store.DocumentChunk{
						Sequence: c.Sequence, HeadingPath: c.HeadingPath,
						StartByte: c.StartByte, EndByte: c.EndByte, StartLine: c.StartLine, EndLine: c.EndLine,
						Content: c.Content, Embedding: importTestVector(c.Content),
					}
					if input != c.Content || !reflect.DeepEqual(got[pos], want) {
						t.Fatalf("chunk %d input, metadata or vector order changed", pos+1)
					}
					pos++
				}
			}
			if pos != count {
				t.Fatal("chunks missing")
			}
		})
	}
}

func TestImportEmbeddingFailureNoPartialResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opt   importFakeOptions
		code  embedding.Code
		calls int32
	}{
		{"second batch", importFakeOptions{failAt: 2}, embedding.CodeUpstream, 2},
		{"second digest", importFakeOptions{badDigestAt: 2}, embedding.CodeModelMismatch, 1},
		{"model", importFakeOptions{malformed: "model"}, embedding.CodeInvalidResponse, 1},
		{"count", importFakeOptions{malformed: "count"}, embedding.CodeInvalidResponse, 1},
		{"dimension", importFakeOptions{malformed: "dimension"}, embedding.CodeInvalidResponse, 1},
		{"zero", importFakeOptions{malformed: "zero"}, embedding.CodeInvalidResponse, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportHTTPFake(t, tc.opt)
			i := testImporter(t, &store.Store{}, f.config(), time.Minute)
			chunks, err := Split(importTestSource(33), FormatMarkdown)
			if err != nil {
				t.Fatal(err)
			}
			got, err := i.embedChunks(context.Background(), chunks)
			var modelErr *embedding.Error
			if got != nil || !errors.As(err, &modelErr) || modelErr.Code != tc.code {
				t.Fatalf("unexpected result/error: result length=%d error=%v", len(got), err)
			}
			assertImportErrorSafe(t, err)
			if f.calls.Load() != tc.calls {
				t.Fatal("unexpected retries or calls after failure")
			}
		})
	}
}

func TestImportErrorPreservesClassification(t *testing.T) {
	for _, cause := range []error{store.ErrDocumentConflict, store.ErrDocumentCommitUnknown, context.Canceled, context.DeadlineExceeded} {
		err := importFailure("publish version", errors.Join(cause, errors.New("private-source private-upstream-body")))
		if !errors.Is(err, cause) {
			t.Fatal("error classification lost")
		}
		assertImportErrorSafe(t, err)
	}
}

func assertImportErrorSafe(t *testing.T, err error) {
	t.Helper()
	for _, value := range []string{fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
		if strings.Contains(value, "private-") {
			t.Fatal("error leaked sensitive data")
		}
	}
}

func assertImportFailed(t *testing.T, got store.DocumentPublishResult, err, want error) {
	t.Helper()
	if got != (store.DocumentPublishResult{}) || err == nil || (want != nil && !errors.Is(err, want)) {
		t.Fatalf("expected empty result and classified failure, got %+v err=%v want=%v", got, err, want)
	}
	assertImportErrorSafe(t, err)
}
