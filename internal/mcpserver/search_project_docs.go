package mcpserver

import (
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/document"
	"agent-v2/internal/tool"
)

// SearchProjectDocsAdapter 把 MCP 的文档检索转交给既有 Executor。
// 团队范围、版本批准、Embedding 和输出裁剪继续由 Searcher/Executor 负责。
type SearchProjectDocsAdapter struct {
	adapter *toolAdapter
}

func NewSearchProjectDocsAdapter(executor *tool.Executor) (*SearchProjectDocsAdapter, error) {
	definition := tool.SearchProjectDocsDefinition()
	adapter, err := newToolAdapter(executor, definition.Name, definition.Description,
		tool.SearchProjectDocsInputSchema(), documentToolFailure)
	if err != nil {
		return nil, err
	}
	return &SearchProjectDocsAdapter{adapter: adapter}, nil
}

func (a *SearchProjectDocsAdapter) Tool() *mcp.Tool { return a.adapter.Tool() }

func (a *SearchProjectDocsAdapter) Handler() mcp.ToolHandler { return a.adapter.Handler() }

// documentToolFailure 补充文档外发拒绝，再交给通用取消/身份/工具故障分类。
func documentToolFailure(err error) (*mcp.CallToolResult, error) {
	if errors.Is(err, document.ErrModelAccessNotApproved) {
		return toolError(codeModelNotApproved, "document model access not approved"), nil
	}
	return commonToolFailure(err, "document search parameters are invalid")
}
