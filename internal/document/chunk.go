// Package document 实现本地文档处理；切分不访问文件、数据库或模型。
package document

import (
	"errors"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

const (
	FormatMarkdown   = "markdown"
	FormatText       = "text"
	ChunkingStrategy = "markdown-text-v1"
	MaxSourceBytes   = 1 << 20
	MaxChunkBytes    = 4 << 10
	MaxChunks        = 512
)

// 错误仅包含固定诊断，不携带原文、标题或路径；调用方用 errors.Is 分类。
var (
	ErrInvalidSource     = errors.New("document: source must be nonblank UTF-8 without NUL")
	ErrSourceTooLarge    = errors.New("document: source exceeds size limit")
	ErrUnsupportedFormat = errors.New("document: unsupported format")
	ErrCodeBlockTooLarge = errors.New("document: code block or containing block exceeds chunk limit")
	ErrTooManyChunks     = errors.New("document: chunk count exceeds limit")
	ErrSourcePosition    = errors.New("document: invalid Markdown source position")
)

// Chunk 保存原文片段。字节区间为 [StartByte, EndByte)，行号从 1 开始且含末行。
// 标题路径只作元数据，不拼接进 Content；Sequence 从 1 开始。
type Chunk struct {
	Sequence    int
	HeadingPath []string
	StartByte   int
	EndByte     int
	StartLine   int
	EndLine     int
	Content     string
}

// Split 按固定策略切分原文，同一输入产生相同结果；任何失败均不返回部分结果。
func Split(source, format string) ([]Chunk, error) {
	if err := validateSource(source, format); err != nil {
		return nil, err
	}

	// 行索引只构建一次，字节偏移始终指向未经换行归一化的原文。
	b := chunkBuilder{source: source, lineStarts: []int{0}}
	for i := 0; i < len(source); i++ {
		if source[i] == '\n' {
			b.lineStarts = append(b.lineStarts, i+1)
		}
	}
	if format == FormatText {
		if err := b.addBlock(0, len(source), nil, false); err != nil {
			return nil, err
		}
		return b.chunks, nil
	}

	// 每次调用独立解析，使用默认 CommonMark，不启用扩展或 HTML 渲染。
	// 用相邻顶层节点的起始行圈定原文，不能用节点 Text 重建源码：
	// 后者可能不含围栏、容器标记、缩进和引用定义等语法。
	raw := []byte(source)
	root := goldmark.New().Parser().Parse(text.NewReader(raw))
	var headings []heading
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		start, err := b.blockStart(node)
		if err != nil {
			return nil, err
		}
		if node == root.FirstChild() && strings.TrimSpace(source[:start]) != "" {
			return nil, ErrSourcePosition
		}
		end := len(source)
		if next := node.NextSibling(); next != nil {
			end, err = b.blockStart(next)
			if err != nil {
				return nil, err
			}
		}
		if end <= start {
			return nil, ErrSourcePosition
		}

		if h, ok := node.(*ast.Heading); ok {
			// 新标题即使与前一标题同名也必须形成边界；跳级不虚构空标题。
			b.mergeAllowed = false
			for len(headings) > 0 && headings[len(headings)-1].level >= h.Level {
				headings = headings[:len(headings)-1]
			}
			headings = append(headings, heading{h.Level, strings.TrimSpace(string(h.Lines().Value(raw)))})
		}
		path := make([]string, len(headings))
		for i, h := range headings {
			path[i] = h.title
		}
		// 含代码的顶层容器整体不可拆，防止在列表或引用内部切断代码。
		indivisible, codeEnd := codeBoundary(node)
		end = b.trimBlankLines(start, end, codeEnd)
		if err := b.addBlock(start, end, path, indivisible); err != nil {
			return nil, err
		}
	}
	if len(b.chunks) == 0 {
		return nil, ErrSourcePosition
	}
	return b.chunks, nil
}

// 导入器在查询已有版本前也需校验原文，但重用版本无需重新解析 Markdown。
func validateSource(source, format string) error {
	if format != FormatMarkdown && format != FormatText {
		return ErrUnsupportedFormat
	}
	if len(source) > MaxSourceBytes {
		return ErrSourceTooLarge
	}
	if !utf8.ValidString(source) || strings.IndexByte(source, 0) >= 0 || strings.TrimSpace(source) == "" {
		return ErrInvalidSource
	}
	return nil
}

type heading struct {
	level int
	title string
}

type chunkBuilder struct {
	source       string
	lineStarts   []int
	chunks       []Chunk
	mergeAllowed bool
}

func (b *chunkBuilder) lineAt(offset int) int {
	return sort.Search(len(b.lineStarts), func(i int) bool { return b.lineStarts[i] > offset })
}

func (b *chunkBuilder) blockStart(node ast.Node) (int, error) {
	pos := node.Pos()
	if pos < 0 || pos >= len(b.source) {
		return 0, ErrSourcePosition
	}
	return b.lineStarts[b.lineAt(pos)-1], nil
}

func codeBoundary(node ast.Node) (found bool, end int) {
	// 回调不会返回错误。取全部代码节点的正文末端，未闭合围栏中的尾部
	// 空白行仍是代码，不能作为块间空白丢掉或用来规避大小限制。
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && (n.Kind() == ast.KindCodeBlock || n.Kind() == ast.KindFencedCodeBlock) {
			found = true
			if lines := n.Lines(); lines.Len() > 0 {
				end = max(end, lines.At(lines.Len()-1).Stop)
			}
		}
		return ast.WalkContinue, nil
	})
	return found, end
}

func (b *chunkBuilder) trimBlankLines(start, end, codeEnd int) int {
	// 块间空白行不是代码正文，不让它们把恰好达到上限的代码块挤超限。
	// 仅剔除末尾完整空白行，保留最后内容行的换行、缩进与行尾空格。
	for end > start {
		lastStart := start + strings.LastIndexByte(b.source[start:end-1], '\n') + 1
		if lastStart < codeEnd || strings.TrimSpace(b.source[lastStart:end]) != "" {
			break
		}
		end = lastStart
	}
	return end
}

func (b *chunkBuilder) addBlock(start, end int, path []string, indivisible bool) error {
	if indivisible && end-start > MaxChunkBytes {
		return ErrCodeBlockTooLarge
	}

	for start < end {
		stop := end
		if end-start > MaxChunkBytes {
			stop = start + MaxChunkBytes
			// 优先在完整行后切分；单行超长时退回 UTF-8 边界，并保持 CRLF 成对。
			if newline := strings.LastIndexByte(b.source[start:stop], '\n'); newline >= 0 {
				stop = start + newline + 1
			} else {
				for !utf8.RuneStart(b.source[stop]) {
					stop--
				}
				if b.source[stop-1] == '\r' && b.source[stop] == '\n' {
					stop--
				}
			}
		}
		if err := b.appendChunk(start, stop, path); err != nil {
			return err
		}
		start = stop
	}
	return nil
}

func (b *chunkBuilder) appendChunk(start, end int, path []string) error {
	if strings.TrimSpace(b.source[start:end]) == "" {
		return nil
	}
	if b.mergeAllowed && len(b.chunks) > 0 {
		last := &b.chunks[len(b.chunks)-1]
		// 合并时包含中间原始空白，因此 Content 仍是一个连续的源码区间。
		if end-last.StartByte <= MaxChunkBytes && slices.Equal(last.HeadingPath, path) {
			last.EndByte = end
			last.EndLine = b.lineAt(end - 1)
			last.Content = b.source[last.StartByte:end]
			return nil
		}
	}
	if len(b.chunks) == MaxChunks {
		return ErrTooManyChunks
	}
	b.chunks = append(b.chunks, Chunk{
		Sequence: len(b.chunks) + 1, HeadingPath: slices.Clone(path),
		StartByte: start, EndByte: end, StartLine: b.lineAt(start), EndLine: b.lineAt(end - 1),
		Content: b.source[start:end],
	})
	b.mergeAllowed = true
	return nil
}
