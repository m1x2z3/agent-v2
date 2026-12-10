// Package testutil 仅供测试使用，提供真实临时 Git 夹具，不读取用户仓库或配置。
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Git 在临时仓库内执行夹具命令；写入仅用于构造测试历史。
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	binary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("Git 未安装，不能完成真实 Git 测试")
	}
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
		"GIT_AUTHOR_DATE=2026-01-02T03:04:05+08:00", "GIT_COMMITTER_DATE=2026-01-02T03:04:05+08:00",
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("临时 Git 夹具命令失败: %v; %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Repository 创建独立 SHA-1 main 仓库，每个标题对应一个空提交。
func Repository(t *testing.T, subjects ...string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "init", "-q", "--object-format=sha1", "-b", "main")
	for _, subject := range subjects {
		Git(t, dir, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "--allow-empty-message", "-m", subject)
	}
	return dir
}

// WriteFile 只向测试临时目录写入边界夹具。
func WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
