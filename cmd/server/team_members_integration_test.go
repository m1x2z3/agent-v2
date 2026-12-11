package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

// TestTeamMembershipManagementDebugFlow 串联真实登录、成员添加、角色变化、
// 重启持久化、自操作拒绝与移除后的 Token 失效；对话模型只使用 Fake。
func TestTeamMembershipManagementDebugFlow(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set; real team membership verification not run")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	fixtures, _, isolated := restartDatabase(t, dsn, &children)
	upstream := &restartUpstream{}
	model := httptest.NewServer(upstream)
	t.Cleanup(model.Close)
	process := startRestartServer(t, &children, buildRestartServer(t), isolated, model.URL, restartKey, restartModel)
	t.Cleanup(func() { process.stop(t) })
	owner := newAuthorizedRestartAPI(t, process.url, fixtures)

	hash, err := auth.HashPassword(authenticationTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixtures.CreateUser(t.Context(), store.CreateUserParams{UserID: "member-user", Username: "member-user", PasswordHash: hash}); err != nil {
		t.Fatal(err)
	}
	// 添加已有启用账号，返回公开成员字段。
	added := owner.request(t, http.MethodPost, "/team/members", "", map[string]any{
		"user_id": "member-user", "role": "developer",
	}, http.StatusCreated)
	member := added["member"].(map[string]any)
	if member["user_id"] != "member-user" || member["role"] != "developer" {
		t.Fatal("unexpected member response")
	}
	list := owner.request(t, http.MethodGet, "/team/members?limit=20", "", nil, http.StatusOK)
	if !strings.Contains(toJSON(t, list), "member-user") {
		t.Fatal("member missing from list")
	}

	// 重启后成员关系仍在；使用同一真实账号重新登录。
	process.stop(t)
	process = startRestartServer(t, &children, buildRestartServer(t), isolated, model.URL, restartKey, restartModel)
	t.Cleanup(func() { process.stop(t) })
	owner = newAuthorizedRestartAPI(t, process.url, fixtures)
	list = owner.request(t, http.MethodGet, "/team/members", "", nil, http.StatusOK)
	if !strings.Contains(toJSON(t, list), "member-user") {
		t.Fatal("membership did not persist across restart")
	}

	login := authenticationRequest(t, process.url, http.MethodPost, "/auth/login", "", map[string]string{
		"username": "member-user", "password": authenticationTestPassword, "tenant_id": "local",
	}, 200)
	token, ok := login["access_token"].(string)
	if !ok || token == "" {
		t.Fatal("member login failed")
	}
	memberAPI := newRestartAPI(t, process.url)
	memberAPI.token = token
	memberAPI.request(t, http.MethodGet, "/team/members", "", nil, http.StatusForbidden)

	// 先以 Developer 身份创建私有资源，后续提升为 Admin 也不能改变其他成员的创建者归属。
	conversation := memberAPI.request(t, http.MethodPost, "/conversations", "", map[string]any{"title": "member-private"}, http.StatusCreated)
	conversationID := restartString(t, conversation, "id")
	run := memberAPI.request(t, http.MethodPost, "/conversations/"+conversationID+"/runs", "member-private-run", map[string]any{"question": restartQuery}, http.StatusCreated)
	runID := restartString(t, run, "run_id")

	// 角色变化在既有 Token 的后续请求中生效。
	owner.request(t, http.MethodPost, "/team/members/set-role", "", map[string]any{
		"user_id": "member-user", "role": "admin",
	}, http.StatusOK)
	memberAPI.request(t, http.MethodGet, "/team/members", "", nil, http.StatusOK)
	memberAPI.request(t, http.MethodGet, "/conversations/"+conversationID, "", nil, http.StatusOK)
	memberAPI.request(t, http.MethodGet, "/runs/"+runID, "", nil, http.StatusOK)
	for _, path := range []string{
		"/conversations/" + conversationID,
		"/conversations/" + conversationID + "/messages",
		"/conversations/" + conversationID + "/runs",
		"/runs/" + runID,
	} {
		owner.request(t, http.MethodGet, path, "", nil, http.StatusNotFound)
	}
	memberAPI.request(t, http.MethodPost, "/team/members/set-role", "", map[string]any{
		"user_id": "member-user", "role": "viewer",
	}, http.StatusForbidden)

	// 账号被禁用后，既有 Token 立即不能继续管理；重新启用后恢复。
	if err := fixtures.SetUserDisabled(t.Context(), "member-user", true); err != nil {
		t.Fatal(err)
	}
	memberAPI.request(t, http.MethodGet, "/team/members", "", nil, http.StatusUnauthorized)
	if err := fixtures.SetUserDisabled(t.Context(), "member-user", false); err != nil {
		t.Fatal(err)
	}
	memberAPI.request(t, http.MethodGet, "/team/members", "", nil, http.StatusOK)

	owner.request(t, http.MethodPost, "/team/members/remove", "", map[string]any{
		"user_id": "member-user",
	}, http.StatusOK)
	memberAPI.request(t, http.MethodGet, "/team/members", "", nil, http.StatusForbidden)
}

func toJSON(t *testing.T, value map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
