package tool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agent-v2/internal/jsonstrict"
)

// maxArgumentBytes 是工具参数原始大小的上限（8 KiB）。
const maxArgumentBytes = 8 << 10

// maxArgumentFieldRunes 是错误信息里字段名的最大字符数。
const maxArgumentFieldRunes = 40

// decodeArguments 严格解码工具参数：有界、单个 JSON object、无重复 key、无未知字段。
//
// 不假设入参一定经过 structuredoutput：工具边界必须自己拒绝歧义输入。
func decodeArguments(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: arguments are required", ErrInvalidArguments)
	}
	if len(raw) > maxArgumentBytes {
		return fmt.Errorf("%w: arguments exceed %d bytes", ErrInvalidArguments, maxArgumentBytes)
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return fmt.Errorf("%w: arguments are empty", ErrInvalidArguments)
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("%w: arguments must be a JSON object", ErrInvalidArguments)
	}

	// 重复 key 与尾部数据先由 jsonstrict 拦住，避免 last-wins 模糊语义。
	if err := jsonstrict.Check([]byte(trimmed)); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidArguments, argumentReason(err))
	}

	// 顶层 key 必须与参数结构体字段名精确匹配：标准库会大小写不敏感回退，
	// {"timezone":...,"TIMEZONE":...} 会依次写入同一字段、后者生效。
	if err := jsonstrict.CheckExactFields([]byte(trimmed), target); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidArguments, argumentReason(err))
	}

	decoder := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidArguments, argumentDecodeReason(err))
	}

	return nil
}

// argumentReason 把 jsonstrict 的错误转成安全描述，不包含参数值。
func argumentReason(err error) string {
	if errors.Is(err, jsonstrict.ErrDuplicateKey) {
		return strings.TrimPrefix(err.Error(), "jsonstrict: ")
	}
	if errors.Is(err, jsonstrict.ErrDepthExceeded) {
		return "arguments are nested too deeply"
	}
	if errors.Is(err, jsonstrict.ErrTrailingData) {
		return "arguments must contain exactly one JSON value"
	}
	if errors.Is(err, jsonstrict.ErrUnknownField) {
		return strings.TrimPrefix(err.Error(), "jsonstrict: ")
	}
	return "arguments are not valid JSON"
}

// argumentDecodeReason 把解码错误转成只含字段名的安全描述。
func argumentDecodeReason(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return fmt.Sprintf("field %q has an unexpected JSON type", truncateField(typeErr.Field))
		}
		return "a value has an unexpected JSON type"
	}

	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return "unknown field " + truncateField(strings.Trim(name, `"`))
	}

	return "arguments are not valid JSON"
}

// truncateField 按 rune 截断字段名，避免把超长内容写进错误。
func truncateField(name string) string {
	runes := []rune(name)
	if len(runes) <= maxArgumentFieldRunes {
		return name
	}
	return string(runes[:maxArgumentFieldRunes]) + "..."
}

// ValidateToolArguments 复用各工具的真实参数解析规则，只校验，不访问 Store、Reader 或网络。
// 需要绑定返回结果的调用方直接使用对应 Parse 函数，避免重复解码。
func ValidateToolArguments(name string, raw json.RawMessage) error {
	switch name {
	case NameSearchProjectDocs:
		_, err := ParseSearchProjectDocsArguments(raw)
		return err
	case NameGetIssue:
		_, err := ParseIssueArguments(raw)
		return err
	case NameListRecentCommits:
		_, _, err := ParseListRecentCommitsArguments(raw)
		return err
	case NameSearchErrorLogs:
		_, err := ParseSearchErrorLogsArguments(raw)
		return err
	default:
		return ErrUnknownTool
	}
}
