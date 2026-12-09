package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/jsonstrict"
)

const (
	envIssueModelAccessAllowlist = "ISSUE_MODEL_ACCESS_ALLOWLIST"
	maxIssueModelAccessBytes     = 64 << 10
	maxIssueModelAccessEntries   = 256
)

// IssueModelAccessVersion 精确绑定团队、Issue 编号与内容哈希。
// 可读取 Issue 不等于可外发给模型；没有匹配条目时不得返回正文。
type IssueModelAccessVersion struct {
	TenantID    string `json:"tenant_id"`
	IssueID     string `json:"issue_id"`
	ContentHash string `json:"content_hash"`
}

func (IssueModelAccessVersion) String() string {
	return "config.IssueModelAccessVersion{redacted}"
}

func (IssueModelAccessVersion) GoString() string {
	return "config.IssueModelAccessVersion{redacted}"
}

// IssueModelAccessAllowlist 只在加载时构造，之后可并发读取。
// nil 与零值均表示没有任何批准；变更需重新加载并重启，不支持热更新。
type IssueModelAccessAllowlist struct {
	entries []IssueModelAccessVersion
}

func (IssueModelAccessAllowlist) String() string {
	return "config.IssueModelAccessAllowlist{redacted}"
}

func (IssueModelAccessAllowlist) GoString() string {
	return "config.IssueModelAccessAllowlist{redacted}"
}

// ForTenant 返回当前团队的批准副本；未知团队或空白名单返回 nil，不回退其他团队。
func (a *IssueModelAccessAllowlist) ForTenant(tenantID string) []IssueModelAccessVersion {
	if a == nil {
		return nil
	}
	var entries []IssueModelAccessVersion
	for _, entry := range a.entries {
		if entry.TenantID == tenantID {
			entries = append(entries, entry)
		}
	}
	return entries
}

// IsApproved 只做精确匹配：团队、编号和内容哈希必须同时一致。
// 内容变化后旧批准自动失效，调用方必须用实际读取的字段重新计算哈希。
func (a *IssueModelAccessAllowlist) IsApproved(tenantID, issueID, contentHash string) bool {
	if a == nil {
		return false
	}
	for _, entry := range a.entries {
		if entry.TenantID == tenantID && entry.IssueID == issueID && entry.ContentHash == contentHash {
			return true
		}
	}
	return false
}

func issueModelAccessAllowlistValue(dotenvValues map[string]string) (*IssueModelAccessAllowlist, error) {
	// 修剪前限制原始字节数；进程环境优先，显式空值清空批准且不回退 .env。
	raw, ok := os.LookupEnv(envIssueModelAccessAllowlist)
	if !ok {
		raw = dotenvValues[envIssueModelAccessAllowlist]
	}
	if len(raw) > maxIssueModelAccessBytes {
		return nil, issueModelAccessConfigError("must not exceed 64 KiB")
	}
	if !utf8.ValidString(raw) {
		return nil, issueModelAccessConfigError("must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if trimmed[0] != '[' {
		return nil, issueModelAccessConfigError("must be a JSON array")
	}

	// 严格检查拒绝重复字段、过深嵌套和第二个 JSON 值；错误不回显原始配置。
	data := []byte(raw)
	if err := jsonstrict.Check(data); err != nil {
		return nil, issueModelAccessConfigError("must contain one valid JSON array without duplicate fields or excessive nesting")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, issueModelAccessConfigError("must be a JSON array")
	}
	if len(items) > maxIssueModelAccessEntries {
		return nil, issueModelAccessConfigError("must not exceed 256 entries")
	}
	if len(items) == 0 {
		return nil, nil
	}

	entries := make([]IssueModelAccessVersion, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		entry, err := decodeIssueModelAccessVersion(item)
		if err != nil {
			// 任一错误都丢弃整份配置，避免部分条目成为意外授权。
			return nil, err
		}
		key := entry.TenantID + "\x00" + entry.IssueID
		if _, duplicate := seen[key]; duplicate {
			return nil, issueModelAccessConfigError("must not contain duplicate tenant/issue entries")
		}
		seen[key] = struct{}{}
		entries = append(entries, entry)
	}
	return &IssueModelAccessAllowlist{entries: entries}, nil
}

func decodeIssueModelAccessVersion(data []byte) (IssueModelAccessVersion, error) {
	var entry IssueModelAccessVersion
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return entry, issueModelAccessConfigError("entries must be JSON objects")
	}
	// 字段名严格匹配，不忽略大小写、不接收未知字段。
	if err := jsonstrict.CheckExactFields(data, &entry); err != nil {
		return entry, issueModelAccessConfigError("entries must use only tenant_id, issue_id and content_hash with exact field names")
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return IssueModelAccessVersion{}, issueModelAccessConfigError("tenant_id, issue_id and content_hash must be strings")
	}

	// 团队与编号只校验、不修剪，防止把批准映射到另一身份或编号。
	if strings.TrimSpace(entry.TenantID) == "" || !utf8.ValidString(entry.TenantID) ||
		strings.ContainsRune(entry.TenantID, 0) || strings.ContainsAny(entry.TenantID, "*?[]") {
		return IssueModelAccessVersion{}, issueModelAccessConfigError("tenant_id must be nonblank UTF-8 without NUL or wildcards")
	}
	// 编号规则与 Store/迁移一致：1～64 字节 ASCII 字母、数字、下划线或连字符。
	if len(entry.IssueID) == 0 || len(entry.IssueID) > 64 ||
		strings.Trim(entry.IssueID, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return IssueModelAccessVersion{}, issueModelAccessConfigError("issue_id must contain 1 to 64 ASCII letters, digits, underscores or hyphens")
	}
	if len(entry.ContentHash) != 64 || strings.Trim(entry.ContentHash, "0123456789abcdef") != "" {
		return IssueModelAccessVersion{}, issueModelAccessConfigError("content_hash must contain 64 lowercase hexadecimal characters")
	}
	return entry, nil
}

// 错误只带固定约束，不包装会泄露配置内容的原始 JSON 错误。
func issueModelAccessConfigError(constraint string) error {
	return fmt.Errorf("config: %s %s", envIssueModelAccessAllowlist, constraint)
}
