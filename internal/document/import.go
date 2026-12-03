package document

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

// 当前阶段只接受已经验收的模型身份，不能仅凭相同维度混用不同模型。
const (
	importModel      = "bge-m3:latest"
	importDigest     = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	importDimensions = 1024
	importBatchSize  = 16
	importBatchBytes = 64 << 10
)

var (
	ErrImportConfig   = errors.New("document: import requires a store, positive timeout and the verified embedding model")
	ErrImportContext  = errors.New("document: import context must not be nil")
	ErrEmbeddingBatch = errors.New("document: embedding batch does not match the version identity or chunks")
)

// Importer 只编排内存文档的导入，不负责文件、配置和 Store 生命周期。
// 字段构造后不修改；每次导入的状态与向量独立，可并发复用。
type Importer struct {
	store   *store.Store
	client  *embedding.Client
	timeout time.Duration
}

// NewImporter 在联网前拒绝与固定版本契约不兼容的配置。
func NewImporter(st *store.Store, cfg embedding.Config, timeout time.Duration) (*Importer, error) {
	if st == nil || timeout <= 0 || strings.TrimSpace(cfg.Model) != importModel ||
		strings.ToLower(strings.TrimSpace(cfg.Digest)) != importDigest || cfg.Dimensions != importDimensions {
		return nil, ErrImportConfig
	}
	client, err := embedding.NewClient(cfg)
	if err != nil {
		return nil, importFailure("configure embedding", err)
	}
	return &Importer{store: st, client: client, timeout: timeout}, nil
}

// Import 全部向量生成成功后才发布版本；任何失败均不返回部分成功结果。
func (i *Importer) Import(ctx context.Context, tenantID, documentID, source, format string) (store.DocumentPublishResult, error) {
	if ctx == nil {
		return store.DocumentPublishResult{}, ErrImportContext
	}
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return store.DocumentPublishResult{}, importFailure("start import", err)
	}
	if err := validateSource(source, format); err != nil {
		return store.DocumentPublishResult{}, importFailure("validate source", err)
	}
	sum := sha256.Sum256([]byte(source))
	key := store.DocumentVersionKey{
		FileHash: hex.EncodeToString(sum[:]), Format: format, ChunkingStrategy: ChunkingStrategy,
		EmbeddingModel: importModel, EmbeddingDigest: importDigest, EmbeddingDimensions: importDimensions,
	}
	versionID, err := key.ID()
	if err != nil {
		return store.DocumentPublishResult{}, importFailure("identify version", err)
	}
	// Store 在查询前校验租户和文档 ID；读取快照只做一次，后续不刷新修订号，
	// 否则模型计算期间发生的并发更新可能被悄悄覆盖。
	state, err := i.store.GetDocumentImportState(ctx, tenantID, documentID, versionID)
	if err != nil {
		return store.DocumentPublishResult{}, importFailure("read import state", err)
	}
	if err := ctx.Err(); err != nil {
		return store.DocumentPublishResult{}, importFailure("read import state", err)
	}
	if state.CurrentVersionID == versionID {
		return store.DocumentPublishResult{
			Status: store.DocumentUnchanged, VersionID: versionID,
			ChunkCount: state.CurrentChunkCount, Revision: state.Revision,
		}, nil
	}

	params := store.PublishDocumentParams{
		TenantID: tenantID, DocumentID: documentID, VersionID: versionID, ExpectedRevision: state.Revision,
	}
	// 历史版本已经完整持久化，直接重用；只有新版本才解析、计算和分配向量。
	if !state.CandidateExists {
		chunks, err := Split(source, format)
		if err != nil {
			return store.DocumentPublishResult{}, importFailure("split source", err)
		}
		if err := ctx.Err(); err != nil {
			return store.DocumentPublishResult{}, importFailure("split source", err)
		}
		persisted, err := i.embedChunks(ctx, chunks)
		if err != nil {
			return store.DocumentPublishResult{}, err
		}
		params.Version = &store.NewDocumentVersion{Key: key, Content: source, Chunks: persisted}
	}
	if err := ctx.Err(); err != nil {
		return store.DocumentPublishResult{}, importFailure("before publication", err)
	}
	// 到这里才进入 Store 的短事务。不重试冲突或结果未知；
	// 成功提交后即使 Context 随后到期，也不能把已确认成功改报失败。
	result, err := i.store.PublishDocumentVersion(ctx, params)
	if err != nil {
		return store.DocumentPublishResult{}, importFailure("publish version", err)
	}
	return result, nil
}

func (i *Importer) embedChunks(ctx context.Context, chunks []Chunk) ([]store.DocumentChunk, error) {
	result := make([]store.DocumentChunk, len(chunks))
	for start := 0; start < len(chunks); {
		end, size := start, 0
		inputs := make([]string, 0, importBatchSize)
		for end < len(chunks) && end-start < importBatchSize && size+len(chunks[end].Content) <= importBatchBytes {
			inputs = append(inputs, chunks[end].Content)
			size += len(chunks[end].Content)
			end++
		}
		// Split 保证单段不超过 4 KiB，因此每轮至少消费一段；不并发、不重排，
		// 标题路径仅作元数据，不能再拼到原文前面改变模型输入。
		batch, err := i.client.Embed(ctx, inputs)
		if err != nil {
			return nil, importFailure("embed chunks", err)
		}
		if batch.Model != importModel || batch.Digest != importDigest ||
			batch.Dimensions != importDimensions || len(batch.Vectors) != len(inputs) {
			return nil, importFailure("validate embeddings", ErrEmbeddingBatch)
		}
		for offset, vector := range batch.Vectors {
			if len(vector) != importDimensions {
				return nil, importFailure("validate embeddings", ErrEmbeddingBatch)
			}
			c := chunks[start+offset]
			result[start+offset] = store.DocumentChunk{
				Sequence: c.Sequence, HeadingPath: c.HeadingPath,
				StartByte: c.StartByte, EndByte: c.EndByte, StartLine: c.StartLine, EndLine: c.EndLine,
				Content: c.Content, Embedding: vector,
			}
		}
		start = end
	}
	return result, nil
}

// 外层仅输出固定操作名，保留底层分类供 errors.Is/As 判断。
// 不格式化原始原因，避免 PostgreSQL 或供应商诊断中的正文进入日志。
type importError struct {
	op    string
	cause error
}

func (e *importError) Error() string    { return "document: " + e.op + " failed" }
func (e *importError) GoString() string { return e.Error() }
func (e *importError) Unwrap() error    { return e.cause }

func importFailure(op string, cause error) error {
	return &importError{op: op, cause: cause}
}
