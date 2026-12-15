package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/tool"
)

func TestMCPRecoveryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 使用虚拟时间，避免用真实调度延迟猜测是否进入等待。
		short, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer stop()
		start := time.Now()
		if waitForRecovery(short) || time.Since(start) != 0 {
			t.Fatal("剩余时间等于等待时间时不应等待或重建")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan bool, 1)
		go func() { done <- waitForRecovery(ctx) }()
		synctest.Wait()
		cancel()
		if <-done || time.Since(start) != 0 {
			t.Fatal("等待未立即响应取消")
		}
		valid, finish := context.WithTimeout(t.Context(), time.Second)
		defer finish()
		if !waitForRecovery(valid) || time.Since(start) != 100*time.Millisecond {
			t.Fatal("重建间隔不符")
		}
	})
}

func TestMCPRecoveryDialRefused(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://" + l.Addr().String() + "/mcp"
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(endpoint, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 拒绝发生在 HTTP 到达之前，直接统计拨号结果。
	var refused atomic.Int32
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		ConnectDone: func(_, _ string, err error) {
			if !errors.Is(err, syscall.ECONNREFUSED) {
				t.Error("未观察到预期的连接拒绝")
				return
			}
			refused.Add(1)
		},
	})
	_, err = c.CallGetIssue(ctx, "team", "synthetic", time.Now().Add(time.Minute), []byte(issueArgs))
	if !errors.Is(err, ErrRemoteCall) || refused.Load() != 2 {
		t.Fatalf("拨号拒绝次数=%d，错误=%v", refused.Load(), err)
	}
}

func TestMCPRecoveryWire(t *testing.T) {
	const discover = "server/discover"
	const list = discover + ",tools/list"
	const call = list + ",tools/call"
	const legacy = discover + ",initialize,notifications/initialized"
	const legacyList = legacy + ",tools/list,DELETE"
	const legacyCall = legacy + ",tools/list,tools/call,DELETE"
	for _, tc := range []struct {
		name, methods string
		want          error
	}{
		{"no-tools", discover, ErrToolCatalog},
		{"no-common", discover, ErrRemoteCall},
		{"route-404", discover, ErrRemoteCall},
		{"list-truncate", list + "," + call, nil},
		{"list-twice", list + "," + list, ErrRemoteCall},
		{"retry-no-tools", list + "," + discover, ErrToolCatalog},
		{"retry-missing", list + "," + list, ErrToolCatalog},
		{"retry-schema", list + "," + list, ErrToolCatalog},
		{"truncated-401", discover, ErrRemoteCall},
		{"truncated-403", discover, ErrRemoteCall},
		{"truncated-429", discover, ErrRemoteCall},
		{"truncated-502", discover, ErrRemoteCall},
		{"call-rpc", call, ErrRemoteCall},
		{"call-404", call, ErrRemoteCall},
		{"call-500", call, ErrRemoteCall},
		{"call-truncate", call, ErrCallOutcomeUnknown},
		{"call-malformed", call, ErrInvalidRemoteResult},
		{"call-limit", call, ErrInvalidRemoteResult},
		{"call-mismatch", call, ErrInvalidRemoteResult},
		{"call-flag-false", call, nil},
		{"call-flag-true", call, auth.ErrPermissionDenied},
		{"call-flag-null", call, ErrInvalidRemoteResult},
		{"call-flag-string", call, ErrInvalidRemoteResult},
		{"call-flag-case", call, ErrInvalidRemoteResult},
		{"legacy-notify-204", legacyCall, nil},
		{"legacy-notify-401", legacy, auth.ErrUnauthenticated},
		{"legacy-notify-403", legacy, auth.ErrTenantAccessDenied},
		{"legacy-notify-500", legacy, ErrRemoteInternal},
		{"legacy-notify-protocol", legacy, ErrRemoteCall},
		{"legacy-notify-truncated", legacy, ErrRemoteCall},
		{"legacy-delete-401", legacyCall, nil},
		{"legacy-no-tools", legacy + ",DELETE", ErrToolCatalog},
		{"legacy-no-tools-expire", legacy + ",DELETE", ErrExpiredCredential},
		{"legacy-list-404", legacyList, ErrRemoteCall},
		{"legacy-list-404-close", legacyList, ErrRemoteCall},
		{"legacy-list-error-close", legacyList, ErrRemoteCall},
		{"legacy-close", legacyCall, nil},
		{"legacy-close-expire", legacyCall, ErrExpiredCredential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var methods []string
			var lists int
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var msg struct {
					Method string
					ID     json.RawMessage
				}
				if r.Method == http.MethodDelete {
					msg.Method = "DELETE"
				} else if json.NewDecoder(r.Body).Decode(&msg) != nil {
					t.Error("协议请求解析失败")
					return
				}
				mu.Lock()
				methods = append(methods, msg.Method)
				if msg.Method == "tools/list" {
					lists++
				}
				n := lists
				mu.Unlock()
				writeRecoveryReply(t, w, r, tc.name, msg.Method, msg.ID, n)
			}))
			defer s.Close()
			c, err := NewClient(s.URL+"/mcp", 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			lifetime := time.Minute
			if strings.HasSuffix(tc.name, "-expire") {
				lifetime = 500 * time.Millisecond
			}
			got, err := c.CallGetIssue(t.Context(), "team", "synthetic", time.Now().Add(lifetime), []byte(issueArgs))
			mu.Lock()
			actual := strings.Join(methods, ",")
			mu.Unlock()
			if actual != tc.methods || !errors.Is(err, tc.want) || err == nil && string(got.Output) != notFound || err != nil && len(got.Output) > 0 {
				t.Fatalf("序列=%s 错误=%v，期望=%s %v", actual, err, tc.methods, tc.want)
			}
		})
	}
}

// 只注入受控回环响应，协商、发包、错误解码和清理均走生产客户端与锁定的 SDK。
func writeRecoveryReply(t *testing.T, w http.ResponseWriter, r *http.Request, name, method string, id json.RawMessage, lists int) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	result := func(data string) { fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, data) }
	refuse := func(status int) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"fixture"}}`, id)
	}
	truncate := func(status int) {
		w.Header().Set("Content-Length", "512")
		w.WriteHeader(status)
		io.WriteString(w, "{")
	}
	entryError := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"code":%q,"message":"fixture"}}`, code)
	}
	switch method {
	case "server/discover":
		switch {
		case strings.HasPrefix(name, "legacy-"):
			result(`{"supportedVersions":["2025-11-25"],"capabilities":{"tools":{}}}`)
		case name == "no-tools" || name == "retry-no-tools" && lists > 0:
			result(`{"supportedVersions":["2026-07-28"],"capabilities":{}}`)
		case name == "no-common":
			result(`{"supportedVersions":["1900-01-01"],"capabilities":{"tools":{}}}`)
		case name == "route-404":
			refuse(404)
		case strings.HasPrefix(name, "truncated-"):
			truncate(map[string]int{"truncated-401": 401, "truncated-403": 403, "truncated-429": 429, "truncated-502": 502}[name])
		default:
			result(`{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{}}}`)
		}
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "fixture")
		caps := `{"tools":{}}`
		if strings.HasPrefix(name, "legacy-no-tools") {
			caps = `{}`
		}
		result(`{"protocolVersion":"2025-11-25","capabilities":` + caps + `,"serverInfo":{"name":"fixture","version":"1"}}`)
	case "notifications/initialized":
		switch name {
		case "legacy-notify-204":
			w.WriteHeader(204)
		case "legacy-notify-401":
			entryError(401, "UNAUTHENTICATED")
		case "legacy-notify-403":
			entryError(403, "TENANT_ACCESS_DENIED")
		case "legacy-notify-500":
			entryError(500, "INTERNAL_ERROR")
		case "legacy-notify-protocol":
			entryError(403, "MCP_PROTOCOL_ERROR")
		case "legacy-notify-truncated":
			truncate(401)
		default:
			w.WriteHeader(202)
		}
	case "tools/list":
		// 旧会话只拒绝首次列目录。若 DELETE 断连污染主错误，第二次会错误地成功。
		switch {
		case lists == 1 && strings.HasPrefix(name, "legacy-list-404"):
			refuse(404)
		case lists == 1 && name == "legacy-list-error-close":
			refuse(200)
		case name == "list-twice" || lists == 1 && (name == "list-truncate" || strings.HasPrefix(name, "retry-")):
			truncate(200)
		case name == "retry-missing":
			result(`{"tools":[]}`)
		case name == "retry-schema":
			result(`{"tools":[{"name":"get_issue","inputSchema":{"type":"object"}}]}`)
		default:
			result(`{"tools":[{"name":"get_issue","inputSchema":` + string(tool.GetIssueInputSchema()) + `}]}`)
		}
	case "tools/call":
		switch name {
		case "call-rpc":
			refuse(200)
		case "call-404":
			refuse(404)
		case "call-500":
			refuse(500)
		case "call-truncate":
			truncate(200)
		case "call-malformed":
			io.WriteString(w, "{")
		case "call-limit":
			io.WriteString(w, strings.Repeat(" ", maxResponseBodyBytes+1))
		case "call-mismatch":
			result(fmt.Sprintf(`{"content":[{"type":"text","text":%q}],"structuredContent":{"found":true}}`, notFound))
		case "call-flag-true":
			result(fmt.Sprintf(`{"isError":true,"content":[{"type":"text","text":%q}]}`, `{"error":{"code":"PERMISSION_DENIED","message":"fixture"}}`))
		case "call-flag-false", "call-flag-null", "call-flag-string", "call-flag-case":
			// 业务内容始终是合法的未命中；只有结果状态不同，不能由 SDK 零值决定成功。
			flag := map[string]string{
				"call-flag-false":  `"isError":false,"_meta":{"fixture":true}`,
				"call-flag-null":   `"isError":null`,
				"call-flag-string": `"isError":"false"`,
				"call-flag-case":   `"isError":false,"IsError":true`,
			}[name]
			result(fmt.Sprintf(`{%s,"content":[{"type":"text","text":%q}]}`, flag, notFound))
		default:
			result(fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, notFound))
		}
	case "DELETE":
		switch {
		case name == "legacy-delete-401":
			entryError(401, "UNAUTHENTICATED")
		case strings.HasSuffix(name, "-expire"):
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				t.Error("清理未跟随凭证期限取消")
			}
		case strings.HasSuffix(name, "-close"):
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error("清理断连注入失败")
				return
			}
			_ = conn.Close()
		default:
			w.WriteHeader(204)
		}
	default:
		t.Error("意外协议请求")
	}
}
