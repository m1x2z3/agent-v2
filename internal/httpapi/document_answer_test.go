package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/store"
)

func TestDocumentModeRequestValidation(t *testing.T) {
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		for name, field := range map[string]string{
			"null": `"mode":null`, "empty": `"mode":""`, "blank": `"mode":" "`,
			"leading space": `"mode":" documents"`, "uppercase": `"mode":"Documents"`,
			"unknown": `"mode":"private-mode"`, "number": `"mode":1`, "boolean": `"mode":false`,
			"array": `"mode":[]`, "object": `"mode":{}`, "nul": `"mode":"auto\u0000"`,
			"case field": `"Mode":"documents"`, "duplicate": `"mode":"auto","mode":"documents"`,
			"case duplicate": `"mode":"auto","MODE":"documents"`,
		} {
			t.Run(path+"/"+name, func(t *testing.T) {
				for _, configured := range []bool{false, true} {
					fake := newFakeConversationStore()
					handler, model := newExecutingRunHandler(t, fake)
					if !configured {
						handler.agent = nil
					}
					logger, logs := capturedLogger()
					handler.logger = logger
					idCalls := 0
					handler.newRunID = func() (string, error) {
						idCalls++
						return "run_candidate", nil
					}
					rec := postRun(t, handler, path, "private-idem", `{"question":"private-question",`+field+`}`)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("invalid mode returned %d", rec.Code)
					}
					requireErrorCode(t, rec, codeInvalidRequest)
					if idCalls != 0 || fake.startCount() != 0 || model.callCount() != 0 {
						t.Fatal("mode validation performed ID generation, persistence or model calls")
					}
					var body map[string]json.RawMessage
					decode(t, rec, &body)
					if len(body) != 2 || body["request_id"] == nil || body["error"] == nil {
						t.Fatal("validation error changed the stable envelope")
					}
					if strings.Contains(rec.Body.String()+logs.String(), "private-") ||
						strings.Contains(logs.String(), testAPIKey) || len(logLines(t, logs)) != 1 {
						t.Fatal("invalid mode leaked data or produced incorrect log count")
					}
				}
			})
		}
	}
}

func TestDocumentModeAutoCompatibility(t *testing.T) {
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		for _, field := range []string{"", `,"mode":"auto"`} {
			t.Run(path+field, func(t *testing.T) {
				fake := newFakeConversationStore()
				handler, model := newExecutingRunHandler(t, fake)
				rec := postRun(t, handler, path, "key", `{"question":"问题"`+field+`}`)
				var fields map[string]json.RawMessage
				decode(t, rec, &fields)
				wantStatus := http.StatusOK
				if path != agentPath {
					wantStatus = http.StatusCreated
				}
				if rec.Code != wantStatus || model.callCount() != 3 ||
					fields["mode"] != nil || fields["document_answer"] != nil {
					t.Fatal("auto changed response shape or execution chain")
				}
				if path == agentPath {
					if len(fields) != 4 || fake.startCount() != 0 || fake.finishCount() != 0 {
						t.Fatal("transient auto response or persistence changed")
					}
				} else {
					start, ok := fake.lastStarted()
					finish, finished := fake.lastFinish()
					if !ok || !finished || start.Mode != store.RunModeAuto ||
						finish.Mode != store.RunModeAuto || finish.DocumentAnswer != nil {
						t.Fatal("auto mode was not passed to Store explicitly")
					}
				}
			})
		}
	}
}

func TestDocumentModeWithoutConfiguredModel(t *testing.T) {
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		fake := newFakeConversationStore()
		handler := newRunTestHandler(t, fake)
		rec := postRun(t, handler, path, "key", `{"question":"问题","mode":"documents"}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing model returned %d", rec.Code)
		}
		requireErrorCode(t, rec, codeModelNotConfigured)
		assertNoQueryWrites(t, fake)
		if fake.getResultCount() != 0 {
			t.Fatal("execution request without configured model read a replay")
		}
	}
}

func TestDocumentModeRequestBounds(t *testing.T) {
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		for _, tc := range []struct {
			name, body string
			status     int
		}{
			{"question", `{"question":"` + strings.Repeat("问", 4001) + `","mode":"documents"}`, 400},
			{"body", `{"question":"` + strings.Repeat("x", maxRequestBodyBytes) + `","mode":"documents"}`, 413},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				fake := newFakeConversationStore()
				h, model := newExecutingRunHandler(t, fake)
				rec := postRun(t, h, path, "key", tc.body)
				if rec.Code != tc.status || fake.startCount() != 0 || model.callCount() != 0 {
					t.Fatal("document mode bypassed request bounds")
				}
			})
		}
	}
}

func TestDocumentModeCancellationAndDeadline(t *testing.T) {
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		for _, canceled := range []bool{false, true} {
			t.Run(path+map[bool]string{false: "/deadline", true: "/cancel"}[canceled], func(t *testing.T) {
				fake := newFakeConversationStore()
				h, model := newExecutingRunHandler(t, fake)
				reached, release := make(chan struct{}), make(chan struct{})
				model.responder = func([]byte) (int, string) {
					close(reached)
					<-release
					return 200, documentHTTPAnalysis
				}
				// 注册在 Fake server 之后，断言失败时先释放阻塞再关闭服务器。
				t.Cleanup(func() { close(release) })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if !canceled {
					h.config.AgentRequestTimeout = 200 * time.Millisecond
				}
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(documentHTTPBody)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(idempotencyKeyHeader, "key")
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					h.serveWithIdentity(rec, req)
				}()
				select {
				case <-reached:
				case <-time.After(3 * time.Second):
					t.Fatal("document analysis was not reached")
				}
				if canceled {
					cancel()
				}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("document request ignored context termination")
				}
				if canceled {
					if rec.Body.Len() != 0 {
						t.Fatal("canceled request wrote a response")
					}
				} else {
					if rec.Code != http.StatusGatewayTimeout {
						t.Fatalf("request timeout status=%d", rec.Code)
					}
					requireErrorCode(t, rec, codeRequestTimeout)
				}
				if model.callCount() != 1 || fake.finishCount() != 0 {
					t.Fatal("terminated request continued execution")
				}
				if path != agentPath {
					failure, ok := fake.lastFail()
					wantStatus, wantCode := store.RunStatusFailed, codeRequestTimeout
					if canceled {
						wantStatus, wantCode = store.RunStatusCanceled, codeRequestCanceled
					}
					if !ok || failure.Status != wantStatus || failure.ErrorCode != wantCode ||
						failure.ErrorStage != "analysis" || failure.ErrorOp != "model" ||
						fake.lastFailContext().Err() != nil {
						t.Fatal("request termination not persisted with detached context and correct classification")
					}
				}
			})
		}
	}
}

func TestDocumentModeEarlyAgentFailures(t *testing.T) {
	for _, path := range []string{agentPath, "/conversations/conv_1/runs"} {
		for _, tc := range []struct {
			name, reply, stage, op string
			upstream, status       int
			code                   string
		}{
			{"bad analysis", `{"summary":"private-summary"}`, "analysis", "decode", 200, 502, codeAgentFailed},
			{"invalid query", `{"summary":"private-summary","search_query":""}`, "analysis", "decode", 200, 502, codeAgentFailed},
			{"missing search", `{"summary":"private-summary","search_query":"private-query"}`, "tool", "execute", 200, 502, codeAgentFailed},
			{"rate limited", "", "analysis", "model", 429, 429, codeRateLimited},
			{"upstream timeout", "", "analysis", "model", 408, 504, codeRequestTimeout},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				fake := newFakeConversationStore()
				handler, model := newExecutingRunHandler(t, fake, tc.reply)
				model.statuses = []int{tc.upstream}
				logger, logs := capturedLogger()
				handler.logger = logger
				rec := postRun(t, handler, path, "private-idem", `{"question":"private-question","mode":"documents"}`)
				if rec.Code != tc.status || model.callCount() != 1 || fake.finishCount() != 0 {
					t.Fatalf("failure status=%d calls=%d", rec.Code, model.callCount())
				}
				requireErrorCode(t, rec, tc.code)
				if path != agentPath {
					start, _ := fake.lastStarted()
					fail, ok := fake.lastFail()
					if start.Mode != store.RunModeDocuments || !ok || fake.failCount() != 1 ||
						fail.ErrorStage != tc.stage || fail.ErrorOp != tc.op || fail.ErrorCode != tc.code {
						t.Fatal("document failure lost stage/code or selected auto mode")
					}
				} else if fake.startCount() != 0 || fake.failCount() != 0 {
					t.Fatal("transient document failure wrote a Run")
				}
				if strings.Contains(rec.Body.String()+logs.String(), "private-") ||
					strings.Contains(logs.String(), testAPIKey) {
					t.Fatal("document failure leaked sensitive input or model output")
				}
			})
		}
	}
}

func httpDocumentAnswerFixture() *agent.DocumentAnswer {
	return &agent.DocumentAnswer{Status: "answered", Citations: []agent.DocumentCitation{{
		DocumentID: "guide", VersionID: strings.Repeat("a", 64), Sequence: 2,
		HeadingPath: []string{"private-title"}, StartByte: 10, EndByte: 30, StartLine: 2, EndLine: 4,
	}}}
}

func TestDocumentAnswerConversions(t *testing.T) {
	if documentAnswerFromAgent(nil) != nil || documentAnswerForStore(nil) != nil || documentAnswerFromStore(nil) != nil {
		t.Fatal("nil snapshot became fabricated metadata")
	}
	source := httpDocumentAnswerFixture()
	stored := documentAnswerForStore(source)
	direct := documentAnswerFromAgent(source)
	replayed := documentAnswerFromStore(stored)
	if !reflect.DeepEqual(direct, replayed) {
		t.Fatal("transient and stored response mappings disagree")
	}
	raw, err := json.Marshal(direct)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var citations []map[string]any
	if err := json.Unmarshal(fields["citations"], &citations); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"document_id": "guide", "version_id": strings.Repeat("a", 64), "sequence": float64(2),
		"heading_path": []any{"private-title"}, "start_byte": float64(10), "end_byte": float64(30),
		"start_line": float64(2), "end_line": float64(4),
	}
	if len(fields) != 2 || string(fields["status"]) != `"answered"` ||
		len(citations) != 1 || !reflect.DeepEqual(citations[0], want) {
		t.Fatal("citation response omitted, altered or added a field")
	}
	source.Citations[0].HeadingPath[0] = "changed source"
	source.Citations[0].Sequence = 9
	stored.Citations[0].HeadingPath[0] = "changed storage"
	direct.Citations[0].HeadingPath[0] = "changed response"
	if replayed.Citations[0].HeadingPath[0] != "private-title" || replayed.Citations[0].Sequence != 2 ||
		stored.Citations[0].Sequence != 2 || direct.Citations[0].Sequence != 2 {
		t.Fatal("DTO mappings share mutable citation data")
	}
	for _, citations := range [][]agent.DocumentCitation{nil, {}} {
		answer := &agent.DocumentAnswer{Status: "refused", Reason: "no_results", Citations: citations}
		out := documentAnswerForStore(answer)
		if (out.Citations == nil) != (citations == nil) {
			t.Fatal("Store conversion normalized invalid nil citations to empty array")
		}
		for _, response := range []*documentAnswerResponse{documentAnswerFromAgent(answer), documentAnswerFromStore(out)} {
			if (response.Citations == nil) != (citations == nil) {
				t.Fatal("response conversion changed null/empty distinction")
			}
		}
	}
}

func TestDocumentRunQueryAndReplaySnapshots(t *testing.T) {
	for _, status := range []store.RunStatus{store.RunStatusRunning, store.RunStatusSucceeded, store.RunStatusFailed, store.RunStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			fake := newFakeConversationStore()
			original := store.Run{
				ID: "run_original", Mode: store.RunModeDocuments, Status: status,
				RequestID: "req_original", ConversationID: "conv_1", CreatedAt: conversationTestTime,
			}
			if status == store.RunStatusSucceeded {
				original.DocumentAnswer = documentAnswerForStore(httpDocumentAnswerFixture())
			}
			fake.startReplay, fake.getResult.Run = &original, original
			handler, model := newExecutingRunHandler(t, fake)
			replay := postRun(t, handler, "/conversations/conv_1/runs", "key", `{"question":"问题","mode":"documents"}`)
			if status == store.RunStatusRunning {
				if replay.Code != http.StatusConflict || fake.getResultCount() != 0 {
					t.Fatal("running replay should return conflict without loading result")
				}
				requireErrorCode(t, replay, codeRunInProgress)
			} else if replay.Code != http.StatusOK {
				t.Fatal("terminal replay failed")
			}
			handler.agent = nil
			query := getQuery(handler, "/runs/run_original")
			var fields map[string]json.RawMessage
			decode(t, query, &fields)
			if query.Code != http.StatusOK || string(fields["mode"]) != `"documents"` ||
				(fields["document_answer"] != nil) != (status == store.RunStatusSucceeded) {
				t.Fatal("document query mode/metadata does not match status")
			}
			if status != store.RunStatusRunning {
				var replayed map[string]json.RawMessage
				decode(t, replay, &replayed)
				delete(fields, "request_id")
				delete(replayed, "request_id")
				if !reflect.DeepEqual(fields, replayed) {
					t.Fatal("GET differs from stored replay")
				}
			}
			if model.callCount() != 0 || fake.finishCount() != 0 || fake.failCount() != 0 {
				t.Fatal("query/replay executed the agent or completed Run again")
			}
		})
	}
}

func TestDocumentRunCorruptSnapshotErrors(t *testing.T) {
	fake := newFakeConversationStore()
	fake.startReplay = &store.Run{ID: "run_1", Mode: store.RunModeDocuments, Status: store.RunStatusSucceeded}
	fake.getResultErr = errors.New("private-corrupt-snapshot")
	handler, model := newExecutingRunHandler(t, fake)
	logger, logs := capturedLogger()
	handler.logger = logger
	replay := postRun(t, handler, "/conversations/conv_1/runs", "private-key", `{"question":"private-question","mode":"documents"}`)
	query := getQuery(handler, "/runs/run_1")
	if replay.Code != 500 || query.Code != 500 || model.callCount() != 0 {
		t.Fatal("corrupt snapshot must fail without re-execution")
	}
	requireErrorCode(t, replay, codeRunPersistenceFailed)
	requireErrorCode(t, query, codeInternalError)
	if strings.Contains(replay.Body.String()+query.Body.String()+logs.String(), "private-") {
		t.Fatal("corrupt snapshot failure leaked data")
	}
}
