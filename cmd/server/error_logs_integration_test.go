package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/httpapi"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

const logProcessArguments = `{"start_time":"2026-12-01T00:00:00Z","end_time":"2026-12-07T00:00:00Z","limit":20}`

// Fake 只决定调用哪个工具；后续模型请求必须含完整、顺序正确的真实工具结果。
type logProcessModel struct {
	mu          sync.Mutex
	step, calls int
	arguments   string
	expected    map[string]any
	requests    []string
	invalid     bool
}

func (m *logProcessModel) prepare(args string, expected map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.step = 0
	m.arguments = args
	m.expected = expected
}
func (m *logProcessModel) snapshot(t *testing.T) (int, string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.invalid {
		t.Fatal("Fake observed invalid call or incomplete evidence")
	}
	return m.calls, strings.Join(m.requests, "\n")
}
func (m *logProcessModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var body struct {
		Messages []struct{ Role, Content string }
	}
	if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body) != nil || len(body.Messages) != 2 || m.step >= 4 {
		m.invalid = true
		http.Error(w, "unexpected fake request", 500)
		return
	}
	for _, message := range body.Messages {
		m.requests = append(m.requests, message.Content)
	}
	if m.step >= 2 && m.expected != nil {
		_, tail, found := strings.Cut(body.Messages[1].Content, "   结果：")
		decoder := json.NewDecoder(strings.NewReader(tail))
		decoder.UseNumber()
		var actual map[string]any
		if !found || decoder.Decode(&actual) != nil || !reflect.DeepEqual(actual, m.expected) {
			m.invalid = true
		}
	}
	replies := []string{`{"summary":"合成日志摘要"}`, `{"action":"call_tool","tool_name":"search_error_logs","arguments":` + m.arguments + `}`, `{"action":"answer"}`, `{"answer":"已完成合成日志查询。"}`}
	content := replies[m.step]
	m.step++
	m.calls++
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}})
}

func logProcessApproval(t *testing.T, logs []store.ErrorLog) string {
	t.Helper()
	entries := make([]config.ErrorLogModelAccessApproval, 0, len(logs))
	for _, v := range logs {
		hash, err := store.ErrorLogContentHash(v)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, config.ErrorLogModelAccessApproval{TenantID: v.TenantID, LogID: v.LogID, ContentHash: hash})
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
func logProcessOutput(t *testing.T, logs []store.ErrorLog) map[string]any {
	t.Helper()
	rows := make([]map[string]any, 0, len(logs))
	for _, v := range logs {
		hash, err := store.ErrorLogContentHash(v)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, map[string]any{"log_id": v.LogID, "occurred_at": store.FormatErrorLogTime(v.OccurredAt), "service": v.Service, "error_type": v.ErrorType, "message": v.Message, "content_hash": hash})
	}
	return documentAgentJSON(t, map[string]any{"schema_version": 1, "data_source": "seed", "logs": rows})
}
func recentLogFixture(logs []store.ErrorLog) []store.ErrorLog {
	result := make([]store.ErrorLog, 20)
	for i := range result {
		result[i] = logs[len(logs)-1-i]
	}
	return result
}

// IDE 直接运行此测试即可断点跟随：登录、种子、批准配置、生产装配、工具和持久化/重放。
// 所有业务组件在本进程内；PostgreSQL 是真实隔离 schema，对话模型是确定性 HTTP Fake。
func TestErrorLogsAgentDebugFlow(t *testing.T) {
	st, observer := testutil.Database(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	logs := errorlog.DemoLogs("local")
	for i := range logs {
		logs[i].Message = strings.Repeat("<", 256)
	}
	t.Setenv("ERROR_LOG_MODEL_ACCESS_ALLOWLIST", logProcessApproval(t, recentLogFixture(logs)))
	t.Setenv("ERROR_LOG_SEARCH_TIMEOUT", "5s")
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.NewTokenManager(auth.JWTConfig{Secret: authenticationTestSecret, Issuer: "test", Audience: "test"})
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewLoginService(st, tokens, auth.NewLoginGuard())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewIdentityService(st, tokens)
	if err != nil {
		t.Fatal(err)
	}
	model := &logProcessModel{}
	upstream := httptest.NewServer(model)
	t.Cleanup(upstream.Close)
	cfg := agentBuildConfig(upstream.URL)
	cfg.ErrorLogModelAccessAllowlist = loaded.ErrorLogModelAccessAllowlist
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runner, err := buildAgentWithMCP(t.Context(), cfg, st, identity, testMCPConfig("127.0.0.1:1"), logger)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := agent.NewApprovalDecisionRunner(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := httpapi.NewAuthenticationHandler(login, identity, st, st, st, decisions, runner, logger, httpapi.HandlerConfig{AgentRequestTimeout: time.Minute, PersistenceTimeout: 5 * time.Second, RunModel: cfg.LLM.Model})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api := newAuthorizedRestartAPI(t, server.URL, st)
	if r, err := st.SeedErrorLogs(t.Context(), "local", logs); err != nil || r.Inserted != 500 {
		t.Fatal("seed failed")
	}
	expected := logProcessOutput(t, recentLogFixture(logs))
	model.prepare(logProcessArguments, expected)
	c := api.request(t, "POST", "/conversations", "", map[string]any{"title": "Log Debug"}, 201)
	path := "/conversations/" + restartString(t, c, "id") + "/runs"
	payload := map[string]any{"question": "查询合成日志", "mode": "auto"}
	first := api.request(t, "POST", path, "log-debug-key", payload, 201)
	id := restartString(t, first, "run_id")
	saved, err := st.GetRunResult(t.Context(), "local", "user-1", id)
	if err != nil || saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 || len(saved.ToolCalls[0].Output) > 64<<10 {
		t.Fatal("complete escaped snapshot not saved")
	}
	restartEqual(t, "saved worst-case JSON", documentAgentJSON(t, saved.ToolCalls[0].Output), expected)
	count, _ := model.snapshot(t)
	if count != 4 {
		t.Fatal("tool cycle incomplete")
	}
	// 移除日志表后，回放仍只能读已存快照，不能隐式重新查库或生成答案。
	if _, err := observer.Exec(t.Context(), `drop table error_logs`); err != nil {
		t.Fatal(err)
	}
	api.request(t, "GET", "/runs/"+id, "", nil, 200)
	again := api.request(t, "POST", path, "log-debug-key", payload, 200)
	if again["run_id"] != id || again["created"] != false {
		t.Fatal("idempotency failed")
	}
	if now, _ := model.snapshot(t); now != count {
		t.Fatal("replay invoked model")
	}
}

func TestIntegrationErrorLogsProcesses(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL 未设置；日志真实进程验收未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	fixtures, observer, isolated := restartDatabase(t, dsn, &children)
	model := &logProcessModel{}
	upstream := httptest.NewServer(model)
	t.Cleanup(upstream.Close)
	logs := errorlog.DemoLogs("local")
	approved := logProcessApproval(t, recentLogFixture(logs))
	binary := buildRestartServer(t)
	process := startRestartServer(t, &children, binary, isolated, upstream.URL, restartKey, restartModel, "ERROR_LOG_MODEL_ACCESS_ALLOWLIST="+approved)
	api := newAuthorizedRestartAPI(t, process.url, fixtures)
	seedBinary := filepath.Join(t.TempDir(), "error-logs-seed")
	build := exec.CommandContext(t.Context(), restartGo, "build", "-race", "-o", seedBinary, "../error-logs-seed")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build seed: %v %s", err, out)
	}
	seed := func(token string, success bool) (int, int) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), seedBinary)
		cmd.Dir = t.TempDir()
		cmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+token)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		if (err == nil) != success || strings.Contains(diag.String(), token) || strings.Contains(diag.String(), isolated) {
			t.Fatal("seed exit or redaction incorrect")
		}
		if !success {
			if out.Len() != 0 || diag.Len() == 0 {
				t.Fatal("failed seed output invalid")
			}
			return 0, 0
		}
		var result struct {
			Inserted, Skipped int
			Candidates        []config.ErrorLogModelAccessApproval
		}
		if json.Unmarshal(out.Bytes(), &result) != nil || len(result.Candidates) != 500 || out.Len() > 256<<10 || strings.Contains(out.String(), "Synthetic") || diag.Len() != 0 {
			t.Fatal("seed summary invalid")
		}
		return result.Inserted, result.Skipped
	}
	// 先锁住真实团队行，确认子进程已进入种子事务等待后再发 SIGTERM，
	// 避免仅测到进程尚未启动或认证之前就被终止。
	tx, err := observer.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `select id from tenants where id='local' for update`); err != nil {
		t.Fatal(err)
	}
	signalCmd := exec.CommandContext(t.Context(), seedBinary)
	signalCmd.Dir = t.TempDir()
	signalCmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+api.token, "PGAPPNAME=error-log-signal-fixture")
	var signalOut, signalDiag bytes.Buffer
	signalCmd.Stdout, signalCmd.Stderr = &signalOut, &signalDiag
	if err := signalCmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var signalErr error
	go func() { signalErr = signalCmd.Wait(); close(done) }()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
			_ = signalCmd.Process.Kill()
			<-done
		}
	})
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		// 持锁事务内重复观察活动状态时清除统计快照，否则可能一直读到子进程启动前的视图。
		if _, err := tx.Exec(t.Context(), `select pg_stat_clear_snapshot()`); err != nil {
			t.Fatal(err)
		}
		var waiting bool
		if err := tx.QueryRow(t.Context(), `select exists(select 1 from pg_stat_activity where application_name='error-log-signal-fixture' and wait_event_type='Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-done:
			t.Fatal("seed exited before lock wait")
		case <-deadline.C:
			t.Fatal("seed never reached lock wait")
		case <-tick.C:
		}
	}
	if err := signalCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("seed ignored SIGTERM")
	}
	if signalErr == nil || signalOut.Len() != 0 || !strings.Contains(signalDiag.String(), "context canceled") || strings.Contains(signalDiag.String(), api.token) {
		t.Fatal("signal cancellation misreported")
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	var countAfterSignal int
	if err := observer.QueryRow(t.Context(), `select count(*) from error_logs`).Scan(&countAfterSignal); err != nil || countAfterSignal != 0 {
		t.Fatal("canceled seed committed rows")
	}
	if n, s := seed(api.token, true); n != 500 || s != 0 {
		t.Fatal("first import counts wrong")
	}
	if n, s := seed(api.token, true); n != 0 || s != 500 {
		t.Fatal("repeat counts wrong")
	}
	expected := logProcessOutput(t, recentLogFixture(logs))
	payload := map[string]any{"question": "查询合成日志", "mode": "auto"}
	for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
		if err := fixtures.SetMembership(t.Context(), "user-1", "local", role); err != nil {
			t.Fatal(err)
		}
		model.prepare(logProcessArguments, expected)
		count, _ := model.snapshot(t)
		status, calls := 200, 4
		if role == store.RoleViewer {
			status, calls = 403, 0
		}
		if role == store.RoleDeveloper {
			status, calls = 403, 2
		}
		api.request(t, "POST", "/agent", "", payload, status)
		if now, _ := model.snapshot(t); now-count != calls {
			t.Fatal("role boundary reached wrong model phase")
		}
		if role != store.RoleAdmin {
			seed(api.token, false)
		}
	}
	model.prepare(logProcessArguments, expected)
	c := api.request(t, "POST", "/conversations", "", map[string]any{"title": "Log process fixture"}, 201)
	path := "/conversations/" + restartString(t, c, "id") + "/runs"
	first := api.request(t, "POST", path, "private-log-key", payload, 201)
	id := restartString(t, first, "run_id")
	saved, err := fixtures.GetRunResult(t.Context(), "local", "user-1", id)
	if err != nil || len(saved.ToolCalls) != 1 {
		t.Fatal("Run snapshot missing")
	}
	restartEqual(t, "snapshot", documentAgentJSON(t, saved.ToolCalls[0].Output), expected)
	count, _ := model.snapshot(t)
	api.request(t, "GET", "/runs/"+id, "", nil, 200)
	api.request(t, "POST", path, "private-log-key", payload, 200)
	if now, _ := model.snapshot(t); now != count {
		t.Fatal("replay called model")
	}
	// 换一个同团队 Admin，私有 Run 仍不可读。
	hash, err := auth.HashPassword(authenticationTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixtures.CreateUser(t.Context(), store.CreateUserParams{UserID: "other", Username: "other", PasswordHash: hash}); err != nil {
		t.Fatal(err)
	}
	if err := fixtures.SetMembership(t.Context(), "other", "local", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	login := authenticationRequest(t, process.url, "POST", "/auth/login", "", map[string]string{"username": "other", "password": authenticationTestPassword, "tenant_id": "local"}, 200)
	other := newRestartAPI(t, process.url)
	other.token = restartString(t, login, "access_token")
	other.request(t, "GET", "/runs/"+id, "", nil, 404)
	// 同编号、同内容的第二团队不得复用第一团队批准。
	if err := fixtures.CreateTenant(t.Context(), store.CreateTenantParams{TenantID: "other-team", Name: "Other", CreatedBy: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := fixtures.SetMembership(t.Context(), "user-1", "other-team", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	login = authenticationRequest(t, process.url, "POST", "/auth/login", "", map[string]string{"username": "business-owner", "password": authenticationTestPassword, "tenant_id": "other-team"}, 200)
	foreign := newRestartAPI(t, process.url)
	foreign.token = restartString(t, login, "access_token")
	// 真实 EPIPE 发生在提交后；重新导入必须全部 skipped，而不是再次插入。
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := read.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), seedBinary)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+foreign.token)
	var diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = write, &diagnostics
	runErr := cmd.Run()
	_ = write.Close()
	if runErr == nil || !strings.Contains(diagnostics.String(), "seed committed but output failed") {
		t.Fatal("EPIPE lost commit outcome")
	}
	if n, s := seed(foreign.token, true); n != 0 || s != 500 {
		t.Fatal("EPIPE retry not idempotent")
	}
	model.prepare(logProcessArguments, nil)
	foreign.request(t, "POST", "/agent", "", payload, 403)
	// 改变一条选中日志，整批拒绝，失败 Run 不得保存任何日志快照。
	const changed = "private-changed-log"
	if _, err := observer.Exec(t.Context(), `update error_logs set message=$1 where tenant_id='local' and log_id='LOG-0500'`, changed); err != nil {
		t.Fatal(err)
	}
	model.prepare(logProcessArguments, nil)
	count, _ = model.snapshot(t)
	denied := api.request(t, "POST", path, "private-log-denied", payload, 403)
	failed, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, denied, "run_id"))
	if err != nil || failed.Run.Status != store.RunStatusFailed || failed.Run.ErrorCode != "MODEL_ACCESS_NOT_APPROVED" || len(failed.ToolCalls) != 0 {
		t.Fatal("denial not finalized")
	}
	if now, requests := model.snapshot(t); now-count != 2 || strings.Contains(requests, changed) {
		t.Fatal("unapproved content reached model")
	}
	seed(api.token, false)
	// 撤回全部批准并重启，再移除日志表：历史回放不能依赖现有日志或批准。
	process.stop(t)
	process = startRestartServer(t, &children, binary, isolated, upstream.URL, restartKey, restartModel, "ERROR_LOG_MODEL_ACCESS_ALLOWLIST=[]")
	api.url = process.url
	if _, err := observer.Exec(t.Context(), `drop table error_logs`); err != nil {
		t.Fatal(err)
	}
	count, _ = model.snapshot(t)
	api.request(t, "GET", "/runs/"+id, "", nil, 200)
	api.request(t, "POST", path, "private-log-key", payload, 200)
	if now, _ := model.snapshot(t); now != count {
		t.Fatal("restart replay reexecuted Agent")
	}
	model.prepare(logProcessArguments, nil)
	broken := api.request(t, "POST", path, "private-log-fault", payload, 500)
	failure, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, broken, "run_id"))
	if err != nil || failure.Run.ErrorCode != "INTERNAL_ERROR" || len(failure.ToolCalls) != 0 {
		t.Fatal("database failure not finalized")
	}
	for _, child := range children {
		child.stop(t)
		captured, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(captured, []string{api.token, foreign.token, other.token, isolated, authenticationTestPassword, changed, logs[0].Message, "查询合成日志", "private-log-key"}) != nil {
			t.Fatal("process diagnostics leaked")
		}
	}
	t.Log("真实 PostgreSQL、CLI、HTTP 服务与重启回放通过；对话模型为 Fake，未调用 Embedding")
}
