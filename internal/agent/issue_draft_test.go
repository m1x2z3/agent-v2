package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/structuredoutput"
	"agent-v2/internal/tool"
)

const draftProposal = `{"action":"propose_issue","arguments":{"title":"private-title","description":"private-description","kind":"bug"}}`

type draftRecheck func(context.Context) (auth.CurrentIdentity, error)

func (f draftRecheck) Recheck(ctx context.Context) (auth.CurrentIdentity, error) { return f(ctx) }

func checkDraftContract(t *testing.T) {
	title, desc := strings.Repeat("题", 200), strings.Repeat("文", 1365)+"a"
	args := fmt.Sprintf(`{"title":%q,"description":%q,"kind":"requirement"}`, title, desc)
	// 空白必须在对象内；重编码会把原本超限的参数错误地缩小到上限以内。
	padded := strings.TrimSuffix(args, "}") + strings.Repeat(" ", 8192-len(args)) + "}"
	wrap := func(raw string) string { return `{"action":"propose_issue","arguments":` + raw + `}` }
	for _, tc := range []struct {
		name     string
		response reply
		op       string
		want     error
	}{
		{"bug", chatReply(draftProposal), "", nil},
		{"requirement_limit", chatReplyWithUsage(wrap(padded), 2, 3), "", nil},
		{"too_large", chatReply(wrap("{ " + padded[1:])), opValidate, tool.ErrInvalidArguments},
		{"long_title", chatReply(wrap(strings.Replace(args, title, title+"题", 1))), opValidate, tool.ErrInvalidArguments},
		{"long_description", chatReply(wrap(strings.Replace(args, desc, desc+"b", 1))), opValidate, tool.ErrInvalidArguments},
		{"blank", chatReply(strings.Replace(draftProposal, "private-title", " ", 1)), opValidate, tool.ErrInvalidArguments},
		{"nul", chatReply(strings.Replace(draftProposal, "private-description", `a\u0000`, 1)), opValidate, tool.ErrInvalidArguments},
		{"bad_kind", chatReply(strings.Replace(draftProposal, "bug", "task", 1)), opValidate, tool.ErrInvalidArguments},
		{"extra", chatReply(wrap(`{"private-key":true,"title":"t","description":"d","kind":"bug"}`)), opValidate, tool.ErrInvalidArguments},
		{"approval", chatReply(`{"action":"need_input","approved":true}`), opDecode, structuredoutput.ErrInvalidJSON},
		{"duplicate", chatReply(wrap(`{"private-key":1,"private-key":2}`)), opDecode, structuredoutput.ErrInvalidJSON},
		{"action", chatReply(`{"action":"private-action"}`), opValidate, structuredoutput.ErrInvalidSemantics},
		{"mixed", chatReply(`{"action":"need_input","arguments":null}`), opValidate, structuredoutput.ErrInvalidSemantics},
		{"usage", chatReplyWithUsage(draftProposal, -1, 2), opModel, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, client := newFakeUpstream(t, tc.response)
			invoker := documentChainTool(t, tool.SearchOutput{})
			a, err := newAgent(t.Context(), client, invoker, invoker)
			if err != nil {
				t.Fatal(err)
			}
			checks := 0
			check := draftRecheck(func(context.Context) (auth.CurrentIdentity, error) {
				checks++
				return testIdentity(), nil
			})
			got, err := a.prepareIssueDraft(withTestIdentity(t.Context()), check, "private-question")
			if up.count() != 1 || invoker.calls.Load() != 0 {
				t.Fatal("草拟重复调用模型或执行了工具")
			}
			if tc.op != "" {
				var stage *StageError
				if !errors.As(err, &stage) || stage.Stage != StageAnalysis || stage.Op != tc.op ||
					(tc.want != nil && !errors.Is(err, tc.want)) || got != (workflowOutcome{}) || checks != 1 {
					t.Fatal("失败分类、零结果或复查次数不符")
				}
				if tc.op == opModel {
					var model *llm.Error
					if !errors.As(err, &model) || model.Code != llm.CodeInvalidResponse {
						t.Fatal("计量异常丢失模型错误")
					}
				}
				if strings.Contains(fmt.Sprintf("%v %+v %#v", err, stage, stage), "private-") {
					t.Fatal("图错误包含模型数据")
				}
				return
			}
			p := got.ApprovalRequired
			if err != nil || checks != 2 || got.NeedInput != nil || got.Answered != nil || p == nil ||
				p.ToolName != "create_issue" || p.ToolVersion != 1 || p.Risk != "high" || p.TargetKind != "local_issue" ||
				!p.RequireAbsent || p.InitialStatus != "open" || p.Assignee != nil {
				t.Fatal("审批草稿固定字段不符")
			}
			if tc.name == "bug" {
				if p.Title != "private-title" || p.Description != "private-description" || p.Kind != "bug" || p.Usage != nil {
					t.Fatal("草稿字段或缺失计量不符")
				}
			} else if p.Title != title || p.Description != desc || p.Kind != "requirement" ||
				p.Usage == nil || *p.Usage != (llm.Usage{PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5}) {
				t.Fatal("边界草稿正文或计量不符")
			}
			for _, change := range []func(*IssueDraftApproval){
				func(p *IssueDraftApproval) { p.ToolName = "" }, func(p *IssueDraftApproval) { p.ToolVersion++ },
				func(p *IssueDraftApproval) { p.Risk = "low" }, func(p *IssueDraftApproval) { p.TargetKind = "remote" },
				func(p *IssueDraftApproval) { p.RequireAbsent = false }, func(p *IssueDraftApproval) { p.Assignee = new(string) },
				func(p *IssueDraftApproval) { p.InitialStatus = "closed" }, func(p *IssueDraftApproval) { p.Title = "" },
				func(p *IssueDraftApproval) { p.Description = "" }, func(p *IssueDraftApproval) { p.Kind = "task" },
			} {
				bad := *p
				change(&bad)
				if (workflowOutcome{ApprovalRequired: &bad}).validate(workflowTaskIssueDraft) == nil {
					t.Fatal("审批交付边界接受了损坏的草稿")
				}
			}
			for _, value := range []any{workflowInput{Question: "private-question"}, got, *p,
				issueDraftState{outcome: issueDraftOutcome{Approval: p}}, IssueDraftClarification{Reason: "private-reason"}} {
				for _, format := range []string{"%v", "%+v", "%#v"} {
					if !strings.HasSuffix(fmt.Sprintf(format, value), "{redacted}") {
						t.Fatal("草稿格式化没有脱敏")
					}
				}
			}
		})
	}
}

func TestIssueDraftAuthorization(t *testing.T) {
	t.Run("entry", func(t *testing.T) {
		up, client := newFakeUpstream(t)
		a, err := New(t.Context(), client, newTestExecutor(nil))
		if err != nil {
			t.Fatal(err)
		}
		ctx := withTestIdentity(t.Context())
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		expired, stop := context.WithDeadline(ctx, time.Time{})
		defer stop()
		id := testIdentity()
		id.Membership.Role = store.RoleViewer
		viewer, err := auth.WithIdentity(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		check := draftRecheck(func(context.Context) (auth.CurrentIdentity, error) {
			t.Fatal("非法输入进入身份复查")
			return auth.CurrentIdentity{}, nil
		})
		for _, tc := range []struct {
			ctx   context.Context
			check tool.IdentityRechecker
			q     string
			want  error
		}{
			{nil, check, "q", auth.ErrIdentityContext},
			{canceled, check, "q", context.Canceled},
			{expired, check, "q", context.DeadlineExceeded},
			{ctx, nil, "q", auth.ErrUnauthenticated},
			{t.Context(), check, "q", auth.ErrUnauthenticated},
			{viewer, check, "q", auth.ErrPermissionDenied},
			{ctx, check, " \t", ErrEmptyQuestion},
			{ctx, check, "a\x00b", ErrInvalidIssueDraftQuestion},
			{ctx, check, "\xff", ErrInvalidIssueDraftQuestion},
			{ctx, check, strings.Repeat("题", 4001), ErrInvalidIssueDraftQuestion},
		} {
			out, err := a.prepareIssueDraft(tc.ctx, tc.check, tc.q)
			if !errors.Is(err, tc.want) || out != (workflowOutcome{}) || up.count() != 0 {
				t.Fatal("入口校验错误或发生外部调用")
			}
		}
	})
	for _, action := range []string{"need_input", "approval_required"} {
		t.Run(action, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				want error
			}{
				{"success", nil}, {"user", ErrIssueDraftIdentityChanged}, {"team", ErrIssueDraftIdentityChanged},
				{"viewer", auth.ErrPermissionDenied}, {"removed", auth.ErrTenantAccessDenied}, {"disabled", auth.ErrUnauthenticated},
				{"query", auth.ErrIdentityOperation}, {"cancel", context.Canceled}, {"deadline", context.DeadlineExceeded},
			} {
				for _, at := range []int{1, 2} {
					if tc.want == nil && at == 1 {
						continue
					}
					t.Run(fmt.Sprintf("%s_%d", tc.name, at), func(t *testing.T) {
						checkDraftRecheck(t, action, tc.name, at, tc.want)
					})
				}
			}
		})
	}
}

func checkDraftRecheck(t *testing.T, action, scenario string, at int, want error) {
	t.Helper()
	up, client := newFakeUpstream(t)
	a, err := New(t.Context(), client, newTestExecutor(nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(withTestIdentity(t.Context()))
	defer cancel()
	var checks atomic.Int32
	// Fake 的响应必须在第一次复查后、第二次复查前返回。
	replied := make(chan struct{})
	var signal sync.Once
	up.responder = func([]byte) reply {
		if checks.Load() != 1 {
			t.Error("模型调用顺序错误")
		}
		signal.Do(func() { close(replied) })
		if action == "need_input" {
			return chatReplyWithUsage(`{"action":"need_input"}`, 1, 1)
		}
		return chatReplyWithUsage(draftProposal, 1, 1)
	}
	check := draftRecheck(func(callCtx context.Context) (auth.CurrentIdentity, error) {
		n := int(checks.Add(1))
		id, ok := auth.IdentityFromContext(callCtx)
		if !ok || n > 2 {
			t.Fatal("复查身份或次数异常")
		}
		if n == 2 {
			select {
			case <-replied:
			default:
				t.Fatal("第二次复查早于模型响应")
			}
			if id.Membership.Role != store.RoleMaintainer {
				t.Fatal("复查没有使用第一次返回的新身份")
			}
		}
		id.Membership.Role = store.RoleMaintainer
		if n == at {
			switch scenario {
			case "user":
				id.UserID = "another"
			case "team":
				id.Membership.TenantID = "another"
			case "viewer":
				id.Membership.Role = store.RoleViewer
			case "cancel":
				cancel()
			case "deadline":
				expired, stop := context.WithDeadline(callCtx, time.Time{})
				defer stop()
				return auth.CurrentIdentity{}, expired.Err()
			case "removed", "disabled", "query":
				return auth.CurrentIdentity{}, want
			}
		}
		return id, nil
	})
	q := strings.Repeat("题", 4000)
	got, err := a.prepareIssueDraft(ctx, check, " "+q+" ")
	if !errors.Is(err, want) || int(checks.Load()) != at || up.count() != at-1 {
		t.Fatal("复查分类、模型次数或复查次数错误")
	}
	if want != nil {
		if got != (workflowOutcome{}) {
			t.Fatal("复查失败交付了数据")
		}
		return
	}
	if messages := messagesOf(t, up.at(t, 0)); len(messages) != 2 || messages[1].Content != q {
		t.Fatal("未按字符边界规范化问题")
	}
	if action == "need_input" {
		if got.NeedInput == nil || got.NeedInput.Reason != "insufficient_information" || got.NeedInput.Usage == nil || got.NeedInput.Usage.TotalTokens != 2 {
			t.Fatal("澄清原因或计量不符")
		}
	} else if got.ApprovalRequired == nil {
		t.Fatal("缺少审批草稿")
	}
}
