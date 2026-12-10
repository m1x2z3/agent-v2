package testutil

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
	"github.com/jackc/pgx/v5"
)

// Database 只在显式 DATABASE_TEST_URL 的回环库创建独立 schema。
// 不读取 .env，不自动迁移；调用者据此可验证 CLI 不会替操作者迁移。
func Database(t *testing.T) (*store.Store, *pgx.Conn) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL 未设置；真实 PostgreSQL 验证未执行")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
		t.Fatal("测试库必须是显式回环 PostgreSQL URL")
	}
	for key := range u.Query() {
		if key != "sslmode" && key != "connect_timeout" {
			t.Fatal("测试连接参数不允许")
		}
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") {
			t.Setenv(key, "")
		}
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal("测试数据库连接失败")
	}
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "test_git_" + hex.EncodeToString(raw)
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(t.Context(), "create schema "+quoted); err != nil {
		_ = conn.Close(context.Background())
		t.Fatal("创建测试 schema 失败")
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
	t.Setenv("GIT_READ_TIMEOUT", "5s")
	for _, key := range []string{"GIT_REPOSITORIES", "GIT_REPOSITORY_PATH", "GIT_REPOSITORY_TENANT_ID", "GIT_MODEL_ACCESS_ALLOWLIST", "DOCUMENT_MODEL_ACCESS_ALLOWLIST", "ISSUE_MODEL_ACCESS_ALLOWLIST", "ERROR_LOG_MODEL_ACCESS_ALLOWLIST", "ERROR_LOG_SEARCH_TIMEOUT"} {
		t.Setenv(key, "")
	}
	st, err := store.Open(t.Context(), store.Config{DSN: u.String(), Timeout: 5 * time.Second, MaxConns: 4})
	if err != nil {
		t.Fatal("打开隔离 Store 失败")
	}
	t.Cleanup(st.Close)
	observer, err := pgx.Connect(t.Context(), u.String())
	if err != nil {
		t.Fatal("打开隔离观察连接失败")
	}
	t.Cleanup(func() { _ = observer.Close(context.Background()) })
	return st, observer
}
