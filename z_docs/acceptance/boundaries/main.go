// Command boundaries 验证第七周异步 Run 的取消、审批和授权边界。
//
// 真实 server、worker 和 auth-admin 作为子进程运行；模型使用本进程内的
// 确定性 Fake。create_issue 的草拟只需要模型提案，批准后的恢复由服务端
// 持久化流程完成，因此本入口不伪造 MCP 写工具。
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

	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const (
	fakeAPIKey    = "acceptance-boundary-key"
	fakeModel     = "acceptance-boundary-model"
	authSecret    = "YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWE="
	authIssuer    = "acceptance-boundary-auth"
	authAudience  = "acceptance-boundary-api"
	mcpSecret     = "YmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmI="
	mcpIssuer     = "acceptance-boundary-mcp"
	mcpAudience   = "acceptance-boundary-mcp-api"
	adminPassword = "acceptance-boundary-password-123"
	ownerName     = "boundary-owner"
	reviewerName  = "boundary-reviewer"
	foreignName   = "boundary-foreign"
	ownerTenant   = "Boundary Team"
	foreignTenant = "boundary-foreign-team"
	ownerQuestion = "boundary issue request"
	ownerTitle    = "boundary issue title"
	ownerBody     = "boundary issue body"
)

type options struct{ server, worker, admin string }

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	logs bytes.Buffer
	mu   sync.Mutex
	err  error
}

type client struct {
	base  string
	token string
	http  *http.Client
}

type fakeLLM struct {
	server *http.Server
	url    string
	mu     sync.Mutex
	bad    bool
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "week7-boundaries:", err)
		os.Exit(1)
	}
	fmt.Println("week7 boundary acceptance passed")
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
	defer func() {
		if worker != nil {
			worker.stop()
		}
		if server != nil {
			server.stop()
		}
	}()
	server, err = startChild(opts.server, env)
	if err != nil {
		return err
	}
	address, err := waitForServer(ctx, server)
	if err != nil {
		return err
	}
	ownerID, err := bootstrapAccounts(ctx, opts.admin, env)
	if err != nil {
		return err
	}
	reviewerID, _, err := prepareMemberships(ctx, opts.admin, env, ownerID)
	if err != nil {
		return err
	}
	owner, err := login(ctx, address, ownerName, "local")
	if err != nil {
		return err
	}
	reviewer, err := login(ctx, address, reviewerName, "local")
	if err != nil {
		return err
	}
	foreign, err := login(ctx, address, foreignName, foreignTenant)
	if err != nil {
		return err
	}
	defer owner.close()
	defer reviewer.close()
	defer foreign.close()

	conversation, err := createConversation(ctx, owner, ownerTitle)
	if err != nil {
		return err
	}
	// 先让真实 Publisher 发布，再在专用 schema/Redis 中把该条事实受控还原为
	// queued + pending，随后通过 HTTP 取消，避免依赖发布与取消的时间竞态。
	cancelRun, _, err := submitRun(ctx, owner, conversation, "cancel-key", "auto", "")
	if err != nil {
		return err
	}
	if err := resetPublishedRunToPending(ctx, cancelRun); err != nil {
		return err
	}
	cancelled, status, err := owner.request(ctx, http.MethodPost, "/runs/"+cancelRun+"/cancel", "", nil)
	if err != nil || status != http.StatusOK || cancelled["status"] != "canceled" {
		return errors.New("queued async run cancellation did not succeed")
	}
	if err := assertCanceledFacts(ctx, cancelRun); err != nil {
		return err
	}
	repeated, status, err := owner.request(ctx, http.MethodPost, "/runs/"+cancelRun+"/cancel", "", nil)
	if err != nil || status != http.StatusConflict || errorCode(repeated) != "ASYNC_RUN_NOT_CANCELLABLE" {
		return errors.New("canceled async run was cancellable again")
	}

	worker, err = startChild(opts.worker, env)
	if err != nil {
		return err
	}
	rejectedRun, rejectedApproval, err := submitRun(ctx, owner, conversation, "reject-key", "create_issue", reviewerID)
	if err != nil {
		return err
	}
	if err := waitForStatus(ctx, owner, rejectedRun, "waiting_approval"); err != nil {
		return err
	}
	rejectedHash, err := approvalHash(ctx, reviewer, rejectedApproval)
	if err != nil {
		return err
	}
	rejected, status, err := reviewer.request(ctx, http.MethodPost, "/approvals/"+rejectedApproval+"/reject", "",
		map[string]any{"binding_hash": rejectedHash})
	if err != nil || status != http.StatusOK || rejected["changed"] != true {
		return errors.New("approval rejection did not take effect")
	}
	if err := waitForStatus(ctx, owner, rejectedRun, "canceled"); err != nil {
		return err
	}
	if err := assertRunError(ctx, owner, rejectedRun, "APPROVAL_REJECTED"); err != nil {
		return err
	}

	approvedRun, approvedApproval, err := submitRun(ctx, owner, conversation, "approve-key", "create_issue", reviewerID)
	if err != nil {
		return err
	}
	if err := waitForStatus(ctx, owner, approvedRun, "waiting_approval"); err != nil {
		return err
	}
	if result, status, err := foreign.request(ctx, http.MethodGet, "/approvals/"+approvedApproval, "", nil); err != nil ||
		status != http.StatusNotFound || result == nil {
		return errors.New("foreign tenant could inspect workflow approval")
	}
	approvedHash, err := approvalHash(ctx, reviewer, approvedApproval)
	if err != nil {
		return err
	}
	approved, status, err := reviewer.request(ctx, http.MethodPost, "/approvals/"+approvedApproval+"/approve", "",
		map[string]any{"binding_hash": approvedHash})
	if err != nil || status != http.StatusOK || approved["changed"] != true {
		return errors.New("approval approval did not take effect")
	}
	if err := waitForStatus(ctx, owner, approvedRun, "succeeded"); err != nil {
		return err
	}
	if err := assertRunIssueResult(ctx, owner, approvedRun); err != nil {
		return err
	}

	expiredRun, expiredApproval, err := submitRun(ctx, owner, conversation, "expire-key", "create_issue", reviewerID)
	if err != nil {
		return err
	}
	if err := waitForStatus(ctx, owner, expiredRun, "waiting_approval"); err != nil {
		return err
	}
	if err := expireApproval(ctx, expiredApproval); err != nil {
		return err
	}
	expiredHash, err := approvalHash(ctx, reviewer, expiredApproval)
	if err != nil {
		return err
	}
	expired, status, err := reviewer.request(ctx, http.MethodPost, "/approvals/"+expiredApproval+"/approve", "",
		map[string]any{"binding_hash": expiredHash})
	if err != nil || status != http.StatusConflict || errorCode(expired) != "APPROVAL_EXPIRED" {
		return errors.New("expired approval did not reject approval decision")
	}
	if err := waitForStatus(ctx, owner, expiredRun, "failed"); err != nil {
		return err
	}
	if err := assertRunError(ctx, owner, expiredRun, "APPROVAL_EXPIRED"); err != nil {
		return err
	}

	approvalRun, approvalID, err := submitRun(ctx, owner, conversation, "revoke-key", "create_issue", reviewerID)
	if err != nil {
		return err
	}
	if err := waitForStatus(ctx, owner, approvalRun, "waiting_approval"); err != nil {
		return err
	}
	if _, err := runAdmin(ctx, opts.admin, env, "remove-membership", "-user-id", reviewerID, "-tenant-id", "local"); err != nil {
		return err
	}
	revoked, status, err := reviewer.request(ctx, http.MethodGet, "/approvals/"+approvalID, "", nil)
	if err != nil || status != http.StatusForbidden || errorCode(revoked) != "TENANT_ACCESS_DENIED" {
		return errors.New("revoked approver retained approval access")
	}

	if fake.invalidRequest() {
		return errors.New("boundary Fake LLM received an invalid request")
	}
	if err := assertLogsSafe(server, worker); err != nil {
		return err
	}
	return nil
}

func parseOptions() (options, error) {
	flags := flag.NewFlagSet("week7-boundaries", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var opts options
	flags.StringVar(&opts.server, "server", "", "path to server")
	flags.StringVar(&opts.worker, "worker", "", "path to worker")
	flags.StringVar(&opts.admin, "admin", "", "path to auth-admin")
	if err := flags.Parse(os.Args[1:]); err != nil || opts.server == "" || opts.worker == "" || opts.admin == "" || flags.NArg() != 0 {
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
		return nil, errors.New("listen boundary Fake LLM failed")
	}
	fake := &fakeLLM{url: "http://" + listener.Addr().String()}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", fake.serve)
	fake.server = &http.Server{Handler: mux}
	go func() { _ = fake.server.Serve(listener) }()
	return fake, nil
}

func (f *fakeLLM) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	w.Header().Set("Content-Type", "application/json")
	// 所有草拟请求返回同一合法提案，审批分支的状态差异由 HTTP 决定驱动。
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": fakeModel,
		"choices": []any{map[string]any{"message": map[string]any{
			"role":    "assistant",
			"content": `{"action":"propose_issue","arguments":{"title":"boundary issue title","description":"boundary issue body","kind":"bug"}}`,
		}}},
		"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	})
}

func (f *fakeLLM) close() {
	if f != nil && f.server != nil {
		_ = f.server.Shutdown(context.Background())
	}
}

func (f *fakeLLM) invalidRequest() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bad
}

func processEnvironment(fakeURL string) ([]string, error) {
	// 为本次验收分配独立回环端口，只把预检生成的数据库和 Redis 配置传给子进程。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("reserve boundary HTTP address failed")
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		return nil, errors.New("release boundary HTTP address failed")
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HTTP_ADDR=" + addr,
		"HTTP_READ_HEADER_TIMEOUT=2s",
		"HTTP_SHUTDOWN_TIMEOUT=3s",
		"AGENT_REQUEST_TIMEOUT=2m",
		"DATABASE_URL=" + os.Getenv("DATABASE_URL"),
		"DATABASE_TIMEOUT=5s",
		"DATABASE_MAX_CONNS=6",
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
		"MCP_ADDR=127.0.0.1:1",
		"MCP_CALL_TIMEOUT=5s",
		"MCP_JWT_SECRET=" + mcpSecret,
		"MCP_JWT_ISSUER=" + mcpIssuer,
		"MCP_JWT_AUDIENCE=" + mcpAudience,
		"TZ=UTC",
	}
	// Redis 密码若存在只传给子进程，不写入验收输出或错误文本。
	if password := os.Getenv("REDIS_PASSWORD"); password != "" {
		env = append(env, "REDIS_PASSWORD="+password)
	}
	return env, nil
}

func startChild(path string, env []string) (*child, error) {
	// 子进程只继承显式环境，避免从项目 .env 或调用者环境读取公共资源。
	command := exec.Command(path)
	command.Dir = os.TempDir()
	command.Env = append([]string(nil), env...)
	c := &child{cmd: command, done: make(chan struct{})}
	command.Stdout = c
	command.Stderr = c
	if err := command.Start(); err != nil {
		return nil, errors.New("start acceptance child failed")
	}
	go func() {
		c.err = command.Wait()
		close(c.done)
	}()
	return c, nil
}

func (c *child) Write(data []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logs.Write(data)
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

func waitForServer(ctx context.Context, process *child) (string, error) {
	addr := envValue(process.cmd.Env, "HTTP_ADDR")
	if addr == "" {
		return "", errors.New("boundary server HTTP_ADDR is missing")
	}
	base := "http://" + addr
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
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
			return "", errors.New("boundary server exited before readiness")
		case <-ctx.Done():
			return "", errors.New("boundary server readiness timed out")
		case <-ticker.C:
		}
	}
}

func bootstrapAccounts(ctx context.Context, binary string, env []string) (string, error) {
	output, err := runAdmin(ctx, binary, env, "bootstrap", "-username", ownerName, "-tenant-name", ownerTenant)
	if err != nil {
		return "", err
	}
	var result struct {
		UserID string `json:"user_id"`
	}
	if json.Unmarshal(output, &result) != nil || result.UserID == "" {
		return "", errors.New("bootstrap did not return owner ID")
	}
	return result.UserID, nil
}

func prepareMemberships(ctx context.Context, binary string, env []string, ownerID string) (string, string, error) {
	// 先创建独立账号，再显式分配本地审批权限和外部团队成员关系。
	reviewerID, err := createUser(ctx, binary, env, reviewerName)
	if err != nil {
		return "", "", err
	}
	foreignID, err := createUser(ctx, binary, env, foreignName)
	if err != nil {
		return "", "", err
	}
	commands := [][]string{
		{"set-membership", "-user-id", reviewerID, "-tenant-id", "local", "-role", "maintainer"},
		{"create-tenant", "-tenant-id", foreignTenant, "-tenant-name", foreignTenant, "-created-by", ownerID},
		{"set-membership", "-user-id", foreignID, "-tenant-id", foreignTenant, "-role", "developer"},
	}
	for _, args := range commands {
		if _, err := runAdmin(ctx, binary, env, args...); err != nil {
			return "", "", err
		}
	}
	return reviewerID, foreignID, nil
}

func createUser(ctx context.Context, binary string, env []string, username string) (string, error) {
	output, err := runAdmin(ctx, binary, env, "create-user", "-username", username)
	if err != nil {
		return "", err
	}
	var result struct {
		UserID string `json:"user_id"`
	}
	if json.Unmarshal(output, &result) != nil || result.UserID == "" {
		return "", errors.New("create-user did not return user ID")
	}
	return result.UserID, nil
}

func runAdmin(ctx context.Context, binary string, env []string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, binary, args...)
	command.Env = append(append([]string(nil), env...), "AUTH_ADMIN_PASSWORD="+adminPassword)
	output, err := command.Output()
	if err != nil {
		return nil, errors.New("auth-admin operation failed")
	}
	return output, nil
}

func login(ctx context.Context, address, username, tenant string) (*client, error) {
	c := &client{base: address, http: &http.Client{Timeout: 15 * time.Second}}
	result, status, err := c.request(ctx, http.MethodPost, "/auth/login", "", map[string]string{
		"username": username, "password": adminPassword, "tenant_id": tenant,
	})
	if err != nil || status != http.StatusOK {
		c.close()
		return nil, errors.New("boundary login failed")
	}
	c.token, _ = result["access_token"].(string)
	if c.token == "" {
		c.close()
		return nil, errors.New("boundary login token missing")
	}
	return c, nil
}

func (c *client) close() {
	if c != nil && c.http != nil {
		c.http.CloseIdleConnections()
	}
}

func createConversation(ctx context.Context, c *client, title string) (string, error) {
	result, status, err := c.request(ctx, http.MethodPost, "/conversations", "", map[string]string{"title": title})
	if err != nil || status != http.StatusCreated {
		return "", errors.New("create boundary conversation failed")
	}
	id, _ := result["id"].(string)
	if id == "" {
		return "", errors.New("boundary conversation ID missing")
	}
	return id, nil
}

func submitRun(ctx context.Context, c *client, conversation, key, mode, approver string) (string, string, error) {
	body := map[string]any{"question": ownerQuestion, "execution": "async", "mode": mode}
	if approver != "" {
		body["approver_user_id"] = approver
	}
	result, status, err := c.request(ctx, http.MethodPost, "/conversations/"+conversation+"/runs", key, body)
	if err != nil || (status != http.StatusAccepted && status != http.StatusOK) {
		return "", "", errors.New("submit boundary run failed")
	}
	runID, _ := result["run_id"].(string)
	if runID == "" {
		return "", "", errors.New("boundary run ID missing")
	}
	if mode != "create_issue" {
		return runID, "", nil
	}
	if err := waitForStatus(ctx, c, runID, "waiting_approval"); err != nil {
		return "", "", err
	}
	result, status, err = c.request(ctx, http.MethodGet, "/runs/"+runID, "", nil)
	if err != nil || status != http.StatusOK {
		return "", "", errors.New("read boundary waiting approval failed")
	}
	approval, ok := result["approval"].(map[string]any)
	if !ok {
		return "", "", errors.New("boundary approval missing after worker pause")
	}
	approvalID, _ := approval["approval_id"].(string)
	if approvalID == "" {
		return "", "", errors.New("boundary approval ID missing")
	}
	return runID, approvalID, nil
}

func waitForStatus(ctx context.Context, c *client, runID, want string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		result, status, err := c.request(ctx, http.MethodGet, "/runs/"+runID, "", nil)
		if err == nil && status == http.StatusOK && result["status"] == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("run did not reach %s", want)
		case <-ticker.C:
		}
	}
}

func approvalHash(ctx context.Context, c *client, approvalID string) (string, error) {
	result, status, err := c.request(ctx, http.MethodGet, "/approvals/"+approvalID, "", nil)
	if err != nil || status != http.StatusOK {
		return "", errors.New("read boundary approval failed")
	}
	approval, ok := result["approval"].(map[string]any)
	if !ok {
		return "", errors.New("boundary approval detail missing")
	}
	hash, _ := approval["binding_hash"].(string)
	if len(hash) != 64 {
		return "", errors.New("boundary approval binding hash missing")
	}
	return hash, nil
}

func expireApproval(ctx context.Context, approvalID string) error {
	// 读取完整绑定并向过去平移 25 小时，保持 expires_at=created_at+24h 约束。
	conn, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("connect boundary PostgreSQL for expiry failed")
	}
	defer conn.Close(ctx)
	var approval store.Approval
	var runID *string
	if err := conn.QueryRow(ctx, `
		select a.approval_id,a.tenant_id,a.requester_user_id,a.approver_user_id,coalesce(a.idempotency_key,''),a.run_id,
		       a.operation_id,a.tool_name,a.tool_version,a.target_kind,a.require_absent,a.issue_id,a.title,a.description,
		       a.kind,a.initial_status,a.assignee,a.binding_hash,r.execution_version,a.status,a.created_at,a.expires_at,
		       a.decided_at,a.decided_by
		from approvals a join agent_runs r on r.tenant_id=a.tenant_id and r.id=a.run_id
		where a.tenant_id='local' and a.approval_id=$1 and a.status='pending'`, approvalID).Scan(
		&approval.ApprovalID, &approval.TenantID, &approval.RequesterUserID, &approval.ApproverUserID,
		&approval.RequestKey, &runID, &approval.OperationID, &approval.ToolName, &approval.ToolVersion,
		&approval.TargetKind, &approval.RequireAbsent, &approval.IssueID, &approval.Title,
		&approval.Description, &approval.Kind, &approval.InitialStatus, &approval.Assignee,
		&approval.BindingHash, &approval.ExecutionVersion, &approval.Status, &approval.CreatedAt,
		&approval.ExpiresAt, &approval.DecidedAt, &approval.DecidedBy); err != nil {
		return errors.New("read boundary approval for expiry failed")
	}
	approval.RunID = runID
	approval.CreatedAt = approval.CreatedAt.Add(-25 * time.Hour)
	approval.ExpiresAt = approval.ExpiresAt.Add(-25 * time.Hour)
	hash, err := store.ApprovalBindingHash(approval.BindingInput())
	if err != nil {
		return errors.New("rebuild expired boundary approval binding failed")
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return errors.New("begin expired boundary approval fixture failed")
	}
	defer tx.Rollback(ctx)
	// 只在专用 schema 中临时关闭不允许改写历史绑定的触发器，提交后立即恢复。
	if _, err := tx.Exec(ctx, `alter table approvals disable trigger approvals_guard_trigger`); err != nil {
		return errors.New("disable approval fixture guard failed")
	}
	if _, err := tx.Exec(ctx, `update approvals set created_at=$2,expires_at=$3,binding_hash=$4
		where tenant_id='local' and approval_id=$1 and status='pending'`,
		approvalID, approval.CreatedAt, approval.ExpiresAt, hash); err != nil {
		return errors.New("age boundary approval failed")
	}
	if runID != nil {
		if _, err := tx.Exec(ctx, `alter table agent_runs disable trigger agent_runs_workflow_guard_trigger`); err != nil {
			return errors.New("disable Run fixture guard failed")
		}
		if _, err := tx.Exec(ctx, `update agent_runs set created_at=created_at-interval '25 hours',
			draft_deadline_at=draft_deadline_at-interval '25 hours',
			async_deadline_at=async_deadline_at-interval '25 hours'
			where tenant_id='local' and id=$1`, *runID); err != nil {
			return fmt.Errorf("age boundary Run failed: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `set constraints all immediate;
		alter table approvals enable trigger approvals_guard_trigger`); err != nil {
		return errors.New("restore approval fixture guard failed")
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("commit expired boundary approval fixture failed")
	}
	if _, err := conn.Exec(ctx, `alter table agent_runs enable trigger agent_runs_workflow_guard_trigger`); err != nil {
		return errors.New("restore Run fixture guard failed")
	}
	return nil
}

func assertCanceledFacts(ctx context.Context, runID string) error {
	// 同时核对 PostgreSQL 投递字段和 Redis Stream 长度，避免只凭 HTTP 状态判断取消成功。
	conn, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("connect boundary PostgreSQL failed")
	}
	defer conn.Close(ctx)
	var status, dispatch string
	var streamID, attempted, published *string
	if err := conn.QueryRow(ctx, `select status, async_dispatch_status, async_stream_id,
		async_dispatch_attempted_at::text, async_published_at::text from agent_runs
		where tenant_id='local' and id=$1`, runID).Scan(&status, &dispatch, &streamID, &attempted, &published); err != nil {
		return errors.New("read canceled boundary facts failed")
	}
	if status != "canceled" || dispatch != "pending" || streamID != nil || attempted != nil || published != nil {
		return errors.New("canceled boundary facts changed unexpectedly")
	}
	redisClient := redis.NewClient(&redis.Options{
		Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"), DB: mustInt(os.Getenv("REDIS_DB")),
	})
	defer redisClient.Close()
	length, err := redisClient.XLen(ctx, os.Getenv("REDIS_STREAM")).Result()
	if err != nil || length != 0 {
		return errors.New("canceled boundary pending fixture left a Redis entry")
	}
	return nil
}

func resetPublishedRunToPending(ctx context.Context, runID string) error {
	// 只读取并删除当前 Run 的 marker/entry，再清空对应投递字段，构造确定性的 pending 夹具。
	conn, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("connect boundary PostgreSQL for pending fixture failed")
	}
	defer conn.Close(ctx)
	var streamID string
	if err := conn.QueryRow(ctx, `select coalesce(async_stream_id, '') from agent_runs
		where tenant_id='local' and id=$1 and status='queued' and async_dispatch_status='published'`, runID).Scan(&streamID); err != nil {
		return errors.New("read published boundary fixture failed")
	}
	if streamID == "" {
		return errors.New("published boundary fixture has no Stream ID")
	}
	redisClient := redis.NewClient(&redis.Options{
		Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"), DB: mustInt(os.Getenv("REDIS_DB")),
	})
	defer redisClient.Close()
	marker := "agent-v2:async-publication:" + hex.EncodeToString([]byte("local")) + ":" + hex.EncodeToString([]byte(runID))
	if err := redisClient.Del(ctx, marker).Err(); err != nil {
		return errors.New("clear pending boundary Redis fixture failed")
	}
	if err := redisClient.XDel(ctx, os.Getenv("REDIS_STREAM"), streamID).Err(); err != nil {
		return errors.New("delete pending boundary Stream entry failed")
	}
	if _, err := conn.Exec(ctx, `alter table agent_runs disable trigger agent_runs_workflow_guard_trigger`); err != nil {
		return errors.New("disable pending boundary fixture guard failed")
	}
	if _, err := conn.Exec(ctx, `update agent_runs set async_dispatch_status='pending',
		async_stream_id=null, async_dispatch_attempted_at=null, async_published_at=null
		where tenant_id='local' and id=$1 and status='queued' and async_dispatch_status='published'`, runID); err != nil {
		return errors.New("restore pending boundary PostgreSQL fixture failed")
	}
	if _, err := conn.Exec(ctx, `alter table agent_runs enable trigger agent_runs_workflow_guard_trigger`); err != nil {
		return errors.New("restore pending boundary fixture guard failed")
	}
	return nil
}

func assertRunError(ctx context.Context, c *client, runID, want string) error {
	result, status, err := c.request(ctx, http.MethodGet, "/runs/"+runID, "", nil)
	if err != nil || status != http.StatusOK || result["error_code"] != want {
		return fmt.Errorf("run error code is not %s", want)
	}
	return nil
}

func assertRunIssueResult(ctx context.Context, c *client, runID string) error {
	result, status, err := c.request(ctx, http.MethodGet, "/runs/"+runID, "", nil)
	if err != nil || status != http.StatusOK {
		return errors.New("read approved issue result failed")
	}
	issueID, _ := result["issue_id"].(string)
	if issueID == "" {
		return errors.New("approved issue result missing issue ID")
	}
	return nil
}

func errorCode(result map[string]any) string {
	if value, ok := result["error"].(map[string]any); ok {
		code, _ := value["code"].(string)
		return code
	}
	return ""
}

func assertLogsSafe(children ...*child) error {
	for _, process := range children {
		if process == nil {
			continue
		}
		process.mu.Lock()
		data := append([]byte(nil), process.logs.Bytes()...)
		process.mu.Unlock()
		for _, marker := range []string{
			fakeAPIKey, authSecret, mcpSecret, adminPassword, ownerQuestion, ownerTitle, ownerBody, os.Getenv("DATABASE_URL"),
		} {
			if marker != "" && bytes.Contains(data, []byte(marker)) {
				return errors.New("boundary process logs contain sensitive data")
			}
		}
	}
	return nil
}

func envValue(values []string, name string) string {
	prefix := name + "="
	for _, value := range values {
		if strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix)
		}
	}
	return ""
}

func mustInt(value string) int {
	number, _ := strconv.Atoi(value)
	return number
}

func (c *client) request(ctx context.Context, method, path, key string, payload any) (map[string]any, int, error) {
	// 请求体和响应体都使用有界 JSON 处理，错误文本不携带响应正文或凭证。
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, errors.New("encode boundary request failed")
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, 0, errors.New("build boundary request failed")
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return nil, response.StatusCode, errors.New("boundary response is not JSON")
	}
	return result, response.StatusCode, nil
}
