package structuredoutput

import (
	"errors"
	"strings"
	"testing"
)

// marker 用于确认错误文本不泄漏原始输入内容。
const marker = "SECRET-MARKER-should-not-appear"

// decoders 返回三种类型的解码入口，便于对共同规则做表驱动测试。
func decoders() []struct {
	name string
	fn   func(string) error
} {
	return []struct {
		name string
		fn   func(string) error
	}{
		{name: "TaskAnalysis", fn: func(raw string) error { _, err := DecodeTaskAnalysis(raw); return err }},
		{name: "ToolDecision", fn: func(raw string) error { _, err := DecodeToolDecision(raw); return err }},
		{name: "FinalAnswer", fn: func(raw string) error { _, err := DecodeFinalAnswer(raw); return err }},
	}
}

func requireInvalidJSON(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("error = nil, want an error")
	}
	if !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("error = %v, want ErrInvalidJSON", err)
	}
	if errors.Is(err, ErrInvalidSemantics) {
		t.Fatalf("error = %v, must not also match ErrInvalidSemantics", err)
	}
}

func requireInvalidSemantics(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("error = nil, want an error")
	}
	if !errors.Is(err, ErrInvalidSemantics) {
		t.Fatalf("error = %v, want ErrInvalidSemantics", err)
	}
	if errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("error = %v, must not also match ErrInvalidJSON", err)
	}
}

func TestDecodeRejectsMalformedJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "whitespace only", raw: "   \n\t "},
		{name: "not json", raw: "not json at all"},
		{name: "array", raw: "[]"},
		{name: "string", raw: `"text"`},
		{name: "number", raw: "42"},
		{name: "null", raw: "null"},
		{name: "two values", raw: `{"a":1} {"b":2}`},
		{name: "trailing garbage", raw: `{"a":1} <html>oops</html>`},
		{name: "truncated object", raw: `{"summary":"x"`},
		{name: "truncated after key", raw: `{"summary":`},
		{name: "unclosed fence", raw: "```json\n{\"a\":1}"},
		{name: "fence with empty body", raw: "``````"},
		{name: "multiple fences", raw: "```json\n{\"a\":1}\n```\n```json\n{\"b\":2}\n```"},
		{name: "text outside fence", raw: "先说明一下\n```json\n{\"a\":1}\n```"},
		{name: "text after fence", raw: "```json\n{\"a\":1}\n```\n补充说明"},
		{name: "unsupported fence language", raw: "```yaml\n{\"a\":1}\n```"},
		{name: "fence language with suffix", raw: "```json5\n{\"a\":1}\n```"},
		{name: "unknown field", raw: `{"unknown_field":1}`},
	}

	for _, decoder := range decoders() {
		t.Run(decoder.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					requireInvalidJSON(t, decoder.fn(tt.raw))
				})
			}
		})
	}
}

func TestDecodeRejectsOversizedInput(t *testing.T) {
	huge := `{"summary":"` + strings.Repeat("a", maxRawBytes) + `"}`

	for _, decoder := range decoders() {
		t.Run(decoder.name, func(t *testing.T) {
			requireInvalidJSON(t, decoder.fn(huge))
		})
	}
}

func TestDecodeTaskAnalysis(t *testing.T) {
	valid := []struct {
		name string
		raw  string
		want string
	}{
		{name: "plain", raw: `{"summary":"分析用户问题"}`, want: "分析用户问题"},
		{name: "surrounding whitespace", raw: "  \n{\"summary\":\"x\"}\n  ", want: "x"},
		{name: "json fence", raw: "```json\n{\"summary\":\"x\"}\n```", want: "x"},
		{name: "uppercase json fence", raw: "```JSON\n{\"summary\":\"x\"}\n```", want: "x"},
		{name: "mixed case json fence", raw: "```Json\n{\"summary\":\"x\"}\n```", want: "x"},
		{name: "bare fence", raw: "```\n{\"summary\":\"x\"}\n```", want: "x"},
		{name: "language tag on the same line", raw: "```json{\"summary\":\"x\"}```", want: "x"},
		{name: "bare fence on the same line", raw: "```{\"summary\":\"x\"}```", want: "x"},
	}

	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeTaskAnalysis(tt.raw)
			if err != nil {
				t.Fatalf("DecodeTaskAnalysis() error = %v, want nil", err)
			}
			if got.Summary != tt.want {
				t.Fatalf("Summary = %q, want %q", got.Summary, tt.want)
			}
		})
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{name: "missing summary", raw: `{}`},
		{name: "empty summary", raw: `{"summary":""}`},
		{name: "blank summary", raw: `{"summary":"   "}`},
		{name: "summary wrong type", raw: `{"summary":123}`},
	}
	for _, tt := range invalid {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			_, err := DecodeTaskAnalysis(tt.raw)
			if tt.name == "summary wrong type" {
				requireInvalidJSON(t, err)
				return
			}
			requireInvalidSemantics(t, err)
		})
	}
}

func TestDecodeToolDecision(t *testing.T) {
	t.Run("call_tool with empty object arguments", func(t *testing.T) {
		got, err := DecodeToolDecision(`{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		if got.Action != ActionCallTool || got.ToolName != "get_current_time" {
			t.Fatalf("decision = %+v, want a call_tool decision", got)
		}
		if string(got.Arguments) != "{}" {
			t.Fatalf("Arguments = %s, want the original object", got.Arguments)
		}
	})

	t.Run("arguments keep raw numeric form", func(t *testing.T) {
		got, err := DecodeToolDecision(`{"action":"call_tool","tool_name":"search","arguments":{"n":1.50,"i":7}}`)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		if string(got.Arguments) != `{"n":1.50,"i":7}` {
			t.Fatalf("Arguments = %s, want the untouched raw JSON", got.Arguments)
		}
	})

	t.Run("unknown tool name passes syntax only", func(t *testing.T) {
		// 本阶段不做工具白名单；这里只证明它是数据，不会被授权或执行。
		got, err := DecodeToolDecision(`{"action":"call_tool","tool_name":"not_a_real_tool","arguments":{}}`)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		if got.ToolName != "not_a_real_tool" {
			t.Fatalf("ToolName = %q", got.ToolName)
		}
	})

	t.Run("answer without arguments", func(t *testing.T) {
		got, err := DecodeToolDecision(`{"action":"answer"}`)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		if got.Action != ActionAnswer {
			t.Fatalf("Action = %q, want %q", got.Action, ActionAnswer)
		}
	})

	t.Run("answer with null arguments", func(t *testing.T) {
		if _, err := DecodeToolDecision(`{"action":"answer","arguments":null}`); err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
	})

	semanticErrors := []struct {
		name string
		raw  string
	}{
		{name: "missing action", raw: `{"tool_name":"x","arguments":{}}`},
		{name: "empty action", raw: `{"action":""}`},
		{name: "unknown action", raw: `{"action":"run"}`},
		{name: "call_tool without tool_name", raw: `{"action":"call_tool","arguments":{}}`},
		{name: "call_tool blank tool_name", raw: `{"action":"call_tool","tool_name":"  ","arguments":{}}`},
		{name: "call_tool without arguments", raw: `{"action":"call_tool","tool_name":"x"}`},
		{name: "call_tool null arguments", raw: `{"action":"call_tool","tool_name":"x","arguments":null}`},
		{name: "call_tool array arguments", raw: `{"action":"call_tool","tool_name":"x","arguments":[]}`},
		{name: "call_tool string arguments", raw: `{"action":"call_tool","tool_name":"x","arguments":"{}"}`},
		{name: "call_tool number arguments", raw: `{"action":"call_tool","tool_name":"x","arguments":1}`},
		{name: "answer with tool_name", raw: `{"action":"answer","tool_name":"x"}`},
		{name: "answer with empty object arguments", raw: `{"action":"answer","arguments":{}}`},
		{name: "answer with string arguments", raw: `{"action":"answer","arguments":"x"}`},
	}

	for _, tt := range semanticErrors {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			_, err := DecodeToolDecision(tt.raw)
			requireInvalidSemantics(t, err)
		})
	}
}

func TestDecodeFinalAnswer(t *testing.T) {
	got, err := DecodeFinalAnswer("```json\n{\"answer\":\"最终答案\"}\n```")
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if got.Answer != "最终答案" {
		t.Fatalf("Answer = %q", got.Answer)
	}

	for _, tt := range []struct {
		name string
		raw  string
	}{
		{name: "missing answer", raw: `{}`},
		{name: "empty answer", raw: `{"answer":""}`},
		{name: "blank answer", raw: `{"answer":"  "}`},
		{name: "answer with NUL", raw: `{"answer":"a\u0000b"}`},
	} {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			_, err := DecodeFinalAnswer(tt.raw)
			requireInvalidSemantics(t, err)
		})
	}

	t.Run("answer wrong type", func(t *testing.T) {
		_, err := DecodeFinalAnswer(`{"answer":42}`)
		requireInvalidJSON(t, err)
	})
}

func TestDecodeErrorsDoNotEchoInput(t *testing.T) {
	inputs := []string{
		`{"summary":"` + marker + `","unknown":1}`,
		`{"summary":` + marker + `}`,
		`{"answer":"` + marker + `"} trailing`,
		`not json ` + marker,
	}

	for _, raw := range inputs {
		for _, decoder := range decoders() {
			t.Run(decoder.name, func(t *testing.T) {
				err := decoder.fn(raw)
				if err == nil {
					t.Fatalf("error = nil, want an error for %q", raw)
				}
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("error = %q, must not echo the input", err)
				}
			})
		}
	}
}

func TestDecodeAcceptsValidPayloadWithMarker(t *testing.T) {
	// 合法输入里出现同样文本时不应报错，说明上面的断言不是因为巧合。
	if _, err := DecodeTaskAnalysis(`{"summary":"` + marker + `"}`); err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
}

func TestDecodeAllowsFencedJSONWithInnerBackticks(t *testing.T) {
	// 围栏内 JSON 字符串合法包含 ``` 时必须能解析：之前按字面 ``` 拒绝是误判。
	// 真正的多重围栏仍会在 JSON 解析阶段被「尾部数据」拒绝（见共同表驱动）。
	got, err := DecodeTaskAnalysis("```json\n{\"summary\":\"用 ``` 包裹代码块\"}\n```")
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if got.Summary != "用 ``` 包裹代码块" {
		t.Fatalf("Summary = %q", got.Summary)
	}

	// 对照：同样的内容不加围栏也应成功。
	plain, err := DecodeTaskAnalysis("{\"summary\":\"用 ``` 包裹代码块\"}")
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if plain.Summary != got.Summary {
		t.Fatalf("fenced and plain results differ: %q vs %q", got.Summary, plain.Summary)
	}
}

func TestDecodeUnknownFieldNameIsTruncated(t *testing.T) {
	name := strings.Repeat("F", 4000)

	_, err := DecodeTaskAnalysis(`{"` + name + `":1}`)
	requireInvalidJSON(t, err)

	const maxErrorRunes = 200
	if got := len([]rune(err.Error())); got > maxErrorRunes {
		t.Fatalf("error has %d runes, want at most %d: %.80q", got, maxErrorRunes, err)
	}
	if !strings.Contains(err.Error(), "unknown object field") {
		t.Fatalf("error = %q, want it to mention the unknown field", err)
	}
}

func TestDecodeRejectsDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "conflicting action",
			raw:  `{"action":"answer","action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
		},
		{
			name: "identical duplicate action",
			raw:  `{"action":"answer","action":"answer"}`,
		},
		{
			name: "duplicate summary",
			raw:  `{"summary":"a","summary":"b"}`,
		},
		{
			name: "nested duplicate in arguments",
			raw:  `{"action":"call_tool","tool_name":"get_current_time","arguments":{"timezone":"UTC","timezone":"Asia/Shanghai"}}`,
		},
		{
			name: "duplicate answer",
			raw:  `{"answer":"a","answer":"b"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, decoder := range decoders() {
				t.Run(decoder.name, func(t *testing.T) {
					err := decoder.fn(tc.raw)
					requireInvalidJSON(t, err)
					if !strings.Contains(err.Error(), "duplicate object key") {
						t.Fatalf("error = %q, want it to mention a duplicate object key", err)
					}
				})
			}
		})
	}
}

func TestDecodeContinueAction(t *testing.T) {
	t.Run("continue without tool fields", func(t *testing.T) {
		got, err := DecodeToolDecision(`{"action":"continue"}`)
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		if got.Action != ActionContinue {
			t.Fatalf("Action = %q, want %q", got.Action, ActionContinue)
		}
	})

	t.Run("continue with null arguments", func(t *testing.T) {
		if _, err := DecodeToolDecision(`{"action":"continue","arguments":null}`); err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
	})

	invalid := []struct {
		name string
		raw  string
	}{
		{name: "continue with tool_name", raw: `{"action":"continue","tool_name":"get_current_time"}`},
		{name: "continue with empty object arguments", raw: `{"action":"continue","arguments":{}}`},
		{name: "continue with string arguments", raw: `{"action":"continue","arguments":"x"}`},
	}

	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := DecodeToolDecision(tc.raw)
			requireInvalidSemantics(t, err)
		})
	}
}

func TestDecodeRejectsDeeplyNestedJSON(t *testing.T) {
	// jsonstrict 的嵌套上限是 32 层；这里构造 40 层，验证错误被归类为无效 JSON。
	deep := strings.Repeat(`{"a":`, 40) + "1" + strings.Repeat("}", 40)

	_, err := DecodeTaskAnalysis(deep)
	requireInvalidJSON(t, err)
	if !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("error = %q, want it to mention the nesting limit", err)
	}
}

func TestDecodeRejectsCaseVariantFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		fn   func(string) error
	}{
		{
			name: "mixed action and Action",
			raw:  `{"action":"answer","Action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
			fn:   func(raw string) error { _, err := DecodeToolDecision(raw); return err },
		},
		{
			name: "only Action",
			raw:  `{"Action":"call_tool"}`,
			fn:   func(raw string) error { _, err := DecodeToolDecision(raw); return err },
		},
		{
			name: "summary and Summary",
			raw:  `{"summary":"a","Summary":"b"}`,
			fn:   func(raw string) error { _, err := DecodeTaskAnalysis(raw); return err },
		},
		{
			name: "answer and Answer",
			raw:  `{"answer":"a","Answer":"b"}`,
			fn:   func(raw string) error { _, err := DecodeFinalAnswer(raw); return err },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fn(tc.raw)
			requireInvalidJSON(t, err)
			if !strings.Contains(err.Error(), "unknown object field") {
				t.Fatalf("error = %q, want it to report the non-exact field name", err)
			}
		})
	}
}

func TestDecodeAllowsCaseVariantNestedArguments(t *testing.T) {
	// arguments 是工具自定义参数，外层 Schema 不校验其内部 key。
	got, err := DecodeToolDecision(`{"action":"call_tool","tool_name":"get_current_time","arguments":{"TIMEZONE":"UTC"}}`)
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if string(got.Arguments) != `{"TIMEZONE":"UTC"}` {
		t.Fatalf("Arguments = %s, want the raw nested object", got.Arguments)
	}
}
