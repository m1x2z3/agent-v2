package structuredoutput

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const validDocumentAnalysis = `{"summary":"查找文档","search_query":" \t部署说明 "}`
const validDocumentAnswer = `{"status":"answered","answer":"回答","citations":[{"document_id":"doc-a","version_id":"version-a","sequence":1}]}`

func documentDecoders() []struct {
	name  string
	valid string
	fn    func(string) error
} {
	return []struct {
		name  string
		valid string
		fn    func(string) error
	}{
		{"analysis", validDocumentAnalysis, func(raw string) error { _, err := DecodeDocumentAnalysis(raw); return err }},
		{"answer", validDocumentAnswer, func(raw string) error { _, err := DecodeDocumentAnswer(raw); return err }},
	}
}

func TestDocumentDecodersStrictJSON(t *testing.T) {
	for _, decoder := range documentDecoders() {
		t.Run(decoder.name, func(t *testing.T) {
			cases := []struct{ name, raw string }{
				{"empty", ""},
				{"whitespace", " \n\t"},
				{"null", "null"},
				{"array", "[]"},
				{"scalar", `"value"`},
				{"number", "1"},
				{"broken", `{"status":`},
				{"trailing value", decoder.valid + "{}"},
				{"trailing text", decoder.valid + marker},
				{"unknown key", `{"` + marker + `":"value"}`},
				{"duplicate key", `{"` + marker + `":1,"` + marker + `":2}`},
				{"deep object", strings.Repeat(`{"x":`, 40) + "1" + strings.Repeat("}", 40)},
				{"unclosed fence", "```json\n" + decoder.valid},
				{"empty fence", "``````"},
				{"unsupported fence", "```yaml\n" + decoder.valid + "\n```"},
				{"json5 fence", "```json5\n" + decoder.valid + "\n```"},
				{"text before fence", marker + "\n```json\n" + decoder.valid + "\n```"},
				{"text after fence", "```json\n" + decoder.valid + "\n```\n" + marker},
				{"multiple fences", "```json\n" + decoder.valid + "\n```\n```\n{}\n```"},
				{"invalid utf8 key", "{\"\xff\":1}"},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					err := decoder.fn(tc.raw)
					requireInvalidJSON(t, err)
					requireDocumentErrorSafe(t, err)
				})
			}
		})
	}
}

func TestDocumentDecodersFencesAndSize(t *testing.T) {
	for _, decoder := range documentDecoders() {
		t.Run(decoder.name, func(t *testing.T) {
			for _, raw := range []string{
				decoder.valid, " \n" + decoder.valid + "\t",
				"```\n" + decoder.valid + "\n```",
				"```JSON\n" + decoder.valid + "\n```",
				"```json" + decoder.valid + "```",
			} {
				if err := decoder.fn(raw); err != nil {
					t.Fatalf("valid output rejected: %v", err)
				}
			}
			for _, raw := range []string{decoder.valid, "```json\n" + decoder.valid + "\n```"} {
				exact := raw + strings.Repeat(" ", maxRawBytes-len(raw))
				if err := decoder.fn(exact); err != nil {
					t.Fatalf("exactly 64 KiB rejected: %v", err)
				}
				requireInvalidJSON(t, decoder.fn(exact+" "))
			}
		})
	}
}

func TestDecodeDocumentAnalysisContract(t *testing.T) {
	got, err := DecodeDocumentAnalysis(validDocumentAnalysis)
	if err != nil || got != (DocumentAnalysis{Summary: "查找文档", SearchQuery: " \t部署说明 "}) {
		t.Fatal("analysis decoder altered text or query")
	}
	for _, tc := range []struct {
		name, raw string
		want      error
	}{
		{"missing summary", `{"search_query":"q"}`, ErrInvalidSemantics},
		{"null summary", `{"summary":null,"search_query":"q"}`, ErrInvalidSemantics},
		{"blank summary", `{"summary":" \t","search_query":"q"}`, ErrInvalidSemantics},
		{"nul summary", `{"summary":"s\u0000","search_query":"q"}`, ErrInvalidSemantics},
		{"missing query", `{"summary":"s"}`, ErrInvalidSemantics},
		{"null query", `{"summary":"s","search_query":null}`, ErrInvalidSemantics},
		{"blank query", `{"summary":"s","search_query":" \t"}`, ErrInvalidSemantics},
		{"nul query", `{"summary":"s","search_query":"q\u0000"}`, ErrInvalidSemantics},
		{"number summary", `{"summary":1,"search_query":"q"}`, ErrInvalidJSON},
		{"object query", `{"summary":"s","search_query":{}}`, ErrInvalidJSON},
		{"case variant", `{"summary":"s","Search_Query":"q"}`, ErrInvalidJSON},
		{"mixed case variant", `{"summary":"s","Summary":"x","search_query":"q"}`, ErrInvalidJSON},
		{"duplicate", `{"summary":"s","search_query":"q","search_query":"x"}`, ErrInvalidJSON},
		{"invalid utf8", "{\"summary\":\"\xff\",\"search_query\":\"q\"}", ErrInvalidJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeDocumentAnalysis(tc.raw)
			if !errors.Is(err, tc.want) || got != (DocumentAnalysis{}) {
				t.Fatalf("want zero analysis and %v, got error %v", tc.want, err)
			}
		})
	}
}

func TestDecodeDocumentAnswerContract(t *testing.T) {
	want := DocumentAnswer{
		Status: DocumentStatusAnswered, Answer: "回答",
		Citations: []CitationReference{{DocumentID: "doc-a", VersionID: "version-a", Sequence: 1}},
	}
	got, err := DecodeDocumentAnswer(validDocumentAnswer)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("valid citation was lost or altered")
	}
	want.Citations = append(want.Citations,
		CitationReference{DocumentID: "doc-a", VersionID: "version-a", Sequence: 2},
		CitationReference{DocumentID: "doc-b", VersionID: "version-b", Sequence: 1},
	)
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err = DecodeDocumentAnswer(string(raw))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("three distinct citations, including same-document chunks, must be accepted")
	}
	got, err = DecodeDocumentAnswer(`{"status":"insufficient_evidence","answer":"","citations":[]}`)
	if err != nil || got.Status != DocumentStatusInsufficientEvidence || got.Answer != "" ||
		got.Citations == nil || len(got.Citations) != 0 {
		t.Fatal("valid refusal must retain a non-null empty array")
	}
}

func TestDecodeDocumentAnswerInvalidCombinations(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      error
	}{
		{"missing status", `{"answer":"","citations":[]}`, ErrInvalidSemantics},
		{"null status", `{"status":null,"answer":"","citations":[]}`, ErrInvalidSemantics},
		{"unknown status", `{"status":"` + marker + `","answer":"","citations":[]}`, ErrInvalidSemantics},
		{"wrong status type", `{"status":1,"answer":"","citations":[]}`, ErrInvalidJSON},
		{"missing answer", `{"status":"insufficient_evidence","citations":[]}`, ErrInvalidSemantics},
		{"null answer", `{"status":"insufficient_evidence","answer":null,"citations":[]}`, ErrInvalidSemantics},
		{"missing citations", `{"status":"insufficient_evidence","answer":""}`, ErrInvalidSemantics},
		{"null citations", `{"status":"insufficient_evidence","answer":"","citations":null}`, ErrInvalidSemantics},
		{"object citations", `{"status":"insufficient_evidence","answer":"","citations":{}}`, ErrInvalidJSON},
		{"wrong answer type", strings.Replace(validDocumentAnswer, `"answer":"回答"`, `"answer":false`, 1), ErrInvalidJSON},
		{"blank answer", strings.Replace(validDocumentAnswer, `"回答"`, `" \t"`, 1), ErrInvalidSemantics},
		{"nul answer", strings.Replace(validDocumentAnswer, `"回答"`, `"a\u0000"`, 1), ErrInvalidSemantics},
		{"empty citations", `{"status":"answered","answer":"a","citations":[]}`, ErrInvalidSemantics},
		{"refusal whitespace", `{"status":"insufficient_evidence","answer":" ","citations":[]}`, ErrInvalidSemantics},
		{"refusal with text", `{"status":"insufficient_evidence","answer":"` + marker + `","citations":[]}`, ErrInvalidSemantics},
		{"refusal with citations", strings.Replace(validDocumentAnswer, `"answered"`, `"insufficient_evidence"`, 1), ErrInvalidSemantics},
		{"refusal with only citations", strings.ReplaceAll(strings.Replace(validDocumentAnswer, `"answered"`, `"insufficient_evidence"`, 1), `"回答"`, `""`), ErrInvalidSemantics},
		{"case variant", strings.Replace(validDocumentAnswer, `"status"`, `"Status"`, 1), ErrInvalidJSON},
		{"duplicate top-level", strings.Replace(validDocumentAnswer, `"status":"answered"`, `"status":"answered","status":"answered"`, 1), ErrInvalidJSON},
		{"invalid utf8", strings.Replace(validDocumentAnswer, "回答", "\xff", 1), ErrInvalidJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeDocumentAnswer(tc.raw)
			if !errors.Is(err, tc.want) || !reflect.DeepEqual(got, DocumentAnswer{}) {
				t.Fatalf("want zero answer and %v, got error %v", tc.want, err)
			}
			requireDocumentErrorSafe(t, err)
		})
	}
}

func TestDecodeDocumentAnswerStrictNestedCitations(t *testing.T) {
	for _, tc := range []struct {
		name, citation string
		want           error
	}{
		{"null", "null", ErrInvalidJSON},
		{"array", "[]", ErrInvalidJSON},
		{"scalar", `"citation"`, ErrInvalidJSON},
		{"empty object", `{}`, ErrInvalidSemantics},
		{"missing document", `{"version_id":"v","sequence":1}`, ErrInvalidSemantics},
		{"null document", `{"document_id":null,"version_id":"v","sequence":1}`, ErrInvalidSemantics},
		{"blank document", `{"document_id":" ","version_id":"v","sequence":1}`, ErrInvalidSemantics},
		{"nul document", `{"document_id":"d\u0000","version_id":"v","sequence":1}`, ErrInvalidSemantics},
		{"missing version", `{"document_id":"d","sequence":1}`, ErrInvalidSemantics},
		{"null version", `{"document_id":"d","version_id":null,"sequence":1}`, ErrInvalidSemantics},
		{"nul version", `{"document_id":"d","version_id":"v\u0000","sequence":1}`, ErrInvalidSemantics},
		{"missing sequence", `{"document_id":"d","version_id":"v"}`, ErrInvalidSemantics},
		{"null sequence", `{"document_id":"d","version_id":"v","sequence":null}`, ErrInvalidSemantics},
		{"zero sequence", `{"document_id":"d","version_id":"v","sequence":0}`, ErrInvalidSemantics},
		{"negative sequence", `{"document_id":"d","version_id":"v","sequence":-1}`, ErrInvalidSemantics},
		{"decimal sequence", `{"document_id":"d","version_id":"v","sequence":1.0}`, ErrInvalidJSON},
		{"string sequence", `{"document_id":"d","version_id":"v","sequence":"1"}`, ErrInvalidJSON},
		{"overflow sequence", `{"document_id":"d","version_id":"v","sequence":9223372036854775808}`, ErrInvalidJSON},
		{"case variant", `{"Document_ID":"d","version_id":"v","sequence":1}`, ErrInvalidJSON},
		{"version case variant", `{"document_id":"d","Version_ID":"v","sequence":1}`, ErrInvalidJSON},
		{"mixed case variant", `{"document_id":"d","version_id":"v","sequence":1,"Sequence":2}`, ErrInvalidJSON},
		{"duplicate key", `{"document_id":"d","version_id":"v","sequence":1,"sequence":1}`, ErrInvalidJSON},
		{"escaped duplicate", `{"document_id":"d","version_id":"v","sequence":1,"\u0073equence":1}`, ErrInvalidJSON},
		{"injected coordinates", `{"document_id":"d","version_id":"v","sequence":1,"start_line":10}`, ErrInvalidJSON},
		{"sensitive key", `{"document_id":"d","version_id":"v","sequence":1,"` + marker + `":1}`, ErrInvalidJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"status":"answered","answer":"` + marker + `","citations":[` + tc.citation + `]}`
			got, err := DecodeDocumentAnswer(raw)
			if !errors.Is(err, tc.want) || !reflect.DeepEqual(got, DocumentAnswer{}) {
				t.Fatalf("want zero answer and %v, got error %v", tc.want, err)
			}
			requireDocumentErrorSafe(t, err)
		})
	}
	ref := `{"document_id":"d","version_id":"v","sequence":1}`
	for _, citations := range []string{
		ref + "," + ref,
		ref + "," + `{"sequence":1,"version_id":"v","document_id":"\u0064"}`,
		// 四条必须彼此不同，避免重复检查掩盖数量上限失效。
		strings.Join([]string{
			ref,
			`{"document_id":"d","version_id":"v","sequence":2}`,
			`{"document_id":"d","version_id":"v","sequence":3}`,
			`{"document_id":"d","version_id":"v","sequence":4}`,
		}, ","),
	} {
		got, err := DecodeDocumentAnswer(`{"status":"answered","answer":"a","citations":[` + citations + `]}`)
		requireInvalidSemantics(t, err)
		if !reflect.DeepEqual(got, DocumentAnswer{}) {
			t.Fatal("invalid citations returned partial answer")
		}
	}
}

func requireDocumentErrorSafe(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for current := err; current != nil; current = errors.Unwrap(current) {
		for _, format := range []string{"%v", "%+v", "%#v"} {
			if strings.Contains(fmt.Sprintf(format, current), marker) {
				t.Fatal("document error leaked a model key or value")
			}
		}
	}
}
