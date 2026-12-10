package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

type previewBrokenWriter struct{ short bool }

func (w previewBrokenWriter) Write(p []byte) (int, error) {
	if w.short {
		return len(p) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

func TestPreviewArgumentsAndHelp(t *testing.T) {
	t.Setenv("DATABASE_URL", "invalid-private-dsn")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"-help"}, &out); err != nil || !strings.Contains(out.String(), "repository-id") {
		t.Fatal("帮助依赖配置")
	}
	for _, args := range [][]string{
		nil, {"-repository-id", "UPPER"}, {"-repository-id", "repo", "-limit", "0"},
		{"-repository-id", "repo", "-limit", "21"}, {"-repository-id", "repo", "-limit", "1.2"},
		{"-repository-id", "repo", "-repository-id", "again"}, {"-repository-id", "repo", "position"},
		{"-repository-id", "repo", "-tenant-id", "private-team"},
	} {
		if _, err := parseArguments(args); err == nil || strings.Contains(err.Error(), "private-team") {
			t.Fatal("非法预览参数未拒绝")
		}
	}
	p, err := parseArguments([]string{"-repository-id", "repo"})
	if err != nil || p.limit != 5 {
		t.Fatal("默认条数错误")
	}
}

func TestPreviewTokenDoesNotComeFromDotenv(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AGENT_ACCESS_TOKEN", "")
	t.Setenv("AUTH_JWT_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Setenv("AUTH_JWT_ISSUER", "test")
	t.Setenv("AUTH_JWT_AUDIENCE", "test")
	if err := os.WriteFile(".env", []byte("AGENT_ACCESS_TOKEN=private-file-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"-repository-id", "repo"}, io.Discard); err == nil || !strings.Contains(err.Error(), "AGENT_ACCESS_TOKEN") {
		t.Fatalf("未拒绝文件 Token: %v", err)
	}
}

func TestIntegrationPreviewLifecycle(t *testing.T) {
	st, _ := testutil.Database(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("synthetic-preview-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BootstrapOwner(t.Context(), store.BootstrapOwnerParams{UserID: "preview-owner", Username: "preview-owner", PasswordHash: hash, TenantName: "Local"}); err != nil {
		t.Fatal(err)
	}
	dir := testutil.Repository(t, "首条合成提交", "第二条合成提交")
	meta, err := gitrepo.ResolveDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterGitRepository(t.Context(), store.GitRepositoryRegistration{RepositoryID: "repo", TenantID: "local", Name: "Fixture", LocalPath: meta.CanonicalPath, DirectoryIdentity: meta.Identity}); err != nil {
		t.Fatal(err)
	}
	cfg := auth.JWTConfig{Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), Issuer: "test", Audience: "test"}
	t.Setenv("AUTH_JWT_SECRET", cfg.Secret)
	t.Setenv("AUTH_JWT_ISSUER", cfg.Issuer)
	t.Setenv("AUTH_JWT_AUDIENCE", cfg.Audience)
	tokens, err := auth.NewTokenManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	token, err := tokens.Sign("preview-owner", "local")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_ACCESS_TOKEN", token)
	args := []string{"-repository-id", "repo", "-limit", "1"}
	var out bytes.Buffer
	if err := run(t.Context(), args, &out); err != nil {
		t.Fatal(err)
	}
	var result previewOutput
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result.Commits) != 1 || len(result.Candidates) != 1 ||
		result.RepositoryID != "repo" || result.Candidates[0].TenantID != "local" || result.Candidates[0].CommitID != result.Commits[0].CommitID {
		t.Fatal("预览/候选契约错误")
	}
	if strings.Contains(out.String(), dir) {
		t.Fatal("预览泄露路径")
	}
	for _, w := range []io.Writer{previewBrokenWriter{}, previewBrokenWriter{short: true}} {
		if err := run(t.Context(), args, w); err == nil || !strings.Contains(err.Error(), "preview completed") {
			t.Fatal("预览输出失败未分类")
		}
	}
	for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer} {
		if err := st.SetMembership(t.Context(), "preview-owner", "local", role); err != nil {
			t.Fatal(err)
		}
		if err := run(t.Context(), args, io.Discard); err == nil {
			t.Fatal("非 Admin 预览成功")
		}
	}
	if err := st.SetMembership(t.Context(), "preview-owner", "local", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := st.SetGitRepositoryEnabled(t.Context(), "local", "repo", false); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), args, io.Discard); err == nil || err.Error() != "repository not found" {
		t.Fatal("停用仓库未拒绝")
	}
}
