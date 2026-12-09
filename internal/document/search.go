package document

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/config"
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
	// ErrModelAccessNotApproved 表示当前团队没有任何可外发的文档版本；
	// 这是许可不足，不是“无召回”，也不能回退到其他版本或团队。
	ErrModelAccessNotApproved = errors.New("document: no approved model-access versions for tenant")
)

// Searcher 只编排问题向量化与只读查询，不负责配置加载或 Store 生命周期。
// 字段构造后不变，每次查询独立保存输入及结果，可以并发复用。
type Searcher struct {
	store       *store.Store
	client      *embedding.Client
	timeout     time.Duration
	modelAccess *config.DocumentModelAccessAllowlist
}

// NewSearcher 构造本地授权检索器；模型外发路径需要显式注入白名单。
// 只校验并复制配置，不联网，也不迁移数据库。
func NewSearcher(st *store.Store, cfg embedding.Config, timeout time.Duration) (*Searcher, error) {
	return newSearcher(st, cfg, timeout, nil)
}

// NewSearcherWithModelAccess 在本地检索能力之外注入只读的模型外发白名单。
// 未注入或团队无批准时，模型专用路径返回 ErrModelAccessNotApproved。
func NewSearcherWithModelAccess(
	st *store.Store,
	cfg embedding.Config,
	timeout time.Duration,
	access *config.DocumentModelAccessAllowlist,
) (*Searcher, error) {
	return newSearcher(st, cfg, timeout, access)
}

func newSearcher(
	st *store.Store,
	cfg embedding.Config,
	timeout time.Duration,
	access *config.DocumentModelAccessAllowlist,
) (*Searcher, error) {
	if st == nil || timeout <= 0 || !matchesEmbeddingConfig(cfg) {
		return nil, ErrSearchConfig
	}
	client, err := embedding.NewClient(cfg)
	if err != nil {
		return nil, searchFailure("configure search embedding", err)
	}
	return &Searcher{store: st, client: client, timeout: timeout, modelAccess: access}, nil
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

// Search 走本地授权检索：只读取当前团队、当前生效且模型身份兼容的片段，
// 不受对话模型外发白名单限制。
func (s *Searcher) Search(ctx context.Context, tenantID, query string, limit int) ([]store.DocumentSearchHit, error) {
	return s.search(ctx, tenantID, query, limit, false)
}

// SearchForModel 走模型外发路径：只有当前团队已批准的具体版本可以进入候选，
// 且在 SQL 排序与 Top-K 之前过滤；无批准时返回 ErrModelAccessNotApproved，
// 有批准但无候选时按获批范围内无召回返回空结果，不退回旧版本或其他团队。
func (s *Searcher) SearchForModel(ctx context.Context, tenantID, query string, limit int) ([]store.DocumentSearchHit, error) {
	return s.search(ctx, tenantID, query, limit, true)
}

func (s *Searcher) search(
	ctx context.Context,
	tenantID, query string,
	limit int,
	forModel bool,
) ([]store.DocumentSearchHit, error) {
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

	var approved []config.DocumentModelAccessVersion
	if forModel {
		// 许可检查在向量化之前：无批准的团队不发起 Embedding 或 SQL。
		if s.modelAccess != nil {
			approved = s.modelAccess.ForTenant(tenantID)
		}
		if len(approved) == 0 {
			return nil, ErrModelAccessNotApproved
		}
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

	var hits []store.DocumentSearchHit
	if forModel {
		refs := make([]store.DocumentVersionRef, 0, len(approved))
		for _, entry := range approved {
			refs = append(refs, store.DocumentVersionRef{
				DocumentID: entry.DocumentID,
				VersionID:  entry.VersionID,
			})
		}
		hits, err = s.store.SearchModelDocumentChunks(ctx, store.SearchModelChunksParams{
			TenantID: tenantID, Embedding: batch.Vectors[0],
			EmbeddingModel: embeddingModel, EmbeddingDigest: embeddingDigest,
			EmbeddingDimensions: embeddingDimensions, Limit: limit,
			AllowedVersions: refs,
		})
	} else {
		hits, err = s.store.SearchDocumentChunks(ctx, store.SearchDocumentChunksParams{
			TenantID: tenantID, Embedding: batch.Vectors[0],
			EmbeddingModel: embeddingModel, EmbeddingDigest: embeddingDigest,
			EmbeddingDimensions: embeddingDimensions, Limit: limit,
		})
	}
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
