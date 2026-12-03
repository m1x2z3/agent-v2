package document

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSplitMarkdownStructure(t *testing.T) {
	tests := []struct {
		name   string
		source string
		parts  []string
		paths  [][]string
	}{
		{
			name:   "ATX hierarchy and repeated heading",
			source: "序言\n\n# 第一章\n\n正文\n\n### 小节\n内容\n\n## 同级\n内容\n\n## 同级\n结尾\n",
			parts:  []string{"序言\n", "# 第一章\n\n正文\n", "### 小节\n内容\n", "## 同级\n内容\n", "## 同级\n结尾\n"},
			paths:  [][]string{{}, {"第一章"}, {"第一章", "小节"}, {"第一章", "同级"}, {"第一章", "同级"}},
		},
		{
			name:   "Setext multiline and CRLF",
			source: "总标题\r\n======\r\n\r\n正文\r\n\r\n子标题\r\n第二行\r\n------\r\n内容\r\n",
			parts:  []string{"总标题\r\n======\r\n\r\n正文\r\n", "子标题\r\n第二行\r\n------\r\n内容\r\n"},
			paths:  [][]string{{"总标题"}, {"总标题", "子标题\r\n第二行"}},
		},
		{
			name:   "code heading is not section",
			source: "# 外层\n\n```md\n# 不是标题\n```\n\n~~~\n## 仍是代码\n~~~\n\n# 后续\n",
			parts:  []string{"# 外层\n\n```md\n# 不是标题\n```\n\n~~~\n## 仍是代码\n~~~\n", "# 后续\n"},
			paths:  [][]string{{"外层"}, {"后续"}},
		},
		{
			name:   "nested containers preserve source",
			source: "# 外层\n\n> ## 引用标题\n>\n> - 项目\n>   ```go\n>   code()\n>   ```\n\n- 列表\n  - 子项\n\n# 末尾\n",
			parts:  []string{"# 外层\n\n> ## 引用标题\n>\n> - 项目\n>   ```go\n>   code()\n>   ```\n\n- 列表\n  - 子项\n", "# 末尾\n"},
			paths:  [][]string{{"外层"}, {"末尾"}},
		},
		{
			name:   "raw HTML and reference definitions",
			source: "[link]: https://invalid.example \"title\"\n\n# 标题\n\n<!--\n# 非标题\n-->\n\n[正文][link]\n\n---\n\n<div>raw</div>\n",
			parts:  []string{"[link]: https://invalid.example \"title\"\n", "# 标题\n\n<!--\n# 非标题\n-->\n\n[正文][link]\n\n---\n\n<div>raw</div>\n"},
			paths:  [][]string{{}, {"标题"}},
		},
		{
			name:   "empty and inline-marked headings",
			source: "#\n\n空标题正文\n\n### **加粗** `代码` ###\n文本",
			parts:  []string{"#\n\n空标题正文\n", "### **加粗** `代码` ###\n文本"},
			paths:  [][]string{{""}, {"", "**加粗** `代码`"}},
		},
		{
			name:   "indented code blank lines and EOF",
			source: " \n\n    # code\n\n    more\n\n正文",
			parts:  []string{"    # code\n\n    more\n\n正文"},
			paths:  [][]string{{}},
		},
		{
			name:   "definitions only",
			source: "[a]: https://invalid.example\n[b]: /relative\n  \"title\"\n",
			parts:  []string{"[a]: https://invalid.example\n[b]: /relative\n  \"title\"\n"},
			paths:  [][]string{{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks, err := Split(tt.source, FormatMarkdown)
			if err != nil {
				t.Fatal(err)
			}
			assertChunks(t, tt.source, chunks)
			if len(chunks) != len(tt.parts) {
				t.Fatalf("chunk count = %d, want %d; chunks = %#v", len(chunks), len(tt.parts), chunks)
			}
			for i, chunk := range chunks {
				if chunk.Content != tt.parts[i] {
					t.Errorf("chunk %d content = %q, want %q", i, chunk.Content, tt.parts[i])
				}
				if strings.Join(chunk.HeadingPath, "\x00") != strings.Join(tt.paths[i], "\x00") ||
					len(chunk.HeadingPath) != len(tt.paths[i]) {
					t.Errorf("chunk %d path = %q, want %q", i, chunk.HeadingPath, tt.paths[i])
				}
			}
		})
	}
}

func TestSplitTextDoesNotInterpretMarkdown(t *testing.T) {
	source := "# 一\n\n## 二\n\n```\n# 三\n```\r\n"
	chunks, err := Split(source, FormatText)
	if err != nil {
		t.Fatal(err)
	}
	assertChunks(t, source, chunks)
	if len(chunks) != 1 || len(chunks[0].HeadingPath) != 0 || chunks[0].Content != source {
		t.Fatalf("unexpected text chunks: %#v", chunks)
	}
}

func TestSplitSourceLocationsAndHeadingLevels(t *testing.T) {
	source := "\r\n# 一\r\n\r\n甲\r\n## 二\r\n乙"
	chunks, err := Split(source, FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	want := []Chunk{
		{Sequence: 1, HeadingPath: []string{"一"}, StartByte: 2, EndByte: 16, StartLine: 2, EndLine: 4, Content: "# 一\r\n\r\n甲\r\n"},
		{Sequence: 2, HeadingPath: []string{"一", "二"}, StartByte: 16, EndByte: 27, StartLine: 5, EndLine: 6, Content: "## 二\r\n乙"},
	}
	// 手写字节区间与行号，不用生产函数推导预期值。
	if !reflect.DeepEqual(chunks, want) {
		t.Fatalf("locations = %#v, want %#v", chunks, want)
	}
	source = "# a\n## b\n### c\n#### d\n##### e\n###### f\n## g\n"
	chunks, err = Split(source, FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	assertChunks(t, source, chunks)
	if len(chunks) != 7 || !reflect.DeepEqual(chunks[5].HeadingPath, []string{"a", "b", "c", "d", "e", "f"}) ||
		!reflect.DeepEqual(chunks[6].HeadingPath, []string{"a", "g"}) {
		t.Fatalf("unexpected hierarchy: %#v", chunks)
	}
}

func TestSplitSkipsOnlyBlankSpans(t *testing.T) {
	for _, source := range []string{
		strings.Repeat(" ", MaxChunkBytes) + "正文",
		"正文\n" + strings.Repeat("\n", MaxChunkBytes) + "末尾",
		strings.Repeat("a", MaxChunkBytes) + strings.Repeat(" ", MaxChunkBytes),
		"   # 标题\n\n\t中文\n\n# 末尾\n",
	} {
		for _, format := range []string{FormatText, FormatMarkdown} {
			chunks, err := Split(source, format)
			// 首个夹具在 Markdown 中是超长缩进代码，必须拒绝而非剥去缩进。
			if format == FormatMarkdown && strings.HasPrefix(source, strings.Repeat(" ", MaxChunkBytes)) {
				if !errors.Is(err, ErrCodeBlockTooLarge) || chunks != nil {
					t.Fatalf("oversized indented code: %v", err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			assertChunks(t, source, chunks)
		}
	}
}

func TestSplitChunkBoundaries(t *testing.T) {
	tests := []struct {
		name   string
		source string
		sizes  []int
	}{
		{"exact limit", strings.Repeat("a", MaxChunkBytes), []int{MaxChunkBytes}},
		{"one byte over", strings.Repeat("a", MaxChunkBytes+1), []int{MaxChunkBytes, 1}},
		{"Chinese rune", strings.Repeat("中", 2000), []int{4095, 1905}},
		{"emoji rune", strings.Repeat("a", 4095) + "🙂尾", []int{4095, 7}},
		{"prefer lines", strings.Repeat("a", 2999) + "\n" + strings.Repeat("b", 2000), []int{3000, 2000}},
		{"keep CRLF", strings.Repeat("a", 4095) + "\r\nb", []int{4095, 3}},
		{"merge adjacent blocks", "one\n\ntwo\n\nthree", []int{15}},
	}
	for _, tt := range tests {
		for _, format := range []string{FormatText, FormatMarkdown} {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				chunks, err := Split(tt.source, format)
				if err != nil {
					t.Fatal(err)
				}
				assertChunks(t, tt.source, chunks)
				var sizes []int
				for _, c := range chunks {
					sizes = append(sizes, len(c.Content))
				}
				if !reflect.DeepEqual(sizes, tt.sizes) {
					t.Fatalf("sizes = %v, want %v", sizes, tt.sizes)
				}
			})
		}
	}
}

func TestSplitCodeIsIndivisible(t *testing.T) {
	tests := []struct {
		name   string
		source string
		code   string
	}{
		{"fenced", "prefix\n\n```\n" + strings.Repeat("x", 4087) + "\n```\n\n\n\n# next\n",
			"```\n" + strings.Repeat("x", 4087) + "\n```\n"},
		{"indented", "prefix\n\n    " + strings.Repeat("x", 4091) + "\n\nend",
			"    " + strings.Repeat("x", 4091) + "\n"},
		{"unclosed", "prefix\n\n~~~\n" + strings.Repeat("x", 4092),
			"~~~\n" + strings.Repeat("x", 4092)},
		{"unclosed trailing whitespace", "prefix\n\n```\nx\n\n  \n",
			"```\nx\n\n  \n"},
		{"quoted", "prefix\n\n> ```\n> " + strings.Repeat("x", 4080) + "\n> ```\n\nend",
			"> ```\n> " + strings.Repeat("x", 4080) + "\n> ```\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks, err := Split(tt.source, FormatMarkdown)
			if err != nil {
				t.Fatal(err)
			}
			assertChunks(t, tt.source, chunks)
			found := false
			for _, c := range chunks {
				if strings.Contains(c.Content, tt.code) {
					found = true
				}
			}
			if !found {
				t.Fatal("code source was split or lost")
			}
		})
	}
}

func TestSplitRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name, source, format string
		want                 error
	}{
		{"empty", "", FormatText, ErrInvalidSource},
		{"blank", "\r\n \t\u3000", FormatMarkdown, ErrInvalidSource},
		{"NUL", "private-title\x00private-content", FormatText, ErrInvalidSource},
		{"UTF8", "\xffprivate-content", FormatMarkdown, ErrInvalidSource},
		{"size", strings.Repeat("a", MaxSourceBytes+1), FormatText, ErrSourceTooLarge},
		{"format", "private-content", "private-format", ErrUnsupportedFormat},
		{"fence over limit", "safe\n\n```\n" + strings.Repeat("x", 4088) + "\n```\n", FormatMarkdown, ErrCodeBlockTooLarge},
		{"unclosed fence", "```\n" + strings.Repeat("x", MaxChunkBytes), FormatMarkdown, ErrCodeBlockTooLarge},
		{"unclosed blank code", "```\n" + strings.Repeat(" \n", MaxChunkBytes/2), FormatMarkdown, ErrCodeBlockTooLarge},
		{"indented code", "    " + strings.Repeat("x", MaxChunkBytes), FormatMarkdown, ErrCodeBlockTooLarge},
		{"quoted container", "> ```\n> x\n> ```\n>\n> " + strings.Repeat("x", MaxChunkBytes), FormatMarkdown, ErrCodeBlockTooLarge},
		{"list container", "- paragraph\n\n  ```\n  x\n  ```\n\n  " + strings.Repeat("x", MaxChunkBytes), FormatMarkdown, ErrCodeBlockTooLarge},
		{"chunk count", strings.Repeat("# same\n", MaxChunks+1), FormatMarkdown, ErrTooManyChunks},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks, err := Split(tt.source, tt.format)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if chunks != nil {
				t.Fatal("failure returned partial chunks")
			}
			for _, formatted := range []string{fmt.Sprint(err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
				if strings.Contains(formatted, "private-") {
					t.Fatal("error leaks input")
				}
			}
		})
	}
}

func TestSplitLimitsAndMetadataIsolation(t *testing.T) {
	for _, format := range []string{FormatMarkdown, FormatText} {
		source := strings.Repeat("a", MaxSourceBytes)
		chunks, err := Split(source, format)
		if err != nil {
			t.Fatal(err)
		}
		assertChunks(t, source, chunks)
		if len(chunks) != MaxSourceBytes/MaxChunkBytes {
			t.Fatalf("chunk count = %d", len(chunks))
		}
	}
	source := strings.Repeat("# same\n", MaxChunks)
	chunks, err := Split(source, FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	assertChunks(t, source, chunks)
	if len(chunks) != MaxChunks {
		t.Fatalf("chunk count = %d", len(chunks))
	}
	chunks[0].HeadingPath[0] = "changed"
	if chunks[1].HeadingPath[0] != "same" {
		t.Fatal("chunks share mutable heading path")
	}

	source = "# root\n" + strings.Repeat("a", 5000)
	chunks, err = Split(source, FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	chunks[0].HeadingPath[0] = "changed"
	if chunks[1].HeadingPath[0] != "root" {
		t.Fatal("split parts share mutable heading path")
	}
}

func TestSplitDeterministicAndConcurrent(t *testing.T) {
	source := "# 中文\n\n> ```\n> code\n> ```\n\n## 子标题\n" + strings.Repeat("文", 2000)
	want, err := Split(source, FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				got, err := Split(source, FormatMarkdown)
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Error("concurrent result differs")
					return
				}
			}
		}()
	}
	wg.Wait()
}

// 独立检查输出契约，不复用生产定位函数，避免测试与实现犯同一种偏移错误。
func assertChunks(t *testing.T, source string, chunks []Chunk) {
	t.Helper()
	if len(chunks) == 0 || len(chunks) > MaxChunks {
		t.Fatalf("invalid chunk count %d", len(chunks))
	}
	previous := 0
	for i, c := range chunks {
		if c.Sequence != i+1 || c.StartByte < previous || c.EndByte <= c.StartByte || c.EndByte > len(source) {
			t.Fatalf("invalid chunk range/sequence: %#v", c)
		}
		if strings.TrimSpace(source[previous:c.StartByte]) != "" {
			t.Fatalf("nonblank source lost before chunk %d", i)
		}
		if c.Content != source[c.StartByte:c.EndByte] || len(c.Content) > MaxChunkBytes ||
			strings.TrimSpace(c.Content) == "" || !utf8.ValidString(c.Content) {
			t.Fatalf("invalid chunk content at %d", i)
		}
		startLine := 1 + strings.Count(source[:c.StartByte], "\n")
		endLine := 1 + strings.Count(source[:c.EndByte-1], "\n")
		if c.StartLine != startLine || c.EndLine != endLine || len(c.HeadingPath) > 6 {
			t.Fatalf("invalid location/heading metadata: %#v", c)
		}
		previous = c.EndByte
	}
	if strings.TrimSpace(source[previous:]) != "" {
		t.Fatal("nonblank source lost after final chunk")
	}
}

func FuzzSplit(f *testing.F) {
	for _, seed := range []string{
		"# 中文\r\n\r\n正文\n", "[a]: /url\n\n[a]\n", "> - ```\n>   x\n>   ```\n",
		"heading\n===\n", "---\n", "```\n```\n", "  - > nested\n", "<!--\nx\n-->\n",
		"\tcode\n", "\x00", "\xff", strings.Repeat("中", 2000), strings.Repeat("# a\n", 513),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, source string) {
		for _, format := range []string{FormatMarkdown, FormatText} {
			chunks, err := Split(source, format)
			if err != nil {
				if chunks != nil {
					t.Fatal("error returned partial result")
				}
				if errors.Is(err, ErrSourcePosition) {
					t.Fatalf("valid parser source positions were not handled: %v", err)
				}
				if len(source) <= MaxSourceBytes && utf8.ValidString(source) &&
					!strings.ContainsRune(source, 0) && strings.TrimSpace(source) != "" &&
					(format == FormatText || (len(source) <= MaxChunkBytes && !errors.Is(err, ErrTooManyChunks))) {
					t.Fatalf("small valid source rejected: %v", err)
				}
				continue
			}
			assertChunks(t, source, chunks)
			again, err := Split(source, format)
			if err != nil || !reflect.DeepEqual(chunks, again) {
				t.Fatal("nondeterministic split")
			}
		}
	})
}
