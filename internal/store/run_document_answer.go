package store

import (
	"bytes"
	"encoding/json"
	"errors"

	"agent-v2/internal/jsonstrict"
)

// RunMode 是持久化的执行模式；零值仅在入参中兼容为 auto。
type RunMode string

const (
	RunModeAuto        RunMode = "auto"
	RunModeDocuments   RunMode = "documents"
	RunModeCreateIssue RunMode = "create_issue"

	maxDocumentAnswerBytes = 32 << 10
)

// DocumentAnswer 是 Store 自己的快照契约，不依赖 Agent，也不保存答案正文。
type DocumentAnswer struct {
	Status    string             `json:"status"`
	Reason    string             `json:"reason,omitempty"`
	Citations []DocumentCitation `json:"citations"`
}

// DocumentCitation 保留本次检索的来源位置，不关联文档当前版本或再次查询文档。
type DocumentCitation struct {
	DocumentID  string   `json:"document_id"`
	VersionID   string   `json:"version_id"`
	Sequence    int      `json:"sequence"`
	HeadingPath []string `json:"heading_path"`
	StartByte   int      `json:"start_byte"`
	EndByte     int      `json:"end_byte"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
}

func normalizeRunMode(mode RunMode) (RunMode, error) {
	if mode == "" {
		return RunModeAuto, nil
	}
	if mode != RunModeAuto && mode != RunModeDocuments && mode != RunModeCreateIssue {
		return "", invalidInput("mode")
	}
	return mode, nil
}

// encodeDocumentAnswer 校验可存储的形状与序列化上限，不承担证据真实性判断。
// 引用是否来自本次实际检索由 Agent 校验，Store 不反向依赖执行层。
func encodeDocumentAnswer(answer *DocumentAnswer) ([]byte, error) {
	if answer == nil {
		return nil, nil
	}
	bad := invalidInput("document_answer")
	if answer.Citations == nil {
		return nil, bad
	}
	switch answer.Status {
	case "answered":
		if answer.Reason != "" || len(answer.Citations) < 1 || len(answer.Citations) > 3 {
			return nil, bad
		}
	case "refused":
		if (answer.Reason != "no_results" && answer.Reason != "insufficient_evidence") || len(answer.Citations) != 0 {
			return nil, bad
		}
	default:
		return nil, bad
	}
	type identity struct {
		document, version string
		sequence          int
	}
	seen := make(map[identity]bool, len(answer.Citations))
	for _, c := range answer.Citations {
		if validateDocumentIdentity("snapshot", c.DocumentID, c.VersionID) != nil ||
			c.Sequence < 1 || c.Sequence > documentMaxChunks ||
			c.HeadingPath == nil || len(c.HeadingPath) > 6 ||
			c.StartByte < 0 || c.EndByte <= c.StartByte || c.EndByte > documentMaxBytes ||
			c.EndByte-c.StartByte > documentChunkMaxBytes ||
			c.StartLine < 1 || c.EndLine < c.StartLine || c.EndLine > documentMaxBytes {
			return nil, bad
		}
		key := identity{c.DocumentID, c.VersionID, c.Sequence}
		if seen[key] {
			return nil, bad
		}
		seen[key] = true
		for _, heading := range c.HeadingPath {
			if len(heading) > maxDocumentAnswerBytes || !validText(heading) {
				return nil, bad
			}
		}
	}
	raw, err := json.Marshal(answer)
	if err != nil || len(raw) > maxDocumentAnswerBytes {
		return nil, bad
	}
	return raw, nil
}

func cloneDocumentAnswer(answer *DocumentAnswer) *DocumentAnswer {
	if answer == nil {
		return nil
	}
	cloned := *answer
	cloned.Citations = make([]DocumentCitation, len(answer.Citations))
	for i, c := range answer.Citations {
		cloned.Citations[i] = c
		cloned.Citations[i].HeadingPath = append([]string{}, c.HeadingPath...)
	}
	return &cloned
}

// decodeRunDocumentAnswer 读取历史快照时重新检查形状和模式，不用零值掩盖缺失字段。
// jsonb 输出会增加排版空格；32 KiB 按与写入相同的规范 JSON 编码计量。
func decodeRunDocumentAnswer(mode RunMode, status RunStatus, raw []byte) (*DocumentAnswer, error) {
	bad := errors.New("store: get run document answer is invalid")
	if mode == RunModeCreateIssue {
		if raw != nil {
			return nil, bad
		}
		return nil, nil
	}
	if mode != RunModeAuto && mode != RunModeDocuments {
		return nil, bad
	}
	if mode != RunModeDocuments || status != RunStatusSucceeded {
		if raw != nil {
			return nil, bad
		}
		return nil, nil
	}
	// 先限制解码工作量，再检查精确字段。错误必须固定，不能包装可能含标题或未知 key 的错误。
	if len(raw) == 0 || len(raw) > 2*maxDocumentAnswerBytes || jsonstrict.Check(raw) != nil ||
		!validToolJSON(raw) {
		return nil, bad
	}
	var answer DocumentAnswer
	if jsonstrict.CheckExactFields(raw, &answer) != nil || json.Unmarshal(raw, &answer) != nil {
		return nil, bad
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || !presentSnapshotFields(fields, "status", "citations") {
		return nil, bad
	}
	// 回答不保存 reason，拒答必须显式携带有效原因，不能把 null 当作省略。
	if answer.Status == "answered" && len(fields) != 2 ||
		answer.Status == "refused" && !presentSnapshotFields(fields, "reason") {
		return nil, bad
	}
	var citations []json.RawMessage
	if json.Unmarshal(fields["citations"], &citations) != nil {
		return nil, bad
	}
	for _, rawCitation := range citations {
		var citation DocumentCitation
		if jsonstrict.CheckExactFields(rawCitation, &citation) != nil {
			return nil, bad
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(rawCitation, &fields) != nil ||
			!presentSnapshotFields(fields, "document_id", "version_id", "sequence", "heading_path",
				"start_byte", "end_byte", "start_line", "end_line") {
			return nil, bad
		}
		// 标准库会把 []string 中的 null 变成空字符串，额外区分损坏元素与合法空标题。
		var headings []*string
		if json.Unmarshal(fields["heading_path"], &headings) != nil {
			return nil, bad
		}
		for _, heading := range headings {
			if heading == nil {
				return nil, bad
			}
		}
	}
	if _, err := encodeDocumentAnswer(&answer); err != nil {
		return nil, bad
	}
	return &answer, nil
}

func presentSnapshotFields(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		value, ok := fields[name]
		if !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return false
		}
	}
	return true
}
