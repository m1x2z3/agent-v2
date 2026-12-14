package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

const (
	restartGo      = "/Users/mengxiangzhi/sdk/go1.25.1/bin/go"
	restartKey     = "private-restart-api-key"
	restartModel   = "restart-original-model"
	restartTitle   = "private-restart-title"
	restartQuery   = "private-restart-question"
	restartAnswer  = "private-restart-answer"
	restartSummary = "private-restart-summary"
	restartIdem    = "private-restart-idempotency-key"
)

// This is a real process/DB test, not a real provider test. No project .env is read.
func TestIntegrationQueryAfterRestart(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set; real process/PostgreSQL verification not run")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	// Keep libpq environment overrides and credentials out of this isolated test.
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	var children []*restartProcess
	fixtures, observer, isolatedDSN := restartDatabase(t, dsn, &children)
	binary := buildRestartServer(t)

	upstream := &restartUpstream{}
	fake := httptest.NewServer(upstream)
	t.Cleanup(fake.Close)
	first := startRestartServer(t, &children, binary, isolatedDSN, fake.URL, restartKey, restartModel)
	api := newAuthorizedRestartAPI(t, first.url, fixtures)

	conversation := api.request(t, http.MethodPost, "/conversations", "", map[string]any{"title": restartTitle}, 201)
	conversationID := restartString(t, conversation, "id")
	base := "/conversations/" + conversationID
	created := api.request(t, http.MethodPost, base+"/runs", restartIdem, map[string]any{"question": restartQuery}, 201)
	runID := restartString(t, created, "run_id")
	restartEqual(t, "created run status", created["status"], "succeeded")
	restartEqual(t, "created flag", created["created"], true)
	restartEqual(t, "persisted model", created["model"], restartModel)
	restartEqual(t, "answer", created["answer"], restartAnswer)
	restartEqual(t, "analysis summary", created["analysis_summary"], restartSummary)
	restartEqual(t, "original request", created["original_request_id"], created["request_id"])
	restartString(t, created, "created_at")
	restartString(t, created, "finished_at")
	calls := restartObjects(t, created, "tool_calls")
	if len(calls) != 1 {
		t.Fatal("want exactly one persisted tool call")
	}
	restartEqual(t, "tool name", calls[0]["tool_name"], "get_current_time")
	restartEqual(t, "tool arguments", calls[0]["arguments"], map[string]any{"timezone": "Pacific/Marquesas"})
	output, ok := calls[0]["output"].(map[string]any)
	if !ok {
		t.Fatal("tool output must be an object")
	}
	restartEqual(t, "tool output timezone", output["timezone"], "Pacific/Marquesas")
	toolTime := restartString(t, output, "current_time")
	if _, err := time.Parse(time.RFC3339, toolTime); err != nil {
		t.Fatal("tool output must contain a valid timestamp")
	}
	restartEqual(t, "complete usage", created["token_usage"], map[string]any{
		"prompt_tokens": json.Number("40"), "completion_tokens": json.Number("20"), "total_tokens": json.Number("60"),
	})
	upstream.assertCalls(t, 4)

	metadata := api.request(t, http.MethodGet, base, "", nil, 200)
	restartEqual(t, "conversation ID", metadata["id"], conversation["id"])
	restartEqual(t, "conversation title", metadata["title"], conversation["title"])
	restartEqual(t, "conversation creation time", metadata["created_at"], conversation["created_at"])
	page1 := api.request(t, http.MethodGet, base+"/messages?limit=1", "", nil, 200)
	page2 := api.request(t, http.MethodGet, base+"/messages?limit=1&after_sequence=1", "", nil, 200)
	user, assistant := restartObjects(t, page1, "messages"), restartObjects(t, page2, "messages")
	if len(user) != 1 || len(assistant) != 1 {
		t.Fatal("limit=1 must yield two single-message pages")
	}
	for i, message := range []map[string]any{user[0], assistant[0]} {
		restartEqual(t, "message conversation", message["conversation_id"], conversationID)
		restartEqual(t, "message order", message["sequence"], json.Number(fmt.Sprint(i+1)))
		restartString(t, message, "created_at")
	}
	restartEqual(t, "user message ID", user[0]["id"], created["user_message_id"])
	restartEqual(t, "user role", user[0]["role"], "user")
	restartEqual(t, "user content", user[0]["content"], restartQuery)
	restartEqual(t, "assistant message ID", assistant[0]["id"], created["assistant_message_id"])
	restartEqual(t, "assistant role", assistant[0]["role"], "assistant")
	restartEqual(t, "assistant content", assistant[0]["content"], restartAnswer)
	restartEqual(t, "first page has more", page1["has_more"], true)
	restartEqual(t, "second page is last", page2["has_more"], false)
	restartEqual(t, "first cursor", page1["next_after_sequence"], json.Number("1"))
	restartEqual(t, "second cursor", page2["next_after_sequence"], json.Number("2"))
	recent := restartObjects(t, api.request(t, http.MethodGet, base+"/runs", "", nil, 200), "runs")
	if len(recent) != 1 {
		t.Fatal("conversation must discover exactly one run")
	}
	discoveredID := restartString(t, recent[0], "run_id")
	restartEqual(t, "discovered ID", discoveredID, runID)
	detail := api.request(t, http.MethodGet, "/runs/"+discoveredID, "", nil, 200)
	expected := withoutRestartRequestID(created)
	expected["created"] = false
	restartEqual(t, "POST and GET persisted fields", withoutRestartRequestID(detail), expected)
	replayed := api.request(t, http.MethodPost, base+"/runs", restartIdem, map[string]any{"question": restartQuery}, 200)
	restartEqual(t, "idempotent replay", withoutRestartRequestID(replayed), expected)
	upstream.assertCalls(t, 4)

	upstream.setRateLimited(true)
	failure := api.request(t, http.MethodPost, base+"/runs", restartIdem+"-failed",
		map[string]any{"question": "private-failed-question"}, 429)
	restartErrorCode(t, failure, "LLM_RATE_LIMITED")
	failedID := restartString(t, failure, "run_id")
	failed := api.request(t, http.MethodGet, "/runs/"+failedID, "", nil, 200)
	restartEqual(t, "failed snapshot status", failed["status"], "failed")
	restartEqual(t, "failed snapshot error", failed["error_code"], "LLM_RATE_LIMITED")
	restartEqual(t, "failed snapshot stage", failed["error_stage"], "analysis")
	restartEqual(t, "failed snapshot operation", failed["error_op"], "model")
	restartString(t, failed, "finished_at")
	upstream.assertCalls(t, 5)

	// Explicit Store fixtures, not evidence of interrupted execution or recovery.
	running := restartRunFixture(t, fixtures, "local", conversationID, "fixture-running")
	_, err := fixtures.CreateConversation(t.Context(), store.CreateConversationParams{
		TenantID: "foreign", UserID: "user-1", ID: "foreign-conversation", Title: "private-foreign-title",
	})
	if err != nil {
		t.Fatal("create foreign conversation fixture failed")
	}
	foreign := restartRunFixture(t, fixtures, "foreign", "foreign-conversation", "fixture-foreign")
	assertRestartForeignHidden(t, api, foreign.ID)
	runningSnapshot := api.request(t, http.MethodGet, "/runs/"+running.ID, "", nil, 200)
	restartEqual(t, "running fixture status", runningSnapshot["status"], "running")
	if _, present := runningSnapshot["finished_at"]; present {
		t.Fatal("running fixture must not have a finish time")
	}
	inProgress := api.request(t, http.MethodPost, base+"/runs", "private-fixture-running-key",
		map[string]any{"question": "private-fixture-running-question"}, 409)
	restartErrorCode(t, inProgress, "RUN_IN_PROGRESS")
	upstream.assertCalls(t, 5)

	beforeTransient := restartDBSnapshot(t, observer)
	upstream.setRateLimited(false)
	transient := api.request(t, http.MethodPost, "/agent", "",
		map[string]any{"question": "private-transient-question"}, 200)
	restartEqual(t, "transient answer", transient["answer"], restartAnswer)
	if len(restartObjects(t, transient, "tool_calls")) != 1 {
		t.Fatal("transient agent must execute a tool")
	}
	upstream.assertCalls(t, 9)
	restartEqual(t, "transient agent must not write business or migration rows", restartDBSnapshot(t, observer), beforeTransient)

	// Capture only after all intended writes, including failed/running/foreign fixtures.
	paths := []string{base, base + "/messages", base + "/runs", "/runs/" + runID, "/runs/" + failedID, "/runs/" + running.ID}
	beforeReads := restartDBSnapshot(t, observer)
	baseline := make([]map[string]any, len(paths))
	for i, path := range paths {
		baseline[i] = api.request(t, http.MethodGet, path, "", nil, 200)
	}
	recent = restartObjects(t, baseline[2], "runs")
	if len(recent) != 3 {
		t.Fatal("baseline must contain succeeded, failed and running runs")
	}
	for i, id := range []string{running.ID, failedID, runID} {
		restartEqual(t, "recent run order", recent[i]["run_id"], id)
	}
	restartEqual(t, "first-generation GETs are read-only", restartDBSnapshot(t, observer), beforeReads)
	upstream.assertCalls(t, 9)
	first.stop(t)

	second := startRestartServer(t, &children, binary, isolatedDSN, fake.URL, "", "restart-different-model")
	secondAPI := newAuthorizedRestartAPI(t, second.url, fixtures)
	restartEqual(t, "restart must not add migration versions or business rows", restartDBSnapshot(t, observer), beforeReads)
	var secondDetail map[string]any
	for i, path := range paths {
		after := secondAPI.request(t, http.MethodGet, path, "", nil, 200)
		if after["request_id"] == baseline[i]["request_id"] {
			t.Fatal("restart queries must issue fresh request IDs")
		}
		restartEqual(t, "restart persisted snapshot "+path, withoutRestartRequestID(after), withoutRestartRequestID(baseline[i]))
		if i == 3 {
			secondDetail = after
		}
	}
	assertRestartForeignHidden(t, secondAPI, foreign.ID)
	restartEqual(t, "second-generation GETs are read-only", restartDBSnapshot(t, observer), beforeReads)
	upstream.assertCalls(t, 9)
	for _, path := range []string{base + "/runs", "/agent"} {
		unavailable := secondAPI.request(t, http.MethodPost, path, restartIdem,
			map[string]any{"question": restartQuery}, 503)
		restartErrorCode(t, unavailable, "MODEL_NOT_CONFIGURED")
	}
	restartEqual(t, "no-key POSTs must not write", restartDBSnapshot(t, observer), beforeReads)
	upstream.assertCalls(t, 9)
	second.stop(t)

	sensitive := []string{restartKey, restartTitle, restartQuery, restartAnswer, restartSummary, restartIdem,
		"private-failed-question", "private-transient-question", "private-foreign-title",
		"private-fixture-running", "private-fixture-foreign", "private-upstream-error",
		"Pacific/Marquesas", toolTime, dsn, isolatedDSN}
	parsed, _ := url.Parse(dsn)
	if password, present := parsed.User.Password(); present && password != "" {
		sensitive = append(sensitive, password)
	}
	sensitive = append(sensitive, upstream.sensitivePayloads()...)
	for i, process := range []*restartProcess{first, second} {
		response := baseline[3]
		if i == 1 {
			response = secondDetail
		}
		if !process.logs.hasRequest("run query", restartString(t, response, "request_id"), runID, 200) {
			t.Fatalf("generation %d lacks request/run log correlation", i+1)
		}
		logs, overflow := process.logs.snapshot()
		if overflow || !bytes.Contains(logs, []byte(`"msg":"http server stopped"`)) {
			t.Fatalf("generation %d lacks complete graceful shutdown logs", i+1)
		}
		if err := restartLogSafety(logs, sensitive); err != nil {
			t.Fatalf("generation %d: %v", i+1, err)
		}
	}
	t.Log("real race-instrumented server + PostgreSQL + Fake upstream passed; running is a Store fixture, real provider not tested")
}

func validateRestartDSN(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Fragment != "" {
		return errors.New("DATABASE_TEST_URL must be a PostgreSQL URL (value withheld)")
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		return errors.New("DATABASE_TEST_URL must use a loopback host (value withheld)")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return errors.New("DATABASE_TEST_URL has invalid parameters (value withheld)")
	}
	// Endpoint, service and options overrides could bypass loopback/schema isolation.
	for key, values := range query {
		if (key != "sslmode" && key != "connect_timeout") || len(values) != 1 {
			return errors.New("DATABASE_TEST_URL only allows sslmode/connect_timeout parameters")
		}
	}
	return nil
}

func TestRestartDSNGuard(t *testing.T) {
	for _, dsn := range []string{"postgres://localhost/test", "postgres://127.0.0.1/test?sslmode=disable",
		"postgresql://[::1]/test?connect_timeout=3"} {
		if err := validateRestartDSN(dsn); err != nil {
			t.Fatal("valid loopback test URL was rejected")
		}
	}
	for _, dsn := range []string{"://bad", "https://localhost/test", "postgres://remote/test",
		"postgres://127.0.0.1,remote/test", "postgres://localhost/test?host=remote",
		"postgres://localhost/test?options=-csearch_path%3Dpublic", "postgres://localhost/test?service=remote",
		"postgres://localhost/test?search_path=public", "postgres://localhost/test?sslmode=disable&sslmode=require"} {
		if err := validateRestartDSN(dsn); err == nil {
			t.Fatal("unsafe test URL was accepted")
		}
	}
}

func restartDatabase(t *testing.T, baseDSN string, children *[]*restartProcess) (*store.Store, *pgx.Conn, string) {
	t.Helper()
	// If the OS cannot reap a child even after Kill, preserve its schema and report failure.
	canCleanup := func() bool {
		for _, child := range *children {
			select {
			case <-child.done:
			default:
				t.Error("database cleanup withheld: test child has not exited")
				return false
			}
		}
		return true
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatal("connect test PostgreSQL failed (DSN/error withheld)")
	}
	t.Cleanup(func() {
		if !canCleanup() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := admin.Close(ctx); err != nil {
			t.Error("close test admin connection failed")
		}
	})
	var version string
	if err := admin.QueryRow(ctx, "show server_version").Scan(&version); err != nil {
		t.Fatal("read PostgreSQL version failed")
	}
	t.Logf("PostgreSQL server_version=%s", version)
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		t.Fatal("generate schema name failed")
	}
	schema := "test_restart_" + hex.EncodeToString(random)
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "create schema "+identifier); err != nil {
		t.Fatal("create isolated schema failed")
	}
	t.Cleanup(func() {
		if !canCleanup() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "drop schema "+identifier+" cascade"); err != nil {
			t.Error("drop this test's isolated schema failed")
		}
	})
	u, _ := url.Parse(baseDSN)
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	dsn := u.String()
	fixtures, err := store.Open(ctx, store.Config{DSN: dsn, Timeout: 5 * time.Second, MaxConns: 2})
	if err != nil {
		t.Fatal("open isolated fixture store failed")
	}
	t.Cleanup(func() {
		if canCleanup() {
			fixtures.Close()
		}
	})
	observer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("open isolated observer failed")
	}
	t.Cleanup(func() {
		if !canCleanup() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := observer.Close(ctx); err != nil {
			t.Error("close observer failed")
		}
	})
	var actualSchema string
	if err := observer.QueryRow(ctx, "select current_schema()").Scan(&actualSchema); err != nil || actualSchema != schema {
		t.Fatal("observer is not using this test's schema")
	}
	return fixtures, observer, dsn
}

func restartRunFixture(t *testing.T, fixtures *store.Store, tenant, conversationID, id string) store.Run {
	t.Helper()
	run, created, err := fixtures.StartRun(t.Context(), store.StartRunParams{
		TenantID: tenant, UserID: "user-1", ConversationID: conversationID, RunID: id, UserMessageID: id + "-user",
		RequestID: id + "-request", IdempotencyKey: "private-" + id + "-key",
		Model: restartModel, Question: "private-" + id + "-question",
	})
	if err != nil || !created {
		t.Fatal("create running fixture failed")
	}
	return run
}

func restartDBSnapshot(t *testing.T, conn *pgx.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	snapshot := make(map[string]any)
	// Full rows also detect in-place changes to updated_at, state and migration checksums.
	for _, table := range []string{
		"conversations", "messages", "agent_runs", "tool_calls", "schema_migrations",
		"documents", "document_versions", "chunks",
		"users", "tenants", "memberships",
	} {
		var data []byte
		err := conn.QueryRow(ctx, `select coalesce(jsonb_agg(to_jsonb(r) order by to_jsonb(r)::text), '[]'::jsonb) from `+
			pgx.Identifier{table}.Sanitize()+` r`).Scan(&data)
		if err != nil {
			t.Fatalf("snapshot table %s failed (database error withheld)", table)
		}
		var rows any
		if err := json.Unmarshal(data, &rows); err != nil {
			t.Fatalf("decode snapshot table %s failed", table)
		}
		snapshot[table] = rows
	}
	return snapshot
}

type restartProcess struct {
	cmd  *exec.Cmd
	url  string
	logs restartLog
	done chan struct{}
	err  error // Read only after done is closed.
}

// buildRestartServer 由真实服务进程验收共用，子进程始终启用竞争检测。
func buildRestartServer(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "server")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, restartGo, "build", "-race", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOROOT="+filepath.Dir(filepath.Dir(restartGo)))
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build race-instrumented server: %v\n%s", err, output)
	}
	return binary
}

func startRestartServer(t *testing.T, children *[]*restartProcess, binary, dsn, upstream, key, model string, overrides ...string) *restartProcess {
	t.Helper()
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("真实服务验收需要 Git")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("reserve loopback port failed")
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal("release reserved port failed")
	}
	p := &restartProcess{cmd: exec.Command(binary), url: "http://" + addr, done: make(chan struct{})}
	p.cmd.Dir = t.TempDir()
	p.cmd.WaitDelay = 2 * time.Second
	p.cmd.Env = []string{
		"PATH=" + filepath.Dir(gitBinary) + ":/usr/bin:/bin",
		"HTTP_ADDR=" + addr, "HTTP_READ_HEADER_TIMEOUT=2s", "HTTP_SHUTDOWN_TIMEOUT=3s",
		"AGENT_REQUEST_TIMEOUT=10s", "DATABASE_URL=" + dsn, "DATABASE_TIMEOUT=5s", "DATABASE_MAX_CONNS=3",
		"LLM_BASE_URL=" + upstream + "/v1", "LLM_API_KEY=" + key, "LLM_MODEL=" + model, "LLM_TIMEOUT=2s",
		"TZ=UTC", "GORACE=halt_on_error=1",
		"AUTH_JWT_SECRET=" + authenticationTestSecret, "AUTH_JWT_ISSUER=test", "AUTH_JWT_AUDIENCE=test",
	}
	if key != "" {
		// 无模型时不注入 MCP 配置；需要文档或 Issue 的测试显式覆盖不可达地址。
		p.cmd.Env = append(p.cmd.Env, "MCP_ADDR=127.0.0.1:1", "MCP_CALL_TIMEOUT=5s",
			"MCP_JWT_SECRET="+restartMCPSecret, "MCP_JWT_ISSUER="+restartMCPIssuer, "MCP_JWT_AUDIENCE="+restartMCPAud)
	}
	// 只显式传入测试需要的配置，不继承本地 .env、代理或真实供应商凭据。
	// exec.Cmd 对重复环境键使用最后一个值，允许超时夹具覆盖上面的默认预算。
	p.cmd.Env = append(p.cmd.Env, overrides...)
	p.cmd.Stdout, p.cmd.Stderr = &p.logs, &p.logs
	if err := p.cmd.Start(); err != nil {
		t.Fatal("start server child failed")
	}
	*children = append(*children, p)
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() { p.stop(t) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	client := &http.Client{
		Timeout: 250 * time.Millisecond, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var requestID string
	for {
		select {
		case <-p.done:
			t.Fatal("server exited before readiness (logs withheld)")
		default:
		}
		// 用业务认证日志关联子进程与 HTTP 响应，不能把其他进程的响应当成启动成功。
		if requestID != "" && p.logs.hasRequest("business authorization", requestID, "", 401) {
			return p
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+"/conversations/readiness-probe", nil)
		if err != nil {
			t.Fatal("build readiness request failed")
		}
		response, err := client.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
			_ = response.Body.Close()
			if response.StatusCode == 401 {
				requestID = response.Header.Get("X-Request-ID")
			}
		}
		select {
		case <-p.done:
			t.Fatal("server exited during readiness (logs withheld)")
		case <-ctx.Done():
			t.Fatal("server readiness timed out; no child-correlated query response")
		case <-ticker.C:
		}
	}
}

func (p *restartProcess) stop(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		if p.err != nil {
			t.Errorf("server child exited unsuccessfully: %v (logs withheld)", p.err)
		}
		return
	default:
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Error("send SIGTERM to test child failed")
	}
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		t.Error("server child did not exit gracefully; killing and reaping")
		if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error("kill test child failed")
		}
		killTimer := time.NewTimer(5 * time.Second)
		defer killTimer.Stop()
		select {
		case <-p.done:
		case <-killTimer.C:
			t.Error("test child was not reaped after Kill")
			return
		}
	}
	if p.err != nil {
		t.Errorf("server child exit: %v (logs withheld)", p.err)
	}
}

type restartLog struct {
	mu       sync.Mutex
	data     bytes.Buffer
	overflow bool
}

func (l *restartLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.data.Len()+len(data) > 1<<20 {
		l.overflow = true
		return len(data), nil
	}
	return l.data.Write(data)
}

func (l *restartLog) snapshot() ([]byte, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Clone(l.data.Bytes()), l.overflow
}

func (l *restartLog) hasRequest(message, requestID, runID string, status int) bool {
	data, _ := l.snapshot()
	for _, line := range bytes.Split(data, []byte("\n")) {
		var entry struct {
			Message   string `json:"msg"`
			RequestID string `json:"request_id"`
			RunID     string `json:"run_id"`
			Status    int    `json:"status"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Message == message &&
			entry.RequestID == requestID && entry.RunID == runID && entry.Status == status {
			return true
		}
	}
	return false
}

func restartLogSafety(data []byte, sensitive []string) error {
	var containsSensitive func(any) bool
	containsSensitive = func(value any) bool {
		switch value := value.(type) {
		case string:
			for _, marker := range sensitive {
				if marker != "" && strings.Contains(value, marker) {
					return true
				}
			}
		case map[string]any:
			for key, item := range value {
				if containsSensitive(key) || containsSensitive(item) {
					return true
				}
			}
		case []any:
			for _, item := range value {
				if containsSensitive(item) {
					return true
				}
			}
		}
		return false
	}
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) != nil || entry == nil {
			return errors.New("server log is not a JSON object (content withheld)")
		}
		// Decode before matching: quoted model JSON and multiline prompts are escaped.
		if containsSensitive(entry) {
			return errors.New("server log leaked sensitive test data (value withheld)")
		}
	}
	return nil
}

func TestRestartLogAssertions(t *testing.T) {
	marker := "private-prompt\nwith \"quoted\" content"
	unsafe, err := json.Marshal(map[string]any{"nested": []any{map[string]string{"prompt": marker}}})
	if err != nil {
		t.Fatal(err)
	}
	if restartLogSafety(unsafe, []string{marker}) == nil {
		t.Fatal("escaped nested sensitive content was not detected")
	}
	if restartLogSafety([]byte("not JSON"), []string{marker}) == nil {
		t.Fatal("non-JSON logs must not pass safety inspection")
	}
	var logs restartLog
	_, _ = logs.Write([]byte(`{"msg":"run query","request_id":"req-one","run_id":"run-one","status":200}`))
	if err := restartLogSafety(logs.data.Bytes(), []string{marker}); err != nil {
		t.Fatal("safe query log rejected")
	}
	if !logs.hasRequest("run query", "req-one", "run-one", 200) ||
		logs.hasRequest("conversation query", "req-one", "run-one", 200) ||
		logs.hasRequest("run query", "req-other", "run-one", 200) ||
		logs.hasRequest("run query", "req-one", "run-other", 200) ||
		logs.hasRequest("run query", "req-one", "run-one", 404) {
		t.Fatal("log correlation must check message, request, run and status")
	}
}

type restartAPI struct {
	url    string
	token  string
	client *http.Client
	seen   map[string]bool
}

func newRestartAPI(t *testing.T, address string) *restartAPI {
	t.Helper()
	client := &http.Client{
		Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(client.CloseIdleConnections)
	return &restartAPI{url: address, client: client, seen: make(map[string]bool)}
}

func (a *restartAPI) request(t *testing.T, method, path, key string, payload map[string]any, status int) map[string]any {
	t.Helper()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal("encode test request failed")
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, a.url+path, body)
	if err != nil {
		t.Fatal("construct test request failed")
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	if a.token != "" {
		request.Header.Set("Authorization", "Bearer "+a.token)
	}
	response, err := a.client.Do(request)
	if err != nil {
		t.Fatalf("%s %s transport failed (details withheld)", method, path)
	}
	defer response.Body.Close()
	if response.StatusCode != status {
		t.Fatalf("%s %s status=%d, want %d (body withheld)", method, path, response.StatusCode, status)
	}
	if method == http.MethodGet && response.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("query lacks no-store")
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	decoder.UseNumber()
	var result map[string]any
	if err := decoder.Decode(&result); err != nil {
		t.Fatal("response is not a JSON object (body withheld)")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatal("unexpected trailing response data")
	}
	id := restartString(t, result, "request_id")
	if response.Header.Get("X-Request-ID") != id || a.seen[id] {
		t.Fatal("request ID must match header and be fresh")
	}
	a.seen[id] = true
	return result
}

func restartString(t *testing.T, object map[string]any, field string) string {
	t.Helper()
	value, ok := object[field].(string)
	if !ok || value == "" {
		t.Fatalf("field %s must be a nonempty string", field)
	}
	return value
}

func restartObjects(t *testing.T, object map[string]any, field string) []map[string]any {
	t.Helper()
	items, ok := object[field].([]any)
	if !ok {
		t.Fatalf("field %s must be an array", field)
	}
	result := make([]map[string]any, len(items))
	for i, item := range items {
		value, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("field %s item %d must be an object", field, i)
		}
		result[i] = value
	}
	return result
}

func restartEqual(t *testing.T, label string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s differs (values withheld)", label)
	}
}

func withoutRestartRequestID(response map[string]any) map[string]any {
	copy := maps.Clone(response)
	delete(copy, "request_id")
	return copy
}

func restartErrorCode(t *testing.T, response map[string]any, want string) {
	t.Helper()
	body, ok := response["error"].(map[string]any)
	if !ok {
		t.Fatal("missing error object")
	}
	restartEqual(t, "error code", body["code"], want)
	for key := range response {
		if key != "request_id" && key != "run_id" && key != "error" {
			t.Fatal("unexpected error response field")
		}
	}
	messages := map[string]string{
		"AUTHORIZATION_NOT_READY": "business authorization is not ready",
		"AGENT_FAILED":            "agent request failed",
		"REQUEST_TIMEOUT":         "the request timed out",
		"LLM_RATE_LIMITED":        "the model rate limited the request",
		"RUN_IN_PROGRESS":         "the run is still in progress",
		"MODEL_NOT_CONFIGURED":    "model is not configured",
		"CONVERSATION_NOT_FOUND":  "conversation not found",
		"RUN_NOT_FOUND":           "run not found",
		"IDEMPOTENCY_CONFLICT":    "idempotency key was reused for a different request",
		"UNAUTHENTICATED":         "authentication required",
		"METHOD_NOT_ALLOWED":      "method not allowed",
	}
	restartEqual(t, "safe error body", body, map[string]any{"code": want, "message": messages[want]})
}

func assertRestartForeignHidden(t *testing.T, api *restartAPI, runID string) {
	t.Helper()
	for _, suffix := range []string{"", "/messages", "/runs"} {
		result := api.request(t, http.MethodGet, "/conversations/foreign-conversation"+suffix, "", nil, 404)
		restartErrorCode(t, result, "CONVERSATION_NOT_FOUND")
	}
	result := api.request(t, http.MethodGet, "/runs/"+runID, "", nil, 404)
	restartErrorCode(t, result, "RUN_NOT_FOUND")
}

type restartUpstream struct {
	mu          sync.Mutex
	calls       int
	successes   int
	rateLimited bool
	invalid     bool
	sensitive   []string
}

func (u *restartUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
		r.Header.Get("Authorization") != "Bearer "+restartKey ||
		json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request) != nil ||
		request.Model != restartModel || len(request.Messages) == 0 {
		u.invalid = true
		http.Error(w, "invalid fake request", 400)
		return
	}
	for _, message := range request.Messages {
		if message.Content != "" {
			u.sensitive = append(u.sensitive, message.Content)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if u.rateLimited {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"private-upstream-error"}}`)
		return
	}
	replies := []string{
		`{"summary":"` + restartSummary + `"}`,
		`{"action":"call_tool","tool_name":"get_current_time","arguments":{"timezone":"Pacific/Marquesas"}}`,
		`{"action":"answer"}`,
		`{"answer":"` + restartAnswer + `"}`,
	}
	content := replies[u.successes%len(replies)]
	u.successes++
	u.sensitive = append(u.sensitive, content)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"model":   restartModel,
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}},
		"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	}); err != nil {
		u.invalid = true
	}
}

func (u *restartUpstream) setRateLimited(limited bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rateLimited = limited
}

func (u *restartUpstream) assertCalls(t *testing.T, want int) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.invalid || u.calls != want {
		t.Fatalf("Fake upstream calls=%d, want %d; invalid request/response=%v", u.calls, want, u.invalid)
	}
}

func (u *restartUpstream) sensitivePayloads() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.sensitive...)
}
