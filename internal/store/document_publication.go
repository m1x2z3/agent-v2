package store

import (
	"context"
	"errors"
	"math"

	"github.com/jackc/pgx/v5"
)

// PublishDocumentVersion 原子发布完整版本或重新启用历史版本。
// 调用期间参数必须只读。所有校验、模型调用应在事务外完成；这里不调用模型。
func (s *Store) PublishDocumentVersion(ctx context.Context, p PublishDocumentParams) (result DocumentPublishResult, retErr error) {
	if err := validateDocumentPublication(p); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, documentError(ctx, "publish document", err)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return result, storeOpError(opCtx, "publish document")
	}
	// 显式使用 READ COMMITTED，保证首次创建冲突等待结束后能读到获胜方。
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, documentError(opCtx, "begin document publication", err)
	}
	defer cleanupDocumentTx(tx, &result, &retErr)

	created := false
	if p.ExpectedRevision == 0 && p.Version != nil {
		// 当前版本外键延迟检查，首次创建可先占据父行再插入完整版本。
		// 不使用 DO UPDATE，避免竞争失败者修改已有文档的时间或修订号。
		tag, err := tx.Exec(opCtx, `
			insert into documents (tenant_id, id, current_version_id)
			values ($1,$2,$3) on conflict (tenant_id,id) do nothing`,
			p.TenantID, p.DocumentID, p.VersionID)
		if err != nil {
			return result, documentError(opCtx, "create document", err)
		}
		created = tag.RowsAffected() == 1
	}

	var current string
	var revision int64
	err = tx.QueryRow(opCtx, `
		select current_version_id, revision from documents
		where tenant_id=$1 and id=$2 for update`, p.TenantID, p.DocumentID,
	).Scan(&current, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		if p.ExpectedRevision == 0 {
			return result, ErrDocumentVersionMissing
		}
		return result, ErrDocumentConflict
	}
	if err != nil {
		return result, documentError(opCtx, "lock document", err)
	}

	var count int
	err = tx.QueryRow(opCtx, `
		select chunk_count from document_versions
		where tenant_id=$1 and document_id=$2 and id=$3`,
		p.TenantID, p.DocumentID, p.VersionID).Scan(&count)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, documentError(opCtx, "read candidate version", err)
	}
	if !created && current == p.VersionID && exists {
		// 同目标已经生效优先于 revision 检查：并发相同请求只产生一个版本。
		// 只读事务由 defer 回滚，不更新任何业务字段。
		return DocumentPublishResult{DocumentUnchanged, p.VersionID, count, revision}, nil
	}
	if !created && revision != p.ExpectedRevision {
		return result, ErrDocumentConflict
	}
	if !created && revision == math.MaxInt64 {
		return result, ErrDocumentRevisionLimit
	}

	status := DocumentReactivated
	if !exists {
		if p.Version == nil {
			return result, ErrDocumentVersionMissing
		}
		if err := insertDocumentVersion(opCtx, tx, p); err != nil {
			return result, err
		}
		count = len(p.Version.Chunks)
		status = DocumentUpdated
	}
	if created {
		status = DocumentCreated
	} else {
		// 历史版本与 Chunk 永不 UPDATE；只改父行指针并递增 revision。
		// revision 能识别 A -> B -> A，单比较 current_version_id 无法识别。
		err = tx.QueryRow(opCtx, `
			update documents set current_version_id=$3, revision=revision+1, updated_at=clock_timestamp()
			where tenant_id=$1 and id=$2 returning revision`,
			p.TenantID, p.DocumentID, p.VersionID).Scan(&revision)
		if err != nil {
			return result, documentError(opCtx, "activate document version", err)
		}
	}
	if err := commitDocument(opCtx, tx); err != nil {
		return result, err
	}
	return DocumentPublishResult{status, p.VersionID, count, revision}, nil
}

func insertDocumentVersion(ctx context.Context, tx pgx.Tx, p PublishDocumentParams) error {
	v := p.Version
	if _, err := tx.Exec(ctx, `
		insert into document_versions
		    (tenant_id,document_id,id,format,content,file_hash,chunking_strategy,
		     embedding_model,embedding_digest,embedding_dimensions,chunk_count)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		p.TenantID, p.DocumentID, p.VersionID, v.Key.Format, v.Content, v.Key.FileHash,
		v.Key.ChunkingStrategy, v.Key.EmbeddingModel, v.Key.EmbeddingDigest,
		v.Key.EmbeddingDimensions, len(v.Chunks),
	); err != nil {
		return documentError(ctx, "insert document version", err)
	}

	// 已有 pgx Batch 一次发送全部参数化写入，不新增向量 SDK 或逐段网络往返。
	// real[] 转 public.vector 与已验收 smoke 的编码一致；空路径不能编码成 NULL。
	batch := &pgx.Batch{}
	for _, c := range v.Chunks {
		path := c.HeadingPath
		if path == nil {
			path = []string{}
		}
		batch.Queue(`
			insert into chunks (tenant_id,document_id,version_id,sequence,heading_path,
			                    start_byte,end_byte,start_line,end_line,content,embedding)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::real[]::public.vector)`,
			p.TenantID, p.DocumentID, p.VersionID, c.Sequence, path,
			c.StartByte, c.EndByte, c.StartLine, c.EndLine, c.Content, c.Embedding)
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return documentError(ctx, "insert document chunks", err)
	}
	return nil
}
