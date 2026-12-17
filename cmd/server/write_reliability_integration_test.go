package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

// 只向夹具创建的回环服务转发一次决定。读完成功响应后才断开下游连接。
func loseApprovalResponse(t *testing.T, reviewer *restartAPI, path string, decision map[string]any) {
	t.Helper()
	received := make(chan bool, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 不向客户端写任何响应头或正文。上游失败不能算作注入成功。
		out := r.Clone(r.Context())
		out.RequestURI = ""
		out.URL.Scheme = "http"
		out.URL.Host = strings.TrimPrefix(reviewer.url, "http://")
		out.Host = out.URL.Host
		resp, err := reviewer.client.Do(out)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var v struct {
			RequestID string `json:"request_id"`
			Changed   bool   `json:"changed"`
			Approval  struct {
				ID     string `json:"approval_id"`
				Status string `json:"status"`
			} `json:"approval"`
		}
		received <- err == nil && len(data) < 1<<20 && resp.StatusCode == 200 && json.Unmarshal(data, &v) == nil &&
			v.RequestID != "" && resp.Header.Get("X-Request-ID") == v.RequestID && v.Changed &&
			v.Approval.Status == "approved" && path == "/approvals/"+v.Approval.ID+"/approve"
		panic(http.ErrAbortHandler)
	}))
	defer proxy.Close()
	// POST 没有幂等头，不允许把客户端超时、上游错误或部分响应当成成功响应丢失。
	req, err := http.NewRequestWithContext(t.Context(), "POST", proxy.URL+path, strings.NewReader(toJSON(t, decision)))
	if err != nil {
		t.Fatal("构造审批请求失败")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+reviewer.token)
	resp, err := reviewer.client.Do(req)
	if resp != nil {
		resp.Body.Close()
		t.Fatal("客户端意外收到审批响应")
	}
	if !errors.Is(err, io.EOF) {
		t.Fatal("未观察到下游连接断开")
	}
	select {
	case ok := <-received:
		if !ok {
			t.Fatal("转发器未读到完整的首次批准结果")
		}
	default:
		t.Fatal("断开发生在上游响应完成之前")
	}
}

func TestWriteReliabilityResponseLossProbe(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/approvals/test/approve" || r.Header.Get("Authorization") != "Bearer fake" {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("X-Request-ID", "req")
		_, _ = io.WriteString(w, `{"request_id":"req","changed":true,"approval":{"status":"approved","approval_id":"test"}}`)
	}))
	defer upstream.Close()
	api := newRestartAPI(t, upstream.URL)
	api.token = "fake"
	loseApprovalResponse(t, api, "/approvals/test/approve", map[string]any{"binding_hash": "fixture"})
}

type writeFlowRun struct {
	path, key, id, approval, issue, hash string
}

func (r writeFlowRun) decision() map[string]any { return map[string]any{"binding_hash": r.hash} }

func createWriteFlowRun(t *testing.T, owner, reviewer *restartAPI, model *researchModel, body map[string]any, key string) writeFlowRun {
	t.Helper()
	// 真实申请使用生产草拟期限和审批时间，只用回环模型返回合成提案。
	conv := owner.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conv, "id") + "/runs"
	args := map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug"}
	model.expect(t, nil, true, toJSON(t, map[string]any{"action": "propose_issue", "arguments": args}))
	result := owner.request(t, "POST", path, key, body, 202)
	summary, ok := result["approval"].(map[string]any)
	if !ok || result["created"] != true || result["status"] != "waiting_approval" || summary["status"] != "pending" {
		t.Fatal("未获得等待审批的结果")
	}
	// 审批人独立获取绑定和目标编号，校验真实审批窗口是 24 小时。
	approval := "/approvals/" + restartString(t, summary, "approval_id")
	detail := reviewer.request(t, "GET", approval, "", nil, 200)["approval"].(map[string]any)
	created, err := time.Parse(time.RFC3339Nano, restartString(t, detail, "created_at"))
	expires, expErr := time.Parse(time.RFC3339Nano, restartString(t, detail, "expires_at"))
	if err != nil || expErr != nil || expires.Sub(created) != 24*time.Hour {
		t.Fatal("真实审批期限不符")
	}
	return writeFlowRun{path, key, restartString(t, result, "run_id"), approval,
		restartString(t, detail["proposal"].(map[string]any), "issue_id"), restartString(t, detail, "binding_hash")}
}

func historicalWriteFlowRun(t *testing.T, db *pgx.Conn, owner, reviewer string) (writeFlowRun, time.Time) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal("初始化临期申请失败")
	}
	defer tx.Rollback(ctx)
	// 在首次插入前确定完整绑定。只有这张历史单使用合成的创建时间，不改之前的真实申请。
	const id = "run_00000000-0000-4000-8000-000000000099"
	const conv = "conv_00000000-0000-4000-8000-000000000099"
	runID := id
	a := store.Approval{TenantID: "local", RequesterUserID: owner, ApproverUserID: reviewer, RunID: &runID, ExecutionVersion: 1,
		ApprovalID: "apr_" + strings.Repeat("a", 32), OperationID: "op_" + strings.Repeat("b", 32), IssueID: "NEW-" + strings.Repeat("c", 32),
		ToolName: "create_issue", ToolVersion: 1, TargetKind: "local_issue", RequireAbsent: true,
		Title: restartTitle, Description: restartQuery, Kind: store.IssueKindBug, InitialStatus: store.IssueStatusOpen, Status: store.ApprovalStatusPending}
	if tx.QueryRow(ctx, `select clock_timestamp()+interval '3 seconds'`).Scan(&a.ExpiresAt) != nil {
		t.Fatal("读取数据库时钟失败")
	}
	a.CreatedAt = a.ExpiresAt.Add(-24 * time.Hour)
	hash, err := store.ApprovalBindingHash(a.BindingInput())
	if err != nil {
		t.Fatal("生成历史绑定失败")
	}
	write := func(sql string, args ...any) {
		t.Helper()
		if tag, err := tx.Exec(ctx, sql, args...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("临期挂单未命中一行：%T", err)
		}
	}
	// 保留草拟和挂单保护；按会话、用户消息、Run、审批的顺序写入并检查延迟约束。
	write(`insert into conversations(tenant_id,id,created_by,created_at,updated_at) values('local',$1,$2,$3,$4)`, conv, owner, a.CreatedAt.Add(-3*time.Second), a.CreatedAt)
	write(`insert into messages(tenant_id,conversation_id,id,sequence,role,content,created_at)
		values('local',$1,'msg_history',1,'user',$2,$3)`, conv, restartQuery, a.CreatedAt.Add(-2*time.Second))
	write(`insert into agent_runs(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,model,created_by,
		approver_user_id,created_at,mode,status,execution_version,draft_deadline_at)
		values('local',$1,$2,'msg_history','req_history','private-history',$3,$4,$5,$6,'create_issue','running',1,clock_timestamp()+interval '1 minute')`,
		id, conv, restartModel, owner, reviewer, a.CreatedAt.Add(-time.Second))
	write(`insert into approvals(tenant_id,approval_id,requester_user_id,approver_user_id,run_id,operation_id,tool_name,tool_version,
		target_kind,require_absent,issue_id,title,description,kind,initial_status,binding_hash,status,created_at,expires_at)
		values('local',$1,$2,$3,$4,$5,'create_issue',1,'local_issue',true,$6,$7,$8,'bug','open',$9,'pending',$10,$11)`,
		a.ApprovalID, owner, reviewer, id, a.OperationID, a.IssueID, a.Title, a.Description, hash, a.CreatedAt, a.ExpiresAt)
	write(`update agent_runs set status='waiting_approval' where tenant_id='local' and id=$1`, id)
	if tx.Commit(ctx) != nil {
		t.Fatal("历史单提交失败")
	}
	return writeFlowRun{"/conversations/" + conv + "/runs", "private-history", id, "/approvals/" + a.ApprovalID, a.IssueID, hash}, a.ExpiresAt
}

func waitWriteFlowExpiry(t *testing.T, db *pgx.Conn, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var expired bool
		if db.QueryRow(ctx, `select clock_timestamp()>=$1`, at).Scan(&expired) != nil {
			t.Fatal("读取数据库到期时刻失败")
		}
		if expired {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("临期审批未按时到期")
		case <-ticker.C:
		}
	}
}

func writeFlowSnapshot(t *testing.T, db *pgx.Conn, closing string) string {
	t.Helper()
	var data string
	err := db.QueryRow(t.Context(), `select jsonb_build_array(
		(select jsonb_agg(a order by tenant_id,approval_id) from approvals a),
		(select jsonb_agg(i order by tenant_id,issue_id) from issues i),
		(select jsonb_agg(case when id=$1 then to_jsonb(r)-'status'-'error_code'-'error_stage'-'error_op'-'finished_at'
			else to_jsonb(r) end order by tenant_id,id) from agent_runs r),
		(select jsonb_agg(c order by tenant_id,id) from conversations c),
		(select jsonb_agg(m order by tenant_id,conversation_id,sequence) from messages m),
		(select jsonb_agg(t order by tenant_id,run_id,sequence) from tool_calls t)
		)::text`, closing).Scan(&data)
	if err != nil {
		t.Fatalf("六表快照不可读：%T", err)
	}
	return data
}

func writeFlowProbe(t *testing.T, db *pgx.Conn, model *researchModel, trace func() researchTrace) func(int, int, int) {
	t.Helper()
	// 语句级触发器配合不回滚的序列记录尝试，先用零行 INSERT 校准基线。
	if _, err := db.Exec(t.Context(), `create sequence write_attempts;
		create function count_issue_insert() returns trigger language plpgsql as $$
		begin perform nextval('write_attempts');return null;end;$$;
		create trigger count_issue_insert before insert on issues for each statement execute function count_issue_insert();
		insert into issues select * from issues where false`); err != nil {
		t.Fatal("安装写尝试计数器失败")
	}
	base := trace()
	return func(calls, attempts, rows int) {
		t.Helper()
		// 模型、MCP、SQL 和最终行数分开检查；函数入口计数由 Store 覆盖探针单独验证。
		trace().requireEvents(t, base)
		var writes, issues, tools, answers int
		if db.QueryRow(t.Context(), `select (select last_value-1 from write_attempts where is_called),
			(select count(*) from issues),(select count(*) from tool_calls),(select count(*) from messages where role='assistant')`).
			Scan(&writes, &issues, &tools, &answers) != nil || writes != attempts || model.count() != calls || issues != rows || tools != rows || answers != rows {
			t.Fatalf("模型=%d INSERT=%d Issue=%d 工具=%d 助手=%d", model.count(), writes, issues, tools, answers)
		}
	}
}

func checkWriteFlowRun(t *testing.T, db *pgx.Conn, owner *restartAPI, r writeFlowRun, status string, changed bool) map[string]any {
	t.Helper()
	closing := ""
	if changed {
		closing = r.id
	}
	before := writeFlowSnapshot(t, db, closing)
	// 核对接口只给结论；助手消息、原请求和计量仍从申请人详情获取。
	path := "/runs/" + r.id
	want := map[string]any{"run_id": r.id, "status": status, "changed": changed}
	if status == "failed" {
		want["error_code"] = "ISSUE_WRITE_NOT_COMMITTED"
	}
	actual := owner.request(t, "POST", path+"/reconcile", "", map[string]any{}, 200)
	restartEqual(t, "核对结论", withoutRestartRequestID(actual), want)
	detail := withoutRestartRequestID(owner.request(t, "GET", path, "", nil, 200))
	if detail["run_id"] != r.id || detail["status"] != status || detail["error_code"] != want["error_code"] ||
		detail["approval"].(map[string]any)["status"] != "approved" || before != writeFlowSnapshot(t, db, closing) {
		t.Fatal("详情、审批或六表快照与核对结果不符")
	}
	// 对照目标编号和结果关联，不能把回滚前出现过的目标或消息交付给申请人。
	if status == "succeeded" {
		if detail["issue_id"] != r.issue || detail["answer"] != "已创建 Issue："+r.issue || detail["assistant_message_id"] == nil ||
			len(restartObjects(t, detail, "tool_calls")) != 1 || detail["finished_at"] == nil || detail["token_usage"] == nil {
			t.Fatal("成功证据不完整")
		}
	} else if detail["issue_id"] != nil || detail["assistant_message_id"] != nil || detail["answer"] != nil || len(restartObjects(t, detail, "tool_calls")) != 0 {
		t.Fatal("未提交的执行出现部分结果")
	}
	if status == "failed" && (detail["finished_at"] == nil || detail["error_stage"] != "reconciliation" || detail["error_op"] != "verify" || detail["token_usage"] != nil) {
		t.Fatal("核对失败来源、完成时间或历史空用量不符")
	}
	return detail
}

func checkWriteFlowReplay(t *testing.T, owner, reviewer *restartAPI, r writeFlowRun, body, result map[string]any, configured bool) {
	t.Helper()
	// 审批人只能读取原决定，同向重放不能再次执行，反向决定保持冲突。
	a := reviewer.request(t, "GET", r.approval, "", nil, 200)["approval"].(map[string]any)
	if a["binding_hash"] != r.hash || a["status"] != "approved" || a["decided_at"] == nil {
		t.Fatal("重启后原决定丢失")
	}
	d := reviewer.request(t, "POST", r.approval+"/approve", "", r.decision(), 200)
	if d["changed"] != false || d["approval"].(map[string]any)["decided_at"] != a["decided_at"] {
		t.Fatal("原决定被改写")
	}
	reviewer.request(t, "POST", r.approval+"/reject", "", r.decision(), 409)
	// 无模型时只能读取和核对；恢复模型后同键必须返回原 Run 的全部业务字段。
	restartEqual(t, "重启后原结果", withoutRestartRequestID(owner.request(t, "GET", "/runs/"+r.id, "", nil, 200)), result)
	if !configured {
		restartErrorCode(t, owner.request(t, "POST", r.path, r.key, body, 503), "MODEL_NOT_CONFIGURED")
		return
	}
	restartEqual(t, "同键结果", withoutRestartRequestID(owner.request(t, "POST", r.path, r.key, body, 200)), result)
}

func expectWriteFlowRollback(t *testing.T, reviewer *restartAPI, r writeFlowRun) {
	t.Helper()
	v := reviewer.request(t, "POST", r.approval+"/approve", "", r.decision(), 500)
	if v["error"].(map[string]any)["code"] != "APPROVAL_EXECUTION_UNCONFIRMED" || len(v) != 2 || strings.Contains(toJSON(t, v), "private-") {
		t.Fatal("执行回滚未保留批准事实或泄露内部错误")
	}
}

func observeWriteFlowLock(ctx context.Context, tx pgx.Tx, seen chan<- bool) {
	defer close(seen)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := tx.QueryRow(ctx, `select exists(select 1 from pg_locks
			where not granted and pg_backend_pid()=any(pg_blocking_pids(pid)))`).Scan(&blocked)
		if err != nil || blocked {
			seen <- err == nil && blocked
			return
		}
		select {
		case <-ctx.Done():
			seen <- false
			return
		case <-ticker.C:
		}
	}
}

func checkWriteFlowTimeout(t *testing.T, db *pgx.Conn, owner *restartAPI, r writeFlowRun, status int, blockIdentity bool) {
	t.Helper()
	before := writeFlowSnapshot(t, db, "")
	ctx := t.Context()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal("无法开始超时测试事务")
	}
	defer tx.Rollback(ctx)
	if blockIdentity {
		// 在隔离 schema 内阻塞身份查询，让超时发生在进入核对事务之前。
		if _, err := tx.Exec(ctx, `lock table users in access exclusive mode`); err != nil {
			t.Fatal("未锁定认证依赖")
		}
	} else {
		// 行锁允许认证读取，直到核对事务锁定团队或成员时才会阻塞。
		sql := `select id from tenants where id='local' for no key update`
		if status == 504 {
			sql = `select user_id from memberships where tenant_id='local' for update`
		}
		if tag, err := tx.Exec(ctx, sql); err != nil || tag.RowsAffected() == 0 {
			t.Fatal("未锁定核对依赖")
		}
	}
	// 在持锁连接上确认另一个后端确实排队，排除连接超时造成的假阳性。
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	seen := make(chan bool, 1)
	go observeWriteFlowLock(wait, tx, seen)
	// HTTP 断言提前退出时也要等探针停止使用连接，再回滚同一个事务。
	defer func() {
		cancel()
		<-seen
	}()
	v := owner.request(t, "POST", "/runs/"+r.id+"/reconcile", "", map[string]any{}, status)
	if !<-seen {
		t.Fatal("未观测到核对锁等待")
	}
	// 局部超时不能误报为整请求到期，两者都不应改变原 Run。
	if status == 504 {
		restartErrorCode(t, v, "REQUEST_TIMEOUT")
	} else {
		restartEqual(t, "局部超时", v["error"], map[string]any{"code": "INTERNAL_ERROR", "message": "could not reconcile the run"})
	}
	if tx.Rollback(ctx) != nil || before != writeFlowSnapshot(t, db, "") {
		t.Fatal("超时后未保留原始数据")
	}
}

func checkWriteFlowCredential(t *testing.T, address, ownerID string, r writeFlowRun) string {
	t.Helper()
	manager, err := auth.NewMCPTokenManager(testMCPConfig("127.0.0.1:1").JWT)
	if err != nil {
		t.Fatal("构造 MCP 签发器失败")
	}
	client := newRestartAPI(t, address)
	client.token, err = manager.Sign(ownerID, "local", time.Minute)
	if err != nil {
		t.Fatal("签发 MCP 凭证失败")
	}
	v := client.request(t, "POST", "/runs/"+r.id+"/reconcile", "", map[string]any{}, 401)
	restartErrorCode(t, v, "UNAUTHENTICATED")
	return client.token
}

func TestWriteReliabilityDebugFlow(t *testing.T) {
	var children []*restartProcess
	st, db, dsn, ownerID, reviewerID := approvalProcessFixture(t, &children)
	ctx := t.Context()
	if st.SetMembership(ctx, reviewerID, "local", store.RoleMaintainer) != nil {
		t.Fatal("设置审批人失败")
	}
	// 使用真实进程、隔离库、回环模型和 MCP 观察器。各次启动都重新登录两个账号。
	model := researchDialogue(t)
	embed := httptest.NewServer(&documentAgentFake{})
	defer embed.Close()
	remote := startMCPTestProcess(t, buildMCPRestartServer(t), dsn, "", "EMBEDDING_BASE_URL="+embed.URL)
	addr, trace := observeResearchMCP(t, remote)
	bin := buildRestartServer(t)
	private := []string{dsn, restartKey, restartQuery, restartTitle, restartIdem, authenticationTestPassword, authenticationTestSecret, restartMCPSecret, "private-rollback"}
	start := func(key string, opts ...string) (*restartProcess, *restartAPI, *restartAPI) {
		t.Helper()
		if key != "" {
			opts = append(opts, "MCP_ADDR="+addr)
		}
		p := startRestartServer(t, &children, bin, dsn, model.url, key, restartModel, opts...)
		owner := approvalLogin(t, p.url, "approval-owner", "local")
		reviewer := approvalLogin(t, p.url, "approval-reviewer", "local")
		private = append(private, owner.token, reviewer.token)
		return p, owner, reviewer
	}
	check := writeFlowProbe(t, db, model, trace)
	check(0, 0, 0)
	p, owner, reviewer := start(restartKey)
	body := map[string]any{"mode": "create_issue", "question": restartQuery, "approver_user_id": reviewerID}
	// 首次批准的完整成功响应只送到转发器。申请人从独立请求确认结果，不能重发执行。
	success := createWriteFlowRun(t, owner, reviewer, model, body, restartIdem)
	private = append(private, checkWriteFlowCredential(t, p.url, ownerID, success))
	check(1, 0, 0)
	loseApprovalResponse(t, reviewer, success.approval+"/approve", success.decision())
	check(1, 1, 1)
	original := withoutRestartRequestID(owner.request(t, "GET", "/runs/"+success.id, "", nil, 200))
	if original["status"] != "succeeded" || original["issue_id"] != success.issue {
		t.Fatal("丢响应后原创建未成功")
	}

	// 第二张真实申请在写入工具记录时失败。序列应增加，但执行事务里的所有行都应回滚。
	pending := createWriteFlowRun(t, owner, reviewer, model, body, "private-incomplete")
	check(2, 1, 1)
	if _, err := db.Exec(ctx, `create function stop_tool() returns trigger language plpgsql as $$
		begin raise exception 'private-rollback';end;$$;
		create trigger fail_tool before insert on tool_calls for each row execute function stop_tool()`); err != nil {
		t.Fatal("安装执行故障失败")
	}
	expectWriteFlowRollback(t, reviewer, pending)
	check(2, 2, 1)
	interrupted := checkWriteFlowRun(t, db, owner, pending, "pending_verification", false)
	check(2, 2, 1)
	p.stop(t)

	// 无模型重启：两张单的决定、详情及再次核对均不能重试写入。
	p, owner, reviewer = start("", "DATABASE_TIMEOUT=800ms", "DOCUMENT_SEARCH_TIMEOUT=8s")
	before := writeFlowSnapshot(t, db, "")
	checkWriteFlowReplay(t, owner, reviewer, success, body, original, false)
	checkWriteFlowReplay(t, owner, reviewer, pending, body, interrupted, false)
	restartEqual(t, "丢响应核对", checkWriteFlowRun(t, db, owner, success, "succeeded", false), original)
	restartEqual(t, "回滚后核对", checkWriteFlowRun(t, db, owner, pending, "pending_verification", false), interrupted)
	restartErrorCode(t, reviewer.request(t, "POST", "/runs/"+success.id+"/reconcile", "", map[string]any{}, 404), "RUN_NOT_FOUND")
	// 数据库预算先耗尽，无论卡在核对还是认证，都只能返回局部故障。
	checkWriteFlowTimeout(t, db, owner, pending, 500, false)
	checkWriteFlowTimeout(t, db, owner, pending, 500, true)
	if before != writeFlowSnapshot(t, db, "") {
		t.Fatal("重启后只读路径修改了历史")
	}
	check(2, 2, 1)

	// 历史单经真实审批和执行回滚后，等待数据库时钟跨期，首次核对只允许修改原 Run 的五列。
	history, expires := historicalWriteFlowRun(t, db, ownerID, reviewerID)
	waiting := owner.request(t, "GET", "/runs/"+history.id, "", nil, 200)
	if waiting["status"] != "waiting_approval" || waiting["token_usage"] != nil {
		t.Fatal("历史挂单回读失败")
	}
	expectWriteFlowRollback(t, reviewer, history)
	check(2, 3, 1)
	if _, err := db.Exec(ctx, `drop trigger fail_tool on tool_calls`); err != nil {
		t.Fatal("移除执行故障失败")
	}
	waitWriteFlowExpiry(t, db, expires)
	closed := checkWriteFlowRun(t, db, owner, history, "failed", true)
	finished, err := time.Parse(time.RFC3339Nano, restartString(t, closed, "finished_at"))
	if err != nil || finished.Before(expires) {
		t.Fatal("历史单提前关闭")
	}
	check(2, 3, 1)
	p.stop(t)

	// 再次无模型启动，验证新终态和父请求超时；恢复模型后对三种原结果逐一同键重放。
	before = writeFlowSnapshot(t, db, "")
	p, owner, reviewer = start("", "DOCUMENT_SEARCH_TIMEOUT=800ms")
	checkWriteFlowReplay(t, owner, reviewer, history, body, closed, false)
	restartEqual(t, "关闭后再次核对", checkWriteFlowRun(t, db, owner, history, "failed", false), closed)
	// 整请求先到期时，同样两个阻塞点都应返回请求超时。
	checkWriteFlowTimeout(t, db, owner, pending, 504, false)
	checkWriteFlowTimeout(t, db, owner, pending, 504, true)
	p.stop(t)
	p, owner, reviewer = start(restartKey)
	for _, tc := range []struct {
		run    writeFlowRun
		result map[string]any
	}{{success, original}, {pending, interrupted}, {history, closed}} {
		private = append(private, tc.run.hash, tc.run.key, tc.run.issue)
		checkWriteFlowReplay(t, owner, reviewer, tc.run, body, tc.result, true)
		restartEqual(t, "恢复模型后的核对", checkWriteFlowRun(t, db, owner, tc.run, restartString(t, tc.result, "status"), false), tc.result)
		check(2, 3, 1)
	}
	if before != writeFlowSnapshot(t, db, "") {
		t.Fatal("重复核对或重放改变了历史")
	}

	// 最后只在隔离库中人为破坏一条成功证据，核对必须报错且不得尝试修补。
	if tag, err := db.Exec(ctx, `update tool_calls set output='{"issue_id":null}' where run_id=$1`, success.id); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("构造异常证据失败")
	}
	before = writeFlowSnapshot(t, db, "")
	failure := owner.request(t, "POST", "/runs/"+success.id+"/reconcile", "", map[string]any{}, 500)
	restartEqual(t, "异常证据", failure["error"], map[string]any{"code": "INTERNAL_ERROR", "message": "could not reconcile the run"})
	if before != writeFlowSnapshot(t, db, "") {
		t.Fatal("异常证据被自动修补")
	}
	check(2, 3, 1)
	p.stop(t)
	for _, child := range children {
		data, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(data, private) != nil {
			t.Fatal("进程日志超限或泄露敏感数据")
		}
	}
	t.Log("四次 API 启动；草拟模型 2 次，MCP 请求 0 次，Issue INSERT 尝试 3 次，最终提交 1 行")
}
