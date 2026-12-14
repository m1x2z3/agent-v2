package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/document"
	"agent-v2/internal/store"
)

const agentRealOllamaURL = "http://127.0.0.1:11434"

// 与自动模式共用显式开关；恢复验收后，开启但缺少数据库或真实 Ollama 必须失败，不能回退 Fake。
func TestRealDocumentAnswerAcceptance(t *testing.T) {
	switch os.Getenv("AGENT_DOCUMENT_SEARCH_REAL_TEST") {
	case "", "0":
		t.Skip("AGENT_DOCUMENT_SEARCH_REAL_TEST=1 is required; real document answer acceptance not run")
	case "1":
	default:
		t.Fatal("AGENT_DOCUMENT_SEARCH_REAL_TEST must be 0 or 1")
	}
	runDocumentAnswerAcceptance(t, true)
}

// 本用例只在显式开启时调用本机真实 Ollama，对话模型仍为有限脚本 Fake。
func TestRealAgentDocumentSearchAcceptance(t *testing.T) {
	switch os.Getenv("AGENT_DOCUMENT_SEARCH_REAL_TEST") {
	case "", "0":
		t.Skip("AGENT_DOCUMENT_SEARCH_REAL_TEST=1 is required; real Agent/Ollama acceptance not run")
	case "1":
	default:
		t.Fatal("AGENT_DOCUMENT_SEARCH_REAL_TEST must be 0 or 1")
	}
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Fatal("real Agent acceptance requires DATABASE_TEST_URL")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	// 不让 libpq 环境覆盖已校验的回环主机和隔离 schema。
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	var children []*restartProcess
	fixtures, observer, isolatedDSN := restartDatabase(t, dsn, &children)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var extension string
	if err := observer.QueryRow(ctx, `select e.extversion || '/' || n.nspname
		from pg_extension e join pg_namespace n on n.oid=e.extnamespace where e.extname='vector'`).Scan(&extension); err != nil ||
		extension != "0.8.7/public" {
		t.Fatal("real Agent acceptance requires pgvector 0.8.7/public")
	}
	t.Logf("pgvector=%s; real server and isolated PostgreSQL schema", extension)

	gateway := newAgentOllamaGateway(t)
	relay := httptest.NewServer(gateway)
	t.Cleanup(relay.Close)
	cfg := agentBuildConfig(relay.URL).Embedding
	cfg.Timeout = 90 * time.Second
	checkAgentRealModel(t, relay.URL, cfg.Digest)
	gateway.assertCounts(t, agentOllamaCounts{version: 1, tags: 1})

	binary := buildRestartServer(t)
	const source = "文档发布前必须完成所有片段的向量化，再在事务中切换当前版本。"
	const oldSource = "历史说明：文档发布流程尚未记录。"
	chunks, err := document.Split(source, document.FormatMarkdown)
	if err != nil || len(chunks) != 1 {
		t.Fatal("real Agent fixture must contain exactly one chunk")
	}
	chunk := chunks[0]
	query := chunk.Content
	if normalized, err := document.NormalizeSearchQuery(query); err != nil || normalized != query {
		t.Fatal("self-retrieval query must match the original chunk")
	}
	// 预期来源只从导入结果与原始片段构造，不再运行一次 Searcher 当作答案。
	// 固定一个当前候选，以片段自检索检查接线，不把自然语言排序当质量验收。
	upstream := &documentAgentFake{query: query, forbiddenSystem: []string{source, oldSource}}
	dialogue := httptest.NewServer(upstream)
	t.Cleanup(dialogue.Close)
	mcp := startMCPTestProcess(t, buildMCPRestartServer(t), isolatedDSN, "",
		fixtureModelAccess(t, cfg, map[string]string{"real-agent-doc": source}),
		"EMBEDDING_BASE_URL="+relay.URL, "EMBEDDING_MODEL="+cfg.Model,
		"EMBEDDING_MODEL_DIGEST="+cfg.Digest, "EMBEDDING_DIMENSIONS=1024",
		"EMBEDDING_TIMEOUT=90s", "DOCUMENT_SEARCH_TIMEOUT=120s")
	environment := []string{"MCP_ADDR=" + mcp.addr, "MCP_CALL_TIMEOUT=150s", "AGENT_REQUEST_TIMEOUT=150s"}
	first := startRestartServer(t, &children, binary, isolatedDSN, dialogue.URL, restartKey, restartModel, environment...)
	gateway.assertCounts(t, agentOllamaCounts{version: 1, tags: 1})
	importer, err := document.NewImporter(fixtures, cfg, 2*time.Minute)
	if err != nil {
		t.Fatal("construct real fixture importer failed")
	}
	var current store.DocumentPublishResult
	for _, item := range []struct {
		tenant, source string
		status         store.DocumentPublishStatus
	}{
		{"local", oldSource, store.DocumentCreated},
		{"local", source, store.DocumentUpdated},
		{"foreign", source, store.DocumentCreated},
	} {
		published, err := importer.Import(t.Context(), item.tenant, "real-agent-doc", item.source, document.FormatMarkdown)
		if err != nil || published.Status != item.status || published.ChunkCount != 1 {
			t.Fatal("real document fixture import failed or returned an unexpected publication")
		}
		if item.status == store.DocumentUpdated {
			current = published
		}
	}
	if current.Revision != 2 {
		t.Fatal("real current-version fixture was not updated")
	}
	gateway.assertCounts(t, agentOllamaCounts{version: 1, tags: 4, embeds: 3})
	expected := documentAgentJSON(t, map[string]any{
		"documents": []any{map[string]any{
			"document_id": "real-agent-doc", "version_id": current.VersionID, "sequence": chunk.Sequence,
			"heading_path": chunk.HeadingPath, "start_byte": chunk.StartByte, "end_byte": chunk.EndByte,
			"start_line": chunk.StartLine, "end_line": chunk.EndLine, "content": chunk.Content, "distance": 0,
		}},
		"truncated": false,
	})
	upstream.checkEvidence = func(actual map[string]any) bool {
		return validRealAgentEvidence(actual, expected)
	}
	upstream.prepare(t, expected, "")
	documentsBefore := documentAgentTables(restartDBSnapshot(t, observer))
	api := newAuthorizedRestartAPI(t, first.url, fixtures)
	api.client.Timeout = 3 * time.Minute
	conversation := api.request(t, http.MethodPost, "/conversations", "", map[string]any{"title": restartTitle}, 201)
	base := "/conversations/" + restartString(t, conversation, "id")
	payload := map[string]any{"question": restartQuery}
	created := api.request(t, http.MethodPost, base+"/runs", restartIdem, payload, 201)
	restartEqual(t, "real search run status", created["status"], "succeeded")
	restartEqual(t, "real search created", created["created"], true)
	restartEqual(t, "real search request correlation", created["original_request_id"], created["request_id"])
	restartEqual(t, "Fake answer", created["answer"], restartAnswer)
	restartEqual(t, "Fake summary", created["analysis_summary"], restartSummary)
	restartEqual(t, "dialogue model", created["model"], restartModel)
	restartEqual(t, "dialogue-only usage", created["token_usage"], documentAgentJSON(t, map[string]int{
		"prompt_tokens": 40, "completion_tokens": 20, "total_tokens": 60,
	}))
	calls := restartObjects(t, created, "tool_calls")
	if len(calls) != 1 {
		t.Fatal("real search must persist exactly one tool call")
	}
	restartEqual(t, "real search tool name", calls[0]["tool_name"], "search_project_docs")
	restartEqual(t, "real search query", calls[0]["arguments"], map[string]any{"query": query})
	evidence := upstream.evidence(t)
	restartEqual(t, "model and HTTP evidence", calls[0]["output"], evidence)
	gateway.assertCounts(t, agentOllamaCounts{version: 1, tags: 5, embeds: 4})
	upstream.assertCounts(t, documentAgentCounts{dialogue: 4})
	runID := restartString(t, created, "run_id")
	result, err := fixtures.GetRunResult(t.Context(), "local", "user-1", runID)
	if err != nil || len(result.ToolCalls) != 1 {
		t.Fatal("read real search persisted result failed")
	}
	restartEqual(t, "real search stored evidence", documentAgentJSON(t, result.ToolCalls[0].Output), evidence)
	restartEqual(t, "real search document tables are read-only",
		documentAgentTables(restartDBSnapshot(t, observer)), documentsBefore)
	t.Log("real Ollama import and Agent self-retrieval passed; complete evidence reached decision/answer and Run storage")

	// 从此处拒绝所有转发请求，而非停止本机模型。额外 Embedding 依赖必须导致
	// 计数变化或请求失败，不能因为 Ollama 仍在线而掩盖重放时的意外调用。
	gateway.block()
	beforeReads := restartDBSnapshot(t, observer)
	saved := withoutRestartRequestID(created)
	saved["created"] = false
	paths := []string{base, base + "/messages", base + "/runs", "/runs/" + runID}
	baseline := make([]map[string]any, len(paths))
	for i, path := range paths {
		baseline[i] = withoutRestartRequestID(api.request(t, http.MethodGet, path, "", nil, 200))
	}
	restartEqual(t, "real search GET result", baseline[3], saved)
	replayed := api.request(t, http.MethodPost, base+"/runs", restartIdem, payload, 200)
	restartEqual(t, "real search replay", withoutRestartRequestID(replayed), saved)
	restartEqual(t, "real search reads write nothing", restartDBSnapshot(t, observer), beforeReads)
	first.stop(t)
	for generation, key := range []string{restartKey, ""} {
		process := startRestartServer(t, &children, binary, isolatedDSN, dialogue.URL, key, restartModel+"-changed", environment...)
		api = newAuthorizedRestartAPI(t, process.url, fixtures)
		for i, path := range paths {
			restartEqual(t, "real search restart snapshot",
				withoutRestartRequestID(api.request(t, http.MethodGet, path, "", nil, 200)), baseline[i])
		}
		if generation == 0 {
			restartEqual(t, "real search restart replay",
				withoutRestartRequestID(api.request(t, http.MethodPost, base+"/runs", restartIdem, payload, 200)), saved)
		} else {
			unavailable := api.request(t, http.MethodPost, base+"/runs", restartIdem, payload, 503)
			restartErrorCode(t, unavailable, "MODEL_NOT_CONFIGURED")
		}
		restartEqual(t, "real search restart/read/replay writes nothing", restartDBSnapshot(t, observer), beforeReads)
		gateway.assertCounts(t, agentOllamaCounts{version: 1, tags: 5, embeds: 4})
		upstream.assertCounts(t, documentAgentCounts{dialogue: 4})
		process.stop(t)
	}
	sensitive := []string{source, oldSource, query, restartKey, restartTitle, restartQuery,
		restartAnswer, restartSummary, restartIdem, dsn, isolatedDSN}
	parsed, _ := url.Parse(dsn)
	if password, present := parsed.User.Password(); present && password != "" {
		sensitive = append(sensitive, password)
	}
	sensitive = append(sensitive, upstream.sensitivePayloads()...)
	for _, process := range children {
		logs, overflow := process.logs.snapshot()
		if overflow || !bytes.Contains(logs, []byte(`"msg":"http server stopped"`)) {
			t.Fatal("real acceptance lacks complete shutdown logs")
		}
		if err := restartLogSafety(logs, sensitive); err != nil {
			t.Fatal(err)
		}
	}
	t.Log("real Agent replay/restart passed without further model calls or document writes; dialogue quality/citations/refusal not tested")
}

// 自检索允许 1e-4 的数值误差，其余 JSON 字段和完整来源必须严格相等。
// 只复制命中映射，不修改实际证据，后续持久化比较仍使用原始距离。
func validRealAgentEvidence(actual, expected map[string]any) bool {
	hits, ok := actual["documents"].([]any)
	if !ok || len(hits) != 1 {
		return false
	}
	hit, ok := hits[0].(map[string]any)
	if !ok {
		return false
	}
	number, ok := hit["distance"].(json.Number)
	if !ok {
		return false
	}
	distance, err := number.Float64()
	if err != nil || math.IsNaN(distance) || math.IsInf(distance, 0) || math.Abs(distance) > 1e-4 {
		return false
	}
	normalized, copyHit := maps.Clone(actual), maps.Clone(hit)
	copyHit["distance"] = json.Number("0")
	normalized["documents"] = []any{copyHit}
	return reflect.DeepEqual(normalized, expected)
}

func TestRealAgentEvidenceAssertions(t *testing.T) {
	expected := map[string]any{"documents": []any{map[string]any{
		"content": "原文", "version_id": "current", "distance": json.Number("0"),
	}}, "truncated": false}
	for _, tc := range []struct {
		name   string
		change func(map[string]any, map[string]any)
		valid  bool
	}{
		{"exact", func(_, _ map[string]any) {}, true},
		{"rounding", func(_, hit map[string]any) { hit["distance"] = json.Number("0.00001") }, true},
		{"far", func(_, hit map[string]any) { hit["distance"] = json.Number("0.01") }, false},
		{"nonfinite", func(_, hit map[string]any) { hit["distance"] = json.Number("NaN") }, false},
		{"missing", func(_, hit map[string]any) { delete(hit, "version_id") }, false},
		{"old", func(_, hit map[string]any) { hit["version_id"] = "old" }, false},
		{"text", func(_, hit map[string]any) { hit["content"] = "截断" }, false},
		{"extra", func(actual, hit map[string]any) { actual["documents"] = []any{hit, hit} }, false},
		{"empty", func(actual, _ map[string]any) { actual["documents"] = []any{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actual := documentAgentJSON(t, expected)
			hit := actual["documents"].([]any)[0].(map[string]any)
			tc.change(actual, hit)
			distance := hit["distance"]
			if validRealAgentEvidence(actual, expected) != tc.valid {
				t.Fatal("real evidence assertion accepted invalid data or rejected valid data")
			}
			if hit["distance"] != distance {
				t.Fatal("evidence assertion mutated the original distance")
			}
		})
	}
}

type agentOllamaCounts struct{ version, tags, embeds, rejected int }

// 此转发器不合成元数据或向量；固定目标、关闭代理和跳转，只用于观察真实调用。
type agentOllamaGateway struct {
	client  *http.Client
	mu      sync.Mutex
	calls   agentOllamaCounts
	blocked bool
	invalid bool
}

func newAgentOllamaGateway(t *testing.T) *agentOllamaGateway {
	t.Helper()
	client := &http.Client{
		Timeout: 90 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(client.CloseIdleConnections)
	return &agentOllamaGateway{client: client}
}

func (g *agentOllamaGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	switch {
	case r.URL.Path == "/api/version" && r.Method == http.MethodGet:
		g.calls.version++
	case r.URL.Path == "/api/tags" && r.Method == http.MethodGet:
		g.calls.tags++
	case r.URL.Path == "/api/embed" && r.Method == http.MethodPost:
		g.calls.embeds++
	default:
		g.invalid = true
	}
	reject := g.blocked || g.invalid || r.URL.RawQuery != ""
	if reject {
		g.calls.rejected++
	}
	g.mu.Unlock()
	if reject {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// 不转发凭据或任意 Header；响应有界读取后原样返回，不在失败时换成 Fake。
	request, err := http.NewRequestWithContext(r.Context(), r.Method, agentRealOllamaURL+r.URL.Path,
		http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := g.client.Do(request)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	if err != nil || len(data) > 2<<20 {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(data)
}

func (g *agentOllamaGateway) block() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked = true
}

func (g *agentOllamaGateway) assertCounts(t *testing.T, want agentOllamaCounts) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.invalid || g.calls != want {
		t.Fatalf("real Ollama calls=%+v, want %+v; invalid=%v", g.calls, want, g.invalid)
	}
}

func checkAgentRealModel(t *testing.T, upstream, digest string) {
	t.Helper()
	client := &http.Client{
		Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	read := func(path string, target any) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, upstream+path, nil)
		if err != nil {
			t.Fatal("construct real model metadata request failed")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal("real local Ollama is unavailable")
		}
		defer response.Body.Close()
		data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		if response.StatusCode != http.StatusOK || err != nil || len(data) > 1<<20 || json.Unmarshal(data, target) != nil {
			t.Fatal("real Ollama metadata is unavailable or invalid")
		}
	}
	var version struct{ Version string }
	var tags struct {
		Models []struct{ Name, Digest string }
	}
	read("/api/version", &version)
	read("/api/tags", &tags)
	matches := 0
	for _, model := range tags.Models {
		if model.Name == "bge-m3:latest" {
			if model.Digest != digest {
				t.Fatal("real model digest does not match the verified model")
			}
			matches++
		}
	}
	if matches != 1 || version.Version == "" {
		t.Fatal("real BGE-M3 model is missing or ambiguous")
	}
	t.Logf("Ollama=%s model=bge-m3:latest verified_digest=true dimensions=1024; dialogue=Fake", version.Version)
}
