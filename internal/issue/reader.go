package issue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agent-v2/internal/store"
)

// ErrReaderConfig 表示 Reader 缺少必要依赖或超时配置非法。
var ErrReaderConfig = errors.New("issue: reader requires a store and positive timeout")

// ErrModelAccessNotApproved 表示 Issue 存在但当前团队没有批准该编号及内容哈希外发。
// 它必须与“未找到”、数据库故障和权限不足区分，不能伪装成正常未找到。
var ErrModelAccessNotApproved = errors.New("issue: model access not approved")

// IssueStore 是 Reader 需要的最小查询能力；由 Store 实现，测试使用确定性 Fake。
type IssueStore interface {
	GetIssue(ctx context.Context, tenantID, issueID string) (store.Issue, error)
}

// ModelAccess 只回答“该团队/编号/内容哈希是否已批准外发”；nil 表示没有任何批准。
type ModelAccess interface {
	IsApproved(tenantID, issueID, contentHash string) bool
}

// ApprovedIssue 是工具可安全使用的查询结果；未找到时 Issue 为零值且 ContentHash 为空。
type ApprovedIssue struct {
	Found       bool
	Issue       store.Issue
	ContentHash string
}

// Reader 编排“按可信团队查询 + 外发批准检查”，不提供通用 Repository 或写入能力。
// 构造后只读，可并发复用；每次查询独立持有输入和结果。
type Reader struct {
	issues  IssueStore
	access  ModelAccess
	timeout time.Duration
}

// NewReader 校验依赖并复制超时；access 允许为 nil，表示不批准任何已有内容。
func NewReader(issues IssueStore, access ModelAccess, timeout time.Duration) (*Reader, error) {
	if issues == nil || timeout <= 0 {
		return nil, ErrReaderConfig
	}
	return &Reader{issues: issues, access: access, timeout: timeout}, nil
}

// LookupApprovedIssue 先按可信团队精确查询，只有记录存在时才计算内容哈希并检查外发批准。
// 因此“未找到”不要求白名单包含不存在的编号，也不会因缺少批准而变成未找到。
func (r *Reader) LookupApprovedIssue(ctx context.Context, tenantID, issueID string) (ApprovedIssue, error) {
	if ctx == nil {
		return ApprovedIssue{}, errors.New("issue: lookup requires a context")
	}
	if r == nil || r.issues == nil || r.timeout <= 0 {
		return ApprovedIssue{}, ErrReaderConfig
	}
	if err := ctx.Err(); err != nil {
		return ApprovedIssue{}, readerError("lookup issue", err)
	}

	// 查询与哈希校验共享 Reader 上限，同时继承整请求剩余期限。
	opCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	item, err := r.issues.GetIssue(opCtx, tenantID, issueID)
	// 依赖可能在预算耗尽时仍返回记录或未找到；先检查局部期限，
	// 不能依赖外层父 Context 发现 Reader 自己的超时，同时保留查询错误原因。
	if ctxErr := opCtx.Err(); ctxErr != nil {
		return ApprovedIssue{}, readerError("lookup issue", errors.Join(ctxErr, err))
	}
	if err != nil {
		if errors.Is(err, store.ErrIssueNotFound) {
			return ApprovedIssue{Found: false}, nil
		}
		if errors.Is(err, store.ErrIssueNotSeed) {
			// 新建记录不是可外发种子；保持存在性与外发拒绝的既有语义。
			return ApprovedIssue{}, ErrModelAccessNotApproved
		}
		// 数据库故障、存量数据非法或输入非法都保留 errors.Is 分类，但不回显诊断。
		return ApprovedIssue{}, readerError("lookup issue", err)
	}

	// 从实际读取的字段重新计算，不信任数据库缓存或调用方提供的摘要。
	hash, err := store.IssueContentHash(item)
	if ctxErr := opCtx.Err(); ctxErr != nil {
		return ApprovedIssue{}, readerError("hash issue", errors.Join(ctxErr, err))
	}
	if err != nil {
		return ApprovedIssue{}, readerError("hash issue", store.ErrInvalidIssueData)
	}
	approved := r.access != nil && r.access.IsApproved(tenantID, issueID, hash)
	// 批准校验也占用同一预算；过期时不发布成功结果，也不误报为缺少批准。
	if err := opCtx.Err(); err != nil {
		return ApprovedIssue{}, readerError("approve issue", err)
	}
	if !approved {
		// 未批准内容不进入结果、后续模型请求或 Run 工具快照。
		return ApprovedIssue{}, ErrModelAccessNotApproved
	}
	return ApprovedIssue{Found: true, Issue: item, ContentHash: hash}, nil
}

// issueReaderError 只格式化固定操作名；cause 仅供 errors.Is/As，禁止单独输出底层诊断。
type issueReaderError struct {
	op    string
	cause error
}

func (e *issueReaderError) Error() string { return fmt.Sprintf("issue: %s failed", e.op) }

func (e *issueReaderError) Unwrap() error { return e.cause }

func readerError(op string, cause error) error {
	return &issueReaderError{op: op, cause: cause}
}
