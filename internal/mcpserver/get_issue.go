package mcpserver

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/tool"
)

const (
	codeInvalidArguments    = "INVALID_ARGUMENTS"
	codePermissionDenied    = "PERMISSION_DENIED"
	codeTenantAccessDenied  = "TENANT_ACCESS_DENIED"
	codeModelNotApproved    = "MODEL_ACCESS_NOT_APPROVED"
	codeIssueLookupFailed   = "ISSUE_LOOKUP_FAILED"
	codeIdentityCheckFailed = "IDENTITY_CHECK_FAILED"
	codeToolFailed          = "TOOL_FAILED"
)

var getIssueInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "issue_id": {"type": "string", "description": "当前团队 Issue 编号，例如 ISSUE-001"}
  },
  "required": ["issue_id"],
  "additionalProperties": false
}`)

// GetIssueAdapter 把 MCP 的 get_issue 调用转交给既有 Executor。
// 它不复制团队隔离、角色检查或外发批准逻辑，也不接受身份、团队或目标 URL 参数。
type GetIssueAdapter struct {
	executor *tool.Executor
}

func NewGetIssueAdapter(executor *tool.Executor) (*GetIssueAdapter, error) {
	if executor == nil {
		return nil, errors.New("mcpserver: tool executor must not be nil")
	}
	return &GetIssueAdapter{executor: executor}, nil
}

// Tool 返回 MCP 工具定义；输入 schema 只允许必填的 issue_id，拒绝额外字段。
func (a *GetIssueAdapter) Tool() *mcp.Tool {
	return &mcp.Tool{
		Name:        tool.NameGetIssue,
		Description: "按编号查询当前团队已批准外发的 Issue。issue_id 必填，例如 ISSUE-001；未找到返回 found=false，未批准或查询故障返回稳定错误码。",
		InputSchema: getIssueInputSchema,
	}
}

// Handler 使用低层 ToolHandler，保留原始 Arguments 交给 Executor 做严格 JSON 校验。
func (a *GetIssueAdapter) Handler() mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req == nil || req.Params == nil || req.Params.Name != tool.NameGetIssue {
			return getIssueError(codeInvalidArguments, "invalid tool request"), nil
		}
		result, err := a.executor.Invoke(ctx, tool.NameGetIssue, req.Params.Arguments)
		if err != nil {
			return getIssueFailure(ctx, err)
		}
		// 成功结果保留既有 JSON 契约；不添加 MCP 专属字段或改写 Issue 内容。
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(result.Output)}},
		}, nil
	}
}

func getIssueFailure(ctx context.Context, err error) (*mcp.CallToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 客户端取消按协议取消传播，超时返回稳定工具错误。
	// 即使底层错误包装了 context.Canceled，也绝不能返回 (nil, nil)。
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return getIssueError(codeRequestTimeout, "request timed out"), nil
		}
	}
	if errors.Is(err, context.Canceled) {
		return nil, context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return getIssueError(codeRequestTimeout, "request timed out"), nil
	}
	switch {
	case errors.Is(err, tool.ErrInvalidArguments):
		return getIssueError(codeInvalidArguments, "issue parameters are invalid"), nil
	case errors.Is(err, auth.ErrUnauthenticated):
		return getIssueError(codeUnauthenticated, "authentication required"), nil
	case errors.Is(err, auth.ErrTenantAccessDenied):
		return getIssueError(codeTenantAccessDenied, "tenant access denied"), nil
	case errors.Is(err, auth.ErrPermissionDenied):
		return getIssueError(codePermissionDenied, "permission denied"), nil
	case errors.Is(err, issue.ErrModelAccessNotApproved):
		return getIssueError(codeModelNotApproved, "issue model access not approved"), nil
	case errors.Is(err, tool.ErrIssueLookupFailed):
		return getIssueError(codeIssueLookupFailed, "issue lookup failed"), nil
	case errors.Is(err, auth.ErrIdentityOperation), errors.Is(err, auth.ErrIdentityService),
		errors.Is(err, auth.ErrIdentityContext):
		return getIssueError(codeIdentityCheckFailed, "identity check failed"), nil
	default:
		// 未知工具、输出超限或底层故障都只返回固定分类，不回显原始错误。
		return getIssueError(codeToolFailed, "issue tool failed"), nil
	}
}

func getIssueError(code, message string) *mcp.CallToolResult {
	// MCP 工具执行错误放在 Content 并设置 IsError，不返回协议级错误，方便客户端看到稳定分类。
	raw, _ := json.Marshal(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}
}
