package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

const (
	reconcileTestID   = "run_00000000-0000-4000-a000-000000000001"
	reconcileTestPath = "/runs/" + reconcileTestID + "/reconcile"
)

func reconcileHTTPFixture(t *testing.T, budget time.Duration) (http.Handler, *fakeConversationStore, *lockedBuffer) {
	t.Helper()
	f := newFakeConversationStore()
	login := loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		return auth.LoginResult{}, auth.ErrInvalidCredentials
	})
	// 认证仅接受测试指定的身份；伪造的上下文、请求头和其他凭证都不能改变团队。
	identity := identityServiceFunc(func(ctx context.Context, token string) (auth.CurrentIdentity, error) {
		// 用相同的认证错误包装局部故障和整请求到期，避免只按错误链判断超时。
		switch token {
		case "local-timeout":
			return auth.CurrentIdentity{}, errors.Join(auth.ErrIdentityOperation, context.DeadlineExceeded)
		case "local-cancel":
			return auth.CurrentIdentity{}, errors.Join(auth.ErrIdentityOperation, context.Canceled)
		case "wait-timeout":
			<-ctx.Done()
			return auth.CurrentIdentity{}, errors.Join(auth.ErrIdentityOperation, ctx.Err())
		}
		role, ok := map[string]store.MembershipRole{
			"developer": store.RoleDeveloper, "viewer": store.RoleViewer, "maintainer": store.RoleMaintainer, "admin": store.RoleAdmin,
		}[token]
		if !ok {
			return auth.CurrentIdentity{}, auth.ErrUnauthenticated
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("认证没有请求预算")
		}
		return auth.CurrentIdentity{UserID: token, Membership: store.Membership{TenantID: "team", Role: role}}, nil
	})
	// 故意不装配模型，确保核对不经过创建 Run 或审批恢复入口。
	logger, logs := capturedLogger()
	cfg := handlerTestConfig(time.Minute)
	cfg.PersistenceTimeout = budget
	h, err := NewAuthenticationHandler(login, identity, f, &fakeTeamMemberStore{}, &fakeApprovalStore{}, &fakeApprovalDecisionRunner{}, nil, logger, cfg)
	if err != nil {
		t.Fatal("核对入口装配失败")
	}
	t.Cleanup(func() {
		if strings.Contains(logs.String(), "private-") || f.startCount()+f.finishCount()+f.failCount() != 0 {
			t.Error("核对泄露敏感数据或调用了普通 Run 写入")
		}
	})
	return h, f, logs
}

func TestReconcileIssueRunHTTP(t *testing.T) {
	t.Run("gate", testReconciliationGate)
	t.Run("auth_timeout", testReconciliationAuthTimeout)
	t.Run("strict_input", testReconciliationInput)
	t.Run("projection", testReconciliationProjection)
	t.Run("errors", testReconciliationErrors)
	t.Run("cancellation", testReconciliationCancellation)
	t.Run("late_result", testReconciliationLateResult)
	t.Run("slow_body", testReconciliationSlowBody)
}

func testReconciliationAuthTimeout(t *testing.T) {
	h, f, logs := reconcileHTTPFixture(t, 150*time.Millisecond)
	// 认证局部故障返回 500，只有核对请求本身到期才返回 504。
	for _, token := range []string{"local-timeout", "local-cancel"} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath, token, "{}"), 500, codeInternalError)
	}
	checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath, "wait-timeout", "{}"), 504, codeRequestTimeout)
	if len(f.queries()) != 0 || strings.Contains(logs.String(), reconcileTestID) {
		t.Fatal("认证失败后仍访问 Store 或记录未确认的 Run ID")
	}
	// 相同的局部超时在旧详情入口仍沿用原认证映射。
	checkApprovalHTTPError(t, approvalHTTPCall(h, "GET", "/runs/"+reconcileTestID, "local-timeout", ""), 504, codeRequestTimeout)
}

func testReconciliationGate(t *testing.T) {
	h, f, logs := reconcileHTTPFixture(t, time.Second)
	// 核对的 UUID 限制不能改变旧详情路径；非法路径在认证前就应被拒绝。
	for _, path := range []string{"/runs//reconcile", "/runs/legacy/reconcile", reconcileTestPath + "/",
		reconcileTestPath + "/more", strings.Replace(reconcileTestPath, "-4", "-5", 1),
		strings.Replace(reconcileTestPath, "-a", "-c", 1), strings.Replace(reconcileTestPath, "-a", "-A", 1),
		"/runs/%00/reconcile", "/runs/%ff/reconcile"} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", path, "", "{}", ""), 404, codeNotFound)
	}
	if route, id := routeForPath("/runs/legacy"); route != routeRun || id != "legacy" {
		t.Fatal("核对改变了旧 Run 详情路由")
	}
	if doRequest(t, "POST", reconcileTestPath).Code != 404 {
		t.Fatal("裸组件开放了核对入口")
	}
	// 伪造可信上下文也必须先校验方法、凭证和角色，不能读取正文或记录未确认的 Run ID。
	ctx, err := auth.WithIdentity(t.Context(), httpTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, token, code string
		status              int
	}{
		{"GET", "", codeMethodNotAllowed, 405}, {"POST", "", codeUnauthenticated, 401},
		{"POST", "private-mcp", codeUnauthenticated, 401}, {"POST", "viewer", codePermissionDenied, 403},
	} {
		body := &gateUnreadBody{}
		req := httptest.NewRequestWithContext(ctx, tc.method, reconcileTestPath, body)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		checkApprovalHTTPError(t, rec, tc.status, tc.code)
		if body.reads != 0 || tc.status == 405 && rec.Header().Get("Allow") != "POST" {
			t.Fatal("门禁提前读取正文或未声明允许的方法")
		}
	}
	if len(f.queries()) != 0 || strings.Contains(logs.String(), reconcileTestID) {
		t.Fatal("门禁失败仍访问 Store 或记录原路径")
	}
}

func testReconciliationInput(t *testing.T) {
	h, f, logs := reconcileHTTPFixture(t, time.Second)
	// 不允许申请键、强制关闭、重试参数或第二个 JSON 值，空键也视为提供了键。
	for _, raw := range []string{"", "null", "[]", "{} {}", `{"force":true}`, `{"retry":false}`,
		`{"tenant_id":"private-team"}`, `{"a":0,"a":1}`, `{"run_id":"x"}`, "{\xff}"} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath, "developer", raw), 400, codeInvalidRequest)
	}
	for _, keys := range [][]string{{""}, {"private-key"}, {"a", "a"}} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath, "developer", "{}", keys...), 400, codeInvalidRequest)
	}
	for _, suffix := range []string{"?", "?retry=true"} {
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath+suffix, "developer", "{}"), 400, codeInvalidRequest)
	}
	// 首个媒体类型合法也要拒绝重复头，超过 16 KiB 必须在进入 Store 前被拦截。
	for _, values := range [][]string{nil, {"text/plain"}, {"application/json", "application/json"}} {
		req := httptest.NewRequest("POST", reconcileTestPath, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer developer")
		req.Header["Content-Type"] = values
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		checkApprovalHTTPError(t, rec, 415, codeUnsupportedMedia)
	}
	checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath, "developer", "{}"+strings.Repeat(" ", maxRequestBodyBytes-1)), 413, codeRequestTooLarge)
	if len(f.queries()) != 0 || strings.Contains(logs.String(), reconcileTestID) {
		t.Fatal("非法输入访问 Store 或记录路径参数")
	}
}

func testReconciliationProjection(t *testing.T) {
	for _, result := range []store.ReconcileIssueRunResult{
		{RunID: reconcileTestID, Status: store.RunStatusPendingVerification},
		{RunID: reconcileTestID, Status: store.RunStatusSucceeded},
		{RunID: reconcileTestID, Status: store.RunStatusFailed, ErrorCode: "APPROVAL_EXPIRED"},
		{RunID: reconcileTestID, Status: store.RunStatusFailed, ErrorCode: "ISSUE_WRITE_NOT_COMMITTED", Changed: true},
	} {
		t.Run(string(result.Status)+result.ErrorCode, func(t *testing.T) {
			h, f, logs := reconcileHTTPFixture(t, time.Second)
			f.reconcile = func(context.Context, string, string, string) (store.ReconcileIssueRunResult, error) {
				return result, nil
			}
			for i, user := range []string{"developer", "maintainer", "admin"} {
				// 在正文上限测试空对象，额外身份头不能替代认证身份。
				start := time.Now()
				req := httptest.NewRequest("POST", reconcileTestPath, strings.NewReader("{}"+strings.Repeat(" ", maxRequestBodyBytes-2)))
				req.Header.Set("Authorization", "Bearer "+user)
				req.Header.Set("X-Tenant-ID", "private-team")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				id := rec.Header().Get(requestIDHeader)
				want := map[string]any{"request_id": id, "run_id": reconcileTestID, "changed": result.Changed, "status": string(result.Status)}
				if result.ErrorCode != "" {
					want["error_code"] = result.ErrorCode
				}
				var got map[string]any
				decode(t, rec, &got)
				if rec.Code != 200 || id == "" || !reflect.DeepEqual(got, want) || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("核对响应字段或缓存策略不符")
				}
				// 每次只核对一次，复用持久化预算和请求 ID，不另查详情或记录第二条日志。
				calls, lines := f.queries(), logLines(t, logs)
				if len(calls) != i+1 || len(lines) != i+1 || lines[i]["request_id"] != id || lines[i]["run_id"] != reconcileTestID {
					t.Fatal("核对次数或日志关联不符")
				}
				deadline, ok := calls[i].ctx.Deadline()
				if !ok || deadline.Before(start.Add(time.Second)) || deadline.After(time.Now().Add(time.Second)) ||
					calls[i].method != "reconcile" || calls[i].id != reconcileTestID || calls[i].tenant != "team" || calls[i].user != user {
					t.Fatal("核对使用了错误身份、Run 或预算")
				}
			}
		})
	}
}

func testReconciliationErrors(t *testing.T) {
	h, f, logs := reconcileHTTPFixture(t, time.Second)
	// 局部取消不能冒充客户端断开；锁后撤权和无权查看的资源须使用不同错误。
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrTeamMemberOperatorUnauthenticated, 401, codeUnauthenticated},
		{store.ErrTeamMemberTenantAccessDenied, 403, codeTenantAccessDenied},
		{store.ErrTeamMemberPermissionDenied, 403, codePermissionDenied},
		{store.ErrRunNotFound, 404, codeRunNotFound}, {store.ErrRunNotReconcilable, 409, codeRunNotReconcilable},
		{store.ErrInvalidApprovalData, 500, codeInternalError}, {store.ErrApprovalResumeState, 500, codeInternalError},
		{context.Canceled, 500, codeInternalError}, {context.DeadlineExceeded, 500, codeInternalError},
		{errors.Join(store.ErrRunCommitUnknown, context.DeadlineExceeded), 500, codeRunCommitUnknown},
	} {
		// 即使故障替身返回暂定值，也不能回显 changed 或未经归属确认的 ID。
		f.reconcile = func(context.Context, string, string, string) (store.ReconcileIssueRunResult, error) {
			return store.ReconcileIssueRunResult{Changed: true}, errors.Join(tc.err, errors.New("private-dsn"))
		}
		rec := approvalHTTPCall(h, "POST", reconcileTestPath, "developer", "{}")
		checkApprovalHTTPError(t, rec, tc.status, tc.code)
		if strings.Contains(rec.Body.String(), "changed") || strings.Contains(logs.String(), reconcileTestID) {
			t.Fatal("错误暴露了未确认的结果")
		}
	}
}

func testReconciliationCancellation(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		// 等整请求确实到期后再返回，检查提交未知比整请求超时优先。
		h, f, _ := reconcileHTTPFixture(t, 150*time.Millisecond)
		cause, status, code := context.DeadlineExceeded, 504, codeRequestTimeout
		if unknown {
			cause, status, code = errors.Join(store.ErrRunCommitUnknown, cause), 500, codeRunCommitUnknown
		}
		f.reconcile = func(ctx context.Context, _, _, _ string) (store.ReconcileIssueRunResult, error) {
			<-ctx.Done()
			return store.ReconcileIssueRunResult{}, cause
		}
		checkApprovalHTTPError(t, approvalHTTPCall(h, "POST", reconcileTestPath, "developer", "{}"), status, code)
		if len(f.queries()) != 1 {
			t.Fatal("未在核对期间触发超时")
		}

		// 客户端在 Store 调用期间断开时，日志保留分类但响应状态必须仍为零。
		h, f, logs := reconcileHTTPFixture(t, time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		f.reconcile = func(context.Context, string, string, string) (store.ReconcileIssueRunResult, error) {
			cancel()
			return store.ReconcileIssueRunResult{}, cause
		}
		req := httptest.NewRequestWithContext(ctx, "POST", reconcileTestPath, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer developer")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		cancel()
		if !unknown {
			code = codeRequestCanceled
		}
		lines := logLines(t, logs)
		if rec.Body.Len() != 0 || len(lines) != 1 || lines[0]["status"] != float64(0) || lines[0]["code"] != code {
			t.Fatal("断开后仍写响应或丢失错误分类")
		}
	}
}

func testReconciliationLateResult(t *testing.T) {
	for _, result := range []store.ReconcileIssueRunResult{
		{RunID: reconcileTestID, Status: store.RunStatusPendingVerification},
		{RunID: reconcileTestID, Status: store.RunStatusFailed, ErrorCode: "ISSUE_WRITE_NOT_COMMITTED", Changed: true},
	} {
		// 模拟 Store 已拿到结论，但返回给 HTTP 层时整请求恰好到期。
		h, f, _ := reconcileHTTPFixture(t, 150*time.Millisecond)
		f.reconcile = func(ctx context.Context, _, _, _ string) (store.ReconcileIssueRunResult, error) {
			<-ctx.Done()
			return result, nil
		}
		rec := approvalHTTPCall(h, "POST", reconcileTestPath, "developer", "{}")
		if len(f.queries()) != 1 {
			t.Fatal("未在核对期间触发超时")
		}
		// 迟到的只读结果必须丢弃，但已明确提交的收尾不能被超时覆盖。
		if !result.Changed {
			checkApprovalHTTPError(t, rec, 504, codeRequestTimeout)
			if strings.Contains(rec.Body.String(), "changed") {
				t.Fatal("超时响应泄露了只读结果")
			}
			continue
		}
		var got reconcileIssueRunResponse
		decode(t, rec, &got)
		if rec.Code != 200 || !got.Changed || got.RunID != result.RunID || got.Status != string(result.Status) || got.ErrorCode != result.ErrorCode {
			t.Fatal("请求到期覆盖了已明确提交的核对结果")
		}
	}
}

func testReconciliationSlowBody(t *testing.T) {
	h, f, _ := reconcileHTTPFixture(t, 250*time.Millisecond)
	server := httptest.NewServer(h)
	defer server.Close()
	conn, reader := dialRequest(t, server, "POST "+reconcileTestPath+" HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer developer\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
	defer conn.Close()
	if conn.SetDeadline(time.Now().Add(3*time.Second)) != nil {
		t.Fatal("设置连接期限失败")
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal("慢正文未收到响应")
	}
	defer resp.Body.Close()
	var v errorResponse
	if resp.StatusCode != 504 || json.NewDecoder(resp.Body).Decode(&v) != nil || v.Error.Code != codeRequestTimeout || len(f.queries()) != 0 {
		t.Fatal("慢正文未在核对前超时")
	}
}
