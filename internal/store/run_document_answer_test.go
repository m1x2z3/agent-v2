package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func documentAnswerFixture() *DocumentAnswer {
	return &DocumentAnswer{Status: "answered", Citations: []DocumentCitation{{
		DocumentID: "guide", VersionID: strings.Repeat("a", 64), Sequence: 1,
		HeadingPath: []string{"说明"}, StartByte: 0, EndByte: 12, StartLine: 1, EndLine: 2,
	}}}
}

func TestRunModeValidation(t *testing.T) {
	for _, mode := range []RunMode{"", RunModeAuto, RunModeDocuments, "AUTO", " documents", "unknown", "\x00"} {
		t.Run(string(mode), func(t *testing.T) {
			params := validStartRunParams()
			params.Mode = mode
			got, err := validateStartRun(params)
			valid := mode == "" || mode == RunModeAuto || mode == RunModeDocuments
			if valid {
				want := mode
				if want == "" {
					want = RunModeAuto
				}
				if err != nil || got.Mode != want {
					t.Fatalf("mode=%q err=%v", got.Mode, err)
				}
			} else if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error=%v, want invalid input", err)
			}
		})
	}
}

func TestDocumentAnswerValidation(t *testing.T) {
	cases := map[string]func(*DocumentAnswer){
		"bad status":        func(a *DocumentAnswer) { a.Status = "unknown" },
		"answered reason":   func(a *DocumentAnswer) { a.Reason = "no_results" },
		"nil citations":     func(a *DocumentAnswer) { a.Citations = nil },
		"empty citations":   func(a *DocumentAnswer) { a.Citations = []DocumentCitation{} },
		"duplicates":        func(a *DocumentAnswer) { a.Citations = append(a.Citations, a.Citations[0]) },
		"invalid document":  func(a *DocumentAnswer) { a.Citations[0].DocumentID = "../private" },
		"invalid version":   func(a *DocumentAnswer) { a.Citations[0].VersionID = strings.Repeat("A", 64) },
		"zero sequence":     func(a *DocumentAnswer) { a.Citations[0].Sequence = 0 },
		"large sequence":    func(a *DocumentAnswer) { a.Citations[0].Sequence = 513 },
		"nil headings":      func(a *DocumentAnswer) { a.Citations[0].HeadingPath = nil },
		"too many headings": func(a *DocumentAnswer) { a.Citations[0].HeadingPath = make([]string, 7) },
		"nul heading":       func(a *DocumentAnswer) { a.Citations[0].HeadingPath[0] = "secret\x00" },
		"utf8 heading":      func(a *DocumentAnswer) { a.Citations[0].HeadingPath[0] = "\xff" },
		"negative start":    func(a *DocumentAnswer) { a.Citations[0].StartByte = -1 },
		"empty range":       func(a *DocumentAnswer) { a.Citations[0].EndByte = 0 },
		"large end":         func(a *DocumentAnswer) { a.Citations[0].EndByte = documentMaxBytes + 1 },
		"large chunk":       func(a *DocumentAnswer) { a.Citations[0].EndByte = documentChunkMaxBytes + 1 },
		"zero start line":   func(a *DocumentAnswer) { a.Citations[0].StartLine = 0 },
		"reversed lines":    func(a *DocumentAnswer) { a.Citations[0].EndLine = 0 },
		"large line":        func(a *DocumentAnswer) { a.Citations[0].EndLine = documentMaxBytes + 1 },
		"oversize":          func(a *DocumentAnswer) { a.Citations[0].HeadingPath[0] = strings.Repeat("x", maxDocumentAnswerBytes) },
		"four citations": func(a *DocumentAnswer) {
			for i := 2; i <= 4; i++ {
				c := a.Citations[0]
				c.Sequence = i
				a.Citations = append(a.Citations, c)
			}
		},
		"refused with citation": func(a *DocumentAnswer) { a.Status, a.Reason = "refused", "no_results" },
		"refused missing reason": func(a *DocumentAnswer) {
			a.Status, a.Citations = "refused", []DocumentCitation{}
		},
		"refused bad reason": func(a *DocumentAnswer) {
			a.Status, a.Reason, a.Citations = "refused", "secret", []DocumentCitation{}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			params := validFinishParams()
			params.Mode, params.DocumentAnswer = RunModeDocuments, documentAnswerFixture()
			mutate(params.DocumentAnswer)
			_, err := noPoolCompletionStore().FinishRun(context.Background(), params)
			if !errors.Is(err, ErrInvalidInput) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("want safe invalid input, got %v", err)
			}
		})
	}
	for _, reason := range []string{"no_results", "insufficient_evidence"} {
		a := &DocumentAnswer{Status: "refused", Reason: reason, Citations: []DocumentCitation{}}
		raw, err := encodeDocumentAnswer(a)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeRunDocumentAnswer(RunModeDocuments, RunStatusSucceeded, raw)
		if err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("refusal round trip failed: %v", err)
		}
	}
}

func TestDocumentAnswerSizeAndCopy(t *testing.T) {
	a := documentAnswerFixture()
	a.Citations[0].HeadingPath = []string{""}
	raw, err := encodeDocumentAnswer(a)
	if err != nil {
		t.Fatal(err)
	}
	a.Citations[0].HeadingPath[0] = strings.Repeat("x", maxDocumentAnswerBytes-len(raw))
	raw, err = encodeDocumentAnswer(a)
	if err != nil || len(raw) != maxDocumentAnswerBytes {
		t.Fatalf("exact limit rejected: bytes=%d err=%v", len(raw), err)
	}
	got, err := decodeRunDocumentAnswer(RunModeDocuments, RunStatusSucceeded, raw)
	if err != nil || !reflect.DeepEqual(got, a) {
		t.Fatalf("boundary round trip failed: %v", err)
	}
	a.Citations[0].HeadingPath[0] += "x"
	if _, err := encodeDocumentAnswer(a); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("oversize error=%v", err)
	}
	a = documentAnswerFixture()
	cloned := cloneDocumentAnswer(a)
	cloned.Citations[0].HeadingPath[0] = "changed"
	cloned.Citations[0].DocumentID = "changed"
	if a.Citations[0].HeadingPath[0] != "说明" || a.Citations[0].DocumentID != "guide" {
		t.Fatal("clone shares citation or heading slices")
	}
}

func TestDocumentAnswerCitationBoundaries(t *testing.T) {
	a := documentAnswerFixture()
	for i := 2; i <= 3; i++ {
		c := a.Citations[0]
		c.Sequence = i
		a.Citations = append(a.Citations, c)
	}
	a.Citations[0] = DocumentCitation{
		DocumentID: strings.Repeat("a", 128), VersionID: strings.Repeat("f", 64), Sequence: 512,
		HeadingPath: []string{"", "一", "二", "三", "四", "五"},
		StartByte:   documentMaxBytes - documentChunkMaxBytes, EndByte: documentMaxBytes,
		StartLine: 1, EndLine: documentChunkMaxBytes,
	}
	a.Citations[1].HeadingPath = []string{}
	raw, err := encodeDocumentAnswer(a)
	if err != nil {
		t.Fatalf("valid citation boundaries rejected: %v", err)
	}
	got, err := decodeRunDocumentAnswer(RunModeDocuments, RunStatusSucceeded, raw)
	if err != nil || !reflect.DeepEqual(got, a) {
		t.Fatalf("citation boundaries round trip: %v", err)
	}
}

func TestDocumentAnswerDecodeRejectsCorruption(t *testing.T) {
	valid, err := encodeDocumentAnswer(documentAnswerFixture())
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"missing snapshot": nil, "null": []byte(`null`), "array": []byte(`[]`),
		"empty object": []byte(`{}`), "trailing": append(append([]byte{}, valid...), []byte(`{}`)...),
		"unknown":        []byte(`{"status":"refused","reason":"no_results","citations":[],"secret":"x"}`),
		"duplicate":      []byte(`{"status":"refused","status":"refused","reason":"no_results","citations":[]}`),
		"case":           []byte(`{"Status":"refused","reason":"no_results","citations":[]}`),
		"null citations": []byte(`{"status":"refused","reason":"no_results","citations":null}`),
	}
	for _, field := range []string{"document_id", "version_id", "sequence", "heading_path", "start_byte", "end_byte", "start_line", "end_line"} {
		var object map[string]json.RawMessage
		var citations []map[string]json.RawMessage
		if err := json.Unmarshal(valid, &object); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(object["citations"], &citations); err != nil {
			t.Fatal(err)
		}
		for _, mutation := range []string{"missing", "null", "case"} {
			copyCitation := make(map[string]json.RawMessage)
			for k, v := range citations[0] {
				copyCitation[k] = v
			}
			switch mutation {
			case "missing":
				delete(copyCitation, field)
			case "null":
				copyCitation[field] = []byte("null")
			case "case":
				copyCitation[strings.ToUpper(field)] = copyCitation[field]
				delete(copyCitation, field)
			}
			object["citations"], err = json.Marshal([]any{copyCitation})
			if err != nil {
				t.Fatal(err)
			}
			cases[field+" "+mutation], err = json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	cases["null heading element"] = []byte(strings.Replace(string(valid), `["说明"]`, `[null]`, 1))
	cases["answered reason null"] = []byte(strings.Replace(string(valid), `"status":"answered"`, `"status":"answered","reason":null`, 1))
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := decodeRunDocumentAnswer(RunModeDocuments, RunStatusSucceeded, raw)
			if err == nil || got != nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("want safe error and no partial snapshot, got %v", err)
			}
		})
	}
	for _, mode := range []RunMode{RunModeAuto, RunModeDocuments, "invalid"} {
		for _, status := range []RunStatus{RunStatusRunning, RunStatusFailed, RunStatusCanceled, RunStatusSucceeded} {
			if mode == RunModeDocuments && status == RunStatusSucceeded {
				continue
			}
			if _, err := decodeRunDocumentAnswer(mode, status, valid); err == nil {
				t.Fatalf("unexpected snapshot allowed for %s/%s", mode, status)
			}
		}
	}
}

func TestFinishRunRejectsModeMetadataMismatch(t *testing.T) {
	for _, tc := range []struct {
		mode   RunMode
		answer *DocumentAnswer
	}{{RunModeAuto, documentAnswerFixture()}, {RunModeDocuments, nil}, {"invalid", nil}} {
		params := validFinishParams()
		params.Mode, params.DocumentAnswer = tc.mode, tc.answer
		if _, err := noPoolCompletionStore().FinishRun(context.Background(), params); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("mode/metadata mismatch: %v", err)
		}
	}
}
