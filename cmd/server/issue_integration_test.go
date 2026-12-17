package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/issue"
	"agent-v2/internal/store"
)

// 每次请求前重置决策序号，但保留总调用数和实际请求，用于证明拒绝与重放不外发。
type issueProcessModel struct {
	mu       sync.Mutex
	id       string
	step     int
	calls    int
	requests []string
}

func (m *issueProcessModel) selectIssue(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id, m.step = id, 0
}
func (m *issueProcessModel) snapshot() (int, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls, strings.Join(m.requests, "\n")
}
func (m *issueProcessModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var body json.RawMessage
	// 限制每轮采集的输入，超限时不记录部分正文。
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, "invalid fake request", 400)
		return
	}
	m.requests = append(m.requests, string(body))
	m.calls++
	// 根据指定编号驱动一次查询；多出的回答轮次直接拒绝。
	decision, _ := json.Marshal(map[string]any{"action": "call_tool", "tool_name": "get_issue", "arguments": map[string]string{"issue_id": m.id}})
	if m.id == "" {
		decision = []byte(`{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`)
	}
	replies := []string{`{"summary":"合成工单查询"}`, string(decision), `{"action":"answer"}`, `{"answer":"已完成合成工单查询。"}`}
	if m.step >= len(replies) {
		http.Error(w, "unexpected model call", 500)
		return
	}
	content := replies[m.step]
	m.step++
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}},
		"usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}})
}

func issueProcessApproval(t *testing.T, item store.Issue) string {
	t.Helper()
	hash, err := store.IssueContentHash(item)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]config.IssueModelAccessVersion{{TenantID: item.TenantID, IssueID: item.IssueID, ContentHash: hash}})
	if err != nil {
		t.Fatal(err)
	}
	return "ISSUE_MODEL_ACCESS_ALLOWLIST=" + string(raw)
}

type issueSeedSummary struct {
	DatasetVersion string                           `json:"dataset_version"`
	Inserted       int                              `json:"inserted"`
	Skipped        int                              `json:"skipped"`
	Candidates     []config.IssueModelAccessVersion `json:"candidates"`
}

func issueSeedProcess(t *testing.T, binary string, process *restartProcess, token string, wantSuccess bool) issueSeedSummary {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+token)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	if (err == nil) != wantSuccess {
		t.Fatalf("seed exit mismatch; success expected=%t", wantSuccess)
	}
	if strings.Contains(diag.String(), token) || strings.Contains(diag.String(), "postgres://") {
		t.Fatal("seed diagnostics leaked credentials")
	}
	if !wantSuccess {
		if out.Len() != 0 || diag.Len() == 0 {
			t.Fatal("failed seed emitted summary or no diagnostic")
		}
		return issueSeedSummary{}
	}
	var result issueSeedSummary
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal("seed did not emit JSON")
	}
	if result.DatasetVersion != "issue-demo-v1" || len(result.Candidates) != 50 || diag.Len() != 0 {
		t.Fatal("invalid seed summary")
	}
	return result
}

func TestIntegrationIssueLifecycle(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set; real Issue processes not verified")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	fixtures, observer, isolated := restartDatabase(t, dsn, &children)
	model := &issueProcessModel{}
	upstream := httptest.NewServer(model)
	t.Cleanup(upstream.Close)
	item := issue.DemoIssues("local")[0]
	serverBinary := buildRestartServer(t)
	mcpBinary := buildMCPRestartServer(t)
	mcp := startMCPTestProcess(t, mcpBinary, isolated, issueProcessApproval(t, item))
	process := startRestartServer(t, &children, serverBinary, isolated, upstream.URL, restartKey, restartModel, "MCP_ADDR="+mcp.addr)
	owner := newAuthorizedRestartAPI(t, process.url, fixtures)
	seedBinary := filepath.Join(t.TempDir(), "issues-seed")
	build := exec.CommandContext(t.Context(), restartGo, "build", "-race", "-o", seedBinary, "../issues-seed")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build seed failed: %v %s", err, output)
	}

	// 真正运行 CLI，首次写入与重复跳过必须对应同一组候选，且不更新时间戳。
	first := issueSeedProcess(t, seedBinary, process, owner.token, true)
	if first.Inserted != 50 || first.Skipped != 0 {
		t.Fatal("first seed counts incorrect")
	}
	rows := func() string {
		var snapshot string
		if err := observer.QueryRow(t.Context(), `select coalesce(jsonb_agg(to_jsonb(i) order by tenant_id,issue_id),'[]'::jsonb)::text from issues i`).Scan(&snapshot); err != nil {
			t.Fatal("snapshot issues failed")
		}
		return snapshot
	}
	before := rows()
	repeated := issueSeedProcess(t, seedBinary, process, owner.token, true)
	if repeated.Inserted != 0 || repeated.Skipped != 50 || before != rows() {
		t.Fatal("repeat changed rows or counts")
	}
	restartEqual(t, "candidate stability", first.Candidates, repeated.Candidates)
	for i, candidate := range first.Candidates {
		expected := issue.DemoIssues("local")[i]
		hash, err := store.IssueContentHash(expected)
		if err != nil {
			t.Fatal(err)
		}
		if candidate.TenantID != "local" || candidate.IssueID != expected.IssueID || candidate.ContentHash != hash {
			t.Fatal("candidate does not match seeded content")
		}
	}
	issueSeedProcess(t, seedBinary, process, "invalid-private-token", false)
	if before != rows() {
		t.Fatal("invalid token changed data")
	}

	// 查询四角色矩阵；非 Admin 的种子命令拒绝，拒绝发生在模型及写入之前。
	for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
		if err := fixtures.SetMembership(t.Context(), "user-1", "local", role); err != nil {
			t.Fatal(err)
		}
		model.selectIssue("ISSUE-001")
		count, _ := model.snapshot()
		status, wantCalls := 200, 4
		if role == store.RoleViewer {
			status, wantCalls = 403, 0
		}
		owner.request(t, "POST", "/agent", "", map[string]any{"question": "查询合成工单", "mode": "auto"}, status)
		now, _ := model.snapshot()
		if now-count != wantCalls {
			t.Fatal("role check caused unexpected model calls")
		}
		if role != store.RoleAdmin {
			issueSeedProcess(t, seedBinary, process, owner.token, false)
		}
	}
	if before != rows() {
		t.Fatal("queries or denied seed mutated Issue rows")
	}

	// 保存、读取和重放真实 Run；工具快照必须保留原始内容，不能靠 Fake 回答文本冒充。
	model.selectIssue("ISSUE-001")
	c := owner.request(t, "POST", "/conversations", "", map[string]any{"title": "Issue fixture"}, 201)
	path := "/conversations/" + restartString(t, c, "id") + "/runs"
	payload := map[string]any{"question": "查询合成工单", "mode": "auto"}
	run := owner.request(t, "POST", path, "issue-success-key", payload, 201)
	runID := restartString(t, run, "run_id")
	saved, err := fixtures.GetRunResult(t.Context(), "local", "user-1", runID)
	if err != nil || saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 || !strings.Contains(string(saved.ToolCalls[0].Output), item.Description) {
		t.Fatal("Issue tool snapshot not persisted")
	}
	count, _ := model.snapshot()
	again := owner.request(t, "POST", path, "issue-success-key", payload, 200)
	if again["run_id"] != runID || again["created"] != false {
		t.Fatal("idempotent replay changed identity")
	}
	owner.request(t, "GET", "/runs/"+runID, "", nil, 200)
	if now, _ := model.snapshot(); now != count {
		t.Fatal("query/replay invoked model")
	}
	if before != rows() {
		t.Fatal("Run mutated Issue rows")
	}

	process.stop(t)
	process = startRestartServer(t, &children, serverBinary, isolated, upstream.URL, restartKey, restartModel, "MCP_ADDR="+mcp.addr)
	owner.url = process.url
	owner.request(t, "GET", "/runs/"+runID, "", nil, 200)
	owner.request(t, "POST", path, "issue-success-key", payload, 200)
	if now, _ := model.snapshot(); now != count {
		t.Fatal("restart replay invoked model")
	}
	// 不存在无需白名单；成功工具结果明确 found=false。
	model.selectIssue("ISSUE-999")
	missing := owner.request(t, "POST", path, "issue-missing-key", payload, 201)
	result, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, missing, "run_id"))
	// JSONB 的字段顺序/空格不是契约，使用结构化断言。
	if err != nil || len(result.ToolCalls) != 1 {
		t.Fatal("missing result not persisted")
	}
	var output struct {
		Found bool `json:"found"`
		Issue any  `json:"issue"`
	}
	if err := json.Unmarshal(result.ToolCalls[0].Output, &output); err != nil || output.Found || output.Issue != nil {
		t.Fatal("missing shape changed")
	}

	// 外发批准绑定实际内容；变更后必须失败，失败 Run 不保存工具快照。
	const changed = "private-changed-issue-marker"
	if _, err := observer.Exec(t.Context(), `update issues set description=$1 where tenant_id='local' and issue_id='ISSUE-001'`, changed); err != nil {
		t.Fatal(err)
	}
	model.selectIssue("ISSUE-001")
	count, _ = model.snapshot()
	denied := owner.request(t, "POST", path, "issue-denied-key", payload, 403)
	deniedID := restartString(t, denied, "run_id")
	failed, err := fixtures.GetRunResult(t.Context(), "local", "user-1", deniedID)
	if err != nil || failed.Run.Status != store.RunStatusFailed || failed.Run.ErrorCode != "MODEL_ACCESS_NOT_APPROVED" || failed.Run.ErrorStage != "tool" || len(failed.ToolCalls) != 0 || failed.Answer != "" {
		t.Fatal("failed Issue Run not safely finalized")
	}
	now, requests := model.snapshot()
	if now-count != 2 || strings.Contains(requests, changed) {
		t.Fatal("unapproved content reached model")
	}
	issueSeedProcess(t, seedBinary, process, owner.token, false)
	current, err := fixtures.GetIssue(t.Context(), "local", "ISSUE-001")
	if err != nil || current.Description != changed {
		t.Fatal("seed conflict overwrote content")
	}
	owner.request(t, "POST", path, "issue-denied-key", payload, 200)
	if now, _ := model.snapshot(); now != count+2 {
		t.Fatal("failed replay executed Agent")
	}

	// 仅 API 持有新批准时仍应拒绝，不能绕过正在运行的 MCP 进程。
	process.stop(t)
	process = startRestartServer(t, &children, serverBinary, isolated, upstream.URL, restartKey, restartModel, issueProcessApproval(t, current), "MCP_ADDR="+mcp.addr)
	owner.url = process.url
	model.selectIssue("ISSUE-001")
	owner.request(t, "POST", "/agent", "", payload, 403)
	if _, requests := model.snapshot(); strings.Contains(requests, changed) {
		t.Fatal("仅重启 API 不能改变外发批准")
	}

	// 此时 API 有新批准且数据存在，停掉 MCP 后仍须失败，不能本地回退。
	mcp.stop(t)
	count, _ = model.snapshot()
	owner.request(t, "GET", "/runs/"+runID, "", nil, 200)
	replayed := owner.request(t, "POST", path, "issue-success-key", payload, 200)
	if now, _ := model.snapshot(); now != count || replayed["run_id"] != runID || replayed["created"] != false {
		t.Fatal("MCP 停止后历史查询或重放触发了新执行")
	}
	model.selectIssue("ISSUE-001")
	owner.request(t, "POST", "/agent", "", payload, 502)
	model.selectIssue("ISSUE-001")
	offline := owner.request(t, "POST", path, "issue-offline-key", payload, 502)
	offlineRun, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, offline, "run_id"))
	if err != nil || offlineRun.Run.Status != store.RunStatusFailed || offlineRun.Run.ErrorCode != "AGENT_FAILED" ||
		len(offlineRun.ToolCalls) != 0 || offlineRun.Answer != "" {
		t.Fatal("MCP 停止时 Run 未正确失败")
	}
	if now, requests := model.snapshot(); now != count+4 || strings.Contains(requests, changed) {
		t.Fatal("MCP 失败后仍调用回答模型或泄露内容")
	}
	owner.request(t, "GET", "/auth/me", "", nil, 200)
	model.selectIssue("")
	localRun := owner.request(t, "POST", path, "offline-local-key", payload, 201)
	local, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, localRun, "run_id"))
	if err != nil || len(local.ToolCalls) != 1 || local.ToolCalls[0].ToolName != "get_current_time" {
		t.Fatal("MCP 停止时本地工具不可用")
	}

	// 仅在 MCP 加载新批准后放行，API 不再提供任何 Issue 白名单。
	process.stop(t)
	mcp = startMCPTestProcess(t, mcpBinary, isolated, issueProcessApproval(t, current))
	process = startRestartServer(t, &children, serverBinary, isolated, upstream.URL, restartKey, restartModel, "MCP_ADDR="+mcp.addr)
	owner.url = process.url
	model.selectIssue("ISSUE-001")
	owner.request(t, "POST", "/agent", "", payload, 200)
	if _, requests := model.snapshot(); !strings.Contains(requests, changed) {
		t.Fatal("explicitly reapproved content did not reach model")
	}

	// 第二团队同编号独立导入，但不能沿用第一团队的批准。
	if err := fixtures.CreateTenant(t.Context(), store.CreateTenantParams{TenantID: "issue-other", Name: "Other", CreatedBy: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := fixtures.SetMembership(t.Context(), "user-1", "issue-other", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	login := authenticationRequest(t, process.url, "POST", "/auth/login", "", map[string]string{"username": "business-owner", "password": authenticationTestPassword, "tenant_id": "issue-other"}, 200)
	foreign := newRestartAPI(t, process.url)
	foreign.token = restartString(t, login, "access_token")
	// 关闭 stdout 读端，真实触发 EPIPE；CLI 必须说明已提交，不能声称回滚。
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), seedBinary)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+foreign.token)
	var diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = writer, &diagnostics
	runErr := cmd.Run()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if runErr == nil || !strings.Contains(diagnostics.String(), "seed committed but summary output failed") {
		t.Fatal("committed output failure misreported")
	}
	foreignSummary := issueSeedProcess(t, seedBinary, process, foreign.token, true)
	if foreignSummary.Skipped != 50 || foreignSummary.Inserted != 0 {
		t.Fatal("output failure rolled back or retry duplicated")
	}
	// 两团队内容完全相同仍不能共用批准，避免把哈希不匹配误当成租户隔离证据。
	if _, err := observer.Exec(t.Context(), `update issues set description=$1 where tenant_id='issue-other' and issue_id='ISSUE-001'`, changed); err != nil {
		t.Fatal(err)
	}
	model.selectIssue("ISSUE-001")
	count, _ = model.snapshot()
	foreign.request(t, "POST", "/agent", "", payload, 403)
	if now, _ := model.snapshot(); now-count != 2 {
		t.Fatal("foreign approval boundary failed")
	}
	foreign.request(t, "GET", "/runs/"+runID, "", nil, 404)
	if err := fixtures.SetUserDisabled(t.Context(), "user-1", true); err != nil {
		t.Fatal(err)
	}
	owner.request(t, "POST", "/agent", "", payload, 401)
	if err := fixtures.SetUserDisabled(t.Context(), "user-1", false); err != nil {
		t.Fatal(err)
	}
	if err := fixtures.RemoveMembership(t.Context(), "user-1", "issue-other"); err != nil {
		t.Fatal(err)
	}
	foreign.request(t, "POST", "/agent", "", payload, 403)

	// 数据库故障不能冒充未找到；真实 Run 必须落到 failed。
	if _, err := observer.Exec(t.Context(), `drop table issues`); err != nil {
		t.Fatal(err)
	}
	model.selectIssue("ISSUE-001")
	broken := owner.request(t, "POST", path, "issue-fault-key", payload, 500)
	brokenResult, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, broken, "run_id"))
	if err != nil || brokenResult.Run.ErrorCode != "INTERNAL_ERROR" || brokenResult.Run.Status != store.RunStatusFailed || len(brokenResult.ToolCalls) != 0 {
		t.Fatal("database failure not finalized")
	}
	for _, child := range children {
		child.stop(t)
		logs, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(logs, []string{owner.token, foreign.token, authenticationTestPassword, isolated, item.Description, item.Title, changed, "查询合成工单", "issue-success-key", "issue-denied-key"}) != nil {
			t.Fatal("Issue logs leaked sensitive data")
		}
	}
}

const (
	restartMCPSecret = "bWNwLXRlc3Qtc2VjcmV0LW11c3QtYmUtMzItYnl0ZXM="
	restartMCPIssuer = "restart-mcp"
	restartMCPAud    = "restart-mcp"
)

type mcpTestProcess struct {
	cmd  *exec.Cmd
	addr string
	logs restartLog
	done chan struct{}
	err  error
}

func buildMCPRestartServer(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "mcp-server")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, restartGo, "build", "-race", "-o", binary, "../mcp-server")
	build.Env = append(os.Environ(), "GOROOT="+filepath.Dir(filepath.Dir(restartGo)))
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build MCP server: %v\n%s", err, output)
	}
	return binary
}

func startMCPTestProcess(t *testing.T, binary, dsn, allowlist string, extra ...string) *mcpTestProcess {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("reserve MCP port failed")
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal("release MCP port failed")
	}
	return startMCPTestProcessAt(t, binary, dsn, addr, allowlist, extra...)
}

// 同址重启时只替换 MCP 子进程，保留 API 进程及其原始地址配置。
func startMCPTestProcessAt(t *testing.T, binary, dsn, addr, allowlist string, extra ...string) *mcpTestProcess {
	t.Helper()
	p := &mcpTestProcess{addr: addr, done: make(chan struct{})}
	p.cmd = exec.Command(binary)
	p.cmd.Dir = t.TempDir()
	p.cmd.WaitDelay = 2 * time.Second
	p.cmd.Env = []string{
		"PATH=/usr/bin:/bin", "TZ=UTC", "GORACE=halt_on_error=1",
		"DATABASE_URL=" + dsn, "MCP_ADDR=" + addr,
		"MCP_JWT_SECRET=" + restartMCPSecret, "MCP_JWT_ISSUER=" + restartMCPIssuer, "MCP_JWT_AUDIENCE=" + restartMCPAud,
	}
	if allowlist != "" {
		p.cmd.Env = append(p.cmd.Env, allowlist)
	}
	p.cmd.Env = append(p.cmd.Env, extra...)
	p.cmd.Stdout, p.cmd.Stderr = &p.logs, &p.logs
	if err := p.cmd.Start(); err != nil {
		t.Fatal("start MCP child failed")
	}
	t.Cleanup(func() {
		// 正常停服和受控中断都等到日志管道关闭，再检查上限、JSON 和敏感标记。
		p.stop(t)
		checkMCPProcessLog(t, &p.logs, dsn)
	})
	go func() { p.err = p.cmd.Wait(); close(p.done) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return p
		}
		select {
		case <-p.done:
			t.Fatal("MCP child exited before readiness")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("MCP readiness timed out")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *mcpTestProcess) stop(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		return
	default:
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Error("send MCP SIGTERM failed")
	}
	select {
	case <-p.done:
	case <-time.After(8 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	if p.err != nil {
		t.Errorf("MCP child exit: %v", p.err)
	}
}
