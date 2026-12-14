package tool

import "encoding/json"

// 四个 MCP 工具的机器输入 Schema。Schema 只描述形状，最终参数校验仍由
// 各工具和 Store/Reader 执行；这里不复制业务校验，也不把 Prompt 文本当契约。
var (
	searchProjectDocsInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "minLength": 1, "description": "项目文档检索问题"}
  },
  "required": ["query"],
  "additionalProperties": false
}`)
	getIssueInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "issue_id": {"type": "string", "pattern": "^[A-Za-z0-9_-]{1,64}$", "description": "当前团队 Issue 编号，例如 ISSUE-001"}
  },
  "required": ["issue_id"],
  "additionalProperties": false
}`)
	listRecentCommitsInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "repository_id": {"type": "string", "minLength": 1, "description": "当前团队已登记仓库 ID"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 20, "description": "可选，默认 5，最多 20"}
  },
  "required": ["repository_id"],
  "additionalProperties": false
}`)
	searchErrorLogsInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "start_time": {"type": "string", "minLength": 1, "description": "RFC3339 起始时间，含边界"},
    "end_time": {"type": "string", "minLength": 1, "description": "RFC3339 结束时间，不含边界"},
    "service": {"type": "string", "minLength": 1, "description": "可选服务名精确匹配"},
    "error_type": {"type": "string", "minLength": 1, "description": "可选错误类别精确匹配"},
    "keyword": {"type": "string", "minLength": 1, "description": "可选区分大小写字面关键词"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 20, "description": "可选，默认 10，最多 20"}
  },
  "required": ["start_time", "end_time"],
  "additionalProperties": false
}`)
)

func cloneSchema(raw json.RawMessage) json.RawMessage { return append(json.RawMessage(nil), raw...) }

// SearchProjectDocsInputSchema 返回文档工具的机器 Schema。
func SearchProjectDocsInputSchema() json.RawMessage { return cloneSchema(searchProjectDocsInputSchema) }

// GetIssueInputSchema 返回 Issue 工具的机器 Schema。
func GetIssueInputSchema() json.RawMessage { return cloneSchema(getIssueInputSchema) }

// ListRecentCommitsInputSchema 返回 Git 提交工具的机器 Schema。
func ListRecentCommitsInputSchema() json.RawMessage { return cloneSchema(listRecentCommitsInputSchema) }

// SearchErrorLogsInputSchema 返回日志工具的机器 Schema。
func SearchErrorLogsInputSchema() json.RawMessage { return cloneSchema(searchErrorLogsInputSchema) }
