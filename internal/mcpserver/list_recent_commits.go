package mcpserver

import (
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/gitrepo"
	"agent-v2/internal/tool"
)

// ListRecentCommitsAdapter 把 MCP 的 Git 提交查询转交给既有 Executor。
// 仓库归属、目录身份、分支、第一父链和逐提交批准仍由 Reader 检查。
type ListRecentCommitsAdapter struct {
	adapter *toolAdapter
}

func NewListRecentCommitsAdapter(executor *tool.Executor) (*ListRecentCommitsAdapter, error) {
	definition := tool.ListRecentCommitsDefinition()
	adapter, err := newToolAdapter(executor, definition.Name, definition.Description,
		tool.ListRecentCommitsInputSchema(), commitToolFailure)
	if err != nil {
		return nil, err
	}
	return &ListRecentCommitsAdapter{adapter: adapter}, nil
}

func (a *ListRecentCommitsAdapter) Tool() *mcp.Tool { return a.adapter.Tool() }

func (a *ListRecentCommitsAdapter) Handler() mcp.ToolHandler { return a.adapter.Handler() }

func commitToolFailure(err error) (*mcp.CallToolResult, error) {
	switch {
	case errors.Is(err, gitrepo.ErrRepositoryUnavailable):
		return toolError(codeRepositoryUnavailable, "repository unavailable"), nil
	case errors.Is(err, gitrepo.ErrModelAccessNotApproved):
		return toolError(codeModelNotApproved, "commit model access not approved"), nil
	case errors.Is(err, gitrepo.ErrGitReadTimeout):
		return toolError(codeGitReadTimeout, "git read timeout"), nil
	case errors.Is(err, tool.ErrCommitLookupFailed):
		return toolError(codeCommitLookupFailed, "commit lookup failed"), nil
	}
	return commonToolFailure(err, "commit parameters are invalid")
}
