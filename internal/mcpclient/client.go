package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/jsonstrict"
	"agent-v2/internal/tool"
)

const (
	clientName    = "agent-v2-api-mcp-client"
	clientVersion = "0.1.0"
	maxToolCount  = 32
)

var (
	ErrInvalidClientConfig = errors.New("mcpclient: invalid client config")
	ErrExpiredCredential   = errors.New("mcpclient: credential expired")
	ErrToolCatalog         = errors.New("mcpclient: unexpected tool catalog")
	ErrRemoteCall          = errors.New("mcpclient: remote call failed")
	ErrCallAlreadySent     = errors.New("mcpclient: tools/call already sent")
	ErrInvalidRemoteResult = errors.New("mcpclient: invalid remote result")
	ErrRemoteInternal      = errors.New("mcpclient: remote internal failure")
)

// Client 每次工具调用创建一个独立 SDK 会话，不跨用户或 Run 复用授权状态。
type Client struct {
	endpoint    string
	callTimeout time.Duration
}

func NewClient(endpoint string, callTimeout time.Duration) (*Client, error) {
	if callTimeout <= 0 || callTimeout > 5*time.Minute {
		return nil, ErrInvalidClientConfig
	}
	// 只做格式检查；实际出站前 Transport 会再次精确核对目标。
	probe, err := NewTransport(endpoint, "placeholder")
	if err != nil {
		return nil, ErrInvalidClientConfig
	}
	probe.CloseIdleConnections()
	return &Client{endpoint: endpoint, callTimeout: callTimeout}, nil
}

// InvokeGetIssue 从分发入口开始计时。非法参数不查库、不签发，委派耗时不能在连接时重置。
func (c *Client) InvokeGetIssue(ctx context.Context, delegation *auth.MCPDelegation, arguments json.RawMessage) (tool.Result, error) {
	if c == nil || c.callTimeout <= 0 {
		return tool.Result{}, ErrInvalidClientConfig
	}
	if ctx == nil {
		return tool.Result{}, auth.ErrUnauthenticated
	}
	budget, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	identity, ok := auth.IdentityFromContext(budget)
	if !ok {
		return tool.Result{}, auth.ErrUnauthenticated
	}
	login, stop := context.WithDeadlineCause(budget, identity.ExpiresAt, ErrExpiredCredential)
	defer stop()
	if err := operationError(login); err != nil {
		return tool.Result{}, err
	}
	issueID, err := tool.ParseIssueArguments(arguments)
	if err != nil {
		return tool.Result{}, err
	}
	token, err := delegation.DelegateGetIssue(login)
	if end := operationError(login); end != nil {
		return tool.Result{}, end
	}
	if err != nil {
		return tool.Result{}, err
	}
	return c.callGetIssue(login, identity.Membership.TenantID, token, issueID, arguments)
}

// CallGetIssue 供已取得本次委派凭证的调用方使用，仍独立校验参数和到期时间。
func (c *Client) CallGetIssue(ctx context.Context, tenantID, accessToken string, expiresAt time.Time, arguments json.RawMessage) (tool.Result, error) {
	if c == nil || c.endpoint == "" || c.callTimeout <= 0 || tenantID == "" || accessToken == "" {
		return tool.Result{}, ErrInvalidClientConfig
	}
	if ctx == nil {
		return tool.Result{}, context.Canceled
	}
	budget, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	issueID, err := tool.ParseIssueArguments(arguments)
	if err != nil {
		return tool.Result{}, err
	}
	return c.callGetIssue(budget, tenantID, auth.MCPDelegatedToken{AccessToken: accessToken, ExpiresAt: expiresAt}, issueID, arguments)
}

// 只把凭证截止时间翻译成认证失败；父请求取消和局部预算耗尽仍保留原语义。
func operationError(ctx context.Context) error {
	err := ctx.Err()
	if errors.Is(context.Cause(ctx), ErrExpiredCredential) {
		return ErrExpiredCredential
	}
	return err
}

func (c *Client) callGetIssue(ctx context.Context, tenantID string, token auth.MCPDelegatedToken, issueID string, arguments json.RawMessage) (tool.Result, error) {
	opCtx, cancel := context.WithDeadlineCause(ctx, token.ExpiresAt, ErrExpiredCredential)
	defer cancel()
	if err := operationError(opCtx); err != nil {
		return tool.Result{}, err
	}

	transport, err := NewTransport(c.endpoint, token.AccessToken)
	if err != nil {
		return tool.Result{}, ErrInvalidClientConfig
	}
	defer transport.CloseIdleConnections()
	transport.operation = opCtx
	httpClient := transport.HTTPClient()

	sdkClient := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: clientVersion}, &mcp.ClientOptions{
		// 不向 SDK 注入日志，避免请求参数、Token 或工具结果进入诊断。
		Logger: nil,
		// 禁用自动多轮工具调用，收到需额外输入的结果直接拒绝。
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		// 不声明 roots/sampling/elicitation 能力，也不注册回调。
		Capabilities: &mcp.ClientCapabilities{},
	})
	session, err := sdkClient.Connect(opCtx, &mcp.StreamableClientTransport{
		Endpoint:             c.endpoint,
		HTTPClient:           httpClient,
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return tool.Result{}, classifyClientError(opCtx, transport, err)
	}
	result, callErr := executeIssue(opCtx, session, transport, tenantID, issueID, arguments)
	closeErr := session.Close()
	// 解码、哈希校验和关闭会话都计入本次操作，不能交付已经过期的快照。
	if end := operationError(opCtx); end != nil {
		return tool.Result{}, end
	}
	if callErr != nil {
		return tool.Result{}, callErr
	}
	if closeErr != nil {
		return tool.Result{}, ErrRemoteCall
	}
	return result, nil
}

func executeIssue(opCtx context.Context, session *mcp.ClientSession, transport *Transport, tenantID, issueID string, arguments json.RawMessage) (tool.Result, error) {
	tools, err := session.ListTools(opCtx, nil)
	if err != nil {
		return tool.Result{}, classifyClientError(opCtx, transport, err)
	}
	if err := validateCatalog(tools); err != nil {
		return tool.Result{}, err
	}
	callResult, err := session.CallTool(opCtx, &mcp.CallToolParams{
		Name: tool.NameGetIssue, Arguments: arguments,
	})
	if err != nil {
		return tool.Result{}, classifyClientError(opCtx, transport, err)
	}
	output, err := convertCallResult(callResult, tenantID, issueID)
	if err != nil {
		return tool.Result{}, err
	}
	return tool.Result{ToolName: tool.NameGetIssue, Output: output}, nil
}

func validateCatalog(tools *mcp.ListToolsResult) error {
	if tools == nil || len(tools.Tools) > maxToolCount || tools.NextCursor != "" {
		return ErrToolCatalog
	}
	seen := false
	for _, item := range tools.Tools {
		if item == nil {
			return ErrToolCatalog
		}
		if item.Name == tool.NameGetIssue {
			if seen || !validIssueSchema(item.InputSchema) {
				return ErrToolCatalog
			}
			seen = true
		}
	}
	if !seen {
		return ErrToolCatalog
	}
	return nil
}

// SDK 将目录中的 schema 解码为 map。只接受本地约定的结构，说明文字不参与执行；
// 不允许 x-mcp-header 或额外约束改变参数的传输方式和语义。
func validIssueSchema(input any) bool {
	schema, ok := input.(map[string]any)
	if !ok || schema["type"] != "object" || schema["additionalProperties"] != false {
		return false
	}
	required, ok := schema["required"].([]any)
	if !ok || len(required) != 1 || required[0] != "issue_id" {
		return false
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok || len(properties) != 1 {
		return false
	}
	id, ok := properties["issue_id"].(map[string]any)
	if !ok || id["type"] != "string" {
		return false
	}
	for key := range schema {
		switch key {
		case "type", "properties", "required", "additionalProperties", "description", "title", "$schema":
		default:
			return false
		}
	}
	for key := range id {
		if key != "type" && key != "description" && key != "title" {
			return false
		}
	}
	return true
}

func classifyClientError(ctx context.Context, transport *Transport, err error) error {
	if ctxErr := operationError(ctx); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) {
		// 父 Context 仍有效时，局部取消不是客户端取消；按远端调用失败处理。
		return ErrRemoteCall
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if errors.Is(err, ErrCallAlreadySent) {
		return ErrCallAlreadySent
	}
	// SDK 在发现失败后可能只报告第二次发送被拦截，优先使用首个终止响应。
	status, code, cause := transport.terminalFailure()
	switch {
	case errors.Is(cause, ErrToolCatalog):
		return ErrToolCatalog
	case status == http.StatusUnauthorized && code == "UNAUTHENTICATED":
		return auth.ErrUnauthenticated
	case status == http.StatusForbidden && code == "TENANT_ACCESS_DENIED":
		return auth.ErrTenantAccessDenied
	case status == http.StatusInternalServerError && code == "INTERNAL_ERROR":
		return ErrRemoteInternal
	}
	// SDK/Transport 的错误文本可能包含端点或协议诊断；只返回稳定分类。
	return ErrRemoteCall
}

func convertCallResult(result *mcp.CallToolResult, tenantID, issueID string) (json.RawMessage, error) {
	if result == nil || result.NeedsInput() {
		return nil, ErrInvalidRemoteResult
	}
	if len(result.Content) != 1 {
		return nil, ErrInvalidRemoteResult
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok || text == nil || len(text.Text) == 0 {
		return nil, ErrInvalidRemoteResult
	}
	if len(text.Text) > 32<<10 {
		return nil, ErrInvalidRemoteResult
	}
	if result.StructuredContent != nil {
		structured, err := json.Marshal(result.StructuredContent)
		if err != nil || !sameJSON([]byte(text.Text), structured) {
			return nil, ErrInvalidRemoteResult
		}
	}
	if result.IsError {
		return nil, remoteError(text.Text)
	}
	validated, err := tool.ValidateIssueToolOutput([]byte(text.Text), tenantID, issueID)
	if err != nil {
		return nil, ErrInvalidRemoteResult
	}
	return validated, nil
}

func sameJSON(a, b []byte) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

// HTTP 入口和工具错误使用相同外形，协议错误则由 SDK 单独解析。仅保留业务码。
func errorCode(data []byte) string {
	var payload map[string]map[string]*string
	if json.Unmarshal(data, &payload) != nil || len(payload) != 1 {
		return ""
	}
	fields := payload["error"]
	if len(fields) != 2 || fields["code"] == nil || fields["message"] == nil {
		return ""
	}
	return *fields["code"]
}

func remoteError(text string) error {
	data := []byte(text)
	if len(data) > 8<<10 || !utf8.Valid(data) || jsonstrict.Check(data) != nil {
		return ErrInvalidRemoteResult
	}
	switch errorCode(data) {
	case "INVALID_ARGUMENTS":
		return tool.ErrInvalidArguments
	case "UNAUTHENTICATED":
		return auth.ErrUnauthenticated
	case "TENANT_ACCESS_DENIED":
		return auth.ErrTenantAccessDenied
	case "PERMISSION_DENIED":
		return auth.ErrPermissionDenied
	case "MODEL_ACCESS_NOT_APPROVED":
		return issue.ErrModelAccessNotApproved
	case "ISSUE_LOOKUP_FAILED":
		return tool.ErrIssueLookupFailed
	case "IDENTITY_CHECK_FAILED":
		return auth.ErrIdentityOperation
	case "REQUEST_TIMEOUT":
		return context.DeadlineExceeded
	case "TOOL_FAILED":
		return tool.ErrToolFailed
	default:
		return ErrInvalidRemoteResult
	}
}

var _ http.RoundTripper = (*Transport)(nil)
