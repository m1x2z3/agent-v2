package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

func TestAuthenticationCancellationAndRequestIDFailure(t *testing.T) {
	for _, path := range []string{"/auth/login", "/auth/me"} {
		for _, mode := range []string{"cancel", "deadline", "request-id"} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var logs bytes.Buffer
				calls := 0
				h := &Handler{
					config: HandlerConfig{PersistenceTimeout: authRequestTimeout},
					logger: slog.New(slog.NewJSONHandler(&logs, nil)),
					newRequestID: func() (string, error) {
						if mode == "request-id" {
							return "", errors.New("private-random-error")
						}
						return "test-id", nil
					},
				}
				afterCall := func(ctx context.Context) error {
					calls++
					if mode == "cancel" {
						cancel()
						return nil
					}
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) > authRequestTimeout {
						t.Error("缺少有界预算")
					}
					return context.DeadlineExceeded
				}
				h.login = loginServiceFunc(func(ctx context.Context, _ auth.LoginInput) (auth.LoginResult, error) {
					err := afterCall(ctx)
					return auth.LoginResult{AccessToken: "private-token"}, err
				})
				h.identity = identityServiceFunc(func(ctx context.Context, _ string) (auth.CurrentIdentity, error) {
					err := afterCall(ctx)
					return auth.CurrentIdentity{UserID: "private-user"}, err
				})
				method, body := "GET", ""
				if path == "/auth/login" {
					method, body = "POST", `{"username":"tester","password":"synthetic-password-123"}`
				}
				req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer synthetic")
				rec := httptest.NewRecorder()
				h.serveRestrictedHTTP(rec, req)
				switch mode {
				case "cancel":
					if rec.Body.Len() != 0 || !strings.Contains(logs.String(), `"status":0`) {
						t.Fatal("取消后写出了成功身份")
					}
				case "deadline":
					if rec.Code != 504 {
						t.Fatal("超时未转换为 504")
					}
				case "request-id":
					if rec.Code != 500 || calls != 0 {
						t.Fatal("ID 故障仍调用服务")
					}
				}
				if strings.Contains(rec.Body.String()+logs.String(), "private-") {
					t.Fatal("失败泄露敏感数据")
				}
			})
		}
	}
}

func TestAuthenticationIdentityContext(t *testing.T) {
	identity := auth.CurrentIdentity{UserID: "trusted", Username: "tester", Membership: store.Membership{TenantID: "team", Role: store.RoleViewer}}
	ctx := context.WithValue(t.Context(), authenticatedIdentityKey{}, identity)
	if got, ok := identityFromContext(ctx); !ok || got != identity {
		t.Fatal("私有身份未传递")
	}
	rec := httptest.NewRecorder()
	scope := &requestScope{ctx: t.Context(), recorder: &statusRecorder{ResponseWriter: rec}, state: &requestLog{}, requestID: "id"}
	scope.writeIdentity(httptest.NewRequest("GET", "/auth/me?user_id=forged", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "forged") {
		t.Fatal("缺少可信 Context 未拒绝")
	}
	h := &Handler{config: HandlerConfig{PersistenceTimeout: authRequestTimeout}, newRequestID: func() (string, error) { return "id", nil }, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		identity: identityServiceFunc(func(context.Context, string) (auth.CurrentIdentity, error) { return identity, nil }),
	}
	forged := auth.CurrentIdentity{UserID: "forged"}
	req := httptest.NewRequest("GET", "/auth/me", nil).WithContext(context.WithValue(t.Context(), authenticatedIdentityKey{}, forged))
	req.Header.Set("Authorization", "Bearer synthetic")
	rec = httptest.NewRecorder()
	h.serveRestrictedHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "forged") || !strings.Contains(rec.Body.String(), "trusted") {
		t.Fatal("已有 Context 覆盖了认证结果")
	}
}

func TestAuthenticationJSONLimitsAndMediaType(t *testing.T) {
	calls := 0
	h, err := NewAuthenticationHandler(loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
		calls++
		return auth.LoginResult{}, nil
	}),
		identityServiceFunc(func(context.Context, string) (auth.CurrentIdentity, error) { return auth.CurrentIdentity{}, nil }), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body, contentType string
		status            int
	}{
		{`{}`, "text/plain", 415},
		{`{"Username":"tester","password":"synthetic-password-123"}`, "application/json", 400},
		{"{\"username\":\"tester\xff\",\"password\":\"synthetic-password-123\"}", "application/json", 400},
		{`{"username":"tester","password":"` + strings.Repeat("x", 16384) + `"}`, "application/json", 413},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/auth/login", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("期望状态 %d，实际 %d", tc.status, rec.Code)
		}
	}
	if calls != 0 {
		t.Fatal("非法传输仍调用服务")
	}
}

func TestAuthenticationSlowBodyAndQueryBudget(t *testing.T) {
	h, err := NewAuthenticationHandler(
		loginServiceFunc(func(context.Context, auth.LoginInput) (auth.LoginResult, error) {
			t.Error("未完成 body 进入登录")
			return auth.LoginResult{}, nil
		}),
		identityServiceFunc(func(ctx context.Context, _ string) (auth.CurrentIdentity, error) {
			<-ctx.Done()
			return auth.CurrentIdentity{UserID: "private-late-result"}, nil
		}),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	for _, tc := range []struct {
		name, wire string
		status     int
		budget     time.Duration
	}{
		{"query-body", "GET /auth/me HTTP/1.1\r\nHost: test\r\nContent-Length: 100\r\n\r\n", 400, 2 * time.Second},
		{"login-media", "POST /auth/login HTTP/1.1\r\nHost: test\r\nContent-Length: 100\r\n\r\n", 415, 2 * time.Second},
		{"login-body", "POST /auth/login HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{", 504, 8 * time.Second},
		{"query-deadline", "GET /auth/me HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer synthetic\r\n\r\n", 504, 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", strings.TrimPrefix(server.URL, "http://"), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(tc.budget)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(conn, tc.wire); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal("未在预算内收到响应")
			}
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != tc.status || bytes.Contains(data, []byte("private-late-result")) {
				t.Fatal("慢请求或超时结果错误")
			}
		})
	}
}
