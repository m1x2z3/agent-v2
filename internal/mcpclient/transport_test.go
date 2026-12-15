package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func transportRequest(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestTransportInjectsTokenAndRejectsTarget(t *testing.T) {
	var authHeader, cookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader, cookie = r.Header.Get("Authorization"), r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer srv.Close()
	transport, err := NewTransport(srv.URL+"/mcp", "mcp-token")
	if err != nil {
		t.Fatal(err)
	}
	req := transportRequest(t, srv.URL)
	req.Header.Set("Authorization", "Bearer api-token")
	req.Header.Set("Cookie", "private-cookie")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if authHeader != "Bearer mcp-token" || cookie != "" {
		t.Fatal("凭证未替换或 Cookie 被转发")
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", transport, transport), "mcp-token") {
		t.Fatal("格式化输出包含凭证")
	}

	bad, _ := http.NewRequest(http.MethodPost, srv.URL+"/other", nil)
	if _, err := transport.RoundTrip(bad); !errors.Is(err, ErrUnexpectedTarget) {
		t.Fatalf("target error = %v", err)
	}
	if _, err := transport.RoundTrip(req); !errors.Is(err, ErrTransportTerminated) {
		t.Fatalf("terminal error = %v", err)
	}
}

func TestTransportRejectsRedirectCompressionAndLimits(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mcp", http.StatusFound)
	}))
	defer redirect.Close()
	transport, _ := NewTransport(redirect.URL+"/mcp", "token")
	req := transportRequest(t, redirect.URL)
	if _, err := transport.RoundTrip(req); !errors.Is(err, ErrRedirect) {
		t.Fatalf("redirect error = %v", err)
	}

	compressed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, "x")
	}))
	defer compressed.Close()
	transport, _ = NewTransport(compressed.URL+"/mcp", "token")
	req = transportRequest(t, compressed.URL)
	if _, err := transport.RoundTrip(req); !errors.Is(err, ErrCompressedResponse) {
		t.Fatalf("compression error = %v", err)
	}

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, strings.Repeat("x", maxResponseBodyBytes+1))
	}))
	defer large.Close()
	transport, _ = NewTransport(large.URL+"/mcp", "token")
	req = transportRequest(t, large.URL)
	// 超限必须在 SDK 拿到响应之前失败，不能延迟至 SDK 读取时。
	_, err := transport.RoundTrip(req)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("body limit error = %v", err)
	}
	if _, err := transport.RoundTrip(transportRequest(t, large.URL)); !errors.Is(err, ErrTransportTerminated) {
		t.Fatalf("超限后未终止: %v", err)
	}
}

func TestNewTransportRejectsPortZero(t *testing.T) {
	if _, err := NewTransport("http://127.0.0.1:0/mcp", "token"); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("port zero error = %v", err)
	}
	if _, err := NewTransport("http://127.0.0.1:18081/other", "token"); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("path error = %v", err)
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true
	return nil
}

func TestReadResponseLimitsAndClosure(t *testing.T) {
	exact := `{}` + strings.Repeat(" ", maxResponseBodyBytes-2)
	for _, tc := range []struct {
		name   string
		size   int64
		data   string
		wantOK bool
	}{
		{"exact", maxResponseBodyBytes, exact, true},
		{"chunked-exact", -1, exact, true},
		{"declared-limit", maxResponseBodyBytes + 1, exact + " ", false},
		{"chunked-limit", -1, exact + " ", false},
		{"truncated", -1, `{"result":`, false},
		{"duplicate", -1, `{"id":1,"id":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackedBody{Reader: strings.NewReader(tc.data)}
			resp := &http.Response{StatusCode: 200, ContentLength: tc.size, Body: body, Header: http.Header{"Content-Type": {"application/json"}}}
			data, err := readResponse(resp)
			if !body.closed || (err == nil) != tc.wantOK || (tc.wantOK && string(data) != tc.data) || (!tc.wantOK && data != nil) {
				t.Fatalf("响应边界或关闭异常: %v", err)
			}
		})
	}
	// 即使中断之前已经收到合法 JSON，也不能将半途断开的响应视为成功。
	reader, writer := io.Pipe()
	go func() {
		_, _ = io.WriteString(writer, `{}`)
		_ = writer.CloseWithError(errors.New("private-read-error"))
	}()
	body := &trackedBody{Reader: reader}
	defer reader.Close()
	data, err := readResponse(&http.Response{StatusCode: 200, ContentLength: -1, Body: body, Header: http.Header{"Content-Type": {"application/json"}}})
	if !body.closed || err == nil || data != nil || strings.Contains(err.Error(), "private-read-error") {
		t.Fatal("中断响应被接受或读取错误未脱敏")
	}
}

func TestMCPParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var sent atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer s.Close()
	c, err := NewClient(s.URL+"/mcp", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, err := c.CallGetIssue(ctx, "team", "synthetic", time.Now().Add(time.Minute), []byte(issueArgs))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("父请求取消未传递: %v", err)
		}
	}
	if sent.Load() != 1 {
		t.Fatal("取消后仍然出站")
	}
}

func TestTransientTransportClassification(t *testing.T) {
	for _, err := range []error{
		&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
		io.ErrUnexpectedEOF,
	} {
		if !errors.Is(classifyTransportError(err), ErrTransientTransport) {
			t.Fatalf("%v 未归为可重建传输故障", err)
		}
	}
	if errors.Is(classifyTransportError(context.DeadlineExceeded), ErrTransientTransport) {
		t.Fatal("期限耗尽被归为可重建故障")
	}
	if errors.Is(classifyTransportError(&net.DNSError{Err: "private-dns", IsNotFound: true}), ErrTransientTransport) {
		t.Fatal("DNS 错误被归为可重建故障")
	}
}
