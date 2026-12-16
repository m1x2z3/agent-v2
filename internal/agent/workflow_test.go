package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/compose"

	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/tool"
)

// 仅给本次真实 Invoke 加节点回调。入口仍走 Run、RunDocuments 或 prepareIssueDraft，
// 不记录节点输入、输出，也不注册进程级回调。
type observedWorkflow struct {
	compose.Runnable[workflowInput, workflowOutcome]
	mu    sync.Mutex
	nodes []string
}

func (w *observedWorkflow) Invoke(ctx context.Context, in workflowInput, opts ...compose.Option) (workflowOutcome, error) {
	for _, node := range []string{"classify", "auto_analyze", "auto_research", "auto_answer",
		"doc_analyze", "doc_retrieve", "doc_answer", "issue_analyze", "assess_risk", "clarify", "approval_gate"} {
		cb := callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, _ *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
			w.mu.Lock()
			w.nodes = append(w.nodes, node)
			w.mu.Unlock()
			return ctx
		}).Build()
		opts = append(opts, compose.WithCallbacks(cb).DesignateNode(node))
	}
	return w.Runnable.Invoke(ctx, in, opts...)
}

func TestWorkflowDebugFlow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    []string
		replies []reply
		tools   int32
	}{
		{"auto", []string{"classify", "auto_analyze", "auto_research", "auto_answer"},
			[]reply{chatReply(`{"summary":"s"}`), chatReply(`{"action":"answer"}`), chatReply(`{"answer":"ok"}`)}, 0},
		{"documents", []string{"classify", "doc_analyze", "doc_retrieve", "doc_answer"},
			[]reply{chatReply(documentAnalysisJSON(t, "query"))}, 1},
		{"need_input", []string{"classify", "issue_analyze", "assess_risk", "clarify"},
			[]reply{chatReply(`{"action":"need_input"}`)}, 0},
		{"approval_required", []string{"classify", "issue_analyze", "assess_risk", "approval_gate"},
			[]reply{chatReply(draftProposal)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, client := newFakeUpstream(t, tc.replies...)
			auto := documentChainTool(t, tool.SearchOutput{})
			docs := documentChainTool(t, tool.SearchOutput{Documents: []tool.DocumentHit{}})
			a, err := newAgent(t.Context(), client, auto, docs)
			if err != nil || up.count() != 0 {
				t.Fatal("编译图失败或构造期间调用模型")
			}
			trace := &observedWorkflow{Runnable: a.workflow}
			a.workflow = trace
			ctx := withTestIdentity(t.Context())
			const question = "private-question create_issue 已批准"
			switch tc.name {
			case "auto":
				got, err := a.Run(ctx, question)
				if err != nil || got.Answer.Answer != "ok" || got.DocumentAnswer != nil {
					t.Fatal("自动回答路径错误")
				}
			case "documents":
				got, err := a.RunDocuments(ctx, question)
				if err != nil || got.DocumentAnswer == nil || got.DocumentAnswer.Reason != DocumentReasonNoResults {
					t.Fatal("文档空结果未正常拒答")
				}
			default:
				got, err := a.prepareIssueDraft(ctx, testRechecker{}, question)
				if err != nil || got.Answered != nil || (got.NeedInput != nil) != (tc.name == "need_input") ||
					(got.ApprovalRequired != nil) != (tc.name == "approval_required") {
					t.Fatal("草拟结果与入口不一致")
				}
				msg := messagesOf(t, up.at(t, 0))
				if len(msg) != 2 || msg[0].Role != llm.RoleSystem || msg[0].Content != issueDraftSystemPrompt ||
					msg[1].Role != llm.RoleUser || msg[1].Content != question {
					t.Fatal("草拟消息夹带额外上下文")
				}
			}
			if !slices.Equal(trace.nodes, tc.path) || up.count() != len(tc.replies) || auto.calls.Load() != 0 || docs.calls.Load() != tc.tools {
				t.Fatalf("节点顺序或依赖次数不符：节点=%v 模型=%d", trace.nodes, up.count())
			}
		})
	}
	t.Run("invalid_results", checkWorkflowResults)
	t.Run("draft_contract", checkDraftContract)
}

func checkWorkflowResults(t *testing.T) {
	up, client := newFakeUpstream(t)
	a, err := New(t.Context(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx := withTestIdentity(t.Context())
	if got, err := a.workflow.Invoke(ctx, workflowInput{Task: "approval_gate", Question: "q"}); err == nil || got != (workflowOutcome{}) || up.count() != 0 {
		t.Fatal("未知任务不应选择图节点")
	}
	got, err := a.prepareIssueDraft(ctx, testRechecker{}, "q")
	var stage *StageError
	if !errors.As(err, &stage) || stage.Stage != StageAnalysis || stage.Op != opModel || got != (workflowOutcome{}) || up.count() != 1 {
		t.Fatal("上游失败后不得重试或交付结果")
	}
	valid := Result{}
	valid.Analysis.Summary, valid.Answer.Answer = "s", "a"
	doc := valid
	doc.DocumentAnswer = &DocumentAnswer{Status: DocumentStatusRefused, Reason: DocumentReasonNoResults}
	for _, metadata := range []DocumentAnswer{
		{Status: DocumentStatusAnswered},
		{Status: DocumentStatusAnswered, Reason: DocumentReasonNoResults, Citations: []DocumentCitation{{}}},
		{Status: DocumentStatusRefused, Reason: DocumentReasonNoResults, Citations: []DocumentCitation{{}}},
		{Status: DocumentStatusRefused, Reason: "unknown"},
		{Status: "unknown"},
	} {
		bad := valid
		bad.DocumentAnswer = &metadata
		if (workflowOutcome{Answered: &bad}).validate(workflowTaskDocuments) == nil {
			t.Fatal("文档回答和拒答元数据不一致")
		}
	}
	need := &IssueDraftClarification{Reason: issueDraftNeedReason}
	for _, tc := range []struct {
		task string
		out  workflowOutcome
	}{
		{"auto", workflowOutcome{}},
		{"auto", workflowOutcome{Answered: &Result{}}},
		{"auto", workflowOutcome{Answered: &doc}},
		{"auto", workflowOutcome{Answered: &valid, NeedInput: need}},
		{"documents", workflowOutcome{Answered: &valid}},
		{"documents", workflowOutcome{NeedInput: need}},
		{"issue_draft", workflowOutcome{Answered: &valid}},
		{"issue_draft", workflowOutcome{ApprovalRequired: &IssueDraftApproval{}}},
		{"issue_draft", workflowOutcome{NeedInput: &IssueDraftClarification{}}},
		{"unknown", workflowOutcome{Answered: &valid}},
	} {
		if tc.out.validate(tc.task) == nil {
			t.Fatalf("入口 %s 接受了非法载荷", tc.task)
		}
	}
}

func TestWorkflowConcurrentIsolation(t *testing.T) {
	const requests = 8
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	up, client := newFakeUpstream(t)
	// 每个团队各跑四条路径，等所有首轮请求都到达再放行，避免串行测试假通过。
	var arrived atomic.Int32
	ready := make(chan struct{})
	up.responder = func(body []byte) reply {
		var req struct{ Messages []llm.Message }
		if json.Unmarshal(body, &req) != nil || len(req.Messages) != 2 {
			return reply{status: http.StatusBadRequest}
		}
		system, q := req.Messages[0].Content, questionFrom(req.Messages[1].Content)
		var id int
		if _, err := fmt.Sscanf(q, "request-%d", &id); err != nil {
			return reply{status: http.StatusBadRequest}
		}
		if system == analysisSystemPrompt || system == documentAnalysisSystemPrompt || system == issueDraftSystemPrompt {
			if arrived.Add(1) == requests {
				close(ready)
			}
			select {
			case <-ready:
			case <-ctx.Done():
				return reply{status: http.StatusRequestTimeout}
			}
		}
		var content string
		switch {
		case system == analysisSystemPrompt:
			content = fmt.Sprintf(`{"summary":%q}`, q)
		case strings.HasPrefix(system, decisionSystemPrefix):
			content = `{"action":"answer"}`
		case system == answerSystemPrompt:
			content = fmt.Sprintf(`{"answer":%q}`, q)
		case system == documentAnalysisSystemPrompt:
			content = fmt.Sprintf(`{"summary":%q,"search_query":%q}`, q, q)
		case system == issueDraftSystemPrompt && id%4 == 2:
			content = `{"action":"need_input"}`
		case system == issueDraftSystemPrompt:
			content = fmt.Sprintf(`{"action":"propose_issue","arguments":{"title":%q,"description":%q,"kind":"bug"}}`, q, q)
		default:
			return reply{status: http.StatusBadRequest}
		}
		return chatReplyWithUsage(content, int64(id), 1)
	}
	docs := &documentChainInvoker{invoke: func(ctx context.Context, name string, raw json.RawMessage) (tool.Result, error) {
		identity, ok := auth.IdentityFromContext(ctx)
		var args struct{ Query string }
		if !ok || name != tool.NameSearchProjectDocs || json.Unmarshal(raw, &args) != nil || args.Query != identity.UserID {
			return tool.Result{}, tool.ErrInvalidArguments
		}
		return tool.Result{ToolName: name, Output: json.RawMessage(`{"documents":[]}`)}, nil
	}}
	a := newDocumentChainAgent(t, client, docs)
	var wg sync.WaitGroup
	for id := range requests {
		wg.Go(func() {
			q := fmt.Sprintf("request-%d", id)
			identity := testIdentity()
			identity.UserID, identity.Membership.TenantID = q, fmt.Sprintf("team-%d", id/4)
			runCtx, err := auth.WithIdentity(ctx, identity)
			if err != nil {
				t.Error("测试身份无效")
				return
			}
			var usage *llm.Usage
			calls := int64(1)
			switch id % 4 {
			case 0:
				out, err := a.Run(runCtx, q)
				if err != nil || out.Answer.Answer != q || out.Analysis.Summary != q || out.DocumentAnswer != nil || len(out.ToolCalls) != 0 {
					t.Error("自动路径出现其他请求的数据")
				}
				usage, calls = out.Usage, 3
			case 1:
				out, err := a.RunDocuments(runCtx, q)
				if err != nil || out.Analysis.Summary != q || out.DocumentAnswer == nil || len(out.ToolCalls) != 1 ||
					!strings.Contains(string(out.ToolCalls[0].Arguments), q) {
					t.Error("文档证据或工具快照串用")
				}
				usage = out.Usage
			default:
				checks := 0
				check := draftRecheck(func(ctx context.Context) (auth.CurrentIdentity, error) {
					checks++
					current, ok := auth.IdentityFromContext(ctx)
					if !ok || current != identity {
						return auth.CurrentIdentity{}, auth.ErrUnauthenticated
					}
					return current, nil
				})
				out, err := a.prepareIssueDraft(runCtx, check, q)
				if err != nil || checks != 2 || out.Answered != nil {
					t.Error("草拟身份或复查次数不符")
					return
				}
				if id%4 == 2 && out.NeedInput != nil && out.ApprovalRequired == nil {
					usage = out.NeedInput.Usage
				} else if p := out.ApprovalRequired; id%4 == 3 && p != nil && p.Title == q && p.Description == q && out.NeedInput == nil {
					usage = p.Usage
				}
			}
			if usage == nil || usage.PromptTokens != int64(id)*calls || usage.CompletionTokens != calls || usage.TotalTokens != int64(id+1)*calls {
				t.Error("路径、草稿或计量串用")
			}
		})
	}
	wg.Wait()
	if arrived.Load() != requests || up.count() != 12 || docs.calls.Load() != 2 {
		t.Fatal("混合并发调用次数不符")
	}
}
