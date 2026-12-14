package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"agent-v2/internal/document"
	"agent-v2/internal/store"
)

const (
	searchLimit          = 3
	maxSearchOutputBytes = 32 << 10
)

type searchArguments struct {
	Query string `json:"query"`
}

// DocumentHit 是工具的完整来源契约，不把 Store 的字段命名直接暴露为 JSON。
// Agent 复用此类型读取实际返回的证据，引用坐标只能从这里复制，不能相信模型生成的坐标。
type DocumentHit struct {
	DocumentID  string   `json:"document_id"`
	VersionID   string   `json:"version_id"`
	Sequence    int      `json:"sequence"`
	HeadingPath []string `json:"heading_path"`
	StartByte   int      `json:"start_byte"`
	EndByte     int      `json:"end_byte"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
	Content     string   `json:"content"`
	Distance    float64  `json:"distance"`
}

// SearchOutput 是经过完整 Chunk 裁剪后的工具输出；被裁掉的片段不属于模型可引用的证据。
type SearchOutput struct {
	Documents []DocumentHit `json:"documents"`
	Truncated bool          `json:"truncated"`
}

// SearchProjectDocsDefinition 返回本地 Prompt 目录和 MCP 适配共用的文档工具定义。
func SearchProjectDocsDefinition() Definition {
	return Definition{
		Name:            NameSearchProjectDocs,
		Description:     "检索当前生效的项目文档，返回最多 3 个完整原文片段及来源。query 必填，最多 200 字符；结果不保证足以回答问题。",
		ArgumentsSchema: `{"query":"Eino"}`,
	}
}

// ParseSearchProjectDocsArguments 复用文档工具的严格参数规则；只校验，不访问 Searcher。
func ParseSearchProjectDocsArguments(raw json.RawMessage) (string, error) {
	// encoding/json 会替换非法 UTF-8，必须在解码前拒绝，不能静默修改问题。
	// 解码错误也不回显未知字段名，防止模型把敏感内容放在 JSON 的 key 中。
	var args searchArguments
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) || decodeArguments(raw, &args) != nil {
		return "", fmt.Errorf("%w: search parameters are invalid", ErrInvalidArguments)
	}
	query, err := document.NormalizeSearchQuery(args.Query)
	if err != nil {
		return "", fmt.Errorf("%w: query is invalid", ErrInvalidArguments)
	}
	return query, nil
}

func (e *Executor) searchProjectDocs(ctx context.Context, raw json.RawMessage, tenantID string) (json.RawMessage, error) {
	query, err := ParseSearchProjectDocsArguments(raw)
	if err != nil {
		return nil, err
	}

	// 团队只来自本次复查的可信身份，不接受模型参数。模型外发路径要求当前团队
	// 存在批准的版本白名单，未批准时返回许可错误，不回退本地检索或静态语料。
	// Searcher 负责整次检索预算，不套时间工具的 2 秒限制。
	hits, err := e.searcher.SearchForModel(ctx, tenantID, query, searchLimit)
	if err != nil {
		return nil, &searchToolError{cause: err}
	}
	return encodeSearchOutput(hits)
}

// encodeSearchOutput 只从结果尾部移除完整 Chunk；正文及定位信息保持成套、原样返回。
func encodeSearchOutput(hits []store.DocumentSearchHit) (json.RawMessage, error) {
	output := SearchOutput{Documents: make([]DocumentHit, len(hits))}
	for i, hit := range hits {
		output.Documents[i] = DocumentHit{
			DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
			HeadingPath: hit.HeadingPath, StartByte: hit.StartByte, EndByte: hit.EndByte,
			StartLine: hit.StartLine, EndLine: hit.EndLine, Content: hit.Content, Distance: hit.Distance,
		}
	}
	for {
		// 每次按实际 JSON 字节计量，包含转义、来源字段及 truncated 标志。
		encoded, err := json.Marshal(output)
		if err != nil {
			return nil, fmt.Errorf("%w: search result could not be encoded", ErrToolFailed)
		}
		if len(encoded) <= maxSearchOutputBytes {
			return encoded, nil
		}
		if len(output.Documents) <= 1 {
			return nil, fmt.Errorf("%w: first search result exceeds %d bytes", ErrToolFailed, maxSearchOutputBytes)
		}
		output.Documents = output.Documents[:len(output.Documents)-1]
		output.Truncated = true
	}
}

// searchToolError 只格式化固定错误，同时保留底层取消、供应商或数据库分类。
// 调用方不得单独记录 Unwrap 得到的原始原因。
type searchToolError struct {
	cause error
}

func (e *searchToolError) Error() string        { return "tool: document search failed" }
func (e *searchToolError) GoString() string     { return e.Error() }
func (e *searchToolError) Unwrap() error        { return e.cause }
func (e *searchToolError) Is(target error) bool { return target == ErrToolFailed }
