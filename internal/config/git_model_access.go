package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/auth"
	"agent-v2/internal/jsonstrict"
)

const (
	envGitModelAccessAllowlist = "GIT_MODEL_ACCESS_ALLOWLIST"
	maxGitModelAccessBytes     = 64 << 10
	maxGitModelAccessEntries   = 256
)

// GitModelAccessApproval 精确绑定团队、仓库和完整提交 ID。
// 仓库已登记不等于可外发；同团队不同仓库也不能复用同一提交的批准。
type GitModelAccessApproval struct {
	TenantID     string `json:"tenant_id"`
	RepositoryID string `json:"repository_id"`
	CommitID     string `json:"commit_id"`
}

func (GitModelAccessApproval) String() string {
	return "config.GitModelAccessApproval{redacted}"
}

func (GitModelAccessApproval) GoString() string {
	return "config.GitModelAccessApproval{redacted}"
}

// GitModelAccessAllowlist 只在加载时构造，之后可并发读取。
// nil 与零值均表示无批准；它不建立、启用或改变仓库归属，也不查库。
type GitModelAccessAllowlist struct {
	entries []GitModelAccessApproval
}

func (GitModelAccessAllowlist) String() string {
	return "config.GitModelAccessAllowlist{redacted}"
}

func (GitModelAccessAllowlist) GoString() string {
	return "config.GitModelAccessAllowlist{redacted}"
}

// IsApproved 只做三元组精确匹配；缺失或不同团队/仓库/提交均为未批准。
func (a *GitModelAccessAllowlist) IsApproved(tenantID, repositoryID, commitID string) bool {
	if a == nil {
		return false
	}
	for _, entry := range a.entries {
		if entry.TenantID == tenantID && entry.RepositoryID == repositoryID && entry.CommitID == commitID {
			return true
		}
	}
	return false
}

// ForRepository 返回当前团队和仓库的批准副本，便于整批结果逐条检查。
// 调用方仍须先用实际团队/仓库查询启用记录，批准不能建立仓库。
func (a *GitModelAccessAllowlist) ForRepository(tenantID, repositoryID string) []GitModelAccessApproval {
	if a == nil {
		return nil
	}
	var entries []GitModelAccessApproval
	for _, entry := range a.entries {
		if entry.TenantID == tenantID && entry.RepositoryID == repositoryID {
			entries = append(entries, entry)
		}
	}
	return entries
}

func gitModelAccessAllowlistValue(dotenvValues map[string]string) (*GitModelAccessAllowlist, error) {
	// 修剪前限制原始字节；进程环境优先，显式空值覆盖 .env 且不回退。
	raw, ok := os.LookupEnv(envGitModelAccessAllowlist)
	if !ok {
		raw = dotenvValues[envGitModelAccessAllowlist]
	}
	if len(raw) > maxGitModelAccessBytes {
		return nil, gitModelAccessConfigError("must not exceed 64 KiB")
	}
	if !utf8.ValidString(raw) {
		return nil, gitModelAccessConfigError("must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil, nil
	}
	if trimmed == "null" || trimmed[0] != '[' {
		return nil, gitModelAccessConfigError("must be a JSON array")
	}
	if err := jsonstrict.Check([]byte(trimmed)); err != nil {
		return nil, gitModelAccessConfigError(
			"must contain one valid JSON array without duplicate fields or excessive nesting")
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, gitModelAccessConfigError("must be a JSON array")
	}
	if len(items) > maxGitModelAccessEntries {
		return nil, gitModelAccessConfigError("must not exceed 256 entries")
	}
	if len(items) == 0 {
		return nil, nil
	}

	entries := make([]GitModelAccessApproval, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		entry, err := decodeGitModelAccessApproval(item)
		if err != nil {
			// 任一条目非法都丢弃整份配置，不允许部分批准。
			return nil, err
		}
		key := entry.TenantID + "\x00" + entry.RepositoryID + "\x00" + entry.CommitID
		if _, duplicate := seen[key]; duplicate {
			return nil, gitModelAccessConfigError("must not contain duplicate tenant/repository/commit entries")
		}
		seen[key] = struct{}{}
		entries = append(entries, entry)
	}
	return &GitModelAccessAllowlist{entries: entries}, nil
}

func decodeGitModelAccessApproval(data []byte) (GitModelAccessApproval, error) {
	var entry GitModelAccessApproval
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return entry, gitModelAccessConfigError("entries must be JSON objects")
	}
	if err := jsonstrict.CheckExactFields(data, &entry); err != nil {
		return entry, gitModelAccessConfigError(
			"entries must use only tenant_id, repository_id and commit_id with exact field names")
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return GitModelAccessApproval{}, gitModelAccessConfigError("tenant_id, repository_id and commit_id must be strings")
	}
	// 团队与仓库只校验不修剪，防止批准被映射到其他归属。
	if len(entry.TenantID) > auth.MaxTokenBytes || strings.TrimSpace(entry.TenantID) == "" ||
		!utf8.ValidString(entry.TenantID) || strings.ContainsRune(entry.TenantID, 0) ||
		strings.ContainsAny(entry.TenantID, "*?[]") {
		return GitModelAccessApproval{}, gitModelAccessConfigError(
			"tenant_id must be one nonblank UTF-8 team ID without NUL or wildcards")
	}
	if !validGitRepositoryConfigID(entry.RepositoryID) {
		return GitModelAccessApproval{}, gitModelAccessConfigError(
			"repository_id must match [a-z0-9][a-z0-9_-]{0,63}")
	}
	if len(entry.CommitID) != 40 || strings.Trim(entry.CommitID, "0123456789abcdef") != "" {
		return GitModelAccessApproval{}, gitModelAccessConfigError(
			"commit_id must contain 40 lowercase hexadecimal characters")
	}
	return entry, nil
}

// validGitRepositoryConfigID 与仓库表约束保持一致。
func validGitRepositoryConfigID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	c := value[0]
	if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func gitModelAccessConfigError(constraint string) error {
	return fmt.Errorf("config: %s %s", envGitModelAccessAllowlist, constraint)
}
