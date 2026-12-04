package document

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

func testSearcher(t *testing.T, st *store.Store, cfg embedding.Config, timeout time.Duration) *Searcher {
	t.Helper()
	s, err := NewSearcher(st, cfg, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertSearchFailed(t *testing.T, hits []store.DocumentSearchHit, err, want error) {
	t.Helper()
	if hits != nil || err == nil || (want != nil && !errors.Is(err, want)) {
		t.Fatalf("expected nil hits and classified error, count=%d err=%v", len(hits), err)
	}
	for _, value := range []string{fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
		if strings.Contains(value, "private-") || strings.Contains(value, "postgres://") {
			t.Fatal("search error leaked sensitive data")
		}
	}
}

func TestSearchConstructor(t *testing.T) {
	f := newImportHTTPFake(t, importFakeOptions{})
	for _, field := range []string{"store", "timeout", "negative timeout", "model", "digest", "dimensions", "url", "batch timeout"} {
		t.Run(field, func(t *testing.T) {
			cfg := f.config()
			st, timeout := &store.Store{}, time.Minute
			switch field {
			case "store":
				st = nil
			case "timeout":
				timeout = 0
			case "negative timeout":
				timeout = -time.Second
			case "model":
				cfg.Model = "private-model"
			case "digest":
				cfg.Digest = strings.Repeat("a", 64)
			case "dimensions":
				cfg.Dimensions = 768
			case "url":
				cfg.BaseURL = "https://private-url"
			case "batch timeout":
				cfg.Timeout = 0
			}
			s, err := NewSearcher(st, cfg, timeout)
			if s != nil || err == nil {
				t.Fatal("invalid search configuration accepted")
			}
			assertSearchFailed(t, nil, err, nil)
			if field != "url" && field != "batch timeout" && !errors.Is(err, ErrSearchConfig) {
				t.Fatal("search configuration classification lost")
			}
		})
	}
	cfg := f.config()
	cfg.Model = " " + cfg.Model + " "
	cfg.Digest = " " + strings.ToUpper(cfg.Digest) + " "
	testSearcher(t, &store.Store{}, cfg, time.Minute)
	if f.tags.Load() != 0 || f.calls.Load() != 0 {
		t.Fatal("constructor contacted model")
	}
}

func TestSearchQueryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"one character", "问", "问"},
		{"unicode maximum", strings.Repeat("问", 200), strings.Repeat("问", 200)},
		{"trim only edges", "\u3000 \nprivate-a \n b\t", "private-a \n b"},
		{"raw maximum", strings.Repeat(" ", 8191) + "x", "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeSearchQuery(tc.input)
			if err != nil || got != tc.want {
				t.Fatal("query normalization or valid boundary rejected")
			}
		})
	}
	for _, limit := range []int{1, 20} {
		if err := ValidateSearchLimit(limit); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSearchValidationBeforeIO(t *testing.T) {
	f := newImportHTTPFake(t, importFakeOptions{})
	s := testSearcher(t, &store.Store{}, f.config(), time.Minute)
	for _, tc := range []struct {
		name, tenant, query string
		limit               int
		want                error
	}{
		{"blank query", "local", " \n\u3000", 1, ErrInvalidSearchQuery},
		{"empty query", "local", "", 1, ErrInvalidSearchQuery},
		{"invalid UTF8", "local", "private-\xff", 1, ErrInvalidSearchQuery},
		{"NUL", "local", "private-\x00", 1, ErrInvalidSearchQuery},
		{"rune limit", "local", strings.Repeat("问", 201), 1, ErrInvalidSearchQuery},
		{"raw byte limit", "local", strings.Repeat(" ", 8192) + "x", 1, ErrInvalidSearchQuery},
		{"blank tenant", "\u3000", "private-query", 1, ErrInvalidSearchTenant},
		{"NUL tenant", "private-\x00", "private-query", 1, ErrInvalidSearchTenant},
		{"UTF8 tenant", "private-\xff", "private-query", 1, ErrInvalidSearchTenant},
		{"zero limit", "local", "private-query", 0, ErrInvalidSearchLimit},
		{"negative limit", "local", "private-query", -1, ErrInvalidSearchLimit},
		{"large limit", "local", "private-query", 21, ErrInvalidSearchLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits, err := s.Search(context.Background(), tc.tenant, tc.query, tc.limit)
			assertSearchFailed(t, hits, err, tc.want)
		})
	}
	hits, err := s.Search(nil, "local", "private-query", 1)
	assertSearchFailed(t, hits, err, ErrSearchContext)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hits, err = s.Search(ctx, "local", "private-query", 1)
	assertSearchFailed(t, hits, err, context.Canceled)
	ctx, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	hits, err = s.Search(ctx, "local", "private-query", 1)
	assertSearchFailed(t, hits, err, context.DeadlineExceeded)
	if f.tags.Load() != 0 || f.calls.Load() != 0 {
		t.Fatal("invalid request contacted model")
	}
}

func TestSearchModelFailureBeforeStore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opt   importFakeOptions
		code  embedding.Code
		calls int32
	}{
		{"digest", importFakeOptions{badDigestAt: 1}, embedding.CodeModelMismatch, 0},
		{"upstream", importFakeOptions{failAt: 1}, embedding.CodeUpstream, 1},
		{"model", importFakeOptions{malformed: "model"}, embedding.CodeInvalidResponse, 1},
		{"count", importFakeOptions{malformed: "count"}, embedding.CodeInvalidResponse, 1},
		{"dimension", importFakeOptions{malformed: "dimension"}, embedding.CodeInvalidResponse, 1},
		{"zero", importFakeOptions{malformed: "zero"}, embedding.CodeInvalidResponse, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportHTTPFake(t, tc.opt)
			s := testSearcher(t, &store.Store{}, f.config(), time.Minute)
			hits, err := s.Search(context.Background(), "local", "private-query", 5)
			assertSearchFailed(t, hits, err, nil)
			var modelErr *embedding.Error
			if !errors.As(err, &modelErr) || modelErr.Code != tc.code || f.tags.Load() != 1 || f.calls.Load() != tc.calls {
				t.Fatal("lost model error or retried failed request")
			}
		})
	}
}

func TestSearchSingleTrimmedInput(t *testing.T) {
	f := newImportHTTPFake(t, importFakeOptions{})
	s := testSearcher(t, &store.Store{}, f.config(), time.Minute)
	hits, err := s.Search(context.Background(), "local", "\u3000private-query \n with space\t", 1)
	// 未打开的 Store 是最后一道失败探针，证明已完成模型调用且没有伪造空候选。
	assertSearchFailed(t, hits, err, nil)
	var failure *searchError
	if !errors.As(err, &failure) || failure.op != "search document chunks" {
		t.Fatal("search did not reach store")
	}
	if f.tags.Load() != 1 || f.calls.Load() != 1 ||
		!reflect.DeepEqual(f.captured(), [][]string{{"private-query \n with space"}}) {
		t.Fatal("query input was split, prefixed, truncated or retried")
	}
}

func TestSearchSharedEmbeddingBatchValidation(t *testing.T) {
	makeBatch := func() embedding.Batch {
		return embedding.Batch{
			Model: embeddingModel, Digest: embeddingDigest, Dimensions: embeddingDimensions,
			Vectors: [][]float32{importTestVector("query")},
		}
	}
	if err := validateEmbeddingBatch(makeBatch(), 1); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"model", "digest", "dimensions", "count", "vector length"} {
		t.Run(field, func(t *testing.T) {
			b := makeBatch()
			switch field {
			case "model":
				b.Model = "private-model"
			case "digest":
				b.Digest = strings.Repeat("b", 64)
			case "dimensions":
				b.Dimensions = 768
			case "count":
				b.Vectors = nil
			case "vector length":
				b.Vectors[0] = b.Vectors[0][:3]
			}
			if err := validateEmbeddingBatch(b, 1); !errors.Is(err, ErrEmbeddingBatch) {
				t.Fatal("batch identity or shape mismatch accepted")
			}
		})
	}
}

func TestSearchCancellationDuringEmbedding(t *testing.T) {
	for _, mode := range []string{"cancel", "total", "caller", "embedding"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			total, batch := 10*time.Second, 5*time.Second
			switch mode {
			case "total":
				total = time.Second
			case "caller":
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, time.Second)
				defer stop()
			case "embedding":
				batch = time.Second
			}
			f := newImportHTTPFake(t, importFakeOptions{beforeReply: func(_ int, r *http.Request) {
				if mode == "cancel" {
					cancel()
				}
				<-r.Context().Done()
			}})
			cfg := f.config()
			cfg.Timeout = batch
			s := testSearcher(t, &store.Store{}, cfg, total)
			start := time.Now()
			hits, err := s.Search(ctx, "local", "private-query", 1)
			want, code := error(context.DeadlineExceeded), embedding.CodeTimeout
			if mode == "cancel" {
				want, code = context.Canceled, embedding.CodeCanceled
			}
			assertSearchFailed(t, hits, err, want)
			var modelErr *embedding.Error
			if !errors.As(err, &modelErr) || modelErr.Code != code ||
				f.tags.Load() != 1 || f.calls.Load() != 1 || time.Since(start) > 3*time.Second {
				t.Fatal("search ignored cancellation or the shorter embedding budget")
			}
		})
	}
}

func TestSearchErrorPreservesCause(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, store.ErrInvalidInput, ErrEmbeddingBatch} {
		err := searchFailure("search document chunks", errors.Join(cause, errors.New("private-query postgres://private-dsn")))
		assertSearchFailed(t, nil, err, cause)
	}
}
