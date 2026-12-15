package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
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
	// ErrCallOutcomeUnknown 表示目标 tools/call 已进入发送阶段但未取得可信结果；
	// 不能推断服务端是否执行，也不能自动重放。
	ErrCallOutcomeUnknown = errors.New("mcpclient: tool call outcome unknown")
)

// Client 每次工具调用创建一个独立 SDK 会话，不跨用户或 Run 复用授权状态。
type Client struct {
	endpoint    string
	callTimeout time.Duration
}

// toolSelection 固定本次调用的工具名和对应操作；工具名来自代码，不接受模型覆盖。
type toolSelection struct {
	name      string
	operation auth.Operation
}

func selectTool(name string) (toolSelection, error) {
	switch name {
	case tool.NameSearchProjectDocs:
		return toolSelection{name: name, operation: auth.OperationSearchDocuments}, nil
	case tool.NameGetIssue:
		return toolSelection{name: name, operation: auth.OperationGetIssue}, nil
	case tool.NameListRecentCommits:
		return toolSelection{name: name, operation: auth.OperationListRecentCommits}, nil
	case tool.NameSearchErrorLogs:
		return toolSelection{name: name, operation: auth.OperationSearchErrorLogs}, nil
	default:
		return toolSelection{}, tool.ErrUnknownTool
	}
}

type resultValidator func(json.RawMessage) (json.RawMessage, error)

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
	return c.invokeSelected(ctx, delegation, tool.NameGetIssue, arguments)
}

// InvokeTool 按固定的四个工具之一执行一次调用；工具名仍必须来自代码白名单。
func (c *Client) InvokeTool(ctx context.Context, delegation *auth.MCPDelegation, name string, arguments json.RawMessage) (tool.Result, error) {
	return c.invokeSelected(ctx, delegation, name, arguments)
}

// invokeSelected 从分发入口开始计时。非法参数不查库、不签发，委派耗时不能在连接时重置。
func (c *Client) invokeSelected(ctx context.Context, delegation *auth.MCPDelegation, name string, arguments json.RawMessage) (tool.Result, error) {
	if c == nil || c.callTimeout <= 0 {
		return tool.Result{}, ErrInvalidClientConfig
	}
	if ctx == nil {
		return tool.Result{}, auth.ErrUnauthenticated
	}
	budget, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	selection, err := selectTool(name)
	if err != nil {
		return tool.Result{}, err
	}
	identity, ok := auth.IdentityFromContext(budget)
	if !ok {
		return tool.Result{}, auth.ErrUnauthenticated
	}
	login, stop := context.WithDeadlineCause(budget, identity.ExpiresAt, ErrExpiredCredential)
	defer stop()
	if err := operationError(login); err != nil {
		return tool.Result{}, err
	}
	validate, err := bindResultValidator(selection.name, identity.Membership.TenantID, arguments)
	if err != nil {
		return tool.Result{}, err
	}
	token, err := delegation.DelegateTool(login, selection.operation)
	if end := operationError(login); end != nil {
		return tool.Result{}, end
	}
	if err != nil {
		return tool.Result{}, err
	}
	return c.callSelected(login, token, selection, arguments, validate)
}

// 委派前只解析一次参数。结果校验绑定本次查询条件，不在共享 Client 上保存租户或参数。
func bindResultValidator(name, tenantID string, arguments json.RawMessage) (resultValidator, error) {
	switch name {
	case tool.NameGetIssue:
		id, err := tool.ParseIssueArguments(arguments)
		if err != nil {
			return nil, err
		}
		return func(raw json.RawMessage) (json.RawMessage, error) {
			return tool.ValidateIssueToolOutput(raw, tenantID, id)
		}, nil
	case tool.NameSearchProjectDocs:
		if _, err := tool.ParseSearchProjectDocsArguments(arguments); err != nil {
			return nil, err
		}
		return tool.ValidateSearchProjectDocsToolOutput, nil
	case tool.NameListRecentCommits:
		id, limit, err := tool.ParseListRecentCommitsArguments(arguments)
		if err != nil {
			return nil, err
		}
		return func(raw json.RawMessage) (json.RawMessage, error) {
			return tool.ValidateListRecentCommitsToolOutput(raw, id, limit)
		}, nil
	case tool.NameSearchErrorLogs:
		params, err := tool.ParseSearchErrorLogsArguments(arguments)
		if err != nil {
			return nil, err
		}
		params.TenantID = tenantID
		return func(raw json.RawMessage) (json.RawMessage, error) {
			return tool.ValidateSearchErrorLogsToolOutput(raw, params)
		}, nil
	default:
		return nil, tool.ErrUnknownTool
	}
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
	validate, err := bindResultValidator(tool.NameGetIssue, tenantID, arguments)
	if err != nil {
		return tool.Result{}, err
	}
	selection := toolSelection{name: tool.NameGetIssue, operation: auth.OperationGetIssue}
	return c.callSelected(budget, auth.MCPDelegatedToken{AccessToken: accessToken, ExpiresAt: expiresAt}, selection, arguments, validate)
}

// 只把凭证截止时间翻译成认证失败；父请求取消和局部预算耗尽仍保留原语义。
func operationError(ctx context.Context) error {
	// 定时器回调可能尚未调度。达到绝对期限后等对应的 Context 发布原因，
	// 避免在这个窗口内继续出站，或把凭证到期误判为普通超时。
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		<-ctx.Done()
	}
	if errors.Is(context.Cause(ctx), ErrExpiredCredential) {
		return ErrExpiredCredential
	}
	return ctx.Err()
}

// preparedCall 是一次准备尝试独占的资源；Session 和 Transport 不能跨尝试复用。
type preparedCall struct {
	session   *mcp.ClientSession
	transport *Transport
}

func (p *preparedCall) close() {
	if p.session != nil {
		if err := p.session.Close(); err != nil {
			// 远端清理失败不改变主操作结果，也不记录含会话标识的 SDK 错误。
			slog.Warn("mcp_session_close_failed")
		}
	}
	p.transport.CloseIdleConnections()
}

func (c *Client) callSelected(ctx context.Context, token auth.MCPDelegatedToken, selection toolSelection, arguments json.RawMessage, validate resultValidator) (tool.Result, error) {
	opCtx, cancel := context.WithDeadlineCause(ctx, token.ExpiresAt, ErrExpiredCredential)
	defer cancel()
	prepared, err := c.prepareWithRecovery(opCtx, token.AccessToken, selection)
	if err != nil {
		return tool.Result{}, err
	}
	// 目录校验也消耗预算。进入不可重放区前最后检查一次。
	if end := operationError(opCtx); end != nil {
		prepared.close()
		return tool.Result{}, end
	}
	callResult, callErr := prepared.session.CallTool(opCtx, &mcp.CallToolParams{
		Name: selection.name, Arguments: arguments,
	})
	var output json.RawMessage
	if callErr != nil {
		callErr = classifyAfterCallError(opCtx, prepared.transport, callErr)
	} else {
		output, callErr = convertSelectedResult(callResult, selection.name, validate)
	}
	prepared.close()
	// 解码、哈希校验和关闭会话都计入本次操作，不能交付已经过期的快照。
	if end := operationError(opCtx); end != nil {
		return tool.Result{}, end
	}
	if callErr != nil {
		return tool.Result{}, callErr
	}
	return tool.Result{ToolName: selection.name, Output: output}, nil
}

const (
	maxPrepareAttempts = 2
	prepareRetryDelay  = 100 * time.Millisecond
)

// prepareWithRecovery 只重建准备失败；CallTool 不在此函数内，最多准备两次。
func (c *Client) prepareWithRecovery(opCtx context.Context, accessToken string, selection toolSelection) (*preparedCall, error) {
	for attempt := 1; ; attempt++ {
		if end := operationError(opCtx); end != nil {
			return nil, end
		}
		transport, err := NewTransport(c.endpoint, accessToken)
		if err != nil {
			return nil, ErrInvalidClientConfig
		}
		transport.operation = opCtx
		transport.expectedTool = selection.name
		prepared := &preparedCall{transport: transport}
		err = prepared.discover(opCtx, c.endpoint)
		if err == nil {
			return prepared, nil
		}
		// 在 DELETE 前冻结主故障，释放资源后再判定操作期限；清理本身不能触发重建。
		_, _, cause := transport.terminalFailure()
		retry := attempt < maxPrepareAttempts && errors.Is(cause, ErrTransientTransport)
		prepared.close()
		if retry && waitForRecovery(opCtx) {
			continue
		}
		if end := operationError(opCtx); end != nil {
			return nil, end
		}
		return nil, err
	}
}

// 预算不足时保留原故障；定时器与取消同时就绪时，下一轮入口仍会检查期限。
func waitForRecovery(ctx context.Context) bool {
	if deadline, ok := ctx.Deadline(); ctx.Err() != nil || !ok || time.Until(deadline) <= prepareRetryDelay {
		return false
	}
	timer := time.NewTimer(prepareRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// discover 只做一次准备。已建立的会话立即交给本次尝试，所有出口由调用方统一释放。
func (p *preparedCall) discover(opCtx context.Context, endpoint string) error {
	sdkClient := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: clientVersion}, &mcp.ClientOptions{
		// 不向 SDK 注入日志，避免请求参数、Token 或工具结果进入诊断。
		Logger: nil,
		// 禁用自动多轮工具调用，收到需额外输入的结果直接拒绝。
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		// 不声明 roots/sampling/elicitation 能力，也不注册回调。
		Capabilities: &mcp.ClientCapabilities{},
	})
	session, err := sdkClient.Connect(opCtx, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           p.transport.HTTPClient(),
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return classifyClientError(opCtx, p.transport, err)
	}
	p.session = session
	if err := validateNegotiatedSession(session); err != nil {
		return err
	}
	tools, err := session.ListTools(opCtx, nil)
	if err != nil {
		return classifyClientError(opCtx, p.transport, err)
	}
	return validateCatalogFor(tools, p.transport.expectedTool)
}

// validateNegotiatedSession 在 ListTools 前确认正式协商结果包含受支持的协议版本
// 和 tools 能力；缺少任一条件时清单与调用都必须为零。
func validateNegotiatedSession(session *mcp.ClientSession) error {
	if session == nil {
		return ErrInvalidRemoteResult
	}
	result := session.InitializeResult()
	if result == nil || result.Capabilities == nil || result.Capabilities.Tools == nil {
		return ErrToolCatalog
	}
	if result.ProtocolVersion == "" || !slices.Contains(mcp.SupportedProtocolVersions(), result.ProtocolVersion) {
		return ErrInvalidRemoteResult
	}
	return nil
}

// validateCatalogFor 只要求本次选择的工具唯一且 Schema 正确；远端额外工具不加入本次调用。
func validateCatalogFor(tools *mcp.ListToolsResult, name string) error {
	if tools == nil || len(tools.Tools) > maxToolCount || tools.NextCursor != "" {
		return ErrToolCatalog
	}
	seen := false
	for _, item := range tools.Tools {
		if item == nil {
			return ErrToolCatalog
		}
		if item.Name == name {
			if seen || !validToolSchema(name, item.InputSchema) {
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

// 与 Server 公布的本地 Schema 比较，不接受 x-mcp-header 或任意新增约束。
// 只忽略说明性文字及 required 的排列顺序，不修改 SDK 持有的原始目录。
func validToolSchema(name string, input any) bool {
	schema, ok := input.(map[string]any)
	if !ok {
		return false
	}
	var raw json.RawMessage
	switch name {
	case tool.NameGetIssue:
		raw = tool.GetIssueInputSchema()
	case tool.NameSearchProjectDocs:
		raw = tool.SearchProjectDocsInputSchema()
	case tool.NameListRecentCommits:
		raw = tool.ListRecentCommitsInputSchema()
	case tool.NameSearchErrorLogs:
		raw = tool.SearchErrorLogsInputSchema()
	default:
		return false
	}
	var expected map[string]any
	if json.Unmarshal(raw, &expected) != nil {
		return false
	}
	got, ok := schemaContract(schema)
	want, valid := schemaContract(expected)
	return ok && valid && reflect.DeepEqual(got, want)
}

func schemaContract(schema map[string]any) (map[string]any, bool) {
	required, ok := schema["required"].([]any)
	properties, propsOK := schema["properties"].(map[string]any)
	if !ok || !propsOK {
		return nil, false
	}
	keys := make(map[string]bool, len(required))
	for _, item := range required {
		key, ok := item.(string)
		if !ok || keys[key] {
			return nil, false
		}
		keys[key] = true
	}
	props := make(map[string]any, len(properties))
	for key, value := range properties {
		fields, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		fields = maps.Clone(fields)
		delete(fields, "description")
		delete(fields, "title")
		props[key] = fields
	}
	result := maps.Clone(schema)
	delete(result, "description")
	delete(result, "title")
	delete(result, "$schema")
	result["required"], result["properties"] = keys, props
	return result, true
}

// 仅明确的传输中断表示结果未知；完整的协议拒绝仍是远端失败，不推断业务是否执行。
func classifyAfterCallError(ctx context.Context, transport *Transport, err error) error {
	classified := classifyClientError(ctx, transport, err)
	if !errors.Is(classified, ErrRemoteCall) {
		return classified
	}
	_, _, cause := transport.terminalFailure()
	switch {
	case errors.Is(cause, ErrTransientTransport):
		return ErrCallOutcomeUnknown
	case errors.Is(cause, ErrInvalidRemoteResult), errors.Is(cause, ErrResponseTooLarge),
		errors.Is(cause, ErrCompressedResponse), errors.Is(cause, ErrRedirect):
		return ErrInvalidRemoteResult
	default:
		return ErrRemoteCall
	}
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

func convertSelectedResult(result *mcp.CallToolResult, name string, validate resultValidator) (json.RawMessage, error) {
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
	limit := 32 << 10
	if name == tool.NameListRecentCommits || name == tool.NameSearchErrorLogs {
		limit = 64 << 10
	}
	if len(text.Text) > limit {
		return nil, ErrInvalidRemoteResult
	}
	if result.StructuredContent != nil {
		structured, err := json.Marshal(result.StructuredContent)
		if err != nil || !sameJSON([]byte(text.Text), structured) {
			return nil, ErrInvalidRemoteResult
		}
	}
	if result.IsError {
		return nil, remoteErrorFor(name, text.Text)
	}
	validated, err := validate([]byte(text.Text))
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

// remoteErrorFor 结合本次选中的工具还原固定错误码；工具与错误码不符时拒绝，
// 不把其他工具的错误伪装成本次工具的业务错误。
func remoteErrorFor(name, text string) error {
	data := []byte(text)
	if len(data) > 8<<10 || !utf8.Valid(data) || jsonstrict.Check(data) != nil {
		return ErrInvalidRemoteResult
	}
	code := errorCode(data)
	switch code {
	case "INVALID_ARGUMENTS":
		return tool.ErrInvalidArguments
	case "UNAUTHENTICATED":
		return auth.ErrUnauthenticated
	case "TENANT_ACCESS_DENIED":
		return auth.ErrTenantAccessDenied
	case "PERMISSION_DENIED":
		return auth.ErrPermissionDenied
	case "IDENTITY_CHECK_FAILED":
		return auth.ErrIdentityOperation
	case "REQUEST_TIMEOUT":
		return context.DeadlineExceeded
	case "TOOL_FAILED":
		return tool.ErrToolFailed
	case "MODEL_ACCESS_NOT_APPROVED":
		switch name {
		case tool.NameSearchProjectDocs:
			return document.ErrModelAccessNotApproved
		case tool.NameGetIssue:
			return issue.ErrModelAccessNotApproved
		case tool.NameListRecentCommits:
			return gitrepo.ErrModelAccessNotApproved
		case tool.NameSearchErrorLogs:
			return errorlog.ErrModelAccessNotApproved
		}
	case "ISSUE_LOOKUP_FAILED":
		if name == tool.NameGetIssue {
			return tool.ErrIssueLookupFailed
		}
	case "REPOSITORY_UNAVAILABLE":
		if name == tool.NameListRecentCommits {
			return gitrepo.ErrRepositoryUnavailable
		}
	case "GIT_READ_TIMEOUT":
		if name == tool.NameListRecentCommits {
			return gitrepo.ErrGitReadTimeout
		}
	case "COMMIT_LOOKUP_FAILED":
		if name == tool.NameListRecentCommits {
			return tool.ErrCommitLookupFailed
		}
	case "ERROR_LOG_SEARCH_TIMEOUT":
		if name == tool.NameSearchErrorLogs {
			return errorlog.ErrSearchTimeout
		}
	case "ERROR_LOG_SEARCH_FAILED":
		if name == tool.NameSearchErrorLogs {
			return tool.ErrErrorLogSearchFailed
		}
	}
	return ErrInvalidRemoteResult
}

var _ http.RoundTripper = (*Transport)(nil)
