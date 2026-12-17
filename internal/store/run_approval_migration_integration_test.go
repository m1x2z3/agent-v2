package store

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"
)

func testRunApprovalUpgrade(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := t.Context()
	files, err := migrationFS()
	if err != nil {
		t.Fatal("迁移目录不可读")
	}
	all, err := loadMigrations(files)
	if err != nil {
		t.Fatal("迁移清单不可读")
	}
	history := map[string]string{}
	for _, m := range all {
		raw, err := fs.ReadFile(files, m.name)
		if err != nil {
			t.Fatal("读取历史迁移原文失败")
		}
		history[m.name] = string(raw)
		switch m.version {
		case 4:
			if migrate(ctx, st.pool, st.timeout, mapFSOf(history)) != nil {
				t.Fatal("准备未认领历史库失败")
			}
			mustExec(t, st, `insert into conversations(tenant_id,id) values('local','history');
				insert into messages(tenant_id,conversation_id,id,sequence,role,content) values('local','history','old',1,'user','fixture');
				insert into agent_runs(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,status,model)
				values('local','legacy','history','old','req','key','running','fixture')`)
		case 11:
			if migrate(ctx, st.pool, st.timeout, mapFSOf(history)) != nil || countMigrations(t, st) != 11 {
				t.Fatal("准备 0011 历史库失败")
			}
		case 12:
			history[m.name] += "\nselect 1/0;"
		}
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('issue-user','owner','fixture'),('reviewer','reviewer','fixture');
		insert into tenants(id,name,created_by) values ('issue-team','Team','issue-user'),('local','Local','issue-user');
		insert into memberships(user_id,tenant_id,role) values ('issue-user','issue-team','developer'),('reviewer','issue-team','maintainer');
		insert into conversations(tenant_id,id,created_by) values('issue-team','conv','issue-user');
		insert into messages(tenant_id,conversation_id,id,sequence,role,content) values
			('issue-team','conv','q',1,'user','fixture'),('issue-team','conv','a',2,'assistant','fixture');
		insert into agent_runs(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,status,model,created_by)
			values('issue-team','plain','conv','q','req1','key1','running','fixture','issue-user');
		insert into agent_runs(tenant_id,id,conversation_id,user_message_id,request_id,idempotency_key,status,model,created_by,mode,assistant_message_id,finished_at,document_answer)
			values('issue-team','docs','conv','q','req2','key2','succeeded','fixture','issue-user','documents','a',clock_timestamp(),'{"status":"refused","reason":"no_results","citations":[]}')`)
	seed := issueFixture()
	if got, err := st.SeedIssues(ctx, seed.TenantID, []Issue{seed}); err != nil || got.Inserted != 1 {
		t.Fatal("写入历史种子失败")
	}
	if got, err := createIssueInTx(t, st, createIssueFixtureRequest("op_"+strings.Repeat("f", 32), "NEW-"+strings.Repeat("e", 32))); err != nil || !got.Inserted {
		t.Fatal("写入历史创建工单失败")
	}
	// 长字段用随机内容，避免只测试可高度压缩的重复文本。
	raw := make([]byte, 3072)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal("长字段生成失败")
	}
	var old []Approval
	for i, status := range []ApprovalStatus{ApprovalStatusPending, ApprovalStatusApproved, ApprovalStatusRejected, ApprovalStatusExpired} {
		a := approvalVector()
		a.ApprovalID = fmt.Sprintf("apr_%032x", i)
		a.OperationID = fmt.Sprintf("op_%032x", i)
		a.RequestKey = fmt.Sprintf("key-%d", i)
		a.Description = base64.RawURLEncoding.EncodeToString(raw)
		if status != ApprovalStatusExpired {
			if err := st.pool.QueryRow(ctx, "select clock_timestamp()").Scan(&a.CreatedAt); err != nil {
				t.Fatal("数据库时钟不可读")
			}
			a.ExpiresAt = a.CreatedAt.Add(24 * time.Hour)
		}
		a.BindingHash, err = ApprovalBindingHash(a.BindingInput())
		if err != nil {
			t.Fatal("旧绑定生成失败")
		}
		insertApprovalFixture(t, st, a)
		if status == ApprovalStatusApproved || status == ApprovalStatusRejected {
			workflowSQL(t, st, `update approvals set status=$1,decided_by=approver_user_id,decided_at=clock_timestamp() where approval_id=$2`, status, a.ApprovalID)
		}
		a.Status = status
		old = append(old, a)
	}
	snapshot := func() string {
		var data string
		if st.pool.QueryRow(ctx, `select jsonb_build_array(
			(select jsonb_agg(to_jsonb(r)-'approver_user_id'-'execution_version'-'draft_deadline_at' order by id) from agent_runs r),
			(select jsonb_agg(to_jsonb(a)-'run_id' order by approval_id) from approvals a),
			(select jsonb_agg(i order by issue_id) from issues i),
			(select jsonb_agg(m order by version) from schema_migrations m where version<=11))::text`).Scan(&data) != nil {
			t.Fatal("读取升级快照失败")
		}
		return data
	}
	before := snapshot()
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err == nil || err.Error() != "store: migration 0012_run_approvals.sql failed" || countMigrations(t, st) != 11 || snapshot() != before {
		t.Fatal("0012 失败未回滚")
	}
	done := make(chan error, 2)
	for range cap(done) {
		go func() { done <- st.Migrate(ctx) }()
	}
	for range cap(done) {
		if <-done != nil {
			t.Error("并发升级失败")
		}
	}
	if st.Migrate(ctx) != nil || countMigrations(t, st) != expectedMigrationCount || snapshot() != before {
		t.Fatal("升级改变了旧数据或历史校验和")
	}
	if docs, err := st.GetRunResult(ctx, "issue-team", "issue-user", "docs"); err != nil || docs.Run.DocumentAnswer == nil || docs.Run.DocumentAnswer.Reason != "no_results" {
		t.Fatal("升级后无法读取文档快照")
	}
	for _, a := range old {
		got, err := st.GetApproval(ctx, a.TenantID, a.ApprovalID, a.ApproverUserID)
		if err != nil || got.Status != a.Status || got.BindingHash != a.BindingHash || got.RunID != nil {
			t.Fatal("历史手工单状态或摘要变化")
		}
	}
	// 在旧索引可以承载的范围内测试长团队 ID 的完整挂单与恢复。
	team := base64.RawURLEncoding.EncodeToString(raw[:1500])
	if st.CreateTenant(ctx, CreateTenantParams{TenantID: team, Name: "Long", CreatedBy: "issue-user"}) != nil ||
		st.SetMembership(ctx, "issue-user", team, RoleDeveloper) != nil || st.SetMembership(ctx, "reviewer", team, RoleMaintainer) != nil {
		t.Fatal("建立长团队失败")
	}
	p := startRunParams("long", "long-key", "fixture")
	p.UserID, p.TenantID, p.RunID, p.ApproverUserID, p.Mode, p.ParentDeadline = "issue-user", team, approvalRunID, "reviewer", RunModeCreateIssue, time.Now().Add(time.Minute)
	if _, err := st.CreateConversation(ctx, CreateConversationParams{TenantID: team, UserID: p.UserID, ID: p.ConversationID}); err != nil {
		t.Fatal("建立长团队会话失败")
	}
	a := workflowPause(t, st, p)
	if _, err := st.ResumeApprovedIssue(ctx, workflowApprove(t, st, a)); err != nil {
		t.Fatal("长团队执行失败")
	}
	workflowResult(t, st, p, RunStatusSucceeded)
}
