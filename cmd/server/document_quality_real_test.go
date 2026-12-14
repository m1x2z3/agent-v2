package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/document"

	"github.com/jackc/pgx/v5"
)

// 只在显式开启后读取真实配置。Fake 入口不能经过此函数或继承真实凭据。
func TestRealDocumentAnswerQuality(t *testing.T) {
	if os.Getenv("DOCUMENT_QUALITY_REAL_TEST") != "1" {
		t.Skip("DOCUMENT_QUALITY_REAL_TEST is not enabled; real quality collection not run")
	}
	data := qualityDatasetFixture(t)
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" || validateRestartDSN(dsn) != nil {
		t.Fatal("real quality collection requires an explicit loopback DATABASE_TEST_URL")
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal("resolve quality repository failed")
	}
	t.Chdir(repo)
	t.Setenv("DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil || strings.TrimSpace(cfg.LLM.APIKey) == "" {
		t.Fatal("real quality model configuration is unavailable (details withheld)")
	}
	// 已确认供应商和本机端点，配置意外改变时先停止，不向任意地址发送真实密钥。
	if cfg.LLM.BaseURL != "https://api.deepseek.com/v1" || cfg.LLM.Model != "deepseek-chat" ||
		cfg.Embedding.BaseURL != "http://127.0.0.1:11434" ||
		cfg.Embedding.Model != "bge-m3:latest" || cfg.Embedding.Digest != qualityEmbeddingDigest ||
		cfg.Embedding.Dimensions != 1024 {
		t.Fatal("real quality configuration differs from confirmed providers")
	}
	root, path, err := newQualityArtifact(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if root.Close() != nil {
			t.Error("close real quality artifact failed")
		}
	})
	if saveQualityResults(root, newQualityResults(data, "real")) != nil {
		t.Fatal("save real quality initial manifest failed")
	}
	t.Logf("artifact=%s; origin=real; rounds=3 rows=90", filepath.Base(path))
	ctx, cancel := context.WithTimeout(t.Context(), 119*time.Minute)
	defer cancel()
	metadata := qualityRealMetadata(t, repo, cfg)
	if saveQualityArtifact(root, "metadata.json", metadata) != nil {
		t.Fatal("save real quality metadata failed")
	}
	// 老助手按 cmd/server 当前目录构建；加载配置后恢复，子进程仍在无 .env 临时目录运行。
	t.Chdir(filepath.Join(repo, "cmd/server"))
	var children []*restartProcess
	var schema string
	t.Cleanup(func() {
		if schema == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Error("verify real quality cleanup connection failed")
			return
		}
		var exists bool
		if conn.QueryRow(ctx, "select exists(select 1 from pg_namespace where nspname=$1)", schema).Scan(&exists) != nil || exists {
			t.Error("real quality schema cleanup failed")
		}
		if conn.Close(ctx) != nil {
			t.Error("close real quality cleanup connection failed")
		}
	})
	fixtures, observer, isolatedDSN := restartDatabase(t, dsn, &children)
	parsed, _ := url.Parse(isolatedDSN)
	schema = parsed.Query().Get("search_path")
	var postgres, vector string
	if observer.QueryRow(ctx, "show server_version").Scan(&postgres) != nil ||
		observer.QueryRow(ctx, `select e.extversion from pg_extension e join pg_namespace n on n.oid=e.extnamespace
			where e.extname='vector' and n.nspname='public'`).Scan(&vector) != nil || vector != "0.8.7" {
		t.Fatal("real quality PostgreSQL/pgvector verification failed")
	}
	metadata["postgres"], metadata["pgvector"] = postgres, vector
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(client.CloseIdleConnections)
	response, err := client.Get(cfg.Embedding.BaseURL + "/api/version")
	if err != nil {
		t.Fatal("real quality Ollama is unavailable")
	}
	var ollama struct {
		Version string `json:"version"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&ollama)
	closeErr := response.Body.Close()
	if response.StatusCode != 200 || decodeErr != nil || closeErr != nil || ollama.Version == "" {
		t.Fatal("real quality Ollama metadata invalid")
	}
	metadata["ollama"] = ollama.Version
	relay := &qualityRealDialogue{
		client: &http.Client{Timeout: cfg.LLM.Timeout, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		key: cfg.LLM.APIKey,
	}
	t.Cleanup(relay.client.CloseIdleConnections)
	gateway := httptest.NewServer(relay)
	t.Cleanup(gateway.Close)
	binary := buildRestartServer(t)
	// MCP 仅接收检索配置，不传递对话模型密钥；真实模型开关沿用原入口。
	mcp := startMCPTestProcess(t, buildMCPRestartServer(t), isolatedDSN, "",
		qualityModelAccess(t, data),
		"EMBEDDING_BASE_URL="+cfg.Embedding.BaseURL, "EMBEDDING_MODEL="+cfg.Embedding.Model,
		"EMBEDDING_MODEL_DIGEST="+cfg.Embedding.Digest, "EMBEDDING_DIMENSIONS=1024",
		"EMBEDDING_TIMEOUT="+cfg.Embedding.Timeout.String(), "DOCUMENT_SEARCH_TIMEOUT="+cfg.DocumentSearchTimeout.String(),
		"DATABASE_TIMEOUT="+cfg.Database.Timeout.String())
	process := startRestartServer(t, &children, binary, isolatedDSN, gateway.URL, cfg.LLM.APIKey, cfg.LLM.Model,
		"MCP_ADDR="+mcp.addr, "MCP_CALL_TIMEOUT=5m", "DATABASE_TIMEOUT="+cfg.Database.Timeout.String(),
		"LLM_TIMEOUT="+cfg.LLM.Timeout.String(), "AGENT_REQUEST_TIMEOUT="+cfg.AgentRequestTimeout.String())
	importer, err := document.NewImporter(fixtures, cfg.Embedding, cfg.DocumentImportTimeout)
	if err != nil {
		t.Fatal("construct real quality importer failed")
	}
	for _, doc := range data.Manifest.Documents {
		result, err := importer.Import(ctx, "local", doc.ID, data.Sources[doc.ID], doc.Format)
		if err != nil || result.VersionID != doc.VersionID || result.ChunkCount != len(doc.Chunks) {
			t.Fatal("real quality import failed (details withheld)")
		}
	}
	searcher, err := document.NewSearcher(fixtures, cfg.Embedding, cfg.DocumentSearchTimeout)
	if err != nil {
		t.Fatal("construct real quality searcher failed")
	}
	if saveQualityArtifact(root, "metadata.json", metadata) != nil {
		t.Fatal("save real quality environment metadata failed")
	}
	api := newAuthorizedRestartAPI(t, process.url, fixtures)
	api.client.Timeout = cfg.AgentRequestTimeout + 5*time.Second
	api.client.Transport.(*http.Transport).DisableKeepAlives = true
	results, collectErr := collectDocumentQuality(ctx, data, searcher, api, root, "real")
	process.stop(t)
	relay.mu.Lock()
	calls, invalid := relay.calls, relay.invalid
	sensitive := append([]string(nil), relay.sensitive...)
	relay.mu.Unlock()
	metadata["finished_at"], metadata["dialogue_calls"] = time.Now().UTC().Format(time.RFC3339), calls
	if invalid || calls > 180 {
		results.Blockers = append(results.Blockers, "snapshot")
	}
	sensitive = append(sensitive, cfg.LLM.APIKey, dsn, isolatedDSN, "document-quality")
	for _, c := range data.Cases {
		sensitive = append(sensitive, c.Question)
	}
	for _, source := range data.Sources {
		sensitive = append(sensitive, source)
	}
	for _, row := range results.Rows {
		sensitive = append(sensitive, row.Answer)
		for _, e := range row.Evidence {
			sensitive = append(sensitive, e.Content)
		}
	}
	keyRows, err := observer.Query(ctx, "select idempotency_key from agent_runs")
	if err != nil {
		results.Blockers = append(results.Blockers, "redaction")
	} else {
		for keyRows.Next() {
			var key string
			if keyRows.Scan(&key) != nil {
				results.Blockers = append(results.Blockers, "redaction")
				break
			}
			sensitive = append(sensitive, key)
		}
		keyRows.Close()
		if keyRows.Err() != nil {
			results.Blockers = append(results.Blockers, "redaction")
		}
	}
	logs, overflow := process.logs.snapshot()
	if overflow || !bytes.Contains(logs, []byte(`"msg":"http server stopped"`)) || restartLogSafety(logs, sensitive) != nil {
		results.Blockers = append(results.Blockers, "redaction")
	}
	var runs, conversations, keys int
	if observer.QueryRow(ctx, `select count(*), count(distinct conversation_id), count(distinct idempotency_key) from agent_runs`).
		Scan(&runs, &conversations, &keys) != nil || runs != conversations || runs != keys {
		results.Blockers = append(results.Blockers, "isolation")
	}
	results.IntegrityChecked = len(results.Blockers) == 0
	if saveQualityResults(root, results) != nil || saveQualityArtifact(root, "metadata.json", metadata) != nil {
		t.Fatal("save final real quality artifacts failed")
	}
	t.Logf("rows=%d dialogue_calls=%d blockers=%d; collection only, semantic review pending", len(results.Rows), calls, len(results.Blockers))
	if collectErr != nil || len(results.Blockers) != 0 {
		t.Fatal("real quality collection contains failures; restricted artifacts retained")
	}
}

// 仅转发到已确认的 DeepSeek，不合成回答、不重试；请求/输出仅在内存用于日志泄露检查。
type qualityRealDialogue struct {
	mu        sync.Mutex
	client    *http.Client
	key       string
	calls     int
	invalid   bool
	sensitive []string
}

func (g *qualityRealDialogue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	g.mu.Lock()
	g.calls++
	valid := err == nil && len(raw) <= 1<<20 && r.Method == http.MethodPost &&
		r.URL.Path == "/v1/chat/completions" && r.URL.RawQuery == "" &&
		r.Header.Get("Authorization") == "Bearer "+g.key && g.calls <= 180
	if !valid {
		g.invalid = true
	}
	g.sensitive = append(g.sensitive, string(raw))
	var requestBody struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &requestBody) == nil {
		for _, message := range requestBody.Messages {
			g.sensitive = append(g.sensitive, message.Content)
		}
	}
	g.mu.Unlock()
	if !valid {
		w.WriteHeader(502)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://api.deepseek.com/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		w.WriteHeader(502)
		return
	}
	request.Header.Set("Authorization", "Bearer "+g.key)
	request.Header.Set("Content-Type", "application/json")
	response, err := g.client.Do(request)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	payload, readErr := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil || len(payload) > 2<<20 {
		w.WriteHeader(502)
		return
	}
	g.mu.Lock()
	g.sensitive = append(g.sensitive, string(payload))
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(payload, &body) == nil {
		for _, choice := range body.Choices {
			g.sensitive = append(g.sensitive, choice.Message.Content)
		}
	}
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	if _, err := w.Write(payload); err != nil && r.Context().Err() == nil {
		g.mu.Lock()
		g.invalid = true
		g.mu.Unlock()
	}
}

func qualityRealMetadata(t *testing.T, repo string, cfg config.Config) map[string]any {
	t.Helper()
	commit, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal("read quality code revision failed")
	}
	files := make(map[string]string)
	for _, dir := range []string{"internal", "cmd/server"} {
		err := filepath.WalkDir(filepath.Join(repo, dir), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(repo, path)
			if err != nil {
				return err
			}
			files[relative] = qualitySHA(raw)
			return nil
		})
		if err != nil {
			t.Fatal("hash quality source tree failed")
		}
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		raw, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil {
			t.Fatal("hash quality dependency manifest failed")
		}
		files[name] = qualitySHA(raw)
	}
	return map[string]any{
		"started_at": time.Now().UTC().Format(time.RFC3339), "code_commit": strings.TrimSpace(string(commit)),
		"source_sha256": files, "prompt_sha256": files["internal/agent/prompts.go"],
		"go": runtime.Version(), "provider": "deepseek", "model": cfg.LLM.Model,
		"model_limitation": "provider alias does not pin underlying model version",
		"dataset":          qualityDatasetVersion, "annotation": qualityAnnotation,
		"manifest_sha256": qualityManifestSHA, "cases_sha256": qualityCasesSHA,
		"embedding": cfg.Embedding.Model, "embedding_digest": cfg.Embedding.Digest, "dimensions": 1024,
		"rounds": 3, "rows": 90, "llm_timeout": cfg.LLM.Timeout.String(),
		"embedding_timeout": cfg.Embedding.Timeout.String(), "search_timeout": cfg.DocumentSearchTimeout.String(),
		"import_timeout": cfg.DocumentImportTimeout.String(), "request_timeout": cfg.AgentRequestTimeout.String(),
		"database_timeout": cfg.Database.Timeout.String(), "fixture_database_timeout": "5s",
	}
}
