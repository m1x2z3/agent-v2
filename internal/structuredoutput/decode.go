package structuredoutput

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"agent-v2/internal/jsonstrict"
)

// maxRawBytes 是原始模型输出的上限（64 KiB）；代码围栏也计入这个限制。
const maxRawBytes = 64 << 10

// maxFieldNameRunes 是错误信息里字段名的最大字符数。
const maxFieldNameRunes = 40

// 两类稳定错误：JSON/结构问题与业务语义问题。调用方用 errors.Is 区分。
var (
	// ErrInvalidJSON 表示响应不是单个、符合结构要求的 JSON object。
	ErrInvalidJSON = errors.New("structuredoutput: invalid JSON")
	// ErrInvalidSemantics 表示 JSON 合法但字段缺失、为空或组合不成立。
	ErrInvalidSemantics = errors.New("structuredoutput: invalid semantics")
)

// DecodeTaskAnalysis 解码并校验 TaskAnalysis。
func DecodeTaskAnalysis(raw string) (TaskAnalysis, error) {
	out, err := decodeInto[TaskAnalysis](raw)
	if err != nil {
		return TaskAnalysis{}, err
	}
	if err := out.validate(); err != nil {
		return TaskAnalysis{}, err
	}
	return out, nil
}

// DecodeToolDecision 解码并校验 ToolDecision。它只产出数据，不执行任何工具。
func DecodeToolDecision(raw string) (ToolDecision, error) {
	out, err := decodeInto[ToolDecision](raw)
	if err != nil {
		return ToolDecision{}, err
	}
	if err := out.validate(); err != nil {
		return ToolDecision{}, err
	}
	return out, nil
}

// DecodeFinalAnswer 解码并校验 FinalAnswer。
func DecodeFinalAnswer(raw string) (FinalAnswer, error) {
	out, err := decodeInto[FinalAnswer](raw)
	if err != nil {
		return FinalAnswer{}, err
	}
	if err := out.validate(); err != nil {
		return FinalAnswer{}, err
	}
	return out, nil
}

// decodeInto 是三种类型共用的严格解码：有界、单值、顶层必须是 object、拒绝未知字段。
func decodeInto[T any](raw string) (T, error) {
	var zero T

	if len(raw) > maxRawBytes {
		return zero, fmt.Errorf("%w: response exceeds %d bytes", ErrInvalidJSON, maxRawBytes)
	}

	body, err := normalizeFence(raw)
	if err != nil {
		return zero, err
	}

	// 顶层必须是 JSON object：直接挡掉 null、数组、字符串和数字。
	if !strings.HasPrefix(body, "{") {
		return zero, fmt.Errorf("%w: response must be a JSON object", ErrInvalidJSON)
	}

	// 标准库对重复 key 采用 last-wins，strict 边界必须先拒绝，
	// 否则模型可以给出两个矛盾的 action。
	if err := jsonstrict.Check([]byte(body)); err != nil {
		return zero, fmt.Errorf("%w: %s", ErrInvalidJSON, strictReason(err))
	}

	var out T

	// 顶层的 key 必须与结构体字段名精确匹配：标准库匹配字段时会大小写不敏感回退，
	// 只靠 Check 与 DisallowUnknownFields 挡不住 {"action":...,"Action":...}。
	if err := jsonstrict.CheckExactFields([]byte(body), &out); err != nil {
		return zero, fmt.Errorf("%w: %s", ErrInvalidJSON, strictReason(err))
	}

	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&out); err != nil {
		return zero, fmt.Errorf("%w: %s", ErrInvalidJSON, jsonReason(err))
	}

	// 只允许一个完整 JSON 值；还有内容说明是第二个值或尾部垃圾。
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return zero, fmt.Errorf("%w: response must contain exactly one JSON value", ErrInvalidJSON)
	}

	return out, nil
}

// normalizeFence 做有限代码围栏规范化。
//
// 只接受「整个响应恰好是一个 ``` 或 ```json 围栏」：围栏外不得有其它文字。
// 围栏内不按字面 ``` 做拒绝——JSON 字符串里合法出现的反引号不应该让解析失败，
// 真正的多重围栏会在后面的 JSON 解析阶段因为「尾部数据」被拒绝。
func normalizeFence(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: response is empty", ErrInvalidJSON)
	}
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed, nil
	}
	if len(trimmed) < 6 || !strings.HasSuffix(trimmed, "```") {
		return "", fmt.Errorf("%w: code fence is not closed", ErrInvalidJSON)
	}

	body := trimmed[3 : len(trimmed)-3]

	// 语言标识只允许空或 json；大小写不敏感，模型偶尔会输出 ```JSON。
	body = strings.TrimSpace(trimJSONPrefix(body))
	if body == "" {
		return "", fmt.Errorf("%w: response is empty", ErrInvalidJSON)
	}

	return body, nil
}

// trimJSONPrefix 去掉开头的 json 语言标识，大小写不敏感。
//
// 只匹配前缀本身，不匹配 json5 之类的其它语言标识：那种情况会在后续
// 「顶层必须是 JSON object」的检查处失败。
func trimJSONPrefix(s string) string {
	const prefix = "json"
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):]
	}
	return s
}

// truncateRunes 按 rune 截断，超长时补省略号。
func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

// strictReason 把 jsonstrict 的错误转成安全描述。
//
// 重复 key 只报 key 名（jsonstrict 已截断），不回显对应的值。
func strictReason(err error) string {
	if errors.Is(err, jsonstrict.ErrDuplicateKey) {
		return strings.TrimPrefix(err.Error(), "jsonstrict: ")
	}
	if errors.Is(err, jsonstrict.ErrDepthExceeded) {
		return "response is nested too deeply"
	}
	if errors.Is(err, jsonstrict.ErrTrailingData) {
		return "response must contain exactly one JSON value"
	}
	if errors.Is(err, jsonstrict.ErrUnknownField) {
		return strings.TrimPrefix(err.Error(), "jsonstrict: ")
	}
	return "response is not valid JSON"
}

// jsonReason 把解码错误转成不含原始内容的安全原因。
//
// 语法错误与字段名问题已经在 jsonstrict 阶段（Check / CheckExactFields）拦下，
// 走到这里通常只剩字段类型不匹配，所以只暴露字段名，不回显字段值。
func jsonReason(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return fmt.Sprintf("field %q has an unexpected JSON type", truncateRunes(typeErr.Field, maxFieldNameRunes))
		}
		return "a value has an unexpected JSON type"
	}

	return "response is not valid JSON"
}
