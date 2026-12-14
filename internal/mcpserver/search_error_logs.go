package mcpserver

import (
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/errorlog"
	"agent-v2/internal/tool"
)

// SearchErrorLogsAdapter 把 MCP 的错误日志查询转交给既有 Executor。
// 时间范围、筛选、逐条内容哈希批准和局部超时仍由 Reader/Executor 负责。
type SearchErrorLogsAdapter struct {
	adapter *toolAdapter
}

func NewSearchErrorLogsAdapter(executor *tool.Executor) (*SearchErrorLogsAdapter, error) {
	definition := tool.SearchErrorLogsDefinition()
	adapter, err := newToolAdapter(executor, definition.Name, definition.Description,
		tool.SearchErrorLogsInputSchema(), errorLogToolFailure)
	if err != nil {
		return nil, err
	}
	return &SearchErrorLogsAdapter{adapter: adapter}, nil
}

func (a *SearchErrorLogsAdapter) Tool() *mcp.Tool { return a.adapter.Tool() }

func (a *SearchErrorLogsAdapter) Handler() mcp.ToolHandler { return a.adapter.Handler() }

// Reader 超时同时带有查询失败标记，必须先匹配更具体的超时分类。
func errorLogToolFailure(err error) (*mcp.CallToolResult, error) {
	switch {
	case errors.Is(err, errorlog.ErrModelAccessNotApproved):
		return toolError(codeModelNotApproved, "error log model access not approved"), nil
	case errors.Is(err, errorlog.ErrSearchTimeout):
		return toolError(codeErrorLogSearchTimeout, "error log search timed out"), nil
	case errors.Is(err, tool.ErrErrorLogSearchFailed):
		return toolError(codeErrorLogSearchFailed, "error log search failed"), nil
	}
	return commonToolFailure(err, "error log parameters are invalid")
}
