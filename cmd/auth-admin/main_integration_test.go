package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

func isolatedAdminStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL 未设置；维护命令真实数据库验证未执行")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("测试 DSN 解析失败")
	}
	if (u.Scheme != "postgres" && u.Scheme != "postgresql") || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
		t.Fatal("测试库必须是回环 PostgreSQL")
	}
	for key := range u.Query() {
		if key != "sslmode" && key != "connect_timeout" {
			t.Fatal("测试 DSN 含未授权参数")
		}
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("测试库连接失败")
	}
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "test_auth_admin_" + hex.EncodeToString(raw)
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(ctx, "create schema "+quoted); err != nil {
		_ = conn.Close(ctx)
		t.Fatal("创建隔离 schema 失败")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "drop schema "+quoted+" cascade"); err != nil {
			t.Error("清理测试 schema 失败")
		}
		if err := conn.Close(ctx); err != nil {
			t.Error("关闭测试连接失败")
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	t.Chdir(t.TempDir())
	t.Setenv("DATABASE_URL", u.String())
	t.Setenv("DATABASE_TIMEOUT", "5s")
	t.Setenv("HTTP_ADDR", "127.0.0.1:18080")
	st, err := store.Open(ctx, store.Config{DSN: u.String(), Timeout: 5 * time.Second, MaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

func TestIntegrationAdminWritesAndCommittedOutputFailure(t *testing.T) {
	st := isolatedAdminStore(t)
	t.Setenv("AUTH_ADMIN_PASSWORD", " synthetic-password-123 ")
	var out bytes.Buffer
	args := []string{"bootstrap", "-username", " Owner ", "-tenant-name", "Local"}
	if err := run(t.Context(), args, &out); err == nil {
		t.Fatal("缺表时命令不应自动迁移")
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 确认事务已提交但输出失败时，错误明确提示核对状态，不让操作者盲目重试。
	err := run(t.Context(), args, shortOutput{})
	if !errors.Is(err, io.ErrShortWrite) || !strings.Contains(err.Error(), "operation committed") {
		t.Fatal("已提交输出失败没有正确报告")
	}
	owner, err := st.GetUserByUsername(t.Context(), "owner")
	if err != nil {
		t.Fatal("已提交用户不存在")
	}
	if len(owner.ID) != 32 {
		t.Fatal("生成用户 ID 长度错误")
	}
	if ok, err := auth.VerifyPassword(" synthetic-password-123 ", owner.PasswordHash); err != nil || !ok {
		t.Fatal("密码被修剪或哈希不匹配")
	}
	if ok, err := auth.VerifyPassword("synthetic-password-123", owner.PasswordHash); err != nil || ok {
		t.Fatal("密码空白没有保留")
	}
	if err := run(t.Context(), args, &out); !errors.Is(err, store.ErrIdentityAlreadyInitialized) {
		t.Fatal("重复初始化覆盖了账号")
	}
	if err := run(t.Context(), []string{"create-user", "-username", "tester"}, &out); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result) != 2 || result["status"] != "created" {
		t.Fatal("创建输出契约错误")
	}
	userID, ok := result["user_id"].(string)
	if !ok {
		t.Fatal("缺少用户 ID")
	}
	// 其他四种命令不得读取密码；残留非法值不能阻断维护。
	t.Setenv("AUTH_ADMIN_PASSWORD", "invalid")
	for _, args := range [][]string{
		{"create-tenant", "-tenant-id", "team", "-tenant-name", "Team", "-created-by", owner.ID},
		{"set-membership", "-user-id", userID, "-tenant-id", "team", "-role", "viewer"},
		{"set-user-status", "-user-id", userID, "-status", "disabled"},
		{"remove-membership", "-user-id", userID, "-tenant-id", "team"},
	} {
		out.Reset()
		if err := run(t.Context(), args, &out); err != nil {
			t.Fatal(err)
		}
		result = nil
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result) != 1 || result["status"] == nil {
			t.Fatal("维护输出不应回显身份")
		}
	}
}

func TestAdminPasswordOnlyComesFromProcess(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AUTH_ADMIN_PASSWORD", "restore-placeholder")
	if err := os.Unsetenv("AUTH_ADMIN_PASSWORD"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(".", ".env"), []byte("AUTH_ADMIN_PASSWORD=synthetic-password-123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"create-user", "-username", "tester"}, io.Discard); err == nil || !strings.Contains(err.Error(), "process environment") {
		t.Fatal("错误地使用文件密码")
	}
	t.Setenv("AUTH_ADMIN_PASSWORD", "")
	if err := run(t.Context(), []string{"create-user", "-username", "tester"}, io.Discard); !errors.Is(err, auth.ErrInvalidPassword) {
		t.Fatal("空密码没有拒绝")
	}
}
