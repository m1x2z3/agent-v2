package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func documentSearchParams() SearchDocumentChunksParams {
	vector := make([]float32, documentDimensions)
	vector[0] = 1
	return SearchDocumentChunksParams{
		TenantID: "tenant-a", Embedding: vector, EmbeddingModel: "bge-m3:latest",
		EmbeddingDigest: documentTestDigest, EmbeddingDimensions: documentDimensions, Limit: 5,
	}
}

func assertDocumentSearchError(t *testing.T, hits []DocumentSearchHit, err, want error) {
	t.Helper()
	if hits != nil || err == nil || (want != nil && !errors.Is(err, want)) {
		t.Fatalf("expected nil hits and classified error; got count=%d error=%v", len(hits), err)
	}
	for _, formatted := range []string{fmt.Sprint(err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
		if strings.Contains(formatted, "private-") || strings.Contains(formatted, "postgres://") {
			t.Fatal("search error leaked sensitive fixture data")
		}
	}
}

func TestDocumentSearchValidation(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		change      func(*SearchDocumentChunksParams)
	}{
		{"empty tenant", "tenant_id", func(p *SearchDocumentChunksParams) { p.TenantID = "" }},
		{"blank tenant", "tenant_id", func(p *SearchDocumentChunksParams) { p.TenantID = " \n\u3000" }},
		{"NUL tenant", "tenant_id", func(p *SearchDocumentChunksParams) { p.TenantID = "private-tenant\x00" }},
		{"UTF8 tenant", "tenant_id", func(p *SearchDocumentChunksParams) { p.TenantID = "private-tenant\xff" }},
		{"blank model", "embedding_model", func(p *SearchDocumentChunksParams) { p.EmbeddingModel = " \t" }},
		{"NUL model", "embedding_model", func(p *SearchDocumentChunksParams) { p.EmbeddingModel = "private-model\x00" }},
		{"UTF8 model", "embedding_model", func(p *SearchDocumentChunksParams) { p.EmbeddingModel = "\xffprivate-model" }},
		{"short digest", "embedding_digest", func(p *SearchDocumentChunksParams) { p.EmbeddingDigest = "private-digest" }},
		{"upper digest", "embedding_digest", func(p *SearchDocumentChunksParams) { p.EmbeddingDigest = strings.Repeat("A", 64) }},
		{"nonhex digest", "embedding_digest", func(p *SearchDocumentChunksParams) { p.EmbeddingDigest = strings.Repeat("g", 64) }},
		{"wrong dimensions", "embedding_dimensions", func(p *SearchDocumentChunksParams) { p.EmbeddingDimensions = 768 }},
		{"zero dimensions", "embedding_dimensions", func(p *SearchDocumentChunksParams) { p.EmbeddingDimensions = 0 }},
		{"zero limit", "limit", func(p *SearchDocumentChunksParams) { p.Limit = 0 }},
		{"negative limit", "limit", func(p *SearchDocumentChunksParams) { p.Limit = -1 }},
		{"limit exceeded", "limit", func(p *SearchDocumentChunksParams) { p.Limit = 21 }},
		{"nil vector", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding = nil }},
		{"short vector", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding = p.Embedding[:1023] }},
		{"long vector", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding = append(p.Embedding, 0) }},
		{"zero vector", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding[0] = 0 }},
		{"NaN", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding[10] = float32(math.NaN()) }},
		{"positive infinity", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding[100] = float32(math.Inf(1)) }},
		{"negative infinity", "embedding", func(p *SearchDocumentChunksParams) { p.Embedding[1023] = float32(math.Inf(-1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := documentSearchParams()
			tc.change(&p)
			// 零 Store 没有连接池，只有在访问数据库前校验才能返回指定输入错误。
			st := &Store{timeout: time.Second}
			hits, err := st.SearchDocumentChunks(context.Background(), p)
			assertDocumentSearchError(t, hits, err, ErrInvalidInput)
			if err.Error() != "store: invalid input: "+tc.field {
				t.Fatal("search validation returned the wrong field")
			}
		})
	}
	for _, limit := range []int{1, 20} {
		p := documentSearchParams()
		p.Limit = limit
		p.Embedding[0] = -2
		p.TenantID = " tenant-a "
		if err := validateDocumentSearch(p); err != nil {
			t.Fatal(err)
		}
		if p.Embedding[0] != -2 || p.TenantID != " tenant-a " {
			t.Fatal("validation mutated input")
		}
	}
}

func TestDocumentSearchContextAndMissingStore(t *testing.T) {
	p := documentSearchParams()
	st := &Store{timeout: time.Second}
	hits, err := st.SearchDocumentChunks(nil, p)
	assertDocumentSearchError(t, hits, err, ErrInvalidInput)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hits, err = st.SearchDocumentChunks(ctx, p)
	assertDocumentSearchError(t, hits, err, context.Canceled)
	ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	hits, err = st.SearchDocumentChunks(ctx, p)
	assertDocumentSearchError(t, hits, err, context.DeadlineExceeded)
	for _, missing := range []*Store{nil, st} {
		hits, err = missing.SearchDocumentChunks(context.Background(), p)
		assertDocumentSearchError(t, hits, err, nil)
		if errors.Is(err, ErrInvalidInput) {
			t.Fatal("missing store was classified as invalid search input")
		}
	}
}
