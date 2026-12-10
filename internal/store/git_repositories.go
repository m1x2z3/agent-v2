package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxGitRepositoryIDBytes   = 64
	maxGitRepositoryNameRunes = 200
	maxGitRepositoryPathBytes = 2048
	maxGitRepositoryIdentity  = 128
	// 与可信身份 ID 的既有上限保持一致，避免 Store 反向依赖 auth 包。
	maxGitRepositoryTenantBytes = 4096
)

var (
	// ErrGitRepositoryConflict 表示同一 ID、路径或目录身份已绑定到不同不可变字段。
	ErrGitRepositoryConflict = errors.New("store: git repository conflict")
	// ErrGitRepositoryTenantNotFound 表示登记时目标团队不存在。
	ErrGitRepositoryTenantNotFound = errors.New("store: git repository tenant not found")
	// ErrGitRepositoryNotFound 表示按团队和 ID 没有匹配记录；不等同于查询故障。
	ErrGitRepositoryNotFound = errors.New("store: git repository not found")
)

// GitRepositoryRegistration 是登记端已完成本机目录校验后的不可变字段。
// 启用状态不由登记参数提供：新建默认启用，重复登记保持现状。
type GitRepositoryRegistration struct {
	RepositoryID      string
	TenantID          string
	Name              string
	LocalPath         string
	DirectoryIdentity string
}

// GitRepositoryRegisterResult 只说明本次是否新建；重复登记成功时 Created 为 false。
type GitRepositoryRegisterResult struct {
	Created bool
}

// validGitRepositoryID 与迁移约束一致：1～64 字节，首字符小写字母或数字。
func validGitRepositoryID(value string) bool {
	if len(value) == 0 || len(value) > maxGitRepositoryIDBytes {
		return false
	}
	c := value[0]
	if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// validGitRepositoryText 拒绝无效 UTF-8、NUL 与控制字符；只校验不修剪。
func validGitRepositoryText(value string) bool {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validGitDirectoryIdentity 只接受规范十进制 device:inode，不接受前导零变体。
func validGitDirectoryIdentity(value string) bool {
	if len(value) == 0 || len(value) > maxGitRepositoryIdentity {
		return false
	}
	device, inode, ok := strings.Cut(value, ":")
	if !ok || device == "" || inode == "" {
		return false
	}
	for _, part := range []string{device, inode} {
		if strings.Trim(part, "0123456789") != "" {
			return false
		}
		if _, err := strconv.ParseUint(part, 10, 64); err != nil {
			return false
		}
		if part != "0" && strings.HasPrefix(part, "0") {
			return false
		}
	}
	// 重新格式化可拒绝 +0、00 等非规范写法。
	return value == device+":"+inode
}

// ValidateGitRepositoryRegistration 按数据库约束校验登记参数，不回显字段值。
func ValidateGitRepositoryRegistration(params GitRepositoryRegistration) error {
	if !validGitRepositoryID(params.RepositoryID) {
		return invalidInput("repository_id")
	}
	if len(params.TenantID) > maxGitRepositoryTenantBytes || strings.TrimSpace(params.TenantID) == "" ||
		!validGitRepositoryText(params.TenantID) || strings.ContainsAny(params.TenantID, "*?[]") {
		return invalidInput("tenant_id")
	}
	if strings.TrimSpace(params.Name) == "" || !validGitRepositoryText(params.Name) ||
		utf8.RuneCountInString(params.Name) > maxGitRepositoryNameRunes {
		return invalidInput("name")
	}
	if !validGitRepositoryText(params.LocalPath) || !filepath.IsAbs(params.LocalPath) ||
		len(params.LocalPath) > maxGitRepositoryPathBytes {
		return invalidInput("local_path")
	}
	if !validGitDirectoryIdentity(params.DirectoryIdentity) {
		return invalidInput("directory_identity")
	}
	return nil
}

// RegisterGitRepository 插入一条默认启用的仓库绑定。
//
// 幂等规则：ID、团队、名称、规范路径和目录身份全部相同视为成功且不改变启用状态；
// 任一不可变字段不同则返回冲突。路径/目录身份被其他 ID 占用同样是冲突，
// 由数据库唯一约束保证并发登记不会产生两条记录。
func (s *Store) RegisterGitRepository(ctx context.Context, params GitRepositoryRegistration) (GitRepositoryRegisterResult, error) {
	if err := ValidateGitRepositoryRegistration(params); err != nil {
		return GitRepositoryRegisterResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return GitRepositoryRegisterResult{}, fmt.Errorf("store: register git repository: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return GitRepositoryRegisterResult{}, errors.New("store: register git repository failed")
	}

	_, err := s.pool.Exec(opCtx, `
		insert into git_repositories
			(repository_id, tenant_id, name, local_path, directory_identity)
		values ($1, $2, $3, $4, $5)`,
		params.RepositoryID, params.TenantID, params.Name,
		params.LocalPath, params.DirectoryIdentity)
	if err == nil {
		return GitRepositoryRegisterResult{Created: true}, nil
	}
	if opCtx.Err() != nil {
		return GitRepositoryRegisterResult{}, fmt.Errorf("store: register git repository: %w", opCtx.Err())
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Severity != "ERROR" {
		return GitRepositoryRegisterResult{}, gitRepositoryOpError("register git repository", err)
	}
	switch pgErr.Code {
	case "23503":
		return GitRepositoryRegisterResult{}, errors.Join(
			ErrGitRepositoryTenantNotFound, gitRepositoryOpError("register git repository", err))
	case "23505":
		return s.resolveGitRepositoryRegisterConflict(opCtx, params, err)
	}
	return GitRepositoryRegisterResult{}, gitRepositoryOpError("register git repository", err)
}

// resolveGitRepositoryRegisterConflict 只在唯一约束失败后读取已存在记录。
// 同 ID 且不可变字段一致才幂等成功；路径/身份被其他 ID 占用或字段不同均为冲突。
func (s *Store) resolveGitRepositoryRegisterConflict(
	ctx context.Context, params GitRepositoryRegistration, cause error,
) (GitRepositoryRegisterResult, error) {
	var tenantID, name, localPath, identity string
	err := s.pool.QueryRow(ctx, `
		select tenant_id, name, local_path, directory_identity
		from git_repositories where repository_id = $1`, params.RepositoryID).
		Scan(&tenantID, &name, &localPath, &identity)
	if errors.Is(err, pgx.ErrNoRows) {
		// 路径或目录身份已被其他 ID 占用，不能覆盖或复用。
		return GitRepositoryRegisterResult{}, errors.Join(
			ErrGitRepositoryConflict, gitRepositoryOpError("register git repository", cause))
	}
	if err != nil {
		return GitRepositoryRegisterResult{}, gitRepositoryOpError("check existing git repository", err)
	}
	if tenantID != params.TenantID || name != params.Name ||
		localPath != params.LocalPath || identity != params.DirectoryIdentity {
		return GitRepositoryRegisterResult{}, errors.Join(
			ErrGitRepositoryConflict, gitRepositoryOpError("register git repository", cause))
	}
	// 完全相同登记不更新时间、不改变启用状态。
	return GitRepositoryRegisterResult{Created: false}, nil
}

// SetGitRepositoryEnabled 按团队和仓库 ID 更新启用状态。
// 重复设置同一状态仍成功；无匹配记录返回 ErrGitRepositoryNotFound。
func (s *Store) SetGitRepositoryEnabled(ctx context.Context, tenantID, repositoryID string, enabled bool) error {
	if len(tenantID) > maxGitRepositoryTenantBytes || strings.TrimSpace(tenantID) == "" ||
		!validGitRepositoryText(tenantID) || strings.ContainsAny(tenantID, "*?[]") {
		return invalidInput("tenant_id")
	}
	if !validGitRepositoryID(repositoryID) {
		return invalidInput("repository_id")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("store: set git repository status: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return errors.New("store: set git repository status failed")
	}

	tag, err := s.pool.Exec(opCtx, `
		update git_repositories set enabled = $3, updated_at = now()
		where tenant_id = $1 and repository_id = $2`,
		tenantID, repositoryID, enabled)
	if err != nil {
		if opCtx.Err() != nil {
			return fmt.Errorf("store: set git repository status: %w", opCtx.Err())
		}
		return gitRepositoryOpError("set git repository status", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrGitRepositoryNotFound
	}
	return nil
}

// gitRepositoryOpError 保留 cause 供 errors.Is/As，但格式化不输出数据库诊断。
type gitRepositoryOpErrorType struct {
	op    string
	cause error
}

func (e *gitRepositoryOpErrorType) Error() string { return "store: " + e.op + " failed" }

func (e *gitRepositoryOpErrorType) Unwrap() error { return e.cause }

func gitRepositoryOpError(op string, cause error) error {
	return &gitRepositoryOpErrorType{op: op, cause: cause}
}

// GitRepository 是查库得到的只读仓库记录；字段与迁移一一对应。
type GitRepository struct {
	RepositoryID      string
	TenantID          string
	Name              string
	LocalPath         string
	DirectoryIdentity string
	Enabled           bool
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// ErrInvalidGitRepositoryData 表示数据库中的仓库记录不满足字段约束。
var ErrInvalidGitRepositoryData = errors.New("store: invalid git repository data")

// validateStoredGitRepository 校验从数据库读出的记录，防止绕过应用层写入的脏数据。
func validateStoredGitRepository(repo GitRepository) error {
	if !validGitRepositoryID(repo.RepositoryID) {
		return ErrInvalidGitRepositoryData
	}
	if len(repo.TenantID) > maxGitRepositoryTenantBytes || strings.TrimSpace(repo.TenantID) == "" ||
		!validGitRepositoryText(repo.TenantID) || strings.ContainsAny(repo.TenantID, "*?[]") {
		return ErrInvalidGitRepositoryData
	}
	if strings.TrimSpace(repo.Name) == "" || !validGitRepositoryText(repo.Name) ||
		utf8.RuneCountInString(repo.Name) > maxGitRepositoryNameRunes {
		return ErrInvalidGitRepositoryData
	}
	if !validGitRepositoryText(repo.LocalPath) || !filepath.IsAbs(repo.LocalPath) ||
		len(repo.LocalPath) > maxGitRepositoryPathBytes {
		return ErrInvalidGitRepositoryData
	}
	if !validGitDirectoryIdentity(repo.DirectoryIdentity) {
		return ErrInvalidGitRepositoryData
	}
	if !repo.Enabled || repo.CreatedAt.IsZero() || repo.UpdatedAt.IsZero() ||
		repo.UpdatedAt.Before(repo.CreatedAt) {
		return ErrInvalidGitRepositoryData
	}
	return nil
}

// GetEnabledGitRepository 一次参数化查询同时限定团队、仓库 ID 和启用状态。
// 不存在/停用/跨团队统一返回 ErrGitRepositoryNotFound；数据库故障与非法记录单独返回，
// 绝不把故障伪装成未找到，也不回退环境配置。
func (s *Store) GetEnabledGitRepository(ctx context.Context, tenantID, repositoryID string) (GitRepository, error) {
	if len(tenantID) > maxGitRepositoryTenantBytes || strings.TrimSpace(tenantID) == "" ||
		!validGitRepositoryText(tenantID) || strings.ContainsAny(tenantID, "*?[]") {
		return GitRepository{}, invalidInput("tenant_id")
	}
	if !validGitRepositoryID(repositoryID) {
		return GitRepository{}, invalidInput("repository_id")
	}
	if err := ctx.Err(); err != nil {
		return GitRepository{}, fmt.Errorf("store: get enabled git repository: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return GitRepository{}, errors.New("store: get enabled git repository failed")
	}

	var repo GitRepository
	err := s.pool.QueryRow(opCtx, `
		select repository_id, tenant_id, name, local_path, directory_identity,
		       enabled, created_at, updated_at
		from git_repositories
		where tenant_id = $1 and repository_id = $2 and enabled = true`,
		tenantID, repositoryID).
		Scan(&repo.RepositoryID, &repo.TenantID, &repo.Name, &repo.LocalPath,
			&repo.DirectoryIdentity, &repo.Enabled, &repo.CreatedAt, &repo.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return GitRepository{}, ErrGitRepositoryNotFound
	}
	if err != nil {
		if opCtx.Err() != nil {
			return GitRepository{}, fmt.Errorf("store: get enabled git repository: %w", opCtx.Err())
		}
		return GitRepository{}, gitRepositoryOpError("get enabled git repository", err)
	}
	if err := validateStoredGitRepository(repo); err != nil {
		return GitRepository{}, err
	}
	return repo, nil
}
