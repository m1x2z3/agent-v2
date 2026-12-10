package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agent-v2/internal/store"
)

var (
	// ErrInvalidReaderConfig 表示 Reader 缺少 Store/Git 客户端或超时非法。
	ErrInvalidReaderConfig = errors.New("gitrepo: reader requires store, client and positive timeout")
	// ErrRepositoryUnavailable 表示仓库不存在、停用或不属于当前团队。
	// 三者对外使用同一错误，避免泄露仓库是否存在或其他团队归属。
	ErrRepositoryUnavailable = errors.New("gitrepo: repository unavailable")
	// ErrModelAccessNotApproved 表示结果中至少一个提交未获当前团队/仓库批准。
	ErrModelAccessNotApproved = errors.New("gitrepo: model access not approved")
	// ErrGitReadTimeout 表示 Git 读取预算在父请求仍有效时耗尽。
	ErrGitReadTimeout = errors.New("gitrepo: read timeout")
)

// RepositoryStore 是 Reader 需要的最小查询能力；由 Store 实现，测试使用 Fake。
type RepositoryStore interface {
	GetEnabledGitRepository(ctx context.Context, tenantID, repositoryID string) (store.GitRepository, error)
}

// CommitAccess 只回答三元组是否已批准外发；nil 表示没有任何批准。
type CommitAccess interface {
	IsApproved(tenantID, repositoryID, commitID string) bool
}

// RecentCommits 是工具可安全使用的快照；RepositoryID 来自可信身份查询结果。
type RecentCommits struct {
	RepositoryID string
	Commits      []Commit
}

// Reader 编排“按团队查库 → 目录复查 → 读取 main → 整批外发检查”。
// 每次调用独立查库与读取，不缓存仓库绑定，也不维护共享的当前仓库字段。
type Reader struct {
	store   RepositoryStore
	client  *Client
	access  CommitAccess
	timeout time.Duration
}

// NewReader 校验依赖并复制预算；access 允许为 nil，表示不批准任何提交。
func NewReader(repoStore RepositoryStore, client *Client, access CommitAccess, timeout time.Duration) (*Reader, error) {
	if repoStore == nil || client == nil || timeout <= 0 {
		return nil, ErrInvalidReaderConfig
	}
	return &Reader{store: repoStore, client: client, access: access, timeout: timeout}, nil
}

// ListRecentCommits 先按可信团队查询启用仓库，再复核目录身份与仓库边界，
// 最后读取 main 第一父链。任一提交未批准时整次返回 ErrModelAccessNotApproved。
func (r *Reader) ListRecentCommits(ctx context.Context, tenantID, repositoryID string, limit int) (RecentCommits, error) {
	return r.readRecentCommits(ctx, tenantID, repositoryID, limit, true)
}

// PreviewRecentCommits 读取当前团队启用仓库的摘要，但不检查模型外发批准。
// 只允许在已通过 Admin 预览授权的调用方使用；它不能用于生成模型输入。
func (r *Reader) PreviewRecentCommits(ctx context.Context, tenantID, repositoryID string, limit int) (RecentCommits, error) {
	return r.readRecentCommits(ctx, tenantID, repositoryID, limit, false)
}

// readRecentCommits 让预览与外发复用读取流程，并由完整操作持有唯一预算。
// 预览的权限仍由调用方限制为 Admin；只有外发模式需要逐条批准。
func (r *Reader) readRecentCommits(ctx context.Context, tenantID, repositoryID string, limit int, requireApproval bool) (RecentCommits, error) {
	if ctx == nil || r == nil || r.store == nil || r.client == nil || r.timeout <= 0 {
		return RecentCommits{}, ErrInvalidReaderConfig
	}
	if limit < minCommitLimit || limit > maxCommitLimit {
		return RecentCommits{}, ErrInvalidLimit
	}
	if err := ctx.Err(); err != nil {
		return RecentCommits{}, err
	}

	// 查库、目录复查、Git 读取、解析和外发批准共享预算，不在读取结束后提前释放。
	opCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	record, err := r.store.GetEnabledGitRepository(opCtx, tenantID, repositoryID)
	if errors.Is(err, store.ErrGitRepositoryNotFound) {
		// 不存在、停用、跨团队统一为不可用，不读取文件系统或 Git。
		return RecentCommits{}, ErrRepositoryUnavailable
	}
	if err != nil {
		return RecentCommits{}, r.readError(ctx, opCtx, "query repository", err)
	}
	if err := opCtx.Err(); err != nil {
		return RecentCommits{}, r.readError(ctx, opCtx, "query repository", err)
	}

	// 使用数据库中的规范路径与目录身份复核，防止登记后目录被替换。
	repo, err := OpenRegisteredRepository(opCtx, r.client, record.LocalPath, record.DirectoryIdentity)
	if err != nil {
		return RecentCommits{}, r.readError(ctx, opCtx, "open repository", err)
	}
	commits, err := ReadMainCommits(opCtx, r.client, repo, limit)
	if err != nil {
		return RecentCommits{}, r.readError(ctx, opCtx, "read commits", err)
	}

	if requireApproval {
		// 整批批准才可返回；批准前后都检查预算，拒绝取消或超时后的结果。
		for _, commit := range commits {
			if err := opCtx.Err(); err != nil {
				return RecentCommits{}, r.readError(ctx, opCtx, "approve commits", err)
			}
			approved := r.access != nil && r.access.IsApproved(tenantID, repositoryID, commit.ID)
			if err := opCtx.Err(); err != nil {
				return RecentCommits{}, r.readError(ctx, opCtx, "approve commits", err)
			}
			if !approved {
				return RecentCommits{}, ErrModelAccessNotApproved
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return RecentCommits{}, err
	}
	if err := opCtx.Err(); err != nil {
		return RecentCommits{}, ErrGitReadTimeout
	}
	return RecentCommits{RepositoryID: repositoryID, Commits: commits}, nil
}

// readError 区分父请求取消/超时与 Git 局部预算耗尽；其他失败只保留固定操作名。
func (r *Reader) readError(ctx, opCtx context.Context, op string, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
		return ErrGitReadTimeout
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return &gitReadError{op: op, cause: cause}
}

// gitReadError 保留 cause 供 errors.Is/As，但不把路径、stderr 或表结构拼进文本。
type gitReadError struct {
	op    string
	cause error
}

func (e *gitReadError) Error() string { return fmt.Sprintf("gitrepo: %s failed", e.op) }

func (e *gitReadError) Unwrap() error { return e.cause }
