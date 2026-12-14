package mcpserver

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/tool"
)

const (
	codeInvalidArguments      = "INVALID_ARGUMENTS"
	codePermissionDenied      = "PERMISSION_DENIED"
	codeTenantAccessDenied    = "TENANT_ACCESS_DENIED"
	codeModelNotApproved      = "MODEL_ACCESS_NOT_APPROVED"
	codeIssueLookupFailed     = "ISSUE_LOOKUP_FAILED"
	codeRepositoryUnavailable = "REPOSITORY_UNAVAILABLE"
	codeGitReadTimeout        = "GIT_READ_TIMEOUT"
	codeCommitLookupFailed    = "COMMIT_LOOKUP_FAILED"
	codeErrorLogSearchTimeout = "ERROR_LOG_SEARCH_TIMEOUT"
	codeErrorLogSearchFailed  = "ERROR_LOG_SEARCH_FAILED"
	codeIdentityCheckFailed   = "IDENTITY_CHECK_FAILED"
	codeToolFailed            = "TOOL_FAILED"
)

// GetIssueAdapter 把 MCP 的 get_issue 调用转交给既有 Executor。
// 它不复制团队隔离、角色检查或外发批准逻辑，也不接受身份、团队或目标 URL 参数。
type GetIssueAdapter struct {
	adapter *toolAdapter
}

func NewGetIssueAdapter(executor *tool.Executor) (*GetIssueAdapter, error) {
	definition := tool.GetIssueDefinition()
	adapter, err := newToolAdapter(executor, definition.Name, definition.Description,
		tool.GetIssueInputSchema(), issueToolFailure)
	if err != nil {
		return nil, err
	}
	return &GetIssueAdapter{adapter: adapter}, nil
}

// Tool 返回 MCP 工具定义；输入 schema 只允许必填的 issue_id，拒绝额外字段。
func (a *GetIssueAdapter) Tool() *mcp.Tool { return a.adapter.Tool() }

// Handler 使用共享低层适配器，保留原始 Arguments 交给 Executor 做严格 JSON 校验。
func (a *GetIssueAdapter) Handler() mcp.ToolHandler { return a.adapter.Handler() }
