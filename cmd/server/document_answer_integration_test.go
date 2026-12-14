package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/document"
)

// 普通回归使用真实服务子进程和隔离 PostgreSQL，两个模型端点均为 HTTP Fake。
func TestIntegrationDocumentAnswerAfterRestart(t *testing.T) {
	runDocumentAnswerAcceptance(t, false)
}

// 两个入口共用同一组业务断言；真实验收只替换 Embedding 端点与数值容差，
// 不能把 HTTP Fake 生成的向量当作真实 Ollama 验证。
func runDocumentAnswerAcceptance(t *testing.T, realEmbedding bool) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		if realEmbedding {
			t.Fatal("real document answer acceptance requires DATABASE_TEST_URL")
		}
		t.Skip("DATABASE_TEST_URL is not set; document answer process/PostgreSQL verification not run")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	var children []*restartProcess
	fixtures, observer, isolatedDSN := restartDatabase(t, dsn, &children)
	const source = "文档发布前必须完成所有片段的向量化，再在事务中切换当前版本。"
	const oldSource = "历史说明：文档发布流程尚未记录。"
	const updatedSource = "更新说明：发布后仍可按历史版本定位原有引用。"
	upstream := &documentAgentFake{
		query: source, forbiddenSystem: []string{source, oldSource, updatedSource},
	}
	dialogue := httptest.NewServer(upstream)
	t.Cleanup(dialogue.Close)
	cfg := agentBuildConfig(dialogue.URL).Embedding
	cfg.Timeout = 90 * time.Second
	var gateway *agentOllamaGateway
	realCounts := agentOllamaCounts{}
	if realEmbedding {
		var extension string
		if err := observer.QueryRow(t.Context(), `select e.extversion || '/' || n.nspname
			from pg_extension e join pg_namespace n on n.oid=e.extnamespace where e.extname='vector'`).Scan(&extension); err != nil ||
			extension != "0.8.7/public" {
			t.Fatal("real document answer acceptance requires pgvector 0.8.7/public")
		}
		t.Logf("pgvector=%s; document answer uses real Ollama and Fake dialogue", extension)
		gateway = newAgentOllamaGateway(t)
		relay := httptest.NewServer(gateway)
		t.Cleanup(relay.Close)
		cfg.BaseURL = relay.URL
		checkAgentRealModel(t, relay.URL, cfg.Digest)
		realCounts = agentOllamaCounts{version: 1, tags: 1}
		upstream.checkEvidence = func(actual map[string]any) bool {
			// 空库没有浮点距离，其余场景只有一个当前片段，使用既有自检索容差。
			return reflect.DeepEqual(actual, upstream.expected) || validRealAgentEvidence(actual, upstream.expected)
		}
	}
	mcp := startMCPTestProcess(t, buildMCPRestartServer(t), isolatedDSN, "",
		fixtureModelAccess(t, cfg, map[string]string{"answer-doc": source}),
		"EMBEDDING_BASE_URL="+cfg.BaseURL, "EMBEDDING_MODEL="+cfg.Model,
		"EMBEDDING_MODEL_DIGEST="+cfg.Digest, "EMBEDDING_DIMENSIONS=1024",
		"EMBEDDING_TIMEOUT=90s", "DOCUMENT_SEARCH_TIMEOUT=120s")
	environment := []string{"MCP_ADDR=" + mcp.addr, "MCP_CALL_TIMEOUT=150s", "AGENT_REQUEST_TIMEOUT=150s"}
	binary := buildRestartServer(t)
	first := startRestartServer(t, &children, binary, isolatedDSN, dialogue.URL, restartKey, restartModel, environment...)
	api := newAuthorizedRestartAPI(t, first.url, fixtures)
	api.client.Timeout = 3 * time.Minute
	wantCalls := documentAgentCounts{}
	assertCalls := func() {
		t.Helper()
		upstream.assertCounts(t, wantCalls)
		if gateway != nil {
			gateway.assertCounts(t, realCounts)
		}
	}
	// 启动和迁移不能触发 Embedding 或对话；只有导入/执行才增加调用计数。
	assertCalls()
	addEmbeddingCall := func() {
		if realEmbedding {
			realCounts.tags++
			realCounts.embeds++
		} else {
			wantCalls.tags++
			wantCalls.embeds++
		}
	}
	conversation := api.request(t, http.MethodPost, "/conversations", "", map[string]any{"title": restartTitle}, 201)
	base := "/conversations/" + restartString(t, conversation, "id")
	payload := map[string]any{"question": restartQuery, "mode": "documents"}
	type savedRun struct {
		key      string
		response map[string]any
	}
	var saved []savedRun
	empty := documentAgentJSON(t, map[string]any{"documents": []any{}, "truncated": false})
	// 预期元数据来自独立夹具，不使用响应本身构造预期引用。
	emptyMeta := documentAgentJSON(t, map[string]any{
		"status": "refused", "reason": "no_results", "citations": []any{},
	})
	insufficientMeta := documentAgentJSON(t, map[string]any{
		"status": "refused", "reason": "insufficient_evidence", "citations": []any{},
	})
	// 每种成功结果都验证临时入口零写入，以及持久化入口的完整结果和读回。
	runSuccess := func(name string, evidence, metadata map[string]any, answer string, modelCalls int) {
		t.Helper()
		for _, persistent := range []bool{false, true} {
			before := restartDBSnapshot(t, observer)
			upstream.prepareDocuments(t, evidence, name)
			path, status, key := "/agent", 200, ""
			if persistent {
				path, status, key = base+"/runs", 201, restartIdem+"-"+name
			}
			result := api.request(t, http.MethodPost, path, key, payload, status)
			wantCalls.dialogue += modelCalls
			addEmbeddingCall()
			assertCalls()
			restartEqual(t, "document mode", result["mode"], "documents")
			restartEqual(t, "document answer", result["answer"], answer)
			restartEqual(t, "validated citations/refusal", result["document_answer"], metadata)
			calls := restartObjects(t, result, "tool_calls")
			if len(calls) != 1 {
				t.Fatal("document mode must retain exactly one search")
			}
			restartEqual(t, "fixed search tool", calls[0]["tool_name"], "search_project_docs")
			restartEqual(t, "normalized search query", calls[0]["arguments"], map[string]any{"query": source})
			expectedOutput := evidence
			if name != "no_results" {
				expectedOutput = upstream.evidence(t)
			}
			restartEqual(t, "actual model evidence", calls[0]["output"], expectedOutput)
			if !persistent {
				restartEqual(t, "transient execution does not write", restartDBSnapshot(t, observer), before)
				continue
			}
			restartEqual(t, "document run success", result["status"], "succeeded")
			restartEqual(t, "document run created", result["created"], true)
			restartEqual(t, "document summary", result["analysis_summary"], restartSummary)
			restartEqual(t, "original request", result["original_request_id"], result["request_id"])
			restartEqual(t, "dialogue-only usage", result["token_usage"], documentAgentJSON(t, map[string]int{
				"prompt_tokens": modelCalls * 10, "completion_tokens": modelCalls * 5, "total_tokens": modelCalls * 15,
			}))
			stored, err := fixtures.GetRunResult(t.Context(), "local", "user-1", restartString(t, result, "run_id"))
			if err != nil || stored.Run.DocumentAnswer == nil || len(stored.ToolCalls) != 1 {
				t.Fatal("document answer snapshot was not persisted")
			}
			restartEqual(t, "stored citations/refusal", documentAgentJSON(t, stored.Run.DocumentAnswer), metadata)
			restartEqual(t, "stored tool snapshot", documentAgentJSON(t, stored.ToolCalls[0].Output), expectedOutput)
			snapshot := withoutRestartRequestID(result)
			snapshot["created"] = false
			saved = append(saved, savedRun{key: key, response: snapshot})
		}
	}
	runSuccess("no_results", empty, emptyMeta, "未检索到可用于回答该问题的文档片段。", 1)
	// 空候选脚本只有一次分析调用；导入是独立夹具操作，不再按检索查询检查输入正文。
	// 下一次 prepareDocuments 会重新启用文档搜索约束。
	upstream.mu.Lock()
	upstream.documents = false
	upstream.mu.Unlock()
	importer, err := document.NewImporter(fixtures, cfg, 2*time.Minute)
	if err != nil {
		t.Fatal("construct document answer fixture importer failed")
	}
	var currentVersion string
	for _, item := range []struct{ tenant, text string }{
		{"local", oldSource}, {"local", source}, {"foreign", source},
	} {
		published, err := importer.Import(t.Context(), item.tenant, "answer-doc", item.text, document.FormatMarkdown)
		if err != nil || published.ChunkCount != 1 {
			t.Fatal("import document answer fixture failed")
		}
		if item.tenant == "local" && item.text == source {
			currentVersion = published.VersionID
			if published.Revision != 2 {
				t.Fatal("fixture must have both a historical and current version")
			}
		}
		addEmbeddingCall()
		assertCalls()
	}
	chunks, err := document.Split(source, document.FormatMarkdown)
	if err != nil || len(chunks) != 1 {
		t.Fatal("document answer fixture must have one chunk")
	}
	chunk := chunks[0]
	expected := documentAgentJSON(t, map[string]any{"documents": []any{map[string]any{
		"document_id": "answer-doc", "version_id": currentVersion, "sequence": chunk.Sequence,
		"heading_path": chunk.HeadingPath, "start_byte": chunk.StartByte, "end_byte": chunk.EndByte,
		"start_line": chunk.StartLine, "end_line": chunk.EndLine, "content": chunk.Content, "distance": 0,
	}}, "truncated": false})
	answeredMeta := documentAgentJSON(t, map[string]any{
		"status": "answered", "citations": []any{map[string]any{
			"document_id": "answer-doc", "version_id": currentVersion, "sequence": chunk.Sequence,
			"heading_path": chunk.HeadingPath, "start_byte": chunk.StartByte, "end_byte": chunk.EndByte,
			"start_line": chunk.StartLine, "end_line": chunk.EndLine,
		}},
	})
	documentsBefore := documentAgentTables(restartDBSnapshot(t, observer))
	runSuccess("answered", expected, answeredMeta, restartAnswer, 2)
	runSuccess("insufficient_evidence", expected, insufficientMeta, "当前检索到的文档证据不足，无法可靠回答该问题。", 2)

	// 非法引用不能降级为拒答；解码错误与引用验证错误保留不同 op。
	// 真实验收不伪造 Ollama 故障，Embedding 故障只在确定性进程回归中注入。
	failures := []string{"forged", "malformed"}
	if !realEmbedding {
		failures = append(failures, "embedding429")
	}
	for _, failure := range failures {
		for _, persistent := range []bool{false, true} {
			before := restartDBSnapshot(t, observer)
			upstream.prepareDocuments(t, expected, failure)
			path, key := "/agent", ""
			if persistent {
				path, key = base+"/runs", restartIdem+"-"+failure
			}
			response := api.request(t, http.MethodPost, path, key, payload, 502)
			restartErrorCode(t, response, "AGENT_FAILED")
			modelCalls, stage, op := 2, "answer", "validate"
			if failure == "malformed" {
				op = "decode"
			} else if failure == "embedding429" {
				modelCalls, stage, op = 1, "tool", "execute"
			}
			wantCalls.dialogue += modelCalls
			addEmbeddingCall()
			assertCalls()
			if !persistent {
				restartEqual(t, "failed transient writes nothing", restartDBSnapshot(t, observer), before)
				continue
			}
			failed := api.request(t, http.MethodGet, "/runs/"+restartString(t, response, "run_id"), "", nil, 200)
			restartEqual(t, "failed document mode", failed["mode"], "documents")
			restartEqual(t, "failed document status", failed["status"], "failed")
			restartEqual(t, "failed stage", failed["error_stage"], stage)
			restartEqual(t, "failed op", failed["error_op"], op)
			restartEqual(t, "failed code", failed["error_code"], "AGENT_FAILED")
			restartEqual(t, "failed tools", failed["tool_calls"], []any{})
			for _, field := range []string{"answer", "document_answer", "assistant_message_id", "token_usage", "analysis_summary"} {
				if _, present := failed[field]; present {
					t.Fatalf("failed document run exposed partial %s", field)
				}
			}
			after := restartDBSnapshot(t, observer)
			if len(after["messages"].([]any)) != len(before["messages"].([]any))+1 ||
				len(after["agent_runs"].([]any)) != len(before["agent_runs"].([]any))+1 {
				t.Fatal("failed document run must write only one run and one user message")
			}
			restartEqual(t, "failed run writes no tool", after["tool_calls"], before["tool_calls"])
			saved = append(saved, savedRun{key: key, response: withoutRestartRequestID(failed)})
		}
	}
	restartEqual(t, "execution leaves documents intact", documentAgentTables(restartDBSnapshot(t, observer)), documentsBefore)
	// 省略 mode 仍运行原三调用自动模式，不携带文档字段，不发生 Embedding I/O。
	upstream.prepare(t, nil, "")
	beforeAuto := restartDBSnapshot(t, observer)
	auto := api.request(t, http.MethodPost, "/agent", "", map[string]any{"question": restartQuery}, 200)
	assertDocumentAgentResult(t, auto, nil, 0)
	wantCalls.dialogue += 3
	assertCalls()
	restartEqual(t, "auto transient writes nothing", restartDBSnapshot(t, observer), beforeAuto)

	// 更新当前文档后封锁模型访问。后续只能读原引用快照，不能重查新版本。
	published, err := importer.Import(t.Context(), "local", "answer-doc", updatedSource, document.FormatMarkdown)
	if err != nil || published.VersionID == currentVersion || published.Revision != 3 {
		t.Fatal("update current document fixture failed")
	}
	addEmbeddingCall()
	assertCalls()
	if gateway != nil {
		gateway.block()
	}
	beforeReads := restartDBSnapshot(t, observer)
	readSaved := func(replay bool) {
		t.Helper()
		for _, item := range saved {
			path := "/runs/" + restartString(t, item.response, "run_id")
			got := api.request(t, http.MethodGet, path, "", nil, 200)
			restartEqual(t, "updated/restarted document snapshot", withoutRestartRequestID(got), item.response)
			if replay {
				got = api.request(t, http.MethodPost, base+"/runs", item.key, payload, 200)
				restartEqual(t, "updated/restarted replay", withoutRestartRequestID(got), item.response)
			}
		}
		restartEqual(t, "reads/replays write nothing", restartDBSnapshot(t, observer), beforeReads)
		assertCalls()
	}
	readSaved(true)
	conflict := api.request(t, http.MethodPost, base+"/runs", saved[1].key,
		map[string]any{"question": restartQuery, "mode": "auto"}, 409)
	restartErrorCode(t, conflict, "IDEMPOTENCY_CONFLICT")
	restartEqual(t, "mode conflict writes nothing", restartDBSnapshot(t, observer), beforeReads)
	assertCalls()
	paths := []string{base, base + "/messages", base + "/runs"}
	baseline := make([]map[string]any, len(paths))
	for i, path := range paths {
		baseline[i] = withoutRestartRequestID(api.request(t, http.MethodGet, path, "", nil, 200))
	}
	first.stop(t)
	for _, key := range []string{restartKey, ""} {
		process := startRestartServer(t, &children, binary, isolatedDSN, dialogue.URL, key, restartModel+"-changed", environment...)
		api = newAuthorizedRestartAPI(t, process.url, fixtures)
		readSaved(key != "")
		for i, path := range paths {
			restartEqual(t, "restart conversation/list snapshot",
				withoutRestartRequestID(api.request(t, http.MethodGet, path, "", nil, 200)), baseline[i])
		}
		if key == "" {
			for _, path := range []string{"/agent", base + "/runs"} {
				response := api.request(t, http.MethodPost, path, saved[1].key, payload, 503)
				restartErrorCode(t, response, "MODEL_NOT_CONFIGURED")
			}
		}
		restartEqual(t, "restart and unavailable POSTs write nothing", restartDBSnapshot(t, observer), beforeReads)
		assertCalls()
		process.stop(t)
	}
	sensitive := []string{source, oldSource, updatedSource, restartKey, restartTitle, restartQuery,
		restartAnswer, restartSummary, restartIdem, dsn, isolatedDSN, "private-embedding-error",
		"未检索到可用于回答该问题的文档片段。", "当前检索到的文档证据不足，无法可靠回答该问题。"}
	parsed, _ := url.Parse(dsn)
	if password, present := parsed.User.Password(); present && password != "" {
		sensitive = append(sensitive, password)
	}
	sensitive = append(sensitive, upstream.sensitivePayloads()...)
	for _, process := range children {
		logs, overflow := process.logs.snapshot()
		if overflow || !bytes.Contains(logs, []byte(`"msg":"http server stopped"`)) {
			t.Fatal("document answer acceptance lacks complete shutdown logs")
		}
		if err := restartLogSafety(logs, sensitive); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("document citations/refusals/errors/replay/restart passed; real_embedding=%t dialogue=Fake; no semantic quality claim", realEmbedding)
}

// 文档模式只有分析和可选回答，不沿用自动模式的工具决策脚本。
// 所有脚本有限且必须耗尽，防止 Fake 掩盖额外调用或跨请求串用状态。
func (f *documentAgentFake) prepareDocuments(t *testing.T, expected map[string]any, outcome string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.invalid || f.step != len(f.replies) {
		t.Fatal("previous document Fake script was invalid or incomplete")
	}
	f.step, f.expected, f.failure, f.observed = 0, expected, "", nil
	f.documents = true
	analysis, err := json.Marshal(map[string]string{"summary": restartSummary, "search_query": f.searchQuery()})
	if err != nil {
		t.Fatal("encode document analysis fixture failed")
	}
	f.replies = []string{string(analysis)}
	switch outcome {
	case "no_results":
		return
	case "embedding429":
		f.failure = "429"
		return
	case "insufficient_evidence":
		f.replies = append(f.replies, `{"status":"insufficient_evidence","answer":"","citations":[]}`)
	case "malformed":
		f.replies = append(f.replies, "private-invalid-document-json")
	case "answered", "forged":
		hits := restartObjects(t, expected, "documents")
		if len(hits) != 1 {
			t.Fatal("document answer script requires one fixture hit")
		}
		ref := map[string]any{
			"document_id": hits[0]["document_id"], "version_id": hits[0]["version_id"], "sequence": hits[0]["sequence"],
		}
		if outcome == "forged" {
			ref["sequence"] = 2
		}
		answer, err := json.Marshal(map[string]any{
			"status": "answered", "answer": restartAnswer, "citations": []any{ref},
		})
		if err != nil {
			t.Fatal("encode document answer fixture failed")
		}
		f.replies = append(f.replies, string(answer))
	default:
		t.Fatal("unknown document answer fixture outcome")
	}
}
