package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxCommitSubjectBytes = 512
	minCommitLimit        = 1
	maxCommitLimit        = 20
)

var (
	// ErrInvalidRepository 表示目录不是独立、完整、非 bare 的 SHA-1 工作树。
	ErrInvalidRepository = errors.New("gitrepo: invalid repository")
	// ErrRepositoryIncomplete 表示浅克隆、部分克隆、外置对象或链接工作树。
	ErrRepositoryIncomplete = errors.New("gitrepo: repository is incomplete or linked")
	// ErrMainNotFound 表示缺少 refs/heads/main 或无法解析为提交。
	ErrMainNotFound = errors.New("gitrepo: main branch not found")
	// ErrInvalidCommitData 表示 Git 输出形状、提交 ID、标题或时间不合法。
	ErrInvalidCommitData = errors.New("gitrepo: invalid commit data")
	// ErrInvalidLimit 表示请求条数超出 1～20。
	ErrInvalidLimit = errors.New("gitrepo: invalid commit limit")
)

const maxRepositoryPathBytes = 2048

var (
	// ErrInvalidDirectory 表示路径不是可用的本地目录。
	ErrInvalidDirectory = errors.New("gitrepo: invalid repository directory")
	// ErrRepositoryIdentityMismatch 表示目录在登记后被替换或路径指向变化。
	ErrRepositoryIdentityMismatch = errors.New("gitrepo: repository directory identity changed")
)

// Directory 是经过符号链接解析的规范目录与其设备号/文件号身份。
type Directory struct {
	CanonicalPath string
	Identity      string
}

// ResolveDirectory 解析绝对路径、符号链接和目录身份，只做文件系统检查。
// 路径不修剪；返回的身份是规范十进制 device:inode。
func ResolveDirectory(path string) (Directory, error) {
	if path == "" || !utf8.ValidString(path) || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return Directory{}, ErrInvalidDirectory
	}
	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return Directory{}, ErrInvalidDirectory
	}
	resolved = filepath.Clean(resolved)
	if len(resolved) > maxRepositoryPathBytes {
		return Directory{}, ErrInvalidDirectory
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return Directory{}, ErrInvalidDirectory
	}
	identity, err := directoryIdentity(info)
	if err != nil {
		return Directory{}, ErrInvalidDirectory
	}
	return Directory{CanonicalPath: resolved, Identity: identity}, nil
}

// RecheckDirectory 重新解析登记路径并要求规范路径与目录身份都未变化。
func RecheckDirectory(storedPath, storedIdentity string) (Directory, error) {
	dir, err := ResolveDirectory(storedPath)
	if err != nil {
		return Directory{}, err
	}
	if dir.CanonicalPath != filepath.Clean(storedPath) || dir.Identity != storedIdentity {
		return Directory{}, ErrRepositoryIdentityMismatch
	}
	return dir, nil
}

// directoryIdentity 使用设备号与文件号标识同一物理目录，避免符号链接别名。
func directoryIdentity(info os.FileInfo) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("gitrepo: unsupported file identity")
	}
	return fmt.Sprintf("%d:%d", uint64(stat.Dev), uint64(stat.Ino)), nil
}

// Repository 是已通过边界检查的本地仓库；GitDir 固定为规范工作树下的 .git。
type Repository struct {
	CanonicalPath     string
	DirectoryIdentity string
	GitDir            string
}

// Commit 是允许外发的最小提交摘要。
type Commit struct {
	ID          string
	Subject     string
	CommittedAt time.Time
}

// InspectRepository 校验目录边界并返回规范化仓库信息。
// 只执行只读 Git 查询；任何失败都不回退父仓库、其他路径或环境配置。
func InspectRepository(ctx context.Context, client *Client, path string) (Repository, error) {
	dir, err := ResolveDirectory(path)
	if err != nil {
		return Repository{}, err
	}
	return inspectResolvedRepository(ctx, client, dir)
}

// OpenRegisteredRepository 复核登记路径与目录身份，再重新校验仓库边界。
func OpenRegisteredRepository(ctx context.Context, client *Client, storedPath, storedIdentity string) (Repository, error) {
	dir, err := RecheckDirectory(storedPath, storedIdentity)
	if err != nil {
		return Repository{}, err
	}
	return inspectResolvedRepository(ctx, client, dir)
}

func inspectResolvedRepository(ctx context.Context, client *Client, dir Directory) (Repository, error) {
	if ctx == nil {
		return Repository{}, ErrGitUnavailable
	}
	if err := ctx.Err(); err != nil {
		return Repository{}, err
	}
	gitPath := filepath.Join(dir.CanonicalPath, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		// 拒绝 .git 符号链接、.git 文件和不存在/非目录，避免链接工作树或父仓库回退。
		return Repository{}, ErrInvalidRepository
	}

	// .git 是普通目录并不保证 objects 也在本仓库内。
	// 在任何 Git 查询前拒绝对象目录及其内部链接，避免先读到外部对象再拒绝。
	if err := inspectObjectDirectory(ctx, filepath.Join(gitPath, "objects")); err != nil {
		return Repository{}, err
	}

	bare, err := gitText(ctx, client, dir.CanonicalPath, "rev-parse", "--is-bare-repository")
	if err != nil {
		return Repository{}, &gitReadError{op: "inspect bare repository", cause: err}
	}
	if bare != "false" {
		return Repository{}, ErrInvalidRepository
	}
	toplevel, err := gitText(ctx, client, dir.CanonicalPath, "rev-parse", "--show-toplevel")
	if err != nil {
		return Repository{}, &gitReadError{op: "inspect repository root", cause: err}
	}
	resolvedTop, err := filepath.EvalSymlinks(filepath.Clean(toplevel))
	if err != nil || filepath.Clean(resolvedTop) != dir.CanonicalPath {
		// 路径位于父仓库子目录时 show-toplevel 会指向上级，直接拒绝。
		return Repository{}, ErrInvalidRepository
	}
	gitDir, err := gitText(ctx, client, dir.CanonicalPath, "rev-parse", "--git-dir")
	if err != nil {
		return Repository{}, &gitReadError{op: "inspect git directory", cause: err}
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir.CanonicalPath, gitDir)
	}
	resolvedGitDir, err := filepath.EvalSymlinks(filepath.Clean(gitDir))
	if err != nil || filepath.Clean(resolvedGitDir) != gitPath {
		return Repository{}, ErrInvalidRepository
	}
	format, err := gitText(ctx, client, dir.CanonicalPath, "rev-parse", "--show-object-format")
	if err != nil {
		return Repository{}, &gitReadError{op: "inspect object format", cause: err}
	}
	if format != "sha1" {
		return Repository{}, ErrInvalidRepository
	}
	shallow, err := gitText(ctx, client, dir.CanonicalPath, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return Repository{}, &gitReadError{op: "inspect shallow repository", cause: err}
	}
	if shallow != "false" {
		return Repository{}, ErrRepositoryIncomplete
	}

	// 外置对象、grafts、浅克隆标记和链接工作树都直接拒绝。
	for _, marker := range []string{
		filepath.Join(gitPath, "objects", "info", "alternates"),
		filepath.Join(gitPath, "info", "grafts"),
		filepath.Join(gitPath, "shallow"),
		filepath.Join(gitPath, "commondir"),
	} {
		if _, err := os.Lstat(marker); err == nil {
			return Repository{}, ErrRepositoryIncomplete
		} else if !errors.Is(err, os.ErrNotExist) {
			return Repository{}, ErrRepositoryIncomplete
		}
	}
	keys, err := gitText(ctx, client, dir.CanonicalPath, "config", "--local", "--list", "--name-only")
	if err != nil {
		return Repository{}, &gitReadError{op: "inspect repository configuration", cause: err}
	}
	for _, line := range strings.Split(keys, "\n") {
		key := strings.ToLower(strings.TrimSpace(line))
		if key == "extensions.partialclone" ||
			(strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".promisor")) {
			return Repository{}, ErrRepositoryIncomplete
		}
	}
	return Repository{CanonicalPath: dir.CanonicalPath, DirectoryIdentity: dir.Identity, GitDir: gitPath}, nil
}

// inspectObjectDirectory 不跟随符号链接，只检查目录项，不读取对象内容。
// 分批枚举避免一次载入全部松散对象；每批和每个目录项都遵守调用方预算。
// 本机目录由可信 Owner 管理，仍不承诺抵御检查与打开之间的并发替换。
func inspectObjectDirectory(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return &gitReadError{op: "inspect object directory", cause: err}
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrRepositoryIncomplete
	}
	dir, err := os.Open(path)
	if err != nil {
		return &gitReadError{op: "open object directory", cause: err}
	}
	checkErr := inspectObjectEntries(ctx, dir)
	closeErr := dir.Close()
	if err := errors.Join(checkErr, closeErr); err != nil {
		return &gitReadError{op: "inspect object storage", cause: err}
	}
	return nil
}

func inspectObjectEntries(ctx context.Context, dir *os.File) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch {
			case entry.Type()&os.ModeSymlink != 0:
				return ErrRepositoryIncomplete
			case entry.IsDir():
				if err := inspectObjectDirectory(ctx, filepath.Join(dir.Name(), entry.Name())); err != nil {
					return err
				}
			case !entry.Type().IsRegular():
				// FIFO、设备等也不是 Git 对象，不能交给 Git 打开并阻塞查询。
				return ErrRepositoryIncomplete
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// ReadMainCommits 先固定 main 的完整提交 ID，再沿第一父链读取摘要。
// 查询期间 main 前进不影响本次快照；返回顺序为新到旧。
func ReadMainCommits(ctx context.Context, client *Client, repo Repository, limit int) ([]Commit, error) {
	if limit < minCommitLimit || limit > maxCommitLimit {
		return nil, ErrInvalidLimit
	}
	head, err := gitText(ctx, client, repo.CanonicalPath,
		"--no-replace-objects", "rev-parse", "--verify", "--quiet", "refs/heads/main^{commit}")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// quiet 校验中退出码 1 表示引用无法解析；其他进程故障不能伪装为缺少 main。
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, ErrMainNotFound
		}
		return nil, &gitReadError{op: "resolve main", cause: err}
	}
	head = strings.TrimSpace(head)
	if !validCommitID(head) {
		return nil, ErrInvalidCommitData
	}

	format := "--format=%H%x00%s%x00%cI%x00"
	out, err := client.Run(ctx, repo.CanonicalPath,
		"--no-replace-objects", "--no-pager", "log",
		"--first-parent", "--no-decorate", "--no-color", "--no-notes",
		"--no-show-signature", "--no-patch", format,
		"-n", strconv.Itoa(limit), head)
	if err != nil {
		return nil, err
	}
	return parseCommitRecords(out, limit)
}

func parseCommitRecords(out []byte, limit int) ([]Commit, error) {
	// git log 在记录之间插入换行；去掉 NUL 后的换行，避免把它并进下一条 ID。
	clean := strings.ReplaceAll(string(out), "\x00\n", "\x00")
	clean = strings.ReplaceAll(clean, "\x00\r\n", "\x00")
	fields := strings.Split(strings.TrimRight(clean, "\r\n"), "\x00")
	// 每个字段以 NUL 结尾，Split 后末尾为空串；没有记录则整体为空。
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	if len(fields) == 0 || len(fields)%3 != 0 {
		return nil, ErrInvalidCommitData
	}
	count := len(fields) / 3
	if count > limit {
		return nil, ErrInvalidCommitData
	}
	commits := make([]Commit, 0, count)
	for i := 0; i < len(fields); i += 3 {
		id, subject, rawTime := fields[i], fields[i+1], fields[i+2]
		if !ValidCommitSummary(id, subject) {
			return nil, ErrInvalidCommitData
		}
		committedAt, err := time.Parse(time.RFC3339, rawTime)
		if err != nil {
			return nil, ErrInvalidCommitData
		}
		commits = append(commits, Commit{ID: id, Subject: subject, CommittedAt: committedAt.UTC()})
	}
	if len(commits) == 0 {
		return nil, ErrInvalidCommitData
	}
	return commits, nil
}

func validCommitID(value string) bool {
	return len(value) == 40 && strings.Trim(value, "0123456789abcdef") == ""
}

// ValidCommitSummary 让本地 Git 解析与 MCP 返回的提交摘要遵守同一字段限制。
func ValidCommitSummary(id, value string) bool {
	if !validCommitID(id) || len(value) > maxCommitSubjectBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// gitText 执行只读查询并返回去掉行尾换行的 stdout；错误保留 Context 分类。
func gitText(ctx context.Context, client *Client, dir string, args ...string) (string, error) {
	out, err := client.Run(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}
