package mcpserver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type identityStoreFunc func(context.Context, string, string) (store.UserIdentity, error)

func (f identityStoreFunc) GetUserIdentity(ctx context.Context, user, tenant string) (store.UserIdentity, error) {
	return f(ctx, user, tenant)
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
