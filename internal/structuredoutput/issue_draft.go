package structuredoutput

import (
	"encoding/json"
	"fmt"
)

const (
	// ActionProposeIssue 表示模型提出一项明确的 Issue 创建草案。
	ActionProposeIssue = "propose_issue"
	// ActionNeedInput 表示模型认为信息不足，需要申请人补充。
	ActionNeedInput = "need_input"
)

// IssueDraft 是模型提出的不可信草稿；Arguments 保留原始 JSON 对象，不在这里解析业务字段。
type IssueDraft struct {
	Action    string
	Arguments json.RawMessage
}

func (IssueDraft) String() string   { return "structuredoutput.IssueDraft{redacted}" }
func (IssueDraft) GoString() string { return "structuredoutput.IssueDraft{redacted}" }

type issueDraftWire struct {
	Action    *string         `json:"action"`
	Arguments json.RawMessage `json:"arguments"`
}

// DecodeIssueDraft 严格解析草稿动作；业务参数字节边界和字段规则由 tool 解析器负责。
//
// 只接受一个 JSON object（可带单个 json 围栏）：
//   - propose_issue 必须带一个对象形式的 arguments；
//   - need_input 必须省略 arguments，显式 null 也拒绝。
//
// 解码错误只保留稳定的 JSON/语义分类，不拼接原始模型内容或底层字段名。
func DecodeIssueDraft(raw string) (IssueDraft, error) {
	wire, err := decodeDocumentInto[issueDraftWire](raw)
	if err != nil {
		return IssueDraft{}, err
	}
	if wire.Action == nil {
		return IssueDraft{}, fmt.Errorf("%w: issue action is required", ErrInvalidSemantics)
	}
	switch *wire.Action {
	case ActionNeedInput:
		// 用 nil 区分省略；显式 null 或空对象都不是“未提供参数”。
		if len(wire.Arguments) != 0 {
			return IssueDraft{}, fmt.Errorf("%w: need_input must omit arguments", ErrInvalidSemantics)
		}
		return IssueDraft{Action: ActionNeedInput}, nil
	case ActionProposeIssue:
		if !isJSONObject(wire.Arguments) {
			return IssueDraft{}, fmt.Errorf("%w: propose_issue requires a JSON object", ErrInvalidSemantics)
		}
		return IssueDraft{Action: ActionProposeIssue, Arguments: append(json.RawMessage(nil), wire.Arguments...)}, nil
	default:
		return IssueDraft{}, fmt.Errorf("%w: unknown issue action", ErrInvalidSemantics)
	}
}
