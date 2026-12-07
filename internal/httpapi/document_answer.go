package httpapi

import (
	"slices"

	"agent-v2/internal/agent"
	"agent-v2/internal/store"
)

// HTTP 使用自己的元数据契约，避免直接序列化执行层或存储层的内部结构。
type documentAnswerResponse struct {
	Status    string                     `json:"status"`
	Reason    string                     `json:"reason,omitempty"`
	Citations []documentCitationResponse `json:"citations"`
}

type documentCitationResponse struct {
	DocumentID  string   `json:"document_id"`
	VersionID   string   `json:"version_id"`
	Sequence    int      `json:"sequence"`
	HeadingPath []string `json:"heading_path"`
	StartByte   int      `json:"start_byte"`
	EndByte     int      `json:"end_byte"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
}

// 临时 /agent 请求只映射已验证的 Agent 结果，不经过 Store，也不产生持久化副作用。
func documentAnswerFromAgent(answer *agent.DocumentAnswer) *documentAnswerResponse {
	if answer == nil {
		return nil
	}
	out := &documentAnswerResponse{Status: answer.Status, Reason: answer.Reason}
	if answer.Citations != nil {
		out.Citations = make([]documentCitationResponse, len(answer.Citations))
	}
	for i, c := range answer.Citations {
		out.Citations[i] = documentCitationResponse{
			DocumentID: c.DocumentID, VersionID: c.VersionID, Sequence: c.Sequence,
			HeadingPath: slices.Clone(c.HeadingPath), StartByte: c.StartByte, EndByte: c.EndByte,
			StartLine: c.StartLine, EndLine: c.EndLine,
		}
	}
	return out
}

// 持久化入口显式转换两层 DTO；复制嵌套切片并保留 nil/空数组的区别，让 Store 校验原始形状。
func documentAnswerForStore(answer *agent.DocumentAnswer) *store.DocumentAnswer {
	if answer == nil {
		return nil
	}
	out := &store.DocumentAnswer{Status: answer.Status, Reason: answer.Reason}
	if answer.Citations != nil {
		out.Citations = make([]store.DocumentCitation, len(answer.Citations))
	}
	for i, c := range answer.Citations {
		out.Citations[i] = store.DocumentCitation{
			DocumentID: c.DocumentID, VersionID: c.VersionID, Sequence: c.Sequence,
			HeadingPath: slices.Clone(c.HeadingPath), StartByte: c.StartByte, EndByte: c.EndByte,
			StartLine: c.StartLine, EndLine: c.EndLine,
		}
	}
	return out
}

// 历史响应只映射数据库快照，不重新检索或调用 Agent 补造引用。
func documentAnswerFromStore(answer *store.DocumentAnswer) *documentAnswerResponse {
	if answer == nil {
		return nil
	}
	out := &documentAnswerResponse{Status: answer.Status, Reason: answer.Reason}
	if answer.Citations != nil {
		out.Citations = make([]documentCitationResponse, len(answer.Citations))
	}
	for i, c := range answer.Citations {
		out.Citations[i] = documentCitationResponse{
			DocumentID: c.DocumentID, VersionID: c.VersionID, Sequence: c.Sequence,
			HeadingPath: slices.Clone(c.HeadingPath), StartByte: c.StartByte, EndByte: c.EndByte,
			StartLine: c.StartLine, EndLine: c.EndLine,
		}
	}
	return out
}
