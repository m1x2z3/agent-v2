package store

import (
	"context"
	"errors"
	"math"
	"strings"
)

const maxDocumentSearchLimit = 20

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
	hits := make([]DocumentSearchHit, 0, p.Limit)
	for rows.Next() {
		var hit DocumentSearchHit
		if err := rows.Scan(&hit.DocumentID, &hit.VersionID, &hit.Sequence, &hit.HeadingPath,
			&hit.StartByte, &hit.EndByte, &hit.StartLine, &hit.EndLine, &hit.Content, &hit.Distance); err != nil {
			return nil, documentError(opCtx, "decode document search result", err)
		}
		// Store 发布会拒绝零向量，但直接 SQL 或异常数据仍可能产生非有限距离。
		// 不跳过坏行，也不把之前读到的片段当成一次完整成功。
		if math.IsNaN(hit.Distance) || math.IsInf(hit.Distance, 0) {
			return nil, documentError(opCtx, "validate document search distance", errors.New("store: search distance is not finite"))
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, documentError(opCtx, "read document search results", err)
	}
	if err := opCtx.Err(); err != nil {
		return nil, documentError(opCtx, "finish document search", err)
	}
	return hits, nil
}

func validateDocumentSearch(p SearchDocumentChunksParams) error {
	if strings.TrimSpace(p.TenantID) == "" || !validText(p.TenantID) {
		return invalidInput("tenant_id")
	}
	if strings.TrimSpace(p.EmbeddingModel) == "" || !validText(p.EmbeddingModel) {
		return invalidInput("embedding_model")
	}
	if !documentHexDigest(p.EmbeddingDigest) {
		return invalidInput("embedding_digest")
	}
	if p.EmbeddingDimensions != documentDimensions {
		return invalidInput("embedding_dimensions")
	}
	if p.Limit < 1 || p.Limit > maxDocumentSearchLimit {
		return invalidInput("limit")
	}
	if len(p.Embedding) != p.EmbeddingDimensions {
		return invalidInput("embedding")
	}
	nonzero := false
	for _, value := range p.Embedding {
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
