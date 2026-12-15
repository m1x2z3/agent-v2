package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Issue 是本机合成 Issue 的只读投影；负责人只是显示名称，不关联账号或权限。
type Issue struct {
	TenantID    string
	IssueID     string
	Title       string
	Description string
	Kind        IssueKind
	Status      IssueStatus
	Assignee    string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// IssueKind / IssueStatus 与迁移中的固定枚举保持一致，不实现流转或编辑。
type IssueKind string
type IssueStatus string

const (
	IssueKindBug         IssueKind = "bug"
	IssueKindRequirement IssueKind = "requirement"

	IssueStatusOpen       IssueStatus = "open"
	IssueStatusInProgress IssueStatus = "in_progress"
	IssueStatusResolved   IssueStatus = "resolved"
	IssueStatusClosed     IssueStatus = "closed"
)

const (
	maxIssueIDBytes          = 64
	maxIssueTitleChars       = 200
	maxIssueDescriptionBytes = 4096
	maxIssueAssigneeChars    = 64
	// issueContentHashDomain 固定外发内容哈希的域，避免与其他 SHA-256 用途混淆。
	issueContentHashDomain = "issue-model-content-v1"
)

var (
	// ErrIssueNotFound 表示当前团队确实没有该编号；不等同于查询故障或外发未批准。
	ErrIssueNotFound = errors.New("store: issue not found")
	// ErrInvalidIssueData 表示数据库中的 Issue 行不满足字段约束或无法安全使用。
	ErrInvalidIssueData = errors.New("store: invalid issue data")
	// ErrIssueNotSeed 表示记录存在但不是只读种子，不能进入模型外发路径。
	ErrIssueNotSeed = errors.New("store: issue is not a seed")
)

// validIssueID 精确校验 1～64 字节 ASCII 字母、数字、下划线或连字符，不修剪。
func validIssueID(value string) bool {
	if len(value) == 0 || len(value) > maxIssueIDBytes {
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

// ValidateIssue 按数据库约束校验 Issue 字段；错误只带字段名，不回显内容。
func ValidateIssue(issue Issue) error {
	if issue.TenantID == "" || !validText(issue.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validIssueID(issue.IssueID) {
		return invalidInput("issue_id")
	}
	if !validText(issue.Title) || strings.TrimSpace(issue.Title) == "" ||
		utf8.RuneCountInString(issue.Title) > maxIssueTitleChars {
		return invalidInput("title")
	}
	if !validText(issue.Description) || strings.TrimSpace(issue.Description) == "" ||
		len(issue.Description) > maxIssueDescriptionBytes {
		return invalidInput("description")
	}
	switch issue.Kind {
	case IssueKindBug, IssueKindRequirement:
	default:
		return invalidInput("kind")
	}
	switch issue.Status {
	case IssueStatusOpen, IssueStatusInProgress, IssueStatusResolved, IssueStatusClosed:
	default:
		return invalidInput("status")
	}
	if !validText(issue.Assignee) || utf8.RuneCountInString(issue.Assignee) > maxIssueAssigneeChars {
		return invalidInput("assignee")
	}
	return nil
}

// IssueContentHash 从实际业务字段计算模型外发内容哈希。
//
// 域标记后按固定顺序编码 issue_id、title、description、kind、status、assignee；
// 每个字段先写大端 uint64 长度，再写原始 UTF-8 字节。不修剪、不归一化，
// 也不包含租户、时间戳或哈希自身，避免内容变化后沿用旧批准。
func IssueContentHash(issue Issue) (string, error) {
	if err := ValidateIssue(issue); err != nil {
		return "", err
	}
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(issueContentHashDomain))
	writeIssueHashField(hasher, issue.IssueID)
	writeIssueHashField(hasher, issue.Title)
	writeIssueHashField(hasher, issue.Description)
	writeIssueHashField(hasher, string(issue.Kind))
	writeIssueHashField(hasher, string(issue.Status))
	writeIssueHashField(hasher, issue.Assignee)
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// writeIssueHashField 写入长度前缀和原始字节；长度只由调用方决定，不做额外截断。
func writeIssueHashField(hasher interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = hasher.Write(length[:])
	_, _ = hasher.Write([]byte(value))
}

// GetIssue 按可信团队与编号精确查询，一次 SQL 同时限定两个键。
// 参数只校验不修剪；不存在与查询/数据故障分开返回，不把异常伪装成未找到。
func (s *Store) GetIssue(ctx context.Context, tenantID, issueID string) (Issue, error) {
	if tenantID == "" || !validText(tenantID) {
		return Issue{}, invalidInput("tenant_id")
	}
	if !validIssueID(issueID) {
		return Issue{}, invalidInput("issue_id")
	}
	if err := ctx.Err(); err != nil {
		return Issue{}, fmt.Errorf("store: get issue: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return Issue{}, errors.New("store: get issue failed")
	}

	issue := Issue{TenantID: tenantID, IssueID: issueID}
	var kind, status, source string
	err := s.pool.QueryRow(opCtx, `
		select title, description, kind, status, coalesce(assignee, ''), created_at, updated_at, source
		from issues
		where tenant_id = $1 and issue_id = $2`,
		tenantID, issueID,
	).Scan(&issue.Title, &issue.Description, &kind, &status, &issue.Assignee, &issue.CreatedAt, &issue.UpdatedAt, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return Issue{}, ErrIssueNotFound
	}
	if err != nil {
		// 复用安全数据库错误包装：保留原始查询错误与 Context 分类，
		// 格式化时不输出可能含用户数据的 SQL 诊断。
		return Issue{}, &claimDBError{op: "get issue", cause: err, context: opCtx.Err()}
	}
	switch source {
	case "seed":
		// 只有种子记录可以继续进入哈希和外发批准。
	case "created":
		return Issue{}, ErrIssueNotSeed
	default:
		return Issue{}, fmt.Errorf("%w: stored source", ErrInvalidIssueData)
	}

	issue.Kind = IssueKind(kind)
	issue.Status = IssueStatus(status)
	// 读取后重新校验，不能把越界或非法枚举的行交给工具或模型。
	if err := ValidateIssue(issue); err != nil {
		return Issue{}, fmt.Errorf("%w: stored row", ErrInvalidIssueData)
	}
	return issue, nil
}
