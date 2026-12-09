package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/store"
)

// 仅供测试的公开合成密钥，绝不能作为开发或部署配置。
const authenticationTestSecret = "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s="
const authenticationTestPassword = "synthetic-password-123"

func buildAuthenticationAdmin(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "auth-admin")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, restartGo, "build", "-race", "-o", binary, "../auth-admin")
	cmd.Env = append(os.Environ(), "GOROOT="+filepath.Dir(filepath.Dir(restartGo)))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build auth-admin: %v\n%s", err, output)
	}
	return binary
}

func authenticationAdmin(t *testing.T, binary, dsn string, wantSuccess bool, args ...string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"DATABASE_URL=" + dsn, "DATABASE_TIMEOUT=5s", "AUTH_ADMIN_PASSWORD=" + authenticationTestPassword, "GORACE=halt_on_error=1"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if (err == nil) != wantSuccess || ctx.Err() != nil {
		t.Fatal("维护进程结果不符合预期，凭据和原始输出已隐藏")
	}
	for _, value := range []string{dsn, authenticationTestPassword, "$argon2"} {
		if strings.Contains(stdout.String()+stderr.String(), value) {
			t.Fatal("维护命令输出泄密")
		}
	}
	if !wantSuccess {
		if stdout.Len() != 0 || stderr.Len() == 0 {
			t.Fatal("维护失败输出错误")
		}
		return nil
	}
	if stderr.Len() != 0 {
		t.Fatal("成功维护命令产生诊断")
	}
	var result map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal("维护命令输出不是 JSON")
	}
	return result
}

func authenticationRequest(t *testing.T, base, method, path, token string, payload any, status int) map[string]any {
	t.Helper()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		t.Fatal("构造请求失败")
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("认证 HTTP 请求失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		t.Fatalf("认证状态期望 %d，实际 %d", status, resp.StatusCode)
	}
	var result map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32768)).Decode(&result); err != nil {
		t.Fatal("解码认证响应失败")
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Request-ID") == "" || result["request_id"] != resp.Header.Get("X-Request-ID") {
		t.Fatal("缓存或请求关联错误")
	}
	if path == "/auth/me" && status == 401 && resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("缺认证 challenge")
	}
	return result
}

func TestIntegrationAuthenticationLifecycle(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL 未设置；真实进程/数据库验收未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	var children []*restartProcess
	fixtures, observer, isolated := restartDatabase(t, dsn, &children)
	if err := fixtures.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	admin := buildAuthenticationAdmin(t)
	authenticationAdmin(t, admin, isolated, false, "create-user", "-username", "early")
	authenticationAdmin(t, admin, isolated, false, "claim-local-conversations")
	owner := authenticationAdmin(t, admin, isolated, true, "bootstrap", "-username", "synthetic-owner", "-tenant-name", "Private Local")
	ownerID, ok := owner["user_id"].(string)
	if !ok || len(ownerID) != 32 {
		t.Fatal("Owner ID 不合法")
	}
	authenticationAdmin(t, admin, isolated, false, "bootstrap", "-username", "duplicate-owner", "-tenant-name", "Other")
	user := authenticationAdmin(t, admin, isolated, true, "create-user", "-username", "synthetic-user")
	userID, ok := user["user_id"].(string)
	if !ok || len(userID) != 32 || userID == ownerID {
		t.Fatal("新用户 ID 不合法")
	}
	authenticationAdmin(t, admin, isolated, true, "create-tenant", "-tenant-id", "team-b", "-tenant-name", "Private B", "-created-by", ownerID)
	authenticationAdmin(t, admin, isolated, true, "set-membership", "-user-id", userID, "-tenant-id", "local", "-role", "developer")
	authenticationAdmin(t, admin, isolated, true, "set-membership", "-user-id", userID, "-tenant-id", "team-b", "-role", "viewer")
	for i := 0; i < 2; i++ {
		claimed := authenticationAdmin(t, admin, isolated, true, "claim-local-conversations")
		if claimed["conversations"] != float64(0) || claimed["runs"] != float64(0) {
			t.Fatal("空库认领或重复认领返回非零数量")
		}
	}
	// 初始化后创建归属 Owner 的业务数据，后续逐字节快照比较，不能因认证流程被改写。
	if _, err := fixtures.CreateConversation(t.Context(), store.CreateConversationParams{
		TenantID: "local", UserID: ownerID, ID: "legacy-auth-conversation", Title: "private-legacy-title",
	}); err != nil {
		t.Fatal(err)
	}
	var legacyBefore, legacyAfter []byte
	if err := observer.QueryRow(t.Context(), `select jsonb_agg(to_jsonb(c)) from conversations c`).Scan(&legacyBefore); err != nil {
		t.Fatal(err)
	}
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { upstreamCalls.Add(1); w.WriteHeader(503) }))
	defer upstream.Close()
	binary := buildRestartServer(t)
	process := startRestartServer(t, &children, binary, isolated, upstream.URL, "", restartModel, "EMBEDDING_BASE_URL="+upstream.URL)
	login := func(username, password, tenant string, status int) map[string]any {
		return authenticationRequest(t, process.url, "POST", "/auth/login", "", map[string]string{"username": username, "password": password, "tenant_id": tenant}, status)
	}
	ownerLogin := login("synthetic-owner", authenticationTestPassword, "", 200)
	if ownerLogin["role"] != "admin" {
		t.Fatal("Owner 角色错误")
	}
	login("synthetic-user", "wrong-password-123", "", 401)
	options := login("synthetic-user", authenticationTestPassword, "", 409)
	if choices, ok := options["tenants"].([]any); !ok || len(choices) != 2 {
		t.Fatal("团队选择错误")
	}
	result := login("synthetic-user", authenticationTestPassword, "local", 200)
	token, ok := result["access_token"].(string)
	if !ok || token == "" {
		t.Fatal("登录未签发")
	}
	me := func(status int) map[string]any {
		return authenticationRequest(t, process.url, "GET", "/auth/me", token, nil, status)
	}
	if me(200)["role"] != "developer" {
		t.Fatal("初始角色错误")
	}
	authenticationAdmin(t, admin, isolated, true, "set-membership", "-user-id", userID, "-tenant-id", "local", "-role", "maintainer")
	if me(200)["role"] != "maintainer" {
		t.Fatal("角色变更未即时生效")
	}
	authenticationAdmin(t, admin, isolated, true, "remove-membership", "-user-id", userID, "-tenant-id", "local")
	me(403)
	authenticationAdmin(t, admin, isolated, true, "set-membership", "-user-id", userID, "-tenant-id", "local", "-role", "developer")
	me(200)
	authenticationAdmin(t, admin, isolated, true, "set-user-status", "-user-id", userID, "-status", "disabled")
	me(401)
	login("synthetic-user", authenticationTestPassword, "local", 401)
	authenticationAdmin(t, admin, isolated, true, "set-user-status", "-user-id", userID, "-status", "enabled")
	me(200)
	second := login("synthetic-user", authenticationTestPassword, "team-b", 200)
	tokenB, ok := second["access_token"].(string)
	if !ok {
		t.Fatal("第二团队未签发")
	}
	if authenticationRequest(t, process.url, "GET", "/auth/me", tokenB, nil, 200)["role"] != "viewer" {
		t.Fatal("第二团队身份错误")
	}
	// 真实进程重启，保留密钥可验证旧 Token；更换密钥必须拒绝。
	process.stop(t)
	process = startRestartServer(t, &children, binary, isolated, upstream.URL, "", restartModel)
	me(200)
	before := restartDBSnapshot(t, observer)
	authenticationRequest(t, process.url, "POST", "/agent", token, map[string]string{"question": "private-question"}, 503)
	authenticationRequest(t, process.url, "GET", "/conversations/legacy-auth-conversation", token, nil, 404)
	restartEqual(t, "authenticated gate database", restartDBSnapshot(t, observer), before)
	process.stop(t)
	process = startRestartServer(t, &children, binary, isolated, upstream.URL, "", restartModel, "AUTH_JWT_SECRET=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	me(401)
	process.stop(t)
	if err := observer.QueryRow(t.Context(), `select jsonb_agg(to_jsonb(c)) from conversations c`).Scan(&legacyAfter); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(legacyBefore, legacyAfter) {
		t.Fatal("旧业务数据被改写")
	}
	if upstreamCalls.Load() != 0 {
		t.Fatal("认证阶段调用了模型")
	}
	for _, child := range children {
		data, overflow := child.logs.snapshot()
		if overflow {
			t.Fatal("日志超上限")
		}
		if err := restartLogSafety(data, []string{dsn, isolated, authenticationTestPassword, authenticationTestSecret, token, tokenB, "synthetic-user", "synthetic-owner", "Private Local", "Private B", "private-question"}); err != nil {
			t.Fatal(err)
		}
	}
	// JWT 校验必须先于任何数据库连接。故意设置不可连接的 DSN，诊断应只指向密钥。
	for _, secret := range []string{"", "invalid-private-key"} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, binary)
		cmd.Dir = t.TempDir()
		cmd.Env = []string{"AUTH_JWT_SECRET=" + secret, "DATABASE_URL=postgres://127.0.0.1:1/unreachable?sslmode=disable", "DATABASE_TIMEOUT=1s"}
		output, err := cmd.CombinedOutput()
		cancel()
		if err == nil || !bytes.Contains(output, []byte("AUTH_JWT_SECRET")) || bytes.Contains(output, []byte("invalid-private-key")) || bytes.Contains(output, []byte("unreachable")) {
			t.Fatal("无效 JWT 启动边界错误")
		}
	}
}
