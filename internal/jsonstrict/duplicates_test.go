package jsonstrict

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestCheckAcceptsStrictJSON(t *testing.T) {
	cases := []struct {
		name string
		data string
	}{
		{name: "empty object", data: `{}`},
		{name: "flat object", data: `{"action":"answer","count":1}`},
		{name: "nested object", data: `{"outer":{"inner":{"deep":true}}}`},
		{name: "object in array", data: `{"items":[{"id":"a"},{"id":"b"}]}`},
		{name: "repeated keys in different objects", data: `{"a":{"id":1},"b":{"id":2}}`},
		{name: "array of numbers", data: `{"values":[1,2,3]}`},
		{name: "string containing braces", data: `{"text":"{\"a\":1,\"a\":2}"}`},
		{name: "number and bool", data: `{"n":1.5,"b":false,"null":null}`},
		{name: "surrounding whitespace", data: "  \n{\"a\":1}\n  "},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if err := Check([]byte(tt.data)); err != nil {
				t.Fatalf("Check(%s) error = %v, want nil", tt.data, err)
			}
		})
	}
}

func TestCheckRejectsDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		data string
	}{
		{name: "top level duplicate", data: `{"action":"answer","action":"call_tool"}`},
		{name: "duplicate with identical values", data: `{"summary":"x","summary":"x"}`},
		{name: "nested duplicate", data: `{"arguments":{"timezone":"UTC","timezone":"UTC"}}`},
		{name: "duplicate inside array element", data: `{"items":[{"id":"a","id":"b"}]}`},
		{name: "three occurrences", data: `{"a":1,"a":2,"a":3}`},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := Check([]byte(tt.data))
			if err == nil {
				t.Fatalf("Check(%s) error = nil, want ErrDuplicateKey", tt.data)
			}
			if !errors.Is(err, ErrDuplicateKey) {
				t.Fatalf("error = %v, want ErrDuplicateKey", err)
			}
		})
	}
}

func TestCheckErrorDoesNotLeakValues(t *testing.T) {
	const secret = "SECRET-VALUE-should-not-appear"

	err := Check([]byte(`{"action":"` + secret + `","action":"call_tool"}`))
	if err == nil {
		t.Fatal("error = nil, want ErrDuplicateKey")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error = %q, must not include the duplicate value", err)
	}
	if !strings.Contains(err.Error(), "action") {
		t.Fatalf("error = %q, want it to name the duplicated key", err)
	}
}

func TestCheckTruncatesLongKeyNames(t *testing.T) {
	name := strings.Repeat("K", 5000)

	err := Check([]byte(`{"` + name + `":1,"` + name + `":2}`))
	if err == nil {
		t.Fatal("error = nil, want ErrDuplicateKey")
	}
	if !errors.Is(err, ErrDuplicateKey) {
		t.Fatalf("error = %v, want ErrDuplicateKey", err)
	}
	if got := len([]rune(err.Error())); got > 200 {
		t.Fatalf("error has %d runes, want at most 200", got)
	}
}

func TestCheckRejectsTrailingData(t *testing.T) {
	cases := []string{
		`{"a":1} {"b":2}`,
		`{"a":1} trailing`,
		`{"a":1}}`,
	}

	for _, data := range cases {
		if err := Check([]byte(data)); err == nil {
			t.Fatalf("Check(%s) error = nil, want an error", data)
		}
	}
}

func TestCheckRejectsDeepNesting(t *testing.T) {
	deep := strings.Repeat(`{"a":`, maxDepth+5) + "1" + strings.Repeat("}", maxDepth+5)

	err := Check([]byte(deep))
	if err == nil {
		t.Fatal("error = nil, want ErrDepthExceeded")
	}
	if !errors.Is(err, ErrDepthExceeded) {
		t.Fatalf("error = %v, want ErrDepthExceeded", err)
	}
}

func TestCheckReportsSyntaxErrors(t *testing.T) {
	for _, data := range []string{``, `{`, `not json`, `{"a":}`} {
		if err := Check([]byte(data)); err == nil {
			t.Fatalf("Check(%q) error = nil, want an error", data)
		}
	}
}

type exactFieldsSample struct {
	Action    string          `json:"action"`
	ToolName  string          `json:"tool_name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

func TestCheckExactFields(t *testing.T) {
	target := &exactFieldsSample{}

	valid := []string{
		`{"action":"answer"}`,
		`{"action":"call_tool","tool_name":"x","arguments":{}}`,
		`{"action":"answer","arguments":{"TIMEZONE":"UTC"}}`, // 嵌套 key 不参与外层 Schema 校验
	}
	for _, data := range valid {
		if err := CheckExactFields([]byte(data), target); err != nil {
			t.Fatalf("CheckExactFields(%s) error = %v, want nil", data, err)
		}
	}

	invalid := map[string]string{
		"case variant present":   `{"action":"answer","Action":"call_tool"}`,
		"only case variant":      `{"Action":"call_tool"}`,
		"unknown field":          `{"action":"answer","extra":1}`,
		"tool name case variant": `{"action":"call_tool","tool_Name":"x"}`,
	}
	for name, data := range invalid {
		t.Run(name, func(t *testing.T) {
			err := CheckExactFields([]byte(data), target)
			if err == nil {
				t.Fatalf("CheckExactFields(%s) error = nil, want ErrUnknownField", data)
			}
			if !errors.Is(err, ErrUnknownField) {
				t.Fatalf("error = %v, want ErrUnknownField", err)
			}
		})
	}
}

func TestCheckExactFieldsRejectsNonStructTarget(t *testing.T) {
	var notStruct int
	if err := CheckExactFields([]byte(`{}`), &notStruct); err == nil {
		t.Fatal("error = nil, want an error for a non-struct target")
	}
	if err := CheckExactFields([]byte(`{}`), nil); err == nil {
		t.Fatal("error = nil, want an error for a nil target")
	}
}

func TestCheckExactFieldsRejectsMalformedJSON(t *testing.T) {
	var target exactFieldsSample
	err := CheckExactFields([]byte(`{"action":`), &target)
	if err == nil {
		t.Fatal("error = nil, want a syntax error")
	}
	if errors.Is(err, ErrUnknownField) {
		t.Fatalf("error = %v, want a JSON syntax error, not ErrUnknownField", err)
	}
}
