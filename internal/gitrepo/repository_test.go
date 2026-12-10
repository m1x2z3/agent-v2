package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/testutil"
)

func realClient(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRepositoryMainFirstParentAndIdentity(t *testing.T) {
	dir := testutil.Repository(t, "根提交", "主线标题")
	first := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.Git(t, dir, "checkout", "-q", "-b", "feature")
	testutil.Git(t, dir, "commit", "-q", "--allow-empty", "-m", "不应读取的分支标题")
	testutil.Git(t, dir, "checkout", "-q", "main")
	testutil.Git(t, dir, "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "feature", "-m", "合并标题")
	c := realClient(t)
	repo, err := InspectRepository(t.Context(), c, dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadMainCommits(t.Context(), c, repo, 20)
	if err != nil || len(got) != 3 || got[0].Subject != "合并标题" || got[1].ID != first || got[2].Subject != "根提交" {
		t.Fatalf("第一父链读取错误: %v (%d 条)", err, len(got))
	}
	if got[0].CommittedAt.Format(time.RFC3339) != "2026-01-01T19:04:05Z" {
		t.Fatal("时间未统一 UTC")
	}
	if one, err := ReadMainCommits(t.Context(), c, repo, 1); err != nil || len(one) != 1 {
		t.Fatal("最小条数错误")
	}
	for _, n := range []int{0, 21} {
		if _, err := ReadMainCommits(t.Context(), c, repo, n); !errors.Is(err, ErrInvalidLimit) {
			t.Fatal("非法条数未拒绝")
		}
	}
	if _, err := OpenRegisteredRepository(t.Context(), c, dir, "0:0"); !errors.Is(err, ErrRepositoryIdentityMismatch) {
		t.Fatal("身份替换未拒绝")
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	linked, err := ResolveDirectory(alias)
	if err != nil || linked.Identity != repo.DirectoryIdentity || linked.CanonicalPath != dir {
		t.Fatal("符号链接身份未统一")
	}
}

func TestRepositoryRejectsUnsafeLayouts(t *testing.T) {
	for _, mode := range []string{"subdir", "git-file", "git-symlink", "alternates", "grafts", "shallow", "commondir", "partial", "promisor", "objects-symlink"} {
		t.Run(mode, func(t *testing.T) {
			dir := testutil.Repository(t, "合成记录")
			path := dir
			switch mode {
			case "subdir":
				path = filepath.Join(dir, "child")
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "git-file", "git-symlink":
				moved := filepath.Join(t.TempDir(), "git")
				if err := os.Rename(filepath.Join(dir, ".git"), moved); err != nil {
					t.Fatal(err)
				}
				if mode == "git-file" {
					testutil.WriteFile(t, filepath.Join(dir, ".git"), "gitdir: "+moved+"\n")
				} else if err := os.Symlink(moved, filepath.Join(dir, ".git")); err != nil {
					t.Fatal(err)
				}
			case "alternates":
				testutil.WriteFile(t, filepath.Join(dir, ".git", "objects", "info", "alternates"), t.TempDir()+"\n")
			case "grafts", "shallow", "commondir":
				marker := filepath.Join(dir, ".git", mode)
				if mode == "grafts" {
					marker = filepath.Join(dir, ".git", "info", mode)
				}
				testutil.WriteFile(t, marker, "")
			case "partial":
				testutil.Git(t, dir, "config", "extensions.partialClone", "origin")
			case "promisor":
				testutil.Git(t, dir, "config", "remote.origin.promisor", "true")
			case "objects-symlink":
				// .git 仍在原地，但对象目录指向外部；同样违反独立完整仓库边界。
				objects := filepath.Join(dir, ".git", "objects")
				moved := filepath.Join(t.TempDir(), "objects")
				if err := os.Rename(objects, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, objects); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := InspectRepository(t.Context(), realClient(t), path); err == nil {
				t.Fatal("不安全仓库布局被接受")
			}
		})
	}
	for _, args := range [][]string{{"init", "-q", "--bare"}, {"init", "-q", "--object-format=sha256", "-b", "main"}} {
		dir := t.TempDir()
		testutil.Git(t, dir, args...)
		if _, err := InspectRepository(t.Context(), realClient(t), dir); err == nil {
			t.Fatal("bare 或 SHA-256 仓库被接受")
		}
	}
}

func TestRepositoryMainFailuresAndReplaceIsolation(t *testing.T) {
	c := realClient(t)
	dir := testutil.Repository(t)
	repo, err := InspectRepository(t.Context(), c, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMainCommits(t.Context(), c, repo, 5); !errors.Is(err, ErrMainNotFound) {
		t.Fatal("空仓库没有失败")
	}
	testutil.Git(t, dir, "commit", "-q", "--allow-empty", "-m", "原始标题")
	original := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.Git(t, dir, "checkout", "-q", "-b", "replacement")
	testutil.Git(t, dir, "commit", "-q", "--allow-empty", "-m", "替换标题")
	replacement := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.Git(t, dir, "replace", original, replacement)
	got, err := ReadMainCommits(t.Context(), c, repo, 5)
	if err != nil || len(got) != 1 || got[0].ID != original || got[0].Subject != "原始标题" {
		t.Fatal("replace refs 改变了主线输出")
	}
	testutil.Git(t, dir, "branch", "-D", "main")
	if _, err := ReadMainCommits(t.Context(), c, repo, 5); !errors.Is(err, ErrMainNotFound) {
		t.Fatal("缺少 main 没有失败")
	}
}

func TestRepositoryRejectsLinkedObjectEntries(t *testing.T) {
	for _, mode := range []string{"fanout", "loose-object", "pack-directory", "pack-file", "info-directory"} {
		t.Run(mode, func(t *testing.T) {
			dir := testutil.Repository(t, "对象边界夹具")
			client := realClient(t)
			repo, err := InspectRepository(t.Context(), client, dir)
			if err != nil {
				t.Fatal(err)
			}
			objects := filepath.Join(dir, ".git", "objects")
			head := testutil.Git(t, dir, "rev-parse", "HEAD")
			var target string
			switch mode {
			case "fanout":
				target = filepath.Join(objects, head[:2])
			case "loose-object":
				target = filepath.Join(objects, head[:2], head[2:])
			case "pack-directory", "pack-file":
				testutil.Git(t, dir, "repack", "-a", "-d")
				target = filepath.Join(objects, "pack")
				if mode == "pack-file" {
					files, err := filepath.Glob(filepath.Join(target, "*.pack"))
					if err != nil || len(files) != 1 {
						t.Fatal("夹具未生成唯一 pack")
					}
					target = files[0]
				}
			case "info-directory":
				target = filepath.Join(objects, "info")
			}
			external := filepath.Join(t.TempDir(), "external")
			if err := os.Rename(target, external); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(external, target); err != nil {
				t.Fatal(err)
			}
			// 同一项检查既保护首次登记，也保护登记后再次读取。
			for _, open := range []func() (Repository, error){
				func() (Repository, error) { return InspectRepository(t.Context(), client, dir) },
				func() (Repository, error) {
					return OpenRegisteredRepository(t.Context(), client, dir, repo.DirectoryIdentity)
				},
			} {
				if _, err := open(); !errors.Is(err, ErrRepositoryIncomplete) || strings.Contains(err.Error(), external) {
					t.Fatalf("外置对象入口没有安全拒绝: %v", err)
				}
			}
		})
	}
}

func TestRepositoryPackedObjectsAndInspectionCancellation(t *testing.T) {
	dir := testutil.Repository(t, "普通 pack 不能误拒绝")
	testutil.Git(t, dir, "repack", "-a", "-d")
	client := realClient(t)
	repo, err := InspectRepository(t.Context(), client, dir)
	if err != nil {
		t.Fatal(err)
	}
	if commits, err := ReadMainCommits(t.Context(), client, repo, 5); err != nil || len(commits) != 1 {
		t.Fatal("普通打包对象读取失败")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := inspectObjectDirectory(ctx, filepath.Join(dir, ".git", "objects")); !errors.Is(err, context.Canceled) {
		t.Fatal("对象目录扫描未遵守取消")
	}
}

func TestParseCommitRecords(t *testing.T) {
	id := strings.Repeat("a", 40)
	valid := id + "\x00标题\x002026-01-02T03:04:05+08:00\x00\n"
	if got, err := parseCommitRecords([]byte(valid), 1); err != nil || len(got) != 1 || got[0].Subject != "标题" {
		t.Fatal("正常记录解析失败")
	}
	for name, raw := range map[string]string{
		"empty": "", "bad id": strings.Replace(valid, id, "xyz", 1),
		"control": strings.Replace(valid, "标题", "bad\tdata", 1),
		"long":    strings.Replace(valid, "标题", strings.Repeat("x", 513), 1),
		"utf8":    strings.Replace(valid, "标题", string([]byte{255}), 1),
		"time":    strings.Replace(valid, "2026-01-02T03:04:05+08:00", "not-time", 1),
		"count":   valid + valid, "extra": valid + "extra\x00",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCommitRecords([]byte(raw), 1); !errors.Is(err, ErrInvalidCommitData) {
				t.Fatal("非法记录未拒绝")
			}
		})
	}
}

func TestInspectRepositoryPreservesProcessFailure(t *testing.T) {
	dir := testutil.Repository(t)
	c := childClient(t)
	// 已取消请求不应启动子进程，也不能误报为仓库结构错误。
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := InspectRepository(ctx, c, dir)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("检查仓库吞掉取消分类: %v", err)
	}
}

func TestRepositoryGitFailureClassification(t *testing.T) {
	dir := testutil.Repository(t, "错误分类夹具")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"--is-bare-repository", "--show-toplevel", "--git-dir", "--show-object-format", "--is-shallow-repository", "--name-only", "--verify"} {
		t.Run(operation, func(t *testing.T) {
			// 只让指定只读命令失败，其余检查使用真实 Git，确保覆盖深层错误分支。
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *'%s'*) printf 'private-process-diagnostic' >&2; exit 7 ;;
  *) exec '%s' "$@" ;;
esac
`, operation, gitPath)
			wrapper := filepath.Join(t.TempDir(), "git-failure")
			if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			client, err := NewClient(wrapper)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := InspectRepository(t.Context(), client, dir)
			if operation == "--verify" {
				if err != nil {
					t.Fatal(err)
				}
				_, err = ReadMainCommits(t.Context(), client, repo, 5)
			}
			var exit *exec.ExitError
			if !errors.Is(err, ErrGitProcessFailed) || !errors.As(err, &exit) || exit.ExitCode() != 7 ||
				errors.Is(err, ErrInvalidRepository) || errors.Is(err, ErrMainNotFound) ||
				strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), dir) {
				t.Fatalf("进程故障被误分类或泄露: %v", err)
			}
		})
	}
}

func TestMainSnapshotDoesNotFollowMovedBranch(t *testing.T) {
	dir := testutil.Repository(t, "快照原提交")
	old := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.Git(t, dir, "commit", "-q", "--allow-empty", "-m", "读取期间的新提交")
	next := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.Git(t, dir, "update-ref", "refs/heads/main", old)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// 固定脚本只作用于临时仓库：输出解析结果之后推进 main，避免依赖 goroutine 时序。
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"rev-parse --verify"*)
    '%s' "$@" || exit $?
    '%s' update-ref refs/heads/main '%s'
    ;;
  *) exec '%s' "$@" ;;
esac
`, gitPath, gitPath, next, gitPath)
	wrapper := filepath.Join(t.TempDir(), "git-snapshot")
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := InspectRepository(t.Context(), client, dir)
	if err != nil {
		t.Fatal(err)
	}
	commits, err := ReadMainCommits(t.Context(), client, repo, 5)
	if err != nil || len(commits) != 1 || commits[0].ID != old {
		t.Fatal("查询追随变化的 main，而不是固定快照")
	}
	if testutil.Git(t, dir, "rev-parse", "main") != next {
		t.Fatal("夹具未推进 main，断言无效")
	}
}

func TestRealProjectGitReadOnly(t *testing.T) {
	if os.Getenv("GIT_REPOSITORY_REAL_TEST") != "1" {
		t.Skip("GIT_REPOSITORY_REAL_TEST 未开启；本项目仓库只读验收未执行")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	client := realClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	repo, err := InspectRepository(ctx, client, root)
	if err != nil {
		t.Fatal(err)
	}
	commits, err := ReadMainCommits(ctx, client, repo, 5)
	if err != nil || len(commits) == 0 || len(commits) > 5 {
		t.Fatalf("本项目 Git 只读查询失败: %v", err)
	}
	// 不输出实际标题、哈希、路径，也不装配模型客户端或写入批准配置。
	t.Logf("本项目真实 Git 只读查询通过，返回 %d 条摘要；未调用模型", len(commits))
}
