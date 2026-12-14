package agent

import (
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/tool"
)

func TestMCPDispatcherCatalog(t *testing.T) {
	client, delegation := &mcpclient.Client{}, &auth.MCPDelegation{}
	for _, local := range []*tool.Executor{
		tool.NewExecutor(&document.Searcher{}, nil, nil, nil, nil),
		tool.NewExecutor(nil, nil, &issue.Reader{}, nil, nil),
	} {
		if _, err := newMCPToolDispatcher(local, client, delegation); err == nil {
			t.Fatal("允许重复装配本地与远端工具")
		}
	}
	local := tool.NewExecutor(nil, nil, nil, &gitrepo.Reader{}, &errorlog.Reader{})
	dispatcher, err := newMCPToolDispatcher(local, client, delegation)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{tool.NameGetCurrentTime, tool.NameSearchProjectDocs, tool.NameGetIssue, tool.NameListRecentCommits, tool.NameSearchErrorLogs}
	for range 2 {
		got := dispatcher.Definitions()
		if len(got) != len(want) {
			t.Fatal("目录数量不正确")
		}
		for i, name := range want {
			if got[i].Name != name {
				t.Fatalf("目录位置 %d 不正确", i)
			}
			got[i].Name = ""
		}
	}
}
