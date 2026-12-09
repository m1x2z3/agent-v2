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
	envDocumentModelAccessAllowlist = "DOCUMENT_MODEL_ACCESS_ALLOWLIST"
	maxDocumentModelAccessBytes     = 64 << 10
	maxDocumentModelAccessEntries   = 256
)

// DocumentModelAccessVersion 精确绑定团队、文档与版本，不支持模式匹配。
// ForTenant 返回值副本，修改它不会改变已加载的批准范围。
type DocumentModelAccessVersion struct {
	TenantID   string `json:"tenant_id"`
	DocumentID string `json:"document_id"`
	VersionID  string `json:"version_id"`
}

func (DocumentModelAccessVersion) String() string {
	return "config.DocumentModelAccessVersion{redacted}"
}

func (DocumentModelAccessVersion) GoString() string {
	return "config.DocumentModelAccessVersion{redacted}"
}

// DocumentModelAccessAllowlist 只在加载时构造，之后可并发读取。
// 模型访问指文档片段可以放入对话模型请求，不代表模型可主动查询数据库。
// 不暴露内部切片或修改方法；nil 和零值均表示没有批准，变更配置需重新加载并重启。
type DocumentModelAccessAllowlist struct {
	entries []DocumentModelAccessVersion
}

func (DocumentModelAccessAllowlist) String() string {
	return "config.DocumentModelAccessAllowlist{redacted}"
}

func (DocumentModelAccessAllowlist) GoString() string {
	return "config.DocumentModelAccessAllowlist{redacted}"
}

// ForTenant 只返回当前团队的版本副本；未知团队或空白名单返回 nil，不回退其他团队。
// 调用方仍需在 SQL 排序及 Top-K 前限定当前生效版本，不能把本方法当成检索后过滤。
func (a *DocumentModelAccessAllowlist) ForTenant(tenantID string) []DocumentModelAccessVersion {
	if a == nil {
		return nil
	}
	var versions []DocumentModelAccessVersion
	for _, entry := range a.entries {
		if entry.TenantID == tenantID {
			versions = append(versions, entry)
		}
	}
	return versions
}

func documentModelAccessAllowlistValue(dotenvValues map[string]string) (*DocumentModelAccessAllowlist, error) {
	// 必须在修剪前限制原始字节数，因此不使用会先 TrimSpace 的 lookup。
	// 保持进程环境优先；显式空值会清空批准，不能回退到 .env 中的授权。
	raw, ok := os.LookupEnv(envDocumentModelAccessAllowlist)
	if !ok {
		raw = dotenvValues[envDocumentModelAccessAllowlist]
	}
	if len(raw) > maxDocumentModelAccessBytes {
		return nil, documentModelAccessConfigError("must not exceed 64 KiB")
	}
	if !utf8.ValidString(raw) {
		return nil, documentModelAccessConfigError("must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if trimmed[0] != '[' {
		return nil, documentModelAccessConfigError("must be a JSON array")
	}

	// 复用严格检查，拒绝重复字段、过深嵌套和第二个 JSON 值。
	// 底层错误可能携带用户填写的 key 或正文片段，只返回固定约束。
	data := []byte(raw)
	if err := jsonstrict.Check(data); err != nil {
		return nil, documentModelAccessConfigError("must contain one valid JSON array without duplicate fields or excessive nesting")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, documentModelAccessConfigError("must be a JSON array")
	}
	if len(items) > maxDocumentModelAccessEntries {
		return nil, documentModelAccessConfigError("must not exceed 256 entries")
	}
	if len(items) == 0 {
		return nil, nil
	}

	entries := make([]DocumentModelAccessVersion, 0, len(items))
	seen := make(map[DocumentModelAccessVersion]struct{}, len(items))
	for _, item := range items {
		entry, err := decodeDocumentModelAccessVersion(item)
		if err != nil {
			// 任何一项失败都丢弃整份配置，不能让前面的合法项成为部分授权。
			return nil, err
		}
		if _, duplicate := seen[entry]; duplicate {
			return nil, documentModelAccessConfigError("must not contain duplicate tenant/document/version entries")
		}
		seen[entry] = struct{}{}
		entries = append(entries, entry)
	}
	return &DocumentModelAccessAllowlist{entries: entries}, nil
}

func decodeDocumentModelAccessVersion(data []byte) (DocumentModelAccessVersion, error) {
	var entry DocumentModelAccessVersion
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return entry, documentModelAccessConfigError("entries must be JSON objects")
	}
	// encoding/json 的字段匹配默认忽略大小写，不能仅靠结构体解码拒绝未知字段。
	if err := jsonstrict.CheckExactFields(data, &entry); err != nil {
		return entry, documentModelAccessConfigError("entries must use only tenant_id, document_id and version_id with exact field names")
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return DocumentModelAccessVersion{}, documentModelAccessConfigError("tenant_id, document_id and version_id must be strings")
	}

	// 身份只校验、不修剪或大小写归一化，防止把一项批准映射成另一团队或版本。
	if strings.TrimSpace(entry.TenantID) == "" || !utf8.ValidString(entry.TenantID) ||
		strings.ContainsRune(entry.TenantID, 0) || strings.ContainsAny(entry.TenantID, "*?[]") {
		return DocumentModelAccessVersion{}, documentModelAccessConfigError("tenant_id must be nonblank UTF-8 without NUL or wildcards")
	}
	// 文档与版本格式对齐 Store 的持久化约束，不接受 URL、任意摘要或通配符。
	if len(entry.DocumentID) == 0 || len(entry.DocumentID) > 128 ||
		strings.Trim(entry.DocumentID, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-") != "" {
		return DocumentModelAccessVersion{}, documentModelAccessConfigError("document_id must contain 1 to 128 ASCII letters, digits, dots, underscores or hyphens")
	}
	if len(entry.VersionID) != 64 || strings.Trim(entry.VersionID, "0123456789abcdef") != "" {
		return DocumentModelAccessVersion{}, documentModelAccessConfigError("version_id must contain 64 lowercase hexadecimal characters")
	}
	return entry, nil
}

// constraint 只能由本文件的固定文字提供；不包装会泄露配置内容的原始 JSON 错误。
func documentModelAccessConfigError(constraint string) error {
	return fmt.Errorf("config: %s %s", envDocumentModelAccessAllowlist, constraint)
}
