package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"agent-v2/internal/config"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

type commitsProcessModel struct {
	mu          sync.Mutex
	repository  string
	step, calls int
}

func (m *commitsProcessModel) selectRepository(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.repository = id
	m.step = 0
}
func (m *commitsProcessModel) count() int { m.mu.Lock(); defer m.mu.Unlock(); return m.calls }
func (m *commitsProcessModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var body json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	decision, _ := json.Marshal(map[string]any{"action": "call_tool", "tool_name": "list_recent_commits", "arguments": map[string]string{"repository_id": m.repository}})
	replies := []string{`{"summary":"合成提交查询"}`, string(decision), `{"action":"answer"}`, `{"answer":"已读取合成提交。"}`}
	if m.step >= len(replies) {
		http.Error(w, "unexpected request", 500)
		return
	}
	content := replies[m.step]
	m.step++
	m.calls++
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}}})
}

func buildGitCLI(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(t.Context(), restartGo, "build", "-race", "-o", path, "../"+name)
	cmd.Env = append(os.Environ(), "GOROOT="+filepath.Dir(filepath.Dir(restartGo)))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建测试 CLI: %v %s", err, out)
	}
	return path
}

func runGitCLI(t *testing.T, binary string, process *restartProcess, token string, wantSuccess bool, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+token)
	var out, diag bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &diag
	err := cmd.Run()
	if (err == nil) != wantSuccess {
		t.Fatalf("CLI 成功状态错误 want=%t，诊断=%s", wantSuccess, diag.String())
	}
	if (token != "" && strings.Contains(diag.String(), token)) || strings.Contains(diag.String(), "postgres://") {
		t.Fatal("CLI 诊断泄露凭证")
	}
	if !wantSuccess && (out.Len() != 0 || diag.Len() == 0) {
		t.Fatal("失败 CLI 输出错误")
	}
	return out.Bytes()
}

func TestIntegrationGitCommitsLifecycle(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL 未设置；真实 Git/HTTP/CLI/PostgreSQL 进程验收未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	st, observer, isolated := restartDatabase(t, dsn, &children)
	dirA := testutil.Repository(t, "合成主线记录")
	dirB := testutil.Repository(t, "合成主线记录")
	dirC := testutil.Repository(t, "第二团队合成记录")
	head := testutil.Git(t, dirA, "rev-parse", "HEAD")
	if head != testutil.Git(t, dirB, "rev-parse", "HEAD") {
		t.Fatal("同哈希隔离夹具不满足前提")
	}
	approval, _ := json.Marshal([]config.GitModelAccessApproval{{TenantID: "local", RepositoryID: "repo-a", CommitID: head}})
	model := &commitsProcessModel{}
	upstream := httptest.NewServer(model)
	t.Cleanup(upstream.Close)
	binary := buildRestartServer(t)
	process := startRestartServer(t, &children, binary, isolated, upstream.URL, restartKey, restartModel, "GIT_MODEL_ACCESS_ALLOWLIST="+string(approval))
	owner := newAuthorizedRestartAPI(t, process.url, st)
	adminCLI := buildGitCLI(t, "git-repositories-admin")
	previewCLI := buildGitCLI(t, "git-commits-preview")
	payload := map[string]any{"question": "查询指定仓库合成提交", "mode": "auto"}
	// 空表启动仍公布工具；仓库稍后登记，不重启服务即可被查询。
	model.selectRepository("repo-a")
	owner.request(t, "POST", "/agent", "", payload, 403)
	for _, pair := range [][2]string{{"repo-a", dirA}, {"repo-b", dirB}} {
		args := []string{"register", "-repository-id", pair[0], "-tenant-id", "local", "-name", "Fixture", "-path", pair[1]}
		if string(runGitCLI(t, adminCLI, process, "", true, args...)) != "created\n" {
			t.Fatal("登记没有创建")
		}
		if string(runGitCLI(t, adminCLI, process, "", true, args...)) != "unchanged\n" {
			t.Fatal("登记不幂等")
		}
	}
	raw := runGitCLI(t, previewCLI, process, owner.token, true, "-repository-id", "repo-b")
	var preview struct {
		Candidates []config.GitModelAccessApproval `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].RepositoryID != "repo-b" || preview.Candidates[0].CommitID != head {
		t.Fatal("预览候选错误")
	}
	model.selectRepository("repo-a")
	owner.request(t, "POST", "/agent", "", payload, 200)
	count := model.count()
	model.selectRepository("repo-b")
	owner.request(t, "POST", "/agent", "", payload, 403)
	if model.count()-count != 2 {
		t.Fatal("同哈希其他仓库复用了批准")
	}

	c := owner.request(t, "POST", "/conversations", "", map[string]any{"title": "Git fixture"}, 201)
	path := "/conversations/" + restartString(t, c, "id") + "/runs"
	model.selectRepository("repo-a")
	first := owner.request(t, "POST", path, "git-success-key", payload, 201)
	runID := restartString(t, first, "run_id")
	saved, err := st.GetRunResult(t.Context(), "local", "user-1", runID)
	if err != nil || saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 || !strings.Contains(string(saved.ToolCalls[0].Output), head) {
		t.Fatal("真实 Run 快照未保存")
	}
	runGitCLI(t, adminCLI, process, "", true, "set-status", "-repository-id", "repo-a", "-tenant-id", "local", "-status", "disabled")
	count = model.count()
	owner.request(t, "POST", path, "git-success-key", payload, 200)
	owner.request(t, "GET", "/runs/"+runID, "", nil, 200)
	if model.count() != count {
		t.Fatal("停用后历史回放触发模型")
	}
	model.selectRepository("repo-a")
	denied := owner.request(t, "POST", path, "git-disabled-key", payload, 403)
	failed, err := st.GetRunResult(t.Context(), "local", "user-1", restartString(t, denied, "run_id"))
	if err != nil || failed.Run.Status != store.RunStatusFailed || failed.Run.ErrorCode != "PERMISSION_DENIED" || len(failed.ToolCalls) != 0 {
		t.Fatal("停用拒绝 Run 收尾错误")
	}
	runGitCLI(t, previewCLI, process, owner.token, false, "-repository-id", "repo-a")
	runGitCLI(t, adminCLI, process, "", true, "set-status", "-repository-id", "repo-a", "-tenant-id", "local", "-status", "enabled")
	model.selectRepository("repo-a")
	owner.request(t, "POST", "/agent", "", payload, 200)

	// 第二团队既不能读取第一团队仓库，也不能借相同权限级别使用第一团队的批准。
	if err := st.CreateTenant(t.Context(), store.CreateTenantParams{TenantID: "team-b", Name: "Other", CreatedBy: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMembership(t.Context(), "user-1", "team-b", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, adminCLI, process, "", true, "register", "-repository-id", "repo-c", "-tenant-id", "team-b", "-name", "Other", "-path", dirC)
	login := authenticationRequest(t, process.url, "POST", "/auth/login", "", map[string]string{"username": "business-owner", "password": authenticationTestPassword, "tenant_id": "team-b"}, 200)
	foreign := newRestartAPI(t, process.url)
	foreign.token = restartString(t, login, "access_token")
	model.selectRepository("repo-a")
	foreign.request(t, "POST", "/agent", "", payload, 403)
	model.selectRepository("repo-c")
	foreign.request(t, "POST", "/agent", "", payload, 403)
	runGitCLI(t, previewCLI, process, foreign.token, false, "-repository-id", "repo-a")
	runGitCLI(t, previewCLI, process, foreign.token, true, "-repository-id", "repo-c")
	foreign.request(t, "GET", "/runs/"+runID, "", nil, 404)

	// 真实断管分别验证写库后诊断和只读预览诊断，绝不描述成事务回滚。
	for _, tc := range []struct {
		binary, token, want string
		args                []string
	}{
		{adminCLI, "", "committed", []string{"set-status", "-repository-id", "repo-b", "-tenant-id", "local", "-status", "disabled"}},
		{previewCLI, owner.token, "preview completed", []string{"-repository-id", "repo-a"}},
	} {
		read, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := read.Close(); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), tc.binary, tc.args...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(append([]string{}, process.cmd.Env...), "AGENT_ACCESS_TOKEN="+tc.token)
		var diag bytes.Buffer
		cmd.Stdout = write
		cmd.Stderr = &diag
		err = cmd.Run()
		_ = write.Close()
		if err == nil || !strings.Contains(diag.String(), tc.want) {
			t.Fatal("真实 EPIPE 未正确报告")
		}
	}
	count = model.count()
	process.stop(t)
	process = startRestartServer(t, &children, binary, isolated, upstream.URL, restartKey, restartModel)
	owner.url = process.url
	owner.request(t, "GET", "/runs/"+runID, "", nil, 200)
	owner.request(t, "POST", path, "git-success-key", payload, 200)
	if model.count() != count {
		t.Fatal("重启后回放触发模型")
	}
	model.selectRepository("repo-a")
	unapproved := owner.request(t, "POST", path, "git-unapproved-key", payload, 403)
	failed, err = st.GetRunResult(t.Context(), "local", "user-1", restartString(t, unapproved, "run_id"))
	if err != nil || failed.Run.ErrorCode != "MODEL_ACCESS_NOT_APPROVED" || len(failed.ToolCalls) != 0 {
		t.Fatal("无批准 Run 收尾错误")
	}
	if _, err := observer.Exec(t.Context(), "drop table git_repositories"); err != nil {
		t.Fatal(err)
	}
	model.selectRepository("repo-a")
	broken := owner.request(t, "POST", path, "git-fault-key", payload, 500)
	failed, err = st.GetRunResult(t.Context(), "local", "user-1", restartString(t, broken, "run_id"))
	if err != nil || failed.Run.ErrorCode != "INTERNAL_ERROR" || failed.Run.Status != store.RunStatusFailed {
		t.Fatal("数据库故障被伪装为未找到")
	}
	for _, child := range children {
		child.stop(t)
		logs, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(logs, []string{owner.token, foreign.token, isolated, dirA, dirB, dirC, "合成主线记录", "查询指定仓库合成提交", "git-success-key"}) != nil {
			t.Fatal("Git 日志泄露敏感值")
		}
	}
}
