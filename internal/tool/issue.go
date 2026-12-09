package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"agent-v2/internal/issue"
)

const (
	maxIssueToolOutputBytes = 32 << 10
	// issueDataSource 固定标识本阶段唯一数据来源，避免模型把合成数据当成外部工单。
	issueDataSource = "seed"
)

// ErrIssueLookupFailed 表示 Issue 查询或存量数据校验失败，HTTP 层可映射为内部错误。
var ErrIssueLookupFailed = errors.New("tool: issue lookup failed")

// issueArguments v1 只允许 issue_id；租户、用户、数据源与许可不能由模型提供。
type issueArguments struct {
	IssueID string `json:"issue_id"`
}

// issueOutput 只包含六个业务字段和内容哈希，不直接序列化 Store 记录或时间戳。
type issueOutput struct {
	IssueID     string `json:"issue_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Assignee    string `json:"assignee"`
	ContentHash string `json:"content_hash"`
}

// issueToolOutput 是稳定的工具结果契约；未找到时 issue 为显式 null。
type issueToolOutput struct {
	SchemaVersion int          `json:"schema_version"`
	DataSource    string       `json:"data_source"`
	Found         bool         `json:"found"`
	Issue         *issueOutput `json:"issue"`
}

func (e *Executor) getIssue(ctx context.Context, raw json.RawMessage, tenantID string) (json.RawMessage, error) {
	var args issueArguments
	// 非法 UTF-8、超限、重复键、未知字段与非法编号统一返回固定参数错误，不回显值。
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) || decodeArguments(raw, &args) != nil ||
		!validIssueToolID(args.IssueID) {
		return nil, fmt.Errorf("%w: issue parameters are invalid", ErrInvalidArguments)
	}

	result, err := e.issues.LookupApprovedIssue(ctx, tenantID, args.IssueID)
	if err != nil {
		// 未批准与查询故障分开保留分类；调用方不能把拒绝当成未找到或模型故障。
		return nil, &issueToolError{cause: err, unapproved: errors.Is(err, issue.ErrModelAccessNotApproved)}
	}

	output := issueToolOutput{SchemaVersion: 1, DataSource: issueDataSource, Found: result.Found}
	if result.Found {
		output.Issue = &issueOutput{
			IssueID: result.Issue.IssueID, Title: result.Issue.Title,
			Description: result.Issue.Description,
			Kind:        string(result.Issue.Kind), Status: string(result.Issue.Status),
			Assignee: result.Issue.Assignee, ContentHash: result.ContentHash,
		}
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return nil, fmt.Errorf("%w: issue result could not be encoded", ErrToolFailed)
	}
	// 超限明确失败，不截断标题或正文制造看似完整的成功结果。
	if len(encoded) > maxIssueToolOutputBytes {
		return nil, fmt.Errorf("%w: issue result exceeds %d bytes", ErrToolFailed, maxIssueToolOutputBytes)
	}
	return encoded, nil
}

// validIssueToolID 与 Store/迁移保持同一编号规则，只校验不修剪。
func validIssueToolID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// issueToolError 只输出固定分类；cause 仅供 errors.Is/As，禁止单独记录底层诊断。
type issueToolError struct {
	cause      error
	unapproved bool
}

func (e *issueToolError) Error() string {
	if e.unapproved {
		return "tool: issue model access not approved"
	}
	return "tool: issue lookup failed"
}

func (e *issueToolError) Unwrap() error { return e.cause }

func (e *issueToolError) Is(target error) bool {
	if e.unapproved {
		return target == issue.ErrModelAccessNotApproved
	}
	return target == ErrIssueLookupFailed
}
