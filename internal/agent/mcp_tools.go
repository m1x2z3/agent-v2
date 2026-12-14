package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"agent-v2/internal/auth"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/tool"
)

// mcpIssueDispatcher 只把 get_issue 交给 MCP Client，其余工具保持本地执行。
// 它在构造时拒绝本地目录中残留的 get_issue，避免出现两条生产路径。
type mcpIssueDispatcher struct {
	local      *tool.Executor
	mcp        *mcpclient.Client
	delegation *auth.MCPDelegation
}

func newMCPIssueDispatcher(local *tool.Executor, mcp *mcpclient.Client, delegation *auth.MCPDelegation) (*mcpIssueDispatcher, error) {
	if local == nil || mcp == nil || delegation == nil {
		return nil, errors.New("agent: MCP dispatcher requires local executor, MCP client and delegation")
	}
	for _, definition := range local.Definitions() {
		if definition.Name == tool.NameGetIssue {
			return nil, errors.New("agent: local executor must not expose get_issue when MCP is enabled")
		}
	}
	return &mcpIssueDispatcher{local: local, mcp: mcp, delegation: delegation}, nil
}

// Definitions 返回本地目录副本，并在原 Issue 位置合入唯一的 MCP get_issue 定义。
func (d *mcpIssueDispatcher) Definitions() []tool.Definition {
	local := d.local.Definitions()
	definitions := make([]tool.Definition, 0, len(local)+1)
	insertAt := 1
	if len(local) > 1 && local[1].Name == tool.NameSearchProjectDocs {
		insertAt++
	}
	definitions = append(definitions, local[:insertAt]...)
	definitions = append(definitions, tool.GetIssueDefinition())
	definitions = append(definitions, local[insertAt:]...)
	return definitions
}

// Invoke 只精确匹配 get_issue 时进入 MCP；其他名称完全交回本地 Executor。
func (d *mcpIssueDispatcher) Invoke(ctx context.Context, name string, arguments json.RawMessage) (tool.Result, error) {
	if name != tool.NameGetIssue {
		return d.local.Invoke(ctx, name, arguments)
	}
	result, err := d.mcp.InvokeGetIssue(ctx, d.delegation, arguments)
	if err != nil {
		return tool.Result{}, fmt.Errorf("agent: MCP get_issue: %w", err)
	}
	return result, nil
}
