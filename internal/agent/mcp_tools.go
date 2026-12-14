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

// mcpToolDispatcher 把文档和 Issue 两个工具交给 MCP Client，其余工具保持本地执行。
// 构造时拒绝本地目录中的文档或 Issue，避免出现两条生产路径。
type mcpToolDispatcher struct {
	local      *tool.Executor
	mcp        *mcpclient.Client
	delegation *auth.MCPDelegation
}

func newMCPToolDispatcher(local *tool.Executor, mcp *mcpclient.Client, delegation *auth.MCPDelegation) (*mcpToolDispatcher, error) {
	if local == nil || mcp == nil || delegation == nil {
		return nil, errors.New("agent: MCP dispatcher requires local executor, MCP client and delegation")
	}
	for _, definition := range local.Definitions() {
		if definition.Name == tool.NameSearchProjectDocs || definition.Name == tool.NameGetIssue {
			return nil, fmt.Errorf("agent: local executor must not expose %s when MCP is enabled", definition.Name)
		}
	}
	return &mcpToolDispatcher{local: local, mcp: mcp, delegation: delegation}, nil
}

// Definitions 构造稳定顺序：时间、文档、Issue、Git、日志。
// 不依赖本地目录是否恰好包含文档，也不把远端目录直接拼入 Prompt。
func (d *mcpToolDispatcher) Definitions() []tool.Definition {
	local := d.local.Definitions()
	definitions := make([]tool.Definition, 0, len(local)+2)
	for _, definition := range local {
		definitions = append(definitions, definition)
		if definition.Name == tool.NameGetCurrentTime {
			definitions = append(definitions, tool.SearchProjectDocsDefinition(), tool.GetIssueDefinition())
		}
	}
	return definitions
}

// Invoke 精确匹配文档/Issue 时进入 MCP；其他名称完全交回本地 Executor。
func (d *mcpToolDispatcher) Invoke(ctx context.Context, name string, arguments json.RawMessage) (tool.Result, error) {
	if name != tool.NameSearchProjectDocs && name != tool.NameGetIssue {
		return d.local.Invoke(ctx, name, arguments)
	}
	result, err := d.mcp.InvokeTool(ctx, d.delegation, name, arguments)
	if err != nil {
		return tool.Result{}, fmt.Errorf("agent: MCP %s: %w", name, err)
	}
	return result, nil
}
