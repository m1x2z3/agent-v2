package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"agent-v2/internal/document"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

func marshalDocumentTest(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func documentEvidenceFixture() tool.SearchOutput {
	return tool.SearchOutput{Documents: []tool.DocumentHit{
		{
			DocumentID: "doc-a", VersionID: strings.Repeat("a", 64), Sequence: 1,
			HeadingPath: []string{"部署", "准备"}, StartByte: 12, EndByte: 24,
			StartLine: 2, EndLine: 3, Content: "测试资料", Distance: 0.125,
		},
		{
			DocumentID: "doc-a", VersionID: strings.Repeat("a", 64), Sequence: 2,
			HeadingPath: []string{"部署", "执行"}, StartByte: 30, EndByte: 48,
			StartLine: 5, EndLine: 6, Content: "后续步骤", Distance: 0.25,
		},
		{
			DocumentID: "doc-b", VersionID: strings.Repeat("b", 64), Sequence: 1,
			HeadingPath: []string{}, StartByte: 0, EndByte: 6,
			StartLine: 1, EndLine: 1, Content: "补充", Distance: 0.5,
		},
	}}
}

func documentRef(hit tool.DocumentHit) structuredoutput.CitationReference {
	return structuredoutput.CitationReference{
		DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
	}
}

func requireDocumentStageError(t *testing.T, err error, stage Stage, op string) {
	t.Helper()
	var stageErr *StageError
	if !errors.As(err, &stageErr) || stageErr.Stage != stage || stageErr.Op != op {
		t.Fatalf("want %s/%s error, got %v", stage, op, err)
	}
}

func TestParseDocumentAnalysisNormalizesQuery(t *testing.T) {
	for _, query := range []string{
		" \t部署说明\u3000 ",
		strings.Repeat("问", document.MaxSearchQueryRunes),
		"q" + strings.Repeat(" ", document.MaxSearchQueryBytes-1),
	} {
		raw := marshalDocumentTest(t, structuredoutput.DocumentAnalysis{Summary: "原样摘要", SearchQuery: query})
		got, err := parseDocumentAnalysis(raw)
		if err != nil || got.Summary != "原样摘要" || got.SearchQuery != strings.TrimSpace(query) {
			t.Fatal("valid query was rejected, truncated or otherwise altered")
		}
	}
	for _, query := range []string{
		"", " \t\u3000 ", "q\x00", strings.Repeat("问", document.MaxSearchQueryRunes+1),
		"q" + strings.Repeat(" ", document.MaxSearchQueryBytes),
	} {
		raw := marshalDocumentTest(t, structuredoutput.DocumentAnalysis{Summary: "s", SearchQuery: query})
		got, err := parseDocumentAnalysis(raw)
		requireDocumentStageError(t, err, StageAnalysis, opDecode)
		if got != (structuredoutput.DocumentAnalysis{}) {
			t.Fatal("invalid query returned partial analysis")
		}
		if len(query) > document.MaxSearchQueryBytes || len([]rune(strings.TrimSpace(query))) > document.MaxSearchQueryRunes {
			if !errors.Is(err, document.ErrInvalidSearchQuery) {
				t.Fatal("query policy did not reuse the existing search validation")
			}
		}
	}
	for _, raw := range []string{
		"{\"summary\":\"s\",\"search_query\":\"\xff\"}",
		`{"summary":"s"}`, `{"summary":false,"search_query":"q"}`,
	} {
		got, err := parseDocumentAnalysis(raw)
		requireDocumentStageError(t, err, StageAnalysis, opDecode)
		if got != (structuredoutput.DocumentAnalysis{}) {
			t.Fatal("invalid analysis returned partial output")
		}
	}
}

func TestDecodeDocumentEvidence(t *testing.T) {
	want := documentEvidenceFixture()
	got, err := decodeDocumentEvidence(json.RawMessage(marshalDocumentTest(t, want)))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("tool output lost content, order or provenance")
	}
	empty, err := decodeDocumentEvidence(json.RawMessage(`{"documents":[],"truncated":false}`))
	if err != nil || empty.Documents == nil || len(empty.Documents) != 0 || empty.Truncated {
		t.Fatal("valid empty output was not preserved")
	}
	for _, raw := range []string{
		"", "null", "[]", "{}", `{"documents":null}`, `{"documents":42}`,
		`{"documents":[],"truncated":"false"}`, `{"documents":[]} trailing`,
	} {
		got, err := decodeDocumentEvidence(json.RawMessage(raw))
		requireDocumentStageError(t, err, StageTool, opDecode)
		if !errors.Is(err, errInvalidDocumentEvidence) || !reflect.DeepEqual(got, tool.SearchOutput{}) {
			t.Fatal("corrupt evidence returned partial data or lost classification")
		}
	}
}

func TestResolveDocumentAnswerProvenance(t *testing.T) {
	evidence := documentEvidenceFixture()
	before := marshalDocumentTest(t, evidence)
	model := structuredoutput.DocumentAnswer{
		Status: structuredoutput.DocumentStatusAnswered, Answer: " 按文档操作。\n",
		Citations: []structuredoutput.CitationReference{
			documentRef(evidence.Documents[2]), documentRef(evidence.Documents[0]), documentRef(evidence.Documents[1]),
		},
	}
	raw := marshalDocumentTest(t, model)
	answer, meta, err := resolveDocumentAnswer(raw, evidence)
	if err != nil || answer.Answer != model.Answer || meta.Status != DocumentStatusAnswered ||
		meta.Reason != "" || len(meta.Citations) != 3 {
		t.Fatal("valid answer or citations were altered")
	}
	for i, index := range []int{2, 0, 1} {
		hit := evidence.Documents[index]
		want := DocumentCitation{
			DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
			HeadingPath: hit.HeadingPath, StartByte: hit.StartByte, EndByte: hit.EndByte,
			StartLine: hit.StartLine, EndLine: hit.EndLine,
		}
		if !reflect.DeepEqual(meta.Citations[i], want) {
			t.Fatal("provenance was fabricated or citation order changed")
		}
	}
	encoded := marshalDocumentTest(t, meta)
	for _, forbidden := range []string{`"reason"`, `"content"`, `"distance"`, `"answer"`} {
		if strings.Contains(encoded, forbidden) {
			t.Fatal("citation metadata exposed a field outside its contract")
		}
	}
	if before != marshalDocumentTest(t, evidence) {
		t.Fatal("validation mutated evidence")
	}
	// 双向修改检测来源切片是否独立；再次调用必须得到一份新的结果，不能复用上次的切片。
	meta.Citations[1].HeadingPath[0] = "modified result"
	if evidence.Documents[0].HeadingPath[0] != "部署" {
		t.Fatal("result shares mutable headings with evidence")
	}
	_, second, err := resolveDocumentAnswer(raw, evidence)
	if err != nil || second.Citations[1].HeadingPath[0] != "部署" {
		t.Fatal("later validation reused modified citation state")
	}
	evidence.Documents[1].HeadingPath[0] = "modified source"
	if meta.Citations[2].HeadingPath[0] != "部署" || second.Citations[2].HeadingPath[0] != "部署" {
		t.Fatal("evidence mutation altered completed citations")
	}
}

func TestResolveDocumentAnswerRejectsInvalidReferences(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*structuredoutput.CitationReference)
	}{
		{"different document", func(c *structuredoutput.CitationReference) { c.DocumentID = "doc-other-request" }},
		{"changed case", func(c *structuredoutput.CitationReference) { c.DocumentID = "DOC-A" }},
		{"document whitespace", func(c *structuredoutput.CitationReference) { c.DocumentID += " " }},
		{"changed version", func(c *structuredoutput.CitationReference) { c.VersionID = strings.Repeat("f", 64) }},
		{"version whitespace", func(c *structuredoutput.CitationReference) { c.VersionID += " " }},
		{"changed chunk", func(c *structuredoutput.CitationReference) { c.Sequence = 3 }},
		{"out of range chunk", func(c *structuredoutput.CitationReference) { c.Sequence = 513 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := documentEvidenceFixture()
			ref := documentRef(evidence.Documents[0])
			tc.mutate(&ref)
			raw := marshalDocumentTest(t, structuredoutput.DocumentAnswer{
				Status: structuredoutput.DocumentStatusAnswered, Answer: "a",
				// 先放合法引用，证明后面的失败也不会返回部分成功。
				Citations: []structuredoutput.CitationReference{documentRef(evidence.Documents[2]), ref},
			})
			answer, meta, err := resolveDocumentAnswer(raw, evidence)
			requireDocumentStageError(t, err, StageAnswer, opValidate)
			if !errors.Is(err, errInvalidDocumentCitation) || answer != (structuredoutput.FinalAnswer{}) ||
				!reflect.DeepEqual(meta, DocumentAnswer{}) {
				t.Fatal("invalid citation returned partial success or lost its error")
			}
		})
	}
}

func TestResolveDocumentAnswerUsesOnlyVisibleEvidence(t *testing.T) {
	candidates := documentEvidenceFixture()
	visible := tool.SearchOutput{Documents: candidates.Documents[:1], Truncated: true}
	// 输入是工具裁剪后的 JSON 快照，不是完整候选。实际裁剪算法与字节边界由 tool 的测试覆盖。
	evidence, err := decodeDocumentEvidence(json.RawMessage(marshalDocumentTest(t, visible)))
	if err != nil {
		t.Fatal(err)
	}
	for i, hit := range candidates.Documents {
		raw := marshalDocumentTest(t, structuredoutput.DocumentAnswer{
			Status: structuredoutput.DocumentStatusAnswered, Answer: "a",
			Citations: []structuredoutput.CitationReference{documentRef(hit)},
		})
		_, _, err := resolveDocumentAnswer(raw, evidence)
		if i == 0 {
			if err != nil {
				t.Fatal("truncated=true must not invalidate retained evidence")
			}
		} else {
			requireDocumentStageError(t, err, StageAnswer, opValidate)
		}
	}
	fourth := candidates.Documents[0]
	fourth.DocumentID = "doc-fourth"
	_, _, err = resolveDocumentAnswer(marshalDocumentTest(t, structuredoutput.DocumentAnswer{
		Status: structuredoutput.DocumentStatusAnswered, Answer: "a",
		Citations: []structuredoutput.CitationReference{documentRef(fourth)},
	}), candidates)
	requireDocumentStageError(t, err, StageAnswer, opValidate)

	// 相同引用在另一次搜索不一定可用，校验不得缓存前一次的授权证据集合。
	other := tool.SearchOutput{Documents: []tool.DocumentHit{fourth}}
	_, _, err = resolveDocumentAnswer(marshalDocumentTest(t, structuredoutput.DocumentAnswer{
		Status: structuredoutput.DocumentStatusAnswered, Answer: "a",
		Citations: []structuredoutput.CitationReference{documentRef(candidates.Documents[0])},
	}), other)
	requireDocumentStageError(t, err, StageAnswer, opValidate)
}

func TestDocumentRefusals(t *testing.T) {
	answer, meta := noDocumentResults()
	if answer.Answer != "未检索到可用于回答该问题的文档片段。" ||
		marshalDocumentTest(t, meta) != `{"status":"refused","reason":"no_results","citations":[]}` {
		t.Fatal("no-results refusal must use fixed text and a non-null empty array")
	}
	answer, meta, err := resolveDocumentAnswer(
		`{"status":"insufficient_evidence","answer":"","citations":[]}`, documentEvidenceFixture(),
	)
	if err != nil || answer.Answer != "当前检索到的文档证据不足，无法可靠回答该问题。" ||
		marshalDocumentTest(t, meta) != `{"status":"refused","reason":"insufficient_evidence","citations":[]}` {
		t.Fatal("insufficient-evidence refusal must not use model-provided text")
	}
	// 空证据由链路直接处理，不能误调用回答解析再伪装为证据不足。
	_, _, err = resolveDocumentAnswer(`{"status":"insufficient_evidence","answer":"","citations":[]}`, tool.SearchOutput{})
	requireDocumentStageError(t, err, StageTool, opDecode)
}

func TestResolveDocumentAnswerFailuresAndSafeErrors(t *testing.T) {
	const private = "PRIVATE-DOCUMENT-OUTPUT"
	ref := documentRef(documentEvidenceFixture().Documents[0])
	for _, tc := range []struct {
		name, raw, op string
		want          error
	}{
		{"broken", private, opDecode, structuredoutput.ErrInvalidJSON},
		{"sensitive key", `{"` + private + `":1}`, opDecode, structuredoutput.ErrInvalidJSON},
		{"duplicate sensitive key", `{"` + private + `":1,"` + private + `":2}`, opDecode, structuredoutput.ErrInvalidJSON},
		{"no citation", `{"status":"answered","answer":"` + private + `","citations":[]}`, opValidate, structuredoutput.ErrInvalidSemantics},
		{"missing citation", `{"status":"answered","answer":"` + private + `"}`, opValidate, structuredoutput.ErrInvalidSemantics},
		{"duplicate citation", marshalDocumentTest(t, structuredoutput.DocumentAnswer{
			Status: structuredoutput.DocumentStatusAnswered, Answer: private,
			Citations: []structuredoutput.CitationReference{ref, ref},
		}), opValidate, structuredoutput.ErrInvalidSemantics},
		{"forged citation", `{"status":"answered","answer":"` + private + `","citations":[{"document_id":"` + private + `","version_id":"v","sequence":1}]}`, opValidate, errInvalidDocumentCitation},
		{"injected coordinates", `{"status":"answered","answer":"a","citations":[{"document_id":"d","version_id":"v","sequence":1,"start_byte":10}]}`, opDecode, structuredoutput.ErrInvalidJSON},
		{"refusal with text", `{"status":"insufficient_evidence","answer":"` + private + `","citations":[]}`, opValidate, structuredoutput.ErrInvalidSemantics},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer, meta, err := resolveDocumentAnswer(tc.raw, documentEvidenceFixture())
			requireDocumentStageError(t, err, StageAnswer, tc.op)
			if !errors.Is(err, tc.want) || answer != (structuredoutput.FinalAnswer{}) ||
				!reflect.DeepEqual(meta, DocumentAnswer{}) {
				t.Fatal("failure returned partial answer or lost classification")
			}
			for cause := err; cause != nil; cause = errors.Unwrap(cause) {
				for _, format := range []string{"%v", "%+v", "%#v"} {
					if strings.Contains(fmt.Sprintf(format, cause), private) {
						t.Fatal("document error leaked model data")
					}
				}
			}
		})
	}
}

func TestResolveDocumentAnswerConcurrentIsolation(t *testing.T) {
	evidence := documentEvidenceFixture()
	raw := marshalDocumentTest(t, structuredoutput.DocumentAnswer{
		Status: structuredoutput.DocumentStatusAnswered, Answer: "a",
		Citations: []structuredoutput.CitationReference{documentRef(evidence.Documents[0])},
	})
	for range 16 {
		t.Run("independent result", func(t *testing.T) {
			t.Parallel()
			_, meta, err := resolveDocumentAnswer(raw, evidence)
			if err != nil || meta.Citations[0].HeadingPath[0] != "部署" {
				t.Fatal("concurrent resolution changed evidence")
			}
			meta.Citations[0].HeadingPath[0] = "only this result"
		})
	}
}
