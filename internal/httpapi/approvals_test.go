package httpapi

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
)

const (
	approvalTestID       = "apr_0123456789abcdef0123456789abcdef"
	approvalTestPath     = "/approvals/" + approvalTestID
	approvalTestHash     = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	approvalTestBody     = `{"approver_user_id":"reviewer","arguments":{"title":" private-title ","description":"private-body","kind":"bug"}}`
	approvalTestDecision = `{"binding_hash":"` + approvalTestHash + `"}`
)

type approvalRecorder struct {
	calls    int
	create   store.CreateApprovalRequest
	read     [3]string
	decision store.DecideApprovalRequest
	err      error
}

func approvalHTTPFixture() store.Approval {
	created := time.Date(2026, 12, 1, 8, 0, 0, 123000, time.FixedZone("test", 8*3600))
	return store.Approval{TenantID: "team", RequesterUserID: "developer", ApproverUserID: "reviewer", RequestKey: "private-key",
		ApprovalID: approvalTestID, BindingHash: approvalTestHash, Status: store.ApprovalStatusPending, CreatedAt: created, ExpiresAt: created.Add(24 * time.Hour),
		Title: " private-title ", Description: "private-body", Kind: store.IssueKindBug, OperationID: "op_" + strings.Repeat("a", 32),
		IssueID: "NEW-" + strings.Repeat("b", 32), ToolName: "create_issue", ToolVersion: 1, InitialStatus: store.IssueStatusOpen, TargetKind: "local_issue", RequireAbsent: true}
}
func (f *approvalRecorder) CreateApproval(_ context.Context, r store.CreateApprovalRequest, random io.Reader) (store.CreateApprovalResult, error) {
	f.calls++
	f.create = r
	if random == nil {
		return store.CreateApprovalResult{}, store.ErrApprovalIDGeneration
	}
	return store.CreateApprovalResult{Approval: approvalHTTPFixture(), Created: true}, f.err
}
func (f *approvalRecorder) GetApproval(_ context.Context, team, id, user string) (store.Approval, error) {
	f.calls++
	f.read = [3]string{team, id, user}
	return approvalHTTPFixture(), f.err
}
func (f *approvalRecorder) DecideApproval(_ context.Context, r store.DecideApprovalRequest) (store.DecideApprovalResult, error) {
	f.calls++
	f.decision = r
	a := approvalHTTPFixture()
	at := a.CreatedAt.Add(time.Hour)
	a.Status, a.DecidedAt, a.DecidedBy = r.Decision, &at, &a.ApproverUserID
	return store.DecideApprovalResult{Approval: a, Changed: true}, f.err
}

func approvalHTTPHandler(t *testing.T, f approvalStore, budget time.Duration) (http.Handler, *lockedBuffer) {
	t.Helper()
	login := loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		return auth.LoginResult{}, auth.ErrInvalidCredentials
	})
	identity := identityServiceFunc(func(_ context.Context, token string) (auth.CurrentIdentity, error) {
		role, ok := map[string]store.MembershipRole{"viewer": store.RoleViewer, "developer": store.RoleDeveloper, "reviewer": store.RoleMaintainer, "admin": store.RoleAdmin}[token]
		if !ok {
			return auth.CurrentIdentity{}, auth.ErrUnauthenticated
		}
		return auth.CurrentIdentity{UserID: token, Membership: store.Membership{TenantID: "team", Role: role}}, nil
	})
	logger, logs := capturedLogger()
	cfg := handlerTestConfig(time.Minute)
	cfg.PersistenceTimeout = budget
	h, err := NewAuthenticationHandler(login, identity, newFakeConversationStore(), &fakeTeamMemberStore{}, f, &fakeApprovalDecisionRunner{store: f}, nil, logger, cfg)
	if f == nil {
		if h != nil || err == nil || err.Error() != "httpapi: approval store must not be nil" {
			t.Fatal("缺少审批存储仍可装配")
		}
		return nil, logs
	}
	if err != nil || h == nil {
		t.Fatal("无模型审批入口装配失败")
	}
	return h, logs
}

func approvalHTTPCall(h http.Handler, method, path, actor, body string, keys ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if actor != "" {
		r.Header.Set("Authorization", "Bearer "+actor)
	}
	r.Header.Set("Content-Type", "application/json")
	for _, key := range keys {
		r.Header.Add("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func checkApprovalHTTPError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var v errorResponse
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Error.Code != code || v.Error.Message == "" || v.RunID != "" {
		t.Fatalf("审批错误响应不符：预期 %d/%s，实际状态 %d", status, code, rec.Code)
	}
	if status == 401 && rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("未返回 Bearer challenge")
	}
	if strings.Contains(rec.Body.String(), "private-") || strings.Contains(rec.Body.String(), approvalTestHash) {
		t.Fatal("审批错误泄露数据")
	}
}

func TestApprovalHTTPProjection(t *testing.T) {
	approvalHTTPHandler(t, nil, time.Second)
	f := &approvalRecorder{}
	h, logs := approvalHTTPHandler(t, f, time.Second)
	for _, tc := range []struct {
		method, path, actor, body string
		status                    int
		result                    string
	}{
		{"POST", "/approvals", "developer", approvalTestBody, 201, "created"},
		{"GET", approvalTestPath, "developer", "", 200, ""},
		{"POST", approvalTestPath + "/approve", "reviewer", approvalTestDecision, 200, "changed"},
		{"POST", approvalTestPath + "/reject", "admin", approvalTestDecision, 200, "changed"},
	} {
		rec := approvalHTTPCall(h, tc.method, tc.path, tc.actor, tc.body, "  private-key  ")
		var obj map[string]any
		if rec.Code != tc.status || json.Unmarshal(rec.Body.Bytes(), &obj) != nil || rec.Header().Get("Cache-Control") != "no-store" ||
			obj["request_id"] != rec.Header().Get(requestIDHeader) || obj["request_id"] == "" || strings.Contains(rec.Body.String(), "private-key") {
			t.Fatal("审批成功响应不符合契约")
		}
		a, ok := obj["approval"].(map[string]any)
		if !ok || a["approval_id"] != approvalTestID || a["created_at"] != "2026-12-01T00:00:00.000123Z" || a["expires_at"] != "2026-12-02T00:00:00.000123Z" {
			t.Fatal("审批 ID 或 UTC 时间错误")
		}
		if tc.result == "" {
			proposal, ok := a["proposal"].(map[string]any)
			if !ok || len(obj) != 2 || len(a) != 11 || len(proposal) != 12 || a["binding_hash"] != approvalTestHash || proposal["title"] != " private-title " ||
				proposal["description"] != "private-body" || proposal["risk"] != "high" || f.read != [3]string{"team", approvalTestID, "developer"} {
				t.Fatal("详情缺字段或身份错误")
			}
			continue
		}
		if len(obj) != 3 || obj[tc.result] != true || len(a) != 5 || strings.Contains(rec.Body.String(), "private-") || strings.Contains(rec.Body.String(), approvalTestHash) {
			t.Fatal("非详情响应携带提案或多余字段")
		}
		if tc.result == "created" {
			if f.create != (store.CreateApprovalRequest{TenantID: "team", RequesterUserID: "developer", ApproverUserID: "reviewer", RequestKey: "private-key",
				Title: " private-title ", Description: "private-body", Kind: store.IssueKindBug}) || a["status"] != "pending" || a["decided_at"] != nil {
				t.Fatal("创建参数或初态错误")
			}
		} else {
			want := store.ApprovalStatusApproved
			if strings.HasSuffix(tc.path, "/reject") {
				want = store.ApprovalStatusRejected
			}
			if f.decision != (store.DecideApprovalRequest{TenantID: "team", ApproverUserID: tc.actor, ApprovalID: approvalTestID, BindingHash: approvalTestHash, Decision: want}) ||
				a["status"] != string(want) || a["decided_at"] != "2026-12-01T01:00:00.000123Z" {
				t.Fatal("决定路径、身份、摘要或时间错误")
			}
		}
	}
	if f.calls != 4 || len(logLines(t, logs)) != 4 || strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), approvalTestHash) {
		t.Fatal("审批调用次数或日志脱敏错误")
	}
}

func TestApprovalHTTPGate(t *testing.T) {
	f := &approvalRecorder{}
	h, _ := approvalHTTPHandler(t, f, time.Second)
	for _, p := range []string{
		"/approvals/", "/approvals/x", strings.ToUpper(approvalTestPath), "/approvals/apr_" + strings.Repeat("A", 32),
		approvalTestPath + "/", approvalTestPath + "/approve/", approvalTestPath + "/x", approvalTestPath + "1", approvalTestPath + "/approve/reject",
	} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", p, "", "{"), 404, codeNotFound)
	}
	legacy, err := newHandler(nil, newFakeConversationStore(), discardLogger(), handlerTestConfig(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	legacy.approvals = f
	for _, p := range []string{"/approvals", approvalTestPath, approvalTestPath + "/approve", approvalTestPath + "/reject"} {
		method, payload := "POST", approvalTestDecision
		var keys []string
		switch p {
		case approvalTestPath:
			method, payload = "GET", ""
		case "/approvals":
			payload, keys = approvalTestBody, []string{"key"}
		}
		rec := approvalHTTPCall(h, "PUT", p, "", "")
		checkApprovalHTTPError(t, rec, 405, codeMethodNotAllowed)
		if rec.Header().Get("Allow") != method {
			t.Fatal("方法白名单错误")
		}
		checkApprovalHTTPError(t, approvalHTTPCall(legacy, method, p, "admin", approvalTestBody), 404, codeNotFound)
		checkApprovalHTTPError(t, approvalHTTPCall(h, method, p+"?tenant_id=x", "admin", payload, keys...), 400, codeInvalidRequest)
		for _, token := range []string{"", "viewer", "developer"} {
			if token == "developer" && (p == approvalTestPath || p == "/approvals") {
				continue
			}
			r := httptest.NewRequest(method, p, nil)
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			body := &gateUnreadBody{}
			r.Body, r.ContentLength = body, 100
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if body.reads != 0 {
				t.Fatal("方法、认证或授权失败仍读取了正文")
			}
			if token == "" {
				checkApprovalHTTPError(t, rec, 401, codeUnauthenticated)
			} else {
				checkApprovalHTTPError(t, rec, 403, codePermissionDenied)
			}
		}
	}
	checkApprovalHTTPError(t, teamRequest(t, h, "POST", "/approvals", "admin", "text/plain", "{}"), 415, codeUnsupportedMedia)
	checkApprovalHTTPError(t, approvalHTTPCall(h, "GET", approvalTestPath, "admin", "{}"), 400, codeInvalidRequest)
	if f.calls != 0 {
		t.Fatal("门禁拒绝仍调用 Store")
	}
}

func TestApprovalHTTPStrictInput(t *testing.T) {
	f := &approvalRecorder{}
	h, logs := approvalHTTPHandler(t, f, time.Second)
	for _, keys := range [][]string{nil, {""}, {"   "}, {"one", "one"}, {"one", "two"}, {"a b"}, {strings.Repeat("x", 129)}, {"中"}} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", "/approvals", "developer", approvalTestBody, keys...), 400, codeInvalidRequest)
	}
	for _, body := range []string{
		`{}`, `null`, `{"arguments":null,"approver_user_id":"x"}`, approvalTestBody + ` {}`,
		`{"approver_user_id":"reviewer"}`, strings.Replace(approvalTestBody, `"approver_user_id":"reviewer",`, "", 1),
		strings.Replace(approvalTestBody, `"reviewer"`, `null`, 1), strings.Replace(approvalTestBody, `"reviewer"`, `42`, 1),
		strings.Replace(approvalTestBody, "reviewer", strings.Repeat("r", 4097), 1),
		strings.Replace(approvalTestBody, "approver_user_id", "Approver_user_id", 1),
		strings.Replace(approvalTestBody, `"title"`, `"title":"dup","title"`, 1),
		strings.Replace(approvalTestBody, `"title"`, `"Title"`, 1),
		strings.Replace(approvalTestBody, `"title"`, `"approved":true,"title"`, 1),
		strings.Replace(approvalTestBody, `"title"`, strings.Repeat(" ", 8192)+`"title"`, 1),
		strings.Replace(approvalTestBody, `"arguments"`, `"arguments":{},"arguments"`, 1),
	} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", "/approvals", "developer", body, "private-key"), 400, codeInvalidRequest)
	}
	for _, field := range []string{"approved", "status", "requester_user_id", "tenant_id", "tool_version", "expires_at", "run_id", "decision"} {
		for path, body := range map[string]string{"/approvals": approvalTestBody, approvalTestPath + "/approve": approvalTestDecision} {
			body = `{"` + field + `":"private-value",` + body[1:]
			checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", path, "admin", body, "private-key"), 400, codeInvalidRequest)
		}
	}
	for _, body := range []string{`{}`, `{"binding_hash":null}`, `{"binding_hash":"abc"}`, `{"binding_hash":1}`,
		strings.Replace(approvalTestDecision, approvalTestHash, strings.ToUpper(approvalTestHash), 1),
		`{"binding_hash":"dup",` + approvalTestDecision[1:], `{"arguments":{},` + approvalTestDecision[1:]} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", approvalTestPath+"/reject", "reviewer", body), 400, codeInvalidRequest)
	}
	checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", "/approvals", "developer", strings.Repeat(" ", 16385), "private-key"), 413, codeRequestTooLarge)
	if f.calls != 0 || strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), approvalTestHash) {
		t.Fatal("非法输入到达 Store 或日志泄露")
	}
	id := " " + strings.Repeat("r", 4095)
	rec := approvalHTTPCall(h, "POST", "/approvals", "developer", strings.Replace(approvalTestBody, "reviewer", id, 1), strings.Repeat("k", 128))
	if rec.Code != 201 || f.create.ApproverUserID != id {
		t.Fatal("合法成员 ID 边界被修剪或拒绝")
	}
}

func TestApprovalHTTPFailures(t *testing.T) {
	f := &approvalRecorder{}
	h, logs := approvalHTTPHandler(t, f, time.Second)
	for _, tc := range []struct {
		cause  error
		status int
		code   string
	}{
		{store.ErrTeamMemberOperatorUnauthenticated, 401, "UNAUTHENTICATED"},
		{store.ErrTeamMemberTenantAccessDenied, 403, "TENANT_ACCESS_DENIED"},
		{store.ErrTeamMemberPermissionDenied, 403, "PERMISSION_DENIED"},
		{store.ErrApprovalSelfApproval, 403, "SELF_APPROVAL_FORBIDDEN"},
		{store.ErrApprovalApproverUnavailable, 404, "APPROVER_NOT_AVAILABLE"},
		{store.ErrApprovalNotFound, 404, "APPROVAL_NOT_FOUND"},
		{store.ErrApprovalIdempotencyConflict, 409, "IDEMPOTENCY_CONFLICT"},
		{store.ErrApprovalBindingMismatch, 409, "APPROVAL_BINDING_MISMATCH"},
		{store.ErrApprovalAlreadyDecided, 409, "APPROVAL_ALREADY_DECIDED"},
		{store.ErrApprovalExpired, 409, "APPROVAL_EXPIRED"},
		{errors.Join(store.ErrApprovalPreconditionFailed, store.ErrApprovalTargetOccupied), 409, "APPROVAL_PRECONDITION_FAILED"},
		{errors.Join(store.ErrApprovalPreconditionFailed, store.ErrCreateIssueUnsupportedVersion), 409, "APPROVAL_PRECONDITION_FAILED"},
		{store.ErrApprovalTargetOccupied, 500, "INTERNAL_ERROR"},
		{store.ErrInvalidApprovalData, 500, "INTERNAL_ERROR"},
		{store.ErrApprovalIDGeneration, 500, "INTERNAL_ERROR"},
		{store.ErrApprovalCommitFailed, 500, "INTERNAL_ERROR"},
		{errors.Join(store.ErrApprovalCommitUnknown, context.DeadlineExceeded), 500, "APPROVAL_COMMIT_UNKNOWN"},
		{context.DeadlineExceeded, 504, "REQUEST_TIMEOUT"},
	} {
		f.err = errors.Join(tc.cause, errors.New("private-diagnostic"))
		before := f.calls
		if errors.Is(tc.cause, store.ErrApprovalBindingMismatch) || errors.Is(tc.cause, store.ErrApprovalAlreadyDecided) ||
			errors.Is(tc.cause, store.ErrApprovalExpired) || errors.Is(tc.cause, store.ErrApprovalPreconditionFailed) ||
			errors.Is(tc.cause, store.ErrInvalidApprovalData) {
			checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", approvalTestPath+"/approve", "reviewer", approvalTestDecision), tc.status, tc.code)
		} else {
			checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", "/approvals", "developer", approvalTestBody, "private-key"), tc.status, tc.code)
		}
		if f.calls != before+1 {
			t.Fatal("审批失败时未调用 Store 或发生自动重试")
		}
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		f.err = errors.Join(store.ErrApprovalCommitUnknown, err)
		before := f.calls
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", approvalTestPath+"/reject", "reviewer", approvalTestDecision), 500, codeApprovalCommitUnknown)
		if f.calls != before+1 {
			t.Fatal("决定提交未知时未调用 Store 或发生自动重试")
		}
		if failure := approvalFailureFor(store.ErrApprovalCommitUnknown, err); failure.status != 500 || failure.code != codeApprovalCommitUnknown {
			t.Fatal("提交未知被请求超时或取消覆盖")
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("错误日志泄露")
	}
}

func TestApprovalSlowBody(t *testing.T) {
	h, _ := approvalHTTPHandler(t, &approvalRecorder{}, 250*time.Millisecond)
	server := httptest.NewServer(h)
	defer server.Close()
	conn, reader := dialRequest(t, server, "POST /approvals HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer developer\r\nContent-Type: application/json\r\nIdempotency-Key: private-key\r\nContent-Length: 100\r\n\r\n{")
	defer conn.Close()
	if conn.SetDeadline(time.Now().Add(3*time.Second)) != nil {
		t.Fatal("设置测试期限失败")
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal("慢请求未在预算内响应")
	}
	defer resp.Body.Close()
	var v errorResponse
	if json.NewDecoder(resp.Body).Decode(&v) != nil || resp.StatusCode != 504 || v.Error.Code != codeRequestTimeout {
		t.Fatal("慢请求未按持久化预算超时")
	}
}
