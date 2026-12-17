package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

// 同键调用可能看到正在草拟或已经挂单。并发时不共享 restartAPI 的请求 ID 映射。
func concurrentWorkflowRequest(t *testing.T, owner *restartAPI, path string, body map[string]any) map[string]any {
	t.Helper()
	type response struct {
		status int
		data   map[string]any
	}
	results := make(chan response, 8)
	start := make(chan struct{})
	raw := toJSON(t, body)
	for range cap(results) {
		req, err := http.NewRequestWithContext(t.Context(), "POST", owner.url+path, strings.NewReader(raw))
		if err != nil {
			t.Fatal("无法构造并发请求")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+owner.token)
		req.Header.Set("Idempotency-Key", restartIdem)
		go func() {
			<-start
			var r response
			defer func() { results <- r }()
			res, err := owner.client.Do(req)
			if err != nil {
				return
			}
			defer res.Body.Close()
			if res.Header.Get("Cache-Control") != "no-store" || json.NewDecoder(res.Body).Decode(&r.data) != nil || r.data["request_id"] != res.Header.Get("X-Request-ID") {
				return
			}
			r.status = res.StatusCode
		}()
	}
	close(start)
	var created map[string]any
	ids := map[string]bool{}
	for range cap(results) {
		r := <-results
		switch r.status {
		case 202:
			if created != nil || r.data["created"] != true {
				t.Error("同键产生多个申请")
			}
			created = r.data
		case 200:
			if r.data["created"] != false || r.data["status"] != "waiting_approval" {
				t.Error("并发重放状态错误")
			}
		case 409:
			e, ok := r.data["error"].(map[string]any)
			if !ok || e["code"] != "RUN_IN_PROGRESS" {
				t.Error("并发请求返回了错误的冲突")
			}
		default:
			t.Errorf("并发申请异常：%d", r.status)
		}
		id, _ := r.data["run_id"].(string)
		ids[id] = true
	}
	if len(ids) != 1 || ids[""] || created == nil {
		t.Fatal("并发结果未指向唯一原 Run")
	}
	return created
}

// 仅在独立 schema 中构造一张历史单；保留 24 小时绑定以及申请、草拟和审批的时间顺序。
func ageWorkflowApproval(t *testing.T, db *pgx.Conn, a store.Approval) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal("历史夹具事务失败")
	}
	defer tx.Rollback(ctx)
	a.CreatedAt = a.CreatedAt.Add(-25 * time.Hour)
	a.ExpiresAt = a.CreatedAt.Add(24 * time.Hour)
	hash, err := store.ApprovalBindingHash(a.BindingInput())
	if err != nil {
		t.Fatal("历史绑定计算失败")
	}
	if _, err = tx.Exec(ctx, `alter table agent_runs disable trigger agent_runs_workflow_guard_trigger;
		alter table approvals disable trigger approvals_guard_trigger`); err != nil {
		t.Fatal("无法初始化历史夹具")
	}
	if tag, err := tx.Exec(ctx, `update agent_runs set created_at=created_at-interval '25 hours',draft_deadline_at=draft_deadline_at-interval '25 hours' where id=$1`, *a.RunID); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("调整申请时间失败")
	}
	if tag, err := tx.Exec(ctx, `update approvals set created_at=$1,expires_at=$2,binding_hash=$3 where approval_id=$4`, a.CreatedAt, a.ExpiresAt, hash, a.ApprovalID); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("调整审批时间失败")
	}
	if _, err := tx.Exec(ctx, `set constraints all immediate; alter table approvals enable trigger approvals_guard_trigger;
		alter table agent_runs enable trigger agent_runs_workflow_guard_trigger`); err != nil || tx.Commit(ctx) != nil {
		t.Fatal("提交历史夹具失败")
	}
}

func TestApprovalResumeDebugFlow(t *testing.T) {
	var children []*restartProcess
	st, db, dsn, ownerID, reviewerID := approvalProcessFixture(t, &children)
	ctx := t.Context()
	if st.SetMembership(ctx, reviewerID, "local", store.RoleMaintainer) != nil ||
		st.CreateTenant(ctx, store.CreateTenantParams{TenantID: "other", CreatedBy: ownerID, Name: "Other"}) != nil ||
		st.SetMembership(ctx, reviewerID, "other", store.RoleAdmin) != nil {
		t.Fatal("配置审批人失败")
	}
	model := researchDialogue(t)
	bin := buildRestartServer(t)
	private := []string{dsn, restartKey, restartQuery, restartTitle, restartIdem, authenticationTestPassword}
	start := func(key string) (*restartProcess, *restartAPI, *restartAPI) {
		t.Helper()
		p := startRestartServer(t, &children, bin, dsn, model.url, key, restartModel)
		owner := approvalLogin(t, p.url, "approval-owner", "local")
		reviewer := approvalLogin(t, p.url, "approval-reviewer", "local")
		private = append(private, owner.token, reviewer.token)
		return p, owner, reviewer
	}
	// 用零行插入校准语句级计数器，后续即使事务回滚也能观察尝试次数。
	if _, err := db.Exec(ctx, `create sequence resume_attempts;
		create function count_resume_insert() returns trigger language plpgsql as $$
		begin perform nextval('resume_attempts');return null;end;$$;
		create trigger resume_insert before insert on issues for each statement execute function count_resume_insert();
		insert into issues select * from issues where false`); err != nil {
		t.Fatal("安装语句探针失败")
	}
	check := func(calls, attempts, rows int) {
		t.Helper()
		var writes, issues, tools, answers int
		if db.QueryRow(ctx, `select (select last_value-1 from resume_attempts where is_called),
			(select count(*) from issues),(select count(*) from tool_calls),
			(select count(*) from messages where role='assistant')`).Scan(&writes, &issues, &tools, &answers) != nil ||
			writes != attempts || issues != rows || tools != rows || answers != rows || model.count() != calls {
			t.Fatalf("模型=%d INSERT=%d Issue=%d 工具=%d 助手=%d", model.count(), writes, issues, tools, answers)
		}
	}
	check(0, 0, 0)
	p, owner, reviewer := start(restartKey)
	conv := owner.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conv, "id") + "/runs"
	body := map[string]any{"mode": "create_issue", "question": restartQuery, "approver_user_id": reviewerID}
	args := map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug"}
	create := func(key string) (string, string) {
		t.Helper()
		model.expect(t, nil, true, toJSON(t, map[string]any{"action": "propose_issue", "arguments": args}))
		var v map[string]any
		if key == restartIdem {
			v = concurrentWorkflowRequest(t, owner, path, body)
		} else {
			v = owner.request(t, "POST", path, key, body, 202)
		}
		a, ok := v["approval"].(map[string]any)
		if !ok || len(a) != 3 || a["status"] != "pending" || v["status"] != "waiting_approval" || v["created"] != true ||
			v["answer"] != nil || v["finished_at"] != nil || len(restartObjects(t, v, "tool_calls")) != 0 || strings.Contains(toJSON(t, v), "private-") {
			t.Fatal("挂单响应不完整或泄露了正文")
		}
		return "/runs/" + restartString(t, v, "run_id"), "/approvals/" + restartString(t, a, "approval_id")
	}
	decision := func(url string) map[string]any {
		t.Helper()
		v := reviewer.request(t, "GET", url, "", nil, 200)
		a, ok := v["approval"].(map[string]any)
		if !ok || a["run_id"] != nil {
			t.Fatal("审批详情暴露 Run")
		}
		hash := restartString(t, a, "binding_hash")
		private = append(private, hash)
		return map[string]any{"binding_hash": hash}
	}
	run, approval := create(restartIdem)
	var unique bool
	if db.QueryRow(ctx, `select (select count(*)=1 from approvals) and (select count(*)=1 from agent_runs)
		and (select count(*)=1 from messages where role='user')`).Scan(&unique) != nil || !unique {
		t.Fatal("并发申请重复写入")
	}
	check(1, 0, 0)
	reviewer.request(t, "GET", run, "", nil, 404)
	restartEqual(t, "同键重放", owner.request(t, "POST", path, restartIdem, body, 200)["created"], false)
	manual := owner.request(t, "POST", "/approvals", restartIdem, map[string]any{"approver_user_id": reviewerID, "arguments": args}, 201)
	manualPath := "/approvals/" + restartString(t, manual["approval"].(map[string]any), "approval_id")
	reviewer.request(t, "POST", manualPath+"/approve", "", decision(manualPath), 200)
	restartEqual(t, "手工单不影响挂单", owner.request(t, "GET", run, "", nil, 200)["status"], "waiting_approval")
	check(1, 0, 0)
	rejected, rejectURL := create("reject")
	expired, expireURL := create("expire")
	interrupted, interruptURL := create("interrupt")
	a, err := st.GetApproval(ctx, "local", strings.TrimPrefix(expireURL, "/approvals/"), reviewerID)
	if err != nil {
		t.Fatal("读取临期单失败")
	}
	ageWorkflowApproval(t, db, a)
	check(4, 0, 0)
	p.stop(t)
	// 第二个进程没有模型密钥和 MCP 配置，只能依据原单完成恢复。
	p, owner, reviewer = start("")
	restartErrorCode(t, owner.request(t, "POST", path, restartIdem, body, 503), "MODEL_NOT_CONFIGURED")
	foreign := approvalLogin(t, p.url, "approval-reviewer", "other")
	private = append(private, foreign.token)
	foreign.request(t, "GET", approval, "", nil, 404)
	foreign.request(t, "POST", approval+"/approve", "", decision(approval), 404)
	reviewer.request(t, "POST", rejectURL+"/reject", "", decision(rejectURL), 200)
	restartEqual(t, "拒绝", owner.request(t, "GET", rejected, "", nil, 200)["error_code"], "APPROVAL_REJECTED")
	reviewer.request(t, "POST", expireURL+"/approve", "", decision(expireURL), 409)
	restartEqual(t, "过期", owner.request(t, "GET", expired, "", nil, 200)["error_code"], "APPROVAL_EXPIRED")
	check(4, 0, 0)
	detail := reviewer.request(t, "GET", approval, "", nil, 200)["approval"].(map[string]any)
	proposal := detail["proposal"].(map[string]any)
	if detail["source"] != "workflow" || detail["execution_version"] != json.Number("1") || detail["risk_notice"] != "同意会触发创建本地 Issue。" ||
		proposal["title"] != restartTitle || proposal["description"] != restartQuery || proposal["kind"] != "bug" || proposal["risk"] != "high" {
		t.Fatal("审批详情或风险提示错误")
	}
	issue := restartString(t, proposal, "issue_id")
	d := decision(approval)
	approved := reviewer.request(t, "POST", approval+"/approve", "", d, 200)
	if approved["changed"] != true || len(approved) != 3 || len(approved["approval"].(map[string]any)) != 5 || strings.Contains(toJSON(t, approved), issue) {
		t.Fatal("决定响应泄露申请结果或未生效")
	}
	result := owner.request(t, "GET", run, "", nil, 200)
	if result["status"] != "succeeded" || result["issue_id"] != issue || result["answer"] != "已创建 Issue："+issue || result["analysis_summary"] != "已按审批创建 Issue" {
		t.Fatal("申请人结果不匹配")
	}
	restartEqual(t, "计量", result["token_usage"], map[string]any{"prompt_tokens": json.Number("10"), "completion_tokens": json.Number("1"), "total_tokens": json.Number("11")})
	restartEqual(t, "工具", restartObjects(t, result, "tool_calls"), []map[string]any{{"tool_name": "create_issue", "arguments": map[string]any{"approval_id": detail["approval_id"]}, "output": map[string]any{"issue_id": issue}}})
	if _, err := st.GetIssue(ctx, "local", issue); !errors.Is(err, store.ErrIssueNotSeed) {
		t.Fatal("创建的 Issue 进入种子外发路径")
	}
	restartEqual(t, "同意重放", reviewer.request(t, "POST", approval+"/approve", "", d, 200)["changed"], false)
	reviewer.request(t, "POST", approval+"/reject", "", d, 409)
	check(4, 1, 1)
	// A 完成后让 B 的工具记录写入失败；工单插入尝试可见，但所有 B 数据必须回滚。
	if _, err := db.Exec(ctx, `create function stop_tool() returns trigger language plpgsql as $$
		begin raise exception 'private-rollback';end;$$;
		create trigger fail_tool before insert on tool_calls for each row execute function stop_tool()`); err != nil {
		t.Fatal("安装故障夹具失败")
	}
	interruptedDecision := decision(interruptURL)
	failure := reviewer.request(t, "POST", interruptURL+"/approve", "", interruptedDecision, 500)
	if failure["error"].(map[string]any)["code"] != "APPROVAL_EXECUTION_UNCONFIRMED" || failure["run_id"] != nil || strings.Contains(toJSON(t, failure), "private-") {
		t.Fatal("未确认响应错误")
	}
	if _, err := db.Exec(ctx, "drop trigger fail_tool on tool_calls"); err != nil {
		t.Fatal("移除故障夹具失败")
	}
	check(4, 2, 1)
	p.stop(t)
	p, owner, reviewer = start(restartKey)
	restartEqual(t, "重启核对", withoutRestartRequestID(owner.request(t, "GET", run, "", nil, 200)), withoutRestartRequestID(result))
	restartEqual(t, "恢复模型后重放", withoutRestartRequestID(owner.request(t, "POST", path, restartIdem, body, 200)), withoutRestartRequestID(result))
	restartEqual(t, "中断后同向决定", reviewer.request(t, "POST", interruptURL+"/approve", "", interruptedDecision, 200)["changed"], false)
	restartEqual(t, "中断不补写", owner.request(t, "GET", interrupted, "", nil, 200)["status"], "pending_verification")
	if st.SetMembership(ctx, ownerID, "local", store.RoleViewer) != nil {
		t.Fatal("申请人降级失败")
	}
	owner.request(t, "GET", run, "", nil, 200)
	owner.request(t, "POST", path, restartIdem, body, 403)
	owner.request(t, "GET", approval, "", nil, 403)
	check(4, 2, 1)
	p.stop(t)
	for _, child := range children {
		data, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(data, private) != nil || strings.Contains(string(data), "private-rollback") {
			t.Fatal("进程日志不安全")
		}
	}
	t.Log("三次启动，模型调用 4 次，Issue 插入尝试 2 次，提交 1 行；两个测试账号模拟审批")
}
