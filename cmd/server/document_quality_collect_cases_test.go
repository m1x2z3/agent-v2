package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"agent-v2/internal/tool"
)

func TestDocumentQualityArtifact(t *testing.T) {
	_, results, _ := qualityScoringFixture(t)
	repo := t.TempDir()
	root, path, err := newQualityArtifact(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if root.Close() != nil {
			t.Error("close artifact root failed")
		}
	})
	if saveQualityResults(root, results) != nil {
		t.Fatal("first artifact save failed")
	}
	first, err := root.ReadFile("results.json")
	if err != nil {
		t.Fatal("read first artifact failed")
	}
	for _, dir := range []string{filepath.Join(repo, ".artifacts"), filepath.Dir(path), path} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			t.Fatal("artifact parent permissions differ")
		}
	}
	info, err := root.Stat("results.json")
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("artifact file must be private")
	}
	// 已有临时文件不能被覆盖；写入失败必须保留此前可用检查点。
	if err := root.WriteFile(".results.pending", []byte("private-incomplete"), 0600); err != nil {
		t.Fatal("prepare artifact failure failed")
	}
	results.Rows[0].Answer = "changed"
	if !errors.Is(saveQualityResults(root, results), errQualityArtifact) {
		t.Fatal("pending file collision must fail")
	}
	unchanged, err := root.ReadFile("results.json")
	if err != nil || !bytes.Equal(first, unchanged) {
		t.Fatal("failed save destroyed previous artifact")
	}
	if root.Remove(".results.pending") != nil || saveQualityResults(root, results) != nil {
		t.Fatal("artifact replacement failed")
	}
	second, err := root.ReadFile("results.json")
	if err != nil || bytes.Equal(first, second) {
		t.Fatal("artifact was not replaced")
	}
	t.Run("reject_symlink_parent", func(t *testing.T) {
		parent := t.TempDir()
		if os.Symlink(t.TempDir(), filepath.Join(parent, ".artifacts")) != nil {
			t.Fatal("prepare symlink fixture failed")
		}
		if _, _, err := newQualityArtifact(parent); !errors.Is(err, errQualityArtifact) {
			t.Fatal("symlink artifact parent accepted")
		}
	})
	t.Run("reject_broad_permissions", func(t *testing.T) {
		parent := t.TempDir()
		dir := filepath.Join(parent, ".artifacts")
		if os.Mkdir(dir, 0700) != nil || os.Chmod(dir, 0755) != nil {
			t.Fatal("prepare directory permission fixture failed")
		}
		if _, _, err := newQualityArtifact(parent); !errors.Is(err, errQualityArtifact) {
			t.Fatal("broad artifact parent accepted")
		}
	})
}

func TestDocumentQualityCollectionCancelledAndWriteFailure(t *testing.T) {
	data := qualityDatasetFixture(t)
	root, _, err := newQualityArtifact(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if root.Close() != nil {
			t.Error("close artifact root failed")
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// 预取消不允许任何检索、HTTP 或真实配置访问；nil 依赖让越界调用立即暴露。
	results, err := collectDocumentQuality(ctx, data, nil, nil, root, "fake")
	if !errors.Is(err, errQualityCollection) || len(results.Rows) != 90 {
		t.Fatal("cancelled collection must retain all unexecuted rows")
	}
	for _, row := range results.Rows {
		if row.Outcome != "not_run" || row.SearchStatus != "not_run" {
			t.Fatal("cancelled collection fabricated execution")
		}
	}
	raw, err := root.ReadFile("results.json")
	var saved qualityResults
	if err != nil || decodeQualityJSON(raw, &saved) != nil || !reflect.DeepEqual(saved, results) {
		t.Fatal("cancelled collection was not saved")
	}
	closedRoot, _, err := newQualityArtifact(t.TempDir())
	if err != nil || closedRoot.Close() != nil {
		t.Fatal("prepare closed artifact fixture failed")
	}
	if _, err := collectDocumentQuality(t.Context(), data, nil, nil, closedRoot, "fake"); !errors.Is(err, errQualityArtifact) {
		t.Fatal("artifact failure must stop before external calls")
	}
}

func qualityRunWireFixture(t *testing.T) (qualityDataset, qualityResult, map[string]any) {
	t.Helper()
	data, results, _ := qualityScoringFixture(t)
	row := results.Rows[0]
	ref := row.Citations[0]
	var hit tool.DocumentHit
	for _, doc := range data.Manifest.Documents {
		for _, chunk := range doc.Chunks {
			if doc.ID == ref.DocumentID && chunk.Sequence == ref.Sequence {
				hit = tool.DocumentHit{
					DocumentID: doc.ID, VersionID: doc.VersionID, Sequence: chunk.Sequence,
					HeadingPath: chunk.HeadingPath, StartByte: chunk.StartByte, EndByte: chunk.EndByte,
					StartLine: chunk.StartLine, EndLine: chunk.EndLine,
					Content: data.Sources[doc.ID][chunk.StartByte:chunk.EndByte],
				}
			}
		}
	}
	wire := documentAgentJSON(t, map[string]any{
		"run_id": "run-one", "conversation_id": "conversation-one", "created": true,
		"status": "succeeded", "mode": "documents", "answer": "private-quality-answer",
		"document_answer": map[string]any{
			"status": "answered", "citations": []any{map[string]any{
				"document_id": hit.DocumentID, "version_id": hit.VersionID, "sequence": hit.Sequence,
				"heading_path": hit.HeadingPath, "start_byte": hit.StartByte, "end_byte": hit.EndByte,
				"start_line": hit.StartLine, "end_line": hit.EndLine,
			}},
		},
		"token_usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30},
		"tool_calls": []any{map[string]any{
			"tool_name": "search_project_docs", "arguments": map[string]string{"query": "rewritten"},
			"output": tool.SearchOutput{Documents: []tool.DocumentHit{hit}},
		}},
	})
	row.Outcome, row.Error, row.Answer = "not_run", "not_run", ""
	row.Citations, row.Evidence, row.Usage = nil, nil, nil
	return data, row, wire
}

func TestDocumentQualityCollectionHTTPFailures(t *testing.T) {
	for _, name := range []string{"success", "malformed", "snapshot_changed", "snapshot_unavailable", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			data, row, wire := qualityRunWireFixture(t)
			calls := 0
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls++
				id := fmt.Sprintf("request-%d", calls)
				w.Header().Set("X-Request-ID", id)
				w.Header().Set("Cache-Control", "no-store")
				switch r.URL.Path {
				case "/conversations":
					w.WriteHeader(201)
					if json.NewEncoder(w).Encode(map[string]string{"request_id": id, "id": "conversation-one"}) != nil {
						t.Error("write fake conversation failed")
					}
					return
				case "/conversations/conversation-one/runs":
					w.WriteHeader(201)
					if name == "malformed" {
						if _, err := w.Write([]byte(`{"answer":"private-data"`)); err != nil {
							t.Error("write malformed fixture failed")
						}
						return
					}
				case "/runs/run-one":
					if name == "snapshot_unavailable" {
						w.WriteHeader(503)
					}
					wire["created"] = false
					if name == "snapshot_changed" {
						wire["answer"] = "private-tampered-answer"
					}
				default:
					t.Error("unexpected quality HTTP path")
					w.WriteHeader(400)
				}
				wire["request_id"] = id
				if json.NewEncoder(w).Encode(wire) != nil {
					t.Error("write quality run fixture failed")
				}
			}))
			t.Cleanup(server.Close)
			api := newRestartAPI(t, server.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if name == "cancelled" {
				cancel()
			}
			err := collectQualityRun(ctx, data, api, data.Cases[0], &row, make(map[string]bool), make(map[string]bool))
			mu.Lock()
			defer mu.Unlock()
			switch name {
			case "success":
				if err != nil || row.Outcome != "answered" || calls != 3 {
					t.Fatal("successful HTTP collection differs")
				}
			case "malformed":
				if err != qualityHTTPError("invalid_response") || calls != 2 || row.Answer != "" {
					t.Fatal("malformed response was not rejected safely")
				}
			case "cancelled":
				if err != qualityHTTPError("cancelled") || calls != 0 {
					t.Fatal("cancelled request was sent or retried")
				}
			default:
				if err != qualityHTTPError("snapshot") || calls != 3 {
					t.Fatal("snapshot failure was not detected")
				}
			}
		})
	}
}

func TestDocumentQualityCollectionRejectsEvidenceDrift(t *testing.T) {
	for _, name := range []string{"content", "coordinates", "foreign", "version"} {
		t.Run(name, func(t *testing.T) {
			data, row, wire := qualityRunWireFixture(t)
			output := wire["tool_calls"].([]any)[0].(map[string]any)["output"].(map[string]any)
			hit := output["documents"].([]any)[0].(map[string]any)
			switch name {
			case "content":
				hit["content"] = "private-tampered-content"
			case "coordinates":
				hit["start_byte"] = 999
			case "foreign":
				hit["document_id"] = "foreign"
			case "version":
				hit["version_id"] = "old"
			}
			if qualityParseRun(data, wire, &row) != qualityHTTPError("snapshot") || row.Answer != "" {
				t.Fatal("evidence drift accepted or partial answer exposed")
			}
		})
	}
}
