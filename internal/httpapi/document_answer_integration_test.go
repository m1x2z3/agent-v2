package httpapi

// 本文件执行真实 Handler -> Agent -> Searcher -> Store，数据库使用独立 schema，
// 对话和 Embedding 均为 HTTP Fake；不启动服务子进程、不调用真实模型。
import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

func documentHTTPDatabase(t *testing.T) (*store.Store, *pgx.Conn) {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if raw == "" {
		t.Skip("DATABASE_TEST_URL is not set; HTTP document mode PostgreSQL verification not run")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("test database must be a local PostgreSQL URL")
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	local := func(host string) bool {
		ip := net.ParseIP(host)
		return host == "localhost" || ip != nil && ip.IsLoopback()
	}
	if !local(u.Hostname()) || !local(cfg.Host) {
		t.Fatal("test database must be loopback")
	}
	for _, fallback := range cfg.Fallbacks {
		if !local(fallback.Host) {
			t.Fatal("test database fallback must be loopback")
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal("create schema name failed")
	}
	schema := "test_http_documents_" + hex.EncodeToString(random[:])
	cfg.RuntimeParams["search_path"] = schema
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probe, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect test database failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := probe.Close(ctx); err != nil {
			t.Error("close database probe failed")
		}
	})
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := probe.Exec(ctx, "create schema "+quoted); err != nil {
		t.Fatal("create isolated schema failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := probe.Exec(ctx, "drop schema "+quoted+" cascade"); err != nil {
			t.Error("drop isolated schema failed")
		}
	})
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	st, err := store.Open(ctx, store.Config{DSN: u.String(), Timeout: 5 * time.Second, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Exec(ctx, `insert into users(id,username,password_hash) values ('user-1','user-1','fixture-hash')`); err != nil {
		t.Fatal("insert HTTP document fixture user failed")
	}
	return st, probe
}

func documentHTTPSnapshot(t *testing.T, probe *pgx.Conn) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out []string
	for _, table := range []string{"conversations", "messages", "agent_runs", "tool_calls", "documents", "document_versions", "chunks", "schema_migrations"} {
		var rows string
		if err := probe.QueryRow(ctx, `select coalesce(jsonb_agg(to_jsonb(t) order by to_jsonb(t)::text),'[]'::jsonb)::text from `+
			pgx.Identifier{table}.Sanitize()+` t`).Scan(&rows); err != nil {
			t.Fatal("read HTTP document snapshot failed")
		}
		out = append(out, rows)
	}
	return out
}

type documentHTTPEmbedding struct {
	tags, embeds atomic.Int32
	status       atomic.Int32
	config       embedding.Config
}

func newDocumentHTTPEmbedding(t *testing.T) *documentHTTPEmbedding {
	t.Helper()
	f := &documentHTTPEmbedding{}
	const digest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			f.tags.Add(1)
			_, _ = io.WriteString(w, `{"models":[{"name":"bge-m3:latest","digest":"`+digest+`"}]}`)
		case "/api/embed":
			f.embeds.Add(1)
			if status := f.status.Load(); status != 0 {
				w.WriteHeader(int(status))
				_, _ = io.WriteString(w, "private-embedding-response")
				return
			}
			var body struct {
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			vectors := make([][]float32, len(body.Input))
			for i := range vectors {
				vectors[i] = make([]float32, 1024)
				vectors[i][0] = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "bge-m3:latest", "embeddings": vectors})
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(server.Close)
	f.config = embedding.Config{BaseURL: server.URL, Model: "bge-m3:latest", Digest: digest, Dimensions: 1024, Timeout: 5 * time.Second}
	return f
}

func newDocumentHTTPHandler(t *testing.T, st persistenceStore, search *store.Store, embed *documentHTTPEmbedding, replies ...string) (*Handler, *fakeModel, *lockedBuffer) {
	t.Helper()
	searcher := newTestSearcher(t, search, embed.config, 5*time.Second)
	model, client := newFakeModel(t, replies...)
	model.withUsage = true
	runner, err := agent.New(t.Context(), client, testToolExecutor(searcher))
	if err != nil {
		t.Fatal(err)
	}
	logger, logs := capturedLogger()
	h, err := newComponentHandler(runner, st, logger, handlerTestConfig(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return h, model, logs
}

func documentHTTPImport(t *testing.T, st *store.Store, embed *documentHTTPEmbedding, source string) store.DocumentPublishResult {
	t.Helper()
	importer, err := document.NewImporter(st, embed.config, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	result, err := importer.Import(t.Context(), "local", "guide", source, document.FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	// 模型外发必须精确批准本次发布版本；测试用环境注入同一版本。
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST",
		fmt.Sprintf(`[{"tenant_id":"local","document_id":"guide","version_id":%q}]`, result.VersionID))
	return result
}

const documentHTTPAnalysis = `{"summary":"private-summary","search_query":"private-query"}`
const documentHTTPBody = `{"question":"private-question","mode":"documents"}`

func TestIntegrationHTTPDocumentResults(t *testing.T) {
	for _, kind := range []string{"answered", "no_results", "insufficient_evidence"} {
		t.Run(kind, func(t *testing.T) {
			st, probe := documentHTTPDatabase(t)
			embed := newDocumentHTTPEmbedding(t)
			var want documentAnswerResponse
			answer := "未检索到可用于回答该问题的文档片段。"
			replies := []string{documentHTTPAnalysis}
			modelCalls := 1
			if kind != "no_results" {
				source := "# private-title\nprivate-content \"quoted\""
				published := documentHTTPImport(t, st, embed, source)
				chunks, err := document.Split(source, document.FormatMarkdown)
				if err != nil || len(chunks) != 1 {
					t.Fatal("fixture should produce one chunk")
				}
				c := chunks[0]
				want = documentAnswerResponse{Status: "answered", Citations: []documentCitationResponse{{
					DocumentID: "guide", VersionID: published.VersionID, Sequence: c.Sequence,
					HeadingPath: c.HeadingPath, StartByte: c.StartByte, EndByte: c.EndByte, StartLine: c.StartLine, EndLine: c.EndLine,
				}}}
				answer = "private-answer"
				replies = append(replies, fmt.Sprintf(`{"status":"answered","answer":"  private-answer  ","citations":[{"document_id":"guide","version_id":%q,"sequence":1}]}`, published.VersionID))
				modelCalls = 2
			}
			if kind != "answered" {
				want = documentAnswerResponse{Status: "refused", Reason: kind, Citations: []documentCitationResponse{}}
				if kind == "insufficient_evidence" {
					answer = "当前检索到的文档证据不足，无法可靠回答该问题。"
					replies[1] = `{"status":"insufficient_evidence","answer":"","citations":[]}`
				}
			}
			// 临时请求不写任何表，成功元数据只比旧响应增加两个字段。
			h, model, logs := newDocumentHTTPHandler(t, st, st, embed, replies...)
			before := documentHTTPSnapshot(t, probe)
			tags, embeds := embed.tags.Load(), embed.embeds.Load()
			transient := postRun(t, h, agentPath, "", documentHTTPBody)
			var direct agentResponse
			decode(t, transient, &direct)
			var directFields map[string]json.RawMessage
			decode(t, transient, &directFields)
			if transient.Code != 200 || len(directFields) != 6 || direct.Mode != "documents" ||
				!reflect.DeepEqual(direct.DocumentAnswer, &want) || strings.TrimSpace(direct.Answer) != answer ||
				len(direct.ToolCalls) != 1 || model.callCount() != modelCalls ||
				embed.tags.Load() != tags+1 || embed.embeds.Load() != embeds+1 {
				t.Fatalf("transient document result mismatch: status=%d calls=%d", transient.Code, model.callCount())
			}
			if !reflect.DeepEqual(before, documentHTTPSnapshot(t, probe)) || strings.Contains(logs.String(), "private-") {
				t.Fatal("transient request wrote data or leaked sensitive content")
			}
			if _, err := st.CreateConversation(t.Context(), store.CreateConversationParams{TenantID: "local", UserID: "user-1", ID: "conv_1"}); err != nil {
				t.Fatal(err)
			}
			h, model, logs = newDocumentHTTPHandler(t, st, st, embed, replies...)
			created := postRun(t, h, "/conversations/conv_1/runs", "private-idem", documentHTTPBody)
			var first runResponse
			decode(t, created, &first)
			if created.Code != 201 || !first.Created || first.Status != "succeeded" || first.Mode != "documents" ||
				first.Answer != answer || !reflect.DeepEqual(first.DocumentAnswer, &want) ||
				first.TokenUsage == nil || first.TokenUsage.TotalTokens != int64(15*modelCalls) ||
				model.callCount() != modelCalls {
				t.Fatalf("created document result mismatch: status=%d", created.Code)
			}
			saved, err := st.GetRunResult(t.Context(), "local", "user-1", first.RunID)
			if err != nil || !reflect.DeepEqual(documentAnswerFromStore(saved.Run.DocumentAnswer), &want) ||
				saved.Answer != first.Answer || len(saved.ToolCalls) != 1 {
				t.Fatalf("persisted document result mismatch: %v", err)
			}
			// 成功脚本已经耗尽；更新当前文档后，重放/GET 仍必须返回原快照且零外部调用。
			documentHTTPImport(t, st, embed, "# private-new-title\nprivate-new-content")
			before = documentHTTPSnapshot(t, probe)
			tags, embeds = embed.tags.Load(), embed.embeds.Load()
			var expected map[string]any
			decode(t, created, &expected)
			expected["created"] = false
			for _, rec := range []*httptest.ResponseRecorder{
				postRun(t, h, "/conversations/conv_1/runs", "private-idem", documentHTTPBody),
				getQuery(h, "/runs/"+first.RunID),
			} {
				// 工具 RawMessage 经 JSONB 读回会增加空白，必须比较 JSON 值，
				// 不能把等价编码误判为引用快照变化。
				var got map[string]any
				decode(t, rec, &got)
				expected["request_id"] = got["request_id"]
				if rec.Code != 200 || got["request_id"] == first.RequestID || !reflect.DeepEqual(got, expected) {
					t.Fatal("replay or GET changed persisted answer/citation snapshot")
				}
			}
			conflict := postRun(t, h, "/conversations/conv_1/runs", "private-idem", `{"question":"private-question","mode":"auto"}`)
			if conflict.Code != http.StatusConflict {
				t.Fatal("same key with changed mode did not conflict")
			}
			requireErrorCode(t, conflict, codeIdempotencyConflict)
			if !reflect.DeepEqual(before, documentHTTPSnapshot(t, probe)) ||
				model.callCount() != modelCalls || embed.tags.Load() != tags || embed.embeds.Load() != embeds {
				t.Fatal("query/replay/mode conflict wrote data or called models")
			}
			// 无对话 Key 的装配对应 nil Agent：详情可读，执行类 POST 仍 503，包括重放。
			h.agent = nil
			if got := getQuery(h, "/runs/"+first.RunID); got.Code != 200 {
				t.Fatal("document snapshot query requires a model")
			}
			replayWithoutModel := postRun(t, h, "/conversations/conv_1/runs", "private-idem", documentHTTPBody)
			if replayWithoutModel.Code != 503 {
				t.Fatal("execution without model no longer returns 503")
			}
			if !reflect.DeepEqual(before, documentHTTPSnapshot(t, probe)) ||
				model.callCount() != modelCalls || embed.tags.Load() != tags || embed.embeds.Load() != embeds ||
				strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), testAPIKey) {
				t.Fatal("read-only/model configuration boundary or log protection failed")
			}
			// 列表不因新增详情字段扩展，消息仍是原始正文。
			recent := getQuery(h, "/conversations/conv_1/runs")
			var list runsResponse
			decode(t, recent, &list)
			if recent.Code != 200 || len(list.Runs) != 1 || list.Runs[0].RunID != first.RunID ||
				strings.Contains(recent.Body.String(), `"document_answer"`) || strings.Contains(recent.Body.String(), `"mode"`) {
				t.Fatal("recent Run list contract changed")
			}
			messages := getQuery(h, "/conversations/conv_1/messages")
			var page messagesResponse
			decode(t, messages, &page)
			if messages.Code != 200 || len(page.Messages) != 2 || page.Messages[1].Content != first.Answer {
				t.Fatal("document mode changed message storage or list contract")
			}

			// 真实损坏对象可通过 jsonb 的对象约束，但必须在 Store 读取校验后映射成安全错误。
			if _, err := probe.Exec(t.Context(), `update agent_runs set document_answer='{}' where id=$1`, first.RunID); err != nil {
				t.Fatal("inject corrupt snapshot failed")
			}
			corruptQuery := getQuery(h, "/runs/"+first.RunID)
			if corruptQuery.Code != 500 {
				t.Fatal("corrupt persisted snapshot was silently omitted")
			}
			requireErrorCode(t, corruptQuery, codeInternalError)
			h, unused, corruptLogs := newDocumentHTTPHandler(t, st, st, embed)
			corruptReplay := postRun(t, h, "/conversations/conv_1/runs", "private-idem", documentHTTPBody)
			if corruptReplay.Code != 500 || unused.callCount() != 0 || embed.embeds.Load() != embeds {
				t.Fatal("corrupt snapshot replay succeeded or re-executed")
			}
			requireErrorCode(t, corruptReplay, codeRunPersistenceFailed)
			if strings.Contains(corruptQuery.Body.String()+corruptReplay.Body.String()+corruptLogs.String(), "private-") {
				t.Fatal("corrupt snapshot leaked private data")
			}
		})
	}
}

func TestIntegrationHTTPDocumentFailures(t *testing.T) {
	st, probe := documentHTTPDatabase(t)
	embed := newDocumentHTTPEmbedding(t)
	published := documentHTTPImport(t, st, embed, "# private-title\nprivate-content")
	if _, err := st.CreateConversation(t.Context(), store.CreateConversationParams{TenantID: "local", UserID: "user-1", ID: "conv_1"}); err != nil {
		t.Fatal(err)
	}
	validAnswer := fmt.Sprintf(`{"status":"answered","answer":"private-answer","citations":[{"document_id":"guide","version_id":%q,"sequence":1}]}`, published.VersionID)
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		for _, tc := range []struct {
			name, reply, stage, op string
			embeddingStatus        int
			dialogueStatus         int
			status                 int
			code                   string
		}{
			{"foreign citation", strings.Replace(validAnswer, `"guide"`, `"foreign"`, 1), "answer", "validate", 0, 200, 502, codeAgentFailed},
			{"invalid answer json", "private-invalid-json", "answer", "decode", 0, 200, 502, codeAgentFailed},
			{"answer rate limit", "", "answer", "model", 0, 429, 429, codeRateLimited},
			{"answer timeout", "", "answer", "model", 0, 408, 504, codeRequestTimeout},
			{"embedding rate limit", validAnswer, "tool", "execute", 429, 200, 502, codeAgentFailed},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				embed.status.Store(int32(tc.embeddingStatus))
				defer embed.status.Store(0)
				h, model, logs := newDocumentHTTPHandler(t, st, st, embed, documentHTTPAnalysis, tc.reply)
				model.statuses = []int{200, tc.dialogueStatus}
				before := documentHTTPSnapshot(t, probe)
				tags, embeds := embed.tags.Load(), embed.embeds.Load()
				rec := postRun(t, h, path, strings.ReplaceAll(path+tc.name, " ", "-"), documentHTTPBody)
				if rec.Code != tc.status {
					t.Fatalf("status=%d, want %d", rec.Code, tc.status)
				}
				requireErrorCode(t, rec, tc.code)
				wantCalls := 2
				if tc.embeddingStatus != 0 {
					wantCalls = 1
				}
				if model.callCount() != wantCalls || embed.tags.Load() != tags+1 || embed.embeds.Load() != embeds+1 {
					t.Fatal("failed document chain retried or continued")
				}
				var body map[string]json.RawMessage
				decode(t, rec, &body)
				if len(body) != 3 || body["error"] == nil || body["run_id"] == nil || body["request_id"] == nil {
					t.Fatal("failure leaked partial result or changed envelope")
				}
				after := documentHTTPSnapshot(t, probe)
				if path == agentPath {
					if !reflect.DeepEqual(before, after) {
						t.Fatal("failed transient request wrote data")
					}
				} else {
					var runID string
					if err := json.Unmarshal(body["run_id"], &runID); err != nil {
						t.Fatal(err)
					}
					result, err := st.GetRunResult(t.Context(), "local", "user-1", runID)
					if err != nil || result.Run.Mode != store.RunModeDocuments || result.Run.Status != store.RunStatusFailed ||
						result.Run.ErrorStage != tc.stage || result.Run.ErrorOp != tc.op ||
						result.Run.DocumentAnswer != nil || result.Answer != "" || len(result.ToolCalls) != 0 || result.Run.TokenUsage != nil {
						t.Fatalf("failed Run retained partial success or lost classification: %v", err)
					}
					if before[3] != after[3] || !reflect.DeepEqual(before[4:], after[4:]) {
						t.Fatal("failure wrote tools or modified documents")
					}
					replay := postRun(t, h, path, strings.ReplaceAll(path+tc.name, " ", "-"), documentHTTPBody)
					var snapshot runResponse
					decode(t, replay, &snapshot)
					if replay.Code != 200 || snapshot.Mode != "documents" || snapshot.Status != "failed" ||
						snapshot.DocumentAnswer != nil || model.callCount() != wantCalls ||
						embed.embeds.Load() != embeds+1 || !reflect.DeepEqual(after, documentHTTPSnapshot(t, probe)) {
						t.Fatal("failed replay re-executed or changed snapshot")
					}
				}
				if strings.Contains(rec.Body.String()+logs.String(), "private-") || strings.Contains(logs.String(), testAPIKey) {
					t.Fatal("error response or logs leaked sensitive data")
				}
			})
		}
	}
}

func TestIntegrationHTTPDocumentPersistenceFailure(t *testing.T) {
	st, probe := documentHTTPDatabase(t)
	embed := newDocumentHTTPEmbedding(t)
	if _, err := st.CreateConversation(t.Context(), store.CreateConversationParams{TenantID: "local", UserID: "user-1", ID: "conv_1"}); err != nil {
		t.Fatal(err)
	}
	// 在最后的终态 UPDATE 注入约束错误，不能用一次 FailRun 把不确定的收尾改写成失败。
	if _, err := probe.Exec(t.Context(), `alter table agent_runs add constraint test_no_success check(status <> 'succeeded')`); err != nil {
		t.Fatal("install persistence failure fixture failed")
	}
	h, model, logs := newDocumentHTTPHandler(t, st, st, embed, documentHTTPAnalysis)
	rec := postRun(t, h, "/conversations/conv_1/runs", "private-idem", documentHTTPBody)
	if rec.Code != 500 || model.callCount() != 1 {
		t.Fatal("persistence failure was hidden or retried")
	}
	requireErrorCode(t, rec, codeRunPersistenceFailed)
	var failure errorResponse
	decode(t, rec, &failure)
	result, err := st.GetRunResult(t.Context(), "local", "user-1", failure.RunID)
	if err != nil || result.Run.Status != store.RunStatusRunning || result.Run.DocumentAnswer != nil ||
		result.Answer != "" || len(result.ToolCalls) != 0 || result.Run.TokenUsage != nil {
		t.Fatalf("failed FinishRun left partial success or was automatically failed: %v", err)
	}
	var messages int
	if err := probe.QueryRow(t.Context(), "select count(*) from messages").Scan(&messages); err != nil || messages != 1 {
		t.Fatal("failed FinishRun left assistant message")
	}
	if strings.Contains(rec.Body.String()+logs.String(), "private-") {
		t.Fatal("persistence error leaked user data")
	}
}

func TestIntegrationHTTPDocumentConcurrentModes(t *testing.T) {
	st, _ := documentHTTPDatabase(t)
	embed := newDocumentHTTPEmbedding(t)
	h, model, logs := newDocumentHTTPHandler(t, st, st, embed)
	model.responder = func(body []byte) (int, string) {
		var request struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.Unmarshal(body, &request); err != nil || len(request.Messages) != 2 {
			return 400, ""
		}
		system, user := request.Messages[0].Content, request.Messages[1].Content
		switch {
		case strings.Contains(system, "文档问题分析器"):
			return 200, fmt.Sprintf(`{"summary":"private-summary","search_query":%q}`, user)
		case strings.Contains(system, "任务决策器"):
			return 200, `{"action":"answer"}`
		case strings.Contains(system, "任务分析器"):
			return 200, `{"summary":"private-summary"}`
		case strings.Contains(system, "回答助手"):
			return 200, fmt.Sprintf(`{"answer":%q}`, "private-answer:"+questionFrom(user))
		default:
			return 500, ""
		}
	}
	type response struct {
		index int
		rec   *httptest.ResponseRecorder
	}
	const count = 8
	done := make(chan response, count)
	for i := range count {
		go func() {
			mode := "auto"
			if i%2 == 0 {
				mode = "documents"
			}
			req := httptest.NewRequest(http.MethodPost, agentPath, strings.NewReader(fmt.Sprintf(
				`{"question":"private-question-%d","mode":%q}`, i, mode)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.serveWithIdentity(rec, req)
			done <- response{i, rec}
		}()
	}
	ids := make(map[string]bool)
	for range count {
		select {
		case result := <-done:
			var body agentResponse
			decode(t, result.rec, &body)
			if result.rec.Code != 200 || body.RunID == "" || ids[body.RunID] {
				t.Fatal("concurrent request failed or reused an ID")
			}
			ids[body.RunID] = true
			if result.index%2 == 0 {
				if body.Mode != "documents" || body.DocumentAnswer == nil ||
					body.DocumentAnswer.Reason != "no_results" || len(body.ToolCalls) != 1 {
					t.Fatal("document request used auto state")
				}
				var arguments struct{ Query string }
				if err := json.Unmarshal(body.ToolCalls[0].Arguments, &arguments); err != nil ||
					arguments.Query != fmt.Sprintf("private-question-%d", result.index) {
					t.Fatal("concurrent document requests shared a search query")
				}
			} else if body.Mode != "" || body.DocumentAnswer != nil || len(body.ToolCalls) != 0 ||
				body.Answer != fmt.Sprintf("private-answer:private-question-%d", result.index) {
				t.Fatal("auto request used document state")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent requests did not finish")
		}
	}
	if model.callCount() != 16 || embed.tags.Load() != 4 || embed.embeds.Load() != 4 ||
		len(logLines(t, logs)) != count || strings.Contains(logs.String(), "private-") {
		t.Fatal("concurrent mode calls/logs are not isolated")
	}
}
