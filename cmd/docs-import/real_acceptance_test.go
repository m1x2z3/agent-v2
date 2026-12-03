package main

// 显式开启的真实联合验收：新版本向量来自本机 Ollama，不使用向量 Fake。
// 普通测试仍使用确定性 Fake，不能把未开启本用例的 Skip 当成真实模型通过。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
)

func TestRealDocumentImportAcceptance(t *testing.T) {
	switch os.Getenv("DOCUMENT_IMPORT_REAL_TEST") {
	case "", "0":
		t.Skip("DOCUMENT_IMPORT_REAL_TEST=1 is required; real Ollama acceptance not run")
	case "1":
	default:
		t.Fatal("DOCUMENT_IMPORT_REAL_TEST must be 0 or 1")
	}
	if strings.TrimSpace(os.Getenv("DATABASE_TEST_URL")) == "" {
		t.Fatal("real acceptance requires DATABASE_TEST_URL")
	}
	const ollamaURL = "http://127.0.0.1:11434"
	checkRealModel(t, ollamaURL)
	db := testDatabase(t)
	binary := buildCLI(t)
	path := writeFixture(t, "acceptance.md", realSource(17))
	var pgVersion, extension string
	if err := db.probe.QueryRow(t.Context(), "show server_version").Scan(&pgVersion); err != nil {
		t.Fatal("read PostgreSQL version failed")
	}
	if err := db.probe.QueryRow(t.Context(), `select e.extversion || '/' || n.nspname
		from pg_extension e join pg_namespace n on n.oid=e.extnamespace where e.extname='vector'`).Scan(&extension); err != nil {
		t.Fatal("pgvector is not available")
	}
	if extension != "0.8.7/public" {
		t.Fatal("real acceptance requires pgvector 0.8.7/public")
	}
	t.Logf("PostgreSQL=%s pgvector=%s; isolated schema, real CLI processes", pgVersion, extension)

	// 该探针只拒绝并计数请求，不返回模型信息或向量，不能掩盖意外的模型依赖。
	var rejected atomic.Int32
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejected.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	invoke := func(upstream, status string, count int, failure string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-id", "real-acceptance", "-file", path)
		cmd.Dir = t.TempDir()
		cmd.Env = processEnv(db.dsn, upstream)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		start := time.Now()
		err := cmd.Run()
		assertSafe(t, out.String()+diag.String(), db.dsn, path, realSource(17), realSource(18))
		if failure != "" {
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 1 || out.Len() != 0 ||
				!strings.Contains(diag.String(), failure) {
				t.Fatalf("expected controlled CLI failure %s; exit/output did not match", failure)
			}
			t.Logf("expected failure=%s; no success output", failure)
			return ""
		}
		if err != nil || diag.Len() != 0 {
			t.Fatalf("real CLI failed: %v; diagnostic=%s", err, diag.String())
		}
		version := successSummary(t, out.String(), status)
		if !strings.HasSuffix(out.String(), fmt.Sprintf("chunks=%d\n", count)) {
			t.Fatal("real CLI reported an unexpected chunk count")
		}
		t.Logf("status=%s chunks=%d elapsed=%s; new CLI process", status, count, time.Since(start).Round(time.Millisecond))
		return version
	}

	first := invoke(ollamaURL, "created", 17, "")
	checkRealRows(t, db, realSource(17), first, 1, 1, 17)
	before := db.snapshot(t)
	if invoke(unavailable.URL, "unchanged", 17, "") != first || rejected.Load() != 0 ||
		!reflect.DeepEqual(before, db.snapshot(t)) {
		t.Fatal("restarted CLI replay contacted model or changed persisted rows")
	}
	if err := os.WriteFile(path, []byte(realSource(18)), 0o600); err != nil {
		t.Fatal("write updated acceptance input failed")
	}
	second := invoke(ollamaURL, "updated", 18, "")
	if second == first {
		t.Fatal("changed source did not create a different version")
	}
	checkRealRows(t, db, realSource(18), second, 2, 2, 35)
	afterUpdate := db.snapshot(t)
	if err := os.WriteFile(path, []byte(realSource(17)), 0o600); err != nil {
		t.Fatal("restore acceptance input failed")
	}
	if invoke(unavailable.URL, "reactivated", 17, "") != first || rejected.Load() != 0 {
		t.Fatal("historical reactivation depended on the model")
	}
	checkRealRows(t, db, realSource(17), first, 3, 2, 35)
	afterRestore := db.snapshot(t)
	// 快照下标对应既有 helper 的 versions/chunks，包含真实向量和时间戳。
	if !reflect.DeepEqual(afterUpdate[2:4], afterRestore[2:4]) {
		t.Fatal("historical reactivation changed immutable version or vector rows")
	}
	if invoke(unavailable.URL, "unchanged", 17, "") != first ||
		!reflect.DeepEqual(afterRestore, db.snapshot(t)) || rejected.Load() != 0 {
		t.Fatal("post-restore process replay changed database or called model")
	}

	// 新内容不能把模型故障伪装成复用成功，失败后原生效版本必须保持完整。
	if err := os.WriteFile(path, []byte(realSource(19)), 0o600); err != nil {
		t.Fatal("write failure acceptance input failed")
	}
	invoke(unavailable.URL, "", 0, "EMBEDDING_UPSTREAM")
	if rejected.Load() != 1 || !reflect.DeepEqual(afterRestore, db.snapshot(t)) {
		t.Fatal("unavailable-model import retried or changed rows")
	}
	if err := os.WriteFile(path, []byte("```\n"+strings.Repeat("x", document.MaxChunkBytes)+"\n```\n"), 0o600); err != nil {
		t.Fatal("write oversized code fixture failed")
	}
	invoke(unavailable.URL, "", 0, "code block exceeds chunk limit")
	if rejected.Load() != 1 || !reflect.DeepEqual(afterRestore, db.snapshot(t)) {
		t.Fatal("split failure contacted model or changed rows")
	}
	t.Log("real vector generation and cross-process persistence passed; reuse used zero model calls; no PostgreSQL/Ollama restart or retrieval quality claim")
}

func realSource(count int) string {
	var source strings.Builder
	for n := 1; n <= count; n++ {
		fmt.Fprintf(&source, "# 验收条目 %02d\r\n这是一段非敏感测试资料。文档版本用于记录内容变化，事务用于保证完整发布。\r\n", n)
	}
	return source.String()
}

func checkRealModel(t *testing.T, baseURL string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	read := func(path string, target any) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+path, nil)
		if err != nil {
			t.Fatal("create model metadata request failed")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal("real local Ollama is not reachable")
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatal("model metadata request failed")
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		if err != nil || len(data) > 1<<20 || json.Unmarshal(data, target) != nil {
			t.Fatal("invalid model metadata response")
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
		t.Fatal("verified model is missing or ambiguous")
	}
	t.Logf("Ollama=%s model=bge-m3:latest verified_digest=true dimensions=1024", version.Version)
}

func checkRealRows(t *testing.T, db *cliDatabase, source, version string, revision int64, versions, chunks int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var current, stored, hash, model, digest, strategy string
	var gotRevision int64
	var dimensions int
	err := db.probe.QueryRow(ctx, `select d.current_version_id,d.revision,v.content,v.file_hash,
		v.embedding_model,v.embedding_digest,v.embedding_dimensions,v.chunking_strategy
		from documents d join document_versions v on (v.tenant_id,v.document_id,v.id)=(d.tenant_id,d.id,d.current_version_id)
		where d.tenant_id='local' and d.id='real-acceptance'`).
		Scan(&current, &gotRevision, &stored, &hash, &model, &digest, &dimensions, &strategy)
	sum := sha256.Sum256([]byte(source))
	if err != nil || current != version || gotRevision != revision || stored != source || hash != hex.EncodeToString(sum[:]) ||
		model != "bge-m3:latest" || digest != testDigest || dimensions != 1024 || strategy != document.ChunkingStrategy {
		t.Fatal("published real version metadata or source is incorrect")
	}
	for table, want := range map[string]int{"documents": 1, "document_versions": versions, "chunks": chunks,
		"conversations": 0, "messages": 0, "agent_runs": 0, "tool_calls": 0} {
		var count int
		// 表名来自本地固定集合，不包含用户输入。
		if err := db.probe.QueryRow(ctx, "select count(*) from "+table).Scan(&count); err != nil || count != want {
			t.Fatalf("unexpected real acceptance row count in %s", table)
		}
	}
	expected, err := document.Split(source, document.FormatMarkdown)
	if err != nil {
		t.Fatal("split acceptance fixture failed")
	}
	rows, err := db.probe.Query(ctx, `select sequence,heading_path,start_byte,end_byte,start_line,end_line,content,embedding::real[]
		from chunks where tenant_id='local' and document_id='real-acceptance' and version_id=$1 order by sequence`, version)
	if err != nil {
		t.Fatal("read real chunks failed")
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var c document.Chunk
		var vector []float32
		if err := rows.Scan(&c.Sequence, &c.HeadingPath, &c.StartByte, &c.EndByte, &c.StartLine, &c.EndLine, &c.Content, &vector); err != nil ||
			n >= len(expected) || !reflect.DeepEqual(c, expected[n]) || len(vector) != 1024 {
			t.Fatal("real chunk order, coordinates or dimension mismatch")
		}
		nonzero := false
		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				t.Fatal("real vector has nonfinite element")
			}
			nonzero = nonzero || value != 0
		}
		if !nonzero {
			t.Fatal("real vector is all zero")
		}
		n++
	}
	if rows.Err() != nil || n != len(expected) {
		t.Fatal("incomplete real chunks")
	}
}
