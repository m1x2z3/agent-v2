package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 每行一个 Chunk，向量使用确定性单位向量，不调用切分器或真实模型。
func documentParams(t *testing.T, content string) PublishDocumentParams {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	v := &NewDocumentVersion{
		Key: DocumentVersionKey{
			FileHash: hex.EncodeToString(sum[:]), Format: "text", ChunkingStrategy: "markdown-text-v1",
			EmbeddingModel:      "bge-m3:latest",
			EmbeddingDigest:     "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab",
			EmbeddingDimensions: 1024,
		},
		Content: content,
	}
	offset := 0
	for _, line := range strings.SplitAfter(content, "\n") {
		if line == "" {
			continue
		}
		vector := make([]float32, 1024)
		vector[len(v.Chunks)%1024] = 1
		v.Chunks = append(v.Chunks, DocumentChunk{
			Sequence: len(v.Chunks) + 1, StartByte: offset, EndByte: offset + len(line),
			StartLine: len(v.Chunks) + 1, EndLine: len(v.Chunks) + 1,
			Content: line, Embedding: vector,
		})
		offset += len(line)
	}
	id, err := v.Key.ID()
	if err != nil {
		t.Fatal(err)
	}
	return PublishDocumentParams{TenantID: "tenant-a", DocumentID: "guide", VersionID: id, Version: v}
}

func rekeyDocument(t *testing.T, p *PublishDocumentParams) {
	t.Helper()
	sum := sha256.Sum256([]byte(p.Version.Content))
	p.Version.Key.FileHash = hex.EncodeToString(sum[:])
	id, err := p.Version.Key.ID()
	if err != nil {
		t.Fatal(err)
	}
	p.VersionID = id
}

func TestDocumentPublicationValidation(t *testing.T) {
	tests := []struct {
		name   string
		change func(*PublishDocumentParams)
	}{
		{"tenant", func(p *PublishDocumentParams) { p.TenantID = " \n" }},
		{"tenant NUL", func(p *PublishDocumentParams) { p.TenantID = "secret\x00" }},
		{"id empty", func(p *PublishDocumentParams) { p.DocumentID = "" }},
		{"id long", func(p *PublishDocumentParams) { p.DocumentID = strings.Repeat("a", 129) }},
		{"id slash", func(p *PublishDocumentParams) { p.DocumentID = "secret/path" }},
		{"id Unicode", func(p *PublishDocumentParams) { p.DocumentID = "文档" }},
		{"version hex", func(p *PublishDocumentParams) { p.VersionID = strings.Repeat("A", 64) }},
		{"version short", func(p *PublishDocumentParams) { p.VersionID = "secret" }},
		{"version mismatch", func(p *PublishDocumentParams) { p.VersionID = strings.Repeat("0", 64) }},
		{"revision", func(p *PublishDocumentParams) { p.ExpectedRevision = -1 }},
		{"hash", func(p *PublishDocumentParams) { p.Version.Key.FileHash = "secret" }},
		{"hash mismatch", func(p *PublishDocumentParams) {
			p.Version.Key.FileHash = strings.Repeat("a", 64)
			p.VersionID, _ = p.Version.Key.ID()
		}},
		{"format", func(p *PublishDocumentParams) { p.Version.Key.Format = "secret" }},
		{"strategy", func(p *PublishDocumentParams) { p.Version.Key.ChunkingStrategy = "\x00secret" }},
		{"model", func(p *PublishDocumentParams) { p.Version.Key.EmbeddingModel = "" }},
		{"digest", func(p *PublishDocumentParams) { p.Version.Key.EmbeddingDigest = "secret" }},
		{"dimensions", func(p *PublishDocumentParams) { p.Version.Key.EmbeddingDimensions = 3 }},
		{"content blank", func(p *PublishDocumentParams) { p.Version.Content = "\u3000\n"; rekeyDocument(t, p) }},
		{"content NUL", func(p *PublishDocumentParams) { p.Version.Content = "\x00secret"; rekeyDocument(t, p) }},
		{"content UTF8", func(p *PublishDocumentParams) { p.Version.Content = "\xff"; rekeyDocument(t, p) }},
		{"content size", func(p *PublishDocumentParams) {
			p.Version.Content = strings.Repeat("a", documentMaxBytes+1)
			rekeyDocument(t, p)
		}},
		{"no chunks", func(p *PublishDocumentParams) { p.Version.Chunks = nil }},
		{"too many chunks", func(p *PublishDocumentParams) { p.Version.Chunks = make([]DocumentChunk, 513) }},
		{"sequence", func(p *PublishDocumentParams) { p.Version.Chunks[1].Sequence = 1 }},
		{"negative offset", func(p *PublishDocumentParams) { p.Version.Chunks[0].StartByte = -1 }},
		{"empty range", func(p *PublishDocumentParams) { p.Version.Chunks[0].EndByte = 0 }},
		{"overlap", func(p *PublishDocumentParams) { p.Version.Chunks[1].StartByte-- }},
		{"end overflow", func(p *PublishDocumentParams) { p.Version.Chunks[1].EndByte = math.MaxInt }},
		{"wrong source", func(p *PublishDocumentParams) { p.Version.Chunks[0].Content = "secret" }},
		{"lost prefix", func(p *PublishDocumentParams) {
			p.Version.Chunks = p.Version.Chunks[1:]
			p.Version.Chunks[0].Sequence = 1
		}},
		{"lost suffix", func(p *PublishDocumentParams) { p.Version.Chunks = p.Version.Chunks[:1] }},
		{"start line", func(p *PublishDocumentParams) { p.Version.Chunks[0].StartLine = 2 }},
		{"end line", func(p *PublishDocumentParams) { p.Version.Chunks[1].EndLine = 3 }},
		{"heading count", func(p *PublishDocumentParams) { p.Version.Chunks[0].HeadingPath = make([]string, 7) }},
		{"heading NUL", func(p *PublishDocumentParams) { p.Version.Chunks[0].HeadingPath = []string{"secret\x00"} }},
		{"vector dimensions", func(p *PublishDocumentParams) { p.Version.Chunks[0].Embedding = []float32{1} }},
		{"NaN", func(p *PublishDocumentParams) { p.Version.Chunks[0].Embedding[1] = float32(math.NaN()) }},
		{"infinity", func(p *PublishDocumentParams) { p.Version.Chunks[0].Embedding[1] = float32(math.Inf(-1)) }},
		{"zero vector", func(p *PublishDocumentParams) { p.Version.Chunks[0].Embedding[0] = 0 }},
		{"chunk too long", func(p *PublishDocumentParams) { *p = documentParams(t, strings.Repeat("x", 4097)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := documentParams(t, "中文\r\nsecond")
			tt.change(&p)
			st := &Store{timeout: time.Second}
			result, err := st.PublishDocumentVersion(context.Background(), p)
			if !errors.Is(err, ErrInvalidInput) || result != (DocumentPublishResult{}) {
				t.Fatalf("result/error = %#v / %v, want invalid input", result, err)
			}
			if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "secret") {
				t.Fatal("error leaked input")
			}
		})
	}
}

func TestDocumentVersionIdentity(t *testing.T) {
	p := documentParams(t, "source")
	key := p.Version.Key
	got, err := key.ID()
	if err != nil || got != p.VersionID {
		t.Fatal("version identity is not deterministic")
	}
	// 独立按文档编码计算的固定夹具，防止实现与调用方一起变化却仍自测通过。
	if got != "61497929ee87458477843328d76f2e01a60abed177a31e959d03e4798f4515ef" {
		t.Fatal("version identity encoding changed")
	}
	for _, change := range []func(*DocumentVersionKey){
		func(k *DocumentVersionKey) { k.FileHash = strings.Repeat("a", 64) },
		func(k *DocumentVersionKey) { k.Format = "markdown" },
		func(k *DocumentVersionKey) { k.ChunkingStrategy += "-2" },
		func(k *DocumentVersionKey) { k.EmbeddingModel += "-2" },
		func(k *DocumentVersionKey) { k.EmbeddingDigest = strings.Repeat("b", 64) },
	} {
		other := key
		change(&other)
		id, err := other.ID()
		if err != nil || id == got {
			t.Fatal("version identity ignored a field")
		}
	}
	first, second := key, key
	first.ChunkingStrategy, first.EmbeddingModel = "ab", "c"
	second.ChunkingStrategy, second.EmbeddingModel = "a", "bc"
	a, _ := first.ID()
	b, _ := second.ID()
	if a == b {
		t.Fatal("version encoding is ambiguous")
	}
}

func TestDocumentValidationBoundaries(t *testing.T) {
	p := documentParams(t, strings.Repeat("a", 4096))
	p.DocumentID = strings.Repeat("A", 125) + ".-_"
	p.Version.Chunks[0].HeadingPath = []string{"", "一", "二", "三", "四", "五"}
	if err := validateDocumentPublication(p); err != nil {
		t.Fatal(err)
	}
	p = documentParams(t, " \n正文\r\n\n")
	p.Version.Chunks = p.Version.Chunks[1:2]
	p.Version.Chunks[0].Sequence = 1
	if err := validateDocumentPublication(p); err != nil {
		t.Fatal(err)
	}
	p = documentParams(t, "一二")
	p.Version.Chunks = append(p.Version.Chunks, p.Version.Chunks[0])
	p.Version.Chunks[0].Content = "一"
	p.Version.Chunks[0].EndByte = 3
	p.Version.Chunks[1].Content = "二"
	p.Version.Chunks[1].StartByte = 3
	p.Version.Chunks[1].Sequence = 2
	if err := validateDocumentPublication(p); err != nil {
		t.Fatal(err)
	}
	p.Version.Chunks[0].EndByte = 2
	p.Version.Chunks[0].Content = p.Version.Content[:2]
	if err := validateDocumentPublication(p); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("split UTF8 accepted")
	}
	p = documentParams(t, strings.Repeat(strings.Repeat("x", 2047)+"\n", 512))
	if len(p.Version.Content) != documentMaxBytes || len(p.Version.Chunks) != 512 {
		t.Fatal("invalid fixture")
	}
	if err := validateDocumentPublication(p); err != nil {
		t.Fatal(err)
	}
}

func TestDocumentEntryContextAndMissingPool(t *testing.T) {
	p := documentParams(t, "content")
	st := &Store{timeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := st.PublishDocumentVersion(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("publish: %v", err)
	}
	if _, err := st.GetDocumentImportState(ctx, p.TenantID, p.DocumentID, p.VersionID); !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
	if _, err := st.PublishDocumentVersion(context.Background(), p); err == nil {
		t.Fatal("nil pool accepted")
	}
	if _, err := st.GetDocumentImportState(context.Background(), p.TenantID, p.DocumentID, p.VersionID); err == nil {
		t.Fatal("nil pool accepted")
	}
	if _, err := st.GetDocumentImportState(context.Background(), "", p.DocumentID, p.VersionID); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("invalid tenant accepted")
	}
}

type documentFaultTx struct {
	pgx.Tx
	commit   func(context.Context) error
	rollback func(context.Context) error
}

func (t documentFaultTx) Commit(ctx context.Context) error   { return t.commit(ctx) }
func (t documentFaultTx) Rollback(ctx context.Context) error { return t.rollback(ctx) }

func TestDocumentCommitClassification(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cause   error
		unknown bool
	}{
		{"success", nil, false},
		{"rollback", pgx.ErrTxCommitRollback, false},
		{"constraint", &pgconn.PgError{Severity: "ERROR", Code: "23503", Message: "secret content"}, false},
		{"serialization", &pgconn.PgError{Severity: "ERROR", Code: "40001", Message: "secret content"}, false},
		{"trigger", &pgconn.PgError{Severity: "ERROR", Code: "P0001", Message: "secret content"}, false},
		{"unknown statement", &pgconn.PgError{Severity: "ERROR", Code: "40003"}, true},
		{"connection", &pgconn.PgError{Severity: "FATAL", Code: "57P01"}, true},
		{"EOF", io.EOF, true},
		{"timeout", context.DeadlineExceeded, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tx := documentFaultTx{commit: func(context.Context) error { return tt.cause }}
			err := commitDocument(context.Background(), tx)
			if (err == nil) != (tt.cause == nil) || errors.Is(err, ErrDocumentCommitUnknown) != tt.unknown {
				t.Fatalf("classification = %v", err)
			}
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Fatal("lost cause")
			}
			if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "secret") {
				t.Fatal("leaked cause")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tx := documentFaultTx{commit: func(context.Context) error { t.Fatal("canceled operation attempted commit"); return nil }}
	if err := commitDocument(ctx, tx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrDocumentCommitUnknown) {
		t.Fatalf("before commit: %v", err)
	}
	tx.commit = func(context.Context) error { cancel(); return io.EOF }
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	if err := commitDocument(ctx, tx); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrDocumentCommitUnknown) {
		t.Fatalf("during commit: %v", err)
	}
}

func TestDocumentCleanupIsBoundedAndPreservesError(t *testing.T) {
	for _, cause := range []error{nil, pgx.ErrTxClosed, io.EOF} {
		result := DocumentPublishResult{Status: DocumentUnchanged}
		var err error = ErrDocumentConflict
		tx := documentFaultTx{rollback: func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			if ctx.Err() != nil || !ok || time.Until(deadline) > 5*time.Second {
				t.Error("cleanup context is not independently bounded")
			}
			return cause
		}}
		cleanupDocumentTx(tx, &result, &err)
		if !errors.Is(err, ErrDocumentConflict) {
			t.Fatal("lost original error")
		}
		if cause == io.EOF && (result != (DocumentPublishResult{}) || !errors.Is(err, io.EOF)) {
			t.Fatal("cleanup failure was hidden")
		}
	}
}
