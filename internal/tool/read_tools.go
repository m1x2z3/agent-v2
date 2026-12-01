package tool

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// maxTimezoneRunes 是 timezone 参数的最大字符数。
	maxTimezoneRunes = 100
	// maxQueryRunes 是 query 参数的最大字符数。
	maxQueryRunes = 200
	// maxResults 是检索结果的最大条数。
	maxResults = 3
	// maxSnippetRunes 是单条摘要片段的最大字符数。
	maxSnippetRunes = 500
	// snippetLeadRunes 是摘要里保留在命中点之前的上下文长度。
	snippetLeadRunes = 100
)

// document 是内置语料的一篇文档。初始化后不再修改。
type document struct {
	ID      string
	Title   string
	Content string
}

// currentTimeArguments：用指针区分"字段缺失"与"显式空值"。
type currentTimeArguments struct {
	Timezone *string `json:"timezone"`
}

// currentTimeOutput 是 get_current_time 的输出。
type currentTimeOutput struct {
	Timezone    string `json:"timezone"`
	CurrentTime string `json:"current_time"`
}

// searchArguments 是 search_project_docs 的输入。
type searchArguments struct {
	Query string `json:"query"`
}

// documentHit 是一条检索结果。
type documentHit struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
}

// searchOutput 是 search_project_docs 的输出。
type searchOutput struct {
	Documents []documentHit `json:"documents"`
	Truncated bool          `json:"truncated"`
}

// getCurrentTime 返回指定时区的当前时间；时区缺省为 UTC，显式空值视为非法。
func (e *Executor) getCurrentTime(raw json.RawMessage) (any, error) {
	var args currentTimeArguments
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}

	zone := "UTC"
	if args.Timezone != nil {
		trimmed := strings.TrimSpace(*args.Timezone)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: timezone must not be empty when provided", ErrInvalidArguments)
		}
		if len([]rune(trimmed)) > maxTimezoneRunes {
			return nil, fmt.Errorf("%w: timezone exceeds %d characters", ErrInvalidArguments, maxTimezoneRunes)
		}
		// "Local" 是 Go 的特殊名字，会解析成宿主机本地时区：结果依赖运行机器，
		// 也不是合法的 IANA 名称，因此显式拒绝。
		if strings.EqualFold(trimmed, "Local") {
			return nil, fmt.Errorf("%w: %q is not an IANA timezone", ErrInvalidArguments, trimmed)
		}
		zone = trimmed
	}

	location, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("%w: unknown IANA timezone %q", ErrInvalidArguments, truncateField(zone))
	}

	return currentTimeOutput{
		Timezone:    location.String(),
		CurrentTime: e.now().In(location).Format(time.RFC3339),
	}, nil
}

// searchProjectDocs 在内存语料上做关键词检索，返回最多 3 条摘要。
func (e *Executor) searchProjectDocs(raw json.RawMessage) (any, error) {
	var args searchArguments
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}

	query := strings.TrimSpace(args.Query)
	if query == "" {
		return nil, fmt.Errorf("%w: query must not be empty", ErrInvalidArguments)
	}
	if len([]rune(query)) > maxQueryRunes {
		return nil, fmt.Errorf("%w: query exceeds %d characters", ErrInvalidArguments, maxQueryRunes)
	}

	return fitSearchOutput(e.rankDocuments(query))
}

// rankDocuments 按 2×标题命中 + 正文命中 打分，分数降序、ID 升序，最多 3 条。
func (e *Executor) rankDocuments(query string) []documentHit {
	needle := strings.ToLower(query)

	type scored struct {
		doc     document
		score   int
		hitByte int // 首个正文命中的字节位置，-1 表示正文未命中
	}

	var matches []scored
	for _, doc := range e.docs {
		titleHits, _ := countOccurrences(strings.ToLower(doc.Title), needle)
		bodyHits, hitByte := countOccurrences(strings.ToLower(doc.Content), needle)
		if titleHits == 0 && bodyHits == 0 {
			continue
		}
		matches = append(matches, scored{doc: doc, score: 2*titleHits + bodyHits, hitByte: hitByte})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].doc.ID < matches[j].doc.ID
	})

	if len(matches) > maxResults {
		matches = matches[:maxResults]
	}

	hits := make([]documentHit, 0, len(matches))
	for _, match := range matches {
		hits = append(hits, documentHit{
			ID:      match.doc.ID,
			Title:   match.doc.Title,
			Snippet: makeSnippet(match.doc.Content, match.hitByte),
		})
	}
	return hits
}

// countOccurrences 统计非重叠子串出现次数，并返回首个命中的字节位置。
func countOccurrences(haystack, needle string) (count int, first int) {
	first = -1
	if needle == "" {
		return 0, first
	}

	for offset := 0; offset <= len(haystack)-len(needle); {
		index := strings.Index(haystack[offset:], needle)
		if index < 0 {
			break
		}
		position := offset + index
		if first < 0 {
			first = position
		}
		count++
		offset = position + len(needle)
	}

	return count, first
}

// makeSnippet 取首个命中位置附近的 500 字符上下文；命中在标题时从头取。
func makeSnippet(content string, hitByte int) string {
	runes := []rune(content)

	hitRune := 0
	if hitByte > 0 {
		hitRune = len([]rune(content[:hitByte]))
	}
	if hitRune > len(runes) {
		hitRune = len(runes)
	}

	start := hitRune - snippetLeadRunes
	if start < 0 {
		start = 0
	}
	end := start + maxSnippetRunes
	if end > len(runes) {
		end = len(runes)
	}

	return strings.TrimSpace(string(runes[start:end]))
}

// fitSearchOutput 保证输出不超过 4 KiB：先减少结果条数，再缩短 snippet。
func fitSearchOutput(hits []documentHit) (searchOutput, error) {
	truncated := false

	for {
		output := searchOutput{Documents: hits, Truncated: truncated}
		encoded, err := json.Marshal(output)
		if err != nil {
			return searchOutput{}, fmt.Errorf("%w: result could not be encoded", ErrToolFailed)
		}
		if len(encoded) <= maxOutputBytes {
			return output, nil
		}

		if len(hits) > 1 {
			hits = hits[:len(hits)-1]
			truncated = true
			continue
		}

		if len(hits) == 1 {
			shrunk := shrinkSnippet(hits[0])
			if shrunk.Snippet != hits[0].Snippet {
				hits[0] = shrunk
				truncated = true
				continue
			}
		}

		return searchOutput{}, fmt.Errorf("%w: result exceeds %d bytes", ErrToolFailed, maxOutputBytes)
	}
}

// shrinkSnippet 把片段按 rune 减半，保持合法 UTF-8。
func shrinkSnippet(hit documentHit) documentHit {
	runes := []rune(hit.Snippet)
	if len(runes) == 0 {
		return hit
	}
	hit.Snippet = strings.TrimSpace(string(runes[:len(runes)/2]))
	return hit
}

// builtinDocuments 是内置的少量静态语料：不读磁盘，不含密钥或私有路径。
func builtinDocuments() []document {
	return []document{
		{
			ID:    "agent-v2-overview",
			Title: "agent-v2 概览",
			Content: "agent-v2 是一个用 Go 与 Eino 构建的研发协作 Agent。" +
				"第一阶段提供健康检查，第二阶段加入模型客户端，第三阶段加入结构化调用链。",
		},
		{
			ID:    "tool-loop-boundary",
			Title: "ToolLoop 只读边界",
			Content: "工具循环只允许调用目录中的只读工具，例如查询当前时间与检索项目文档。" +
				"模型给出的工具名与参数都不可信，必须经过白名单与严格参数校验。",
		},
		{
			ID:    "local-startup",
			Title: "本地启动",
			Content: "从项目根目录执行 go run ./cmd/server 即可启动健康检查服务，默认监听 8080。" +
				"没有配置模型密钥时服务仍然可以启动。",
		},
	}
}
