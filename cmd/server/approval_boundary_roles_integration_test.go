package main

import (
	"testing"

	"agent-v2/internal/llm"
	"agent-v2/internal/store"
)

func TestApprovalBoundaryRoles(t *testing.T) {
	var children []*restartProcess
	st, db, dsn, applicant, approver := approvalProcessFixture(t, &children)
	ctx := t.Context()
	if st.SetMembership(ctx, applicant, "local", store.RoleDeveloper) != nil || st.SetMembership(ctx, approver, "local", store.RoleAdmin) != nil {
		t.Fatal("设置申请人和指定 Admin 失败")
	}
	model := researchDialogue(t)
	p := startRestartServer(t, &children, buildRestartServer(t), dsn, model.url, restartKey, restartModel)
	owner := approvalLogin(t, p.url, "approval-owner", "local")
	reviewer := approvalLogin(t, p.url, "approval-reviewer", "local")
	body := map[string]any{"mode": "create_issue", "question": restartQuery, "approver_user_id": approver}
	conv := owner.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conv, "id") + "/runs"
	// 澄清是终态；随后伪造字段及挂单前撤权均不得创建审批或 Issue。
	checkDraftBoundary(t, owner, path, body, model)
	for _, tc := range []struct {
		id     string
		role   store.MembershipRole
		status int
		code   string
	}{
		{applicant, store.RoleDeveloper, 403, "PERMISSION_DENIED"}, {approver, store.RoleAdmin, 404, "APPROVER_NOT_AVAILABLE"},
	} {
		model.setInputCheck(func(messages []llm.Message) bool {
			return checkDraftMessages(messages) && st.SetMembership(ctx, tc.id, "local", store.RoleViewer) == nil
		})
		model.prepare(t, toJSON(t, map[string]any{"action": "propose_issue", "arguments": map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug"}}))
		v := owner.request(t, "POST", path, "revoked-"+tc.code, body, tc.status)
		if v["error"].(map[string]any)["code"] != tc.code || st.SetMembership(ctx, tc.id, "local", tc.role) != nil {
			t.Fatal("草拟期间撤权或恢复错误")
		}
	}
	model.setInputCheck(nil)
	var empty bool
	if db.QueryRow(ctx, `select not exists(select from approvals) and not exists(select from issues)`).Scan(&empty) != nil || !empty {
		t.Fatal("无效草拟产生了审批或目标")
	}
	// 两人始终复用同一对 Token，所有失败请求都不能修改六表。
	r := createWriteFlowRun(t, owner, reviewer, model, body, restartIdem)
	before := writeFlowSnapshot(t, db, "")
	calls := model.count()
	checkRevokedTokens(t, st, owner, reviewer, applicant, approver, r, body)
	if before != writeFlowSnapshot(t, db, "") || model.count() != calls {
		t.Fatal("撤权检查修改申请或再次调用模型")
	}
	approved := reviewer.request(t, "POST", r.approval+"/approve", "", r.decision(), 200)
	if approved["changed"] != true {
		t.Fatal("恢复后的指定 Admin 未首次决定")
	}
	checkWriteFlowRun(t, db, owner, r, "succeeded", false)
}

func checkDraftBoundary(t *testing.T, owner *restartAPI, path string, body map[string]any, model *researchModel) {
	t.Helper()
	model.prepare(t, `{"action":"need_input"}`)
	first := owner.request(t, "POST", path, "clarify", body, 201)
	if first["status"] != "need_input" || first["finished_at"] == nil || first["approval"] != nil || first["created"] != true {
		t.Fatal("澄清未正确收尾")
	}
	// 重放与 GET 对齐，不能再次发起模型请求。
	get := owner.request(t, "GET", "/runs/"+restartString(t, first, "run_id"), "", nil, 200)
	replay := owner.request(t, "POST", path, "clarify", body, 200)
	restartEqual(t, "澄清重放", withoutRestartRequestID(replay), withoutRestartRequestID(get))
	if replay["created"] != false || replay["status"] != "need_input" || model.count() != 1 {
		t.Fatal("澄清重放再次草拟")
	}
	// 每轮只添加一个禁止字段，其他提案字段合法，避免因缺字段而误判。
	for field, value := range map[string]any{"approved": true, "requester_user_id": "owner", "approver_user_id": body["approver_user_id"], "issue_id": "NEW-00000000000000000000000000000001", "tool_version": 1, "execution_version": 1} {
		args := map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug", field: value}
		model.prepare(t, toJSON(t, map[string]any{"action": "propose_issue", "arguments": args}))
		failure := owner.request(t, "POST", path, "forged-"+field, body, 502)
		if failure["error"].(map[string]any)["code"] != "AGENT_FAILED" {
			t.Fatal("非法提案未按草拟错误拒绝")
		}
	}
}

func checkRevokedTokens(t *testing.T, st *store.Store, owner, reviewer *restartAPI, applicant, approver string, r writeFlowRun, body map[string]any) {
	t.Helper()
	ctx := t.Context()
	for _, id := range []string{applicant, approver} {
		role, client := store.RoleDeveloper, owner
		if id == approver {
			role, client = store.RoleAdmin, reviewer
		}
		for _, change := range []string{"demote", "remove", "disable"} {
			// 独立连接在 A 之前提交成员变化，不刷新登录凭据。
			var err error
			status := 403
			switch change {
			case "demote":
				err = st.SetMembership(ctx, id, "local", store.RoleViewer)
			case "remove":
				err = st.RemoveMembership(ctx, id, "local")
			case "disable":
				err = st.SetUserDisabled(ctx, id, true)
				status = 401
			}
			if err != nil {
				t.Fatal("撤权失败")
			}
			client.request(t, "GET", r.approval, "", nil, status)
			// 本人降级后只能读原历史；审批人也不能在申请人失去资格时同意。
			if id == applicant {
				read := status
				if change == "demote" {
					read = 200
				}
				owner.request(t, "GET", "/runs/"+r.id, "", nil, read)
				owner.request(t, "POST", r.path, r.key, body, status)
				owner.request(t, "POST", "/runs/"+r.id+"/reconcile", "", map[string]any{}, status)
				status = 409
			}
			v := reviewer.request(t, "POST", r.approval+"/approve", "", r.decision(), status)
			if id == applicant && v["error"].(map[string]any)["code"] != "APPROVAL_PRECONDITION_FAILED" {
				t.Fatal("撤权后的审批前提分类错误")
			}
			if st.SetUserDisabled(ctx, id, false) != nil || st.SetMembership(ctx, id, "local", role) != nil {
				t.Fatal("恢复成员失败")
			}
		}
	}
}
