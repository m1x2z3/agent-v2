package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// testAPIKey 是测试专用的假密钥；任何错误文本里出现它都算泄漏。
const testAPIKey = "sk-test-should-never-appear"

func validConfig() Config {
	return Config{
		BaseURL: "https://api.deepseek.com/v1",
		APIKey:  testAPIKey,
		Model:   "deepseek-chat",
		Timeout: 30 * time.Second,
	}
}

func TestNewClientNormalizesBaseURL(t *testing.T) {
	tests := []struct {
		name         string
		baseURL      string
		wantBase     string
		wantEndpoint string
	}{
		{
			name:         "keeps v1 prefix",
			baseURL:      "https://api.deepseek.com/v1",
			wantBase:     "https://api.deepseek.com/v1",
			wantEndpoint: "https://api.deepseek.com/v1/chat/completions",
		},
		{
			name:         "trims trailing slash",
			baseURL:      "https://api.deepseek.com/v1/",
			wantBase:     "https://api.deepseek.com/v1",
			wantEndpoint: "https://api.deepseek.com/v1/chat/completions",
		},
		{
			name:         "host only root path",
			baseURL:      "https://api.deepseek.com/",
			wantBase:     "https://api.deepseek.com",
			wantEndpoint: "https://api.deepseek.com/chat/completions",
		},
		{
			name:         "local compatible service",
			baseURL:      "http://127.0.0.1:1234",
			wantBase:     "http://127.0.0.1:1234",
			wantEndpoint: "http://127.0.0.1:1234/chat/completions",
		},
		{
			name:         "trims surrounding whitespace",
			baseURL:      "  https://api.deepseek.com/v1  ",
			wantBase:     "https://api.deepseek.com/v1",
			wantEndpoint: "https://api.deepseek.com/v1/chat/completions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = tt.baseURL

			client, err := NewClient(cfg)
			if err != nil {
				t.Fatalf("NewClient() error = %v, want nil", err)
			}
			if client.cfg.BaseURL != tt.wantBase {
				t.Fatalf("cfg.BaseURL = %q, want %q", client.cfg.BaseURL, tt.wantBase)
			}
			if client.endpoint != tt.wantEndpoint {
				t.Fatalf("endpoint = %q, want %q", client.endpoint, tt.wantEndpoint)
			}
			if client.cfg.APIKey != testAPIKey {
				t.Fatal("cfg.APIKey was not preserved")
			}
			if client.cfg.Model != "deepseek-chat" {
				t.Fatalf("cfg.Model = %q, want %q", client.cfg.Model, "deepseek-chat")
			}
			if client.cfg.Timeout != 30*time.Second {
				t.Fatalf("cfg.Timeout = %v, want %v", client.cfg.Timeout, 30*time.Second)
			}
			if client.httpClient == nil {
				t.Fatal("httpClient = nil, want a usable client")
			}
			// 超时只由 Context 控制，http.Client 自身不应再叠一层。
			if client.httpClient.Timeout != 0 {
				t.Fatalf("httpClient.Timeout = %v, want 0", client.httpClient.Timeout)
			}
		})
	}
}

func TestNewClientRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*Config)
		wantText string
	}{
		{name: "empty base url", mutate: func(c *Config) { c.BaseURL = "" }, wantText: "LLM_BASE_URL"},
		{name: "blank base url", mutate: func(c *Config) { c.BaseURL = "   " }, wantText: "LLM_BASE_URL"},
		{name: "unparsable base url", mutate: func(c *Config) { c.BaseURL = "://missing-scheme" }, wantText: "LLM_BASE_URL"},
		{name: "unsupported scheme", mutate: func(c *Config) { c.BaseURL = "ftp://example.com/v1" }, wantText: "LLM_BASE_URL"},
		{name: "relative url", mutate: func(c *Config) { c.BaseURL = "api.example.com/v1" }, wantText: "LLM_BASE_URL"},
		{name: "missing host", mutate: func(c *Config) { c.BaseURL = "http:///v1" }, wantText: "LLM_BASE_URL"},
		{name: "userinfo", mutate: func(c *Config) { c.BaseURL = "https://user:pass@example.com/v1" }, wantText: "userinfo"},
		{name: "query", mutate: func(c *Config) { c.BaseURL = "https://example.com/v1?token=x" }, wantText: "query"},
		{name: "fragment", mutate: func(c *Config) { c.BaseURL = "https://example.com/v1#frag" }, wantText: "fragment"},
		{name: "empty api key", mutate: func(c *Config) { c.APIKey = "" }, wantText: "LLM_API_KEY"},
		{name: "blank api key", mutate: func(c *Config) { c.APIKey = "   " }, wantText: "LLM_API_KEY"},
		{name: "empty model", mutate: func(c *Config) { c.Model = "" }, wantText: "LLM_MODEL"},
		{name: "blank model", mutate: func(c *Config) { c.Model = "  " }, wantText: "LLM_MODEL"},
		{name: "zero timeout", mutate: func(c *Config) { c.Timeout = 0 }, wantText: "LLM_TIMEOUT"},
		{name: "negative timeout", mutate: func(c *Config) { c.Timeout = -time.Second }, wantText: "LLM_TIMEOUT"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(&cfg)

			client, err := NewClient(cfg)
			if err == nil {
				t.Fatal("NewClient() error = nil, want a configuration error")
			}
			if client != nil {
				t.Fatal("NewClient() returned a client alongside an error")
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("NewClient() error = %q, want it to mention %q", err, tt.wantText)
			}
			if strings.Contains(err.Error(), testAPIKey) {
				t.Fatalf("NewClient() error = %q, must not contain the API key", err)
			}
		})
	}
}

func TestNewClientCopiesConfig(t *testing.T) {
	cfg := validConfig()

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v, want nil", err)
	}

	// 构造后修改调用方的 Config 不得影响客户端。
	cfg.BaseURL = "https://evil.example.com/v1"
	cfg.Model = "changed-model"
	cfg.APIKey = "sk-changed"
	cfg.Timeout = time.Second

	if client.cfg.BaseURL != "https://api.deepseek.com/v1" {
		t.Fatalf("cfg.BaseURL = %q, want the original value", client.cfg.BaseURL)
	}
	if client.endpoint != "https://api.deepseek.com/v1/chat/completions" {
		t.Fatalf("endpoint = %q, want the original value", client.endpoint)
	}
	if client.cfg.Model != "deepseek-chat" {
		t.Fatalf("cfg.Model = %q, want the original value", client.cfg.Model)
	}
	if client.cfg.APIKey != testAPIKey {
		t.Fatal("cfg.APIKey changed after the caller mutated its copy")
	}
	if client.cfg.Timeout != 30*time.Second {
		t.Fatalf("cfg.Timeout = %v, want the original value", client.cfg.Timeout)
	}
}

func TestNewClientDisablesRedirects(t *testing.T) {
	client, err := NewClient(validConfig())
	if err != nil {
		t.Fatalf("NewClient() error = %v, want nil", err)
	}

	req, err := http.NewRequest(http.MethodGet, "https://example.com/next", nil)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	if err := client.httpClient.CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect() error = %v, want http.ErrUseLastResponse", err)
	}
}

func TestNewClientDoesNotProbeUpstream(t *testing.T) {
	// 指向一个几乎不可能有服务监听的端口：构造成功就证明没有发起网络探测。
	cfg := validConfig()
	cfg.BaseURL = "http://127.0.0.1:1/v1"

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v, want nil (construction must not call the network)", err)
	}
	if client.endpoint != "http://127.0.0.1:1/v1/chat/completions" {
		t.Fatalf("endpoint = %q", client.endpoint)
	}
}

// capture 记录假上游收到的请求。用互斥锁保护，避免 -race 下报数据竞争。
type capture struct {
	mu          sync.Mutex
	calls       int32
	method      string
	path        string
	escapedPath string
	header      http.Header
	body        []byte
}

func (c *capture) record(r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		body = nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.method = r.Method
	c.path = r.URL.Path
	c.escapedPath = r.URL.EscapedPath()
	c.header = r.Header.Clone()
	c.body = body
}

func (c *capture) snapshot() (calls int32, method, path string, header http.Header, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.method, c.path, c.header, bytes.Clone(c.body)
}

func (c *capture) escapedPathValue() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.escapedPath
}

func (c *capture) callCount() int32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// newTestClient 构造一个指向假上游的客户端。
func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()

	return newTestClientWithTimeout(t, baseURL, 2*time.Second)
}

// newTestClientWithTimeout 构造指定超时的客户端。
func newTestClientWithTimeout(t *testing.T, baseURL string, timeout time.Duration) *Client {
	t.Helper()

	client, err := NewClient(Config{
		BaseURL: baseURL,
		APIKey:  testAPIKey,
		Model:   "deepseek-chat",
		Timeout: timeout,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v, want nil", err)
	}
	return client
}

// newUpstream 启动假上游，返回客户端和请求记录。
func newUpstream(t *testing.T, status int, body string) (*Client, *capture) {
	t.Helper()

	rec := &capture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	return newTestClient(t, server.URL+"/v1"), rec
}

// successBody 是一条包含大量未使用扩展字段的标准 OpenAI 响应。
const successBody = `{
  "id": "chatcmpl-test",
  "object": "chat.completion",
  "created": 1700000000,
  "model": "deepseek-chat",
  "system_fingerprint": "fp_test",
  "choices": [
    {
      "index": 0,
      "message": {"role": "assistant", "content": "模型回答", "refusal": null},
      "logprobs": null,
      "finish_reason": "stop"
    }
  ],
  "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
  "unknown_extension": {"nested": [1, 2, 3]}
}`

func TestChatSendsExpectedRequest(t *testing.T) {
	client, rec := newUpstream(t, http.StatusOK, successBody)

	got, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "你好"}})
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}

	calls, method, path, header, body := rec.snapshot()

	if calls != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls)
	}
	if method != http.MethodPost {
		t.Fatalf("method = %q, want %q", method, http.MethodPost)
	}
	if path != "/v1/chat/completions" {
		t.Fatalf("path = %q, want %q", path, "/v1/chat/completions")
	}
	if got := header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want %q", got, "application/json")
	}
	if got := header.Get("Accept"); got != "application/json" {
		t.Fatalf("Accept = %q, want %q", got, "application/json")
	}
	if got := header.Get("Authorization"); got != "Bearer "+testAPIKey {
		t.Fatalf("Authorization = %q, want the bearer key", got)
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("request body is not valid JSON: %v", err)
	}
	if len(payload) != 3 {
		t.Fatalf("request body keys = %v, want exactly model/messages/stream", payload)
	}
	for _, key := range []string{"model", "messages", "stream"} {
		if _, ok := payload[key]; !ok {
			t.Fatalf("request body is missing %q", key)
		}
	}

	var model string
	if err := json.Unmarshal(payload["model"], &model); err != nil {
		t.Fatalf("decode model: %v", err)
	}
	if model != "deepseek-chat" {
		t.Fatalf("model = %q, want %q", model, "deepseek-chat")
	}

	var stream bool
	if err := json.Unmarshal(payload["stream"], &stream); err != nil {
		t.Fatalf("decode stream: %v", err)
	}
	if stream {
		t.Fatal("stream = true, want false (non-streaming only)")
	}

	var messages []Message
	if err := json.Unmarshal(payload["messages"], &messages); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if len(messages) != 1 || messages[0].Role != RoleUser || messages[0].Content != "你好" {
		t.Fatalf("messages = %+v, want a single user message", messages)
	}

	if got.Content != "模型回答" {
		t.Fatalf("Content = %q, want %q", got.Content, "模型回答")
	}
	if got.Model != "deepseek-chat" {
		t.Fatalf("Model = %q, want %q", got.Model, "deepseek-chat")
	}
	// 上游额外返回的 id/finish_reason/usage/未知扩展字段不得进入 Reply（方案 §5.1、§6.6）。
	requireReplyFields(t)
}

func TestChatWithModelUsesPerCallModelWithoutMutatingClient(t *testing.T) {
	client, rec := newUpstream(t, http.StatusOK, successBody)

	if _, err := client.ChatWithModel(context.Background(), "snapshot-model",
		[]Message{{Role: RoleUser, Content: "你好"}}); err != nil {
		t.Fatalf("ChatWithModel() error = %v, want nil", err)
	}
	_, _, _, _, body := rec.snapshot()
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("request body is not valid JSON: %v", err)
	}
	if payload.Model != "snapshot-model" {
		t.Fatalf("model = %q, want %q", payload.Model, "snapshot-model")
	}

	if _, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "你好"}}); err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	_, _, _, _, body = rec.snapshot()
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("second request body is not valid JSON: %v", err)
	}
	if payload.Model != "deepseek-chat" {
		t.Fatalf("client model mutated to %q, want %q", payload.Model, "deepseek-chat")
	}
}

func TestChatAcceptsAllRoles(t *testing.T) {
	client, rec := newUpstream(t, http.StatusOK, successBody)

	_, err := client.Chat(context.Background(), []Message{
		{Role: RoleSystem, Content: "系统提示"},
		{Role: RoleUser, Content: "用户问题"},
		{Role: RoleAssistant, Content: "历史回答"},
	})
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	if got := rec.callCount(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestChatTakesFirstChoice(t *testing.T) {
	body := `{"model":"m","choices":[
		{"message":{"content":"第一个"},"finish_reason":"stop"},
		{"message":{"content":"第二个"},"finish_reason":"length"}
	]}`

	client, _ := newUpstream(t, http.StatusOK, body)

	got, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	if got.Content != "第一个" {
		t.Fatalf("Content = %q, want the first choice", got.Content)
	}
}

// replyFields 返回 Reply 的字段名，用于锁定「只暴露 Content 与 Model」的契约。
func replyFields() []string {
	t := reflect.TypeOf(Reply{})
	names := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		names = append(names, t.Field(i).Name)
	}
	return names
}

func TestReplyExposesOnlyContentModelAndUsage(t *testing.T) {
	requireReplyFields(t)
}

// requireReplyFields 断言 Reply 只有 Content、Model、Usage 三个字段。
func requireReplyFields(t *testing.T) {
	t.Helper()

	got := replyFields()
	want := []string{"Content", "Model", "Usage"}

	if len(got) != len(want) {
		t.Fatalf("Reply fields = %v, want exactly %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Reply fields = %v, want exactly %v", got, want)
		}
	}
}

func TestChatRejectsInvalidMessagesBeforeSending(t *testing.T) {
	tests := []struct {
		name     string
		messages []Message
	}{
		{name: "nil messages", messages: nil},
		{name: "empty messages", messages: []Message{}},
		{name: "empty role", messages: []Message{{Content: "x"}}},
		{name: "unsupported role", messages: []Message{{Role: "tool", Content: "x"}}},
		{name: "blank content", messages: []Message{{Role: RoleUser, Content: "   "}}},
		{name: "empty content", messages: []Message{{Role: RoleUser, Content: ""}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, rec := newUpstream(t, http.StatusOK, successBody)

			_, err := client.Chat(context.Background(), tt.messages)
			if err == nil {
				t.Fatal("Chat() error = nil, want a validation error")
			}

			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("Chat() error = %T, want *llm.Error", err)
			}
			if apiErr.Code != CodeInvalidRequest {
				t.Fatalf("Code = %q, want %q", apiErr.Code, CodeInvalidRequest)
			}
			if apiErr.HTTPStatus != 0 {
				t.Fatalf("HTTPStatus = %d, want 0 for a local validation error", apiErr.HTTPStatus)
			}
			if got := rec.callCount(); got != 0 {
				t.Fatalf("upstream calls = %d, want 0 (validation must happen before sending)", got)
			}
			if strings.Contains(err.Error(), testAPIKey) {
				t.Fatalf("error = %q, must not contain the API key", err)
			}
		})
	}
}

// sensitiveUpstreamText 模拟上游错误正文里的敏感内容，不允许出现在公开错误里。
const sensitiveUpstreamText = "sk-live-upstream-error-body"

// requireNoLeak 断言错误文本既不含测试密钥，也不含上游响应正文。
func requireNoLeak(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("error = nil, want an error")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("error = %q, must not contain the API key", err)
	}
	if strings.Contains(err.Error(), sensitiveUpstreamText) {
		t.Fatalf("error = %q, must not contain the upstream body", err)
	}
}

func TestChatMapsStatusCodes(t *testing.T) {
	tests := []struct {
		status     int
		wantCode   Code
		wantStatus int
	}{
		{status: http.StatusUnauthorized, wantCode: CodeAuth, wantStatus: http.StatusUnauthorized},
		{status: http.StatusForbidden, wantCode: CodeAuth, wantStatus: http.StatusForbidden},
		{status: http.StatusTooManyRequests, wantCode: CodeRateLimited, wantStatus: http.StatusTooManyRequests},
		{status: http.StatusRequestTimeout, wantCode: CodeTimeout, wantStatus: http.StatusRequestTimeout},
		{status: http.StatusBadRequest, wantCode: CodeUpstream, wantStatus: http.StatusBadRequest},
		{status: http.StatusNotFound, wantCode: CodeUpstream, wantStatus: http.StatusNotFound},
		{status: http.StatusInternalServerError, wantCode: CodeUpstream, wantStatus: http.StatusInternalServerError},
		{status: http.StatusServiceUnavailable, wantCode: CodeUpstream, wantStatus: http.StatusServiceUnavailable},
		{status: http.StatusFound, wantCode: CodeUpstream, wantStatus: http.StatusFound},
	}

	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			body := `{"error":{"message":"` + sensitiveUpstreamText + `"}}`
			client, rec := newUpstream(t, tt.status, body)

			_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
			}
			if apiErr.Code != tt.wantCode {
				t.Fatalf("Code = %q, want %q", apiErr.Code, tt.wantCode)
			}
			if apiErr.HTTPStatus != tt.wantStatus {
				t.Fatalf("HTTPStatus = %d, want %d", apiErr.HTTPStatus, tt.wantStatus)
			}
			if !strings.Contains(err.Error(), string(tt.wantCode)) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.wantCode)
			}
			if got := rec.callCount(); got != 1 {
				t.Fatalf("upstream calls = %d, want 1", got)
			}
			requireNoLeak(t, err)
		})
	}
}

func TestChatDoesNotFollowRedirects(t *testing.T) {
	target := &capture{}
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target.record(r)
		_, _ = io.WriteString(w, successBody)
	}))
	t.Cleanup(targetServer.Close)

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetServer.URL+"/v1/chat/completions", http.StatusFound)
	}))
	t.Cleanup(redirectServer.Close)

	client := newTestClient(t, redirectServer.URL+"/v1")

	_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeUpstream || apiErr.HTTPStatus != http.StatusFound {
		t.Fatalf("Code/HTTPStatus = %q/%d, want %q/302", apiErr.Code, apiErr.HTTPStatus, CodeUpstream)
	}
	if got := target.callCount(); got != 0 {
		t.Fatalf("redirect target was called %d times, want 0", got)
	}
}

func TestChatDoesNotRetry(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			client, rec := newUpstream(t, status, `{"error":"boom"}`)

			if _, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}}); err == nil {
				t.Fatal("Chat() error = nil, want an error")
			}

			if got := rec.callCount(); got != 1 {
				t.Fatalf("upstream calls = %d, want exactly 1 (no retry)", got)
			}
		})
	}
}

func TestChatRejectsInvalidResponses(t *testing.T) {
	oversized := `{"choices":[{"message":{"content":"` + strings.Repeat("x", maxResponseBytes+1) + `"}}]}`

	tests := []struct {
		name string
		body string
	}{
		{name: "not json", body: `not json`},
		{name: "two json values", body: `{"choices":[{"message":{"content":"a"}}]} {"extra":1}`},
		{name: "no choices", body: `{"choices":[]}`},
		{name: "missing choices", body: `{"model":"m"}`},
		{name: "empty content", body: `{"choices":[{"message":{"content":""}}]}`},
		{name: "blank content", body: `{"choices":[{"message":{"content":"   "}}]}`},
		{name: "content wrong type", body: `{"choices":[{"message":{"content":123}}]}`},
		{name: "oversized body", body: oversized},
		{name: "usage incomplete", body: `{"choices":[{"message":{"content":"a"}}],"usage":{"prompt_tokens":1}}`},
		{name: "usage negative", body: `{"choices":[{"message":{"content":"a"}}],"usage":{"prompt_tokens":-1,"completion_tokens":1,"total_tokens":0}}`},
		{name: "usage total mismatch", body: `{"choices":[{"message":{"content":"a"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":20}}`},
		{name: "usage non-integer", body: `{"choices":[{"message":{"content":"a"}}],"usage":{"prompt_tokens":1.5,"completion_tokens":1,"total_tokens":2}}`},
		{name: "usage string", body: `{"choices":[{"message":{"content":"a"}}],"usage":{"prompt_tokens":"10","completion_tokens":5,"total_tokens":15}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, rec := newUpstream(t, http.StatusOK, tt.body)

			_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
			}
			if apiErr.Code != CodeInvalidResponse {
				t.Fatalf("Code = %q, want %q", apiErr.Code, CodeInvalidResponse)
			}
			if apiErr.HTTPStatus != http.StatusOK {
				t.Fatalf("HTTPStatus = %d, want 200", apiErr.HTTPStatus)
			}
			if got := rec.callCount(); got != 1 {
				t.Fatalf("upstream calls = %d, want 1", got)
			}
			requireNoLeak(t, err)
		})
	}
}

// blockingUpstream 启动一个阻塞到用例结束的假上游，不使用真实睡眠。
//
// 注意：不能依赖 r.Context().Done() 来让 handler 返回——客户端超时或取消时，
// 服务端并不会可靠地取消请求上下文，那样会让 httptest.Server.Close 永久等待。
// 这里用一个由 cleanup 关闭的 release 通道显式释放 handler；
// cleanup 是后进先出，所以 close(release) 会先于 server.Close 执行。
func blockingUpstream(t *testing.T) *httptest.Server {
	t.Helper()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	return server
}

func TestChatTimesOutWithClientTimeout(t *testing.T) {
	server := blockingUpstream(t)
	client := newTestClientWithTimeout(t, server.URL+"/v1", 100*time.Millisecond)

	_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeTimeout {
		t.Fatalf("Code = %q, want %q", apiErr.Code, CodeTimeout)
	}
	if apiErr.HTTPStatus != 0 {
		t.Fatalf("HTTPStatus = %d, want 0 (client-side timeout)", apiErr.HTTPStatus)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("errors.Is(err, context.DeadlineExceeded) = false, err = %v", err)
	}
	requireNoLeak(t, err)
}

func TestChatTimesOutWithCallerDeadline(t *testing.T) {
	server := blockingUpstream(t)
	client := newTestClientWithTimeout(t, server.URL+"/v1", 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := client.Chat(ctx, []Message{{Role: RoleUser, Content: "x"}})

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeTimeout {
		t.Fatalf("Code = %q, want %q", apiErr.Code, CodeTimeout)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("errors.Is(err, context.DeadlineExceeded) = false, err = %v", err)
	}
}

func TestChatReportsCallerCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	client := newTestClientWithTimeout(t, server.URL+"/v1", 5*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() {
		_, err := client.Chat(ctx, []Message{{Role: RoleUser, Content: "x"}})
		result <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the upstream was never called")
	}
	cancel()

	err := <-result

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeCanceled {
		t.Fatalf("Code = %q, want %q", apiErr.Code, CodeCanceled)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("errors.Is(err, context.Canceled) = false, err = %v", err)
	}
}

func TestChatRejectsCanceledContextBeforeSending(t *testing.T) {
	client, rec := newUpstream(t, http.StatusOK, successBody)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := client.Chat(ctx, []Message{{Role: RoleUser, Content: "x"}})

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeCanceled {
		t.Fatalf("Code = %q, want %q", apiErr.Code, CodeCanceled)
	}
	if got := rec.callCount(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 for an already canceled context", got)
	}
}

func TestChatReportsTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	baseURL := server.URL + "/v1"
	server.Close()

	client := newTestClient(t, baseURL)

	_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeTransport {
		t.Fatalf("Code = %q, want %q", apiErr.Code, CodeTransport)
	}
	if apiErr.HTTPStatus != 0 {
		t.Fatalf("HTTPStatus = %d, want 0", apiErr.HTTPStatus)
	}
	// 传输错误必须带上可诊断的原因，而不是只有一句 transport failure。
	if !strings.Contains(err.Error(), "transport failure:") {
		t.Fatalf("error = %q, want it to include a diagnostic cause", err)
	}
	requireNoLeak(t, err)
}

func TestChatReportsTransportFailureDuringBodyRead(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 声明比实际更多的长度并只写一部分，客户端读取响应体时会遇到连接中断。
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"choices":`)
	}))
	// 服务端会记录一次「写入字节数不足」的错误，丢弃它以免污染测试输出。
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Start()
	t.Cleanup(server.Close)

	client := newTestClient(t, server.URL+"/v1")

	_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
	}
	if apiErr.Code != CodeTransport {
		t.Fatalf("Code = %q, want %q", apiErr.Code, CodeTransport)
	}
	if apiErr.HTTPStatus != 0 {
		t.Fatalf("HTTPStatus = %d, want 0", apiErr.HTTPStatus)
	}
	// 传输错误必须带上可诊断的原因，而不是只有一句 transport failure。
	if !strings.Contains(err.Error(), "transport failure:") {
		t.Fatalf("error = %q, want it to include a diagnostic cause", err)
	}
	requireNoLeak(t, err)
}

func TestConfigStringRedactsAPIKey(t *testing.T) {
	cfg := validConfig()

	for _, format := range []string{"%v", "%+v", "%s"} {
		got := fmt.Sprintf(format, cfg)
		if strings.Contains(got, testAPIKey) {
			t.Fatalf("%s = %q, must not contain the API key", format, got)
		}
		if !strings.Contains(got, "APIKey:set") {
			t.Fatalf("%s = %q, want it to report APIKey:set", format, got)
		}
	}

	// %#v 不走 String()，必须由 GoString() 兜住。
	if got := fmt.Sprintf("%#v", cfg); strings.Contains(got, testAPIKey) {
		t.Fatalf("%%#v = %q, must not contain the API key", got)
	}

	cfg.APIKey = ""
	if got := fmt.Sprintf("%v", cfg); !strings.Contains(got, "APIKey:unset") {
		t.Fatalf("%v = %q, want APIKey:unset", cfg, got)
	}
}

func TestNewClientRequiresHTTPSOutsideLoopback(t *testing.T) {
	accepted := []string{
		"http://localhost:8080/v1",
		"http://127.0.0.1:8080/v1",
		"http://[::1]:8080/v1",
		"https://api.deepseek.com/v1",
	}
	for _, baseURL := range accepted {
		t.Run("accept "+baseURL, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = baseURL
			if _, err := NewClient(cfg); err != nil {
				t.Fatalf("NewClient(%q) error = %v, want nil", baseURL, err)
			}
		})
	}

	rejected := []string{
		"http://api.example.com/v1",
		"http://192.168.1.10:8000/v1",
	}
	for _, baseURL := range rejected {
		t.Run("reject "+baseURL, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = baseURL

			_, err := NewClient(cfg)
			if err == nil {
				t.Fatalf("NewClient(%q) error = nil, want a cleartext rejection", baseURL)
			}
			if !strings.Contains(err.Error(), "https") {
				t.Fatalf("error = %q, want it to mention https", err)
			}
			if strings.Contains(err.Error(), testAPIKey) {
				t.Fatalf("error = %q, must not contain the API key", err)
			}
		})
	}
}

func TestNewClientNormalizesSuspiciousPaths(t *testing.T) {
	tests := []struct {
		name         string
		baseURL      string
		wantEndpoint string
	}{
		{
			name:         "collapses duplicate slashes",
			baseURL:      "https://api.example.com//v1",
			wantEndpoint: "https://api.example.com/v1/chat/completions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = tt.baseURL

			client, err := NewClient(cfg)
			if err != nil {
				t.Fatalf("NewClient() error = %v, want nil", err)
			}
			if client.endpoint != tt.wantEndpoint {
				t.Fatalf("endpoint = %q, want %q", client.endpoint, tt.wantEndpoint)
			}
		})
	}
}

func TestNewClientRejectsEmptyQueryAndFragment(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
	}{
		{name: "bare question mark", baseURL: "https://api.example.com/v1?"},
		{name: "bare hash", baseURL: "https://api.example.com/v1#"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = tt.baseURL

			if _, err := NewClient(cfg); err == nil {
				t.Fatalf("NewClient(%q) error = nil, want a rejection", tt.baseURL)
			}
		})
	}
}

func TestSafeErrorDetail(t *testing.T) {
	client, err := NewClient(validConfig())
	if err != nil {
		t.Fatalf("NewClient() error = %v, want nil", err)
	}

	t.Run("unwraps url error without the url", func(t *testing.T) {
		wrapped := &url.Error{Op: "Post", URL: "https://api.example.com/v1/chat/completions", Err: errors.New("connection refused")}
		if got := client.safeErrorDetail(wrapped); got != "connection refused" {
			t.Fatalf("detail = %q, want %q", got, "connection refused")
		}
	})

	t.Run("strips the api key", func(t *testing.T) {
		leaky := errors.New("proxy rejected header Bearer " + testAPIKey)
		got := client.safeErrorDetail(leaky)
		if strings.Contains(got, testAPIKey) {
			t.Fatalf("detail = %q, must not contain the api key", got)
		}
	})

	t.Run("keeps the first line only", func(t *testing.T) {
		multi := errors.New("first line\nsecond line")
		if got := client.safeErrorDetail(multi); got != "first line" {
			t.Fatalf("detail = %q, want only the first line", got)
		}
	})

	t.Run("truncates long chinese details on rune boundaries", func(t *testing.T) {
		long := errors.New(strings.Repeat("错", maxErrorDetailRunes+50))

		got := client.safeErrorDetail(long)
		if !utf8.ValidString(got) {
			t.Fatalf("detail = %q, want valid UTF-8", got)
		}
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("detail = %q, want a trailing ellipsis", got)
		}
		if want := maxErrorDetailRunes + 3; utf8.RuneCountInString(got) != want {
			t.Fatalf("rune count = %d, want %d", utf8.RuneCountInString(got), want)
		}
	})

	t.Run("truncates long details", func(t *testing.T) {
		long := errors.New(strings.Repeat("x", 300))
		got := client.safeErrorDetail(long)
		if len(got) != 123 {
			t.Fatalf("len(detail) = %d, want 123 (120 + ellipsis)", len(got))
		}
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("detail = %q, want a trailing ellipsis", got)
		}
	})
}

func TestNewClientRejectsEncodedQueryOrFragment(t *testing.T) {
	// %23 / %3F 解码后是 # 和 ?，拼进地址会被重新解释成 Fragment/Query，
	// 请求实际会打到别的路径（复审 3.1）。
	tests := []struct {
		name    string
		baseURL string
	}{
		{name: "encoded fragment", baseURL: "https://api.example.com/v1%23x"},
		{name: "encoded query", baseURL: "https://api.example.com/v1%3Fy"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = tt.baseURL

			_, err := NewClient(cfg)
			if err == nil {
				t.Fatalf("NewClient(%q) error = nil, want a rejection", tt.baseURL)
			}
			if !strings.Contains(err.Error(), "encoded query or fragment") {
				t.Fatalf("error = %q, want it to explain the encoded query/fragment", err)
			}
			if strings.Contains(err.Error(), testAPIKey) {
				t.Fatalf("error = %q, must not contain the API key", err)
			}
		})
	}
}

func TestChatPreservesEncodedPathSegments(t *testing.T) {
	// 用解码后的 Path 重组会改变百分号编码语义：%2F 会变成真斜杠、
	// 请求会打到另一个端点。这里直接断言上游收到的 escaped path。
	tests := []struct {
		name        string
		suffix      string
		wantEscaped string
	}{
		{name: "encoded slash", suffix: "/a%2Fb", wantEscaped: "/a%2Fb/chat/completions"},
		{name: "encoded space", suffix: "/a%20b", wantEscaped: "/a%20b/chat/completions"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &capture{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.record(r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, successBody)
			}))
			t.Cleanup(server.Close)

			client := newTestClient(t, server.URL+tt.suffix)

			if _, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}}); err != nil {
				t.Fatalf("Chat() error = %v, want nil", err)
			}
			if got := rec.escapedPathValue(); got != tt.wantEscaped {
				t.Fatalf("upstream escaped path = %q, want %q", got, tt.wantEscaped)
			}
		})
	}
}

func TestNewClientRejectsDotSegments(t *testing.T) {
	// 点段不做归一化猜测：明文和编码形式（%2e%2e）都拒绝，避免本地 Clean 过的
	// 地址与上游先解码再规整后的实际路由不一致（第三次审查 3.1）。
	tests := []struct {
		name    string
		baseURL string
	}{
		{name: "parent segment", baseURL: "https://api.example.com/v1/../v2"},
		{name: "current segment", baseURL: "https://api.example.com/v1/./v2"},
		{name: "encoded parent segment", baseURL: "https://api.example.com/v1/%2e%2e/v2"},
		{name: "encoded current segment", baseURL: "https://api.example.com/v1/%2E/v2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.BaseURL = tt.baseURL

			_, err := NewClient(cfg)
			if err == nil {
				t.Fatalf("NewClient(%q) error = nil, want a rejection", tt.baseURL)
			}
			if !strings.Contains(err.Error(), "dot segments") {
				t.Fatalf("error = %q, want it to mention dot segments", err)
			}
		})
	}
}

func TestChatDistinguishesSecondJSONFromGarbageTail(t *testing.T) {
	const content = `"choices":[{"message":{"content":"a"}}]`

	cases := []struct {
		name     string
		body     string
		wantText string
	}{
		{
			name:     "second json value",
			body:     "{" + content + "} {\"b\":1}",
			wantText: "more than one JSON value",
		},
		{
			name:     "garbage tail",
			body:     "{" + content + "} <html>oops</html>",
			wantText: "trailing data",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := newUpstream(t, http.StatusOK, tt.body)

			_, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})

			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("Chat() error = %T (%v), want *llm.Error", err, err)
			}
			if apiErr.Code != CodeInvalidResponse {
				t.Fatalf("Code = %q, want %q", apiErr.Code, CodeInvalidResponse)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("error = %q, want it to mention %q", err, tt.wantText)
			}
		})
	}
}

func TestInvalidBaseURLDoesNotEchoCredentials(t *testing.T) {
	const secret = "sk-week1-probe-secret"

	cases := []struct {
		name   string
		base   string
		secret string
	}{
		{
			name:   "userinfo in malformed url",
			base:   "https://user:" + secret + "@example.com/v1\x7f",
			secret: secret,
		},
		{
			name:   "query in malformed url",
			base:   "https://example.com/v1?token=" + secret + "\x7f",
			secret: secret,
		},
		{
			name:   "path in malformed url",
			base:   "https://example.com/" + secret + "\x7f",
			secret: secret,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewClient(Config{
				BaseURL: tc.base,
				APIKey:  "sk-real-api-key",
				Model:   "test-model",
				Timeout: time.Second,
			})
			if err == nil {
				t.Fatal("NewClient() error = nil, want an error")
			}

			text := err.Error()
			if strings.Contains(text, tc.secret) {
				t.Fatalf("error echoes the secret: %q", text)
			}
			if strings.Contains(text, "https://") {
				t.Fatalf("error echoes the raw base URL: %q", text)
			}
			if !strings.Contains(text, "LLM_BASE_URL") {
				t.Fatalf("error = %q, want it to mention LLM_BASE_URL", text)
			}
		})
	}
}

// TestChatParsesUsage 校验成功响应里的 usage 被原样解析。
func TestChatParsesUsage(t *testing.T) {
	body := `{"model":"m","choices":[{"message":{"content":"回答"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	client, _ := newUpstream(t, http.StatusOK, body)

	got, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	if got.Usage == nil {
		t.Fatal("Usage = nil, want the parsed usage")
	}
	if got.Usage.PromptTokens != 10 || got.Usage.CompletionTokens != 5 || got.Usage.TotalTokens != 15 {
		t.Fatalf("Usage = %+v, want {10 5 15}", *got.Usage)
	}
}

// TestChatAcceptsZeroUsage 校验 0 是合法计量，不能被当成缺失。
func TestChatAcceptsZeroUsage(t *testing.T) {
	body := `{"model":"m","choices":[{"message":{"content":"回答"}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`
	client, _ := newUpstream(t, http.StatusOK, body)

	got, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	if got.Usage == nil {
		t.Fatal("Usage = nil, want zero usage")
	}
	if *got.Usage != (Usage{}) {
		t.Fatalf("Usage = %+v, want zero", *got.Usage)
	}
}

// TestChatWithoutUsageReturnsNil 校验缺少 usage 时不伪造 0。
func TestChatWithoutUsageReturnsNil(t *testing.T) {
	body := `{"model":"m","choices":[{"message":{"content":"回答"}}]}`
	client, _ := newUpstream(t, http.StatusOK, body)

	got, err := client.Chat(context.Background(), []Message{{Role: RoleUser, Content: "x"}})
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	if got.Usage != nil {
		t.Fatalf("Usage = %+v, want nil", *got.Usage)
	}
}
