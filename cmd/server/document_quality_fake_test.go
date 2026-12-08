package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"agent-v2/internal/tool"
)

func qualityChunkKey(documentID string, sequence int) string {
	return fmt.Sprintf("%s:%d", documentID, sequence)
}

// 此 Fake 只服务于采集回归。题集有确定映射，不按请求顺序循环回答，
// 原题与 Agent 改写分别计数；任何额外调用、未知问题或串用上下文都会失败。
type qualityFake struct {
	mu        sync.Mutex
	data      qualityDataset
	vectors   map[string][]float32
	counts    documentAgentCounts
	original  int
	rewritten int
	analyses  map[string]int
	answers   map[string]int
	inject    bool
	invalid   bool
	sensitive []string
	cancel    context.CancelFunc
}

func newQualityFake(data qualityDataset, inject bool) *qualityFake {
	f := &qualityFake{
		data: data, inject: inject, vectors: make(map[string][]float32),
		analyses: make(map[string]int), answers: make(map[string]int),
	}
	refs := make(map[string]int)
	index := 0
	for _, doc := range data.Manifest.Documents {
		for _, c := range doc.Chunks {
			vector := make([]float32, 1024)
			vector[index] = 1
			f.vectors[data.Sources[doc.ID][c.StartByte:c.EndByte]] = vector
			refs[qualityChunkKey(doc.ID, c.Sequence)] = index
			index++
		}
	}
	for _, c := range data.Cases {
		vector := make([]float32, 1024)
		for _, ref := range c.RelevantChunks {
			vector[refs[ref]] = 1
		}
		if len(c.RelevantChunks) == 0 {
			vector[0] = 1
		}
		f.vectors[c.Question], f.vectors["quality-query-"+c.ID] = vector, vector
	}
	return f
}

func (f *qualityFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	write := func(value any) {
		if json.NewEncoder(w).Encode(value) != nil {
			f.invalid = true
		}
	}
	bad := func() {
		f.invalid = true
		w.WriteHeader(http.StatusBadRequest)
	}
	switch r.URL.Path {
	case "/api/tags":
		f.counts.tags++
		if r.Method != http.MethodGet {
			bad()
			return
		}
		write(map[string]any{"models": []any{map[string]string{
			"name": "bge-m3:latest", "digest": qualityEmbeddingDigest,
		}}})
	case "/api/embed":
		f.counts.embeds++
		var request struct {
			Model    string   `json:"model"`
			Input    []string `json:"input"`
			Truncate *bool    `json:"truncate"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request) != nil ||
			request.Model != "bge-m3:latest" || len(request.Input) == 0 || request.Truncate == nil || *request.Truncate {
			bad()
			return
		}
		vectors := make([][]float32, len(request.Input))
		for i, input := range request.Input {
			f.sensitive = append(f.sensitive, input)
			vector, ok := f.vectors[input]
			if !ok {
				bad()
				return
			}
			vectors[i] = vector
			for _, c := range f.data.Cases {
				if input == c.Question {
					f.original++
					if f.cancel != nil && c.ID == "q02" {
						f.cancel()
						// 此故障刻意取消客户端，不能把随后的断连写错误当作 Fake 契约失败。
						return
					}
					// 第一个原题每轮独立检索失败，但 Agent 改写仍能成功检索。
					if f.inject && c.ID == "q01" {
						w.WriteHeader(http.StatusTooManyRequests)
						write(map[string]string{"error": "private-quality-embedding-error"})
						return
					}
				}
				if input == "quality-query-"+c.ID {
					f.rewritten++
				}
			}
		}
		write(map[string]any{"model": request.Model, "embeddings": vectors, "prompt_eval_count": 987654})
	case "/v1/chat/completions":
		f.counts.dialogue++
		var request struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+restartKey ||
			json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request) != nil ||
			request.Model != restartModel || len(request.Messages) != 2 ||
			request.Messages[0].Role != "system" || request.Messages[1].Role != "user" {
			bad()
			return
		}
		system, user := request.Messages[0].Content, request.Messages[1].Content
		f.sensitive = append(f.sensitive, system, user)
		var selected *qualityCase
		analysis := false
		for i := range f.data.Cases {
			c := &f.data.Cases[i]
			if strings.Contains(system, c.Question) {
				bad()
				return
			}
			if user == c.Question || strings.HasPrefix(user, "用户问题：\n"+c.Question+"\n\n") {
				selected, analysis = c, user == c.Question
			}
		}
		if selected == nil {
			bad()
			return
		}
		c := *selected
		for _, other := range f.data.Cases {
			if other.ID != c.ID && strings.Contains(user, other.Question) {
				bad()
				return
			}
		}
		var content any
		if analysis {
			f.analyses[c.ID]++
			if f.inject && c.ID == "q02" {
				w.WriteHeader(http.StatusTooManyRequests)
				write(map[string]any{"error": map[string]string{"message": "private-quality-provider-error"}})
				return
			}
			content = map[string]string{"summary": "private-quality-summary", "search_query": "quality-query-" + c.ID}
		} else {
			f.answers[c.ID]++
			if f.answers[c.ID] != f.analyses[c.ID] {
				bad()
				return
			}
			_, tail, found := strings.Cut(user, "   结果：")
			var evidence tool.SearchOutput
			if !found || json.NewDecoder(strings.NewReader(tail)).Decode(&evidence) != nil ||
				len(evidence.Documents) != 3 || evidence.Truncated {
				bad()
				return
			}
			for _, hit := range evidence.Documents {
				if !qualityValidHit(f.data, hit) {
					bad()
					return
				}
			}
			// 按冻结标注检查所需证据确实交给回答模型；不从实际命中反推预期。
			var citations []qualityRef
			for _, ref := range c.RelevantChunks {
				found := false
				for _, hit := range evidence.Documents {
					if qualityChunkKey(hit.DocumentID, hit.Sequence) == ref {
						citations = append(citations, qualityRef{hit.DocumentID, hit.VersionID, hit.Sequence})
						found = true
					}
				}
				if !found {
					bad()
					return
				}
			}
			content = map[string]any{"status": "insufficient_evidence", "answer": "", "citations": []any{}}
			if c.Expect == "answered" {
				var facts []string
				for _, fact := range c.RequiredFacts {
					facts = append(facts, fact.Text)
				}
				content = map[string]any{"status": "answered", "answer": strings.Join(facts, "\n"), "citations": citations}
			}
		}
		raw, err := json.Marshal(content)
		if err != nil {
			bad()
			return
		}
		f.sensitive = append(f.sensitive, string(raw))
		write(map[string]any{
			"model":   restartModel,
			"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": string(raw)}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	default:
		bad()
	}
}

func (f *qualityFake) assertComplete(t *testing.T, imports int) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	dialogue, embeds := 180, imports+180
	if f.inject {
		dialogue, embeds = 177, imports+177
	}
	if f.invalid || f.counts != (documentAgentCounts{dialogue, embeds, embeds}) ||
		f.original != 90 || f.rewritten != embeds-imports-90 {
		t.Fatal("quality Fake calls or request validation differ (payload withheld)")
	}
	for _, c := range f.data.Cases {
		answers := 3
		if f.inject && c.ID == "q02" {
			answers = 0
		}
		if f.analyses[c.ID] != 3 || f.answers[c.ID] != answers {
			t.Fatal("quality Fake per-case calls differ")
		}
	}
	return append([]string(nil), f.sensitive...)
}
