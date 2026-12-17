package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// TCP 就绪后另做一次认证发现。此请求直连，不计入 API 的调用次数。
func checkRecoveryReady(t *testing.T, p *mcpTestProcess) {
	t.Helper()
	manager, err := auth.NewMCPTokenManager(testMCPConfig(p.addr).JWT)
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.Sign("user-1", "local", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://" + p.addr + "/mcp"
	transport, err := mcpclient.NewTransport(endpoint, token)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "readiness", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: transport.HTTPClient(), DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal("认证发现失败")
	}
	defer session.Close()
	result := session.InitializeResult()
	if result == nil || result.ProtocolVersion != "2026-07-28" || result.Capabilities == nil || result.Capabilities.Tools == nil {
		t.Fatal("重启后的发现能力不符")
	}
}

func TestMCPRecoveryDebugFlow(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Skip("未设置 DATABASE_TEST_URL，双进程恢复未执行")
	}
	if err := validateRestartDSN(dsn); err != nil {
		t.Fatal(err)
	}
	apiBinary, mcpBinary := buildRestartServer(t), buildMCPRestartServer(t)
	for _, scenario := range []string{"restart", "interrupt"} {
		t.Run(scenario, func(t *testing.T) {
			runMCPRecovery(t, dsn, apiBinary, mcpBinary, scenario == "interrupt")
		})
	}
}

func runMCPRecovery(t *testing.T, dsn, apiBinary, mcpBinary string, interrupt bool) {
	t.Helper()
	var children []*restartProcess
	st, observer, isolated := restartDatabase(t, dsn, &children)
	checkResearchAPILogsOnExit(t, &children, isolated)
	embed := &documentAgentFake{}
	var block atomic.Bool
	entered := make(chan struct{})
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 仅阻塞指定的一次查询，先用原 Fake 校验请求并计数，不把结果写给 MCP。
		if r.URL.Path == "/api/embed" && block.CompareAndSwap(true, false) {
			embed.ServeHTTP(httptest.NewRecorder(), r)
			close(entered)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("中断后检索请求未释放")
			}
			return
		}
		embed.ServeHTTP(w, r)
	}))
	t.Cleanup(embedding.Close)
	cfg := agentBuildConfig(embedding.URL).Embedding
	model := researchDialogue(t)
	const source = "# Example\nMCP recovery fixture"
	issues := issue.DemoIssues("local")
	approval := issueProcessApproval(t, issues[0])
	extra := []string{"EMBEDDING_BASE_URL=" + embedding.URL, fixtureModelAccess(t, cfg, map[string]string{"guide": source})}
	first := startMCPTestProcess(t, mcpBinary, isolated, approval, extra...)
	addr := first.addr
	var counts func() researchTrace
	if interrupt {
		// 此分支用代理观测实际方法次数；连接拒绝在 restart 分支由 API 直连验证。
		addr, counts = observeResearchMCP(t, first)
	}
	p := startRestartServer(t, &children, apiBinary, isolated, model.url, restartKey, restartModel, "MCP_ADDR="+addr)
	api := newAuthorizedRestartAPI(t, p.url, st)
	checkRecoveryReady(t, first)
	if _, err := st.SeedIssues(t.Context(), "local", issues); err != nil {
		t.Fatal(err)
	}
	importer, err := document.NewImporter(st, cfg, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	published, err := importer.Import(t.Context(), "local", "guide", source, document.FormatMarkdown)
	if err != nil || published.ChunkCount != 1 {
		t.Fatal("恢复夹具导入失败")
	}
	embed.assertCounts(t, documentAgentCounts{tags: 1, embeds: 1})
	conversation := api.request(t, "POST", "/conversations", "", map[string]any{"title": restartTitle}, 201)
	path := "/conversations/" + restartString(t, conversation, "id") + "/runs"
	docs := map[string]any{"question": restartQuery, "mode": "documents"}
	auto := map[string]any{"question": restartQuery, "mode": "auto"}
	const analyze = `{"summary":"合成查询","search_query":"fixture"}`
	const summary = `{"summary":"合成查询"}`
	const lookup = `{"action":"call_tool","tool_name":"get_issue","arguments":{"issue_id":"ISSUE-001"}}`
	type snapshot struct {
		key            string
		payload, saved map[string]any
	}
	var history []snapshot
	run := func(key string, documents, success bool) {
		t.Helper()
		payload, expected := auto, tool.NameGetIssue
		script := []string{summary, lookup}
		if documents {
			payload, expected = docs, tool.NameSearchProjectDocs
			script = []string{analyze}
			if success {
				script = append(script, `{"status":"answered","answer":"已查询。","citations":[{"document_id":"guide","version_id":"`+published.VersionID+`","sequence":1}]}`)
			}
		} else if success {
			script = append(script, `{"action":"answer"}`, `{"answer":"已查询。"}`)
		}
		model.prepare(t, script...)
		before := model.count()
		var prior researchTrace
		if counts != nil {
			prior = counts()
		}
		status := 502
		if success {
			status = 201
		}
		response := api.request(t, "POST", path, key, payload, status)
		id := restartString(t, response, "run_id")
		saved, err := st.GetRunResult(t.Context(), "local", "user-1", id)
		if err != nil {
			t.Fatal("读取恢复场景 Run 失败")
		}
		if success {
			if saved.Run.Status != store.RunStatusSucceeded || len(saved.ToolCalls) != 1 || saved.ToolCalls[0].ToolName != expected || saved.Answer == "" {
				t.Fatal("恢复后未保存实际工具结果和回答")
			}
			marker := issues[0].Description
			if documents {
				marker = published.VersionID
			}
			if !strings.Contains(string(saved.ToolCalls[0].Output), marker) {
				t.Fatal("成功工具快照不匹配")
			}
		} else {
			restartErrorCode(t, response, "AGENT_FAILED")
			if saved.Run.Status != store.RunStatusFailed || saved.Run.ErrorCode != "AGENT_FAILED" || len(saved.ToolCalls) != 0 || saved.Answer != "" || saved.Run.DocumentAnswer != nil {
				t.Fatal("中断后未安全收尾")
			}
			response = api.request(t, "GET", "/runs/"+id, "", nil, 200)
			restartEqual(t, "失败终态", response["status"], "failed")
		}
		if counts != nil {
			// 就绪探测直连，不进入代理。每次操作连同失败收尾只能有一组发现、目录和工具调用。
			counts().requireTools(t, prior, expected)
		}
		if model.count() != before+len(script) {
			t.Fatal("模型调用次数不符")
		}
		snap := withoutRestartRequestID(response)
		snap["created"] = false
		history = append(history, snapshot{key, payload, snap})
	}
	replay := func() {
		t.Helper()
		n, v := model.count(), embed.counts(t)
		var previous researchTrace
		if counts != nil {
			previous = counts()
		}
		for _, s := range history {
			detail := api.request(t, "GET", "/runs/"+restartString(t, s.saved, "run_id"), "", nil, 200)
			again := api.request(t, "POST", path, s.key, s.payload, 200)
			restartEqual(t, "原终态查询", withoutRestartRequestID(detail), s.saved)
			restartEqual(t, "原终态重放", withoutRestartRequestID(again), s.saved)
		}
		embed.assertCounts(t, v)
		if model.count() != n || counts != nil && counts() != previous {
			t.Fatal("快照读取触发额外模型或 MCP 请求")
		}
	}
	// 在种子写完后校准双表计数，覆盖中断、同址重启以及历史重放的整个窗口。
	checkWrites := workflowWriteProbe(t, observer)
	run("docs-before", true, true)
	run("issue-before", false, true)
	want := documentAgentCounts{tags: 2, embeds: 2}
	embed.assertCounts(t, want)
	if interrupt {
		block.Store(true)
		killed := make(chan error, 1)
		go func() {
			select {
			case <-entered:
				killed <- first.cmd.Process.Kill()
			case <-t.Context().Done():
				killed <- t.Context().Err()
			case <-time.After(5 * time.Second):
				killed <- errors.New("未进入检索")
			}
		}()
		run("docs-interrupted", true, false)
		if err := <-killed; err != nil {
			t.Fatal("未在检索中断开子进程")
		}
		assertInterruptedMCP(t, first)
		want = want.plus(0, 1, 1)
	} else {
		first.stop(t)
		run("docs-offline", true, false)
		run("issue-offline", false, false)
	}
	embed.assertCounts(t, want)
	replay()
	// API、登录身份、会话和地址全部保持不变，仅替换 MCP 进程。
	second := startMCPTestProcessAt(t, mcpBinary, isolated, first.addr, approval, extra...)
	checkRecoveryReady(t, second)
	run("docs-after", true, true)
	run("issue-after", false, true)
	embed.assertCounts(t, want.plus(0, 1, 1))
	replay()
	second.stop(t)
	checkWrites("recovery")
}

func assertInterruptedMCP(t *testing.T, p *mcpTestProcess) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("中断子进程未退出")
	}
	var exit *exec.ExitError
	logs, overflow := p.logs.snapshot()
	if !errors.As(p.err, &exit) || overflow || strings.Contains(string(logs), "DATA RACE") {
		t.Fatal("子进程非预期退出或发生数据竞争")
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatal("子进程未按预定信号退出")
	}
}
