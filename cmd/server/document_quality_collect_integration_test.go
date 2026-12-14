package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/document"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

// 真实服务与 PostgreSQL、Fake 对话与向量：验证采集，不宣称真实模型质量。
func TestIntegrationDocumentQualityCollection(t *testing.T) {
	data := qualityDatasetFixture(t) // 冻结题集必须在任何外部 I/O 前校验。
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("DATABASE_TEST_URL is not set; quality collection process/PostgreSQL verification not run")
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
	binary := buildRestartServer(t)
	for _, inject := range []bool{false, true} {
		name := "complete"
		if inject {
			name = "failures_continue"
		}
		t.Run(name, func(t *testing.T) {
			runQualityCollectionRegression(t, data, dsn, binary, inject)
		})
	}
}

func runQualityCollectionRegression(t *testing.T, data qualityDataset, dsn, binary string, inject bool) {
	t.Helper()
	// 在连接数据库、启动进程、导入资料之前保存固定清单。环境准备失败也有记录，
	// 但它仍是不完整采集，不能作为已执行或质量通过的证据。
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal("resolve quality repository failed")
	}
	root, path, err := newQualityArtifact(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error("close quality artifact directory failed")
		}
	})
	if saveQualityResults(root, newQualityResults(data, "fake")) != nil {
		t.Fatal("save quality unexecuted manifest failed")
	}
	var children []*restartProcess
	var isolatedSchema string
	// 先注册此检查，使其在原有助手停止进程、关闭连接、删除 schema 之后执行。
	t.Cleanup(func() {
		if isolatedSchema == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Error("verify quality schema cleanup connection failed")
			return
		}
		var exists bool
		if err := conn.QueryRow(ctx, "select exists(select 1 from pg_namespace where nspname=$1)", isolatedSchema).Scan(&exists); err != nil || exists {
			t.Error("quality isolated schema was not removed")
		}
		if err := conn.Close(ctx); err != nil {
			t.Error("close quality cleanup verification connection failed")
		}
	})
	fixtures, observer, isolatedDSN := restartDatabase(t, dsn, &children)
	parsed, _ := url.Parse(isolatedDSN)
	isolatedSchema = parsed.Query().Get("search_path")
	upstream := newQualityFake(data, inject)
	// 旧版本及外租户使用同一向量空间但不同来源身份，错误地参与检索会被冻结契约拦截。
	for _, text := range []string{"private-quality-old-content", "private-quality-foreign-content"} {
		vector := make([]float32, 1024)
		vector[0] = 1
		upstream.vectors[text] = vector
	}
	fake := httptest.NewServer(upstream)
	t.Cleanup(fake.Close)
	cfg := agentBuildConfig(fake.URL).Embedding
	cfg.Timeout = 5 * time.Second
	environment := []string{
		qualityModelAccess(t, data),
		"EMBEDDING_BASE_URL=" + fake.URL, "EMBEDDING_MODEL=" + cfg.Model,
		"EMBEDDING_MODEL_DIGEST=" + cfg.Digest, "EMBEDDING_DIMENSIONS=1024",
		"EMBEDDING_TIMEOUT=5s", "DOCUMENT_SEARCH_TIMEOUT=5s",
	}
	mcpBinary := buildMCPRestartServer(t)
	mcp := startMCPTestProcess(t, mcpBinary, isolatedDSN, "", environment...)
	process := startRestartServer(t, &children, binary, isolatedDSN, fake.URL, restartKey, restartModel,
		append(environment, "MCP_ADDR="+mcp.addr)...)
	api := newAuthorizedRestartAPI(t, process.url, fixtures)
	// 新连接避免客户端因失效的复用连接进行透明重试；采集不重试付费执行。
	api.client.Transport.(*http.Transport).DisableKeepAlives = true
	importer, err := document.NewImporter(fixtures, cfg, time.Minute)
	if err != nil {
		t.Fatal("construct quality importer failed")
	}
	for _, item := range []struct{ tenant, text string }{
		{"local", "private-quality-old-content"}, {"foreign", "private-quality-foreign-content"},
	} {
		if _, err := importer.Import(t.Context(), item.tenant, "startup", item.text, document.FormatMarkdown); err != nil {
			t.Fatal("import quality isolation fixture failed")
		}
	}
	for _, doc := range data.Manifest.Documents {
		published, err := importer.Import(t.Context(), "local", doc.ID, data.Sources[doc.ID], doc.Format)
		if err != nil || published.VersionID != doc.VersionID || published.ChunkCount != len(doc.Chunks) {
			t.Fatal("import frozen quality document failed")
		}
	}
	documentsBefore := documentAgentTables(restartDBSnapshot(t, observer))
	searcher, err := document.NewSearcher(fixtures, cfg, 5*time.Second)
	if err != nil {
		t.Fatal("construct quality searcher failed")
	}
	results, collectErr := collectDocumentQuality(t.Context(), data, searcher, api, root, "fake")
	if inject {
		if !errors.Is(collectErr, errQualityCollection) {
			t.Fatal("injected execution failures must fail collection")
		}
	} else if collectErr != nil {
		t.Fatal(collectErr)
	}
	if blockers, err := validateQualityResults(data, results); err != nil || blockers != 0 {
		t.Fatal("collected result contract differs")
	}
	qualityCheckCollectedRows(t, data, results, inject)
	sensitive := upstream.assertComplete(t, 8)
	// 每次执行独立会话和幂等键，失败 Run 只留下用户消息，不污染下一题。
	var conversations, runs, keys, messages, tools int
	if err := observer.QueryRow(t.Context(), `select
		(select count(*) from conversations),
		(select count(*) from agent_runs),
		(select count(distinct idempotency_key) from agent_runs),
		(select count(*) from messages),
		(select count(*) from tool_calls)`).Scan(&conversations, &runs, &keys, &messages, &tools); err != nil {
		t.Fatal("query quality execution counts failed")
	}
	wantMessages, wantTools := 180, 90
	if inject {
		wantMessages, wantTools = 177, 87
	}
	if conversations != 90 || runs != 90 || keys != 90 || messages != wantMessages || tools != wantTools {
		t.Fatal("quality execution counts or isolation differ")
	}
	var shared bool
	if err := observer.QueryRow(t.Context(), `select exists(
		select 1 from agent_runs group by conversation_id having count(*) <> 1
	)`).Scan(&shared); err != nil || shared {
		t.Fatal("quality rows reused a conversation")
	}
	// 独立读取逐题用户消息和结果，既核对问题次序，也证明不是 Fake 绕过生产存储。
	rows, err := observer.Query(t.Context(), `select r.id, r.conversation_id, m.content, r.status, r.idempotency_key
		from agent_runs r join messages m
		on (m.tenant_id,m.conversation_id,m.id) = (r.tenant_id,r.conversation_id,r.user_message_id)
		order by r.created_at, r.id`)
	if err != nil {
		t.Fatal("query quality runs failed")
	}
	for i := 0; rows.Next(); i++ {
		var runID, conversationID, question, status, key string
		if rows.Scan(&runID, &conversationID, &question, &status, &key) != nil || i >= len(results.Rows) ||
			question != data.Cases[i%30].Question {
			rows.Close()
			t.Fatal("quality request order or original question differs")
		}
		sensitive = append(sensitive, key)
		stored, err := fixtures.GetRunResult(t.Context(), "local", "user-1", runID)
		if err != nil || stored.Run.ConversationID != conversationID ||
			(status == "succeeded") != (results.Rows[i].Outcome != "failed") {
			rows.Close()
			t.Fatal("quality stored result differs")
		}
		if _, err := fixtures.GetRunResult(t.Context(), "foreign", "user-1", runID); !errors.Is(err, store.ErrRunNotFound) {
			rows.Close()
			t.Fatal("quality foreign tenant could read a local run")
		}
	}
	rows.Close()
	if rows.Err() != nil {
		t.Fatal("read quality runs failed")
	}
	restartEqual(t, "quality collection leaves corpus intact",
		documentAgentTables(restartDBSnapshot(t, observer)), documentsBefore)
	if !inject {
		// 第一题完成后，在第二题的原问题向量请求中取消。必须保存第一题，
		// 第二题检索记取消、Agent 未执行，剩下 88 项仍为 not_run。
		cancelRoot, _, err := newQualityArtifact(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cancelRoot.Close() != nil {
				t.Error("close cancelled artifact failed")
			}
		}()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		upstream.mu.Lock()
		before := upstream.counts
		upstream.cancel = cancel
		upstream.mu.Unlock()
		partial, err := collectDocumentQuality(ctx, data, searcher, api, cancelRoot, "fake")
		if !errors.Is(err, errQualityCollection) || partial.Rows[0].Outcome != "answered" ||
			partial.Rows[1].SearchError != "cancelled" || partial.Rows[1].Outcome != "not_run" {
			t.Fatal("mid-collection cancellation lost progress")
		}
		for _, row := range partial.Rows[2:] {
			if row.Outcome != "not_run" || row.SearchStatus != "not_run" {
				t.Fatal("collection continued after cancellation")
			}
		}
		raw, err := cancelRoot.ReadFile("results.json")
		var saved qualityResults
		if err != nil || decodeQualityJSON(raw, &saved) != nil || !reflect.DeepEqual(saved, partial) {
			t.Fatal("mid-collection cancellation artifact differs")
		}
		upstream.mu.Lock()
		counts, invalid := upstream.counts, upstream.invalid
		sensitive = append(sensitive, upstream.sensitive...)
		upstream.mu.Unlock()
		if invalid || counts != before.plus(2, 3, 3) {
			t.Fatal("cancelled collection retried or made extra calls")
		}
		// 将取消前新增执行的幂等键也纳入日志脱敏检查。
		keyRows, err := observer.Query(t.Context(), "select idempotency_key from agent_runs")
		if err != nil {
			t.Fatal("read cancellation audit keys failed")
		}
		for keyRows.Next() {
			var key string
			if keyRows.Scan(&key) != nil {
				keyRows.Close()
				t.Fatal("decode cancellation audit key failed")
			}
			sensitive = append(sensitive, key)
		}
		keyRows.Close()
		if keyRows.Err() != nil {
			t.Fatal("read cancellation audit keys failed")
		}
	}
	process.stop(t)
	logs, overflow := process.logs.snapshot()
	sensitive = append(sensitive, restartKey, dsn, isolatedDSN, "document-quality",
		"private-quality-old-content", "private-quality-foreign-content",
		"private-quality-provider-error", "private-quality-embedding-error", "private-quality-summary")
	base, _ := url.Parse(dsn)
	if password, ok := base.User.Password(); ok && password != "" {
		sensitive = append(sensitive, password)
	}
	for _, source := range data.Sources {
		sensitive = append(sensitive, source)
	}
	for _, row := range results.Rows {
		sensitive = append(sensitive, row.Answer)
	}
	if overflow || !bytes.Contains(logs, []byte(`"msg":"http server stopped"`)) || restartLogSafety(logs, sensitive) != nil {
		t.Fatal("quality logs missing shutdown evidence or leaked sensitive data")
	}
	// 至此才确认确定性完整性检查。失败行仍保留，采集错误不会被这个标记抹掉。
	results.IntegrityChecked = true
	if err := saveQualityResults(root, results); err != nil {
		t.Fatal(err)
	}
	raw, err := root.ReadFile("results.json")
	var saved qualityResults
	if err != nil || decodeQualityJSON(raw, &saved) != nil || !reflect.DeepEqual(saved, results) {
		t.Fatal("quality persisted artifact differs")
	}
	info, err := os.Stat(filepath.Join(path, "results.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("quality artifact file permissions differ")
	}
	info, err = os.Stat(path)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("quality artifact directory permissions differ")
	}
	if bytes.Contains(raw, []byte(restartKey)) || bytes.Contains(raw, []byte(isolatedDSN)) ||
		bytes.Contains(raw, []byte("private-quality-summary")) || bytes.Contains(raw, []byte("private-quality-provider-error")) {
		t.Fatal("quality artifact contains unnecessary sensitive data")
	}
	// 只为证明采集结果可以交给计分器，使用明确的模拟复核，不形成真实评分。
	if !inject {
		_, _, reviews := qualityScoringFixture(t)
		reviews.ResultsSHA = qualitySHA(raw)
		reviews.OwnerApproved = false
		summary, err := scoreDocumentQuality(data, raw, reviews)
		if err != nil || summary.Status != "simulation" {
			t.Fatal("collected Fake result could not be scored as simulation")
		}
		qualityAssertRatio(t, summary.Total.Citations, 117, 117)
		qualityAssertRatio(t, summary.Total.Recall5, 60, 60)
	}
	t.Logf("rows=90 injected_failures=%t; real process/PostgreSQL, Fake dialogue/Embedding; no semantic quality claim", inject)
}

func qualityCheckCollectedRows(t *testing.T, data qualityDataset, results qualityResults, inject bool) {
	t.Helper()
	for i, row := range results.Rows {
		c := data.Cases[i%30]
		if row.CaseID != c.ID || row.Round != i/30+1 {
			t.Fatal("quality result order differs")
		}
		if inject && c.ID == "q01" {
			if row.SearchStatus != "failed" || row.SearchError != "embedding" || len(row.Top5) != 0 {
				t.Fatal("quality independent search failure was not retained")
			}
		} else if row.SearchStatus != "completed" || len(row.Top5) != 5 {
			t.Fatal("quality independent Top-5 was not collected")
		}
		if inject && c.ID == "q02" {
			if row.Outcome != "failed" || row.Error != "provider" || row.Answer != "" || row.Usage != nil || len(row.Evidence) != 0 {
				t.Fatal("quality provider failure was not retained")
			}
			continue
		}
		if row.Outcome != c.Expect || len(row.Evidence) != 3 || row.Usage == nil ||
			*row.Usage != (qualityUsage{20, 10}) {
			t.Fatal("quality successful answer/refusal or usage differs")
		}
	}
}
