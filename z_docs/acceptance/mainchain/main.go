// Command mainchain 验证第七周异步链路的真实进程主流程。
//
// 本程序只负责验收编排，不实现生产业务：真实 server、worker 和 auth-admin
// 作为子进程启动，LLM 使用本进程内的确定性 HTTP Fake；MCP 不启动，因为本步
// 使用 auto 模式且 Fake 的第二次响应直接结束工具决策，生产装配仍通过配置校验。
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const (
	fakeAPIKey      = "acceptance-fake-key"
	fakeModel       = "acceptance-fake-model"
	authSecret      = "YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWE="
	authIssuer      = "acceptance-auth"
	authAudience    = "acceptance-api"
	mcpSecret       = "YmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmI="
	mcpIssuer       = "acceptance-mcp"
	mcpAudience     = "acceptance-mcp-api"
	adminPassword   = "acceptance-password-123"
	ownerUsername   = "acceptance-owner"
	ownerTenant     = "Acceptance Team"
	duplicateKey    = "acceptance-duplicate-key"
	primaryKey      = "acceptance-primary-key"
	primaryTitle    = "acceptance-title"
	primaryQuestion = "acceptance-question"
)

type options struct {
	server string
	worker string
	admin  string
}

type fakeLLM struct {
	server *http.Server
	url    string
	mu     sync.Mutex
	calls  int
	bad    bool
}

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	logs lockedBuffer
}

type lockedBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(data)
}

func (b *lockedBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.data.Bytes()...)
}

type apiClient struct {
	base  string
	token string
	http  *http.Client
}

type databaseState struct {
	status       string
	dispatch     string
	streamID     string
	countByKey   int
	totalRunRows int
}

type streamState struct {
	length       int64
	matching     int
	markerEquals bool
	pending      int64
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "week7-mainchain:", err)
		os.Exit(1)
	}
	fmt.Println("week7 mainchain acceptance passed: HTTP -> PostgreSQL -> Redis Stream -> Worker -> ACK -> restart")
}

func run(parent context.Context) error {
	opts, err := parseOptions()
	if err != nil {
		return err
	}
	if err := validateEnvironment(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 8*time.Minute)
	defer cancel()

	fake, err := startFakeLLM()
	if err != nil {
		return err
	}
	defer fake.close()

	env, err := processEnvironment(fake.url)
	if err != nil {
		return err
	}
	var server, worker *child
	stopChildren := func() {
		if worker != nil {
			worker.stop()
		}
		if server != nil {
			server.stop()
		}
	}
	defer stopChildren()

	// 先启动 server 让它完成迁移，再用 auth-admin 在同一 schema 创建验收账号。
	server, err = startChild(opts.server, env, "server")
	if err != nil {
		return err
	}
	serverAddress, err := waitForServer(ctx, server)
	if err != nil {
		return err
	}
	if err := runBootstrap(ctx, opts.admin, env); err != nil {
		return err
	}

	api, err := login(ctx, serverAddress, ownerUsername, adminPassword)
	if err != nil {
		return err
	}
	conversationID, err := createConversation(ctx, api)
	if err != nil {
		return err
	}
	// Worker 先于提交启动，确保新发布的 Stream entry 直接走真实领取和执行路径，
	// 不把已有 Pending 当成可重新消费的消息。
	worker, err = startChild(opts.worker, env, "worker")
	if err != nil {
		return err
	}
	primary, err := submitAsync(ctx, api, conversationID, primaryKey, primaryQuestion)
	if err != nil {
		return err
	}
	if primary["status"] != "queued" {
		return errors.New("HTTP async submission did not return queued status")
	}
	primaryRunID, err := stringField(primary, "run_id")
	if err != nil {
		return err
	}
	if asyncStatus(primary) != "published" {
		return errors.New("HTTP async submission did not return published dispatch status")
	}

	// 读取数据库和 Redis 两侧的发布事实，确认 HTTP 返回的 published 不是单独的响应投影。
	db, err := openDatabase(ctx)
	if err != nil {
		return err
	}
	defer db.Close(ctx)
	redisClient, err := openRedis()
	if err != nil {
		return err
	}
	defer redisClient.Close()

	state, err := readDatabaseState(ctx, db, primaryRunID, primaryKey)
	if err != nil {
		return err
	}
	if state.status != "queued" || state.dispatch != "published" || state.streamID == "" {
		return errors.New("database did not retain queued/published primary run facts")
	}
	stream, err := readStreamState(ctx, redisClient, primaryRunID, state.streamID)
	if err != nil {
		return err
	}
	if stream.length != 1 || stream.matching != 1 || !stream.markerEquals || stream.pending != 0 {
		return errors.New("primary Redis publication facts are inconsistent")
	}

	// 并发重放同一幂等键，验证只创建一个 Run 和一条发布事实。
	duplicateConversation, err := createConversation(ctx, api)
	if err != nil {
		return err
	}
	if err := submitConcurrentDuplicates(ctx, api, duplicateConversation); err != nil {
		return err
	}
	duplicateRows, err := countByIdempotencyKey(ctx, db, duplicateKey)
	if err != nil || duplicateRows != 1 {
		return errors.New("concurrent idempotent submission created more than one run")
	}
	if length, err := redisClient.XLen(ctx, os.Getenv("REDIS_STREAM")).Result(); err != nil || length != 2 {
		return errors.New("concurrent idempotent submission created more than one stream entry")
	}

	// 以数据库终态和 Consumer Group Pending 共同判断 Worker 已完成处理。
	if err := waitForTerminal(ctx, api, primaryRunID); err != nil {
		return err
	}
	if err := waitForPendingZero(ctx, redisClient); err != nil {
		return err
	}
	terminal, err := getRun(ctx, api, primaryRunID)
	if err != nil {
		return err
	}
	if terminal["status"] != "succeeded" {
		return errors.New("worker did not finish the primary run successfully")
	}
	if answer, ok := terminal["answer"].(string); !ok || strings.TrimSpace(answer) == "" {
		return errors.New("worker did not persist the primary answer")
	}
	state, err = readDatabaseState(ctx, db, primaryRunID, primaryKey)
	if err != nil {
		return err
	}
	if state.status != "succeeded" || state.dispatch != "published" {
		return errors.New("database terminal state does not match HTTP result")
	}
	stream, err = readStreamState(ctx, redisClient, primaryRunID, state.streamID)
	if err != nil {
		return err
	}
	if stream.pending != 0 {
		return errors.New("worker did not ACK the terminal primary message")
	}

	// 停止并重启真实 server/worker，确认结果、Stream 和幂等事实来自持久化状态。
	worker.stop()
	if err := assertChildLogsSafe(worker, os.Getenv("DATABASE_URL")); err != nil {
		return err
	}
	worker = nil
	server.stop()
	if err := assertChildLogsSafe(server, os.Getenv("DATABASE_URL")); err != nil {
		return err
	}
	server = nil
	server, err = startChild(opts.server, env, "server-restart")
	if err != nil {
		return err
	}
	restartedAddress, err := waitForServer(ctx, server)
	if err != nil {
		return err
	}
	restartedAPI := &apiClient{base: restartedAddress, token: api.token, http: newHTTPClient()}
	defer restartedAPI.http.CloseIdleConnections()
	restarted, err := getRun(ctx, restartedAPI, primaryRunID)
	if err != nil {
		return err
	}
	if restarted["status"] != "succeeded" {
		return errors.New("restart query did not return the persisted terminal state")
	}
	worker, err = startChild(opts.worker, env, "worker-restart")
	if err != nil {
		return err
	}
	if err := waitForPendingZero(ctx, redisClient); err != nil {
		return err
	}
	if length, err := redisClient.XLen(ctx, os.Getenv("REDIS_STREAM")).Result(); err != nil || length != 2 {
		return errors.New("restart changed the persisted stream entry count")
	}
	if fake.callCount() < 3 {
		return errors.New("deterministic Fake LLM was not used by the Worker")
	}
	if fake.invalidRequest() {
		return errors.New("deterministic Fake LLM received an invalid request")
	}

	return nil
}

func parseOptions() (options, error) {
	flags := flag.NewFlagSet("week7-mainchain", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var opts options
	flags.StringVar(&opts.server, "server", "", "path to cmd/server binary")
	flags.StringVar(&opts.worker, "worker", "", "path to cmd/worker binary")
	flags.StringVar(&opts.admin, "admin", "", "path to cmd/auth-admin binary")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return options{}, errors.New("invalid mainchain arguments")
	}
	if opts.server == "" || opts.worker == "" || opts.admin == "" || flags.NArg() != 0 {
		return options{}, errors.New("server, worker and admin binaries are required")
	}
	return opts, nil
}

func validateEnvironment() error {
	for _, name := range []string{"DATABASE_URL", "REDIS_ADDR", "REDIS_DB", "REDIS_STREAM", "ASYNC_WORKER_GROUP", "ASYNC_WORKER_NAME"} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			return fmt.Errorf("%s must be set by week7-preflight.sh", name)
		}
	}
	if os.Getenv("ASYNC_WORKER_GROUP") != "agent-v2:async-workers" {
		return errors.New("ASYNC_WORKER_GROUP is not the fixed production group")
	}
	return nil
}

func startFakeLLM() (*fakeLLM, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("listen Fake LLM failed")
	}
	fake := &fakeLLM{url: "http://" + listener.Addr().String()}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/v1/chat/completions", fake.serve)
	fake.server = &http.Server{Handler: mux}
	go func() {
		_ = fake.server.Serve(listener)
	}()
	return fake, nil
}

func (f *fakeLLM) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	// 先校验上游地址、认证头和模型名，再按固定序列返回三次结构化响应。
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
		r.Header.Get("Authorization") != "Bearer "+fakeAPIKey {
		f.bad = true
		http.Error(w, "invalid fake request", http.StatusBadRequest)
		return
	}
	var request struct {
		Model string `json:"model"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request) != nil || request.Model != fakeModel {
		f.bad = true
		http.Error(w, "invalid fake request", http.StatusBadRequest)
		return
	}
	replies := []string{
		`{"summary":"deterministic summary"}`,
		`{"action":"answer"}`,
		`{"answer":"deterministic answer"}`,
	}
	reply := replies[(f.calls-1)%len(replies)]
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": fakeModel,
		"choices": []any{map[string]any{
			"message": map[string]any{"role": "assistant", "content": reply},
		}},
		"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	})
}

func (f *fakeLLM) close() {
	if f != nil && f.server != nil {
		_ = f.server.Shutdown(context.Background())
	}
}

func (f *fakeLLM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeLLM) invalidRequest() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bad
}

func processEnvironment(fakeURL string) ([]string, error) {
	addr, err := freeAddress()
	if err != nil {
		return nil, err
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HTTP_ADDR=" + addr,
		"HTTP_READ_HEADER_TIMEOUT=2s",
		"HTTP_SHUTDOWN_TIMEOUT=3s",
		"AGENT_REQUEST_TIMEOUT=2m",
		"DATABASE_URL=" + os.Getenv("DATABASE_URL"),
		"DATABASE_TIMEOUT=5s",
		"DATABASE_MAX_CONNS=4",
		"REDIS_ADDR=" + os.Getenv("REDIS_ADDR"),
		"REDIS_DB=" + os.Getenv("REDIS_DB"),
		"REDIS_STREAM=" + os.Getenv("REDIS_STREAM"),
		"ASYNC_WORKER_GROUP=" + os.Getenv("ASYNC_WORKER_GROUP"),
		"ASYNC_WORKER_NAME=" + os.Getenv("ASYNC_WORKER_NAME"),
		"ASYNC_WORKER_BLOCK=1s",
		"ASYNC_WORKER_BATCH=1",
		"ASYNC_TASK_BUDGET=15m",
		"ASYNC_PROFILE_VERSION=async-run-profile-v1",
		"LLM_BASE_URL=" + fakeURL + "/v1",
		"LLM_API_KEY=" + fakeAPIKey,
		"LLM_MODEL=" + fakeModel,
		"LLM_TIMEOUT=5s",
		"AUTH_JWT_SECRET=" + authSecret,
		"AUTH_JWT_ISSUER=" + authIssuer,
		"AUTH_JWT_AUDIENCE=" + authAudience,
		// Auto 模式不调用 MCP；仍注入合法独立配置，验证生产装配不会绕过 MCP 边界。
		"MCP_ADDR=127.0.0.1:1",
		"MCP_CALL_TIMEOUT=5s",
		"MCP_JWT_SECRET=" + mcpSecret,
		"MCP_JWT_ISSUER=" + mcpIssuer,
		"MCP_JWT_AUDIENCE=" + mcpAudience,
		"TZ=UTC",
	}
	// 只拼接本次预检生成的资源和回环依赖，不继承开发环境中的同名配置。
	if password := os.Getenv("REDIS_PASSWORD"); password != "" {
		env = append(env, "REDIS_PASSWORD="+password)
	}
	return env, nil
}

func freeAddress() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", errors.New("reserve HTTP address failed")
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		return "", errors.New("release HTTP address failed")
	}
	return addr, nil
}

func startChild(path string, env []string, name string) (*child, error) {
	command := exec.Command(path)
	command.Dir = mustTempDir()
	command.Env = append([]string(nil), env...)
	c := &child{cmd: command, done: make(chan struct{})}
	command.Stdout = &c.logs
	command.Stderr = &c.logs
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start %s failed", name)
	}
	go func() {
		c.err = command.Wait()
		close(c.done)
	}()
	return c, nil
}

func mustTempDir() string {
	dir, err := os.MkdirTemp("", "agent-v2-week7-mainchain-*")
	if err != nil {
		return os.TempDir()
	}
	return dir
}

func (c *child) stop() {
	if c == nil || c.cmd == nil {
		return
	}
	select {
	case <-c.done:
		return
	default:
	}
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

func assertChildLogsSafe(process *child, databaseURL string) error {
	if process == nil {
		return nil
	}
	logs := process.logs.bytes()
	for _, secret := range []string{
		fakeAPIKey, authSecret, mcpSecret, adminPassword, databaseURL,
		primaryTitle, primaryQuestion, primaryKey, duplicateKey, "acceptance-duplicate-question",
	} {
		if secret != "" && bytes.Contains(logs, []byte(secret)) {
			return errors.New("acceptance process logs contain sensitive test data")
		}
	}
	return nil
}

func waitForServer(ctx context.Context, process *child) (string, error) {
	addr := commandEnvValue(process.cmd, "HTTP_ADDR")
	if addr == "" {
		return "", errors.New("server HTTP_ADDR is missing")
	}
	base := "http://" + addr
	client := newHTTPClient()
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		// 只接受当前子进程监听地址的健康响应，避免把其他服务的端口误判为就绪。
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
		if err == nil {
			response, callErr := client.Do(request)
			if callErr == nil {
				_ = response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return base, nil
				}
			}
		}
		select {
		case <-process.done:
			return "", errors.New("server exited before readiness")
		case <-ctx.Done():
			return "", errors.New("server readiness timed out")
		case <-ticker.C:
		}
	}
}

func runBootstrap(ctx context.Context, binary string, env []string) error {
	command := exec.CommandContext(ctx, binary, "bootstrap", "-username", ownerUsername, "-tenant-name", ownerTenant)
	command.Dir = mustTempDir()
	// 账号密码只注入一次性维护命令，不进入 server/worker 环境。
	command.Env = append(append([]string(nil), env...), "AUTH_ADMIN_PASSWORD="+adminPassword)
	if output, err := command.CombinedOutput(); err != nil {
		_ = output
		return errors.New("bootstrap acceptance owner failed")
	}
	return nil
}

func login(ctx context.Context, address, username, password string) (*apiClient, error) {
	client := &apiClient{base: address, http: newHTTPClient()}
	body := map[string]string{"username": username, "password": password, "tenant_id": "local"}
	result, status, err := client.request(ctx, http.MethodPost, "/auth/login", "", body)
	if err != nil || status != http.StatusOK {
		client.http.CloseIdleConnections()
		return nil, errors.New("acceptance owner login failed")
	}
	token, err := stringField(result, "access_token")
	if err != nil {
		client.http.CloseIdleConnections()
		return nil, err
	}
	client.token = token
	return client, nil
}

func createConversation(ctx context.Context, api *apiClient) (string, error) {
	result, status, err := api.request(ctx, http.MethodPost, "/conversations", "", map[string]string{"title": primaryTitle})
	if err != nil || status != http.StatusCreated {
		return "", errors.New("create acceptance conversation failed")
	}
	return stringField(result, "id")
}

func submitAsync(ctx context.Context, api *apiClient, conversationID, key, question string) (map[string]any, error) {
	result, _, err := api.request(ctx, http.MethodPost, "/conversations/"+conversationID+"/runs", key,
		map[string]any{"question": question, "execution": "async", "mode": "auto"})
	return result, err
}

func submitConcurrentDuplicates(ctx context.Context, api *apiClient, conversationID string) error {
	type response struct {
		body   map[string]any
		status int
		err    error
	}
	results := make(chan response, 2)
	var group sync.WaitGroup
	// 两个请求同时使用同一幂等键，必须返回同一个 Run ID。
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			body, status, err := api.request(ctx, http.MethodPost, "/conversations/"+conversationID+"/runs",
				duplicateKey, map[string]any{"question": "acceptance-duplicate-question", "execution": "async", "mode": "auto"})
			results <- response{body: body, status: status, err: err}
		}()
	}
	group.Wait()
	close(results)
	var runID string
	for result := range results {
		if result.err != nil || (result.status != http.StatusAccepted && result.status != http.StatusOK) {
			return errors.New("concurrent duplicate submission returned an invalid response")
		}
		current, err := stringField(result.body, "run_id")
		if err != nil {
			return err
		}
		if runID == "" {
			runID = current
		} else if runID != current {
			return errors.New("concurrent duplicate submission returned different run IDs")
		}
	}
	return nil
}

func waitForTerminal(ctx context.Context, api *apiClient, runID string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		// 轮询只读取安全状态投影，终态之外继续等待，不读取正文或内部诊断。
		result, status, err := api.request(ctx, http.MethodGet, "/runs/"+runID, "", nil)
		if err == nil && status == http.StatusOK {
			switch result["status"] {
			case "succeeded", "failed", "canceled", "need_input", "waiting_approval", "pending_verification":
				if result["status"] != "succeeded" {
					return errors.New("worker reached an unexpected terminal state")
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("worker terminal state timed out")
		case <-ticker.C:
		}
	}
}

func waitForPendingZero(ctx context.Context, client *redis.Client) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		// Pending 清零是 ACK 已被 Redis 确认的直接证据，不用日志替代它。
		summary, err := client.XPending(ctx, os.Getenv("REDIS_STREAM"), os.Getenv("ASYNC_WORKER_GROUP")).Result()
		if err == nil && summary.Count == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("Redis Consumer Group Pending did not reach zero")
		case <-ticker.C:
		}
	}
}

func getRun(ctx context.Context, api *apiClient, runID string) (map[string]any, error) {
	result, status, err := api.request(ctx, http.MethodGet, "/runs/"+runID, "", nil)
	if err != nil || status != http.StatusOK {
		return nil, errors.New("get acceptance run failed")
	}
	return result, nil
}

func openDatabase(ctx context.Context) (*pgx.Conn, error) {
	conn, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return nil, errors.New("connect acceptance PostgreSQL failed")
	}
	return conn, nil
}

func openRedis() (*redis.Client, error) {
	db, err := strconv.Atoi(os.Getenv("REDIS_DB"))
	if err != nil {
		return nil, errors.New("invalid acceptance REDIS_DB")
	}
	client := redis.NewClient(&redis.Options{
		Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"), DB: db,
		DialTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
	})
	if err := client.Ping(context.Background()).Err(); err != nil {
		client.Close()
		return nil, errors.New("connect acceptance Redis failed")
	}
	return client, nil
}

func readDatabaseState(ctx context.Context, conn *pgx.Conn, runID, key string) (databaseState, error) {
	var state databaseState
	// 同时读取 Run 状态、投递事实和幂等键计数，避免只凭 HTTP 响应判断一致性。
	err := conn.QueryRow(ctx, `
		select status, async_dispatch_status, coalesce(async_stream_id, ''), 
		       (select count(*) from agent_runs where tenant_id = 'local' and idempotency_key = $2),
		       (select count(*) from agent_runs where tenant_id = 'local')
		from agent_runs where tenant_id = 'local' and id = $1`, runID, key).
		Scan(&state.status, &state.dispatch, &state.streamID, &state.countByKey, &state.totalRunRows)
	if err != nil {
		return databaseState{}, errors.New("read acceptance PostgreSQL run state failed")
	}
	return state, nil
}

func countByIdempotencyKey(ctx context.Context, conn *pgx.Conn, key string) (int, error) {
	var count int
	if err := conn.QueryRow(ctx,
		`select count(*) from agent_runs where tenant_id = 'local' and idempotency_key = $1`, key).Scan(&count); err != nil {
		return 0, errors.New("count acceptance idempotency rows failed")
	}
	return count, nil
}

func readStreamState(ctx context.Context, client *redis.Client, runID, streamID string) (streamState, error) {
	stream := os.Getenv("REDIS_STREAM")
	// 读取唯一 Stream、发布 marker 和 Pending 摘要，核对三者是否绑定到同一 Run。
	entries, err := client.XRange(ctx, stream, "-", "+").Result()
	if err != nil {
		return streamState{}, errors.New("read acceptance Redis stream failed")
	}
	if len(entries) == 0 {
		return streamState{}, errors.New("acceptance Redis stream is empty")
	}
	markerKey := "agent-v2:async-publication:" +
		hex.EncodeToString([]byte("local")) + ":" + hex.EncodeToString([]byte(runID))
	marker, err := client.Get(ctx, markerKey).Result()
	if err != nil {
		return streamState{}, errors.New("read acceptance publication marker failed")
	}
	matching := 0
	for _, entry := range entries {
		if entry.ID != streamID {
			continue
		}
		if value, ok := entry.Values["run_id"]; ok && fmt.Sprint(value) == runID {
			matching++
		}
	}
	pending, err := client.XPending(ctx, stream, os.Getenv("ASYNC_WORKER_GROUP")).Result()
	if err != nil {
		return streamState{}, errors.New("read acceptance Redis pending summary failed")
	}
	return streamState{
		length: int64(len(entries)), matching: matching, markerEquals: marker == streamID, pending: pending.Count,
	}, nil
}

func asyncStatus(result map[string]any) string {
	async, ok := result["async"].(map[string]any)
	if !ok {
		return ""
	}
	value, _ := async["dispatch_status"].(string)
	return value
}

func stringField(object map[string]any, field string) (string, error) {
	value, ok := object[field].(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("response field %s is missing", field)
	}
	return value, nil
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       15 * time.Second,
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (a *apiClient) request(ctx context.Context, method, path, key string, payload any) (map[string]any, int, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, errors.New("encode acceptance HTTP request failed")
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return nil, 0, errors.New("build acceptance HTTP request failed")
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		request.Header.Set("Authorization", "Bearer "+a.token)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	// 只解析有界 JSON 响应，不把响应正文写入日志或错误文本。
	response, err := a.http.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return nil, response.StatusCode, errors.New("acceptance HTTP response is not JSON")
	}
	return result, response.StatusCode, nil
}

// commandEnvValue 读取子进程环境中的单个值；它只用于定位当前子进程的回环监听地址。
func commandEnvValue(c *exec.Cmd, name string) string {
	if c == nil {
		return ""
	}
	prefix := name + "="
	for _, item := range c.Env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}
