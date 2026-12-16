package structuredoutput

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestDecodeIssueDraft(t *testing.T) {
	const args = `{ "title":"private-title", "description":"private-body", "kind":"bug" }`
	const proposal = `{"action":"propose_issue","arguments":` + args + `}`
	const clarify = `{"action":"need_input"}`
	const fence = "```json\n" + proposal + "\n```"
	limit := fence + strings.Repeat(" ", maxRawBytes-len(fence))
	for _, raw := range []string{proposal, limit} {
		got, err := DecodeIssueDraft(raw)
		if err != nil || got.Action != ActionProposeIssue || string(got.Arguments) != args {
			t.Fatal("合法草稿没有原样保留参数对象")
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v", got, got, got), "private-") {
			t.Fatal("草稿格式化暴露了业务参数")
		}
	}
	if got, err := DecodeIssueDraft(clarify); err != nil || got.Action != ActionNeedInput || got.Arguments != nil {
		t.Fatal("澄清动作不能附带参数")
	}
	for _, tc := range []struct {
		name, raw string
		want      error
	}{
		{"oversize", limit + " ", ErrInvalidJSON},
		{"encoding", strings.Replace(proposal, "private-title", "\xff", 1), ErrInvalidJSON},
		{"multiple", clarify + proposal, ErrInvalidJSON},
		{"trailing", fence + "private-tail", ErrInvalidJSON},
		{"case", `{"Action":"need_input"}`, ErrInvalidJSON},
		{"unknown_key", `{"action":"need_input","private-key":"private-text"}`, ErrInvalidJSON},
		{"duplicate", `{"action":"need_input","action":"private-action"}`, ErrInvalidJSON},
		{"nested_duplicate", `{"action":"propose_issue","arguments":{"private-key":1,"private-\u006bey":2}}`, ErrInvalidJSON},
		{"action_type", `{"action":1}`, ErrInvalidJSON},
		{"missing", `{}`, ErrInvalidSemantics},
		{"unknown_action", `{"action":"private-action"}`, ErrInvalidSemantics},
		{"null_action", `{"action":null}`, ErrInvalidSemantics},
		{"explicit_null", `{"action":"need_input","arguments":null}`, ErrInvalidSemantics},
		{"mixed", `{"action":"need_input","arguments":` + args + `}`, ErrInvalidSemantics},
		{"missing_args", `{"action":"propose_issue"}`, ErrInvalidSemantics},
		{"null_args", `{"action":"propose_issue","arguments":null}`, ErrInvalidSemantics},
		{"array_args", `{"action":"propose_issue","arguments":[]}`, ErrInvalidSemantics},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeIssueDraft(tc.raw)
			if !errors.Is(err, tc.want) || got.Action != "" || got.Arguments != nil {
				t.Fatal("异常草稿未按预期分类或返回了部分数据")
			}
			for cause := err; cause != nil; cause = errors.Unwrap(cause) {
				if strings.Contains(fmt.Sprintf("%v %+v %#v", cause, cause, cause), "private-") {
					t.Fatal("解码错误链暴露了模型输入")
				}
			}
		})
	}
}
