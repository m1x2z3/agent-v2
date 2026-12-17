package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"agent-v2/internal/store"
)

func TestManualFlowEvidence(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			flow := manualFlow{run: "run", approval: "original", issue: "target", applicant: "owner", reviewer: "reviewer"}
			// 构造同单查看、首次决定、原 Run 查询、同向重放、再次查询的完整正例。
			yes, no := true, false
			query := manualEvent{actor: flow.reviewer, method: "GET", path: "/approvals/original", httpStatus: 200, RequestID: "view"}
			query.Approval.ID, query.Approval.Status, query.Approval.Source = "original", "pending", "workflow"
			query.Approval.Proposal.Issue = flow.issue
			first := manualEvent{actor: flow.reviewer, method: "POST", path: query.path + "/" + decision, httpStatus: 200, RequestID: "first", Changed: &yes}
			first.Approval.ID, first.Approval.Status = flow.approval, "approved"
			read := manualEvent{actor: flow.applicant, method: "GET", path: "/runs/run", httpStatus: 200, RequestID: "read", Run: flow.run, RunStatus: "succeeded", Issue: flow.issue}
			if decision == "reject" {
				first.Approval.Status = "rejected"
				read.RunStatus, read.Issue, read.Error = "canceled", "", "APPROVAL_REJECTED"
			}
			read.Approval = first.Approval
			replay, again := first, read
			replay.RequestID, replay.Changed, again.RequestID = "repeat", &no, "again"
			// 每次只改变一个证据，错误响应不能推动状态，随后正确响应仍可完成。
			for step, e := range []manualEvent{query, first, read, replay, again} {
				for _, mutate := range []func(*manualEvent){
					func(v *manualEvent) { v.actor = "other" },
					func(v *manualEvent) {
						v.actor = flow.applicant
						if step == 2 || step == 4 {
							v.actor = flow.reviewer
						}
					},
					func(v *manualEvent) { v.Approval.ID = "manual" },
					func(v *manualEvent) { v.path = "/wrong" },
					func(v *manualEvent) { v.httpStatus = 403 },
					func(v *manualEvent) { v.Approval.Status = "other" },
					func(v *manualEvent) { v.RequestID = "" },
					func(v *manualEvent) {
						switch step {
						case 0:
							v.Approval.Proposal.Issue = "other"
						case 1, 3:
							v.Changed = nil
						case 2, 4:
							v.Issue = "other"
						}
					},
				} {
					bad := e
					mutate(&bad)
					flow.observe(bad)
				}
				// 第二次查 Run 不能跳过重放，另一单的首次决定及反向决定均不算重放。
				if step == 3 {
					flow.observe(again)
					bad := first
					bad.RequestID = "second-change"
					flow.observe(bad)
					bad = replay
					if decision == "approve" {
						bad.path, bad.Approval.Status = query.path+"/reject", "rejected"
					} else {
						bad.path, bad.Approval.Status = query.path+"/approve", "approved"
					}
					flow.observe(bad)
				}
				if step == 4 {
					flow.observe(read)
				}
				if step == 2 || step == 4 {
					bad := e
					bad.Run = "other"
					flow.observe(bad)
				}
				if flow.step != step {
					t.Fatalf("错误证据推进了步骤 %d", step)
				}
				flow.observe(e)
				if flow.step != step+1 {
					t.Fatalf("合法证据未推进步骤 %d", step)
				}
			}
		})
	}
}

// 使用自动化测试账号验证回环取证，不读取人工账号密码，不计作 Owner 复演。
func TestApprovalObserverRestart(t *testing.T) {
	var children []*restartProcess
	st, db, dsn, ownerID, reviewerID := approvalProcessFixture(t, &children)
	if st.SetMembership(t.Context(), ownerID, "local", store.RoleDeveloper) != nil ||
		st.SetMembership(t.Context(), reviewerID, "local", store.RoleMaintainer) != nil {
		t.Fatal("初始化测试成员失败")
	}
	model := researchDialogue(t)
	bin := buildRestartServer(t)
	// 用真实登录和草拟取得原目标；验证代理未将登录及会话创建误算作申请。
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	p, proxy, events := startObservedAPI(t, &children, bin, dsn, model.url, restartKey)
	owner := approvalLogin(t, proxy.URL, "approval-owner", "local")
	reviewer := approvalLogin(t, proxy.URL, "approval-reviewer", "local")
	body := map[string]any{"mode": "create_issue", "question": restartQuery, "approver_user_id": reviewerID}
	r := createWriteFlowRun(t, owner, reviewer, model, body, restartIdem)
	first := nextManualEvent(t, ctx, p, events)
	for first.httpStatus != http.StatusAccepted {
		first = nextManualEvent(t, ctx, p, events)
	}
	proxy.Close()
	p.stop(t)
	flow := originalManualFlow(t, ctx, db, first, ownerID, reviewerID)
	if flow.run != r.id || "/approvals/"+flow.approval != r.approval || flow.issue != r.issue {
		t.Fatal("观测到的申请不符")
	}
	// 重启后必须重新登录；申请人查单虽然返回 200，但不能充当审批人核对。
	p, proxy, events = startObservedAPI(t, &children, bin, dsn, model.url, "")
	authenticationRequest(t, proxy.URL, "GET", r.approval, reviewer.token, nil, 401)
	owner = approvalLogin(t, proxy.URL, "approval-owner", "local")
	reviewer = approvalLogin(t, proxy.URL, "approval-reviewer", "local")
	owner.request(t, "GET", r.approval, "", nil, 200)
	flow.observe(nextManualEvent(t, ctx, p, events))
	if flow.step != 0 {
		t.Fatal("错人查单被接受")
	}
	reviewer.request(t, "GET", r.approval, "", nil, 200)
	flow.observe(nextManualEvent(t, ctx, p, events))
	// 两次决定分别验证首次生效及同向重放，每次读取都要匹配原编号。
	for range 2 {
		reviewer.request(t, "POST", r.approval+"/approve", "", r.decision(), 200)
		flow.observe(nextManualEvent(t, ctx, p, events))
		owner.request(t, "GET", "/runs/"+r.id, "", nil, 200)
		flow.observe(nextManualEvent(t, ctx, p, events))
	}
	proxy.Close()
	p.stop(t)
	if !flow.verifyResult(t, ctx, db) || model.count() != 1 {
		t.Fatal("重启后审批与原申请未正确关联")
	}
}
