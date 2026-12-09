package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
)

var queryRoutes = []struct {
	path, method, msg, allow string
}{
	{"/conversations/conv_1", "conversation", "conversation query", "GET"},
	{"/conversations/conv_1/messages", "messages", "messages query", "GET, POST"},
	{"/conversations/conv_1/runs", "runs", "runs query", "GET, POST"},
	{"/runs/run_1", "run", "run query", "GET"},
}

func getQuery(handler *Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Tenant-ID", "other-tenant")
	handler.serveWithIdentity(rec, req)
	return rec
}

func assertNoQueryWrites(t *testing.T, fake *fakeConversationStore) {
	t.Helper()
	created, appended := fake.counts()
	if created != 0 || appended != 0 || fake.startCount() != 0 || fake.finishCount() != 0 || fake.failCount() != 0 {
		t.Fatal("query called a write method")
	}
}

func TestQueriesWithoutModel(t *testing.T) {
	for _, route := range queryRoutes {
		t.Run(route.method, func(t *testing.T) {
			fake := newFakeConversationStore()
			fake.conversationResult = store.Conversation{
				ID: "conv_1", Title: "private-title", CreatedAt: conversationTestTime, UpdatedAt: conversationTestTime,
			}
			fake.getResult.Run = store.Run{ID: "run_1", Status: store.RunStatusRunning}
			handler := newConversationTestHandler(t, fake)
			logger, buffer := capturedLogger()
			handler.logger = logger
			failID := func() (string, error) {
				t.Fatal("query generated an entity ID")
				return "", nil
			}
			handler.newConversationID, handler.newMessageID, handler.newRunID = failID, failID, failID
			ids := map[string]bool{}
			for range 2 {
				start := time.Now()
				rec := getQuery(handler, route.path)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
				requireContentType(t, rec)
				var body map[string]any
				decode(t, rec, &body)
				id := rec.Header().Get(requestIDHeader)
				if id == "" || body["request_id"] != id || ids[id] {
					t.Fatalf("request ID missing, mismatched or reused: %q", id)
				}
				ids[id] = true
				if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Connection") != "" {
					t.Fatalf("query headers = %v", rec.Header())
				}
				calls := fake.queries()
				call := calls[len(calls)-1]
				wantID := "conv_1"
				if route.method == "run" {
					wantID = "run_1"
				}
				if call.method != route.method || call.tenant != "local" || call.id != wantID {
					t.Fatalf("query arguments = %+v", call)
				}
				deadline, ok := call.ctx.Deadline()
				if !ok || deadline.Before(start) || deadline.After(time.Now().Add(handler.config.PersistenceTimeout)) {
					t.Fatalf("query deadline = %v, present = %v", deadline, ok)
				}
				if call.ctx.Err() != context.Canceled {
					t.Fatal("query context not released")
				}
				switch route.method {
				case "conversation":
					var got createConversationResponse
					decode(t, rec, &got)
					if got.ID != "conv_1" || got.Title != fake.conversationResult.Title ||
						!got.CreatedAt.Equal(conversationTestTime) || !got.UpdatedAt.Equal(conversationTestTime) {
						t.Fatalf("conversation = %+v", got)
					}
				case "messages", "runs":
					if call.limit != 20 || call.after != 0 {
						t.Fatalf("defaults = %+v", call)
					}
					items, ok := body[route.method].([]any)
					if !ok || len(items) != 0 {
						t.Fatalf("empty list = %#v", body[route.method])
					}
					if route.method == "messages" && (body["has_more"] != false || body["next_after_sequence"] != float64(0)) {
						t.Fatalf("empty page = %#v", body)
					}
				}
			}
			calls := fake.queries()
			if len(calls) != 2 {
				t.Fatalf("query calls = %d, want 2", len(calls))
			}
			lines := logLines(t, buffer)
			if len(lines) != 2 {
				t.Fatalf("log count = %d", len(lines))
			}
			for _, line := range lines {
				if line["msg"] != route.msg || line["status"] != float64(200) || !ids[line["request_id"].(string)] {
					t.Fatalf("query log = %v", line)
				}
				_, hasRun := line["run_id"]
				if hasRun != (route.method == "run") || hasRun && line["run_id"] != "run_1" {
					t.Fatalf("run association = %v", line)
				}
			}
			if strings.Contains(buffer.String(), "private-title") {
				t.Fatal("title leaked in log")
			}
			assertNoQueryWrites(t, fake)
		})
	}
}

func TestQueryMessagePage(t *testing.T) {
	fake := newFakeConversationStore()
	fake.messagePage = store.MessagePage{
		Messages: []store.Message{
			{ID: "msg_a", ConversationID: "conv_1", Sequence: 7, Role: store.MessageRoleAssistant, Content: "  private-content  ", CreatedAt: conversationTestTime},
		},
		HasMore: true, NextAfterSequence: 7,
	}
	handler := newConversationTestHandler(t, fake)
	rec := getQuery(handler, "/conversations/conv_1/messages?limit=1&after_sequence=6")
	var got messagesResponse
	decode(t, rec, &got)
	want := messagesResponse{
		RequestID: rec.Header().Get(requestIDHeader), ConversationID: "conv_1",
		Messages: []queryMessage{{ID: "msg_a", ConversationID: "conv_1", Sequence: 7, Role: "assistant", Content: "  private-content  ", CreatedAt: conversationTestTime}},
		HasMore:  true, NextAfterSequence: 7,
	}
	if rec.Code != 200 || !reflect.DeepEqual(got, want) {
		t.Fatalf("page = %+v, want %+v; status = %d", got, want, rec.Code)
	}
	call := fake.queries()[0]
	if call.limit != 1 || call.after != 6 {
		t.Fatalf("page arguments = %+v", call)
	}
	var raw map[string]any
	decode(t, rec, &raw)
	if len(raw["messages"].([]any)[0].(map[string]any)) != 6 {
		t.Fatal("message item must contain exactly six contract fields")
	}
	fake.messagePage = store.MessagePage{NextAfterSequence: 9223372036854775807}
	rec = getQuery(handler, "/conversations/conv_1/messages?limit=100&after_sequence=9223372036854775807")
	decode(t, rec, &got)
	call = fake.queries()[1]
	if rec.Code != 200 || call.limit != 100 || call.after != 9223372036854775807 ||
		got.NextAfterSequence != call.after || got.HasMore || got.Messages == nil || len(got.Messages) != 0 {
		t.Fatalf("max cursor empty page = %+v, call = %+v", got, call)
	}
}

func TestQueryRecentRuns(t *testing.T) {
	fake := newFakeConversationStore()
	results := []store.RunSummary{
		{ID: "run_new", Status: store.RunStatusRunning, Model: "stored-model", CreatedAt: conversationTestTime},
		{ID: "run_old", Status: store.RunStatusFailed, Model: "old-model", CreatedAt: conversationTestTime, FinishedAt: &conversationTestTime, ErrorCode: "LLM_RATE_LIMITED"},
		{ID: "run_succeeded", Status: store.RunStatusSucceeded, Model: "old-model", CreatedAt: conversationTestTime, FinishedAt: &conversationTestTime},
		{ID: "run_canceled", Status: store.RunStatusCanceled, Model: "old-model", CreatedAt: conversationTestTime, FinishedAt: &conversationTestTime, ErrorCode: "REQUEST_CANCELED"},
	}
	handler := newConversationTestHandler(t, fake)
	for _, limit := range []int{1, 100} {
		fake.runsResult = results[:min(limit, len(results))]
		rec := getQuery(handler, fmt.Sprintf("/conversations/conv_1/runs?limit=%d", limit))
		var body map[string]any
		decode(t, rec, &body)
		if rec.Code != 200 || len(body) != 3 || body["conversation_id"] != "conv_1" {
			t.Fatalf("list = %v, status = %d", body, rec.Code)
		}
		items := body["runs"].([]any)
		if len(items) != len(fake.runsResult) {
			t.Fatalf("summary count = %d, want %d", len(items), len(fake.runsResult))
		}
		for i, result := range fake.runsResult {
			want := map[string]any{
				"run_id": result.ID, "status": string(result.Status),
				"model": result.Model, "created_at": conversationTestTime.Format(time.RFC3339),
			}
			if result.FinishedAt != nil {
				want["finished_at"] = result.FinishedAt.Format(time.RFC3339)
			}
			if result.ErrorCode != "" {
				want["error_code"] = result.ErrorCode
			}
			if !reflect.DeepEqual(items[i], want) {
				t.Fatalf("summary[%d] = %v, want %v", i, items[i], want)
			}
		}
		calls := fake.queries()
		if calls[len(calls)-1].limit != limit || fake.getResultCount() != 0 {
			t.Fatal("wrong limit or per-run detail query")
		}
	}
}

func TestQueryRunSnapshots(t *testing.T) {
	for _, status := range []store.RunStatus{store.RunStatusRunning, store.RunStatusSucceeded, store.RunStatusFailed, store.RunStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			fake := newFakeConversationStore()
			fake.getResult.Run = store.Run{
				ID: "stored-run", ConversationID: "conv_1", UserMessageID: "msg_user",
				Status: status, Model: "stored-model", RequestID: "req_original", CreatedAt: conversationTestTime,
			}
			if status != store.RunStatusRunning {
				fake.getResult.Run.FinishedAt = &conversationTestTime
			}
			if status == store.RunStatusSucceeded {
				fake.getResult.Answer = "private-answer"
				fake.getResult.Run.AnalysisSummary = "private-summary"
				fake.getResult.Run.AssistantMessageID = "msg_assistant"
				fake.getResult.Run.TokenUsage = &store.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
				fake.getResult.ToolCalls = []store.ToolCall{{ToolName: "clock", Arguments: []byte(`{"zone":"private-arg"}`), Output: []byte(`{"time":"private-output"}`)}}
			} else if status != store.RunStatusRunning {
				fake.getResult.Run.ErrorCode = "REQUEST_TIMEOUT"
				fake.getResult.Run.ErrorStage = "analysis"
				fake.getResult.Run.ErrorOp = "complete"
			}
			handler := newConversationTestHandler(t, fake)
			logger, logs := capturedLogger()
			handler.logger = logger
			rec := getQuery(handler, "/runs/unconfirmed-path")
			var got runResponse
			decode(t, rec, &got)
			want := runResponse{
				RequestID: rec.Header().Get(requestIDHeader), OriginalRequestID: "req_original",
				RunID: "stored-run", ConversationID: "conv_1", UserMessageID: "msg_user",
				Status: string(status), Model: "stored-model", CreatedAt: conversationTestTime,
				ToolCalls: []toolCallResponse{},
			}
			if status != store.RunStatusRunning {
				want.FinishedAt = &conversationTestTime
			}
			if status == store.RunStatusSucceeded {
				want.Answer, want.AnalysisSummary, want.AssistantMessageID = "private-answer", "private-summary", "msg_assistant"
				want.TokenUsage = &tokenUsageResponse{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
				want.ToolCalls = []toolCallResponse{{ToolName: "clock", Arguments: []byte(`{"zone":"private-arg"}`), Output: []byte(`{"time":"private-output"}`)}}
			} else if status != store.RunStatusRunning {
				want.ErrorCode, want.ErrorStage, want.ErrorOp = "REQUEST_TIMEOUT", "analysis", "complete"
			}
			if rec.Code != 200 || !reflect.DeepEqual(got, want) || got.Created || got.OriginalRequestID != "req_original" || got.Model != "stored-model" {
				t.Fatalf("snapshot = %+v, want %+v; status = %d", got, want, rec.Code)
			}
			var raw map[string]any
			decode(t, rec, &raw)
			if status != store.RunStatusSucceeded {
				if _, ok := raw["token_usage"]; ok {
					t.Fatal("unknown token usage must be omitted")
				}
				if calls, ok := raw["tool_calls"].([]any); !ok || len(calls) != 0 {
					t.Fatal("empty tools must be []")
				}
				for _, key := range []string{"answer", "analysis_summary", "assistant_message_id"} {
					if _, exists := raw[key]; exists {
						t.Fatalf("absent %s must be omitted", key)
					}
				}
			}
			if status == store.RunStatusRunning {
				for _, key := range []string{"finished_at", "error_code", "error_stage", "error_op"} {
					if _, exists := raw[key]; exists {
						t.Fatalf("running %s must be omitted", key)
					}
				}
			}
			line := logLines(t, logs)
			if len(line) != 1 || line[0]["run_id"] != "stored-run" || line[0]["request_id"] != got.RequestID {
				t.Fatalf("query log = %v", line)
			}
			if strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), "unconfirmed-path") {
				t.Fatal("query log leaked content or unconfirmed ID")
			}
			assertNoQueryWrites(t, fake)
		})
	}
}

func TestQueryRunToolOrderAndOptionalUsage(t *testing.T) {
	for _, measured := range []bool{false, true} {
		t.Run(fmt.Sprintf("measured=%v", measured), func(t *testing.T) {
			fake := newFakeConversationStore()
			fake.getResult = store.RunResult{
				Run: store.Run{
					ID: "run_1", RequestID: "req_original", ConversationID: "conv_1",
					UserMessageID: "msg_user", AssistantMessageID: "msg_assistant",
					Model: "stored-model", Status: store.RunStatusSucceeded,
					CreatedAt: conversationTestTime, FinishedAt: &conversationTestTime,
					AnalysisSummary: "secret-prompt-summary",
				},
				Answer: "secret-full-model-output",
				ToolCalls: []store.ToolCall{
					{ID: "tool_z", Sequence: 1, ToolName: "z_first", Arguments: []byte(`{"b":"secret-arg","a":1}`), Output: []byte(`{"value":"secret-result"}`)},
					{ID: "tool_a", Sequence: 2, ToolName: "a_second", Arguments: []byte(`{}`), Output: []byte(`{}`)},
				},
			}
			if measured {
				fake.getResult.Run.TokenUsage = &store.TokenUsage{}
			}
			handler := newConversationTestHandler(t, fake)
			logger, logs := capturedLogger()
			handler.logger = logger
			rec := getQuery(handler, "/runs/run_1")
			var raw map[string]any
			decode(t, rec, &raw)
			if rec.Code != 200 || raw["answer"] != "secret-full-model-output" || raw["analysis_summary"] != "secret-prompt-summary" {
				t.Fatalf("snapshot status=%d response=%v", rec.Code, raw)
			}
			wantTools := []any{
				map[string]any{
					"tool_name": "z_first",
					"arguments": map[string]any{"a": float64(1), "b": "secret-arg"},
					"output":    map[string]any{"value": "secret-result"},
				},
				map[string]any{
					"tool_name": "a_second", "arguments": map[string]any{}, "output": map[string]any{},
				},
			}
			if !reflect.DeepEqual(raw["tool_calls"], wantTools) {
				t.Fatalf("tool order or fields changed: %v", raw["tool_calls"])
			}
			usage, present := raw["token_usage"]
			if present != measured {
				t.Fatalf("token usage present=%v, measured=%v", present, measured)
			}
			if measured && !reflect.DeepEqual(usage, map[string]any{
				"prompt_tokens": float64(0), "completion_tokens": float64(0), "total_tokens": float64(0),
			}) {
				t.Fatalf("explicit measured zero = %v", usage)
			}
			if strings.Contains(logs.String(), "secret-") {
				t.Fatal("snapshot content leaked into logs")
			}
		})
	}
}

func TestQueriesRejectInvalidParameters(t *testing.T) {
	badNumbers := []string{"", "-1", "%2B1", "+1", "1%20", "1.0", "1e1", "１２", "9223372036854775808", "%00", "%FF"}
	for _, route := range queryRoutes {
		bad := []string{
			"tenant_id=other", "x=1", "limit=%GG", "limit=1;other=2",
			"limit=1&broken=%GG", "%GG=1", "limit=1&=2", "Limit=1", "limit",
		}
		if route.method == "messages" || route.method == "runs" {
			bad = append(bad, "limit=0", "limit=101", "limit=1&limit=2", "limit=1&%6cimit=2")
			for _, value := range badNumbers {
				bad = append(bad, "limit="+value)
			}
		} else {
			bad = append(bad, "limit=20", "after_sequence=0")
		}
		if route.method == "messages" {
			bad = append(bad, "after_sequence=1&after_sequence=2")
			for _, value := range badNumbers {
				bad = append(bad, "after_sequence="+value)
			}
		} else {
			bad = append(bad, "after_sequence=0", "offset=0", "cursor=1")
		}
		for _, query := range bad {
			t.Run(route.method+"/"+query, func(t *testing.T) {
				fake := newFakeConversationStore()
				rec := getQuery(newConversationTestHandler(t, fake), route.path+"?"+query)
				if rec.Code != 400 || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("status = %d, headers = %v", rec.Code, rec.Header())
				}
				requireErrorCode(t, rec, codeInvalidRequest)
				if len(fake.queries()) != 0 {
					t.Fatal("invalid parameters reached Store")
				}
				assertNoQueryWrites(t, fake)
			})
		}
	}
}

func TestQueryErrors(t *testing.T) {
	for _, route := range queryRoutes {
		for _, tc := range []struct {
			name   string
			err    error
			status int
			code   string
		}{
			{"invalid", store.ErrInvalidInput, 400, codeInvalidRequest},
			{"conversation missing", store.ErrConversationNotFound, 404, codeConversationNotFound},
			{"run missing", store.ErrRunNotFound, 404, codeRunNotFound},
			{"timeout", context.DeadlineExceeded, 504, codeRequestTimeout},
			{"canceled", context.Canceled, 0, codeRequestCanceled},
			{"internal", errors.New("private-dsn-password-content"), 500, codeInternalError},
		} {
			t.Run(route.method+"/"+tc.name, func(t *testing.T) {
				fake := newFakeConversationStore()
				fake.queryErr = fmt.Errorf("private-context: %w", tc.err)
				fake.getResultErr = fake.queryErr
				fake.messagePage.Messages = []store.Message{{Content: "private-partial"}}
				fake.runsResult = []store.RunSummary{{ID: "private-partial"}}
				handler := newConversationTestHandler(t, fake)
				logger, buffer := capturedLogger()
				handler.logger = logger
				rec := getQuery(handler, route.path)
				if tc.status == 0 {
					if rec.Body.Len() != 0 {
						t.Fatalf("canceled response = %s", rec.Body.String())
					}
				} else {
					if rec.Code != tc.status {
						t.Fatalf("status = %d, want %d", rec.Code, tc.status)
					}
					requireErrorCode(t, rec, tc.code)
				}
				lines := logLines(t, buffer)
				if len(lines) != 1 || lines[0]["status"] != float64(tc.status) || lines[0]["code"] != tc.code || lines[0]["msg"] != route.msg {
					t.Fatalf("error log = %v", lines)
				}
				if _, exists := lines[0]["run_id"]; exists {
					t.Fatal("failed query logged unconfirmed run ID")
				}
				if strings.Contains(rec.Body.String()+buffer.String(), "private-") || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("unsafe error output or cache policy")
				}
				if len(fake.queries()) != 1 {
					t.Fatal("expected exactly one read")
				}
				assertNoQueryWrites(t, fake)
			})
		}
	}
}

func TestQueryEarlyReturns(t *testing.T) {
	for _, route := range queryRoutes {
		for _, kind := range []string{"body", "chunked", "method", "head", "id failure"} {
			t.Run(route.method+"/"+kind, func(t *testing.T) {
				fake := newFakeConversationStore()
				handler := newConversationTestHandler(t, fake)
				logger, buffer := capturedLogger()
				handler.logger = logger
				req := httptest.NewRequest(http.MethodGet, route.path, strings.NewReader("private-body"))
				wantStatus, wantCode := 400, codeInvalidRequest
				switch kind {
				case "chunked":
					req.ContentLength = -1
					req.TransferEncoding = []string{"chunked"}
				case "method", "head":
					req.Method = http.MethodDelete
					if kind == "head" {
						req.Method = http.MethodHead
					}
					wantStatus, wantCode = 405, codeMethodNotAllowed
				case "id failure":
					handler.newRequestID = func() (string, error) { return "", errors.New("private-random") }
					wantStatus, wantCode = 500, codeInternalError
				}
				rec := httptest.NewRecorder()
				handler.serveWithIdentity(rec, req)
				if rec.Code != wantStatus || rec.Header().Get("Connection") != "close" || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("status = %d, headers = %v", rec.Code, rec.Header())
				}
				requireErrorCode(t, rec, wantCode)
				if wantStatus == 405 && rec.Header().Get("Allow") != route.allow {
					t.Fatalf("Allow = %q", rec.Header().Get("Allow"))
				}
				if len(fake.queries()) != 0 || len(logLines(t, buffer)) != 1 {
					t.Fatal("early return queried Store or logged incorrectly")
				}
				if strings.Contains(rec.Body.String()+buffer.String(), "private-") {
					t.Fatal("early return leaked sensitive data")
				}
			})
		}
	}
}

func TestQueryDetailRoutes(t *testing.T) {
	for _, path := range []string{
		"/runs", "/runs/", "/runs//", "/runs/run_1/", "/runs/run_1/extra",
		"/runs/%00", "/runs/%FF", "/conversations/", "/conversations/conv_1/",
		"/conversations/%00", "/conversations/%FF",
	} {
		rec := getQuery(newConversationTestHandler(t, newFakeConversationStore()), path)
		if rec.Code != 404 || rec.Header().Get("Location") != "" {
			t.Fatalf("%s: status = %d, headers = %v", path, rec.Code, rec.Header())
		}
	}
	for _, path := range []string{"/conversations/conv_1", "/runs/run_1"} {
		handler := newConversationTestHandler(t, newFakeConversationStore())
		rec := httptest.NewRecorder()
		handler.serveWithIdentity(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != 405 || rec.Header().Get("Allow") != "GET" {
			t.Fatalf("%s: status = %d, headers = %v", path, rec.Code, rec.Header())
		}
	}
	rec := getQuery(newConversationTestHandler(t, newFakeConversationStore()), "/conversations")
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Fatal("conversation collection contract changed")
	}
}

func TestQueryRouteIDs(t *testing.T) {
	for _, route := range queryRoutes {
		for _, encoded := range []string{"", "%00", "%FF", "id/", "id/extra"} {
			t.Run(route.method+"/invalid/"+encoded, func(t *testing.T) {
				path := strings.Replace(route.path, "conv_1", encoded, 1)
				path = strings.Replace(path, "run_1", encoded, 1)
				fake := newFakeConversationStore()
				rec := getQuery(newConversationTestHandler(t, fake), path)
				if rec.Code != 404 || rec.Header().Get("Location") != "" || rec.Header().Get(requestIDHeader) != "" {
					t.Fatalf("invalid path %q: status=%d headers=%v", path, rec.Code, rec.Header())
				}
				requireErrorCode(t, rec, codeNotFound)
				if len(fake.queries()) != 0 {
					t.Fatal("invalid route reached Store")
				}
			})
		}
		for _, id := range []string{"plain-non-uuid", "会话甲"} {
			t.Run(route.method+"/valid/"+id, func(t *testing.T) {
				path := strings.Replace(route.path, "conv_1", id, 1)
				path = strings.Replace(path, "run_1", id, 1)
				fake := newFakeConversationStore()
				rec := getQuery(newConversationTestHandler(t, fake), path)
				calls := fake.queries()
				if rec.Code != 200 || len(calls) != 1 || calls[0].id != id {
					t.Fatalf("valid path %q: status=%d calls=%v", path, rec.Code, calls)
				}
			})
		}
	}
}

func TestQueriesDoNotExecuteConfiguredModel(t *testing.T) {
	fake := newFakeConversationStore()
	fake.getResult.Run = store.Run{ID: "run_1", Status: store.RunStatusRunning}
	handler, model := newExecutingRunHandler(t, fake)
	for _, route := range queryRoutes {
		if rec := getQuery(handler, route.path); rec.Code != 200 {
			t.Fatalf("%s: status = %d", route.path, rec.Code)
		}
	}
	assertNoQueryWrites(t, fake)
	fake.startReplay = &fake.getResult.Run
	rec := postRun(t, handler, "/conversations/conv_1/runs", "key", `{"question":"x"}`)
	if rec.Code != 409 {
		t.Fatalf("POST running replay = %d, want 409", rec.Code)
	}
	requireErrorCode(t, rec, codeRunInProgress)
	model.mu.Lock()
	defer model.mu.Unlock()
	if model.calls != 0 {
		t.Fatalf("model calls = %d, want 0", model.calls)
	}
}

type contextQueryStore struct {
	*fakeConversationStore
	started chan context.Context
	release <-chan struct{}
}

func (f *contextQueryStore) GetConversation(ctx context.Context, _, _, _ string) (store.Conversation, error) {
	return store.Conversation{}, f.wait(ctx)
}

func (f *contextQueryStore) ListMessages(ctx context.Context, _ store.ListMessagesParams) (store.MessagePage, error) {
	return store.MessagePage{}, f.wait(ctx)
}

func (f *contextQueryStore) ListRuns(ctx context.Context, _ store.ListRunsParams) ([]store.RunSummary, error) {
	return nil, f.wait(ctx)
}

func (f *contextQueryStore) GetRunResult(ctx context.Context, _, _, _ string) (store.RunResult, error) {
	return store.RunResult{}, f.wait(ctx)
}

func (f *contextQueryStore) wait(ctx context.Context) error {
	f.started <- ctx
	select {
	case <-ctx.Done():
		return fmt.Errorf("query context: %w", ctx.Err())
	case <-f.release:
		return errors.New("test cleanup released blocked query")
	}
}

func TestQueryContextPropagation(t *testing.T) {
	for _, route := range queryRoutes {
		for _, mode := range []string{"client cancel", "request timeout", "parent timeout"} {
			t.Run(route.method+"/"+mode, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				fake := &contextQueryStore{fakeConversationStore: newFakeConversationStore(), started: make(chan context.Context, 1), release: release}
				config := handlerTestConfig(time.Minute)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if mode == "request timeout" {
					config.PersistenceTimeout = 20 * time.Millisecond
				} else if mode == "parent timeout" {
					var cancelDeadline context.CancelFunc
					ctx, cancelDeadline = context.WithTimeout(ctx, 20*time.Millisecond)
					defer cancelDeadline()
				}
				logger, buffer := capturedLogger()
				handler, err := newComponentHandler(nil, fake, logger, config)
				if err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, route.path, nil).WithContext(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					handler.serveWithIdentity(rec, req)
				}()
				select {
				case <-fake.started:
				case <-time.After(time.Second):
					t.Fatal("Store not reached")
				}
				if mode == "client cancel" {
					cancel()
				}
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("query ignored cancellation or timeout")
				}
				lines := logLines(t, buffer)
				if len(lines) != 1 {
					t.Fatalf("logs = %v", lines)
				}
				if mode == "client cancel" {
					if rec.Body.Len() != 0 || lines[0]["status"] != float64(0) || lines[0]["code"] != codeRequestCanceled {
						t.Fatal("client cancel wrote response or wrong log")
					}
				} else {
					if rec.Code != 504 {
						t.Fatalf("timeout status = %d", rec.Code)
					}
					requireErrorCode(t, rec, codeRequestTimeout)
				}
			})
		}
	}
}

// TCP tests bound every network operation and never send the rest of a slow body.
func dialQueryTCP(t *testing.T, server *httptest.Server) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial query server: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set query connection deadline: %v", err)
	}
	return conn, bufio.NewReader(conn)
}

func readQueryTCP(t *testing.T, reader *bufio.Reader, method string) (*http.Response, []byte) {
	t.Helper()
	response, err := http.ReadResponse(reader, &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read query response: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close query body: %v / %v", readErr, closeErr)
	}
	return response, body
}

func TestQueryTCPEarlyResponses(t *testing.T) {
	for _, route := range queryRoutes {
		for _, framing := range []string{"length", "chunked"} {
			for _, outcome := range []string{"body", "method", "head", "id failure"} {
				t.Run(route.method+"/"+framing+"/"+outcome, func(t *testing.T) {
					fake := newFakeConversationStore()
					handler := newConversationTestHandler(t, fake)
					logger, logs := capturedLogger()
					handler.logger = logger
					method, status, code := "GET", 400, codeInvalidRequest
					switch outcome {
					case "method", "head":
						method, status, code = "DELETE", 405, codeMethodNotAllowed
						if outcome == "head" {
							method = "HEAD"
						}
					case "id failure":
						status, code = 500, codeInternalError
						handler.newRequestID = func() (string, error) { return "", errors.New("secret-random-source") }
					}
					server := httptest.NewServer(http.HandlerFunc(handler.serveWithIdentity))
					t.Cleanup(server.Close)
					conn, reader := dialQueryTCP(t, server)
					body := "Content-Length: 100\r\n\r\nab"
					if framing == "chunked" {
						body = "Transfer-Encoding: chunked\r\n\r\n64\r\nab"
					}
					if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: test\r\n%s", method, route.path, body); err != nil {
						t.Fatal(err)
					}
					// The client is still connected and the declared body is incomplete.
					// Reading the entire response must succeed before the connection deadline.
					response, raw := readQueryTCP(t, reader, method)
					if response.StatusCode != status || !response.Close || response.Header.Get("Cache-Control") != "no-store" {
						t.Fatalf("status=%d close=%v headers=%v", response.StatusCode, response.Close, response.Header)
					}
					if response.Header.Get("Content-Type") != wantContentType {
						t.Fatalf("content type = %q", response.Header.Get("Content-Type"))
					}
					if status == 405 && response.Header.Get("Allow") != route.allow {
						t.Fatalf("Allow = %q, want %q", response.Header.Get("Allow"), route.allow)
					}
					id := response.Header.Get(requestIDHeader)
					if (id == "") != (outcome == "id failure") {
						t.Fatalf("request ID = %q", id)
					}
					if method == "HEAD" {
						if len(raw) != 0 {
							t.Fatalf("HEAD body = %q", raw)
						}
					} else {
						var payload errorResponse
						if err := json.Unmarshal(raw, &payload); err != nil {
							t.Fatal(err)
						}
						if payload.Error.Code != code || payload.Error.Message == "" || payload.RequestID != id || payload.RunID != "" {
							t.Fatalf("early error = %+v", payload)
						}
					}
					lines := logLines(t, logs)
					if len(lines) != 1 || lines[0]["msg"] != route.msg || lines[0]["code"] != code || lines[0]["status"] != float64(status) {
						t.Fatalf("early logs = %v", lines)
					}
					if strings.Contains(string(raw)+logs.String(), "secret-") || len(fake.queries()) != 0 {
						t.Fatal("early response leaked data or queried Store")
					}
					assertNoQueryWrites(t, fake)
				})
			}
		}
	}
}

func TestQueryTCPKeepAlive(t *testing.T) {
	for _, route := range queryRoutes {
		for _, outcome := range []string{"success", "parameters", "missing", "internal", "timeout", "id failure", "method", "head"} {
			t.Run(route.method+"/"+outcome, func(t *testing.T) {
				fake := newFakeConversationStore()
				fake.getResult.Run = store.Run{ID: "run_1", Status: store.RunStatusRunning}
				handler := newConversationTestHandler(t, fake)
				logger, logs := capturedLogger()
				handler.logger = logger
				method, path, status, code := "GET", route.path, 200, ""
				storeCalls := 2
				switch outcome {
				case "parameters":
					path, status, code, storeCalls = path+"?tenant_id=secret-tenant", 400, codeInvalidRequest, 0
				case "missing":
					fake.queryErr, status, code = store.ErrConversationNotFound, 404, codeConversationNotFound
					if route.method == "run" {
						fake.queryErr, code = store.ErrRunNotFound, codeRunNotFound
					}
				case "internal":
					fake.queryErr, status, code = errors.New("secret-database-password"), 500, codeInternalError
				case "timeout":
					fake.queryErr, status, code = context.DeadlineExceeded, 504, codeRequestTimeout
				case "id failure":
					handler.newRequestID = func() (string, error) { return "", errors.New("secret-random") }
					status, code, storeCalls = 500, codeInternalError, 0
				case "method", "head":
					method, status, code, storeCalls = "DELETE", 405, codeMethodNotAllowed, 0
					if outcome == "head" {
						method = "HEAD"
					}
				}
				fake.getResultErr = fake.queryErr
				server := httptest.NewServer(http.HandlerFunc(handler.serveWithIdentity))
				t.Cleanup(server.Close)
				conn, reader := dialQueryTCP(t, server)
				var previousID string
				for range 2 {
					// These headers must not be prerequisites for, or inputs to, a query.
					request := "%s %s HTTP/1.1\r\nHost: test\r\nContent-Length: 0\r\nContent-Type: text/plain\r\nIdempotency-Key: secret-key\r\nX-Tenant-ID: secret-tenant\r\n\r\n"
					if _, err := fmt.Fprintf(conn, request, method, path); err != nil {
						t.Fatalf("write on same connection: %v", err)
					}
					response, raw := readQueryTCP(t, reader, method)
					if response.StatusCode != status || response.Close || response.Header.Get("Cache-Control") != "no-store" {
						t.Fatalf("status=%d close=%v headers=%v", response.StatusCode, response.Close, response.Header)
					}
					id := response.Header.Get(requestIDHeader)
					if outcome != "id failure" && (id == "" || id == previousID) {
						t.Fatalf("missing or reused request ID %q", id)
					}
					previousID = id
					if status == 405 && response.Header.Get("Allow") != route.allow {
						t.Fatalf("Allow = %q", response.Header.Get("Allow"))
					}
					if method != "HEAD" {
						var payload map[string]any
						if err := json.Unmarshal(raw, &payload); err != nil {
							t.Fatal(err)
						}
						if outcome == "id failure" {
							if _, exists := payload["request_id"]; exists || id != "" {
								t.Fatal("failed random source fabricated a request ID")
							}
						} else if payload["request_id"] != id {
							t.Fatal("response request ID differs from header")
						}
						if code != "" {
							detail, ok := payload["error"].(map[string]any)
							if !ok || detail["code"] != code || len(payload) > 2 {
								t.Fatalf("error response = %v", payload)
							}
						}
					} else if len(raw) != 0 {
						t.Fatal("HEAD response must have no body")
					}
					if strings.Contains(string(raw), "secret-") {
						t.Fatal("response leaked input or internal error")
					}
				}
				lines := logLines(t, logs)
				if len(lines) != 2 || len(fake.queries()) != storeCalls {
					t.Fatalf("logs=%d, Store calls=%d, want 2/%d", len(lines), len(fake.queries()), storeCalls)
				}
				for _, call := range fake.queries() {
					if call.tenant != "local" || call.method != route.method {
						t.Fatalf("unexpected query = %+v", call)
					}
				}
				if strings.Contains(logs.String(), "secret-") {
					t.Fatal("log leaked secret input")
				}
				assertNoQueryWrites(t, fake)
			})
		}
	}
}

func TestQueryTCPDisconnectCancelsStore(t *testing.T) {
	for _, route := range queryRoutes {
		t.Run(route.method, func(t *testing.T) {
			release := make(chan struct{})
			fake := &contextQueryStore{
				fakeConversationStore: newFakeConversationStore(),
				started:               make(chan context.Context, 1), release: release,
			}
			logger, logs := capturedLogger()
			handler, err := newComponentHandler(nil, fake, logger, handlerTestConfig(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var writtenStatus int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorder := &statusRecorder{ResponseWriter: w}
				handler.serveWithIdentity(recorder, r)
				writtenStatus = recorder.status
				close(done)
			}))
			t.Cleanup(server.Close)
			// Release the Fake before server cleanup even when an assertion fails.
			t.Cleanup(func() { close(release) })
			conn, _ := dialQueryTCP(t, server)
			if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: test\r\n\r\n", route.path); err != nil {
				t.Fatal(err)
			}
			var ctx context.Context
			select {
			case ctx = <-fake.started:
			case <-time.After(2 * time.Second):
				t.Fatal("query did not reach Store")
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("disconnected client did not cancel Store")
			}
			lines := logLines(t, logs)
			if ctx.Err() != context.Canceled || writtenStatus != 0 || len(lines) != 1 {
				t.Fatalf("context=%v written status=%d logs=%v", ctx.Err(), writtenStatus, lines)
			}
			line := lines[0]
			if line["msg"] != route.msg || line["status"] != float64(0) || line["code"] != codeRequestCanceled {
				t.Fatalf("disconnect log = %v", line)
			}
			if _, exists := line["run_id"]; exists {
				t.Fatal("disconnected query logged unconfirmed run")
			}
			assertNoQueryWrites(t, fake.fakeConversationStore)
		})
	}
}

func TestQueriesConcurrentRequests(t *testing.T) {
	fake := newFakeConversationStore()
	fake.getResult.Run = store.Run{ID: "run_1", Status: store.RunStatusRunning}
	fake.messagePage = store.MessagePage{
		Messages:          []store.Message{{ID: "msg_1", Content: "secret-message"}},
		NextAfterSequence: 1,
	}
	fake.runsResult = []store.RunSummary{{ID: "secret-list-run", Status: store.RunStatusRunning}}
	handler := newConversationTestHandler(t, fake)
	logger, logs := capturedLogger()
	handler.logger = logger
	const count = 32
	done := make(chan *httptest.ResponseRecorder, count)
	for i := range count {
		go func() { done <- getQuery(handler, queryRoutes[i%len(queryRoutes)].path) }()
	}
	ids := make(map[string]bool, count)
	for range count {
		select {
		case rec := <-done:
			id := rec.Header().Get(requestIDHeader)
			var payload map[string]any
			decode(t, rec, &payload)
			if rec.Code != 200 || id == "" || ids[id] || payload["request_id"] != id {
				t.Fatalf("concurrent response status=%d id=%q", rec.Code, id)
			}
			ids[id] = true
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent queries did not finish")
		}
	}
	lines := logLines(t, logs)
	if len(lines) != count || len(fake.queries()) != count {
		t.Fatalf("log count=%d query count=%d", len(lines), len(fake.queries()))
	}
	for _, line := range lines {
		id, _ := line["request_id"].(string)
		if !ids[id] || line["status"] != float64(200) {
			t.Fatalf("duplicate or uncorrelated log = %v", line)
		}
		delete(ids, id)
	}
	if strings.Contains(logs.String(), "secret-") {
		t.Fatal("concurrent queries logged message or list contents")
	}
	assertNoQueryWrites(t, fake)
}
