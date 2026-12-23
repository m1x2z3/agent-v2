// Package llm 提供 OpenAI 兼容的非流式 Chat Completions 客户端。
//
// 本包只封装一次 HTTP 调用：不做重试、不做多供应商路由、不接入工具调用。
// 上游失败被映射为稳定错误码，错误文本不包含 API Key、请求 Header 或响应正文。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// maxResponseBytes 是成功响应体的读取上限（1 MiB），超过按无效响应处理，
// 避免无界读取。
const maxResponseBytes = 1 << 20

// maxErrorDetailRunes 是安全错误原因的最大字符数（不是字节数）。
const maxErrorDetailRunes = 120

// Role 是消息角色，只允许 OpenAI 兼容接口支持的三种取值。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// valid 判断角色是否属于允许的三种取值。
func (r Role) valid() bool {
	switch r {
	case RoleSystem, RoleUser, RoleAssistant:
		return true
	}
	return false
}

// Message 是一条对话消息。
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content"`
}

// Usage 是一次成功调用的 token 计量。
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
}

// Reply 是一次成功调用的结果。
//
// Content 是模型文本，Model 是上游回报的模型名；Usage 为 nil 表示上游未提供
// 计量，调用方不能把它当成 0。
type Reply struct {
	Content string
	Model   string
	Usage   *Usage
}

// Config 是客户端配置。NewClient 保存的是副本，构造后修改传入值不影响客户端。
type Config struct {
	BaseURL string
	APIKey  string
	Model   string
	Timeout time.Duration
}

// String 实现 fmt.Stringer，避免用 %v/%+v 打印配置时把 API Key 写进日志。
func (c Config) String() string {
	apiKey := "unset"
	if c.APIKey != "" {
		apiKey = "set"
	}
	return fmt.Sprintf("llm.Config{BaseURL:%q APIKey:%s Model:%q Timeout:%s}",
		c.BaseURL, apiKey, c.Model, c.Timeout)
}

// GoString 实现 fmt.GoStringer，避免 %#v 绕过 String 的脱敏直接打印结构体字段。
func (c Config) GoString() string { return c.String() }

// Client 是 OpenAI 兼容 Chat Completions 客户端。
type Client struct {
	cfg        Config
	httpClient *http.Client
	endpoint   string
}

// chatRequest 是发往上游的请求体。只包含本阶段确实需要的字段。
type chatRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
}

// chatCompletionResponse 是成功响应的解析结构。
//
// 未定义的扩展字段不会出现在这里，解析时被忽略，因此上游新增字段不会导致失败。
type chatCompletionResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage *usageWire `json:"usage"`
}

// usageWire 用指针区分「字段缺省」与「值为 0」。
type usageWire struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`
}

// NewClient 校验配置并构造客户端。构造过程不发起任何网络请求。
//
// 配置错误返回带字段名的普通错误，启动阶段可以直接打印；
// Chat 运行期的错误统一使用 *Error，两者不混用。
func NewClient(cfg Config) (*Client, error) {
	baseURL, endpoint, err := parseBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("llm: LLM_API_KEY must not be empty")
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("llm: LLM_MODEL must not be empty")
	}

	if cfg.Timeout <= 0 {
		return nil, errors.New("llm: LLM_TIMEOUT must be greater than 0")
	}

	return &Client{
		cfg: Config{
			BaseURL: baseURL,
			APIKey:  apiKey,
			Model:   model,
			Timeout: cfg.Timeout,
		},
		// 超时统一由调用方 Context 叠加 Timeout 控制，这里不设 http.Client.Timeout，
		// 避免两套超时互相覆盖。
		httpClient: &http.Client{
			// 不跟随重定向：既避免误把认证头转发到其它主机，也让 3xx 回到调用方
			// 按非 200 状态归类。
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		endpoint: endpoint,
	}, nil
}

// Chat 发送一次非流式 Chat Completions 请求。
//
// 每次调用只发一个请求，不重试。超时由调用方 Context 与客户端 Timeout 中先到者决定；
// 返回的错误要么是本地参数校验失败（未发请求），要么是分类稳定的 *Error。
func (c *Client) Chat(ctx context.Context, messages []Message) (Reply, error) {
	return c.chat(ctx, c.cfg.Model, messages)
}

// ChatWithModel 使用调用方提供的模型名发送一次请求；客户端仍复用已校验的连接、
// API Key 和超时配置，模型名只影响本次请求体，不会修改共享客户端状态。
func (c *Client) ChatWithModel(ctx context.Context, model string, messages []Message) (Reply, error) {
	model = strings.TrimSpace(model)
	if model == "" || !utf8.ValidString(model) || strings.ContainsRune(model, 0) {
		return Reply{}, newError(CodeInvalidRequest, 0, "model must not be empty", nil)
	}
	return c.chat(ctx, model, messages)
}

func (c *Client) chat(ctx context.Context, model string, messages []Message) (Reply, error) {
	if err := validateMessages(messages); err != nil {
		return Reply{}, err
	}

	payload, err := json.Marshal(chatRequest{
		Model:    model,
		Messages: messages,
		Stream:   false,
	})
	if err != nil {
		return Reply{}, newError(CodeInvalidRequest, 0, "request could not be encoded", err)
	}

	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return Reply{}, newError(CodeInvalidRequest, 0, "request could not be created", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)

	httpResp, err := c.httpClient.Do(req)
	if err != nil {
		return Reply{}, c.transportError(ctx, err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		// 非 200 只按状态码分类，不读取、不回显上游错误正文。
		return Reply{}, statusError(httpResp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, maxResponseBytes+1))
	if err != nil {
		return Reply{}, c.transportError(ctx, err)
	}
	if len(body) > maxResponseBytes {
		return Reply{}, newError(CodeInvalidResponse, httpResp.StatusCode,
			"response body exceeds the size limit", nil)
	}

	return parseSuccessResponse(httpResp.StatusCode, body)
}

// validateMessages 在发出请求前校验消息，避免用无效输入消耗上游配额。
func validateMessages(messages []Message) error {
	if len(messages) == 0 {
		return newError(CodeInvalidRequest, 0, "at least one message is required", nil)
	}
	for i, message := range messages {
		if !message.Role.valid() {
			return newError(CodeInvalidRequest, 0,
				fmt.Sprintf("message %d has an unsupported role", i), nil)
		}
		if strings.TrimSpace(message.Content) == "" {
			return newError(CodeInvalidRequest, 0,
				fmt.Sprintf("message %d has an empty content", i), nil)
		}
	}
	return nil
}

// parseSuccessResponse 解析 200 响应体。
func parseSuccessResponse(status int, body []byte) (Reply, error) {
	var wire chatCompletionResponse

	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&wire); err != nil {
		return Reply{}, newError(CodeInvalidResponse, status,
			"response body is not valid JSON", err)
	}

	// 响应里只能有一个完整的 JSON 值。第二次解码成功说明还有第二个值；
	// 返回语法错误说明后面是垃圾尾部，两种情况的诊断文案要分开。
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		if err == nil {
			return Reply{}, newError(CodeInvalidResponse, status,
				"response contains more than one JSON value", nil)
		}
		return Reply{}, newError(CodeInvalidResponse, status,
			"response has trailing data after the JSON value", err)
	}

	if len(wire.Choices) == 0 {
		return Reply{}, newError(CodeInvalidResponse, status,
			"response has no choices", nil)
	}

	first := wire.Choices[0]
	if strings.TrimSpace(first.Message.Content) == "" {
		return Reply{}, newError(CodeInvalidResponse, status,
			"response has no content", nil)
	}

	usage, err := parseUsage(status, wire.Usage)
	if err != nil {
		return Reply{}, err
	}

	return Reply{
		Content: first.Message.Content,
		Model:   wire.Model,
		Usage:   usage,
	}, nil
}

// parseUsage 校验可选的 usage。
//
// 缺省时为 nil；一旦出现就要求三项齐全、非负且 total 等于两项之和，
// 避免把不完整的计量拼成看似可信的总量。
func parseUsage(status int, wire *usageWire) (*Usage, error) {
	if wire == nil {
		return nil, nil
	}
	if wire.PromptTokens == nil || wire.CompletionTokens == nil || wire.TotalTokens == nil {
		return nil, newError(CodeInvalidResponse, status, "response usage is incomplete", nil)
	}

	prompt := *wire.PromptTokens
	completion := *wire.CompletionTokens
	total := *wire.TotalTokens
	if prompt < 0 || completion < 0 || total < 0 {
		return nil, newError(CodeInvalidResponse, status, "response usage must not be negative", nil)
	}
	if prompt > math.MaxInt64-completion || prompt+completion != total {
		return nil, newError(CodeInvalidResponse, status, "response usage total does not match", nil)
	}

	return &Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}, nil
}

// transportError 把网络层错误映射为稳定错误码：优先看 Context 的取消与超时。
func (c *Client) transportError(ctx context.Context, err error) error {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return newError(CodeCanceled, 0, "request was canceled", context.Canceled)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return newError(CodeTimeout, 0, "request timed out", context.DeadlineExceeded)
	}

	message := "transport failure"
	if detail := c.safeErrorDetail(err); detail != "" {
		message += ": " + detail
	}
	return newError(CodeTransport, 0, message, err)
}

// safeErrorDetail 提取可安全公开的底层原因，例如 "connect: connection refused"。
//
// 会去掉 *url.Error 包装的 URL、截断过长内容，并过滤 API Key：错误文本允许说明
// 失败类型，但不允许携带凭据或上游数据。
func (c *Client) safeErrorDetail(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}

	text := err.Error()
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	text = strings.TrimSpace(text)

	if c.cfg.APIKey != "" {
		text = strings.ReplaceAll(text, c.cfg.APIKey, "<redacted>")
	}
	// 按 rune 截断：按字节切会把中文等多字节字符截成非法 UTF-8。
	if runes := []rune(text); len(runes) > maxErrorDetailRunes {
		text = string(runes[:maxErrorDetailRunes]) + "..."
	}
	return text
}

// statusError 把非 200 状态码映射为稳定错误码。
func statusError(status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return newError(CodeAuth, status, "authentication failed", nil)
	case http.StatusTooManyRequests:
		return newError(CodeRateLimited, status, "upstream rate limited the request", nil)
	case http.StatusRequestTimeout:
		return newError(CodeTimeout, status, "upstream reported a timeout", nil)
	default:
		return newError(CodeUpstream, status, "upstream returned an unexpected status", nil)
	}
}

// newError 构造稳定错误；cause 只通过 Unwrap 暴露，不进入错误文本。
func newError(code Code, status int, message string, cause error) *Error {
	return &Error{Code: code, HTTPStatus: status, message: message, cause: cause}
}

// parseBaseURL 校验并规范化 BaseURL，返回规范化后的根地址与 chat completions 完整地址。
func parseBaseURL(raw string) (base string, endpoint string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("llm: LLM_BASE_URL must not be empty")
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		// url.Parse 的 *url.Error 会带完整原始 URL：操作者可能把凭据误写进
		// BaseURL（userinfo、query 等），把该错误原样包出去会进启动日志与
		// smoke 输出。这里只保留配置名与固定描述。
		return "", "", errors.New("llm: LLM_BASE_URL is not a valid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", "", fmt.Errorf("llm: LLM_BASE_URL must use http or https, got %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", "", errors.New("llm: LLM_BASE_URL must include a host")
	}
	if parsed.User != nil {
		return "", "", errors.New("llm: LLM_BASE_URL must not contain userinfo")
	}
	// ForceQuery 覆盖 "https://h/v1?" 这种空查询：RawQuery 为空但问号确实存在。
	if parsed.ForceQuery || parsed.RawQuery != "" {
		return "", "", errors.New("llm: LLM_BASE_URL must not contain a query")
	}
	// 空的 "#" 也会让 Fragment 为空，所以直接检查原始串。
	if strings.Contains(trimmed, "#") {
		return "", "", errors.New("llm: LLM_BASE_URL must not contain a fragment")
	}

	// 明文 http 只允许回环地址：否则 API Key 会以明文经过网络。
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return "", "", fmt.Errorf(
			"llm: LLM_BASE_URL must use https unless the host is loopback, got %q", parsed.Host)
	}

	// 解码后的路径里出现 ? 或 #，说明配置写了编码形式的查询或片段（%3F、%23）。
	// 这类值拼进地址后会被重新解释成 Query/Fragment，请求会打到别的路径上。
	if strings.ContainsAny(parsed.Path, "?#") {
		return "", "", errors.New("llm: LLM_BASE_URL must not contain an encoded query or fragment")
	}

	// 点段一律拒绝，明文与编码形式（%2e%2e）都不做归一化猜测：
	// 某些上游会先解码再规整路径，本地 Clean 过的地址可能与实际路由不一致。
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return "", "", errors.New("llm: LLM_BASE_URL must not contain dot segments")
		}
	}

	// 用 EscapedPath 重组路径：改用解码后的 Path 会改变百分号编码语义
	// （例如 %2F 会被当成真斜杠），让校验通过的地址被发到另一个端点。
	// 同时规整重复斜杠与 "."/".." 片段。
	basePath := path.Clean(parsed.EscapedPath())
	if basePath == "/" || basePath == "." {
		basePath = ""
	}
	base = parsed.Scheme + "://" + parsed.Host + basePath
	endpoint = base + "/chat/completions"

	// 往返检查：最终地址重新解析后不允许再冒出 Query 或 Fragment。
	final, err := url.Parse(endpoint)
	if err != nil {
		return "", "", fmt.Errorf("llm: LLM_BASE_URL produces an invalid endpoint: %w", err)
	}
	if final.RawQuery != "" || final.ForceQuery || final.Fragment != "" {
		return "", "", errors.New("llm: LLM_BASE_URL must not produce a query or fragment")
	}
	return base, endpoint, nil
}

// isLoopbackHost 判断主机是否为本机回环地址。
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
