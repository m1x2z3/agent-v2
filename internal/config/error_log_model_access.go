package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/auth"
	"agent-v2/internal/jsonstrict"
)

const (
	envErrorLogSearchTimeout     = "ERROR_LOG_SEARCH_TIMEOUT"
	envErrorLogModelAccess       = "ERROR_LOG_MODEL_ACCESS_ALLOWLIST"
	defaultErrorLogSearchTimeout = 5 * time.Second
	maxErrorLogAccessBytes       = 256 << 10
	maxErrorLogAccessEntries     = 2048
)

// ErrorLogModelAccessApproval 精确绑定团队、日志编号与实际内容哈希。
// 可查询日志不等于可外发给模型；同团队同编号只允许一项哈希批准。
type ErrorLogModelAccessApproval struct {
	TenantID    string `json:"tenant_id"`
	LogID       string `json:"log_id"`
	ContentHash string `json:"content_hash"`
}

func (ErrorLogModelAccessApproval) String() string {
	return "config.ErrorLogModelAccessApproval{redacted}"
}

func (ErrorLogModelAccessApproval) GoString() string {
	return "config.ErrorLogModelAccessApproval{redacted}"
}

// ErrorLogModelAccessAllowlist 只在加载时构造，之后可并发读取。
// nil 与零值均无批准；它不查库、不建立日志或改变团队归属。
type ErrorLogModelAccessAllowlist struct {
	entries []ErrorLogModelAccessApproval
}

func (ErrorLogModelAccessAllowlist) String() string {
	return "config.ErrorLogModelAccessAllowlist{redacted}"
}

func (ErrorLogModelAccessAllowlist) GoString() string {
	return "config.ErrorLogModelAccessAllowlist{redacted}"
}

// IsApproved 只做三元组精确匹配；缺失或不同团队/编号/哈希均为未批准。
func (a *ErrorLogModelAccessAllowlist) IsApproved(tenantID, logID, contentHash string) bool {
	if a == nil {
		return false
	}
	for _, entry := range a.entries {
		if entry.TenantID == tenantID && entry.LogID == logID && entry.ContentHash == contentHash {
			return true
		}
	}
	return false
}

// errorLogSearchTimeoutValue 解析日志 Reader 的总预算，默认 5s 且必须为正。
func errorLogSearchTimeoutValue(dotenvValues map[string]string) (time.Duration, error) {
	return durationValue(envErrorLogSearchTimeout, dotenvValues, defaultErrorLogSearchTimeout)
}

func errorLogModelAccessValue(dotenvValues map[string]string) (*ErrorLogModelAccessAllowlist, error) {
	// 修剪前限制原始字节；进程环境优先，显式空值覆盖 .env 且不回退。
	raw, ok := os.LookupEnv(envErrorLogModelAccess)
	if !ok {
		raw = dotenvValues[envErrorLogModelAccess]
	}
	if len(raw) > maxErrorLogAccessBytes {
		return nil, errorLogAccessError("must not exceed 256 KiB")
	}
	if !utf8.ValidString(raw) {
		return nil, errorLogAccessError("must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil, nil
	}
	if trimmed == "null" || trimmed[0] != '[' {
		return nil, errorLogAccessError("must be a JSON array")
	}
	if err := jsonstrict.Check([]byte(trimmed)); err != nil {
		return nil, errorLogAccessError(
			"must contain one valid JSON array without duplicate fields or excessive nesting")
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, errorLogAccessError("must be a JSON array")
	}
	if len(items) > maxErrorLogAccessEntries {
		return nil, errorLogAccessError("must not exceed 2048 entries")
	}
	if len(items) == 0 {
		return nil, nil
	}

	entries := make([]ErrorLogModelAccessApproval, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		entry, err := decodeErrorLogModelAccess(item)
		if err != nil {
			return nil, err
		}
		key := entry.TenantID + "\x00" + entry.LogID
		if _, duplicate := seen[key]; duplicate {
			return nil, errorLogAccessError("must not contain duplicate tenant/log entries")
		}
		seen[key] = struct{}{}
		entries = append(entries, entry)
	}
	return &ErrorLogModelAccessAllowlist{entries: entries}, nil
}

func decodeErrorLogModelAccess(data []byte) (ErrorLogModelAccessApproval, error) {
	var entry ErrorLogModelAccessApproval
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return entry, errorLogAccessError("entries must be JSON objects")
	}
	if err := jsonstrict.CheckExactFields(data, &entry); err != nil {
		return entry, errorLogAccessError(
			"entries must use only tenant_id, log_id and content_hash with exact field names")
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return ErrorLogModelAccessApproval{}, errorLogAccessError(
			"tenant_id, log_id and content_hash must be strings")
	}
	if len(entry.TenantID) > auth.MaxTokenBytes || strings.TrimSpace(entry.TenantID) == "" ||
		!utf8.ValidString(entry.TenantID) || strings.ContainsRune(entry.TenantID, 0) ||
		strings.ContainsAny(entry.TenantID, "*?[]") {
		return ErrorLogModelAccessApproval{}, errorLogAccessError(
			"tenant_id must be one nonblank UTF-8 team ID without NUL or wildcards")
	}
	if !validErrorLogConfigID(entry.LogID) {
		return ErrorLogModelAccessApproval{}, errorLogAccessError(
			"log_id must contain 1 to 64 ASCII letters, digits, underscores or hyphens")
	}
	if len(entry.ContentHash) != 64 || strings.Trim(entry.ContentHash, "0123456789abcdef") != "" {
		return ErrorLogModelAccessApproval{}, errorLogAccessError(
			"content_hash must contain 64 lowercase hexadecimal characters")
	}
	return entry, nil
}

// validErrorLogConfigID 与日志表约束保持一致，只校验不修剪。
func validErrorLogConfigID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	return strings.Trim(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func errorLogAccessError(constraint string) error {
	return fmt.Errorf("config: %s %s", envErrorLogModelAccess, constraint)
}
