package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const fixedTime = "2026-11-30T10:00:00Z"

// newFixedExecutor 构造一个时钟固定的执行器。
//
// 注意：Invoke 的 2 秒超时是墙钟时间。在调试器里停在断点上会让它过期，
// 这些用例随之失败；这不是实现缺陷，用 Run 模式跑即可（正常耗时 0.00s）。
func newFixedExecutor(t *testing.T) *Executor {
	t.Helper()

	executor := NewExecutor()
	executor.now = func() time.Time {
		return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	}
	return executor
}

func requireToolError(t *testing.T, err error, want error) {
	t.Helper()

	if err == nil {
		t.Fatalf("error = nil, want %v", want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestDefinitionsAreCopies(t *testing.T) {
	executor := NewExecutor()

	first := executor.Definitions()
	if len(first) != 2 {
		t.Fatalf("definitions = %d, want 2", len(first))
	}

	first[0].Name = "tampered"
	first = append(first, Definition{Name: "injected"})

	second := executor.Definitions()
	if len(second) != 2 {
		t.Fatalf("definitions = %d after tampering, want 2", len(second))
	}
	if second[0].Name != NameGetCurrentTime {
		t.Fatalf("first definition = %q, want %q", second[0].Name, NameGetCurrentTime)
	}
}

func TestInvokeUnknownTool(t *testing.T) {
	executor := newFixedExecutor(t)

	_, err := executor.Invoke(context.Background(), "rm_rf", json.RawMessage(`{}`))
	requireToolError(t, err, ErrUnknownTool)

	// 名称过长时错误里要截断。
	longName := strings.Repeat("n", 200)
	_, err = executor.Invoke(context.Background(), longName, json.RawMessage(`{}`))
	requireToolError(t, err, ErrUnknownTool)
	if got := len([]rune(err.Error())); got > 200 {
		t.Fatalf("error has %d runes, want it truncated", got)
	}
}

func TestInvokeRejectsInvalidArguments(t *testing.T) {
	executor := newFixedExecutor(t)

	cases := []struct {
		name string
		raw  string
	}{
		{name: "null", raw: "null"},
		{name: "array", raw: "[]"},
		{name: "string", raw: `"query"`},
		{name: "number", raw: "42"},
		{name: "empty", raw: ""},
		{name: "blank", raw: "   "},
		{name: "trailing data", raw: `{} {}`},
		{name: "duplicate key", raw: `{"timezone":"UTC","timezone":"UTC"}`},
		{name: "unknown field", raw: `{"zone":"UTC"}`},
		{name: "oversized", raw: `{"query":"` + strings.Repeat("q", maxArgumentBytes) + `"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, toolName := range []string{NameGetCurrentTime, NameSearchProjectDocs} {
				_, err := executor.Invoke(context.Background(), toolName, json.RawMessage(tc.raw))
				requireToolError(t, err, ErrInvalidArguments)
			}
		})
	}
}

func TestGetCurrentTime(t *testing.T) {
	executor := newFixedExecutor(t)

	cases := []struct {
		name        string
		args        string
		wantZone    string
		wantTime    string
		wantInvalid bool
	}{
		{name: "default UTC", args: `{}`, wantZone: "UTC", wantTime: "2026-11-30T10:00:00Z"},
		{
			name:     "Asia/Shanghai",
			args:     `{"timezone":"Asia/Shanghai"}`,
			wantZone: "Asia/Shanghai",
			wantTime: "2026-11-30T18:00:00+08:00",
		},
		{name: "explicit empty timezone", args: `{"timezone":""}`, wantInvalid: true},
		{name: "blank timezone", args: `{"timezone":"   "}`, wantInvalid: true},
		{name: "unknown timezone", args: `{"timezone":"Mars/Olympus"}`, wantInvalid: true},
		{name: "local timezone", args: `{"timezone":"Local"}`, wantInvalid: true},
		{name: "lowercase local timezone", args: `{"timezone":"local"}`, wantInvalid: true},
		{name: "timezone wrong type", args: `{"timezone":1}`, wantInvalid: true},
		{name: "timezone too long", args: `{"timezone":"` + strings.Repeat("a", 200) + `"}`, wantInvalid: true},
		{name: "duplicate timezone", args: `{"timezone":"UTC","timezone":"UTC"}`, wantInvalid: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := executor.Invoke(context.Background(), NameGetCurrentTime, json.RawMessage(tc.args))
			if tc.wantInvalid {
				requireToolError(t, err, ErrInvalidArguments)
				return
			}
			if err != nil {
				t.Fatalf("Invoke() error = %v, want nil", err)
			}

			var out currentTimeOutput
			if err := json.Unmarshal(result.Output, &out); err != nil {
				t.Fatalf("output is not valid JSON: %v", err)
			}
			if out.Timezone != tc.wantZone {
				t.Fatalf("timezone = %q, want %q", out.Timezone, tc.wantZone)
			}
			if out.CurrentTime != tc.wantTime {
				t.Fatalf("current_time = %q, want %q", out.CurrentTime, tc.wantTime)
			}
		})
	}
}

func TestSearchProjectDocs(t *testing.T) {
	executor := NewExecutor()

	t.Run("builtin corpus match", func(t *testing.T) {
		result, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"eino"}`))
		if err != nil {
			t.Fatalf("Invoke() error = %v, want nil", err)
		}

		var out searchOutput
		if err := json.Unmarshal(result.Output, &out); err != nil {
			t.Fatalf("output is not valid JSON: %v", err)
		}
		if len(out.Documents) == 0 {
			t.Fatal("documents = 0, want at least one match")
		}
		if out.Truncated {
			t.Fatal("truncated = true, want false for the builtin corpus")
		}
	})

	t.Run("no match", func(t *testing.T) {
		result, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"绝不存在的关键词"}`))
		if err != nil {
			t.Fatalf("Invoke() error = %v, want nil", err)
		}
		if string(result.Output) != `{"documents":[],"truncated":false}` {
			t.Fatalf("output = %s, want an empty result", result.Output)
		}
	})

	t.Run("scoring and ordering", func(t *testing.T) {
		custom := NewExecutor()
		custom.docs = []document{
			{ID: "b", Title: "Eino 指南", Content: "eino eino"}, // 2*1 + 2 = 4
			{ID: "a", Title: "其他", Content: "eino 出现一次"},      // 0 + 1 = 1
			{ID: "c", Title: "Eino", Content: "正文无命中"},        // 2*1 + 0 = 2
			{ID: "z", Title: "并列", Content: "eino"},           // 0 + 1 = 1，ID 较大
			{ID: "d", Title: "不相关", Content: "别的"},            // 不命中
		}

		result, err := custom.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"EINO"}`))
		if err != nil {
			t.Fatalf("Invoke() error = %v, want nil", err)
		}

		var out searchOutput
		if err := json.Unmarshal(result.Output, &out); err != nil {
			t.Fatalf("output is not valid JSON: %v", err)
		}

		wantIDs := []string{"b", "c", "a"} // 分数降序；同分按 ID 升序，a 先于 z
		if len(out.Documents) != len(wantIDs) {
			t.Fatalf("documents = %d, want %d", len(out.Documents), len(wantIDs))
		}
		for i, want := range wantIDs {
			if out.Documents[i].ID != want {
				t.Fatalf("documents[%d].ID = %q, want %q", i, out.Documents[i].ID, want)
			}
		}
	})
}

func TestSearchSnippetRules(t *testing.T) {
	executor := NewExecutor()
	executor.docs = []document{
		{ID: "long", Title: "长文档", Content: strings.Repeat("前缀", 3000) + "关键词" + strings.Repeat("后缀", 3000)},
	}

	result, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"关键词"}`))
	if err != nil {
		t.Fatalf("Invoke() error = %v, want nil", err)
	}

	var out searchOutput
	if err := json.Unmarshal(result.Output, &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if len(out.Documents) != 1 {
		t.Fatalf("documents = %d, want 1", len(out.Documents))
	}

	snippet := out.Documents[0].Snippet
	if got := len([]rune(snippet)); got > maxSnippetRunes {
		t.Fatalf("snippet has %d runes, want at most %d", got, maxSnippetRunes)
	}
	if !strings.Contains(snippet, "关键词") {
		t.Fatalf("snippet = %q, want it to contain the match", snippet)
	}
}

func TestSearchOutputFitsSizeLimit(t *testing.T) {
	executor := NewExecutor()
	// 命中放在开头，确保每条 snippet 都接近 500 字符，三条约 4.5 KB，必然触发裁剪。
	executor.docs = []document{
		{ID: "a", Title: "标题 A", Content: "目标" + strings.Repeat("填充内容", 400)},
		{ID: "b", Title: "标题 B", Content: "目标" + strings.Repeat("更多内容", 400)},
		{ID: "c", Title: "标题 C", Content: "目标" + strings.Repeat("别的内容", 400)},
	}

	result, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"目标"}`))
	if err != nil {
		t.Fatalf("Invoke() error = %v, want nil", err)
	}
	if len(result.Output) > maxOutputBytes {
		t.Fatalf("output has %d bytes, want at most %d", len(result.Output), maxOutputBytes)
	}

	var out searchOutput
	if err := json.Unmarshal(result.Output, &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if !out.Truncated {
		t.Fatal("truncated = false, want true when results were shrunk")
	}
}

func TestSearchRejectsInvalidQueries(t *testing.T) {
	executor := NewExecutor()

	cases := []struct {
		name string
		args string
	}{
		{name: "missing query", args: `{}`},
		{name: "empty query", args: `{"query":""}`},
		{name: "blank query", args: `{"query":"   "}`},
		{name: "query too long", args: `{"query":"` + strings.Repeat("q", 300) + `"}`},
		{name: "query wrong type", args: `{"query":7}`},
		{name: "unknown field", args: `{"query":"eino","extra":1}`},
		{name: "duplicate query", args: `{"query":"a","query":"b"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(tc.args))
			requireToolError(t, err, ErrInvalidArguments)
		})
	}
}

func TestSearchDoesNotMutateCorpus(t *testing.T) {
	executor := NewExecutor()

	before := make([]document, len(executor.docs))
	copy(before, executor.docs)

	if _, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"Eino"}`)); err != nil {
		t.Fatalf("Invoke() error = %v, want nil", err)
	}

	if len(executor.docs) != len(before) {
		t.Fatalf("corpus size changed: %d -> %d", len(before), len(executor.docs))
	}
	for i := range before {
		if executor.docs[i] != before[i] {
			t.Fatalf("corpus[%d] changed after search", i)
		}
	}
}

func TestResultOutputIsCopy(t *testing.T) {
	executor := newFixedExecutor(t)

	first, err := executor.Invoke(context.Background(), NameGetCurrentTime, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Invoke() error = %v, want nil", err)
	}
	original := string(first.Output)

	// 调用方修改返回的 RawMessage 不应影响后续调用。
	for i := range first.Output {
		first.Output[i] = 'x'
	}

	second, err := executor.Invoke(context.Background(), NameGetCurrentTime, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Invoke() error = %v, want nil", err)
	}
	if string(second.Output) != original {
		t.Fatalf("second output = %s, want the original %s", second.Output, original)
	}
}

func TestInvokeRespectsCanceledContext(t *testing.T) {
	executor := newFixedExecutor(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := executor.Invoke(ctx, NameGetCurrentTime, json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("Invoke() error = nil, want a context error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
}

func TestCountOccurrences(t *testing.T) {
	cases := []struct {
		haystack string
		needle   string
		want     int
		wantHit  int
	}{
		{haystack: "aaaa", needle: "aa", want: 2, wantHit: 0},
		{haystack: "eino eino eino", needle: "eino", want: 3, wantHit: 0},
		{haystack: "nothing", needle: "eino", want: 0, wantHit: -1},
		{haystack: "anything", needle: "", want: 0, wantHit: -1},
	}

	for _, tc := range cases {
		count, first := countOccurrences(tc.haystack, tc.needle)
		if count != tc.want || first != tc.wantHit {
			t.Fatalf("countOccurrences(%q, %q) = (%d, %d), want (%d, %d)",
				tc.haystack, tc.needle, count, first, tc.want, tc.wantHit)
		}
	}
}

func TestBuiltinCorpusIsReadOnlyData(t *testing.T) {
	// 内置语料不应包含密钥或私有路径。
	executor := NewExecutor()
	for _, doc := range executor.docs {
		if strings.Contains(doc.Content, "sk-") || strings.Contains(doc.Content, "/Users/") {
			t.Fatalf("document %q contains sensitive-looking data", doc.ID)
		}
	}
	if fixedTime == "" {
		t.Fatal("fixedTime must be documented for tests")
	}
}

func TestInvokeArgumentEdgeCases(t *testing.T) {
	executor := newFixedExecutor(t)

	cases := []struct {
		name string
		args string
	}{
		{name: "trailing data", args: `{"timezone":"UTC"} extra`},
		{name: "invalid syntax", args: `{"query":}`},
		{name: "deeply nested", args: strings.Repeat(`{"a":`, 40) + "1" + strings.Repeat("}", 40)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executor.Invoke(context.Background(), NameGetCurrentTime, json.RawMessage(tc.args))
			requireToolError(t, err, ErrInvalidArguments)
		})
	}
}

func TestSearchShrinksSnippetWhenSingleResultIsTooLarge(t *testing.T) {
	// 标题很长时，单条结果的 JSON 也会超过 4 KiB，此时应缩短 snippet 而不是继续删结果。
	executor := NewExecutor()
	// 标题约 3.6 KB、snippet 约 1.5 KB：单条结果超限，但缩短 snippet 后能放进 4 KiB。
	executor.docs = []document{
		{ID: "big", Title: strings.Repeat("超长标题", 300), Content: "目标" + strings.Repeat("正文", 400)},
	}

	result, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"目标"}`))
	if err != nil {
		t.Fatalf("Invoke() error = %v, want nil", err)
	}
	if len(result.Output) > maxOutputBytes {
		t.Fatalf("output has %d bytes, want at most %d", len(result.Output), maxOutputBytes)
	}

	var out searchOutput
	if err := json.Unmarshal(result.Output, &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if len(out.Documents) != 1 {
		t.Fatalf("documents = %d, want 1", len(out.Documents))
	}
	if !out.Truncated {
		t.Fatal("truncated = false, want true when the snippet was shortened")
	}
}

func TestSearchFailsWhenResultCannotFit(t *testing.T) {
	// 标题本身超过 4 KiB 时，无论怎么裁剪都无法满足上限，必须返回 ErrToolFailed。
	executor := NewExecutor()
	executor.docs = []document{
		{ID: "huge", Title: strings.Repeat("标", 5000), Content: "目标"},
	}

	_, err := executor.Invoke(context.Background(), NameSearchProjectDocs, json.RawMessage(`{"query":"目标"}`))
	requireToolError(t, err, ErrToolFailed)
}

func TestInvokeRejectsCaseVariantArguments(t *testing.T) {
	executor := newFixedExecutor(t)

	cases := []struct {
		name string
		tool string
		args string
	}{
		{name: "timezone variant", tool: NameGetCurrentTime, args: `{"timezone":"UTC","TIMEZONE":"Asia/Shanghai"}`},
		{name: "only Timezone", tool: NameGetCurrentTime, args: `{"Timezone":"UTC"}`},
		{name: "query variant", tool: NameSearchProjectDocs, args: `{"query":"a","QUERY":"b"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executor.Invoke(context.Background(), tc.tool, json.RawMessage(tc.args))
			requireToolError(t, err, ErrInvalidArguments)
			if !strings.Contains(err.Error(), "unknown object field") {
				t.Fatalf("error = %q, want it to report the non-exact field name", err)
			}
		})
	}
}
