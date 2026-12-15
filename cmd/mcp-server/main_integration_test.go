package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
	"agent-v2/internal/tool"
)

const mcpTestSecret = "bWNwLXRlc3Qtc2VjcmV0LW11c3QtYmUtMzItYnl0ZXM="
const mcpTestGo = "/Users/mengxiangzhi/sdk/go1.25.1/bin/go"

type mcpProcess struct {
	command  *exec.Cmd
	done     chan struct{}
	err      error
	logs     bytes.Buffer
	overflow bool
}

// stdout 和 stderr 共用同一个 Writer，os/exec 串行写入。超限仍排空管道，退出后统一报错。
func (p *mcpProcess) Write(data []byte) (int, error) {
	if p.overflow || p.logs.Len()+len(data) > 1<<20 {
		p.overflow = true
		return len(data), nil
	}
	return p.logs.Write(data)
}

func TestMCPProcessLogLimit(t *testing.T) {
	var p mcpProcess
	const limit = 1 << 20
	if n, err := p.Write(make([]byte, limit)); err != nil || n != limit || p.overflow {
		t.Fatal("上限内的日志未完整采集")
	}
	if n, err := p.Write([]byte("x")); err != nil || n != 1 || !p.overflow || p.logs.Len() != limit {
		t.Fatal("日志超限后未标记或未继续排空")
	}
}

// 真实子进程退出后才能读取日志与清理 schema；不并发读取 bytes.Buffer。
func startMCPProcess(t *testing.T, binary string, env []string) *mcpProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	process := &mcpProcess{command: exec.CommandContext(ctx, binary), done: make(chan struct{})}
	process.command.Dir = t.TempDir()
	process.command.Env = env
	process.command.Stdout, process.command.Stderr = process, process
	if err := process.command.Start(); err != nil {
		t.Fatal("启动 MCP 子进程失败")
	}
	go func() {
		process.err = process.command.Wait()
		close(process.done)
	}()
	t.Cleanup(func() {
		select {
		case <-process.done:
		default:
			_ = process.command.Process.Kill()
			<-process.done
		}
		if process.overflow {
			t.Error("MCP 子进程日志超限，无法验证完整诊断")
		}
	})
	return process
}

func buildMCPServer(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "mcp-server")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, mcpTestGo, "build", "-mod=readonly", "-race", "-o", binary, ".")
	command.Env = append(os.Environ(), "GOROOT=/Users/mengxiangzhi/sdk/go1.25.1", "GOTOOLCHAIN=local")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("构建 MCP 子进程失败: %v %s", err, output)
	}
	return binary
}

func mcpProcessAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func mcpProcessEnv(addr, dsn, secret, approval string) []string {
	// 不继承开发 .env、PG 参数、真实模型凭证或 API JWT；子进程仅有专用测试配置。
	return []string{
		"PATH=/usr/bin:/bin",
		"MCP_ADDR=" + addr, "DATABASE_URL=" + dsn, "MCP_JWT_SECRET=" + secret,
		"MCP_JWT_ISSUER=test-mcp", "MCP_JWT_AUDIENCE=test-mcp-audience",
		"DATABASE_TIMEOUT=1s", "DATABASE_MAX_CONNS=2",
		"HTTP_READ_HEADER_TIMEOUT=1s", "HTTP_SHUTDOWN_TIMEOUT=2s",
		"ISSUE_MODEL_ACCESS_ALLOWLIST=" + approval,
	}
}

func TestMCPProcessStartupFailures(t *testing.T) {
	binary := buildMCPServer(t)
	for _, tc := range []struct {
		name, dsn, secret, message string
	}{
		{"missing-secret", "postgres://127.0.0.1/unused", "", "MCP_JWT_SECRET"},
		{"database-unreachable", "postgres://" + mcpProcessAddress(t) + "/unused?sslmode=disable", mcpTestSecret, "store:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := mcpProcessAddress(t)
			process := startMCPProcess(t, binary, mcpProcessEnv(addr, tc.dsn, tc.secret, ""))
			select {
			case <-process.done:
			case <-time.After(8 * time.Second):
				t.Fatal("启动失败的子进程未及时退出")
			}
			text := process.logs.String()
			if process.err == nil || !strings.Contains(text, tc.message) || strings.Contains(text, "mcp server starting") {
				t.Fatal("无效配置或数据库失败没有在监听前退出")
			}
			if strings.Contains(text, tc.dsn) || strings.Contains(text, mcpTestSecret) {
				t.Fatal("启动错误泄露连接串或密钥")
			}
		})
	}
}

type mcpAuthTransport struct {
	token string
	base  http.RoundTripper
}

func (t mcpAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}

func connectMCPProcess(t *testing.T, endpoint, token string) (*mcp.ClientSession, error) {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	client := mcp.NewClient(&mcp.Implementation{Name: "process-test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: &http.Client{
			Transport: mcpAuthTransport{token: token, base: transport},
			Timeout:   5 * time.Second,
		}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = session.Close() })
	}
	return session, err
}

func TestMCPProcessLifecycle(t *testing.T) {
	if strings.TrimSpace(os.Getenv("DATABASE_TEST_URL")) == "" {
		t.Skip("DATABASE_TEST_URL 未设置；独立 MCP 进程/数据库验收未执行")
	}
	binary := buildMCPServer(t)
	_, observer := testutil.Database(t)
	// Database 不迁移；由被测 MCP 子进程创建表，验证真实启动装配。
	item := store.Issue{
		TenantID: "team", IssueID: "ISSUE-001", Title: "Synthetic process title",
		Description: "Synthetic process body", Kind: store.IssueKindBug, Status: store.IssueStatusOpen,
	}
	hash, err := store.IssueContentHash(item)
	if err != nil {
		t.Fatal(err)
	}
	approval, err := json.Marshal([]config.IssueModelAccessVersion{{TenantID: item.TenantID, IssueID: item.IssueID, ContentHash: hash}})
	if err != nil {
		t.Fatal(err)
	}
	addr := mcpProcessAddress(t)
	process := startMCPProcess(t, binary, mcpProcessEnv(addr, os.Getenv("DATABASE_URL"), mcpTestSecret, string(approval)))
	endpoint := "http://" + addr + "/mcp"
	client := &http.Client{Timeout: time.Second}
	ready := false
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		select {
		case <-process.done:
			t.Fatal("MCP 进程在就绪前退出")
		default:
		}
		resp, err := client.Get(endpoint)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 401 {
				ready = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		t.Fatal("MCP 进程未就绪")
	}
	execSQL := func(sql string, args ...any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := observer.Exec(ctx, sql, args...); err != nil {
			t.Fatal("隔离测试数据库操作失败")
		}
	}
	execSQL(`insert into users(id,username,password_hash) values ('user','process-user','fixture-only')`)
	execSQL(`insert into tenants(id,name,created_by) values ('team','Team A','user'),('other-team','Team B','user')`)
	execSQL(`insert into memberships(user_id,tenant_id,role) values ('user','team','developer'),('user','other-team','admin')`)
	execSQL(`insert into issues(tenant_id,issue_id,title,description,kind,status,source) values ($1,$2,$3,$4,$5,$6,'seed')`,
		item.TenantID, item.IssueID, item.Title, item.Description, item.Kind, item.Status)
	manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: mcpTestSecret, Issuer: "test-mcp", Audience: "test-mcp-audience"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.Sign("user", "team", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	session, err := connectMCPProcess(t, endpoint, token)
	if err != nil {
		t.Fatal("真实 MCP SDK 连接失败")
	}
	catalog, err := session.ListTools(t.Context(), nil)
	if err != nil || len(catalog.Tools) != 4 {
		t.Fatal("工具目录错误")
	}
	schemas := map[string]json.RawMessage{
		tool.NameGetIssue: tool.GetIssueInputSchema(), tool.NameSearchProjectDocs: tool.SearchProjectDocsInputSchema(),
		tool.NameListRecentCommits: tool.ListRecentCommitsInputSchema(), tool.NameSearchErrorLogs: tool.SearchErrorLogsInputSchema(),
	}
	for _, item := range catalog.Tools {
		var expected any
		if item == nil || item.Description == "" || json.Unmarshal(schemas[item.Name], &expected) != nil || !reflect.DeepEqual(expected, item.InputSchema) {
			t.Fatal("工具目录重复、名称或输入 Schema 不一致")
		}
		delete(schemas, item.Name)
	}
	call := func(session *mcp.ClientSession, code string, found bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_issue", Arguments: map[string]any{"issue_id": item.IssueID}})
		if err != nil || result == nil || len(result.Content) != 1 {
			t.Fatal("真实工具请求失败")
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatal("工具结果类型错误")
		}
		if code != "" {
			if !result.IsError || !strings.Contains(text.Text, code) || strings.Contains(text.Text, item.Description) {
				t.Fatal("工具错误分类或正文隔离错误")
			}
			return
		}
		var output struct{ Found bool }
		if err := json.Unmarshal([]byte(text.Text), &output); err != nil || result.IsError || output.Found != found {
			t.Fatal("工具成功结果错误")
		}
		if found != strings.Contains(text.Text, item.Description) {
			t.Fatal("跨团队正文隔离错误")
		}
	}
	call(session, "", true)
	foreignToken, err := manager.Sign("user", "other-team", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := connectMCPProcess(t, endpoint, foreignToken)
	if err != nil {
		t.Fatal("第二团队连接失败")
	}
	call(foreign, "", false)
	execSQL(`update memberships set role='viewer' where user_id='user' and tenant_id='team'`)
	call(session, "PERMISSION_DENIED", false)
	execSQL(`update memberships set role='developer' where user_id='user' and tenant_id='team'`)
	execSQL(`update issues set description='Changed synthetic body' where tenant_id='team' and issue_id='ISSUE-001'`)
	call(session, "MODEL_ACCESS_NOT_APPROVED", false)
	execSQL(`delete from memberships where user_id='user' and tenant_id='team'`)
	if _, err := session.ListTools(t.Context(), nil); err == nil {
		t.Fatal("移除成员后旧 Token 仍可发现工具")
	}
	apiManager, err := auth.NewTokenManager(auth.JWTConfig{
		Secret: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", Issuer: "test-api", Audience: "test-api",
	})
	if err != nil {
		t.Fatal(err)
	}
	apiToken, err := apiManager.Sign("user", "other-team")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connectMCPProcess(t, endpoint, apiToken); err == nil {
		t.Fatal("API JWT 被 MCP 接受")
	}
	_ = session.Close()
	_ = foreign.Close()
	if err := process.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal("发送退出信号失败")
	}
	select {
	case <-process.done:
	case <-time.After(8 * time.Second):
		t.Fatal("MCP 进程未优雅退出")
	}
	if process.err != nil || !strings.Contains(process.logs.String(), "mcp server stopped") {
		t.Fatal("MCP 进程未正常退出")
	}
	for _, secret := range []string{token, apiToken, mcpTestSecret, item.Title, item.Description, os.Getenv("DATABASE_URL")} {
		if strings.Contains(process.logs.String(), secret) {
			t.Fatal("MCP 进程日志包含敏感信息")
		}
	}
	t.Log("真实 MCP 子进程/SDK/PostgreSQL 隔离 schema 验证通过；未调用模型")
	// 两种故障都发生在迁移之后，复用本次隔离库，避免把连库失败误当作配置校验生效。
	for _, tc := range []struct{ env, want string }{
		{"EMBEDDING_MODEL=invalid-fixture", "build document searcher"},
		{"PATH=" + t.TempDir(), "build git client"},
	} {
		env := mcpProcessEnv(mcpProcessAddress(t), os.Getenv("DATABASE_URL"), mcpTestSecret, "")
		failed := startMCPProcess(t, binary, append(env, tc.env))
		select {
		case <-failed.done:
			if failed.err == nil || !strings.Contains(failed.logs.String(), tc.want) || strings.Contains(failed.logs.String(), "mcp server starting") {
				t.Fatalf("启动未按预期拒绝: %s", tc.want)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("错误配置未阻止监听")
		}
	}
}

func TestMCPProcessMigrationFailure(t *testing.T) {
	if strings.TrimSpace(os.Getenv("DATABASE_TEST_URL")) == "" {
		t.Skip("DATABASE_TEST_URL 未设置；MCP 迁移失败验收未执行")
	}
	binary := buildMCPServer(t)
	_, observer := testutil.Database(t)
	// 在本测试 schema 创建冲突表，验证迁移失败不会继续监听。
	if _, err := observer.Exec(t.Context(), "create table conversations (id integer)"); err != nil {
		t.Fatal("构造迁移冲突失败")
	}
	process := startMCPProcess(t, binary, mcpProcessEnv(mcpProcessAddress(t), os.Getenv("DATABASE_URL"), mcpTestSecret, ""))
	select {
	case <-process.done:
	case <-time.After(8 * time.Second):
		t.Fatal("迁移失败后进程未及时退出")
	}
	var exit *exec.ExitError
	if !errors.As(process.err, &exit) || strings.Contains(process.logs.String(), "mcp server starting") {
		t.Fatal("迁移失败后仍尝试监听")
	}
}

func TestMCPProcessRestartAtSameAddress(t *testing.T) {
	if strings.TrimSpace(os.Getenv("DATABASE_TEST_URL")) == "" {
		t.Skip("DATABASE_TEST_URL 未设置；MCP 同址重启未执行")
	}
	binary := buildMCPServer(t)
	_, observer := testutil.Database(t)
	addr := mcpProcessAddress(t)
	env := mcpProcessEnv(addr, os.Getenv("DATABASE_URL"), mcpTestSecret, "")
	first := startMCPProcess(t, binary, env)
	waitMCPProcessReady(t, addr)
	// 种子身份不依赖 Issue 数据；tools/list 只证明新 Server 能完成认证和发现。
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := observer.Exec(ctx, `insert into users(id,username,password_hash) values ('restart-user','restart-user','fixture-only')`); err != nil {
		t.Fatal(err)
	}
	if _, err := observer.Exec(ctx, `insert into tenants(id,name,created_by) values ('restart-team','Restart Team','restart-user')`); err != nil {
		t.Fatal(err)
	}
	if _, err := observer.Exec(ctx, `insert into memberships(user_id,tenant_id,role) values ('restart-user','restart-team','developer')`); err != nil {
		t.Fatal(err)
	}
	manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: mcpTestSecret, Issuer: "test-mcp", Audience: "test-mcp-audience"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.Sign("restart-user", "restart-team", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	firstSession, err := connectMCPProcess(t, "http://"+addr+"/mcp", token)
	if err != nil {
		t.Fatal("首次 MCP Session 连接失败")
	}
	if catalog, err := firstSession.ListTools(t.Context(), nil); err != nil || len(catalog.Tools) != 4 {
		t.Fatalf("首次四工具目录失败: %v", err)
	}
	_ = firstSession.Close()
	if err := first.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.done:
	case <-time.After(8 * time.Second):
		t.Fatal("首次 MCP 进程未退出")
	}
	if first.err != nil {
		t.Fatalf("首次 MCP 进程退出错误: %v", first.err)
	}

	_ = startMCPProcess(t, binary, env)
	waitMCPProcessReady(t, addr)
	secondSession, err := connectMCPProcess(t, "http://"+addr+"/mcp", token)
	if err != nil {
		t.Fatal("同址重启后的新 MCP Session 连接失败")
	}
	if catalog, err := secondSession.ListTools(t.Context(), nil); err != nil || len(catalog.Tools) != 4 {
		t.Fatalf("同址重启后四工具目录失败: %v", err)
	}
	_ = secondSession.Close()
}

func waitMCPProcessReady(t *testing.T, addr string) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/mcp")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("MCP 进程未就绪")
}
