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

// toolAdapter 是四个 MCP 工具共用的一次性低层适配器：
// 只校验工具名、把原始 Arguments 交给 Executor，并把成功/失败转换为 MCP 结果。
// 它不直接访问 Store、Reader、Git 或 Embedding，也不复制业务权限。
type toolAdapter struct {
	executor    *tool.Executor
	name        string
	description string
	inputSchema json.RawMessage
	failure     func(error) (*mcp.CallToolResult, error)
}

func newToolAdapter(executor *tool.Executor, name, description string, inputSchema json.RawMessage,
	failure func(error) (*mcp.CallToolResult, error)) (*toolAdapter, error) {
	if executor == nil || name == "" || description == "" || len(inputSchema) == 0 || failure == nil {
		return nil, errors.New("mcpserver: invalid tool adapter config")
	}
	return &toolAdapter{
		executor: executor, name: name, description: description,
		inputSchema: inputSchema, failure: failure,
	}, nil
}

func (a *toolAdapter) Tool() *mcp.Tool {
	return &mcp.Tool{
		Name: a.name, Description: a.description,
		InputSchema: append(json.RawMessage(nil), a.inputSchema...),
	}
}

// Handler 保留原始 Arguments，让 Executor 按对应工具规则做严格解析。
func (a *toolAdapter) Handler() mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req == nil || req.Params == nil || req.Params.Name != a.name {
			return toolError(codeInvalidArguments, "invalid tool request"), nil
		}
		result, err := a.executor.Invoke(ctx, a.name, req.Params.Arguments)
		// 只有请求自身结束才覆盖业务分类。Reader 的局部超时也可能包装 DeadlineExceeded。
		switch ctx.Err() {
		case context.Canceled:
			return nil, context.Canceled
		case context.DeadlineExceeded:
			return toolError(codeRequestTimeout, "request timed out"), nil
		}
		if err != nil {
			return a.failure(err)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(result.Output)}},
		}, nil
	}
}

// commonToolFailure 处理所有工具共有的参数、身份和默认故障；
// 工具专属错误由各自的 failure 函数在此之前补充。
func commonToolFailure(err error, invalidMessage string) (*mcp.CallToolResult, error) {
	switch {
	case errors.Is(err, tool.ErrInvalidArguments):
		return toolError(codeInvalidArguments, invalidMessage), nil
	case errors.Is(err, auth.ErrUnauthenticated):
		return toolError(codeUnauthenticated, "authentication required"), nil
	case errors.Is(err, auth.ErrTenantAccessDenied):
		return toolError(codeTenantAccessDenied, "tenant access denied"), nil
	case errors.Is(err, auth.ErrPermissionDenied):
		return toolError(codePermissionDenied, "permission denied"), nil
	case errors.Is(err, auth.ErrIdentityOperation), errors.Is(err, auth.ErrIdentityService),
		errors.Is(err, auth.ErrIdentityContext):
		return toolError(codeIdentityCheckFailed, "identity check failed"), nil
	case errors.Is(err, context.Canceled):
		return nil, context.Canceled
	default:
		return toolError(codeToolFailed, "tool failed"), nil
	}
}

func toolError(code, message string) *mcp.CallToolResult {
	raw, _ := json.Marshal(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}
}

// issueToolFailure 在通用分类前补充 Issue 专属的外发拒绝和查询失败。
func issueToolFailure(err error) (*mcp.CallToolResult, error) {
	switch {
	case errors.Is(err, issue.ErrModelAccessNotApproved):
		return toolError(codeModelNotApproved, "issue model access not approved"), nil
	case errors.Is(err, tool.ErrIssueLookupFailed) && !errors.Is(err, context.Canceled):
		return toolError(codeIssueLookupFailed, "issue lookup failed"), nil
	}
	return commonToolFailure(err, "issue parameters are invalid")
}
