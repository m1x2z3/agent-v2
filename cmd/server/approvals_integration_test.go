package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

func approvalProcessFixture(t *testing.T, children *[]*restartProcess) (*store.Store, *pgx.Conn, string, string, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("未设置 DATABASE_TEST_URL，审批真实进程验证未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	ctx := t.Context()
	st, db, isolated := restartDatabase(t, dsn, children)
	if st.Migrate(ctx) != nil {
		t.Fatal("初始化隔离库失败")
	}
	admin := buildAuthenticationAdmin(t)
	ownerID := restartString(t, authenticationAdmin(t, admin, isolated, true, "bootstrap", "-username", "approval-owner", "-tenant-name", "Synthetic"), "user_id")
	reviewerID := restartString(t, authenticationAdmin(t, admin, isolated, true, "create-user", "-username", "approval-reviewer"), "user_id")
	return st, db, isolated, ownerID, reviewerID
}

func approvalLogin(t *testing.T, url, name, team string) *restartAPI {
	t.Helper()
	result := authenticationRequest(t, url, http.MethodPost, "/auth/login", "", map[string]string{
		"username": name, "password": authenticationTestPassword, "tenant_id": team}, 200)
	api := newRestartAPI(t, url)
	api.token = restartString(t, result, "access_token")
	return api
}

func TestApprovalLongTenantIDs(t *testing.T) {
	var children []*restartProcess
	st, db, isolated, ownerID, reviewerID := approvalProcessFixture(t, &children)
	ctx := t.Context()
	p := startRestartServer(t, &children, buildRestartServer(t), isolated, "http://127.0.0.1:1", "", restartModel)
	// 不能用重复字符填充：数据库压缩后会掩盖复合索引行过长的问题。
	var text strings.Builder
	for i := 0; text.Len() < 2656; i++ {
		fmt.Fprintf(&text, "%x", sha256.Sum256([]byte(fmt.Sprintf("synthetic team %d", i))))
	}
	for _, size := range []int{32, 2600, 2640, 2656} {
		t.Run(fmt.Sprintf("tenant_%d", size), func(t *testing.T) {
			team := text.String()[:size]
			if st.CreateTenant(ctx, store.CreateTenantParams{TenantID: team, Name: "Synthetic", CreatedBy: ownerID}) != nil ||
				st.SetMembership(ctx, ownerID, team, store.RoleDeveloper) != nil ||
				st.SetMembership(ctx, reviewerID, team, store.RoleMaintainer) != nil {
				t.Fatal("长团队身份夹具失败")
			}
			owner := approvalLogin(t, p.url, "approval-owner", team)
			reviewer := approvalLogin(t, p.url, "approval-reviewer", team)
			for _, length := range []int{1, 128} {
				t.Run(fmt.Sprintf("key_%d", length), func(t *testing.T) {
					key := strings.Repeat("k", length)
					args := map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug"}
					body := map[string]any{"approver_user_id": reviewerID, "arguments": args}
					first := owner.request(t, "POST", "/approvals", key, body, 201)
					again := owner.request(t, "POST", "/approvals", key, body, 200)
					if first["created"] != true || again["created"] != false || !reflect.DeepEqual(first["approval"], again["approval"]) {
						t.Fatal("长团队申请未按原键重放")
					}
					args["kind"] = "requirement"
					conflict := owner.request(t, "POST", "/approvals", key, body, 409)
					if e, ok := conflict["error"].(map[string]any); !ok || e["code"] != "IDEMPOTENCY_CONFLICT" {
						t.Fatal("不同内容未返回幂等冲突")
					}
					path := "/approvals/" + restartString(t, first["approval"].(map[string]any), "approval_id")
					detail := reviewer.request(t, "GET", path, "", nil, 200)["approval"].(map[string]any)
					if detail["tenant_id"] != team || detail["requester_user_id"] != ownerID || detail["approver_user_id"] != reviewerID {
						t.Fatal("审批身份不完整")
					}
					decision := map[string]any{"binding_hash": restartString(t, detail, "binding_hash")}
					if reviewer.request(t, "POST", path+"/approve", "", decision, 200)["changed"] != true {
						t.Fatal("长团队审批决定未生效")
					}
				})
			}
			var valid bool
			if db.QueryRow(ctx, `select count(*)=2 and bool_and(status='approved') from approvals where tenant_id=$1`, team).Scan(&valid) != nil || !valid {
				t.Fatal("长团队审批持久化不符")
			}
		})
	}
}

// TestApprovalDebugFlow 使用真实数据库、维护命令和无模型服务进程。两个会话模拟人工核对。
func TestApprovalDebugFlow(t *testing.T) {
	var children []*restartProcess
	st, db, isolated, ownerID, reviewerID := approvalProcessFixture(t, &children)
	ctx := t.Context()
	if st.SetMembership(ctx, reviewerID, "local", store.RoleMaintainer) != nil ||
		st.CreateTenant(ctx, store.CreateTenantParams{TenantID: "other", Name: "Other", CreatedBy: ownerID}) != nil ||
		st.SetMembership(ctx, reviewerID, "other", store.RoleDeveloper) != nil {
		t.Fatal("审批团队夹具失败")
	}
	hash, err := auth.HashPassword(authenticationTestPassword)
	if err != nil || st.CreateUser(ctx, store.CreateUserParams{UserID: "other-admin", Username: "other-admin", PasswordHash: hash}) != nil ||
		st.SetMembership(ctx, "other-admin", "local", store.RoleAdmin) != nil {
		t.Fatal("无关管理员夹具失败")
	}
	expired := expiredApprovalFixture(t, db, ownerID, reviewerID)
	checkWrites := approvalWriteProbe(t, db)
	before := restartDBSnapshot(t, db)
	bin := buildRestartServer(t)
	start := func() *restartProcess {
		p := startRestartServer(t, &children, bin, isolated, "http://127.0.0.1:1", "", restartModel)
		return p
	}
	p := start()
	owner, reviewer := approvalLogin(t, p.url, "approval-owner", "local"), approvalLogin(t, p.url, "approval-reviewer", "local")
	other, foreign := approvalLogin(t, p.url, "other-admin", "local"), approvalLogin(t, p.url, "approval-reviewer", "other")
	manager, err := auth.NewMCPTokenManager(testMCPConfig("127.0.0.1:1").JWT)
	if err != nil {
		t.Fatal("MCP 凭据夹具失败")
	}
	mcp := newRestartAPI(t, p.url)
	mcp.token, err = manager.Sign(reviewerID, "local", time.Minute)
	if err != nil {
		t.Fatal("签发 MCP 测试凭据失败")
	}
	private := []string{isolated, authenticationTestPassword, owner.token, reviewer.token, other.token, foreign.token, mcp.token,
		restartTitle, restartQuery, restartIdem, expired.BindingHash}
	deny := func(api *restartAPI, method, path, key string, body map[string]any, status int, code string) {
		t.Helper()
		v := api.request(t, method, path, key, body, status)
		e, ok := v["error"].(map[string]any)
		if !ok || len(v) != 2 || len(e) != 2 || e["code"] != code {
			t.Fatalf("未返回预期错误 %s", code)
		}
		raw := toJSON(t, v)
		for _, marker := range private {
			if strings.Contains(raw, marker) {
				t.Fatal("错误响应泄露敏感值")
			}
		}
	}
	args := map[string]any{"title": restartTitle, "description": restartQuery, "kind": "bug"}
	body := map[string]any{"approver_user_id": reviewerID, "arguments": args}
	create := func(key string) string {
		t.Helper()
		v := owner.request(t, "POST", "/approvals", key, body, 201)
		summary, ok := v["approval"].(map[string]any)
		if !ok || len(summary) != 5 || v["created"] != true || summary["status"] != "pending" {
			t.Fatal("创建响应投影错误")
		}
		checkWrites("create")
		return "/approvals/" + restartString(t, summary, "approval_id")
	}
	path := create(restartIdem)
	replay := owner.request(t, "POST", "/approvals", restartIdem, body, 200)
	if replay["created"] != false {
		t.Fatal("同键重复创建")
	}
	self := map[string]any{"approver_user_id": ownerID, "arguments": args}
	deny(owner, "POST", "/approvals", restartIdem, self, 409, "IDEMPOTENCY_CONFLICT")
	deny(owner, "POST", "/approvals", "another", self, 403, "SELF_APPROVAL_FORBIDDEN")
	deny(owner, "POST", "/approvals", "unavailable", map[string]any{"approver_user_id": "missing", "arguments": args}, 404, "APPROVER_NOT_AVAILABLE")
	detail := reviewer.request(t, "GET", path, "", nil, 200)
	a, ok := detail["approval"].(map[string]any)
	if !ok || len(detail) != 2 || a["requester_user_id"] != ownerID || a["approver_user_id"] != reviewerID ||
		a["tenant_id"] != "local" || a["decided_by"] != nil || a["decided_at"] != nil {
		t.Fatal("详情参与者或决定字段错误")
	}
	proposal, ok := a["proposal"].(map[string]any)
	if !ok || len(proposal) != 12 || proposal["title"] != restartTitle || proposal["description"] != restartQuery ||
		proposal["tool_name"] != "create_issue" || proposal["tool_version"] != json.Number("1") || proposal["target_kind"] != "local_issue" ||
		proposal["require_absent"] != true || proposal["initial_status"] != "open" || proposal["assignee"] != nil ||
		proposal["kind"] != "bug" || proposal["risk"] != "high" || !strings.HasPrefix(restartString(t, proposal, "issue_id"), "NEW-") ||
		!strings.HasPrefix(restartString(t, proposal, "operation_id"), "op_") || strings.Contains(toJSON(t, detail), restartIdem) {
		t.Fatal("授权提案字段错误")
	}
	restartEqual(t, "双方详情", owner.request(t, "GET", path, "", nil, 200)["approval"], a)
	checkWrites("detail")
	binding := restartString(t, a, "binding_hash")
	private = append(private, binding)
	decision := map[string]any{"binding_hash": binding}
	wrong := map[string]any{"binding_hash": strings.Repeat("0", 64)}
	deny(mcp, "GET", path, "", nil, 401, "UNAUTHENTICATED")
	deny(foreign, "GET", path, "", nil, 404, "APPROVAL_NOT_FOUND")
	deny(foreign, "POST", path+"/approve", "", decision, 403, "PERMISSION_DENIED")
	deny(other, "GET", path, "", nil, 404, "APPROVAL_NOT_FOUND")
	deny(other, "POST", path+"/approve", "", wrong, 404, "APPROVAL_NOT_FOUND")
	deny(owner, "POST", path+"/approve", "", wrong, 403, "SELF_APPROVAL_FORBIDDEN")

	// 保留旧 Token 跨进程核对，确保决定来自持久化证据。
	p.stop(t)
	p = start()
	owner.url, reviewer.url = p.url, p.url
	approved := reviewer.request(t, "POST", path+"/approve", "", decision, 200)
	if approved["changed"] != true {
		t.Fatal("未首次决定")
	}
	checkWrites("approve")
	again := reviewer.request(t, "POST", path+"/approve", "", decision, 200)
	if again["changed"] != false {
		t.Fatal("同向决定重复生效")
	}
	restartEqual(t, "原决定", again["approval"], approved["approval"])
	deny(reviewer, "POST", path+"/reject", "", wrong, 409, "APPROVAL_BINDING_MISMATCH")
	deny(reviewer, "POST", path+"/reject", "", decision, 409, "APPROVAL_ALREADY_DECIDED")
	second := create(restartIdem + "-reject")
	secondDetail := reviewer.request(t, "GET", second, "", nil, 200)["approval"].(map[string]any)
	secondHash := restartString(t, secondDetail, "binding_hash")
	private = append(private, secondHash)
	deny(reviewer, "POST", second+"/reject", "", decision, 409, "APPROVAL_BINDING_MISMATCH")
	ep := "/approvals/" + expired.ApprovalID
	deny(reviewer, "POST", ep+"/approve", "", wrong, 409, "APPROVAL_BINDING_MISMATCH")
	deny(reviewer, "POST", ep+"/approve", "", map[string]any{"binding_hash": expired.BindingHash}, 409, "APPROVAL_EXPIRED")
	if reviewer.request(t, "GET", ep, "", nil, 200)["approval"].(map[string]any)["status"] != "expired" {
		t.Fatal("未派生过期状态")
	}
	if st.SetMembership(ctx, ownerID, "local", store.RoleDeveloper) != nil {
		t.Fatal("降级申请人失败")
	}
	deny(owner, "POST", second+"/approve", "", wrong, 403, "PERMISSION_DENIED")
	if st.SetMembership(ctx, ownerID, "local", store.RoleViewer) != nil {
		t.Fatal("移除申请权限失败")
	}
	secondDecision := map[string]any{"binding_hash": secondHash}
	deny(reviewer, "POST", second+"/approve", "", wrong, 409, "APPROVAL_BINDING_MISMATCH")
	deny(reviewer, "POST", second+"/approve", "", secondDecision, 409, "APPROVAL_PRECONDITION_FAILED")
	rejected := reviewer.request(t, "POST", second+"/reject", "", secondDecision, 200)
	if rejected["changed"] != true {
		t.Fatal("拒绝未生效")
	}
	checkWrites("reject")
	if st.SetMembership(ctx, reviewerID, "local", store.RoleDeveloper) != nil {
		t.Fatal("审批人降级失败")
	}
	deny(reviewer, "GET", path, "", nil, 404, "APPROVAL_NOT_FOUND")
	deny(reviewer, "POST", path+"/approve", "", decision, 403, "PERMISSION_DENIED")
	if st.RemoveMembership(ctx, reviewerID, "local") != nil {
		t.Fatal("移除审批人失败")
	}
	deny(reviewer, "POST", path+"/approve", "", decision, 403, "TENANT_ACCESS_DENIED")
	if st.SetMembership(ctx, reviewerID, "local", store.RoleMaintainer) != nil || st.SetUserDisabled(ctx, reviewerID, true) != nil {
		t.Fatal("禁用审批人失败")
	}
	deny(reviewer, "POST", path+"/approve", "", decision, 401, "UNAUTHENTICATED")
	p.stop(t)
	for _, child := range children {
		data, overflow := child.logs.snapshot()
		if overflow || restartLogSafety(data, private) != nil {
			t.Fatal("审批日志不完整或包含敏感值")
		}
	}
	for status, result := range map[string]map[string]any{"approved": approved, "rejected": rejected} {
		summary := result["approval"].(map[string]any)
		stamp, err := time.Parse(time.RFC3339Nano, restartString(t, summary, "decided_at"))
		var valid bool
		if err != nil || db.QueryRow(ctx, `select status=$2 and decided_by=$3 and decided_at=$4
			from approvals where tenant_id='local' and approval_id=$1`, summary["approval_id"], status, reviewerID, stamp).Scan(&valid) != nil || !valid {
			t.Fatal("决定响应与数据库不一致")
		}
	}
	var valid bool
	if db.QueryRow(ctx, `select count(*)=3 and count(*) filter(where status='pending' and decided_at is null and decided_by is null)=1 from approvals`).Scan(&valid) != nil || !valid {
		t.Fatal("审批记录数或过期持久化状态错误")
	}
	after := restartDBSnapshot(t, db)
	for _, table := range []string{"conversations", "messages", "agent_runs", "tool_calls"} {
		if before[table] == nil || !reflect.DeepEqual(before[table], after[table]) {
			t.Fatalf("审批改变 %s", table)
		}
	}
	checkWrites("final")
}

// 用历史待审单和同号种子同时命中过期、目标占用，确认先报告过期。
func expiredApprovalFixture(t *testing.T, db *pgx.Conn, owner, reviewer string) store.Approval {
	t.Helper()
	ctx := t.Context()
	a := store.Approval{TenantID: "local", RequesterUserID: owner, ApproverUserID: reviewer, ApprovalID: "apr_" + strings.Repeat("a", 32),
		ToolName: "create_issue", ToolVersion: 1, OperationID: "op_" + strings.Repeat("b", 32), TargetKind: "local_issue", RequireAbsent: true,
		IssueID: "NEW-" + strings.Repeat("c", 32), Kind: store.IssueKindBug, Title: restartTitle, Description: restartQuery, InitialStatus: store.IssueStatusOpen}
	if db.QueryRow(ctx, `select clock_timestamp()-interval '25 hours'`).Scan(&a.CreatedAt) != nil {
		t.Fatal("过期时钟夹具失败")
	}
	a.ExpiresAt = a.CreatedAt.Add(24 * time.Hour)
	var err error
	a.BindingHash, err = store.ApprovalBindingHash(a.BindingInput())
	if err != nil {
		t.Fatal("过期摘要夹具失败")
	}
	_, err = db.Exec(ctx, `insert into approvals
		(tenant_id,approval_id,requester_user_id,approver_user_id,idempotency_key,operation_id,tool_name,tool_version,target_kind,require_absent,
		issue_id,title,description,kind,initial_status,binding_hash,status,created_at,expires_at)
		values ('local',$1,$2,$3,'expired',$4,'create_issue',1,'local_issue',true,$5,$6,$7,'bug','open',$8,'pending',$9,$10)`,
		a.ApprovalID, owner, reviewer, a.OperationID, a.IssueID, a.Title, a.Description, a.BindingHash, a.CreatedAt, a.ExpiresAt)
	if err != nil {
		t.Fatal("过期审批夹具失败")
	}
	if _, err := db.Exec(ctx, `insert into issues(tenant_id,issue_id,title,description,kind,status,source)
		values('local',$1,'seed','fixture','bug','open','seed')`, a.IssueID); err != nil {
		t.Fatal("占用编号夹具失败")
	}
	return a
}

func approvalWriteProbe(t *testing.T, db *pgx.Conn) func(string) {
	t.Helper()
	ctx := t.Context()
	// 语句级探针连影响零行的写操作也记录；序列增量不随事务回滚而消失。
	_, err := db.Exec(ctx, `create sequence issue_attempts;
		create function count_issue_write() returns trigger language plpgsql as $$
		begin perform nextval('issue_attempts');return null;end;$$;
		create trigger issue_write before insert or update or delete or truncate on issues
		for each statement execute function count_issue_write();
		update issues set title=title where false`)
	if err != nil {
		t.Fatal("安装写探针失败")
	}
	snapshot := func() string {
		var rows string
		var control bool
		if db.QueryRow(ctx, `select (select is_called and last_value=1 from issue_attempts),
			(select jsonb_agg(i order by issue_id)::text from issues i)`).Scan(&control, &rows) != nil || !control {
			t.Fatal("写探针对照无效或发现额外写尝试")
		}
		return rows
	}
	before := snapshot()
	return func(name string) {
		t.Helper()
		if snapshot() != before {
			t.Fatal("审批改变了 Issue 快照")
		}
		t.Logf("%s: Issue 写尝试增量 0", name)
	}
}
