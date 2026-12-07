package structuredoutput

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	DocumentStatusAnswered             = "answered"
	DocumentStatusInsufficientEvidence = "insufficient_evidence"
	maxDocumentCitations               = 3
)

// DocumentAnalysis 是文档模式的分析结果；查询长度和规范化由 Agent 复用检索器规则处理。
type DocumentAnalysis struct {
	Summary     string `json:"summary"`
	SearchQuery string `json:"search_query"`
}

// CitationReference 只是模型声称使用的片段身份，不包含可信来源坐标，也不代表已通过校验。
type CitationReference struct {
	DocumentID string `json:"document_id"`
	VersionID  string `json:"version_id"`
	Sequence   int    `json:"sequence"`
}

// DocumentAnswer 是不可信的模型回答；引用必须再与本次实际工具输出匹配才能返回给用户。
type DocumentAnswer struct {
	Status    string              `json:"status"`
	Answer    string              `json:"answer"`
	Citations []CitationReference `json:"citations"`
}

// 使用指针区分必填字段与零值。尤其拒答的 answer 必须显式为 ""，不能把缺失或 null 当成拒答。
type documentAnalysisWire struct {
	Summary     *string `json:"summary"`
	SearchQuery *string `json:"search_query"`
}

type documentAnswerWire struct {
	Status    *string           `json:"status"`
	Answer    *string           `json:"answer"`
	Citations []json.RawMessage `json:"citations"`
}

// DecodeDocumentAnalysis 严格解析文档分析，不修剪摘要或擅自截断模型生成的查询。
func DecodeDocumentAnalysis(raw string) (DocumentAnalysis, error) {
	wire, err := decodeDocumentInto[documentAnalysisWire](raw)
	if err != nil {
		return DocumentAnalysis{}, err
	}
	if wire.Summary == nil || wire.SearchQuery == nil ||
		(TaskAnalysis{Summary: *wire.Summary}).validate() != nil ||
		strings.TrimSpace(*wire.SearchQuery) == "" || strings.ContainsRune(*wire.SearchQuery, 0) {
		return DocumentAnalysis{}, fmt.Errorf("%w: document analysis fields are invalid", ErrInvalidSemantics)
	}
	return DocumentAnalysis{Summary: *wire.Summary, SearchQuery: *wire.SearchQuery}, nil
}

// DecodeDocumentAnswer 校验字段组合与引用格式；片段是否确实存在由 Agent 的可信证据边界判断。
func DecodeDocumentAnswer(raw string) (DocumentAnswer, error) {
	wire, err := decodeDocumentInto[documentAnswerWire](raw)
	if err != nil {
		return DocumentAnswer{}, err
	}
	if wire.Status == nil || wire.Answer == nil || wire.Citations == nil {
		return DocumentAnswer{}, fmt.Errorf("%w: document answer fields are required", ErrInvalidSemantics)
	}

	switch *wire.Status {
	case DocumentStatusAnswered:
		if (FinalAnswer{Answer: *wire.Answer}).validate() != nil ||
			len(wire.Citations) == 0 || len(wire.Citations) > maxDocumentCitations {
			return DocumentAnswer{}, fmt.Errorf("%w: answered result requires text and one to three citations", ErrInvalidSemantics)
		}
	case DocumentStatusInsufficientEvidence:
		// 不接受模型附带解释性答案或引用，拒答文本由程序统一生成。
		if *wire.Answer != "" || len(wire.Citations) != 0 {
			return DocumentAnswer{}, fmt.Errorf("%w: insufficient evidence requires empty text and citations", ErrInvalidSemantics)
		}
	default:
		return DocumentAnswer{}, fmt.Errorf("%w: document answer status is invalid", ErrInvalidSemantics)
	}

	citations := make([]CitationReference, len(wire.Citations))
	seen := make(map[CitationReference]struct{}, len(citations))
	for i, rawCitation := range wire.Citations {
		// 公共解码器只精确检查顶层字段。逐个解析引用，才能拒绝嵌套的 Document_ID 等大小写变体；
		// 原始整个响应的重复 key、深度、总字节数已在上面的解码中检查。
		citation, err := decodeDocumentInto[CitationReference](string(rawCitation))
		if err != nil {
			return DocumentAnswer{}, err
		}
		if strings.TrimSpace(citation.DocumentID) == "" || strings.ContainsRune(citation.DocumentID, 0) ||
			strings.TrimSpace(citation.VersionID) == "" || strings.ContainsRune(citation.VersionID, 0) ||
			citation.Sequence < 1 {
			return DocumentAnswer{}, fmt.Errorf("%w: citation identity is invalid", ErrInvalidSemantics)
		}
		if _, duplicate := seen[citation]; duplicate {
			return DocumentAnswer{}, fmt.Errorf("%w: citations must not repeat", ErrInvalidSemantics)
		}
		seen[citation] = struct{}{}
		citations[i] = citation
	}
	return DocumentAnswer{Status: *wire.Status, Answer: *wire.Answer, Citations: citations}, nil
}

// decodeDocumentInto 复用已有大小、围栏和严格 JSON 规则，但不沿用含模型字段名的错误文本。
// 字段名也可能携带敏感内容，因此新文档契约只保留固定错误与稳定分类，不包装原始解析错误。
func decodeDocumentInto[T any](raw string) (T, error) {
	var zero T
	if len(raw) > maxRawBytes {
		return zero, fmt.Errorf("%w: document response exceeds size limit", ErrInvalidJSON)
	}
	if !utf8.ValidString(raw) {
		return zero, fmt.Errorf("%w: document response must be valid UTF-8", ErrInvalidJSON)
	}
	out, err := decodeInto[T](raw)
	if err != nil {
		return zero, fmt.Errorf("%w: document response does not match schema", ErrInvalidJSON)
	}
	return out, nil
}
