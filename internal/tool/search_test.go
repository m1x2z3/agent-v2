package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

const searchTestDigest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"

// searchFake 只替代 HTTP 供应商；工具、Searcher、Embedding 客户端均使用生产实现。
type searchFake struct {
	server *httptest.Server
	tags   atomic.Int32
	embeds atomic.Int32
	mu     sync.Mutex
	inputs [][]string
}

func newSearchFake(t *testing.T, respond func(http.ResponseWriter, *http.Request)) *searchFake {
	t.Helper()
	f := &searchFake{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			f.tags.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":[{"name":"bge-m3:latest","digest":%q}]}`, searchTestDigest)
		case "/api/embed":
			f.embeds.Add(1)
			var body struct {
				Model    string   `json:"model"`
				Input    []string `json:"input"`
				Truncate bool     `json:"truncate"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "bge-m3:latest" || body.Truncate {
				t.Error("unexpected embedding request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.inputs = append(f.inputs, body.Input)
			f.mu.Unlock()
			if respond != nil {
				respond(w, r)
				return
			}
			vectors := make([][]float32, len(body.Input))
			for i := range vectors {
				vectors[i] = make([]float32, 1024)
				vectors[i][0] = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": body.Model, "embeddings": vectors})
		default:
			t.Error("unexpected embedding path")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *searchFake) config() embedding.Config {
	return embedding.Config{
		BaseURL: f.server.URL, Model: "bge-m3:latest", Digest: searchTestDigest,
		Dimensions: 1024, Timeout: 10 * time.Second,
	}
}

func searchTestExecutor(t *testing.T, st *store.Store, f *searchFake, timeout time.Duration) *Executor {
	t.Helper()
	if st == nil {
		// 未打开的 Store 仅用于参数/模型故障测试；到达数据库阶段必须失败而非空成功。
		st = &store.Store{}
	}
	if os.Getenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST") == "" {
		t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST",
			`[{"tenant_id":"local","document_id":"doc-1","version_id":"`+strings.Repeat("a", 64)+`"}]`)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	s, err := document.NewSearcherWithModelAccess(st, f.config(), timeout, cfg.DocumentModelAccessAllowlist)
	if err != nil {
		t.Fatal(err)
	}
	return NewExecutor(s, testRechecker{}, nil, nil, nil)
}

func TestSearchRejectsInvalidArgumentsBeforeIO(t *testing.T) {
	f := newSearchFake(t, nil)
	executor := searchTestExecutor(t, nil, f, time.Minute)
	for _, raw := range []string{
		"", "null", "[]", `"private-query"`, "42", "   ", "{} {}",
		`{}`, `{"query":null}`, `{"query":""}`, `{"query":" "}`, `{"query":42}`,
		`{"query":"x","query":"y"}`, `{"Query":"x"}`, `{"query":"x","QUERY":"y"}`,
		`{"query":"x","tenant_id":"other"}`, `{"query":"x","limit":20}`,
		`{"query":"x","private-field":"private-value"}`, `{"query":"private-\u0000"}`,
		"{\"query\":\"private-\xff\"}", `{"query":"` + strings.Repeat("问", 201) + `"}`,
		`{"query":"x"}` + strings.Repeat(" ", maxArgumentBytes),
		strings.Repeat(`{"a":`, 40) + "1" + strings.Repeat("}", 40),
		`{"query":}`, `{"query":"x"} trailing`,
	} {
		result, err := executor.Invoke(authedContext(), NameSearchProjectDocs, json.RawMessage(raw))
		requireToolError(t, err, ErrInvalidArguments)
		if result.Output != nil || strings.Contains(err.Error(), "private-") {
			t.Fatal("invalid search returned output or leaked an argument")
		}
	}
	if f.tags.Load() != 0 || f.embeds.Load() != 0 {
		t.Fatal("invalid search performed external IO")
	}
}

func TestSearchValidBoundariesReachStore(t *testing.T) {
	for _, query := range []string{" \t问\u3000", strings.Repeat("问", 200)} {
		f := newSearchFake(t, nil)
		executor := searchTestExecutor(t, nil, f, time.Minute)
		raw, _ := json.Marshal(searchArguments{Query: query})
		// 参数总字节数恰好达到上限，尾部 JSON 空白合法。
		raw = append(raw, []byte(strings.Repeat(" ", maxArgumentBytes-len(raw)))...)
		result, err := executor.Invoke(authedContext(), NameSearchProjectDocs, raw)
		requireToolError(t, err, ErrToolFailed)
		var modelErr *embedding.Error
		if errors.As(err, &modelErr) || result.Output != nil {
			t.Fatal("expected failure at the unopened store")
		}
		f.mu.Lock()
		matches := reflect.DeepEqual(f.inputs, [][]string{{strings.TrimSpace(query)}})
		f.mu.Unlock()
		if !matches || f.tags.Load() != 1 || f.embeds.Load() != 1 {
			t.Fatal("query was altered, split or retried")
		}
	}
}

func TestSearchFailuresPreserveClassification(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		f := newSearchFake(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("private-supplier-body"))
		})
		executor := searchTestExecutor(t, nil, f, time.Minute)
		result, err := executor.Invoke(authedContext(), NameSearchProjectDocs, json.RawMessage(`{"query":"private-query"}`))
		requireToolError(t, err, ErrToolFailed)
		var modelErr *embedding.Error
		if !errors.As(err, &modelErr) || modelErr.HTTPStatus != status || result.Output != nil ||
			f.tags.Load() != 1 || f.embeds.Load() != 1 {
			t.Fatal("search retried, hid its error or returned a fallback")
		}
		for _, text := range []string{fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
			if strings.Contains(text, "private-") {
				t.Fatal("search error leaked sensitive data")
			}
		}
	}
	cause := errors.Join(context.DeadlineExceeded, errors.New("private-content postgres://private-dsn"))
	err := &searchToolError{cause: cause}
	requireToolError(t, err, ErrToolFailed)
	requireToolError(t, err, context.DeadlineExceeded)
	if strings.Contains(fmt.Sprintf("%#v", err), "private-") {
		t.Fatal("formatted wrapper leaked cause")
	}
}

func TestSearchCancellationAndBudget(t *testing.T) {
	for _, mode := range []string{"before", "cancel", "parent", "searcher"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(authedContext())
			defer cancel()
			total := 10 * time.Second
			if mode == "before" {
				cancel()
			}
			if mode == "parent" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			if mode == "searcher" {
				total = 100 * time.Millisecond
			}
			f := newSearchFake(t, func(_ http.ResponseWriter, r *http.Request) {
				if mode == "cancel" {
					cancel()
				}
				<-r.Context().Done()
			})
			executor := searchTestExecutor(t, nil, f, total)
			result, err := executor.Invoke(ctx, NameSearchProjectDocs, json.RawMessage(`{"query":"x"}`))
			want := error(context.Canceled)
			if mode == "parent" || mode == "searcher" {
				want = context.DeadlineExceeded
			}
			requireToolError(t, err, want)
			if mode != "before" {
				requireToolError(t, err, ErrToolFailed)
			}
			if result.Output != nil {
				t.Fatal("canceled search returned partial results")
			}
			if mode == "before" && (f.tags.Load() != 0 || f.embeds.Load() != 0) {
				t.Fatal("canceled request contacted embedding")
			}
		})
	}
}

func TestSearchIsNotLimitedToTwoSeconds(t *testing.T) {
	f := newSearchFake(t, func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(toolTimeout + 100*time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	})
	executor := searchTestExecutor(t, nil, f, 10*time.Second)
	_, err := executor.Invoke(authedContext(), NameSearchProjectDocs, json.RawMessage(`{"query":"x"}`))
	var modelErr *embedding.Error
	if !errors.Is(err, ErrToolFailed) || !errors.As(err, &modelErr) ||
		modelErr.HTTPStatus != http.StatusServiceUnavailable || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("search inherited the time tool's two-second budget")
	}
}

func testHit(content string) store.DocumentSearchHit {
	return store.DocumentSearchHit{
		DocumentID: "doc-a", VersionID: strings.Repeat("a", 64), Sequence: 2,
		HeadingPath: []string{"标题", "小节"}, StartByte: 40, EndByte: 40 + len(content),
		StartLine: 3, EndLine: 4, Content: content, Distance: 0.125,
	}
}

func TestSearchOutputPreservesFullHits(t *testing.T) {
	hits := []store.DocumentSearchHit{testHit("第一行\n原样保留 <>&\" \n")}
	encoded, err := encodeSearchOutput(hits)
	if err != nil {
		t.Fatal(err)
	}
	var out SearchOutput
	if json.Unmarshal(encoded, &out) != nil || len(out.Documents) != 1 || out.Truncated {
		t.Fatal("unexpected search output")
	}
	want := DocumentHit{
		DocumentID: hits[0].DocumentID, VersionID: hits[0].VersionID, Sequence: 2,
		HeadingPath: []string{"标题", "小节"}, StartByte: 40, EndByte: hits[0].EndByte,
		StartLine: 3, EndLine: 4, Content: hits[0].Content, Distance: 0.125,
	}
	if !reflect.DeepEqual(out.Documents[0], want) {
		t.Fatal("search lost content or provenance")
	}
	hits[0].HeadingPath[0] = "changed"
	if strings.Contains(string(encoded), "changed") {
		t.Fatal("source mutation changed encoded result")
	}
	for _, empty := range [][]store.DocumentSearchHit{nil, {}} {
		encoded, err := encodeSearchOutput(empty)
		if err != nil || string(encoded) != `{"documents":[],"truncated":false}` {
			t.Fatal("empty result is not a non-nil JSON array")
		}
	}
}

func TestSearchOutputByteBudget(t *testing.T) {
	hits := []store.DocumentSearchHit{
		testHit(strings.Repeat("<", 4096)),
		testHit(strings.Repeat(">", 4096)),
		testHit(strings.Repeat("&", 4096)),
	}
	before, _ := json.Marshal(hits)
	encoded, err := encodeSearchOutput(hits)
	var out SearchOutput
	if err != nil || len(encoded) > maxSearchOutputBytes || json.Unmarshal(encoded, &out) != nil ||
		!out.Truncated || len(out.Documents) != 1 || out.Documents[0].Content != hits[0].Content {
		t.Fatal("budget must account for JSON escaping and remove whole trailing hits")
	}
	after, _ := json.Marshal(hits)
	if string(before) != string(after) {
		t.Fatal("budget processing mutated its input")
	}
	// 最后一条巨大时只删除末尾，前两条来源和顺序必须不变。
	hits = []store.DocumentSearchHit{testHit("first"), testHit("second"), testHit(strings.Repeat("<", 10000))}
	encoded, err = encodeSearchOutput(hits)
	if err != nil || json.Unmarshal(encoded, &out) != nil || len(out.Documents) != 2 ||
		out.Documents[0].Content != "first" || out.Documents[1].Content != "second" || !out.Truncated {
		t.Fatal("trailing removal changed result order")
	}
	// 精确边界用普通 ASCII 填满，避免把字符数当作编码后字节数。
	one := testHit("")
	base, _ := encodeSearchOutput([]store.DocumentSearchHit{one})
	one.Content = strings.Repeat("x", maxSearchOutputBytes-len(base))
	encoded, err = encodeSearchOutput([]store.DocumentSearchHit{one})
	if err != nil || len(encoded) != maxSearchOutputBytes {
		t.Fatal("exactly 32 KiB must fit")
	}
	one.Content += "x"
	_, err = encodeSearchOutput([]store.DocumentSearchHit{one})
	requireToolError(t, err, ErrToolFailed)
	// 裁掉末尾后 true 比 false 少一个字节，此时恰好满足完整输出预算。
	encoded, err = encodeSearchOutput([]store.DocumentSearchHit{one, testHit("smaller")})
	if err != nil || len(encoded) != maxSearchOutputBytes || json.Unmarshal(encoded, &out) != nil ||
		len(out.Documents) != 1 || !out.Truncated || out.Documents[0].Content != one.Content {
		t.Fatal("truncated flag must be included in the serialized boundary")
	}
	one.Content += "x"
	encoded, err = encodeSearchOutput([]store.DocumentSearchHit{one, testHit("smaller")})
	requireToolError(t, err, ErrToolFailed)
	if encoded != nil {
		t.Fatal("oversized first hit must not return a smaller trailing hit or partial JSON")
	}
	one = testHit("small")
	one.HeadingPath = []string{strings.Repeat("<", 6000)}
	_, err = encodeSearchOutput([]store.DocumentSearchHit{one})
	requireToolError(t, err, ErrToolFailed)
	for _, distance := range []float64{math.NaN(), math.Inf(1)} {
		one = testHit("small")
		one.Distance = distance
		_, err = encodeSearchOutput([]store.DocumentSearchHit{one})
		requireToolError(t, err, ErrToolFailed)
	}
}
