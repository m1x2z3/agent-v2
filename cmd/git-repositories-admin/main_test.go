package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

type brokenOutput struct{ short bool }

func (w brokenOutput) Write(p []byte) (int, error) {
	if w.short {
		return len(p) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

func TestRepositoryAdminArgumentsAndHelp(t *testing.T) {
	t.Setenv("DATABASE_URL", "invalid-private-dsn")
	for _, args := range [][]string{
		nil, {"unknown"}, {"register"}, {"set-status", "-repository-id", "repo", "-tenant-id", "team", "-status", "other"},
		{"register", "-repository-id", "repo", "-repository-id", "again"},
		{"register", "-unknown", "private-path"}, {"set-status", "position"},
	} {
		var out, diag bytes.Buffer
		if execute(t.Context(), args, &out, &diag) == 0 || out.Len() != 0 || diag.Len() == 0 || strings.Contains(diag.String(), "private-path") {
			t.Fatal("非法参数未拒绝或泄露")
		}
	}
	var out bytes.Buffer
	if err := run(t.Context(), []string{"-help"}, &out); err != nil || !strings.Contains(out.String(), "register") {
		t.Fatal("帮助依赖环境")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"set-status", "-repository-id", "repo", "-tenant-id", "team", "-status", "disabled"}, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal("取消未保留")
	}
}

func TestRepositoryAdminShortWrite(t *testing.T) {
	if err := writeText(brokenOutput{short: true}, "created\n"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("短写被当成成功")
	}
	if err := writeText(brokenOutput{}, "created\n"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal("断管被当成成功")
	}
}

func TestIntegrationRepositoryAdminLifecycle(t *testing.T) {
	st, observer := testutil.Database(t)
	dir := testutil.Repository(t, "合成提交")
	args := []string{"register", "-repository-id", "repo-a", "-tenant-id", "local", "-name", "合成仓库", "-path", dir}
	if err := run(t.Context(), args, io.Discard); err == nil {
		t.Fatal("缺表时命令自行迁移")
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("synthetic-repository-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BootstrapOwner(t.Context(), store.BootstrapOwnerParams{UserID: "repo-owner", Username: "repo-owner", PasswordHash: hash, TenantName: "Local"}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"created\n", "unchanged\n"} {
		var out bytes.Buffer
		if err := run(t.Context(), args, &out); err != nil || out.String() != want {
			t.Fatalf("登记 %d: %v", i, err)
		}
	}
	disable := []string{"set-status", "-repository-id", "repo-a", "-tenant-id", "local", "-status", "disabled"}
	err = run(t.Context(), disable, brokenOutput{})
	if err == nil || !strings.Contains(err.Error(), "committed") {
		t.Fatal("提交后输出失败未正确报告")
	}
	if _, err := st.GetEnabledGitRepository(t.Context(), "local", "repo-a"); !errors.Is(err, store.ErrGitRepositoryNotFound) {
		t.Fatal("输出失败错误回滚了状态")
	}
	if err := run(t.Context(), args, io.Discard); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := observer.QueryRow(t.Context(), "select enabled from git_repositories where repository_id='repo-a'").Scan(&enabled); err != nil || enabled {
		t.Fatal("重复登记重新启用")
	}
	// 短写与断管都发生在提交后，应返回非零而不是声称成功。
	err = run(t.Context(), disable, brokenOutput{short: true})
	if err == nil || !strings.Contains(err.Error(), "committed") {
		t.Fatal("已提交的短写未报告失败")
	}
}
