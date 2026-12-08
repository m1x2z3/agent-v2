package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"agent-v2/internal/document"
	"agent-v2/internal/jsonstrict"
	"agent-v2/internal/store"
)

const (
	qualityFixtureDirectory = "testdata/document-quality-v1"
	qualityDatasetVersion   = "document-quality-v1"
	qualityAnnotation       = "2026-12-08-v1"
	qualityBaselineCommit   = "08f69977477780701002e6f9ce4778eea62400f6"
	qualityEmbeddingDigest  = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"

	// 固定摘要保护题目、事实标注和来源清单，不能从实际召回或模型回答自动刷新。
	// 经 Owner 确认的新题集须先更新版本和标注，再显式更新这些冻结值。
	qualityManifestSHA = "6d2eee00308bd0ca347ff334f37218566b9d11666a32af9afb2607e77054d1d7"
	qualityCasesSHA    = "532056c3c031e9d8d6e6fb3d823f0f1e84ab41bea1d1f01054574140bcf685e9"
)

var (
	errQualityFile      = errors.New("document quality: fixture file could not be read")
	errQualityFrozen    = errors.New("document quality: frozen fixture digest changed")
	errQualityJSON      = errors.New("document quality: fixture JSON is invalid")
	errQualityManifest  = errors.New("document quality: manifest is invalid")
	errQualityDocuments = errors.New("document quality: document identity or chunk annotation changed")
	errQualityCases     = errors.New("document quality: case annotation is invalid")
)

// 这些类型仅服务于本阶段的文件夹具，不成为生产 API 或通用评测框架。
// Sources 保留脱敏原文供后续真实 Importer 使用；读取不加载配置、不访问外部服务。
type qualityDataset struct {
	Manifest qualityManifest
	Cases    []qualityCase
	Sources  map[string]string
}

type qualityManifest struct {
	DatasetVersion    string            `json:"dataset_version"`
	AnnotationVersion string            `json:"annotation_version"`
	BaselineCommit    string            `json:"baseline_commit"`
	ChunkingStrategy  string            `json:"chunking_strategy"`
	Embedding         qualityEmbedding  `json:"embedding"`
	Documents         []qualityDocument `json:"documents"`
}

type qualityEmbedding struct {
	Model      string `json:"model"`
	Digest     string `json:"digest"`
	Dimensions int    `json:"dimensions"`
}

type qualityDocument struct {
	ID        string         `json:"id"`
	File      string         `json:"file"`
	Format    string         `json:"format"`
	Sources   []string       `json:"sources"`
	SHA256    string         `json:"sha256"`
	VersionID string         `json:"version_id"`
	Chunks    []qualityChunk `json:"chunks"`
}

type qualityChunk struct {
	Sequence    int      `json:"sequence"`
	HeadingPath []string `json:"heading_path"`
	StartByte   int      `json:"start_byte"`
	EndByte     int      `json:"end_byte"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
	SHA256      string   `json:"sha256"`
}

type qualityCaseFile struct {
	DatasetVersion    string        `json:"dataset_version"`
	AnnotationVersion string        `json:"annotation_version"`
	Cases             []qualityCase `json:"cases"`
}

type qualityCase struct {
	ID               string        `json:"id"`
	Category         string        `json:"category"`
	Expect           string        `json:"expect"`
	Question         string        `json:"question"`
	RelevantChunks   []string      `json:"relevant_chunks"`
	RequiredFacts    []qualityFact `json:"required_facts"`
	RefusalRationale string        `json:"refusal_rationale"`
}

type qualityFact struct {
	ID       string   `json:"id"`
	Text     string   `json:"text"`
	Evidence []string `json:"evidence"`
}

func loadDocumentQualityDataset(root fs.FS) (qualityDataset, error) {
	var result qualityDataset
	raw, err := readQualityFile(root, "manifest.json")
	if err != nil {
		return qualityDataset{}, err
	}
	if qualitySHA(raw) != qualityManifestSHA {
		return qualityDataset{}, errQualityFrozen
	}
	if err := decodeQualityJSON(raw, &result.Manifest); err != nil {
		return qualityDataset{}, err
	}
	// 先校验文件白名单，再读取正文；manifest 不能让夹具读取 .env 或任意仓库路径。
	if err := validateQualityManifest(result.Manifest); err != nil {
		return qualityDataset{}, err
	}
	result.Sources = make(map[string]string, len(result.Manifest.Documents))
	for _, doc := range result.Manifest.Documents {
		source, err := readQualityFile(root, doc.File)
		if err != nil {
			return qualityDataset{}, err
		}
		result.Sources[doc.ID] = string(source)
	}
	raw, err = readQualityFile(root, "cases.json")
	if err != nil {
		return qualityDataset{}, err
	}
	if qualitySHA(raw) != qualityCasesSHA {
		return qualityDataset{}, errQualityFrozen
	}
	var cases qualityCaseFile
	if err := decodeQualityJSON(raw, &cases); err != nil {
		return qualityDataset{}, err
	}
	if cases.DatasetVersion != result.Manifest.DatasetVersion ||
		cases.AnnotationVersion != result.Manifest.AnnotationVersion {
		return qualityDataset{}, errQualityCases
	}
	result.Cases = cases.Cases
	if err := validateDocumentQualityDataset(result); err != nil {
		return qualityDataset{}, err
	}
	return result, nil
}

func readQualityFile(root fs.FS, name string) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, errQualityFile
	}
	// 即使文件意外变大，也不无界分配；原始错误可能带路径，诊断只保留固定分类。
	raw, readErr := io.ReadAll(io.LimitReader(file, document.MaxSourceBytes+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(raw) > document.MaxSourceBytes {
		return nil, errQualityFile
	}
	return raw, nil
}

func decodeQualityJSON(raw []byte, target any) error {
	// json.Unmarshal 会把 null 解码成结构体零值，必须先要求真实对象。
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' ||
		!utf8.Valid(raw) || jsonstrict.Check(raw) != nil || jsonstrict.CheckExactFields(raw, target) != nil {
		return errQualityJSON
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil {
		return errQualityJSON
	}
	return nil
}

func validateQualityManifest(m qualityManifest) error {
	if m.DatasetVersion != qualityDatasetVersion || m.AnnotationVersion != qualityAnnotation ||
		m.BaselineCommit != qualityBaselineCommit || m.ChunkingStrategy != document.ChunkingStrategy ||
		m.Embedding != (qualityEmbedding{"bge-m3:latest", qualityEmbeddingDigest, 1024}) {
		return errQualityManifest
	}
	ids := []string{"startup", "import", "publication", "search", "answer", "runs"}
	if len(m.Documents) != len(ids) {
		return errQualityManifest
	}
	for i, doc := range m.Documents {
		if doc.ID != ids[i] || doc.File != ids[i]+".md" || doc.Format != document.FormatMarkdown ||
			len(doc.Sources) == 0 {
			return errQualityManifest
		}
		for _, source := range doc.Sources {
			if !fs.ValidPath(source) || strings.Contains(source, "\\") ||
				(source != "README.md" && !strings.HasPrefix(source, "internal/") && !strings.HasPrefix(source, "cmd/")) {
				return errQualityManifest
			}
		}
	}
	return nil
}

func validateDocumentQualityDataset(data qualityDataset) error {
	if err := validateQualityManifest(data.Manifest); err != nil {
		return err
	}
	if len(data.Sources) != len(data.Manifest.Documents) {
		return errQualityDocuments
	}
	known := make(map[string]bool)
	for _, doc := range data.Manifest.Documents {
		source, present := data.Sources[doc.ID]
		if !present || qualitySHA([]byte(source)) != doc.SHA256 {
			return errQualityDocuments
		}
		// 使用生产版本算法，但不接触 Store 连接或 Embedding。预期 ID 是冻结值，
		// 因此算法或模型身份变化会失败，不能把“重算结果”直接当标准答案。
		key := store.DocumentVersionKey{
			FileHash: doc.SHA256, Format: doc.Format, ChunkingStrategy: data.Manifest.ChunkingStrategy,
			EmbeddingModel: data.Manifest.Embedding.Model, EmbeddingDigest: data.Manifest.Embedding.Digest,
			EmbeddingDimensions: data.Manifest.Embedding.Dimensions,
		}
		version, err := key.ID()
		if err != nil || version != doc.VersionID {
			return errQualityDocuments
		}
		chunks, err := document.Split(source, doc.Format)
		if err != nil || len(chunks) != len(doc.Chunks) {
			return errQualityDocuments
		}
		for i, chunk := range chunks {
			actual := qualityChunk{
				Sequence: chunk.Sequence, HeadingPath: chunk.HeadingPath,
				StartByte: chunk.StartByte, EndByte: chunk.EndByte, StartLine: chunk.StartLine, EndLine: chunk.EndLine,
				SHA256: qualitySHA([]byte(chunk.Content)),
			}
			if !reflect.DeepEqual(actual, doc.Chunks[i]) {
				return errQualityDocuments
			}
			known[fmt.Sprintf("%s:%d", doc.ID, chunk.Sequence)] = true
		}
	}
	if len(known) < 15 {
		return errQualityDocuments
	}
	return validateQualityCases(data.Cases, known)
}

func validateQualityCases(cases []qualityCase, known map[string]bool) error {
	if len(cases) != 30 {
		return errQualityCases
	}
	counts := make(map[string]int)
	questions := make(map[string]bool)
	for i, c := range cases {
		query, err := document.NormalizeSearchQuery(c.Question)
		if c.ID != fmt.Sprintf("q%02d", i+1) || err != nil || query != c.Question || questions[query] ||
			c.RelevantChunks == nil || c.RequiredFacts == nil {
			return errQualityCases
		}
		questions[query] = true
		counts[c.Category]++
		switch c.Category {
		case "direct", "paraphrase", "boundary", "multi_chunk":
			wantChunks := 1
			if c.Category == "multi_chunk" {
				wantChunks = 2
			}
			if c.Expect != "answered" || c.RefusalRationale != "" ||
				len(c.RelevantChunks) != wantChunks || len(c.RequiredFacts) == 0 {
				return errQualityCases
			}
			if err := validateQualityFacts(c, known); err != nil {
				return err
			}
		case "absent", "insufficient", "unsupported_premise":
			if c.Expect != "refused" || !qualityText(c.RefusalRationale) ||
				len(c.RelevantChunks) != 0 || len(c.RequiredFacts) != 0 {
				return errQualityCases
			}
		default:
			return errQualityCases
		}
	}
	if !reflect.DeepEqual(counts, map[string]int{
		"direct": 6, "paraphrase": 6, "boundary": 4, "multi_chunk": 4,
		"absent": 4, "insufficient": 4, "unsupported_premise": 2,
	}) {
		return errQualityCases
	}
	return nil
}

func validateQualityFacts(c qualityCase, known map[string]bool) error {
	relevant := make(map[string]bool)
	for _, ref := range c.RelevantChunks {
		if !known[ref] || relevant[ref] {
			return errQualityCases
		}
		relevant[ref] = true
	}
	used, texts := make(map[string]bool), make(map[string]bool)
	for i, fact := range c.RequiredFacts {
		if fact.ID != fmt.Sprintf("%s-f%d", c.ID, i+1) || !qualityText(fact.Text) ||
			texts[fact.Text] || len(fact.Evidence) == 0 {
			return errQualityCases
		}
		texts[fact.Text] = true
		seen := make(map[string]bool)
		for _, ref := range fact.Evidence {
			if !relevant[ref] || seen[ref] {
				return errQualityCases
			}
			seen[ref], used[ref] = true, true
		}
	}
	// 相关集合必须正好覆盖必答事实，不能给分母塞无关片段，也不能遗漏所需证据。
	if len(used) != len(relevant) {
		return errQualityCases
	}
	return nil
}

func qualityText(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func qualitySHA(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func qualityDatasetFixture(t *testing.T) qualityDataset {
	t.Helper()
	data, err := loadDocumentQualityDataset(os.DirFS(qualityFixtureDirectory))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDocumentQualityDatasetFrozen(t *testing.T) {
	// 无效外部配置不影响此组纯本地校验，测试不会读取 .env 或尝试连接。
	t.Setenv("DATABASE_TEST_URL", "private-unused-database")
	t.Setenv("LLM_API_KEY", "private-unused-key")
	data := qualityDatasetFixture(t)
	chunks, facts, answered, refused := 0, 0, 0, 0
	for _, doc := range data.Manifest.Documents {
		chunks += len(doc.Chunks)
	}
	for _, c := range data.Cases {
		facts += len(c.RequiredFacts)
		if c.Expect == "answered" {
			answered++
		} else {
			refused++
		}
	}
	if chunks != 24 || answered != 20 || refused != 10 {
		t.Fatal("frozen dataset composition changed")
	}
	t.Logf("documents=%d chunks=%d answered=%d refused=%d required_facts=%d; files and pure functions only",
		len(data.Manifest.Documents), chunks, answered, refused, facts)
}

func TestDocumentQualityDatasetRejectsInvalidAnnotations(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*qualityDataset)
		want   error
	}{
		{"dataset version", func(d *qualityDataset) { d.Manifest.DatasetVersion = "changed" }, errQualityManifest},
		{"annotation version", func(d *qualityDataset) { d.Manifest.AnnotationVersion = "" }, errQualityManifest},
		{"baseline", func(d *qualityDataset) { d.Manifest.BaselineCommit = "" }, errQualityManifest},
		{"strategy", func(d *qualityDataset) { d.Manifest.ChunkingStrategy = "changed" }, errQualityManifest},
		{"model identity", func(d *qualityDataset) { d.Manifest.Embedding.Digest = strings.Repeat("0", 64) }, errQualityManifest},
		{"duplicate document", func(d *qualityDataset) { d.Manifest.Documents[1] = d.Manifest.Documents[0] }, errQualityManifest},
		{"file escape", func(d *qualityDataset) { d.Manifest.Documents[0].File = "../../../.env" }, errQualityManifest},
		{"missing provenance", func(d *qualityDataset) { d.Manifest.Documents[0].Sources = nil }, errQualityManifest},
		{"invalid provenance", func(d *qualityDataset) { d.Manifest.Documents[0].Sources[0] = "/private/source" }, errQualityManifest},
		{"missing source", func(d *qualityDataset) { delete(d.Sources, "startup") }, errQualityDocuments},
		{"source drift", func(d *qualityDataset) { d.Sources["startup"] += "private-unexpected" }, errQualityDocuments},
		{"file hash", func(d *qualityDataset) { d.Manifest.Documents[0].SHA256 = strings.Repeat("0", 64) }, errQualityDocuments},
		{"version ID", func(d *qualityDataset) { d.Manifest.Documents[0].VersionID = strings.Repeat("0", 64) }, errQualityDocuments},
		{"missing chunk", func(d *qualityDataset) { d.Manifest.Documents[0].Chunks = d.Manifest.Documents[0].Chunks[:3] }, errQualityDocuments},
		{"chunk sequence", func(d *qualityDataset) { d.Manifest.Documents[0].Chunks[0].Sequence = 0 }, errQualityDocuments},
		{"chunk hash", func(d *qualityDataset) { d.Manifest.Documents[0].Chunks[0].SHA256 = "" }, errQualityDocuments},
		{"heading", func(d *qualityDataset) { d.Manifest.Documents[0].Chunks[0].HeadingPath[0] = "private-heading" }, errQualityDocuments},
		{"byte offset", func(d *qualityDataset) { d.Manifest.Documents[0].Chunks[0].StartByte++ }, errQualityDocuments},
		{"line offset", func(d *qualityDataset) { d.Manifest.Documents[0].Chunks[0].EndLine++ }, errQualityDocuments},
		{"missing case", func(d *qualityDataset) { d.Cases = d.Cases[:29] }, errQualityCases},
		{"duplicate case", func(d *qualityDataset) { d.Cases[1].ID = d.Cases[0].ID }, errQualityCases},
		{"duplicate question", func(d *qualityDataset) { d.Cases[1].Question = d.Cases[0].Question }, errQualityCases},
		{"blank question", func(d *qualityDataset) { d.Cases[0].Question = " " }, errQualityCases},
		{"long question", func(d *qualityDataset) { d.Cases[0].Question = strings.Repeat("问", 201) }, errQualityCases},
		{"invalid UTF-8", func(d *qualityDataset) { d.Cases[0].Question = string([]byte{0xff}) }, errQualityCases},
		{"NUL question", func(d *qualityDataset) { d.Cases[0].Question += "\x00" }, errQualityCases},
		{"missing fact", func(d *qualityDataset) { d.Cases[0].RequiredFacts = nil }, errQualityCases},
		{"duplicate fact", func(d *qualityDataset) { d.Cases[1].RequiredFacts[1] = d.Cases[1].RequiredFacts[0] }, errQualityCases},
		{"blank fact", func(d *qualityDataset) { d.Cases[0].RequiredFacts[0].Text = " " }, errQualityCases},
		{"missing evidence", func(d *qualityDataset) { d.Cases[0].RequiredFacts[0].Evidence = nil }, errQualityCases},
		{"unknown chunk", func(d *qualityDataset) { d.Cases[0].RelevantChunks[0] = "startup:999" }, errQualityCases},
		{"evidence outside labels", func(d *qualityDataset) { d.Cases[0].RequiredFacts[0].Evidence[0] = "runs:1" }, errQualityCases},
		{"duplicate evidence", func(d *qualityDataset) { d.Cases[0].RequiredFacts[0].Evidence = []string{"startup:1", "startup:1"} }, errQualityCases},
		{"duplicate relevant", func(d *qualityDataset) { d.Cases[16].RelevantChunks[1] = d.Cases[16].RelevantChunks[0] }, errQualityCases},
		{"unneeded relevant", func(d *qualityDataset) { d.Cases[16].RequiredFacts[1].Evidence = []string{"publication:2"} }, errQualityCases},
		{"third required chunk", func(d *qualityDataset) { d.Cases[16].RelevantChunks = append(d.Cases[16].RelevantChunks, "runs:1") }, errQualityCases},
		{"wrong composition", func(d *qualityDataset) { d.Cases[0].Category = "paraphrase" }, errQualityCases},
		{"unknown category", func(d *qualityDataset) { d.Cases[0].Category = "private-category" }, errQualityCases},
		{"wrong expectation", func(d *qualityDataset) { d.Cases[0].Expect = "refused" }, errQualityCases},
		{"refusal with fact", func(d *qualityDataset) { d.Cases[20].RequiredFacts = d.Cases[0].RequiredFacts }, errQualityCases},
		{"refusal with evidence", func(d *qualityDataset) { d.Cases[20].RelevantChunks = []string{"startup:1"} }, errQualityCases},
		{"refusal null array", func(d *qualityDataset) { d.Cases[20].RelevantChunks = nil }, errQualityCases},
		{"missing refusal rationale", func(d *qualityDataset) { d.Cases[20].RefusalRationale = "" }, errQualityCases},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data := qualityDatasetFixture(t)
			tc.mutate(&data)
			err := validateDocumentQualityDataset(data)
			if !errors.Is(err, tc.want) || strings.Contains(fmt.Sprintf("%+v", err), "private-") {
				t.Fatal("invalid annotation did not fail with the expected safe category")
			}
		})
	}
}

func TestDocumentQualityDatasetRejectsFileDrift(t *testing.T) {
	for _, name := range []string{"manifest.json", "cases.json", "startup.md"} {
		t.Run(name, func(t *testing.T) {
			// 只改变内存中的夹具，不写仓库文件，确保本测试自身不会更新冻结答案。
			fixture := qualityMemoryFiles(t)
			fixture[name].Data = append(fixture[name].Data, '\n')
			want := errQualityFrozen
			if name == "startup.md" {
				want = errQualityDocuments
			}
			result, err := loadDocumentQualityDataset(fixture)
			if !errors.Is(err, want) || !reflect.DeepEqual(result, qualityDataset{}) {
				t.Fatal("fixture drift was accepted or returned a partial dataset")
			}
		})
	}
	fixture := qualityMemoryFiles(t)
	delete(fixture, "search.md")
	if _, err := loadDocumentQualityDataset(fixture); !errors.Is(err, errQualityFile) {
		t.Fatal("missing fixture did not fail")
	}
	fixture["manifest.json"] = &fstest.MapFile{Data: bytes.Repeat([]byte("x"), document.MaxSourceBytes+1)}
	if _, err := loadDocumentQualityDataset(fixture); !errors.Is(err, errQualityFile) {
		t.Fatal("oversize fixture did not fail before decoding")
	}
}

func qualityMemoryFiles(t *testing.T) fstest.MapFS {
	t.Helper()
	result := make(fstest.MapFS)
	root := os.DirFS(qualityFixtureDirectory)
	for _, name := range []string{"manifest.json", "cases.json", "startup.md", "import.md", "publication.md", "search.md", "answer.md", "runs.md"} {
		raw, err := readQualityFile(root, name)
		if err != nil {
			t.Fatal(err)
		}
		result[name] = &fstest.MapFile{Data: raw}
	}
	return result
}

func TestDocumentQualityDatasetStrictJSON(t *testing.T) {
	for name, raw := range map[string]string{
		"null":         `null`,
		"array":        `[]`,
		"empty":        " ",
		"unknown":      `{"private-key":1}`,
		"duplicate":    `{"dataset_version":"a","dataset_version":"b"}`,
		"case variant": `{"Dataset_Version":"a"}`,
		"trailing":     `{} {}`,
		"UTF-8":        string([]byte{'{', '"', 0xff, '"', ':', '1', '}'}),
		"nested":       `{"cases":[{"private-field":"private-content"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var target qualityCaseFile
			if err := decodeQualityJSON([]byte(raw), &target); !errors.Is(err, errQualityJSON) {
				t.Fatal("invalid JSON did not return the fixed safe error")
			}
		})
	}
}
