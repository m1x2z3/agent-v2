package mcpserver

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type blockingLogStore struct{}

func (blockingLogStore) SearchErrorLogs(ctx context.Context, _ store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestMCPReaderDeadlineClassification(t *testing.T) {
	identity := testIdentity(t, fakeIdentityStore{role: store.RoleMaintainer})
	delegation, err := auth.NewMCPDelegation(identity, testMCPManager(t))
	if err != nil {
		t.Fatal(err)
	}
	issues, err := issue.NewReader(issueStoreFunc(func(ctx context.Context, _, _ string) (store.Issue, error) {
		<-ctx.Done()
		return store.Issue{}, ctx.Err()
	}), fakeAccess(true), 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	logs, err := errorlog.NewReader(blockingLogStore{}, fakeAccess(true), 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(identity, tool.NewExecutor(nil, identity, issues, nil, logs))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := mcpclient.NewClient(server.URL+"/mcp", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleMaintainer}, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, args string
		want       error
	}{
		{tool.NameGetIssue, `{"issue_id":"ISSUE-001"}`, tool.ErrIssueLookupFailed},
		{tool.NameSearchErrorLogs, `{"start_time":"2026-01-01T00:00:00Z","end_time":"2026-01-02T00:00:00Z"}`, errorlog.ErrSearchTimeout},
	} {
		result, err := client.InvokeTool(ctx, delegation, tc.name, []byte(tc.args))
		if !errors.Is(err, tc.want) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || len(result.Output) != 0 {
			t.Fatalf("%s 局部超时分类错误: %v", tc.name, err)
		}
	}
}

func TestFourToolAdaptersExposeStableMetadata(t *testing.T) {
	executor := testExecutor(t, store.RoleDeveloper, validTestIssue(), true)
	docs, err := NewSearchProjectDocsAdapter(executor)
	if err != nil {
		t.Fatal(err)
	}
	issues, err := NewGetIssueAdapter(executor)
	if err != nil {
		t.Fatal(err)
	}
	commits, err := NewListRecentCommitsAdapter(executor)
	if err != nil {
		t.Fatal(err)
	}
	logs, err := NewSearchErrorLogsAdapter(executor)
	if err != nil {
		t.Fatal(err)
	}
	for name, adapter := range map[string]*toolAdapter{
		tool.NameSearchProjectDocs: docs.adapter,
		tool.NameGetIssue:          issues.adapter,
		tool.NameListRecentCommits: commits.adapter,
		tool.NameSearchErrorLogs:   logs.adapter,
	} {
		definition := adapter.Tool()
		if definition.Name != name || definition.Description == "" || definition.InputSchema == nil {
			t.Fatalf("invalid adapter metadata for %s", name)
		}
	}
}
