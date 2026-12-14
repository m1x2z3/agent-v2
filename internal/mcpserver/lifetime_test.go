package mcpserver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type identityStoreFunc func(context.Context, string, string) (store.UserIdentity, error)

func (f identityStoreFunc) GetUserIdentity(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
	return f(ctx, user, tenant)
}

func TestMCPCredentialLifetime(t *testing.T) {
	// 使用虚拟时间，避免依赖机器负载或 JWT 秒级时间戳的取整位置。
	for _, version := range []string{"2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := testMCPManager(t)
				token, err := manager.Sign("user", "team", 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				claims, err := manager.Verify(token)
				if err != nil {
					t.Fatal(err)
				}
				observed := make(chan time.Time, 1)
				reader, err := issue.NewReader(issueStoreFunc(func(ctx context.Context, _, _ string) (store.Issue, error) {
					deadline, _ := ctx.Deadline()
					observed <- deadline
					<-ctx.Done()
					return *validTestIssue(), nil
				}), fakeAccess(true), time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				identity := testIdentity(t, fakeIdentityStore{})
				h, err := newHandlerWithLimits(identity, tool.NewExecutor(nil, identity, reader, nil, nil), 20*time.Millisecond, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				rec := &deadlineWriter{ResponseRecorder: *httptest.NewRecorder()}
				h.ServeHTTP(rec, mcpToolRequest(t, t.Context(), version, token, "ISSUE-001"))
				synctest.Wait()
				if len(observed) != 1 || !(<-observed).Equal(claims.ExpiresAt) || !rec.writeDeadline.Equal(claims.ExpiresAt) ||
					!rec.readDeadline.Before(rec.writeDeadline) || rec.Body.Len() != 0 || time.Now().Before(claims.ExpiresAt) {
					t.Fatal("工具或连接未按凭证期限停止，或交付了过期结果")
				}
			})
		})
	}
	t.Run("authentication", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			token, err := testMCPManager(t).Sign("user", "team", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			entered := false
			identity := testIdentity(t, identityStoreFunc(func(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
				entered = true
				time.Sleep(2 * time.Second)
				return fakeIdentityStore{}.GetUserIdentity(ctx, user, tenant)
			}))
			rec := httptest.NewRecorder()
			authenticator, err := NewBearerAuth(identity)
			if err != nil {
				t.Fatal(err)
			}
			authenticator.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("凭证过期后进入 SDK") })).ServeHTTP(rec, mcpToolRequest(t, t.Context(), "2026-07-28", token, "ISSUE-001"))
			if !entered || rec.Code != 401 {
				t.Fatal("查库期间凭证到期未拒绝")
			}
		})
	})
	t.Run("buffered", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx, cancel := tightenRequestLifetime(t.Context(), rec, time.Now().Add(time.Second))
			defer cancel()
			withSafeProtocolResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
				<-r.Context().Done()
			})).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "POST", "/mcp", nil))
			if rec.Body.Len() != 0 {
				t.Fatal("交付了缓冲区内的过期结果")
			}
		})
	})
}

type issueStoreFunc func(context.Context, string, string) (store.Issue, error)

func (f issueStoreFunc) GetIssue(ctx context.Context, tenant, id string) (store.Issue, error) {
	return f(ctx, tenant, id)
}

func TestMCPRequestCancellationAndDeadlineReachTool(t *testing.T) {
	for _, version := range []string{"2025-11-25", "2026-07-28"} {
		for _, mode := range []string{"cancel", "deadline"} {
			t.Run(version+"/"+mode, func(t *testing.T) {
				entered := make(chan context.Context, 1)
				exited := make(chan error, 1)
				release := make(chan struct{})
				defer close(release)
				reader, err := issue.NewReader(issueStoreFunc(func(ctx context.Context, _, _ string) (store.Issue, error) {
					entered <- ctx
					select {
					case <-ctx.Done():
						exited <- ctx.Err()
						return store.Issue{}, ctx.Err()
					case <-release:
						return store.Issue{}, errors.New("test cleanup")
					}
				}), fakeAccess(true), time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				identity := testIdentity(t, fakeIdentityStore{})
				handler, err := newHandler(identity, tool.NewExecutor(nil, identity, reader, nil, nil), time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				if mode == "deadline" {
					cancel()
					ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
				}
				defer cancel()
				req := mcpToolRequest(t, ctx, version, mustSign(t, testMCPManager(t)), "ISSUE-001")
				done := make(chan struct{})
				rec := httptest.NewRecorder()
				go func() {
					defer close(done)
					handler.ServeHTTP(rec, req)
				}()
				select {
				case toolCtx := <-entered:
					deadline, ok := toolCtx.Deadline()
					if !ok || time.Until(deadline) > time.Minute {
						t.Error("tool did not inherit bounded request deadline")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("tool was not entered")
				}
				want := context.DeadlineExceeded
				if mode == "cancel" {
					want = context.Canceled
					cancel()
				}
				select {
				case got := <-exited:
					if !errors.Is(got, want) {
						t.Errorf("tool exit=%v, want %v", got, want)
					}
				case <-time.After(2 * time.Second):
					t.Error("HTTP lifecycle did not reach the tool")
				}
				// 失败也释放阻塞依赖，保证测试不会留下 SDK goroutine。
				cancel()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("handler failed to finish")
				}
			})
		}
	}
}

func TestMCPExecutorIdentityDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 入口认证正常，只让执行前复查超时；模拟依赖忽略取消并返回有效身份。
		recheck := testIdentity(t, identityStoreFunc(func(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
			<-ctx.Done()
			return fakeIdentityStore{}.GetUserIdentity(ctx, user, tenant)
		}))
		reader, err := issue.NewReader(issueStoreFunc(func(context.Context, string, string) (store.Issue, error) {
			t.Error("身份复查超时后仍执行工单查询")
			return store.Issue{}, store.ErrIssueNotFound
		}), fakeAccess(true), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		h, err := NewHandler(testIdentity(t, fakeIdentityStore{}), tool.NewExecutor(nil, recheck, reader, nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		token := mustSign(t, testMCPManager(t))
		h.ServeHTTP(rec, mcpToolRequest(t, t.Context(), "2026-07-28", token, "ISSUE-001"))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), codeIdentityCheckFailed) {
			t.Fatalf("执行前复查超时未映射为 MCP 身份故障，HTTP 状态=%d", rec.Code)
		}
	})
}

func TestMCPBudgetIncludesAuthentication(t *testing.T) {
	entered := make(chan context.Context, 1)
	identity := testIdentity(t, identityStoreFunc(func(ctx context.Context, _, _ string) (store.UserIdentity, error) {
		entered <- ctx
		<-ctx.Done()
		return store.UserIdentity{}, ctx.Err()
	}))
	handler, err := newHandler(identity, testExecutor(t, store.RoleDeveloper, validTestIssue(), true), 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	rec := &deadlineWriter{}
	req := mcpToolRequest(t, t.Context(), "2025-11-25", mustSign(t, testMCPManager(t)), "ISSUE-001")
	handler.ServeHTTP(rec, req)
	if rec.Code != 504 || rec.readDeadline.IsZero() || rec.writeDeadline.IsZero() {
		t.Fatalf("authentication lacked total/socket budget: status=%d", rec.Code)
	}
	ctx := <-entered
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("authentication query did not expire with the request")
	}
}

func TestMCPBodyDeadlineAlsoCoversUnauthenticatedRequests(t *testing.T) {
	for _, authenticated := range []bool{false, true} {
		t.Run(map[bool]string{false: "unauthenticated", true: "authenticated"}[authenticated], func(t *testing.T) {
			handler, err := newHandler(testIdentity(t, fakeIdentityStore{}), testExecutor(t, store.RoleDeveloper, validTestIssue(), true), 100*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(handler)
			defer server.Close()
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			header := "POST /mcp HTTP/1.1\r\nHost: " + server.Listener.Addr().String() + "\r\nContent-Length: 1\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"
			if authenticated {
				header += "Authorization: Bearer " + mustSign(t, testMCPManager(t)) + "\r\n"
			}
			// 只发送完整请求头，正文永远不发送；读写 deadline 必须结束此连接。
			if _, err := io.WriteString(conn, header+"\r\n"); err != nil {
				t.Fatal(err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(conn)
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatal("slow request body outlived server budget")
			}
		})
	}
}
