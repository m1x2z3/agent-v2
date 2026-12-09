package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

// 真实 JWT、服务器与 PostgreSQL；对话模型为 Fake。角色变化由 Store 维护接口写入。
func TestIntegrationBusinessAuthorization(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set; real business process verification not run")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	fixtures, observer, isolated := restartDatabase(t, dsn, &children)
	upstream := &restartUpstream{}
	model := httptest.NewServer(upstream)
	t.Cleanup(model.Close)
	process := startRestartServer(t, &children, buildRestartServer(t), isolated, model.URL, restartKey, restartModel)
	owner := newAuthorizedRestartAPI(t, process.url, fixtures)
	hash, err := auth.HashPassword(authenticationTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixtures.CreateUser(t.Context(), store.CreateUserParams{UserID: "user-2", Username: "business-member", PasswordHash: hash}); err != nil {
		t.Fatal(err)
	}
	if err := fixtures.CreateTenant(t.Context(), store.CreateTenantParams{TenantID: "other-team", Name: "Other", CreatedBy: "user-1"}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"local", "other-team"} {
		if err := fixtures.SetMembership(t.Context(), "user-2", team, store.RoleDeveloper); err != nil {
			t.Fatal(err)
		}
	}
	memberAPI := func(team string) *restartAPI {
		logged := authenticationRequest(t, process.url, "POST", "/auth/login", "", map[string]string{
			"username": "business-member", "password": authenticationTestPassword, "tenant_id": team,
		}, 200)
		token, ok := logged["access_token"].(string)
		if !ok || token == "" {
			t.Fatal("成员登录失败")
		}
		api := newRestartAPI(t, process.url)
		api.token = token
		return api
	}
	member, foreign := memberAPI("local"), memberAPI("other-team")
	var memberConversation, memberRun string
	// 不同用户可以使用相同幂等键，各自重放只读取自己的结果。
	for _, api := range []*restartAPI{owner, member, foreign} {
		c := api.request(t, http.MethodPost, "/conversations", "", map[string]any{"title": "private"}, 201)
		id := restartString(t, c, "id")
		path := "/conversations/" + id + "/runs"
		run := api.request(t, "POST", path, "same-key", map[string]any{"question": restartQuery}, 201)
		again := api.request(t, "POST", path, "same-key", map[string]any{"question": restartQuery}, 200)
		if again["run_id"] != run["run_id"] || again["created"] != false {
			t.Fatal("用户级幂等重放错误")
		}
		if api == member {
			memberConversation, memberRun = id, restartString(t, run, "run_id")
		}
	}
	upstream.assertCalls(t, 12)
	businessSnapshot := func() map[string]any {
		snapshot := restartDBSnapshot(t, observer)
		// 本测试主动变更账号与成员状态；只排除这两张维护表，其他表仍逐字段比较。
		delete(snapshot, "users")
		delete(snapshot, "memberships")
		return snapshot
	}
	before := businessSnapshot()
	for _, api := range []*restartAPI{owner, foreign} {
		for _, path := range []string{"/conversations/" + memberConversation, "/conversations/" + memberConversation + "/messages",
			"/conversations/" + memberConversation + "/runs", "/runs/" + memberRun} {
			api.request(t, "GET", path, "", nil, 404)
		}
		api.request(t, "POST", "/conversations/"+memberConversation+"/runs", "forged-key", map[string]any{"question": restartQuery}, 404)
	}
	// 各角色都能读取本人资源；只有 Developer 及以上允许 POST 重放。
	for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
		if err := fixtures.SetMembership(t.Context(), "user-2", "local", role); err != nil {
			t.Fatal(err)
		}
		member.request(t, "GET", "/runs/"+memberRun, "", nil, 200)
		status := 200
		if role == store.RoleViewer {
			status = 403
		}
		member.request(t, "POST", "/conversations/"+memberConversation+"/runs", "same-key", map[string]any{"question": restartQuery}, status)
	}
	if err := fixtures.RemoveMembership(t.Context(), "user-2", "local"); err != nil {
		t.Fatal(err)
	}
	member.request(t, "GET", "/runs/"+memberRun, "", nil, 403)
	if err := fixtures.SetMembership(t.Context(), "user-2", "local", store.RoleDeveloper); err != nil {
		t.Fatal(err)
	}
	member.request(t, "GET", "/runs/"+memberRun, "", nil, 200)
	if err := fixtures.SetUserDisabled(t.Context(), "user-2", true); err != nil {
		t.Fatal(err)
	}
	member.request(t, "GET", "/runs/"+memberRun, "", nil, 401)
	if err := fixtures.SetUserDisabled(t.Context(), "user-2", false); err != nil {
		t.Fatal(err)
	}
	member.request(t, "GET", "/runs/"+memberRun, "", nil, 200)
	restartEqual(t, "denials and replays leave business rows unchanged", businessSnapshot(), before)
	upstream.assertCalls(t, 12)
	process.stop(t)
	logs, overflow := process.logs.snapshot()
	if overflow || restartLogSafety(logs, []string{owner.token, member.token, foreign.token, authenticationTestPassword, hash, restartQuery, restartAnswer}) != nil {
		t.Fatal("业务授权日志泄露敏感信息")
	}
}
