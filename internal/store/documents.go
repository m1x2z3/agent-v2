package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 这些上限对应 0002 的持久化契约，不依赖导入器或供应商客户端。
const (
	documentMaxBytes      = 1 << 20
	documentChunkMaxBytes = 4 << 10
	documentMaxChunks     = 512
	documentDimensions    = 1024
)

var (
	ErrDocumentConflict       = errors.New("store: document revision conflict")
	ErrDocumentVersionMissing = errors.New("store: document version data required")
	ErrDocumentCommitUnknown  = errors.New("store: document commit outcome unknown")
	ErrDocumentRevisionLimit  = errors.New("store: document revision limit reached")
)

// DocumentVersionKey 唯一确定内容与处理策略；不包含向量值、租户或文档归属。
// 模型/策略是否是当前导入器允许的配置，由导入器检查。
type DocumentVersionKey struct {
	FileHash            string
	Format              string
	ChunkingStrategy    string
	EmbeddingModel      string
	EmbeddingDigest     string
	EmbeddingDimensions int
}

// ID 使用带域标记的定长长度前缀编码，避免字符串拼接歧义和 map 顺序影响。
func (k DocumentVersionKey) ID() (string, error) {
	if !documentHexDigest(k.FileHash) {
		return "", invalidInput("file_hash")
	}
	if k.Format != "markdown" && k.Format != "text" {
		return "", invalidInput("format")
	}
	if strings.TrimSpace(k.ChunkingStrategy) == "" || !validText(k.ChunkingStrategy) {
		return "", invalidInput("chunking_strategy")
	}
	if strings.TrimSpace(k.EmbeddingModel) == "" || !validText(k.EmbeddingModel) {
		return "", invalidInput("embedding_model")
	}
	if !documentHexDigest(k.EmbeddingDigest) {
		return "", invalidInput("embedding_digest")
	}
	if k.EmbeddingDimensions != documentDimensions {
		return "", invalidInput("embedding_dimensions")
	}
	// hash.Hash.Write 永不返回错误；固定字段顺序是版本身份契约的一部分。
	h := sha256.New()
	_, _ = h.Write([]byte("document-version-v1\x00"))
	var length [8]byte
	for _, value := range []string{k.FileHash, k.Format, k.ChunkingStrategy, k.EmbeddingModel, k.EmbeddingDigest} {
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = h.Write(length[:])
		_, _ = h.Write([]byte(value))
	}
	binary.BigEndian.PutUint64(length[:], uint64(k.EmbeddingDimensions))
	_, _ = h.Write(length[:])
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DocumentChunk 是已经切分并向量化的持久化参数，Store 不负责生成向量。
type DocumentChunk struct {
	Sequence           int
	HeadingPath        []string
	StartByte, EndByte int
	StartLine, EndLine int
	Content            string
	Embedding          []float32
}

// NewDocumentVersion 必须一次携带全部 Chunk；内容和向量不得记录到日志。
type NewDocumentVersion struct {
	Key     DocumentVersionKey
	Content string
	Chunks  []DocumentChunk
}

type DocumentImportState struct {
	Revision            int64
	CurrentVersionID    string
	CurrentChunkCount   int
	CandidateExists     bool
	CandidateChunkCount int
}

type PublishDocumentParams struct {
	TenantID         string
	DocumentID       string
	VersionID        string
	ExpectedRevision int64               // 0 表示读取时文档尚不存在。
	Version          *NewDocumentVersion // 历史重用或同版本重放可为 nil。
}

type DocumentPublishStatus string

const (
	DocumentCreated     DocumentPublishStatus = "created"
	DocumentUpdated     DocumentPublishStatus = "updated"
	DocumentReactivated DocumentPublishStatus = "reactivated"
	DocumentUnchanged   DocumentPublishStatus = "unchanged"
)

type DocumentPublishResult struct {
	Status     DocumentPublishStatus
	VersionID  string
	ChunkCount int
	Revision   int64
}

// GetDocumentImportState 在同一语句快照中读取修订号、当前版本和候选版本。
// 不加载原文或向量，不存在和属于其他租户对调用方都是零值状态。
func (s *Store) GetDocumentImportState(ctx context.Context, tenantID, documentID, versionID string) (DocumentImportState, error) {
	if err := validateDocumentIdentity(tenantID, documentID, versionID); err != nil {
		return DocumentImportState{}, err
	}
	if err := ctx.Err(); err != nil {
		return DocumentImportState{}, documentError(ctx, "read document state", err)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return DocumentImportState{}, storeOpError(opCtx, "read document state")
	}
	var state DocumentImportState
	err := s.pool.QueryRow(opCtx, `
		select d.revision, d.current_version_id, current.chunk_count,
		       candidate.id is not null, coalesce(candidate.chunk_count, 0)
		from documents d
		join document_versions current
		  on (current.tenant_id, current.document_id, current.id) =
		     (d.tenant_id, d.id, d.current_version_id)
		left join document_versions candidate
		  on candidate.tenant_id = d.tenant_id and candidate.document_id = d.id and candidate.id = $3
		where d.tenant_id = $1 and d.id = $2`,
		tenantID, documentID, versionID,
	).Scan(&state.Revision, &state.CurrentVersionID, &state.CurrentChunkCount,
		&state.CandidateExists, &state.CandidateChunkCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return DocumentImportState{}, nil
	}
	if err != nil {
		return DocumentImportState{}, documentError(opCtx, "read document state", err)
	}
	return state, nil
}

func validateDocumentIdentity(tenantID, documentID, versionID string) error {
	if strings.TrimSpace(tenantID) == "" || !validText(tenantID) {
		return invalidInput("tenant_id")
	}
	return ValidateDocumentVersionIDs(documentID, versionID)
}

// ValidateDocumentVersionIDs 供写入和远端证据校验共用，不判断版本归属或外发许可。
func ValidateDocumentVersionIDs(documentID, versionID string) error {
	if len(documentID) == 0 || len(documentID) > 128 {
		return invalidInput("document_id")
	}
	for _, c := range []byte(documentID) {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return invalidInput("document_id")
		}
	}
	if !documentHexDigest(versionID) {
		return invalidInput("version_id")
	}
	return nil
}

func documentHexDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range []byte(value) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validateDocumentPublication(p PublishDocumentParams) error {
	if err := validateDocumentIdentity(p.TenantID, p.DocumentID, p.VersionID); err != nil {
		return err
	}
	if p.ExpectedRevision < 0 {
		return invalidInput("expected_revision")
	}
	if p.Version == nil {
		return nil
	}
	v := p.Version
	id, err := v.Key.ID()
	if err != nil {
		return err
	}
	if id != p.VersionID {
		return invalidInput("version_id")
	}
	if len(v.Content) > documentMaxBytes || strings.TrimSpace(v.Content) == "" || !validText(v.Content) {
		return invalidInput("content")
	}
	sum := sha256.Sum256([]byte(v.Content))
	if hex.EncodeToString(sum[:]) != v.Key.FileHash {
		return invalidInput("file_hash")
	}
	if len(v.Chunks) == 0 || len(v.Chunks) > documentMaxChunks {
		return invalidInput("chunks")
	}
	// 顺序扫描原文，只允许 Chunk 之间跳过纯空白；同一次扫描核对行号，
	// 避免每段重新从头统计换行造成 O(文档长度 * 段数) 的重复工作。
	previous, line := 0, 1
	for i, c := range v.Chunks {
		if c.Sequence != i+1 || c.StartByte < previous || c.EndByte <= c.StartByte || c.EndByte > len(v.Content) {
			return invalidInput("chunks.range")
		}
		gap := v.Content[previous:c.StartByte]
		if strings.TrimSpace(gap) != "" || c.Content != v.Content[c.StartByte:c.EndByte] ||
			len(c.Content) > documentChunkMaxBytes || strings.TrimSpace(c.Content) == "" || !validText(c.Content) {
			return invalidInput("chunks.content")
		}
		line += strings.Count(gap, "\n")
		if c.StartLine != line || c.EndLine != line+strings.Count(c.Content[:len(c.Content)-1], "\n") {
			return invalidInput("chunks.lines")
		}
		line += strings.Count(c.Content, "\n")
		previous = c.EndByte
		if len(c.HeadingPath) > 6 {
			return invalidInput("chunks.heading_path")
		}
		for _, heading := range c.HeadingPath {
			if !validText(heading) {
				return invalidInput("chunks.heading_path")
			}
		}
		if len(c.Embedding) != v.Key.EmbeddingDimensions {
			return invalidInput("chunks.embedding")
		}
		nonzero := false
		for _, value := range c.Embedding {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return invalidInput("chunks.embedding")
			}
			nonzero = nonzero || value != 0
		}
		if !nonzero {
			return invalidInput("chunks.embedding")
		}
	}
	if strings.TrimSpace(v.Content[previous:]) != "" {
		return invalidInput("chunks.content")
	}
	return nil
}

// documentDBError 保留原始原因用于 errors.Is/As，但所有常规格式化只输出
// 固定操作名与分类。原始 PostgreSQL 错误可能含正文，禁止单独记录 Unwrap 的值。
type documentDBError struct {
	op       string
	cause    error
	context  error
	category error
}

func (e *documentDBError) Error() string {
	message := "store: " + e.op + " failed"
	if e.category != nil {
		message = e.category.Error() + ": " + e.op
	}
	if e.context != nil {
		message += ": " + e.context.Error()
	}
	return message
}

func (e *documentDBError) GoString() string { return e.Error() }
func (e *documentDBError) Unwrap() []error {
	result := []error{e.cause}
	if e.context != nil {
		result = append(result, e.context)
	}
	if e.category != nil {
		result = append(result, e.category)
	}
	return result
}

func documentError(ctx context.Context, op string, cause error) error {
	return &documentDBError{op: op, cause: cause, context: ctx.Err()}
}

func commitDocument(ctx context.Context, tx pgx.Tx) error {
	// 尚未尝试 COMMIT 时取消，事务仍可明确回滚；尝试后不能这样推断。
	if err := ctx.Err(); err != nil {
		return documentError(ctx, "before document commit", err)
	}
	err := tx.Commit(ctx)
	if err == nil {
		return nil
	}
	failure := &documentDBError{op: "commit document", cause: err, context: ctx.Err()}
	var pgErr *pgconn.PgError
	// 普通服务器 ERROR 表示 COMMIT 被拒绝，pgx 明确的 ROLLBACK 也可确认未提交。
	// 40003、连接类错误、FATAL/断线和超时不能据此确认结果。
	knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
	if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" && pgErr.Code != "40003" &&
		!strings.HasPrefix(pgErr.Code, "08") {
		knownRollback = true
	}
	if !knownRollback {
		failure.category = ErrDocumentCommitUnknown
	}
	return failure
}

func cleanupDocumentTx(tx pgx.Tx, result *DocumentPublishResult, retErr *error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		*result = DocumentPublishResult{}
		*retErr = errors.Join(*retErr, documentError(ctx, "rollback document", err))
	}
}
