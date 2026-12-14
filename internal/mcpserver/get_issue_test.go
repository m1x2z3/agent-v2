package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/issue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

func callGetIssue(t *testing.T, adapter *GetIssueAdapter, arguments string) *mcp.CallToolResult {
	t.Helper()
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: tool.NameGetIssue, Arguments: json.RawMessage(arguments)}}
	result, err := adapter.Handler()(context.Background(), req)
	if err != nil {
		t.Fatalf("handler error = %v", err)
	}
	return result
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) != 1 {
		t.Fatalf("content length = %d", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content type = %T", result.Content[0])
	}
	return text.Text
}

func TestGetIssueAdapterSuccessAndErrors(t *testing.T) {
	adapter, err := NewGetIssueAdapter(testExecutor(t, store.RoleDeveloper, validTestIssue(), true))
	if err != nil {
		t.Fatal(err)
	}
	if adapter.Tool().Name != tool.NameGetIssue || !strings.Contains(string(adapter.Tool().InputSchema.(json.RawMessage)), "additionalProperties") {
		t.Fatal("unexpected tool definition")
	}
	result := callGetIssue(t, adapter, `{"issue_id":"ISSUE-001"}`)
	if result.IsError {
		t.Fatalf("success marked error: %s", resultText(t, result))
	}
	var output map[string]any
	if err := json.Unmarshal([]byte(resultText(t, result)), &output); err != nil || output["found"] != true {
		t.Fatalf("output = %s", resultText(t, result))
	}

	for _, tc := range []struct {
		name      string
		role      store.MembershipRole
		arguments string
		item      *store.Issue
		approved  bool
		code      string
	}{
		{name: "invalid-arguments", role: store.RoleDeveloper, arguments: `{"issue_id":"ISSUE-001","extra":1}`, item: validTestIssue(), approved: true, code: "INVALID_ARGUMENTS"},
		{name: "missing-id", role: store.RoleDeveloper, arguments: `{}`, item: validTestIssue(), approved: true, code: "INVALID_ARGUMENTS"},
		{name: "duplicate-id", role: store.RoleDeveloper, arguments: `{"issue_id":"ISSUE-001","issue_id":"ISSUE-002"}`, item: validTestIssue(), approved: true, code: "INVALID_ARGUMENTS"},
		{name: "viewer", role: store.RoleViewer, arguments: `{"issue_id":"ISSUE-001"}`, item: validTestIssue(), approved: true, code: "PERMISSION_DENIED"},
		{name: "unapproved", role: store.RoleDeveloper, arguments: `{"issue_id":"ISSUE-001"}`, item: validTestIssue(), approved: false, code: "MODEL_ACCESS_NOT_APPROVED"},
		{name: "not-found", role: store.RoleDeveloper, arguments: `{"issue_id":"ISSUE-404"}`, item: nil, approved: true, code: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, err := NewGetIssueAdapter(testExecutor(t, tc.role, tc.item, tc.approved))
			if err != nil {
				t.Fatal(err)
			}
			result := callGetIssue(t, adapter, tc.arguments)
			if tc.code == "" {
				if result.IsError {
					t.Fatalf("not found should be successful result: %s", resultText(t, result))
				}
				var output map[string]any
				if err := json.Unmarshal([]byte(resultText(t, result)), &output); err != nil || output["found"] != false {
					t.Fatalf("not found output = %s", resultText(t, result))
				}
				return
			}
			if !result.IsError || !strings.Contains(resultText(t, result), tc.code) {
				t.Fatalf("result = %+v text=%s", result, resultText(t, result))
			}
		})
	}
}

func TestGetIssueAdapterRejectsWrongRequestAndNilExecutor(t *testing.T) {
	if _, err := NewGetIssueAdapter(nil); err == nil {
		t.Fatal("nil executor accepted")
	}
	adapter, err := NewGetIssueAdapter(testExecutor(t, store.RoleDeveloper, validTestIssue(), true))
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []*mcp.CallToolRequest{nil, {}, {Params: &mcp.CallToolParamsRaw{Name: "other"}}} {
		result, err := adapter.Handler()(context.Background(), request)
		if err != nil || result == nil || !result.IsError || !strings.Contains(resultText(t, result), "INVALID_ARGUMENTS") {
			t.Fatalf("invalid request result = %+v, %v", result, err)
		}
	}
}

func TestGetIssueAdapterAllowsDeveloperAndAbove(t *testing.T) {
	for _, role := range []store.MembershipRole{store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
		t.Run(string(role), func(t *testing.T) {
			adapter, err := NewGetIssueAdapter(testExecutor(t, role, validTestIssue(), true))
			if err != nil {
				t.Fatal(err)
			}
			result := callGetIssue(t, adapter, `{"issue_id":"ISSUE-001"}`)
			if result.IsError {
				t.Fatalf("%s rejected: %s", role, resultText(t, result))
			}
		})
	}
}

func TestGetIssueAdapterInnerCancelReturnsError(t *testing.T) {
	reader, err := issue.NewReader(fakeIssueStore{err: context.Canceled}, fakeAccess(true), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	exec := tool.NewExecutor(nil, fakeRechecker{}, reader, nil, nil)
	adapter, err := NewGetIssueAdapter(exec)
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Handler()(context.Background(), &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Name: tool.NameGetIssue, Arguments: json.RawMessage(`{"issue_id":"ISSUE-001"}`)},
	})
	if result != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("inner cancel = result %v, err %v", result, err)
	}
}
