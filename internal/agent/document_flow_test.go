package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/llm"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

// TestDocumentAnswerFlow 是可直接运行或 Debug 的文档问答流程入口，不读取环境变量。
// 模型使用本地 HTTP Fake，检索在工具边界使用 Fake；链节点和引用校验执行真实代码。
// 不经过 HTTP Handler、Embedding 或 PostgreSQL，不代表真实检索和持久化验收。
func TestDocumentAnswerFlow(t *testing.T) {
	// 1. 准备一条可读的证据。模型只返回引用三元组，标题和来源坐标必须由程序补齐。
	question := "这个项目怎样启动？"
	query := "项目 启动步骤"
	summary := "查询项目的启动方法"
	content := "设置环境变量后，运行 go run ./cmd/server 启动服务。"
	evidence := tool.SearchOutput{Documents: []tool.DocumentHit{{
		DocumentID: "doc-startup", VersionID: strings.Repeat("a", 64), Sequence: 1,
		HeadingPath: []string{"运行说明", "启动服务"},
		StartByte:   0, EndByte: len(content), StartLine: 1, EndLine: 1,
		Content: content, Distance: 0.1,
	}}}
	hit := evidence.Documents[0]
	analysisJSON := marshalDocumentTest(t, structuredoutput.DocumentAnalysis{
		Summary: summary, SearchQuery: " \t" + query + "\n",
	})
	answerJSON := marshalDocumentTest(t, structuredoutput.DocumentAnswer{
		Status:    structuredoutput.DocumentStatusAnswered,
		Answer:    "先设置环境变量，再运行 go run ./cmd/server。",
		Citations: []structuredoutput.CitationReference{documentRef(hit)},
	})
	// 改成未提供的片段序号：JSON 仍合法，但必须在引用匹配阶段失败。
	forgedReference := documentRef(hit)
	forgedReference.Sequence = 2
	forgedJSON := marshalDocumentTest(t, structuredoutput.DocumentAnswer{
		Status: structuredoutput.DocumentStatusAnswered, Answer: "这条回答引用了不存在的片段。",
		Citations: []structuredoutput.CitationReference{forgedReference},
	})

	// 2. 顺序准备四轮执行需要的模型响应。无候选那轮只消耗分析响应，不消耗回答响应。
	// 使用较长超时便于停在 Chat 内观察；Go 测试自身的总超时仍由 IDE 或 -timeout 控制。
	upstream, client := newFakeUpstreamWithTimeout(t, 30*time.Minute,
		chatReplyWithUsage(analysisJSON, 10, 2),
		chatReplyWithUsage(answerJSON, 20, 3),
		chatReplyWithUsage(analysisJSON, 10, 2),
		chatReplyWithUsage(analysisJSON, 10, 2),
		chatReplyWithUsage(`{"status":"insufficient_evidence","answer":"","citations":[]}`, 20, 3),
		chatReplyWithUsage(analysisJSON, 10, 2),
		chatReplyWithUsage(forgedJSON, 20, 3),
	)
	search := &documentChainInvoker{}
	search.invoke = func(_ context.Context, name string, raw json.RawMessage) (tool.Result, error) {
		// 可在此打断点：看到的是分析模型输出经过规范化之后真正交给工具的查询。
		var arguments struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(raw, &arguments); err != nil {
			t.Fatal("工具参数不是合法 JSON")
		}
		if name != tool.NameSearchProjectDocs || arguments.Query != query {
			t.Fatal("工具名称或规范化查询不正确")
		}
		call := int(search.calls.Load())
		wantModelCalls := []int{1, 3, 4, 6}
		if call < 1 || call > len(wantModelCalls) || upstream.count() != wantModelCalls[call-1] {
			t.Fatal("没有按照先分析、再检索、最后回答的顺序执行")
		}
		visible := evidence
		if call == 2 {
			visible = tool.SearchOutput{Documents: []tool.DocumentHit{}}
		}
		return tool.Result{
			ToolName: name, Output: json.RawMessage(marshalDocumentTest(t, visible)),
		}, nil
	}
	a := newDocumentChainAgent(t, client, search)

	// 3. 正常回答：从这里 Step Into RunDocuments，沿三个节点观察中间状态。
	// 推荐断点：parseDocumentAnalysis、searchDocumentEvidence、resolveDocumentAnswer。
	answered, err := a.RunDocuments(withTestIdentity(t.Context()), question)
	if err != nil {
		t.Fatal(err)
	}
	wantCitation := DocumentCitation{
		DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
		HeadingPath: hit.HeadingPath, StartByte: hit.StartByte, EndByte: hit.EndByte,
		StartLine: hit.StartLine, EndLine: hit.EndLine,
	}
	if answered.Analysis.Summary != summary ||
		answered.Answer.Answer != "先设置环境变量，再运行 go run ./cmd/server。" ||
		answered.DocumentAnswer == nil || answered.DocumentAnswer.Status != DocumentStatusAnswered ||
		answered.DocumentAnswer.Reason != "" ||
		!reflect.DeepEqual(answered.DocumentAnswer.Citations, []DocumentCitation{wantCitation}) {
		t.Fatal("回答、摘要或从证据补齐的引用不正确")
	}
	if answered.Usage == nil || *answered.Usage != (llm.Usage{PromptTokens: 30, CompletionTokens: 5, TotalTokens: 35}) ||
		upstream.count() != 2 || search.calls.Load() != 1 {
		t.Fatal("正常回答应检索一次、调用模型两次并汇总两次 Usage")
	}
	if len(answered.ToolCalls) != 1 || answered.ToolCalls[0].ToolName != tool.NameSearchProjectDocs ||
		string(answered.ToolCalls[0].Output) != marshalDocumentTest(t, evidence) {
		t.Fatal("没有保留本次实际交给模型的工具证据快照")
	}
	answerMessages := messagesOf(t, upstream.at(t, 1))
	if len(answerMessages) != 2 || answerMessages[1].Role != llm.RoleUser ||
		!strings.Contains(answerMessages[1].Content, string(answered.ToolCalls[0].Output)) {
		t.Fatal("回答模型没有收到本次检索证据")
	}

	// 4. 无候选：仍然是成功结果，但直接生成固定拒答，模型调用累计只增加一次。
	noResults, err := a.RunDocuments(withTestIdentity(t.Context()), question)
	if err != nil {
		t.Fatal(err)
	}
	if noResults.DocumentAnswer == nil || noResults.DocumentAnswer.Status != DocumentStatusRefused ||
		noResults.DocumentAnswer.Reason != DocumentReasonNoResults ||
		noResults.DocumentAnswer.Citations == nil || len(noResults.DocumentAnswer.Citations) != 0 ||
		noResults.Answer.Answer != "未检索到可用于回答该问题的文档片段。" {
		t.Fatal("空候选没有转换为固定拒答和非 null 空引用")
	}
	if upstream.count() != 3 || search.calls.Load() != 2 || len(noResults.ToolCalls) != 1 ||
		noResults.Usage == nil || *noResults.Usage != (llm.Usage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}) {
		t.Fatal("无候选不应调用回答模型，也不应累计上轮 Usage")
	}

	// 5. 有候选但证据不足：由回答模型给出结构化拒答，再由程序生成固定文案。
	insufficient, err := a.RunDocuments(withTestIdentity(t.Context()), question)
	if err != nil {
		t.Fatal(err)
	}
	if insufficient.DocumentAnswer == nil || insufficient.DocumentAnswer.Status != DocumentStatusRefused ||
		insufficient.DocumentAnswer.Reason != DocumentReasonInsufficientEvidence ||
		insufficient.DocumentAnswer.Citations == nil || len(insufficient.DocumentAnswer.Citations) != 0 ||
		insufficient.Answer.Answer != "当前检索到的文档证据不足，无法可靠回答该问题。" {
		t.Fatal("证据不足没有转换为固定拒答和非 null 空引用")
	}
	if upstream.count() != 5 || search.calls.Load() != 3 || len(insufficient.ToolCalls) != 1 ||
		insufficient.Usage == nil || *insufficient.Usage != (llm.Usage{PromptTokens: 30, CompletionTokens: 5, TotalTokens: 35}) {
		t.Fatal("证据不足应计入本轮的两次模型调用")
	}

	// 6. 伪造引用：在 resolveDocumentAnswer 观察三元组匹配失败。
	// 这是执行错误，不是合法拒答；即使已调用模型，也不能向调用方返回部分结果。
	rejected, err := a.RunDocuments(withTestIdentity(t.Context()), question)
	requireDocumentStageError(t, err, StageAnswer, opValidate)
	if !errors.Is(err, errInvalidDocumentCitation) {
		t.Fatal("伪造引用丢失了错误分类")
	}
	requireNoDocumentResult(t, rejected)
	if upstream.count() != 7 || search.calls.Load() != 4 {
		t.Fatal("伪造引用发生了额外重试或检索")
	}
	// 可在此打断点查看四轮结果；不把问题、模型全文和工具内容输出到测试日志。
	t.Log("正常回答、两种拒答和伪造引用失败均已验证")
}
