package document

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

const (
	MaxSearchQueryBytes = 8 << 10
	MaxSearchQueryRunes = 200
	MaxSearchLimit      = 20
)

var (
	ErrSearchConfig        = errors.New("document: search requires a store, positive timeout and the verified embedding model")
	ErrSearchContext       = errors.New("document: search context must not be nil")
	ErrInvalidSearchQuery  = errors.New("document: query must be valid UTF-8 without NUL, within 8 KiB raw and 1 to 200 trimmed characters")
	ErrInvalidSearchLimit  = errors.New("document: search limit must be between 1 and 20")
	ErrInvalidSearchTenant = errors.New("document: search tenant must be nonblank UTF-8 without NUL")
)

// Searcher 只编排问题向量化与只读查询，不负责配置加载或 Store 生命周期。
// 字段构造后不变，每次查询独立保存输入及结果，可以并发复用。
type Searcher struct {
	store   *store.Store
	client  *embedding.Client
	timeout time.Duration
}

// NewSearcher 只校验并复制配置，不联网，也不迁移数据库。
func NewSearcher(st *store.Store, cfg embedding.Config, timeout time.Duration) (*Searcher, error) {
	if st == nil || timeout <= 0 || !matchesEmbeddingConfig(cfg) {
		return nil, ErrSearchConfig
	}
	client, err := embedding.NewClient(cfg)
	if err != nil {
		return nil, searchFailure("configure search embedding", err)
	}
	return &Searcher{store: st, client: client, timeout: timeout}, nil
}

// NormalizeSearchQuery 先限制原始字节数，再校验并修剪；不能用大量空白绕过输入上限。
// 检索器和后续 CLI 共用此规则，不截断问题、不拼接额外提示词。
func NormalizeSearchQuery(query string) (string, error) {
	if len(query) > MaxSearchQueryBytes || !utf8.ValidString(query) || strings.ContainsRune(query, '\x00') {
		return "", ErrInvalidSearchQuery
	}
	query = strings.TrimSpace(query)
	if query == "" || utf8.RuneCountInString(query) > MaxSearchQueryRunes {
		return "", ErrInvalidSearchQuery
	}
	return query, nil
}

// ValidateSearchLimit 与 Store 的 1～20 条契约一致，在模型调用前拦截无效数量。
func ValidateSearchLimit(limit int) error {
	if limit < 1 || limit > MaxSearchLimit {
		return ErrInvalidSearchLimit
	}
	return nil
}

// Search 将一个问题转换成一个向量，再按固定模型身份查询当前版本的片段。
// 空候选是正常结果；模型或数据库故障必须返回错误，不能伪装成无候选。
func (s *Searcher) Search(ctx context.Context, tenantID, query string, limit int) ([]store.DocumentSearchHit, error) {
	if ctx == nil {
		return nil, ErrSearchContext
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, searchFailure("start search", err)
	}
	// 在任何网络调用之前拒绝非法输入。租户是身份字段，不能修剪后匹配另一租户。
	if strings.TrimSpace(tenantID) == "" || !utf8.ValidString(tenantID) || strings.ContainsRune(tenantID, '\x00') {
		return nil, ErrInvalidSearchTenant
	}
	query, err := NormalizeSearchQuery(query)
	if err != nil {
		return nil, err
	}
	if err := ValidateSearchLimit(limit); err != nil {
		return nil, err
	}
	// Embed 内部的模型检查和推理受自身超时约束，同时继承本次检索的总截止时间。
	// 模型计算期间不访问数据库、不持有事务，失败不重试。
	batch, err := s.client.Embed(ctx, []string{query})
	if err != nil {
		return nil, searchFailure("embed query", err)
	}
	if err := validateEmbeddingBatch(batch, 1); err != nil {
		return nil, searchFailure("validate query embedding", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, searchFailure("before document search", err)
	}
	// 不重新开始总预算；Store 只能在剩余时间和数据库操作超时中取更短者。
	hits, err := s.store.SearchDocumentChunks(ctx, store.SearchDocumentChunksParams{
		TenantID: tenantID, Embedding: batch.Vectors[0],
		EmbeddingModel: embeddingModel, EmbeddingDigest: embeddingDigest,
		EmbeddingDimensions: embeddingDimensions, Limit: limit,
	})
	if err != nil {
		return nil, searchFailure("search document chunks", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, searchFailure("finish search", err)
	}
	return hits, nil
}

// 仅格式化固定操作名，不输出问题、配置或底层诊断；原始分类仍可通过 Is/As 判断。
type searchError struct {
	op    string
	cause error
}

func (e *searchError) Error() string    { return "document: " + e.op + " failed" }
func (e *searchError) GoString() string { return e.Error() }
func (e *searchError) Unwrap() error    { return e.cause }

func searchFailure(op string, cause error) error { return &searchError{op: op, cause: cause} }
