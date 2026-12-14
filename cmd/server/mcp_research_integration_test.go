package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/config"
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
	"agent-v2/internal/tool"
)

type researchCounts struct {
	requests, discover, list, docs, issues, git, logs int
}

// 只转发到本次测试创建的进程。只计白名单方法与名称，不采集凭证、正文或未知名称。
func observeResearchMCP(t *testing.T, process *mcpTestProcess) (string, func() researchCounts) {
	t.Helper()
	target := &url.URL{Scheme: "http", Host: process.addr}
	transport := &http.Transport{Proxy: nil, DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	var mu sync.Mutex
	var counts researchCounts
	server := httptest.NewServer(&httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target)
			mu.Lock()
			defer mu.Unlock()
			counts.requests++
			switch p.In.Header.Get("Mcp-Method") {
			case "server/discover":
				counts.discover++
			case "tools/list":
				counts.list++
			case "tools/call":
				switch p.In.Header.Get("Mcp-Name") {
				case tool.NameSearchProjectDocs:
					counts.docs++
				case tool.NameGetIssue:
					counts.issues++
				case tool.NameListRecentCommits:
					counts.git++
				case tool.NameSearchErrorLogs:
					counts.logs++
				default:
					t.Error("出现非白名单工具")
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	})
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), func() researchCounts { mu.Lock(); defer mu.Unlock(); return counts }
}

// 只模拟模型决策；工具结果、授权、向量 SQL 和 Run 快照均由生产链生成。
func researchDialogue(t *testing.T) (string, func(...string), func() int) {
	t.Helper()
	var mu sync.Mutex
	var replies []string
	count := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		count++
		if r.URL.Path != "/v1/chat/completions" || len(replies) == 0 {
			t.Error("意外的对话请求")
			w.WriteHeader(500)
			return
		}
		content := replies[0]
		replies = replies[1:]
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}}})
	}))
	t.Cleanup(s.Close)
	prepare := func(next ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(replies) != 0 {
			t.Fatal("模型脚本未执行完")
		}
		replies = next
	}
	t.Cleanup(func() { prepare() })
	return s.URL, prepare, func() int { mu.Lock(); defer mu.Unlock(); return count }
}

func TestMCPResearchDebugFlow(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("未配置 DATABASE_TEST_URL，双进程和 pgvector 验收未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	st, _, isolated := restartDatabase(t, dsn, &children)
	apiBinary, mcpBinary := buildRestartServer(t), buildMCPRestartServer(t)
	embed := &documentAgentFake{}
	embeddingServer := httptest.NewServer(embed)
	t.Cleanup(embeddingServer.Close)
	cfg := agentBuildConfig(embeddingServer.URL).Embedding
	dialogue, prepare, modelCalls := researchDialogue(t)
	const source = "# Example\nMCP fixture"
	const analysis = `{"summary":"合成查询"}`
	const search = `{"action":"call_tool","tool_name":"search_project_docs","arguments":{"query":"fixture"}}`
	const lookup = `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`
	const finish = `{"action":"answer"}`
	const answer = `{"answer":"已查询。"}`
	auto := map[string]any{"question": restartQuery, "mode": "auto"}
	docs := map[string]any{"question": restartQuery, "mode": "documents"}
	issues := issue.DemoIssues("local")
	issueApproval := issueProcessApproval(t, issues[0])
	docApproval := fixtureModelAccess(t, cfg, map[string]string{"guide": source})
	embeddingEnv := "EMBEDDING_BASE_URL=" + embeddingServer.URL
	// 先不给 MCP 批准。仅重启 API 并注入两份批准仍必须拒绝，且不得执行向量请求。
	disabled := startMCPTestProcess(t, mcpBinary, isolated, "", embeddingEnv)
	start := func(addr string, extra ...string) (*restartProcess, *restartAPI) {
		t.Helper()
		p := startRestartServer(t, &children, apiBinary, isolated, dialogue, restartKey, restartModel, append(extra, "MCP_ADDR="+addr)...)
		return p, newAuthorizedRestartAPI(t, p.url, st)
	}
	before, owner := start(disabled.addr)
	if _, err := st.SeedIssues(t.Context(), "local", issues); err != nil {
		t.Fatal(err)
	}
	for _, approval := range []bool{false, true} {
		if approval {
			before.stop(t)
			before, owner = start(disabled.addr, docApproval, issueApproval)
		}
		for _, decision := range []string{search, lookup} {
			prepare(analysis, decision)
			owner.request(t, "POST", "/agent", "", auto, 403)
		}
	}
	embed.assertCounts(t, documentAgentCounts{})
	before.stop(t)
	disabled.stop(t)

	gitEnv, logEnv, head := seedResearchTools(t, st)
	remote := startMCPTestProcess(t, mcpBinary, isolated, issueApproval, embeddingEnv, docApproval, gitEnv, logEnv)
	addr, counts := observeResearchMCP(t, remote)
	_, api := start(addr, gitEnv, logEnv)
	conversation := api.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conversation, "id") + "/runs"
	const analyzeDocs = `{"summary":"合成查询","search_query":"fixture"}`
	prepare(analyzeDocs)
	empty := api.request(t, "POST", "/agent", "", docs, 200)
	restartEqual(t, "空结果拒答", empty["document_answer"], map[string]any{"status": "refused", "reason": "no_results", "citations": []any{}})
	if counts().docs != 1 {
		t.Fatal("空结果未经过一次文档调用")
	}
	importer, err := document.NewImporter(st, cfg, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	published, err := importer.Import(t.Context(), "local", "guide", source, document.FormatMarkdown)
	if err != nil || published.ChunkCount != 1 {
		t.Fatal("合成文档导入失败")
	}
	// 空结果检索和导入各调用一次；单跑子用例时，只累计实际执行的检索。
	wantEmbedding := documentAgentCounts{tags: 2, embeds: 2}
	embed.assertCounts(t, wantEmbedding)
	chunks, err := document.Split(source, document.FormatMarkdown)
	if err != nil || len(chunks) != 1 {
		t.Fatal("合成文档切分失败")
	}
	chunk := chunks[0]
	citation := documentAgentJSON(t, map[string]any{"document_id": "guide", "version_id": published.VersionID, "sequence": chunk.Sequence,
		"heading_path": chunk.HeadingPath, "start_byte": chunk.StartByte, "end_byte": chunk.EndByte, "start_line": chunk.StartLine, "end_line": chunk.EndLine})
	type snapshot struct {
		key               string
		payload, response map[string]any
	}
	var saved []snapshot
	for _, mode := range []string{"auto", "documents"} {
		t.Run(mode, func(t *testing.T) {
			payload := auto
			want := counts()
			want.docs++
			if mode == "auto" {
				prepare(analysis, search, lookup, finish, answer)
				want.issues++
			} else {
				payload = docs
				prepare(analyzeDocs, `{"status":"answered","answer":"已查询。","citations":[{"document_id":"guide","version_id":"`+published.VersionID+`","sequence":1}]}`)
			}
			key := restartIdem + "-" + mode
			run := api.request(t, "POST", path, key, payload, 201)
			id := restartString(t, run, "run_id")
			result, err := st.GetRunResult(t.Context(), "local", "user-1", id)
			if err != nil || result.Run.Status != store.RunStatusSucceeded || len(result.ToolCalls) == 0 || result.ToolCalls[0].ToolName != tool.NameSearchProjectDocs ||
				!strings.Contains(string(result.ToolCalls[0].Output), published.VersionID) {
				t.Fatal("文档快照缺失")
			}
			if mode == "auto" {
				if len(result.ToolCalls) != 2 || result.ToolCalls[1].ToolName != tool.NameGetIssue || !strings.Contains(string(result.ToolCalls[1].Output), issues[0].Description) {
					t.Fatal("工单快照缺失")
				}
			} else {
				if len(result.ToolCalls) != 1 {
					t.Fatal("文档模式发生额外调用")
				}
				meta := map[string]any{"status": "answered", "citations": []any{citation}}
				restartEqual(t, "引用来源", run["document_answer"], meta)
				restartEqual(t, "持久化引用", documentAgentJSON(t, result.Run.DocumentAnswer), meta)
			}
			got := counts()
			if got.docs != want.docs || got.issues != want.issues || got.logs != 0 || got.git != 0 {
				t.Fatalf("实际 MCP 调用次数错误: %+v", got)
			}
			wantEmbedding = wantEmbedding.plus(0, 1, 1)
			embed.assertCounts(t, wantEmbedding)
			replay := withoutRestartRequestID(run)
			replay["created"] = false
			saved = append(saved, snapshot{key, payload, replay})
		})
	}
	if t.Failed() {
		return
	}
	direct := counts()
	checkResearchClient(t, st, addr, head)
	if counts().git != direct.git+2 || counts().logs != direct.logs+3 {
		t.Fatalf("直调次数异常: %+v", counts())
	}
	remote.stop(t)
	// 历史读取和重放不需要有效的远端服务；即便一次失败的发现请求也会改变计数。
	previous, n := counts(), modelCalls()
	for _, s := range saved {
		replay := api.request(t, "POST", path, s.key, s.payload, 200)
		detail := api.request(t, "GET", "/runs/"+restartString(t, s.response, "run_id"), "", nil, 200)
		restartEqual(t, "重放", withoutRestartRequestID(replay), s.response)
		restartEqual(t, "查询", withoutRestartRequestID(detail), s.response)
	}
	if counts() != previous || modelCalls() != n {
		t.Fatal("重放或查询触发外部请求")
	}
	prepare(analysis, `{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
		`{"action":"call_tool","tool_name":"list_recent_commits","arguments":{"repository_id":"repo-a"}}`,
		`{"action":"call_tool","tool_name":"search_error_logs","arguments":`+logProcessArguments+`}`, finish, answer)
	local := api.request(t, "POST", "/agent", "", auto, 200)
	if len(restartObjects(t, local, "tool_calls")) != 3 || counts() != previous {
		t.Fatal("本地工具经过了 MCP")
	}
	for _, decision := range []string{search, lookup} {
		prepare(analysis, decision)
		api.request(t, "POST", "/agent", "", auto, 502)
	}
	if counts().requests != previous.requests+2 {
		t.Fatal("停服后调用旁路或重试")
	}
	embed.assertCounts(t, wantEmbedding)

	// 单独的受控目录只公布文档。缺字段的证据必须在回答模型和成功快照之前被拒绝。
	t.Run("invalid_evidence", func(t *testing.T) {
		var calls atomic.Int32
		srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
		srv.AddTool(&mcp.Tool{Name: tool.NameSearchProjectDocs, InputSchema: tool.SearchProjectDocsInputSchema()}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			raw := `{"documents":[{"document_id":"guide","version_id":"` + published.VersionID + `","sequence":1,"heading_path":null,"start_byte":0,"end_byte":1,"start_line":1,"end_line":1,"content":"x"}],"truncated":false}`
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: raw}}}, nil
		})
		bad := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		defer bad.Close()
		_, client := start(bad.Listener.Addr().String())
		prepare(analyzeDocs)
		startCalls := modelCalls()
		failed := client.request(t, "POST", path, "invalid-evidence", docs, 502)
		result, err := st.GetRunResult(t.Context(), "local", "user-1", restartString(t, failed, "run_id"))
		if err != nil || result.Run.Status != store.RunStatusFailed || result.Run.ErrorCode != "AGENT_FAILED" || len(result.ToolCalls) != 0 ||
			result.Run.DocumentAnswer != nil || calls.Load() != 1 || modelCalls() != startCalls+1 {
			t.Fatal("非法证据未安全收尾")
		}
	})
}

func seedResearchTools(t *testing.T, st *store.Store) (string, string, string) {
	t.Helper()
	ctx := t.Context()
	if err := st.CreateTenant(ctx, store.CreateTenantParams{TenantID: "team-b", Name: "Other", CreatedBy: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMembership(ctx, "user-1", "team-b", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	// 两团队使用相同日志内容，只有 local 获得批准。相同内容哈希不能替代团队授权。
	logs := errorlog.DemoLogs("local")
	for _, team := range []string{"local", "team-b"} {
		rows := append([]store.ErrorLog(nil), logs...)
		for i := range rows {
			rows[i].TenantID = team
		}
		if _, err := st.SeedErrorLogs(ctx, team, rows); err != nil {
			t.Fatal(err)
		}
	}
	dir := testutil.Repository(t, "research fixture")
	head := testutil.Git(t, dir, "rev-parse", "HEAD")
	location, err := gitrepo.ResolveDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterGitRepository(ctx, store.GitRepositoryRegistration{RepositoryID: "repo-a", TenantID: "local", Name: "Fixture",
		LocalPath: location.CanonicalPath, DirectoryIdentity: location.Identity}); err != nil {
		t.Fatal(err)
	}
	approval, err := json.Marshal([]config.GitModelAccessApproval{{TenantID: "local", RepositoryID: "repo-a", CommitID: head}})
	if err != nil {
		t.Fatal(err)
	}
	return "GIT_MODEL_ACCESS_ALLOWLIST=" + string(approval), "ERROR_LOG_MODEL_ACCESS_ALLOWLIST=" + logProcessApproval(t, recentLogFixture(logs)), head
}

func checkResearchClient(t *testing.T, st *store.Store, addr, head string) {
	t.Helper()
	manager, err := auth.NewMCPTokenManager(testMCPConfig(addr).JWT)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewIdentityService(st, manager)
	if err != nil {
		t.Fatal(err)
	}
	delegation, err := auth.NewMCPDelegation(identity, manager)
	if err != nil {
		t.Fatal(err)
	}
	client, err := mcpclient.NewClient("http://"+addr+"/mcp", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	check := func(team, name, args string, want error) tool.Result {
		t.Helper()
		user, err := st.GetUserIdentity(t.Context(), "user-1", team)
		if err != nil || user.Membership == nil {
			t.Fatal("测试用户缺少成员关系")
		}
		ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{UserID: user.UserID, Username: user.Username, Membership: *user.Membership, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.InvokeTool(ctx, delegation, name, []byte(args))
		if !errors.Is(err, want) || want != nil && len(got.Output) != 0 {
			t.Fatalf("%s 直调分类错误: %v", name, err)
		}
		return got
	}
	const gitArgs = `{"repository_id":"repo-a"}`
	if !strings.Contains(string(check("local", tool.NameListRecentCommits, gitArgs, nil).Output), head) {
		t.Fatal("提交不匹配")
	}
	check("team-b", tool.NameListRecentCommits, gitArgs, gitrepo.ErrRepositoryUnavailable)
	check("team-b", tool.NameSearchErrorLogs, logProcessArguments, errorlog.ErrModelAccessNotApproved)
	check("team-b", tool.NameSearchProjectDocs, `{"query":"fixture"}`, document.ErrModelAccessNotApproved)
	if !strings.Contains(string(check("team-b", tool.NameGetIssue, `{"issue_id":"ISSUE-001"}`, nil).Output), `"found":false`) {
		t.Fatal("跨团队读取了工单")
	}
	for _, role := range []store.MembershipRole{store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
		if err := st.SetMembership(t.Context(), "user-1", "local", role); err != nil {
			t.Fatal(err)
		}
		if role == store.RoleDeveloper {
			check("local", tool.NameSearchErrorLogs, logProcessArguments, auth.ErrPermissionDenied)
			continue
		}
		result := check("local", tool.NameSearchErrorLogs, logProcessArguments, nil)
		restartEqual(t, "直调日志", documentAgentJSON(t, result.Output), logProcessOutput(t, recentLogFixture(errorlog.DemoLogs("local"))))
	}
}
