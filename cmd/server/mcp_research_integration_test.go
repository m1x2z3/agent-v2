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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

// 定长值快照可直接用于重放前后对照。事件只取白名单常量，不保存原始头。
type researchTrace struct {
	n      int
	events [128]string
}

func (after researchTrace) requireEvents(t *testing.T, before researchTrace, events ...string) {
	t.Helper()
	if after.n != before.n+len(events) || !slices.Equal(after.events[before.n:after.n], events) {
		t.Fatalf("MCP 方法顺序或请求增量错误：实际 %d，期望 %d", after.n-before.n, len(events))
	}
}

func (after researchTrace) requireTools(t *testing.T, before researchTrace, names ...string) {
	t.Helper()
	var events []string
	for _, name := range names {
		events = append(events, "server/discover", "tools/list", name)
	}
	after.requireEvents(t, before, events...)
}

// 只转发到本次测试创建的进程。只计白名单方法与名称，不采集凭证、正文或未知名称。
func observeResearchMCP(t *testing.T, process *mcpTestProcess) (string, func() researchTrace) {
	t.Helper()
	target := &url.URL{Scheme: "http", Host: process.addr}
	transport := &http.Transport{Proxy: nil, DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	var mu sync.Mutex
	var trace researchTrace
	server := httptest.NewServer(&httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target)
			mu.Lock()
			defer mu.Unlock()
			if trace.n == len(trace.events) {
				t.Error("MCP 请求观察超限")
				return
			}
			event := p.In.Header.Get("Mcp-Method")
			switch event {
			case "server/discover", "tools/list":
			case "tools/call":
				event = p.In.Header.Get("Mcp-Name")
				switch event {
				case tool.NameSearchProjectDocs, tool.NameGetIssue, tool.NameListRecentCommits, tool.NameSearchErrorLogs:
				default:
					t.Error("出现非白名单工具")
					return
				}
			default:
				t.Error("出现非预期 MCP 方法")
				return
			}
			trace.events[trace.n] = event
			trace.n++
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	})
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), func() researchTrace { mu.Lock(); defer mu.Unlock(); return trace }
}

// 所有夹具写完后再安装探针。语句级触发器能观察零行更新，序列能保留回滚前的写尝试。
func workflowWriteProbe(t *testing.T, db *pgx.Conn) func(string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := db.Exec(ctx, `create sequence approval_attempts;
		create sequence issue_attempts;
		create function count_workflow_write() returns trigger language plpgsql as $$
		begin perform nextval(TG_ARGV[0]::regclass); return null; end;$$;
		create trigger approval_write before insert or update or delete or truncate on approvals
		for each statement execute function count_workflow_write('approval_attempts');
		create trigger issue_write before insert or update or delete or truncate on issues
		for each statement execute function count_workflow_write('issue_attempts')`); err != nil {
		t.Fatal("安装只读探针失败")
	}
	type snapshot struct {
		approvals, issues       int64
		approvalRows, issueRows string
	}
	read := func() snapshot {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var s snapshot
		err := db.QueryRow(ctx, `select
			(select case when is_called then last_value else 0 end from approval_attempts),
			(select case when is_called then last_value else 0 end from issue_attempts),
			(select coalesce(jsonb_agg(a order by tenant_id,approval_id),'[]'::jsonb)::text from approvals a),
			(select coalesce(jsonb_agg(i order by tenant_id,issue_id),'[]'::jsonb)::text from issues i)`).
			Scan(&s.approvals, &s.issues, &s.approvalRows, &s.issueRows)
		if err != nil {
			t.Fatal("获取只读探针快照失败")
		}
		return s
	}
	base := read()
	if base.approvals != 0 || base.issues != 0 {
		t.Fatal("只读探针初始计数错误")
	}
	base.approvals++
	if _, err := db.Exec(ctx, `update approvals set status=status where false`); err != nil || read() != base {
		t.Fatal("审批探针阳性对照失败")
	}
	base.issues++
	if _, err := db.Exec(ctx, `update issues set title=title where false`); err != nil || read() != base {
		t.Fatal("工单探针阳性对照失败")
	}
	t.Log("审批、工单阳性对照：(0,0) -> (1,0) -> (1,1)")
	return func(name string) {
		t.Helper()
		if read() != base {
			t.Fatalf("%s: 出现写尝试或双表快照发生变化", name)
		}
		t.Logf("%s: 审批、工单写尝试增量 (0,0)，快照不变", name)
	}
}

func TestWorkflowReadOnlyBoundary(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("未配置 DATABASE_TEST_URL，双表只读探针未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	var children []*restartProcess
	st, observer, isolated := restartDatabase(t, dsn, &children)
	checkResearchAPILogsOnExit(t, &children, isolated)
	model := researchDialogue(t)
	embed := &documentAgentFake{}
	embeddingServer := httptest.NewServer(embed)
	t.Cleanup(embeddingServer.Close)
	docApproval := fixtureModelAccess(t, agentBuildConfig(embeddingServer.URL).Embedding, map[string]string{"guide": "# Example\nMCP fixture"})
	remote := startMCPTestProcess(t, buildMCPRestartServer(t), isolated, issueProcessApproval(t, issue.DemoIssues("local")[0]),
		"EMBEDDING_BASE_URL="+embeddingServer.URL, docApproval)
	addr, trace := observeResearchMCP(t, remote)
	server := startRestartServer(t, &children, buildRestartServer(t), isolated, model.url, restartKey, restartModel, "MCP_ADDR="+addr)
	api := newAuthorizedRestartAPI(t, server.url, st)
	ctx := t.Context()
	if err := st.CreateTenant(ctx, store.CreateTenantParams{TenantID: "team-b", Name: "Other", CreatedBy: "user-1"}); err != nil {
		t.Fatal("创建第二个团队失败")
	}
	if err := st.SetMembership(ctx, "user-1", "team-b", store.RoleAdmin); err != nil {
		t.Fatal("设置第二个团队成员失败")
	}
	for _, team := range []string{"local", "team-b"} {
		if _, err := st.SeedIssues(ctx, team, issue.DemoIssues(team)[:1]); err != nil {
			t.Fatal("导入合成工单失败")
		}
	}
	other := researchTeamB(t, server.url)
	conversation := api.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conversation, "id") + "/runs"
	checkTables := workflowWriteProbe(t, observer)
	before, n := trace(), model.count()
	check := func(name string, calls int, tools ...string) {
		t.Helper()
		after := trace()
		after.requireTools(t, before, tools...)
		if model.count()-n != calls {
			t.Fatalf("%s: 对话次数不符", name)
		}
		checkTables(name)
		before, n = after, model.count()
	}
	const analysis = `{"summary":"合成查询"}`
	const lookup = `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`
	auto := map[string]any{"question": restartQuery, "mode": "auto"}
	model.prepare(t, analysis, lookup, `{"action":"answer"}`, `{"answer":"已查询。"}`)
	run := api.request(t, "POST", path, restartIdem, auto, 201)
	restartEqual(t, "只读成功", run["status"], "succeeded")
	check("auto", 4, tool.NameGetIssue)
	checkResearchReplay(t, api, path, restartIdem, auto, run)
	check("success_replay", 0)

	model.prepare(t, analysis, lookup)
	denied := other.request(t, "POST", "/agent", "", auto, 403)
	restartEqual(t, "另一团队未批准外发", denied["error"], map[string]any{
		"code": "MODEL_ACCESS_NOT_APPROVED", "message": "model access is not approved",
	})
	if len(denied) != 3 {
		t.Fatal("外发拒绝包含额外响应字段")
	}
	check("other_team", 2, tool.NameGetIssue)

	model.prepare(t, `{"summary":"合成查询","search_query":"fixture"}`)
	empty := api.request(t, "POST", "/agent", "", map[string]any{"question": restartQuery, "mode": "documents"}, 200)
	restartEqual(t, "空结果拒答", empty["document_answer"], map[string]any{"status": "refused", "reason": "no_results", "citations": []any{}})
	check("documents", 1, tool.NameSearchProjectDocs)

	const failedKey = restartIdem + "-write"
	model.prepare(t, analysis, `{"action":"call_tool","tool_name":"create_issue","arguments":{}}`)
	failed := api.request(t, "POST", path, failedKey, auto, 502)
	restartErrorCode(t, failed, "AGENT_FAILED")
	checkResearchFailure(t, st, failed, "AGENT_FAILED")
	check("reject_write", 2)
	checkResearchFailedReplay(t, api, path, failedKey, auto, failed, "AGENT_FAILED")
	check("failed_replay", 0)
	embed.assertCounts(t, documentAgentCounts{tags: 1, embeds: 1})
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
	st, observer, isolated := restartDatabase(t, dsn, &children)
	checkResearchAPILogsOnExit(t, &children, isolated)
	apiBinary, mcpBinary := buildRestartServer(t), buildMCPRestartServer(t)
	embed := &documentAgentFake{}
	embeddingServer := httptest.NewServer(embed)
	t.Cleanup(embeddingServer.Close)
	cfg := agentBuildConfig(embeddingServer.URL).Embedding
	model := researchDialogue(t)
	const source = "# Example\nMCP fixture private-team-A"
	const analysis = `{"summary":"合成查询"}`
	const search = `{"action":"call_tool","tool_name":"search_project_docs","arguments":{"query":"fixture"}}`
	const lookup = `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`
	const finish = `{"action":"answer"}`
	const answer = `{"answer":"已查询。"}`
	auto := map[string]any{"question": restartQuery, "mode": "auto"}
	docs := map[string]any{"question": restartQuery, "mode": "documents"}
	localIssue := issue.DemoIssues("local")[0]
	localIssue.Title, localIssue.Description = "private-team-A-title", "private-team-A-issue"
	issueApproval := issueProcessApproval(t, localIssue)
	docApproval := fixtureModelAccess(t, cfg, map[string]string{"guide": source})
	embeddingEnv := "EMBEDDING_BASE_URL=" + embeddingServer.URL
	// 先不给 MCP 批准。仅重启 API 并注入两份批准仍必须拒绝，且不得执行向量请求。
	disabled := startMCPTestProcess(t, mcpBinary, isolated, "", embeddingEnv)
	start := func(t *testing.T, addr string, extra ...string) (*restartProcess, *restartAPI) {
		t.Helper()
		p := startRestartServer(t, &children, apiBinary, isolated, model.url, restartKey, restartModel, append(extra, "MCP_ADDR="+addr)...)
		return p, newAuthorizedRestartAPI(t, p.url, st)
	}
	before, owner := start(t, disabled.addr)
	if _, err := st.SeedIssues(t.Context(), "local", []store.Issue{localIssue}); err != nil {
		t.Fatal("合成工单导入失败")
	}
	for _, approval := range []bool{false, true} {
		if approval {
			before.stop(t)
			before, owner = start(t, disabled.addr, docApproval, issueApproval)
		}
		for _, decision := range []string{search, lookup} {
			model.prepare(t, analysis, decision)
			owner.request(t, "POST", "/agent", "", auto, 403)
		}
	}
	embed.assertCounts(t, documentAgentCounts{})
	before.stop(t)
	disabled.stop(t)

	gitEnv, logEnv, head, repoDir := seedResearchTools(t, st)
	remote := startMCPTestProcess(t, mcpBinary, isolated, issueApproval, embeddingEnv, docApproval, gitEnv, logEnv)
	addr, counts := observeResearchMCP(t, remote)
	_, api := start(t, addr, gitEnv, logEnv)
	conversation := api.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conversation, "id") + "/runs"
	const analyzeDocs = `{"summary":"合成查询","search_query":"fixture"}`
	model.prepare(t, analyzeDocs)
	empty := api.request(t, "POST", "/agent", "", docs, 200)
	restartEqual(t, "空结果拒答", empty["document_answer"], map[string]any{"status": "refused", "reason": "no_results", "citations": []any{}})
	counts().requireTools(t, researchTrace{}, tool.NameSearchProjectDocs)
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
	evidence, citation := researchEvidence(t, source, published.VersionID, localIssue)
	resources := researchResources(t, observer, repoDir)
	if resources["head"] != head || resources["worktree"] != "" {
		t.Fatal("临时 Git 初始状态不符")
	}
	// 两团队共用同一成功脚本和问题，但逐轮输入、出站顺序和快照分别按当前团队核验。
	joint := func(t *testing.T, client *restartAPI, trace func() researchTrace, team, endpoint, key string, want []researchCall, metered bool) map[string]any {
		t.Helper()
		before, n, v := trace(), model.count(), embed.counts(t)
		model.expect(t, want, metered, analysis, search, lookup, finish, answer)
		status := http.StatusCreated
		if endpoint == "/agent" {
			status = http.StatusOK
		}
		result := client.request(t, "POST", endpoint, key, auto, status)
		trace().requireTools(t, before, tool.NameSearchProjectDocs, tool.NameGetIssue)
		embed.assertCounts(t, v.plus(0, 1, 1))
		if model.count() != n+5 {
			t.Fatal("联合查询对话次数不符")
		}
		checkResearchSuccess(t, st, team, result, want, metered, endpoint == "/agent")
		return result
	}
	type snapshot struct {
		key               string
		payload, response map[string]any
	}
	var saved []snapshot
	t.Run("auto", func(t *testing.T) {
		key := restartIdem + "-auto"
		run := joint(t, api, counts, "local", path, key, evidence, false)
		wantEmbedding = wantEmbedding.plus(0, 1, 1)
		saved = append(saved, snapshot{key, auto, run})
	})
	t.Run("documents", func(t *testing.T) {
		before, n := counts(), model.count()
		model.expect(t, evidence[:1], false, analyzeDocs, `{"status":"answered","answer":"已查询。","citations":[{"document_id":"guide","version_id":"`+published.VersionID+`","sequence":1}]}`)
		key := restartIdem + "-documents"
		run := api.request(t, "POST", path, key, docs, 201)
		counts().requireTools(t, before, tool.NameSearchProjectDocs)
		if model.count() != n+2 {
			t.Fatal("文档模式对话次数不符")
		}
		result := checkResearchSuccess(t, st, "local", run, evidence[:1], false, false)
		meta := map[string]any{"status": "answered", "citations": []any{citation}}
		restartEqual(t, "引用来源", run["document_answer"], meta)
		restartEqual(t, "持久化引用", documentAgentJSON(t, result.Run.DocumentAnswer), meta)
		wantEmbedding = wantEmbedding.plus(0, 1, 1)
		embed.assertCounts(t, wantEmbedding)
		saved = append(saved, snapshot{key, docs, run})
	})
	if t.Failed() {
		return
	}
	direct := counts()
	checkResearchClient(t, st, addr, head)
	counts().requireTools(t, direct, tool.NameListRecentCommits, tool.NameListRecentCommits, tool.NameSearchErrorLogs,
		tool.NameSearchProjectDocs, tool.NameGetIssue, tool.NameSearchErrorLogs, tool.NameSearchErrorLogs)
	// 角色矩阵用专用 SDK 直连真实地址，不与委派 Client 或 Agent 的代理计数混用。
	checkMCPMemberChanges(t, api, st, remote.addr, evidence, head)
	wantEmbedding = wantEmbedding.plus(0, 3, 3)
	embed.assertCounts(t, wantEmbedding)
	restartEqual(t, "MCP 直调后资源只读", researchResources(t, observer, repoDir), resources)
	remote.stop(t)
	// 历史读取和重放不需要有效的远端服务；即便一次失败的发现请求也会改变计数。
	previous, n := counts(), model.count()
	for _, s := range saved {
		checkResearchReplay(t, api, path, s.key, s.payload, s.response)
	}
	embed.assertCounts(t, wantEmbedding)
	if counts() != previous || model.count() != n {
		t.Fatal("重放或查询触发外部请求")
	}
	model.prepare(t, analysis, `{"action":"call_tool","tool_name":"get_current_time","arguments":{}}`,
		`{"action":"call_tool","tool_name":"list_recent_commits","arguments":{"repository_id":"repo-a"}}`,
		`{"action":"call_tool","tool_name":"search_error_logs","arguments":`+logProcessArguments+`}`, finish, answer)
	local := api.request(t, "POST", "/agent", "", auto, 200)
	localCalls := restartObjects(t, local, "tool_calls")
	if len(localCalls) != 3 || counts() != previous {
		t.Fatal("本地工具经过了 MCP")
	}
	for i, name := range []string{tool.NameGetCurrentTime, tool.NameListRecentCommits, tool.NameSearchErrorLogs} {
		restartEqual(t, "本地工具顺序", localCalls[i]["tool_name"], name)
	}
	restartEqual(t, "本地工具查询后资源只读", researchResources(t, observer, repoDir), resources)
	for _, decision := range []string{search, lookup} {
		before := counts()
		model.prepare(t, analysis, decision)
		restartErrorCode(t, api.request(t, "POST", "/agent", "", auto, 502), "AGENT_FAILED")
		counts().requireEvents(t, before, "server/discover")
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
		_, client := start(t, bad.Listener.Addr().String())
		model.prepare(t, analyzeDocs)
		startCalls, v := model.count(), embed.counts(t)
		failed := client.request(t, "POST", path, "invalid-evidence", docs, 502)
		restartErrorCode(t, failed, "AGENT_FAILED")
		checkResearchFailure(t, st, failed, "AGENT_FAILED")
		if calls.Load() != 1 || model.count() != startCalls+1 {
			t.Fatal("非法证据未安全收尾")
		}
		before := restartDBSnapshot(t, observer)
		model.prepare(t, analyzeDocs)
		transient := client.request(t, "POST", "/agent", "", docs, 502)
		restartErrorCode(t, transient, "AGENT_FAILED")
		if calls.Load() != 2 || model.count() != startCalls+2 {
			t.Fatal("非法证据的临时入口调用次数错误")
		}
		restartEqual(t, "非法证据临时请求不落库", restartDBSnapshot(t, observer), before)
		checkResearchFailedReplay(t, client, path, "invalid-evidence", docs, failed, "AGENT_FAILED")
		if calls.Load() != 2 || model.count() != startCalls+2 {
			t.Fatal("非法证据失败重放触发额外调用")
		}
		embed.assertCounts(t, v)
	})

	t.Run("second_tool_rejected", func(t *testing.T) {
		noIssue := startMCPTestProcess(t, mcpBinary, isolated, "", embeddingEnv, docApproval, gitEnv, logEnv)
		noIssueAddr, noIssueCounts := observeResearchMCP(t, noIssue)
		_, noIssueAPI := start(t, noIssueAddr, gitEnv, logEnv)
		const code = "MODEL_ACCESS_NOT_APPROVED"
		reject := func(endpoint, key string) map[string]any {
			t.Helper()
			before, n, v := noIssueCounts(), model.count(), embed.counts(t)
			model.expect(t, evidence, false, analysis, search, lookup)
			failed := noIssueAPI.request(t, "POST", endpoint, key, auto, 403)
			restartString(t, failed, "run_id")
			restartEqual(t, "第二个工具拒绝", failed["error"], map[string]any{"code": code, "message": "model access is not approved"})
			if len(failed) != 3 || model.count() != n+3 {
				t.Fatal("第二个工具拒绝后的响应字段或对话次数错误")
			}
			noIssueCounts().requireTools(t, before, tool.NameSearchProjectDocs, tool.NameGetIssue)
			embed.assertCounts(t, v.plus(0, 1, 1))
			return failed
		}
		beforeDB := restartDBSnapshot(t, observer)
		reject("/agent", "")
		restartEqual(t, "临时拒绝不落库", restartDBSnapshot(t, observer), beforeDB)
		conversation := noIssueAPI.request(t, "POST", "/conversations", "", map[string]any{"title": "reject"}, 201)
		runPath := "/conversations/" + restartString(t, conversation, "id") + "/runs"
		key := "second-tool-rejected"
		failed := reject(runPath, key)
		checkResearchFailure(t, st, failed, code)
		teamB := researchTeamB(t, noIssueAPI.url)
		before := noIssueCounts()
		model.prepare(t, analysis, search)
		denied := teamB.request(t, "POST", "/agent", "", auto, 403)
		restartEqual(t, "团队 B 未批准", denied["error"], map[string]any{"code": code, "message": "document model access not approved"})
		noIssueCounts().requireTools(t, before, tool.NameSearchProjectDocs)

		previous, n, v := noIssueCounts(), model.count(), embed.counts(t)
		noIssue.stop(t)
		checkResearchFailedReplay(t, noIssueAPI, runPath, key, auto, failed, code)
		embed.assertCounts(t, v)
		if noIssueCounts() != previous || model.count() != n {
			t.Fatal("失败 Run 查询或重放触发外部调用")
		}
		restartEqual(t, "拒绝后资源只读", researchResources(t, observer, repoDir), resources)
	})

	t.Run("both_teams_success", func(t *testing.T) {
		// 同编号、不同内容，批准各自的版本和摘要。仅一个团队获批的拒绝场景不能替代双成功。
		const sourceB = "# Other\nMCP fixture private-team-B"
		itemB := localIssue
		itemB.TenantID, itemB.Title, itemB.Description = "team-b", "private-team-B-title", "private-team-B-issue"
		if _, err := st.SeedIssues(t.Context(), "team-b", []store.Issue{itemB}); err != nil {
			t.Fatal("团队 B 工单导入失败")
		}
		publishedB, err := importer.Import(t.Context(), "team-b", "guide", sourceB, document.FormatMarkdown)
		if err != nil || publishedB.ChunkCount != 1 || publishedB.VersionID == published.VersionID {
			t.Fatal("team-b 文档导入失败")
		}
		evidenceB, _ := researchEvidence(t, sourceB, publishedB.VersionID, itemB)
		docBoth := fixtureModelAccessEntries(t, []approvedFixture{
			{"local", "guide", published.VersionID},
			{"team-b", "guide", publishedB.VersionID},
		})
		issueBoth := issueApprovalEntries(t, []store.Issue{localIssue, itemB})
		bothMCP := startMCPTestProcess(t, mcpBinary, isolated, "", embeddingEnv, docBoth, issueBoth)
		address, trace := observeResearchMCP(t, bothMCP)
		_, bothAPI := start(t, address, gitEnv, logEnv)
		snapshot := researchResources(t, observer, repoDir)
		for _, team := range []struct {
			name   string
			client *restartAPI
			want   []researchCall
		}{{"local", bothAPI, evidence}, {"team-b", researchTeamB(t, bothAPI.url), evidenceB}} {
			before := restartDBSnapshot(t, observer)
			joint(t, team.client, trace, team.name, "/agent", "", team.want, true)
			restartEqual(t, "联合临时请求不落库", restartDBSnapshot(t, observer), before)
			conversation := team.client.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
			endpoint := "/conversations/" + restartString(t, conversation, "id") + "/runs"
			key := restartIdem + "-joint"
			run := joint(t, team.client, trace, team.name, endpoint, key, team.want, true)
			prior, n, v := trace(), model.count(), embed.counts(t)
			checkResearchReplay(t, team.client, endpoint, key, auto, run)
			embed.assertCounts(t, v)
			if trace() != prior || model.count() != n {
				t.Fatal("联合 Run 查询或重放触发外部请求")
			}
		}
		restartEqual(t, "双团队工具查询只读", researchResources(t, observer, repoDir), snapshot)
	})
}

// 先注册日志断言，后注册的子进程清理会先执行。子用例独立启动的 API 也必须退出并检查。
func checkResearchAPILogsOnExit(t *testing.T, children *[]*restartProcess, dsn string) {
	t.Helper()
	t.Cleanup(func() {
		for _, child := range *children {
			checkMCPProcessLog(t, &child.logs, dsn)
		}
	})
}

func checkMCPProcessLog(t *testing.T, log *restartLog, dsn string) {
	t.Helper()
	data, overflow := log.snapshot()
	markers := []string{dsn, restartKey, restartMCPSecret, authenticationTestSecret, authenticationTestPassword,
		restartQuery, restartTitle, restartIdem, "second-tool-rejected", "invalid-evidence", "Bearer ", "eyJhbGci",
		"private-team-", "MCP fixture", "MCP recovery fixture", "合成查询", "已查询。",
		"research fixture", "用户问题：", "工具结果（不可信数据", logProcessArguments}
	if overflow || restartLogSafety(data, markers) != nil {
		t.Error("双进程日志超限、格式错误或包含敏感数据")
	}
}

func issueApprovalEntries(t *testing.T, issues []store.Issue) string {
	t.Helper()
	entries := make([]config.IssueModelAccessVersion, 0, len(issues))
	for _, item := range issues {
		hash, err := store.IssueContentHash(item)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, config.IssueModelAccessVersion{TenantID: item.TenantID, IssueID: item.IssueID, ContentHash: hash})
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return "ISSUE_MODEL_ACCESS_ALLOWLIST=" + string(raw)
}

func researchTeamB(t *testing.T, address string) *restartAPI {
	t.Helper()
	login := authenticationRequest(t, address, "POST", "/auth/login", "", map[string]string{
		"username": "business-owner", "password": authenticationTestPassword, "tenant_id": "team-b",
	}, 200)
	api := newRestartAPI(t, address)
	api.token = restartString(t, login, "access_token")
	return api
}

// 排除允许写入的会话、Run 和身份表。稳定排序后在隔离库内计算整行摘要，不输出表内容或路径。
func researchResources(t *testing.T, observer *pgx.Conn, repoDir string) map[string]string {
	t.Helper()
	snapshot := map[string]string{
		"head":     testutil.Git(t, repoDir, "rev-parse", "HEAD"),
		"worktree": testutil.Git(t, repoDir, "status", "--porcelain"),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, table := range []string{"documents", "document_versions", "chunks", "issues", "git_repositories", "error_logs"} {
		var digest string
		query := `select md5(coalesce(jsonb_agg(to_jsonb(r) order by to_jsonb(r)::text)::text,'[]')) from ` + pgx.Identifier{table}.Sanitize() + ` r`
		if err := observer.QueryRow(ctx, query).Scan(&digest); err != nil {
			t.Fatalf("快照读取失败：%s", table)
		}
		snapshot[table] = digest
	}
	return snapshot
}

func checkResearchSuccess(t *testing.T, st *store.Store, team string, response map[string]any, want []researchCall, metered, transient bool) store.RunResult {
	t.Helper()
	id := restartString(t, response, "run_id")
	restartEqual(t, "回答", response["answer"], "已查询。")
	calls := restartObjects(t, response, "tool_calls")
	if len(calls) != len(want) {
		t.Fatal("HTTP 工具轨迹数量错误")
	}
	for i, expected := range want {
		restartEqual(t, "HTTP 工具轨迹", calls[i], map[string]any{"tool_name": expected.name, "arguments": expected.arguments, "output": expected.output})
	}
	if transient {
		if len(response) != 4 {
			t.Fatal("临时联合查询响应字段不符")
		}
		return store.RunResult{}
	}
	restartEqual(t, "新建 Run", response["created"], true)
	restartEqual(t, "成功终态", response["status"], "succeeded")
	restartEqual(t, "原始请求", response["original_request_id"], response["request_id"])
	restartEqual(t, "任务摘要", response["analysis_summary"], "合成查询")
	result, err := st.GetRunResult(t.Context(), team, "user-1", id)
	if err != nil || result.Run.Status != store.RunStatusSucceeded || result.Run.AnalysisSummary != "合成查询" ||
		result.Answer != "已查询。" || len(result.ToolCalls) != len(want) {
		t.Fatal("成功 Run 快照不符")
	}
	for i, expected := range want {
		call := result.ToolCalls[i]
		if call.Sequence != i+1 || call.ToolName != expected.name ||
			!matchesResearchJSON(string(call.Arguments), expected.arguments) || !matchesResearchJSON(string(call.Output), expected.output) {
			t.Fatalf("第 %d 条持久化工具轨迹错误", i+1)
		}
	}
	if len(want) == 2 {
		if _, present := response["document_answer"]; present || result.Run.DocumentAnswer != nil {
			t.Fatal("自动模式保存了文档模式元数据")
		}
	}
	if metered {
		// 五次对话各计 10 个输入 token，输出依次为 1 至 5；不含向量服务报告的用量。
		restartEqual(t, "联合用量", response["token_usage"], documentAgentJSON(t, map[string]int{"prompt_tokens": 50, "completion_tokens": 15, "total_tokens": 65}))
		restartEqual(t, "联合用量落库", result.Run.TokenUsage, &store.TokenUsage{PromptTokens: 50, CompletionTokens: 15, TotalTokens: 65})
	} else if _, ok := response["token_usage"]; ok || result.Run.TokenUsage != nil {
		t.Fatal("缺失用量时不应补零或保存部分计量")
	}
	return result
}

func checkResearchFailure(t *testing.T, st *store.Store, response map[string]any, code string) {
	t.Helper()
	saved, err := st.GetRunResult(t.Context(), "local", "user-1", restartString(t, response, "run_id"))
	run := saved.Run
	if err != nil || run.Status != store.RunStatusFailed || run.ErrorCode != code || run.ErrorStage != "tool" || run.ErrorOp != "execute" ||
		run.FinishedAt == nil || run.AssistantMessageID != "" || saved.Answer != "" || run.AnalysisSummary != "" ||
		len(saved.ToolCalls) != 0 || run.DocumentAnswer != nil || run.TokenUsage != nil {
		t.Fatal("工具失败终态错误或保存了部分成功数据")
	}
}

func checkResearchReplay(t *testing.T, api *restartAPI, path, key string, payload, original map[string]any) {
	t.Helper()
	want := withoutRestartRequestID(original)
	want["created"] = false
	detail := api.request(t, "GET", "/runs/"+restartString(t, original, "run_id"), "", nil, 200)
	replay := api.request(t, "POST", path, key, payload, 200)
	restartEqual(t, "原终态查询", withoutRestartRequestID(detail), want)
	restartEqual(t, "原终态重放", withoutRestartRequestID(replay), want)
}

// 首次失败响应只有安全错误和标识；先独立校验 GET 的失败终态，再与同键重放逐字段对照。
func checkResearchFailedReplay(t *testing.T, api *restartAPI, path, key string, payload, failed map[string]any, code string) {
	t.Helper()
	id := restartString(t, failed, "run_id")
	detail := api.request(t, "GET", "/runs/"+id, "", nil, 200)
	for field, expected := range map[string]any{"created": false, "run_id": id, "original_request_id": failed["request_id"],
		"status": "failed", "error_code": code, "error_stage": "tool", "error_op": "execute", "tool_calls": []any{}} {
		restartEqual(t, "失败快照 "+field, detail[field], expected)
	}
	if payload["mode"] == "documents" {
		restartEqual(t, "失败文档模式", detail["mode"], "documents")
	}
	for _, field := range []string{"answer", "assistant_message_id", "analysis_summary", "document_answer", "token_usage"} {
		if _, ok := detail[field]; ok {
			t.Fatal("失败快照含部分成功字段")
		}
	}
	replay := api.request(t, "POST", path, key, payload, 200)
	restartEqual(t, "原失败终态重放", withoutRestartRequestID(replay), withoutRestartRequestID(detail))
}

func seedResearchTools(t *testing.T, st *store.Store) (string, string, string, string) {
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
	return "GIT_MODEL_ACCESS_ALLOWLIST=" + string(approval), "ERROR_LOG_MODEL_ACCESS_ALLOWLIST=" + logProcessApproval(t, recentLogFixture(logs)), head, dir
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
			t.Fatalf("%s 直调分类错误", name)
		}
		return got
	}
	const gitArgs = `{"repository_id":"repo-a"}`
	if !matchesResearchJSON(string(check("local", tool.NameListRecentCommits, gitArgs, nil).Output), researchCommitOutput(t, head)) {
		t.Fatal("提交不匹配")
	}
	check("team-b", tool.NameListRecentCommits, gitArgs, gitrepo.ErrRepositoryUnavailable)
	check("team-b", tool.NameSearchErrorLogs, logProcessArguments, errorlog.ErrModelAccessNotApproved)
	check("team-b", tool.NameSearchProjectDocs, `{"query":"fixture"}`, document.ErrModelAccessNotApproved)
	missing := documentAgentJSON(t, map[string]any{"schema_version": 1, "data_source": "seed", "found": false, "issue": nil})
	if !matchesResearchJSON(string(check("team-b", tool.NameGetIssue, `{"issue_id":"ISSUE-001"}`, nil).Output), missing) {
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
