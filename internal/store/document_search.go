package store

import (
	"context"
	"errors"
	"math"
	"strings"
)

const maxDocumentSearchLimit = 20

// DocumentVersionRef 是模型外发白名单中的单个版本引用。
type DocumentVersionRef struct {
	DocumentID string
	VersionID  string
}

// SearchModelChunksParams 是模型专用检索入参：除身份与向量外，只允许
// 明确批准的文档版本进入候选，过滤必须在排序和 Top-K 之前完成。
type SearchModelChunksParams struct {
	TenantID            string
	Embedding           []float32
	EmbeddingModel      string
	EmbeddingDigest     string
	EmbeddingDimensions int
	Limit               int
	AllowedVersions     []DocumentVersionRef
}

// SearchDocumentChunksParams 只接收查询向量和模型身份，不负责生成向量。
// 租户和模型名按原值匹配，调用期间参数及向量必须保持只读。
type SearchDocumentChunksParams struct {
	TenantID            string
	Embedding           []float32
	EmbeddingModel      string
	EmbeddingDigest     string
	EmbeddingDimensions int
	Limit               int
}

// DocumentSearchHit 是完整的原文片段及来源，不是经过截断的摘要。
// Distance 为余弦距离，越小越接近；命中本身不代表证据足够回答问题。
type DocumentSearchHit struct {
	DocumentID         string
	VersionID          string
	Sequence           int
	HeadingPath        []string
	StartByte, EndByte int
	StartLine, EndLine int
	Content            string
	Distance           float64
}

// SearchDocumentChunks 只读取当前租户、当前生效且模型身份兼容的 Chunk。
// 单条 SELECT 保证版本与片段属于同一个语句快照，不保证返回后版本不会变化。
func (s *Store) SearchDocumentChunks(ctx context.Context, p SearchDocumentChunksParams) ([]DocumentSearchHit, error) {
	if err := validateDocumentSearch(p); err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, invalidInput("context")
	}
	if err := ctx.Err(); err != nil {
		return nil, documentError(ctx, "search document chunks", err)
	}
	if s == nil || s.pool == nil {
		return nil, documentError(ctx, "search document chunks", errors.New("store: search requires an opened store"))
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// 三表联接均带租户和文档归属，先过滤当前版本及模型身份，再排序取 Top-K。
	// 显式指定 public 运算符，不依赖 search_path 包含扩展所在的 schema。
	rows, err := s.pool.Query(opCtx, `
		select c.document_id, c.version_id, c.sequence, c.heading_path,
		       c.start_byte, c.end_byte, c.start_line, c.end_line, c.content,
		       -- 将 $2 查询向量先转为 real[]，再转为 pgvector 类型；用 public.<=> 计算它与片段向量的余弦距离，越小越接近。
		       c.embedding OPERATOR(public.<=>) $2::real[]::public.vector as distance
		from documents d
		join document_versions v
		  on (v.tenant_id, v.document_id, v.id) = (d.tenant_id, d.id, d.current_version_id)
		join chunks c
		  on (c.tenant_id, c.document_id, c.version_id) = (v.tenant_id, v.document_id, v.id)
		where d.tenant_id = $1
		  and v.embedding_model = $3 and v.embedding_digest = $4 and v.embedding_dimensions = $5
		order by distance, c.document_id collate "C", c.version_id collate "C", c.sequence
		limit $6`, p.TenantID, p.Embedding, p.EmbeddingModel, p.EmbeddingDigest, p.EmbeddingDimensions, p.Limit)
	if err != nil {
		return nil, documentError(opCtx, "search document chunks", err)
	}
	defer rows.Close()

	// 保留非 nil 空结果；只有完整读取并检查成功后才能向调用方暴露结果。
	hits, err := collectDocumentHits(opCtx, rows, p.Limit)
	if err != nil {
		return nil, err
	}
	if err := opCtx.Err(); err != nil {
		return nil, documentError(opCtx, "finish document search", err)
	}
	return hits, nil
}

// SearchModelDocumentChunks 只读取当前团队、当前生效、模型身份兼容且在
// 外发白名单中的 Chunk；白名单在 SQL 中先过滤，再做距离排序与 Top-K。
// 空白名单表示没有候选，调用方应先按许可不足拒绝，而不是把空结果当成召回。
func (s *Store) SearchModelDocumentChunks(ctx context.Context, p SearchModelChunksParams) ([]DocumentSearchHit, error) {
	if err := validateModelDocumentSearch(p); err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, invalidInput("context")
	}
	if err := ctx.Err(); err != nil {
		return nil, documentError(ctx, "search model document chunks", err)
	}
	if s == nil || s.pool == nil {
		return nil, documentError(ctx, "search model document chunks", errors.New("store: search requires an opened store"))
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	documentIDs := make([]string, 0, len(p.AllowedVersions))
	versionIDs := make([]string, 0, len(p.AllowedVersions))
	for _, ref := range p.AllowedVersions {
		documentIDs = append(documentIDs, ref.DocumentID)
		versionIDs = append(versionIDs, ref.VersionID)
	}

	// 白名单在 where 中先过滤，再排序取 Top-K；不能先取候选再由 Go 丢弃。
	rows, err := s.pool.Query(opCtx, `
		select c.document_id, c.version_id, c.sequence, c.heading_path,
		       c.start_byte, c.end_byte, c.start_line, c.end_line, c.content,
		       c.embedding OPERATOR(public.<=>) $2::real[]::public.vector as distance
		from documents d
		join document_versions v
		  on (v.tenant_id, v.document_id, v.id) = (d.tenant_id, d.id, d.current_version_id)
		join chunks c
		  on (c.tenant_id, c.document_id, c.version_id) = (v.tenant_id, v.document_id, v.id)
		where d.tenant_id = $1
		  and v.embedding_model = $3 and v.embedding_digest = $4 and v.embedding_dimensions = $5
		  and exists (
		      select 1 from unnest($7::text[], $8::text[]) as allowed(document_id, version_id)
		      where allowed.document_id = c.document_id and allowed.version_id = c.version_id
		  )
		order by distance, c.document_id collate "C", c.version_id collate "C", c.sequence
		limit $6`, p.TenantID, p.Embedding, p.EmbeddingModel, p.EmbeddingDigest, p.EmbeddingDimensions, p.Limit,
		documentIDs, versionIDs)
	if err != nil {
		return nil, documentError(opCtx, "search model document chunks", err)
	}
	defer rows.Close()

	hits, err := collectDocumentHits(opCtx, rows, p.Limit)
	if err != nil {
		return nil, err
	}
	if err := opCtx.Err(); err != nil {
		return nil, documentError(opCtx, "finish model document search", err)
	}
	return hits, nil
}

// collectDocumentHits 读取并校验命中行；任何坏行都整体失败，不返回部分结果。
func collectDocumentHits(ctx context.Context, rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}, limit int) ([]DocumentSearchHit, error) {
	hits := make([]DocumentSearchHit, 0, limit)
	for rows.Next() {
		var hit DocumentSearchHit
		if err := rows.Scan(&hit.DocumentID, &hit.VersionID, &hit.Sequence, &hit.HeadingPath,
			&hit.StartByte, &hit.EndByte, &hit.StartLine, &hit.EndLine, &hit.Content, &hit.Distance); err != nil {
			return nil, documentError(ctx, "decode document search result", err)
		}
		// Store 发布会拒绝零向量，但直接 SQL 或异常数据仍可能产生非有限距离。
		if math.IsNaN(hit.Distance) || math.IsInf(hit.Distance, 0) {
			return nil, documentError(ctx, "validate document search distance", errors.New("store: search distance is not finite"))
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, documentError(ctx, "read document search results", err)
	}
	return hits, nil
}

func validateModelDocumentSearch(p SearchModelChunksParams) error {
	if err := validateSearchInput(p.TenantID, p.EmbeddingModel, p.EmbeddingDigest,
		p.EmbeddingDimensions, p.Limit, p.Embedding); err != nil {
		return err
	}
	if len(p.AllowedVersions) == 0 {
		return invalidInput("allowed_versions")
	}
	for _, ref := range p.AllowedVersions {
		if ref.DocumentID == "" || !validText(ref.DocumentID) {
			return invalidInput("allowed_versions")
		}
		if ref.VersionID == "" || !validText(ref.VersionID) {
			return invalidInput("allowed_versions")
		}
	}
	return nil
}

func validateDocumentSearch(p SearchDocumentChunksParams) error {
	return validateSearchInput(p.TenantID, p.EmbeddingModel, p.EmbeddingDigest,
		p.EmbeddingDimensions, p.Limit, p.Embedding)
}

func validateSearchInput(tenantID, embeddingModel, embeddingDigest string,
	embeddingDimensions, limit int, embedding []float32) error {
	if strings.TrimSpace(tenantID) == "" || !validText(tenantID) {
		return invalidInput("tenant_id")
	}
	if strings.TrimSpace(embeddingModel) == "" || !validText(embeddingModel) {
		return invalidInput("embedding_model")
	}
	if !documentHexDigest(embeddingDigest) {
		return invalidInput("embedding_digest")
	}
	if embeddingDimensions != documentDimensions {
		return invalidInput("embedding_dimensions")
	}
	if limit < 1 || limit > maxDocumentSearchLimit {
		return invalidInput("limit")
	}
	if len(embedding) != embeddingDimensions {
		return invalidInput("embedding")
	}
	nonzero := false
	for _, value := range embedding {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return invalidInput("embedding")
		}
		nonzero = nonzero || value != 0
	}
	if !nonzero {
		return invalidInput("embedding")
	}
	return nil
}
