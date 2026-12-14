package mcpclient

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/issue"
	"agent-v2/internal/tool"
)

func TestRemoteErrorForUsesSelectedTool(t *testing.T) {
	cases := []struct {
		name string
		code string
		want error
	}{
		{"docs-approval", "MODEL_ACCESS_NOT_APPROVED", document.ErrModelAccessNotApproved},
		{"issue-approval", "MODEL_ACCESS_NOT_APPROVED", issue.ErrModelAccessNotApproved},
		{"git-approval", "MODEL_ACCESS_NOT_APPROVED", gitrepo.ErrModelAccessNotApproved},
		{"logs-approval", "MODEL_ACCESS_NOT_APPROVED", errorlog.ErrModelAccessNotApproved},
		{"git-unavailable", "REPOSITORY_UNAVAILABLE", gitrepo.ErrRepositoryUnavailable},
		{"git-timeout", "GIT_READ_TIMEOUT", gitrepo.ErrGitReadTimeout},
		{"git-lookup", "COMMIT_LOOKUP_FAILED", tool.ErrCommitLookupFailed},
		{"log-timeout", "ERROR_LOG_SEARCH_TIMEOUT", errorlog.ErrSearchTimeout},
		{"log-lookup", "ERROR_LOG_SEARCH_FAILED", tool.ErrErrorLogSearchFailed},
		{"issue-lookup", "ISSUE_LOOKUP_FAILED", tool.ErrIssueLookupFailed},
	}
	tools := map[string]string{
		"docs-approval": tool.NameSearchProjectDocs, "issue-approval": tool.NameGetIssue,
		"git-approval": tool.NameListRecentCommits, "logs-approval": tool.NameSearchErrorLogs,
		"git-unavailable": tool.NameListRecentCommits, "git-timeout": tool.NameListRecentCommits,
		"git-lookup": tool.NameListRecentCommits, "log-timeout": tool.NameSearchErrorLogs,
		"log-lookup": tool.NameSearchErrorLogs, "issue-lookup": tool.NameGetIssue,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"error":{"code":"` + tc.code + `","message":"fixture"}}`)
			if err := remoteErrorFor(tools[tc.name], string(payload)); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	if err := remoteErrorFor(tool.NameSearchProjectDocs, `{"error":{"code":"GIT_READ_TIMEOUT","message":"fixture"}}`); !errors.Is(err, ErrInvalidRemoteResult) {
		t.Fatalf("cross-tool error accepted: %v", err)
	}
}

func TestValidKnownToolSchemas(t *testing.T) {
	cases := map[string]json.RawMessage{
		tool.NameSearchProjectDocs: tool.SearchProjectDocsInputSchema(),
		tool.NameGetIssue:          tool.GetIssueInputSchema(),
		tool.NameListRecentCommits: tool.ListRecentCommitsInputSchema(),
		tool.NameSearchErrorLogs:   tool.SearchErrorLogsInputSchema(),
	}
	for name, raw := range cases {
		var schema any
		if err := json.Unmarshal(raw, &schema); err != nil || !validToolSchema(name, schema) {
			t.Fatalf("schema %s rejected: %v", name, err)
		}
	}
}

func TestSelectedCatalogBeforeAndAfterSDK(t *testing.T) {
	msg, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, valid bool, items ...*mcp.Tool) {
		t.Helper()
		page := &mcp.ListToolsResult{Tools: items}
		data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": page})
		if err != nil {
			t.Fatal(err)
		}
		transport := &Transport{expectedTool: name}
		for _, e := range []error{transport.checkResponse(msg.(*jsonrpc.Request), 200, data), validateCatalogFor(page, name)} {
			if valid && e != nil || !valid && !errors.Is(e, ErrToolCatalog) {
				t.Fatalf("%s valid=%v: %v", name, valid, e)
			}
		}
	}
	item := func(name string, raw json.RawMessage) *mcp.Tool {
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		return &mcp.Tool{Name: name, InputSchema: schema}
	}
	docs := item(tool.NameSearchProjectDocs, tool.SearchProjectDocsInputSchema())
	check(docs.Name, true, docs)
	duplicate := item(docs.Name, tool.SearchProjectDocsInputSchema())
	duplicate.InputSchema.(map[string]any)["properties"].(map[string]any)["query"].(map[string]any)["x-mcp-header"] = "invalid"
	check(docs.Name, false, docs, duplicate)
	check(docs.Name, false, duplicate)
	issue := &mcp.Tool{Name: tool.NameGetIssue, InputSchema: map[string]any{"type": "object"}}
	check(docs.Name, true, docs, issue)
	check(docs.Name, false, issue)
	logs := item(tool.NameSearchErrorLogs, tool.SearchErrorLogsInputSchema())
	schema := logs.InputSchema.(map[string]any)
	schema["required"] = []any{"end_time", "start_time"}
	check(logs.Name, true, logs)
	schema["required"] = []any{"start_time", "start_time", "end_time"}
	check(logs.Name, false, logs)
	for _, limit := range []any{float64(21), "20", nil} {
		git := item(tool.NameListRecentCommits, tool.ListRecentCommitsInputSchema())
		prop := git.InputSchema.(map[string]any)["properties"].(map[string]any)["limit"].(map[string]any)
		prop["maximum"] = limit
		if limit == nil {
			delete(prop, "maximum")
		}
		check(git.Name, false, git)
	}
}
