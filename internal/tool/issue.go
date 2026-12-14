package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"agent-v2/internal/issue"
	"agent-v2/internal/jsonstrict"
	"agent-v2/internal/store"
)

const (
	maxIssueToolOutputBytes = 32 << 10
	// issueDataSource 固定标识本阶段唯一数据来源，避免模型把合成数据当成外部工单。
	issueDataSource = "seed"
)

// ErrIssueLookupFailed 表示 Issue 查询或存量数据校验失败，HTTP 层可映射为内部错误。
var ErrIssueLookupFailed = errors.New("tool: issue lookup failed")

// ErrInvalidIssueOutput 表示远端成功结果中的业务 JSON 不满足既有 Issue 契约。
var ErrInvalidIssueOutput = errors.New("tool: invalid issue output")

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
	issueID, err := ParseIssueArguments(raw)
	if err != nil {
		return nil, err
	}

	result, err := e.issues.LookupApprovedIssue(ctx, tenantID, issueID)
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

// GetIssueDefinition 返回自动链与 MCP 共用的 get_issue 静态定义。
func GetIssueDefinition() Definition {
	return Definition{
		Name:            NameGetIssue,
		Description:     "按编号查询当前团队已批准外发的 Issue。issue_id 必填，例如 ISSUE-001；未找到返回 found=false，未批准或查询故障返回错误。",
		ArgumentsSchema: `{"issue_id":"ISSUE-001"}`,
	}
}

// ParseIssueArguments 复用本地工具的参数契约：8 KiB、合法 UTF-8、单个 JSON object、
// 拒绝重复/未知字段，并要求 issue_id 精确合法。返回原始编号，不修剪。
func ParseIssueArguments(raw json.RawMessage) (string, error) {
	var args issueArguments
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) || decodeArguments(raw, &args) != nil ||
		!validIssueToolID(args.IssueID) {
		return "", fmt.Errorf("%w: issue parameters are invalid", ErrInvalidArguments)
	}
	return args.IssueID, nil
}

// ValidateIssueToolOutput 验证远端返回的业务 JSON，并复用 Store 的字段约束和内容哈希。
// expectedIssueID 必须来自本端参数；tenantID 必须来自可信身份。
func ValidateIssueToolOutput(raw json.RawMessage, tenantID, expectedIssueID string) (json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > maxIssueToolOutputBytes || !utf8.Valid(raw) {
		return nil, ErrInvalidIssueOutput
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, ErrInvalidIssueOutput
	}
	if err := jsonstrict.Check(trimmed); err != nil ||
		jsonstrict.CheckExactFields(trimmed, &issueToolOutput{}) != nil {
		return nil, ErrInvalidIssueOutput
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawFields); err != nil {
		return nil, ErrInvalidIssueOutput
	}
	// encoding/json 会将缺失的 bool 和 null 都解成零值，不能据此判定未命中。
	issueRaw, hasIssue := rawFields["issue"]
	if !hasIssue || (string(rawFields["found"]) != "true" && string(rawFields["found"]) != "false") {
		return nil, ErrInvalidIssueOutput
	}
	var output issueToolOutput
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&output); err != nil {
		return nil, ErrInvalidIssueOutput
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, ErrInvalidIssueOutput
	}
	if output.SchemaVersion != 1 || output.DataSource != issueDataSource {
		return nil, ErrInvalidIssueOutput
	}
	if !output.Found {
		if !bytes.Equal(bytes.TrimSpace(issueRaw), []byte("null")) || output.Issue != nil {
			return nil, ErrInvalidIssueOutput
		}
		return json.Marshal(output)
	}
	if output.Issue == nil || jsonstrict.CheckExactFields(issueRaw, &issueOutput{}) != nil {
		return nil, ErrInvalidIssueOutput
	}
	// 空字符串可以是合法的未指派人，但缺字段、null 和大小写别名均不属于线路契约。
	var fields map[string]*string
	if json.Unmarshal(issueRaw, &fields) != nil {
		return nil, ErrInvalidIssueOutput
	}
	for _, key := range []string{"issue_id", "title", "description", "kind", "status", "assignee", "content_hash"} {
		if fields[key] == nil {
			return nil, ErrInvalidIssueOutput
		}
	}
	item := store.Issue{
		TenantID: tenantID, IssueID: output.Issue.IssueID, Title: output.Issue.Title,
		Description: output.Issue.Description, Kind: store.IssueKind(output.Issue.Kind),
		Status: store.IssueStatus(output.Issue.Status), Assignee: output.Issue.Assignee,
	}
	if output.Issue.IssueID != expectedIssueID {
		return nil, ErrInvalidIssueOutput
	}
	// IssueContentHash 内部先执行 ValidateIssue，再对通过校验的字段计算摘要。
	hash, err := store.IssueContentHash(item)
	if err != nil || hash != output.Issue.ContentHash {
		return nil, ErrInvalidIssueOutput
	}
	return json.Marshal(output)
}
