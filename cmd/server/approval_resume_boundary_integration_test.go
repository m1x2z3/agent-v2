package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 只比对固定指令的指纹，失败时不输出实际 Prompt。
func checkDraftMessages(messages []llm.Message) bool {
	const digest = "593e6a52d94925e8ca370fc2d58fcd556f153a387123356e64e4c9fe4baff88b"
	return len(messages) == 2 && messages[0].Role == llm.RoleSystem &&
		fmt.Sprintf("%x", sha256.Sum256([]byte(messages[0].Content))) == digest &&
		messages[1].Role == llm.RoleUser && messages[1].Content == restartQuery
}

func TestApprovalResumeCreatedIssueBoundary(t *testing.T) {
	var children []*restartProcess
	st, db, dsn, applicant, approver := approvalProcessFixture(t, &children)
	ctx := t.Context()
	if st.SetMembership(ctx, applicant, "local", store.RoleDeveloper) != nil ||
		st.SetMembership(ctx, approver, "local", store.RoleMaintainer) != nil ||
		st.CreateTenant(ctx, store.CreateTenantParams{TenantID: "other", Name: "Other", CreatedBy: applicant}) != nil ||
		st.SetMembership(ctx, applicant, "other", store.RoleDeveloper) != nil {
		t.Fatal("设置跨团队申请人和指定审批人失败")
	}
	// 首次申请接入真实 MCP 观察器。恢复期间停止 MCP，只允许按持久化原单执行。
	model := researchDialogue(t)
	model.setInputCheck(checkDraftMessages)
	bin, mcpBin := buildRestartServer(t), buildMCPRestartServer(t)
	remote := startMCPTestProcess(t, mcpBin, dsn, "")
	addr, trace := observeResearchMCP(t, remote)
	check := writeFlowProbe(t, db, model, trace)
	private := []string{dsn, restartKey, restartQuery, restartTitle, restartIdem, authenticationTestPassword, "private-append"}
	start := func(key string, opts ...string) (*restartProcess, *restartAPI, *restartAPI) {
		t.Helper()
		p := startRestartServer(t, &children, bin, dsn, model.url, key, restartModel, opts...)
		owner := approvalLogin(t, p.url, "approval-owner", "local")
		reviewer := approvalLogin(t, p.url, "approval-reviewer", "local")
		private = append(private, owner.token, reviewer.token)
		return p, owner, reviewer
	}
	check(0, 0, 0)
	p, owner, reviewer := start(restartKey, "MCP_ADDR="+addr)
	body := map[string]any{"mode": "create_issue", "question": restartQuery, "approver_user_id": approver}
	r := createWriteFlowRun(t, owner, reviewer, model, body, restartIdem)
	waiting := owner.request(t, "GET", "/runs/"+r.id, "", nil, 200)
	detail := reviewer.request(t, "GET", r.approval, "", nil, 200)["approval"].(map[string]any)
	checkWaitingIssue(t, db, owner, r, waiting, detail, applicant, approver)
	restartEqual(t, "等待中重放", withoutRestartRequestID(owner.request(t, "POST", r.path, r.key, body, 200)), withoutRestartRequestID(waiting))
	// 手工单使用同一申请键和正文，决定不能恢复 Workflow。
	manual := owner.request(t, "POST", "/approvals", r.key, map[string]any{"approver_user_id": approver,
		"arguments": map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug"}}, 201)
	path := "/approvals/" + restartString(t, manual["approval"].(map[string]any), "approval_id")
	m := reviewer.request(t, "GET", path, "", nil, 200)["approval"].(map[string]any)
	restartEqual(t, "手工同意", reviewer.request(t, "POST", path+"/approve", "", map[string]any{"binding_hash": m["binding_hash"]}, 200)["changed"], true)
	restartEqual(t, "手工同意不恢复", withoutRestartRequestID(owner.request(t, "GET", "/runs/"+r.id, "", nil, 200)), withoutRestartRequestID(waiting))
	check(1, 0, 0)
	before := writeFlowSnapshot(t, db, "")
	p.stop(t)
	checkBoundaryEndLog(t, &p.logs, restartString(t, waiting, "original_request_id"), "run request", 202)
	remote.stop(t)

	// 重启后重新登录，检查原绑定、列表和同键/新键门禁，再在原会话追加一条消息。
	p, owner, reviewer = start("")
	reviewer.request(t, "GET", "/runs/"+r.id, "", nil, 404)
	restartEqual(t, "原审批", reviewer.request(t, "GET", r.approval, "", nil, 200)["approval"], detail)
	restartEqual(t, "等待重启", withoutRestartRequestID(owner.request(t, "GET", "/runs/"+r.id, "", nil, 200)), withoutRestartRequestID(waiting))
	for _, key := range []string{r.key, "private-new"} {
		restartErrorCode(t, owner.request(t, "POST", r.path, key, body, 503), "MODEL_NOT_CONFIGURED")
	}
	checkWaitingIssue(t, db, owner, r, waiting, detail, applicant, approver)
	if before != writeFlowSnapshot(t, db, "") {
		t.Fatal("等待中重启或只读查询改变了六表")
	}
	msg := owner.request(t, "POST", strings.TrimSuffix(r.path, "/runs")+"/messages", "", map[string]any{"content": "private-append"}, 201)
	check(1, 0, 0)
	approved := reviewer.request(t, "POST", r.approval+"/approve", "", r.decision(), 200)
	if approved["changed"] != true || len(approved) != 3 || strings.Contains(toJSON(t, approved), r.issue) {
		t.Fatal("首次决定未生效或泄露结果")
	}
	check(1, 1, 1)
	// 从独立连接读取实际行；核对、重放和再次启动均不能刷新原结果。
	before = writeFlowSnapshot(t, db, "")
	result := checkWriteFlowRun(t, db, owner, r, "succeeded", false)
	created := checkApprovedRow(t, db, r, waiting, detail, msg, result)
	checkSnapshotMutations(t, db)
	checkWriteFlowReplay(t, owner, reviewer, r, body, result, false)
	p.stop(t)
	checkBoundaryEndLog(t, &p.logs, restartString(t, approved, "request_id"), "approval decision", 200)
	p, owner, reviewer = start(restartKey)
	checkWriteFlowReplay(t, owner, reviewer, r, body, result, true)
	restartEqual(t, "重启后核对", checkWriteFlowRun(t, db, owner, r, "succeeded", false), result)
	check(1, 1, 1)
	if before != writeFlowSnapshot(t, db, "") {
		t.Fatal("批准后的只读动作改变了原始六表")
	}
	p.stop(t)
	private = append(private, r.hash, r.issue, restartString(t, m, "binding_hash"))
	checkCreatedIssueReads(t, st, db, dsn, bin, mcpBin, applicant, created, &children)
	for _, child := range children {
		logs, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(logs, private) != nil {
			t.Fatal("审批或读取日志超限或泄露敏感标记")
		}
	}
}

func checkBoundaryEndLog(t *testing.T, log *restartLog, id, message string, status int) {
	t.Helper()
	data, overflow := log.snapshot()
	count := 0
	// 只统计当前请求的结束日志，同一请求重复记录也要报错。
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var e struct {
			ID      string `json:"request_id"`
			Message string `json:"msg"`
			Status  int    `json:"status"`
		}
		if json.Unmarshal(line, &e) != nil {
			t.Fatal("日志不是合法 JSON")
		}
		if e.ID == id {
			if e.Message != message || e.Status != status {
				t.Fatal("结束日志与请求不一致")
			}
			count++
		}
	}
	// 日志被截断时不能用已采集的部分证明只写了一次。
	if overflow || count != 1 {
		t.Fatal("结束日志超限、缺失或重复")
	}
}

func checkSnapshotMutations(t *testing.T, db *pgx.Conn) {
	t.Helper()
	before := writeFlowSnapshot(t, db, "")
	for _, query := range []string{
		`update issues set issue_id='NEW-00000000000000000000000000000001'`,
		`update issues set description='replacement'`,
		`delete from tool_calls`,
	} {
		// 在观察连接自身的事务内制造差异，不能把异常数据提交给业务进程。
		tx, err := db.Begin(t.Context())
		if err != nil {
			t.Fatal("创建快照反例事务失败")
		}
		tag, err := tx.Exec(t.Context(), query)
		changed := err == nil && tag.RowsAffected() == 1 && before != writeFlowSnapshot(t, db, "")
		if tx.Rollback(t.Context()) != nil || !changed || before != writeFlowSnapshot(t, db, "") {
			t.Fatal("六表快照未检出变化或反例未回滚")
		}
	}
}

func checkWaitingIssue(t *testing.T, db *pgx.Conn, owner *restartAPI, r writeFlowRun, waiting, detail map[string]any, applicant, approver string) {
	t.Helper()
	// 原申请、审批和用户消息必须一一对应，手工单不参与统计。
	var valid bool
	if db.QueryRow(t.Context(), `select (select count(*)=1 from agent_runs) and (select count(*)=1 from messages)
		and (select count(*)=1 from approvals where run_id=$1) and exists(
		select 1 from agent_runs r join messages m on m.id=r.user_message_id
		where r.id=$1 and r.request_id=$2 and m.id=$3 and m.content=$4 and m.sequence=1 and m.role='user')`,
		r.id, waiting["original_request_id"], waiting["user_message_id"], restartQuery).Scan(&valid) != nil || !valid {
		t.Fatal("等待中申请、原请求和消息关联错误")
	}
	list := restartObjects(t, owner.request(t, "GET", r.path, "", nil, 200), "runs")
	if len(list) != 1 || list[0]["run_id"] != r.id || list[0]["status"] != "waiting_approval" || list[0]["finished_at"] != nil ||
		waiting["status"] != "waiting_approval" || waiting["assistant_message_id"] != nil || waiting["finished_at"] != nil ||
		len(restartObjects(t, waiting, "tool_calls")) != 0 {
		t.Fatal("等待中列表或详情错误")
	}
	// 动态编号只用于关联，业务字段来自草拟前固定的合成输入。
	restartEqual(t, "等待摘要", waiting["approval"], map[string]any{"approval_id": detail["approval_id"], "status": "pending", "expires_at": detail["expires_at"]})
	if detail["tenant_id"] != "local" || detail["source"] != "workflow" || detail["execution_version"] != json.Number("1") ||
		detail["status"] != "pending" || detail["binding_hash"] != r.hash || detail["requester_user_id"] != applicant ||
		detail["approver_user_id"] != approver || detail["risk_notice"] != "同意会触发创建本地 Issue。" {
		t.Fatal("审批身份、版本或风险错误")
	}
	proposal := detail["proposal"].(map[string]any)
	restartEqual(t, "提案字段", proposal, map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug", "tool_name": "create_issue",
		"tool_version": json.Number("1"), "target_kind": "local_issue", "require_absent": true, "initial_status": "open", "assignee": nil,
		"issue_id": r.issue, "operation_id": restartString(t, proposal, "operation_id"), "risk": "high"})
}

func checkApprovedRow(t *testing.T, db *pgx.Conn, r writeFlowRun, waiting, detail, msg, result map[string]any) store.Issue {
	t.Helper()
	var item store.Issue
	var valid bool
	// 独立校验原操作、身份和消息序号，只有数据库实际存储的内容用于后续白名单。
	err := db.QueryRow(t.Context(), `select i.tenant_id,i.issue_id,i.title,i.description,i.kind,i.status,
		i.source='created' and i.assignee is null and i.created_by=a.requester_user_id and a.decided_by=a.approver_user_id
		and i.create_operation_id=a.operation_id and a.operation_id=$2 and a.binding_hash=$3 and a.status='approved'
		and i.create_tool_version=1 and a.approval_id=$4
		and (select array_agg(id order by sequence)=array[$5,$6,$7]::text[] and max(sequence)=3 from messages)
		from issues i join approvals a using(tenant_id,issue_id) where a.run_id=$1`, r.id, detail["proposal"].(map[string]any)["operation_id"],
		r.hash, detail["approval_id"], waiting["user_message_id"], msg["id"], result["assistant_message_id"]).
		Scan(&item.TenantID, &item.IssueID, &item.Title, &item.Description, &item.Kind, &item.Status, &valid)
	if err != nil || !valid || item.TenantID != "local" || item.IssueID != r.issue || item.Title != restartTitle ||
		item.Description != restartQuery || item.Kind != store.IssueKindBug || item.Status != store.IssueStatusOpen {
		t.Fatal("落库行或消息顺序不符合原审批")
	}
	// 恢复只增加固定回执及一条最小工具记录，保留草拟用量。
	for _, k := range []string{"original_request_id", "user_message_id", "conversation_id", "created_at", "token_usage"} {
		restartEqual(t, k, result[k], waiting[k])
	}
	restartEqual(t, "用量", result["token_usage"], documentAgentJSON(t, map[string]int{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11}))
	restartEqual(t, "最小工具记录", restartObjects(t, result, "tool_calls"), []map[string]any{{"tool_name": "create_issue",
		"arguments": map[string]any{"approval_id": detail["approval_id"]}, "output": map[string]any{"issue_id": r.issue}}})
	return item
}

func checkCreatedIssueReads(t *testing.T, st *store.Store, db *pgx.Conn, dsn, bin, mcpBin, applicant string, created store.Issue, children *[]*restartProcess) {
	t.Helper()
	// 真实新行与种子都精确加入白名单，确保拒绝由来源控制，而不是漏配批准。
	seed := issue.DemoIssues("local")[0]
	if _, err := st.SeedIssues(t.Context(), "local", []store.Issue{seed}); err != nil {
		t.Fatal("导入对照种子失败")
	}
	checkWrites := workflowWriteProbe(t, db)
	original := originalWriteRows(t, db)
	remote := startMCPTestProcess(t, mcpBin, dsn, issueApprovalEntries(t, []store.Issue{created, seed}))
	addr, trace := observeResearchMCP(t, remote)
	model := &issueProcessModel{}
	up := httptest.NewServer(model)
	defer up.Close()
	p := startRestartServer(t, children, bin, dsn, up.URL, restartKey, restartModel, "MCP_ADDR="+addr)
	manager, err := auth.NewMCPTokenManager(testMCPConfig(remote.addr).JWT)
	if err != nil {
		t.Fatal("创建签发器失败")
	}
	seedOutput := boundarySeed(t, seed)
	missing := documentAgentJSON(t, map[string]any{"schema_version": 1, "data_source": "seed", "found": false, "issue": nil})
	denied := map[string]any{"error": map[string]any{"code": "MODEL_ACCESS_NOT_APPROVED", "message": "issue model access not approved"}}
	// SDK 直连与 Agent 代理分别计数，另一团队拥有读取权限但没有此编号。
	private := []string{created.Title, created.Description, created.IssueID, seed.Description, dsn}
	for _, tc := range []struct {
		team, id string
		want     map[string]any
		deny     bool
	}{
		{"local", seed.IssueID, seedOutput, false}, {"local", created.IssueID, denied, true}, {"other", created.IssueID, missing, false},
	} {
		t.Logf("读对照：同团队=%t，种子=%t", tc.team == "local", tc.id == seed.IssueID)
		token, err := manager.Sign(applicant, tc.team, time.Minute)
		if err != nil {
			t.Fatal("签发读取凭证失败")
		}
		session, tr := directMCPSession(t, remote.addr, token)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		got, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.NameGetIssue, Arguments: map[string]string{"issue_id": tc.id}})
		cancel()
		if err != nil || tr.calls.Load() != 1 || !matchesDirectResult(got, tc.want, tc.deny) {
			t.Fatal("SDK 读取来源或隔离结果错误")
		}
		client := approvalLogin(t, p.url, "approval-owner", tc.team)
		private = append(private, client.token, token)
		checkBoundaryReadRun(t, client, model, trace, tc.id, tc.want, tc.deny)
		checkWrites("created_issue_read")
		if original != originalWriteRows(t, db) {
			t.Fatal("读取改变了原写入的会话或执行记录")
		}
	}
	// 三个新会话只允许两条成功回答，拒绝不能留下工具结果，原写会话逐行比对。
	var valid bool
	if db.QueryRow(t.Context(), `select (select count(*)=4 from agent_runs) and (select count(*)=8 from messages)
		and (select count(*)=3 from tool_calls) and (select count(*)=4 from conversations)`).Scan(&valid) != nil || !valid {
		t.Fatal("读请求行数异常")
	}
	p.stop(t)
	remote.stop(t)
	for _, log := range []*restartLog{&p.logs, &remote.logs} {
		data, overflow := log.snapshot()
		if overflow || restartLogSafety(data, private) != nil {
			t.Fatal("读路径日志泄露或溢出")
		}
	}
}

// 双表探针已覆盖审批和目标；这里只比较原会话和对应 Run，排除新建读会话的正常写入。
func originalWriteRows(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	var rows string
	if db.QueryRow(t.Context(), `select jsonb_build_array(c,r,
		(select jsonb_agg(m order by sequence) from messages m where m.tenant_id=c.tenant_id and m.conversation_id=c.id),
		(select jsonb_agg(tc order by sequence) from tool_calls tc where tc.tenant_id=r.tenant_id and tc.run_id=r.id))::text
		from agent_runs r join conversations c on c.tenant_id=r.tenant_id and c.id=r.conversation_id
		where r.mode='create_issue' and r.tenant_id='local'`).Scan(&rows) != nil {
		t.Fatal("原申请快照不可读")
	}
	return rows
}

func boundarySeed(t *testing.T, item store.Issue) map[string]any {
	t.Helper()
	hash, err := store.IssueContentHash(item)
	if err != nil {
		t.Fatal("种子哈希计算失败")
	}
	return documentAgentJSON(t, map[string]any{"schema_version": 1, "data_source": "seed", "found": true, "issue": map[string]any{
		"issue_id": item.IssueID, "title": item.Title, "description": item.Description, "kind": item.Kind, "status": item.Status,
		"assignee": item.Assignee, "content_hash": hash}})
}

func checkBoundaryReadRun(t *testing.T, client *restartAPI, model *issueProcessModel, trace func() researchTrace, id string, want map[string]any, deny bool) {
	t.Helper()
	conv := client.request(t, "POST", "/conversations", "", map[string]any{"title": "lookup"}, 201)
	path := "/conversations/" + restartString(t, conv, "id") + "/runs"
	before := trace()
	n, _ := model.snapshot()
	model.selectIssue(id)
	status, calls := 201, 4
	if deny {
		status, calls = 403, 2
	}
	// 查询只带编号，拒绝后不能把任何正文继续送入回答模型。
	v := client.request(t, "POST", path, "lookup-"+id, map[string]any{"mode": "auto", "question": id}, status)
	trace().requireTools(t, before, tool.NameGetIssue)
	now, requests := model.snapshot()
	if now-n != calls || strings.Contains(requests, restartTitle) || strings.Contains(requests, restartQuery) {
		t.Fatal("未批准内容进入模型或调用次数错误")
	}
	detail := client.request(t, "GET", "/runs/"+restartString(t, v, "run_id"), "", nil, 200)
	tools := restartObjects(t, detail, "tool_calls")
	if deny {
		restartEqual(t, "外发拒绝", v["error"], map[string]any{"code": "MODEL_ACCESS_NOT_APPROVED", "message": "model access is not approved"})
		if len(v) != 3 {
			t.Fatal("外发拒绝出现多余字段")
		}
		if detail["status"] != "failed" || detail["error_code"] != "MODEL_ACCESS_NOT_APPROVED" || detail["answer"] != nil ||
			detail["assistant_message_id"] != nil || len(tools) != 0 || strings.Contains(toJSON(t, v), restartTitle) ||
			strings.Contains(toJSON(t, v), restartQuery) {
			t.Fatal("读拒绝泄露正文或留下部分成功结果")
		}
		return
	}
	// 成功和查无都要求真实工具快照，不能把拒绝当成查无。
	restartEqual(t, "读取快照", tools, []map[string]any{{"tool_name": tool.NameGetIssue, "arguments": map[string]any{"issue_id": id}, "output": want}})
}
