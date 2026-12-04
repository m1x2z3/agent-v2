package main

// 本用例显式启用后才访问真实 Ollama；普通测试的 Fake 与本机真实验收分开记录。
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

const realOllamaURL = "http://127.0.0.1:11434"

func TestRealDocumentSearchAcceptance(t *testing.T) {
	switch os.Getenv("DOCUMENT_SEARCH_REAL_TEST") {
	case "", "0":
		t.Skip("DOCUMENT_SEARCH_REAL_TEST=1 is required; real Ollama search acceptance not run")
	case "1":
	default:
		t.Fatal("DOCUMENT_SEARCH_REAL_TEST must be 0 or 1")
	}
	// 显式开启后不能落入 testDatabase 的 Skip 分支，把缺环境伪装成验收通过。
	if strings.TrimSpace(os.Getenv("DATABASE_TEST_URL")) == "" {
		t.Fatal("real search acceptance requires DATABASE_TEST_URL")
	}
	checkRealSearchModel(t)
	db := testDatabase(t)
	binary := buildCLI(t)
	db.prepare(t, false)
	var pgVersion, extension string
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := db.probe.QueryRow(ctx, "show server_version").Scan(&pgVersion); err != nil {
		t.Fatal("read database version failed")
	}
	if err := db.probe.QueryRow(ctx, `select e.extversion || '/' || n.nspname
		from pg_extension e join pg_namespace n on n.oid=e.extnamespace where e.extname='vector'`).Scan(&extension); err != nil ||
		extension != "0.8.7/public" {
		t.Fatal("real search acceptance requires pgvector 0.8.7/public")
	}
	t.Logf("PostgreSQL=%s pgvector=%s; isolated schema and real CLI processes", pgVersion, extension)

	// 夹具均为非敏感资料。末段无首尾空白，保证 CLI 规范化后仍是导入时的原文。
	const original = "# 发布准备\n发布前先完成测试。\n\n# 文档发布\n全部片段完成向量化后，文档版本在事务中原子生效。"
	const updated = "# 发布准备\n发布前先完成测试。\n\n# 文档恢复\n历史版本保存完整片段和向量，恢复时只切换当前版本指针。"
	const otherSource = "# 图书借阅\n图书馆按书籍编号登记借阅记录。"
	sources := []string{original, updated, otherSource}
	query := realLastChunk(t, original).Content
	invoke := func(upstream, question, failure string) []searchHit {
		t.Helper()
		before := db.snapshot(t)
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-query", question, "-limit", "20")
		cmd.Dir, cmd.Env = t.TempDir(), processEnv(db.dsn, upstream)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		assertSafe(t, diag.String())
		for _, value := range append(sources, question, db.dsn) {
			if strings.Contains(diag.String(), value) {
				t.Fatal("real CLI diagnostic leaked source, query or connection configuration")
			}
		}
		if !reflect.DeepEqual(before, db.snapshot(t)) {
			t.Fatal("real search changed persisted rows or migration records")
		}
		if failure != "" {
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 1 || out.Len() != 0 ||
				!strings.Contains(diag.String(), failure) {
				t.Fatal("model failure did not produce the expected safe category and empty stdout")
			}
			return nil
		}
		if err != nil || diag.Len() != 0 {
			t.Fatalf("real search CLI failed: %v", err)
		}
		var result struct {
			Hits []searchHit `json:"hits"`
		}
		decoder := json.NewDecoder(&out)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&result); err != nil || result.Hits == nil {
			t.Fatal("real search returned invalid JSON")
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			t.Fatal("real search returned extra stdout data")
		}
		return result.Hits
	}

	if hits := invoke(realOllamaURL, query, ""); len(hits) != 0 {
		t.Fatal("empty real database returned candidates")
	}
	t.Log("empty database returned an empty JSON array after real query embedding")
	first := importRealSearchFixture(t, db, realOllamaURL, "local", "target", original, store.DocumentCreated)
	other := importRealSearchFixture(t, db, realOllamaURL, "local", "other", otherSource, store.DocumentCreated)
	// 相同文档和向量放入另一租户，真实 CLI 也必须只读取 local。
	importRealSearchFixture(t, db, realOllamaURL, "another-tenant", "target", original, store.DocumentCreated)
	want := append(realExpectedHits(t, "target", first.VersionID, original),
		realExpectedHits(t, "other", other.VersionID, otherSource)...)
	assertRealSearchHits(t, invoke(realOllamaURL, query, ""), want, "target", query)
	t.Log("initial real self-retrieval passed: full source metadata, tenant isolation and read-only snapshot")

	second := importRealSearchFixture(t, db, realOllamaURL, "local", "target", updated, store.DocumentUpdated)
	if first.VersionID == second.VersionID || second.Revision != 2 {
		t.Fatal("real update did not switch to a new revision")
	}
	want = append(realExpectedHits(t, "target", second.VersionID, updated),
		realExpectedHits(t, "other", other.VersionID, otherSource)...)
	updatedQuery := realLastChunk(t, updated).Content
	assertRealSearchHits(t, invoke(realOllamaURL, updatedQuery, ""), want, "target", updatedQuery)
	// 用旧问题再次检索仍只能返回当前版本，不依赖新问题的排序碰巧排除旧版。
	assertRealSearchHits(t, invoke(realOllamaURL, query, ""), want, "", "")
	afterUpdate := db.snapshot(t)
	t.Log("updated version retrieval passed; old version excluded even for its original query")

	// 该探针只拒绝请求，不提供模型元数据或向量，也不触碰真实 Ollama 的运行状态。
	var rejected atomic.Int32
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rejected.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	restored := importRealSearchFixture(t, db, unavailable.URL, "local", "target", original, store.DocumentReactivated)
	if restored.VersionID != first.VersionID || restored.Revision != 3 || rejected.Load() != 0 {
		t.Fatal("historical restoration did not reuse the persisted version without model calls")
	}
	afterRestore := db.snapshot(t)
	// 快照第 2/3 项是版本和 Chunk；恢复只允许修改父文档指针，不能重写历史向量。
	if !reflect.DeepEqual(afterUpdate[2:4], afterRestore[2:4]) {
		t.Fatal("restoration changed historical version or vector rows")
	}
	want = append(realExpectedHits(t, "target", first.VersionID, original),
		realExpectedHits(t, "other", other.VersionID, otherSource)...)
	assertRealSearchHits(t, invoke(realOllamaURL, query, ""), want, "target", query)
	t.Log("restored version self-retrieval passed; persisted historical vectors unchanged")
	invoke(unavailable.URL, query, "EMBEDDING_UPSTREAM")
	if rejected.Load() != 1 {
		t.Fatal("unavailable-model search retried or bypassed the model")
	}
	assertRealSearchHits(t, invoke(realOllamaURL, query, ""), want, "target", query)
	t.Log("503-only probe produced a failure, not empty success; subsequent real search passed")
}

func importRealSearchFixture(t *testing.T, db *cliDatabase, upstream, tenant, id, source string, status store.DocumentPublishStatus) store.DocumentPublishResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	st, err := store.Open(ctx, store.Config{DSN: db.dsn, Timeout: 5 * time.Second, MaxConns: 2})
	if err != nil {
		t.Fatal("open real import fixture store failed")
	}
	// 每次导入返回前关闭连接；随后新 CLI 进程只能依赖已提交的数据。
	defer st.Close()
	importer, err := document.NewImporter(st, embedding.Config{
		BaseURL: upstream, Model: "bge-m3:latest", Digest: testDigest,
		Dimensions: 1024, Timeout: 30 * time.Second,
	}, time.Minute)
	if err != nil {
		t.Fatal("configure real importer failed")
	}
	result, err := importer.Import(ctx, tenant, id, source, document.FormatMarkdown)
	if err != nil || result.Status != status {
		t.Fatal("real fixture import failed or returned unexpected publication status")
	}
	return result
}

func realExpectedHits(t *testing.T, id, version, source string) []searchHit {
	t.Helper()
	chunks, err := document.Split(source, document.FormatMarkdown)
	if err != nil || len(chunks) == 0 {
		t.Fatal("invalid real search source fixture")
	}
	result := make([]searchHit, 0, len(chunks))
	for _, c := range chunks {
		result = append(result, searchHit{
			DocumentID: id, VersionID: version, Sequence: c.Sequence, HeadingPath: c.HeadingPath,
			StartByte: c.StartByte, EndByte: c.EndByte, StartLine: c.StartLine, EndLine: c.EndLine,
			Content: c.Content,
		})
	}
	return result
}

func realLastChunk(t *testing.T, source string) searchHit {
	t.Helper()
	hits := realExpectedHits(t, "", "", source)
	if len(hits) != 2 {
		t.Fatal("target real fixture must contain two chunks")
	}
	last := hits[len(hits)-1]
	if normalized, err := document.NormalizeSearchQuery(last.Content); err != nil || normalized != last.Content {
		t.Fatal("self-retrieval query must equal the original chunk without normalization changes")
	}
	return last
}

func assertRealSearchHits(t *testing.T, hits, want []searchHit, selfID, selfContent string) {
	t.Helper()
	if len(hits) != len(want) {
		t.Fatal("real retrieval lost candidates or returned historical/foreign-tenant chunks")
	}
	seen := make([]bool, len(want))
	for n, hit := range hits {
		if math.IsNaN(hit.Distance) || math.IsInf(hit.Distance, 0) || hit.Distance < -1e-6 || hit.Distance > 2+1e-6 ||
			(n > 0 && hit.Distance < hits[n-1].Distance) {
			t.Fatal("real cosine distances are invalid or unordered")
		}
		hit.Distance = 0
		found := false
		for j, expected := range want {
			if !seen[j] && reflect.DeepEqual(hit, expected) {
				seen[j], found = true, true
				break
			}
		}
		if !found {
			t.Fatal("real hit did not match its complete current-version source metadata")
		}
	}
	// 自检索只允许小幅浮点误差，不要求真实模型对任意自然语言问题达到固定召回率。
	if selfID != "" && (len(hits) == 0 || hits[0].DocumentID != selfID ||
		hits[0].Content != selfContent || math.Abs(hits[0].Distance) > 1e-4) {
		t.Fatal("original chunk self-retrieval was not the closest matching source")
	}
}

func checkRealSearchModel(t *testing.T) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	read := func(path string, target any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, realOllamaURL+path, nil)
		if err != nil {
			t.Fatal("create model metadata request failed")
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal("real local Ollama is not reachable")
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatal("real model metadata request failed")
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		if err != nil || len(data) > 1<<20 || json.Unmarshal(data, target) != nil {
			t.Fatal("invalid real model metadata response")
		}
	}
	var version struct {
		Version string `json:"version"`
	}
	read("/api/version", &version)
	var tags struct {
		Models []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"models"`
	}
	read("/api/tags", &tags)
	matches := 0
	for _, model := range tags.Models {
		if model.Name == "bge-m3:latest" {
			if model.Digest != testDigest {
				t.Fatal("real model digest does not match the verified model")
			}
			matches++
		}
	}
	if matches != 1 || version.Version == "" {
		t.Fatal("verified real model is missing or ambiguous")
	}
	t.Logf("Ollama=%s model=bge-m3:latest verified_digest=true dimensions=1024", version.Version)
}
