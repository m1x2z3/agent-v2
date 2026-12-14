package agent

import (
	"encoding/json"
	"errors"

	"agent-v2/internal/document"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

const (
	DocumentStatusAnswered             = structuredoutput.DocumentStatusAnswered
	DocumentStatusRefused              = "refused"
	DocumentReasonNoResults            = "no_results"
	DocumentReasonInsufficientEvidence = "insufficient_evidence"

	opValidate = "validate"
)

var (
	errInvalidDocumentEvidence = errors.New("agent: document search output is invalid")
	errInvalidDocumentCitation = errors.New("agent: citation is not in the supplied document evidence")
)

// DocumentCitation 是已匹配到本次证据的引用；定位信息只来自工具，不接受模型指定。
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

// DocumentAnswer 是文档模式的结果元数据，不替代原有的 answer 字符串。
type DocumentAnswer struct {
	Status    string             `json:"status"`
	Reason    string             `json:"reason,omitempty"`
	Citations []DocumentCitation `json:"citations"`
}

// parseDocumentAnalysis 在任何检索前复用既有查询规范，不维护第二份长度或字符规则。
func parseDocumentAnalysis(raw string) (structuredoutput.DocumentAnalysis, error) {
	analysis, err := structuredoutput.DecodeDocumentAnalysis(raw)
	if err != nil {
		return structuredoutput.DocumentAnalysis{}, &StageError{Stage: StageAnalysis, Op: opDecode, Err: err}
	}
	query, err := document.NormalizeSearchQuery(analysis.SearchQuery)
	if err != nil {
		return structuredoutput.DocumentAnalysis{}, &StageError{Stage: StageAnalysis, Op: opDecode, Err: err}
	}
	analysis.SearchQuery = query
	return analysis, nil
}

// decodeDocumentEvidence 只读取 Executor 实际返回的 JSON 快照，不能传入裁剪前 Store 的候选。
// 生产链由 MCP Client 先校验远端证据；损坏或缺失结果仍必须失败，不能伪装成无候选。
func decodeDocumentEvidence(raw json.RawMessage) (tool.SearchOutput, error) {
	var evidence tool.SearchOutput
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence.Documents == nil {
		return tool.SearchOutput{}, &StageError{Stage: StageTool, Op: opDecode, Err: errInvalidDocumentEvidence}
	}
	return evidence, nil
}

// noDocumentResults 仅供已成功检索且候选为空时使用；调用方应跳过回答模型。
func noDocumentResults() (structuredoutput.FinalAnswer, DocumentAnswer) {
	return structuredoutput.FinalAnswer{Answer: "未检索到可用于回答该问题的文档片段。"}, DocumentAnswer{
		Status: DocumentStatusRefused, Reason: DocumentReasonNoResults,
		Citations: []DocumentCitation{},
	}
}

// resolveDocumentAnswer 处理非空证据下的模型输出。结构错误是 decode，语义或引用错误是 validate；
// 两类错误都不返回部分答案，也不能降级为成功拒答。
func resolveDocumentAnswer(raw string, evidence tool.SearchOutput) (structuredoutput.FinalAnswer, DocumentAnswer, error) {
	if len(evidence.Documents) == 0 {
		return structuredoutput.FinalAnswer{}, DocumentAnswer{}, &StageError{
			Stage: StageTool, Op: opDecode, Err: errInvalidDocumentEvidence,
		}
	}
	answer, err := structuredoutput.DecodeDocumentAnswer(raw)
	if err != nil {
		op := opDecode
		if errors.Is(err, structuredoutput.ErrInvalidSemantics) {
			op = opValidate
		}
		return structuredoutput.FinalAnswer{}, DocumentAnswer{}, &StageError{Stage: StageAnswer, Op: op, Err: err}
	}
	if answer.Status == structuredoutput.DocumentStatusInsufficientEvidence {
		return structuredoutput.FinalAnswer{Answer: "当前检索到的文档证据不足，无法可靠回答该问题。"}, DocumentAnswer{
			Status: DocumentStatusRefused, Reason: DocumentReasonInsufficientEvidence,
			Citations: []DocumentCitation{},
		}, nil
	}

	citations := make([]DocumentCitation, 0, len(answer.Citations))
	for _, ref := range answer.Citations {
		// 数量最多三个，直接按精确三元组匹配即可；不凭文档名放行旧版本或其他片段，
		// 不重新查询数据库，以免文档更新改变本次已经交给模型的证据快照。
		found := false
		for _, hit := range evidence.Documents {
			if ref.DocumentID != hit.DocumentID || ref.VersionID != hit.VersionID || ref.Sequence != hit.Sequence {
				continue
			}
			headings := make([]string, len(hit.HeadingPath))
			copy(headings, hit.HeadingPath)
			citations = append(citations, DocumentCitation{
				DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
				HeadingPath: headings, StartByte: hit.StartByte, EndByte: hit.EndByte,
				StartLine: hit.StartLine, EndLine: hit.EndLine,
			})
			found = true
			break
		}
		if !found {
			return structuredoutput.FinalAnswer{}, DocumentAnswer{}, &StageError{
				Stage: StageAnswer, Op: opValidate, Err: errInvalidDocumentCitation,
			}
		}
	}
	return structuredoutput.FinalAnswer{Answer: answer.Answer}, DocumentAnswer{
		Status: DocumentStatusAnswered, Citations: citations,
	}, nil
}
