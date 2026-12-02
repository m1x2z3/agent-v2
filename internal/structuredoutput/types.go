// Package structuredoutput 定义模型结构化输出的数据契约与严格解码规则。
//
// 只接受符合约定的单个 JSON object：不做 Repair、不从解释文字里提取 JSON、
// 不忽略未知字段。解码失败分为两类稳定错误：JSON/结构问题（ErrInvalidJSON）
// 与业务语义问题（ErrInvalidSemantics），调用方用 errors.Is 区分。
package structuredoutput

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ToolDecision.Action 的合法取值。
const (
	ActionCallTool = "call_tool"
	ActionAnswer   = "answer"
	// ActionContinue 表示本轮不执行工具、继续下一轮决策；
	// 它与 answer 一样不得携带任何工具字段。
	ActionContinue = "continue"
)

// TaskAnalysis 是模型对用户任务的一次摘要。
type TaskAnalysis struct {
	Summary string `json:"summary"`
}

// validate 执行业务校验；JSON 解出来不代表语义成立。
func (t TaskAnalysis) validate() error {
	if strings.TrimSpace(t.Summary) == "" {
		return fmt.Errorf("%w: summary must not be empty", ErrInvalidSemantics)
	}
	if strings.ContainsRune(t.Summary, 0) {
		return fmt.Errorf("%w: summary must not contain NUL", ErrInvalidSemantics)
	}
	return nil
}

// ToolDecision 是模型对「是否调用工具」的结构化意图。
//
// 它只代表不可信的模型意图：既不构成授权事实，也不代表工具已被允许执行。
// 本阶段只做语法与字段组合校验，工具名允许列表属于后续可信执行边界的职责。
type ToolDecision struct {
	Action    string          `json:"action"`
	ToolName  string          `json:"tool_name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// validate 校验 action 与其它字段的互斥关系。
func (d ToolDecision) validate() error {
	switch d.Action {
	case ActionCallTool:
		if strings.TrimSpace(d.ToolName) == "" {
			return fmt.Errorf("%w: tool_name is required when action is %q", ErrInvalidSemantics, ActionCallTool)
		}
		if !isJSONObject(d.Arguments) {
			return fmt.Errorf("%w: arguments must be a JSON object when action is %q", ErrInvalidSemantics, ActionCallTool)
		}
		return nil

	case ActionAnswer, ActionContinue:
		if strings.TrimSpace(d.ToolName) != "" {
			return fmt.Errorf("%w: tool_name must be omitted when action is %q", ErrInvalidSemantics, d.Action)
		}
		if !isNullJSON(d.Arguments) {
			return fmt.Errorf("%w: arguments must be null or omitted when action is %q", ErrInvalidSemantics, d.Action)
		}
		return nil

	default:
		return fmt.Errorf("%w: action must be %q, %q or %q", ErrInvalidSemantics, ActionCallTool, ActionAnswer, ActionContinue)
	}
}

// isNullJSON 判断参数是否为空或 null。
func isNullJSON(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

// isJSONObject 判断参数是否为 JSON object（空 object 合法）。
func isJSONObject(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed[0] != '{' {
		return false
	}

	var probe map[string]json.RawMessage
	return json.Unmarshal([]byte(trimmed), &probe) == nil
}

// FinalAnswer 是给用户的最终答案。
type FinalAnswer struct {
	Answer string `json:"answer"`
}

// validate 执行业务校验。
func (a FinalAnswer) validate() error {
	if strings.TrimSpace(a.Answer) == "" {
		return fmt.Errorf("%w: answer must not be empty", ErrInvalidSemantics)
	}
	if strings.ContainsRune(a.Answer, 0) {
		return fmt.Errorf("%w: answer must not contain NUL", ErrInvalidSemantics)
	}
	return nil
}
