package tool

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/document"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/jsonstrict"
	"agent-v2/internal/store"
)

var (
	ErrInvalidDocumentOutput = errors.New("tool: invalid document output")
	ErrInvalidCommitOutput   = errors.New("tool: invalid commit output")
	ErrInvalidErrorLogOutput = errors.New("tool: invalid error log output")
)

// decodeOutput 在整个结果上检查重复键和尾随数据。数组元素保留原始 JSON，
// 避免标准库把缺失、null 和合法零值混为一谈，或把大小写别名覆盖到同一字段。
func decodeOutput(raw json.RawMessage, limit int, target any) bool {
	return len(raw) <= limit && utf8.Valid(raw) && jsonstrict.Check(raw) == nil &&
		jsonstrict.CheckExactFields(raw, target) == nil && json.Unmarshal(raw, target) == nil
}

// 三个工具的数组元素都是固定字段集合，只有文档 heading_path 可显式为 null。
func decodeOutputItem(raw json.RawMessage, target any, keys ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		value, ok := fields[key]
		if !ok || (key != "heading_path" && bytes.Equal(value, []byte("null"))) {
			return false
		}
	}
	if path, ok := fields["heading_path"]; ok {
		var titles []*string
		if json.Unmarshal(path, &titles) != nil || len(titles) > 6 {
			return false
		}
		for _, title := range titles {
			if title == nil || strings.ContainsRune(*title, 0) {
				return false
			}
		}
	}
	return json.Unmarshal(raw, target) == nil
}

// ValidateSearchProjectDocsToolOutput 只验证证据内部一致性；权限和版本批准仍由 Server 判断。
func ValidateSearchProjectDocsToolOutput(raw json.RawMessage) (json.RawMessage, error) {
	var view struct {
		Documents []json.RawMessage `json:"documents"`
		Truncated *bool             `json:"truncated"`
	}
	if !decodeOutput(raw, maxSearchOutputBytes, &view) || view.Documents == nil || view.Truncated == nil ||
		len(view.Documents) > searchLimit || (*view.Truncated && len(view.Documents) == 0) {
		return nil, ErrInvalidDocumentOutput
	}
	// 引用只按三元组匹配；坐标不同不能使同一片段变成两条独立证据。
	type source struct {
		documentID, versionID string
		sequence              int
	}
	seen := make(map[source]bool, len(view.Documents))
	for _, item := range view.Documents {
		var hit DocumentHit
		if !decodeOutputItem(item, &hit, "document_id", "version_id", "sequence", "heading_path",
			"start_byte", "end_byte", "start_line", "end_line", "content", "distance") || !validDocumentHit(hit) {
			return nil, ErrInvalidDocumentOutput
		}
		key := source{hit.DocumentID, hit.VersionID, hit.Sequence}
		if seen[key] {
			return nil, ErrInvalidDocumentOutput
		}
		seen[key] = true
	}
	return raw, nil
}

func validDocumentHit(hit DocumentHit) bool {
	if store.ValidateDocumentVersionIDs(hit.DocumentID, hit.VersionID) != nil ||
		hit.Sequence < 1 || hit.Sequence > document.MaxChunks ||
		hit.StartByte < 0 || hit.EndByte <= hit.StartByte || hit.EndByte > document.MaxSourceBytes ||
		len(hit.Content) != hit.EndByte-hit.StartByte || len(hit.Content) > document.MaxChunkBytes ||
		strings.TrimSpace(hit.Content) == "" || strings.ContainsRune(hit.Content, 0) ||
		hit.StartLine < 1 || hit.StartLine > hit.StartByte+1 || math.IsNaN(hit.Distance) || math.IsInf(hit.Distance, 0) {
		return false
	}
	// 字节坐标为左闭右开，末行指向最后一个字节，结尾换行不再额外计一行。
	return hit.EndLine == hit.StartLine+strings.Count(hit.Content[:len(hit.Content)-1], "\n")
}

// ValidateListRecentCommitsToolOutput 校验仓库、分支、数量和本地 Git 摘要契约。
func ValidateListRecentCommitsToolOutput(raw json.RawMessage, repositoryID string, limit int) (json.RawMessage, error) {
	var view struct {
		SchemaVersion int               `json:"schema_version"`
		DataSource    string            `json:"data_source"`
		RepositoryID  string            `json:"repository_id"`
		Branch        string            `json:"branch"`
		Commits       []json.RawMessage `json:"commits"`
	}
	if !decodeOutput(raw, maxCommitToolOutputBytes, &view) || view.SchemaVersion != 1 ||
		view.DataSource != commitDataSource || !validGitRepositoryToolID(repositoryID) ||
		view.RepositoryID != repositoryID || view.Branch != "main" || view.Commits == nil ||
		limit < 1 || limit > maxCommitLimit || len(view.Commits) > limit {
		return nil, ErrInvalidCommitOutput
	}
	seen := make(map[string]bool, len(view.Commits))
	for _, item := range view.Commits {
		var commit commitOutput
		if !decodeOutputItem(item, &commit, "commit_id", "subject", "committed_at") ||
			!gitrepo.ValidCommitSummary(commit.CommitID, commit.Subject) || seen[commit.CommitID] {
			return nil, ErrInvalidCommitOutput
		}
		if _, err := time.Parse(time.RFC3339, commit.CommittedAt); err != nil ||
			len(commit.CommittedAt) != len("2006-01-02T15:04:05Z") || !strings.HasSuffix(commit.CommittedAt, "Z") {
			return nil, ErrInvalidCommitOutput
		}
		seen[commit.CommitID] = true
	}
	return raw, nil
}

// ValidateSearchErrorLogsToolOutput 只使用可信身份中的团队，按实际返回内容重算摘要。
func ValidateSearchErrorLogsToolOutput(raw json.RawMessage, params store.SearchErrorLogsParams) (json.RawMessage, error) {
	var view struct {
		SchemaVersion int               `json:"schema_version"`
		DataSource    string            `json:"data_source"`
		Logs          []json.RawMessage `json:"logs"`
	}
	if !decodeOutput(raw, maxErrorLogToolOutputBytes, &view) || view.SchemaVersion != 1 ||
		view.DataSource != errorLogDataSource || view.Logs == nil ||
		store.ValidateSearchErrorLogsParams(params) != nil || len(view.Logs) > params.Limit {
		return nil, ErrInvalidErrorLogOutput
	}
	seen := make(map[string]bool, len(view.Logs))
	var previous store.ErrorLog
	for i, item := range view.Logs {
		var entry errorLogOutput
		if !decodeOutputItem(item, &entry, "log_id", "occurred_at", "service", "error_type", "message", "content_hash") ||
			seen[entry.LogID] {
			return nil, ErrInvalidErrorLogOutput
		}
		occurred, err := store.ParseErrorLogTime(entry.OccurredAt)
		if err != nil || store.FormatErrorLogTime(occurred) != entry.OccurredAt ||
			occurred.Before(params.StartTime) || !occurred.Before(params.EndTime) ||
			params.Service != "" && entry.Service != params.Service ||
			params.ErrorType != "" && entry.ErrorType != params.ErrorType ||
			params.Keyword != "" && !strings.Contains(entry.Message, params.Keyword) {
			return nil, ErrInvalidErrorLogOutput
		}
		// 对齐 SQL 的 occurred_at DESC, log_id COLLATE "C" DESC，不重排远端结果。
		if i > 0 && (occurred.After(previous.OccurredAt) ||
			occurred.Equal(previous.OccurredAt) && entry.LogID >= previous.LogID) {
			return nil, ErrInvalidErrorLogOutput
		}
		row := store.ErrorLog{TenantID: params.TenantID, LogID: entry.LogID, OccurredAt: occurred,
			Service: entry.Service, ErrorType: entry.ErrorType, Message: entry.Message}
		hash, err := store.ErrorLogContentHash(row)
		if err != nil || hash != entry.ContentHash {
			return nil, ErrInvalidErrorLogOutput
		}
		seen[entry.LogID] = true
		previous = row
	}
	return raw, nil
}
