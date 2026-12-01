// Package jsonstrict 提供最小的 JSON 严格性检查：拒绝 object 中的重复 key。
//
// 标准库 encoding/json 对重复 key 采用 last-wins，且 DisallowUnknownFields
// 不会报错。结构化输出与工具参数都依赖「同一字段只有一个值」的前提，
// 因此在二者共用的边界上先做一次显式检查。
//
// 本包只做这一件事：不提供 schema 校验、不提供解码封装，也不建立通用 JSON 框架。
package jsonstrict

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// 稳定错误。
var (
	// ErrDuplicateKey 表示某个 object 出现了重复 key。
	ErrDuplicateKey = errors.New("jsonstrict: duplicate object key")
	// ErrTrailingData 表示 JSON 值之后还有多余内容。
	ErrTrailingData = errors.New("jsonstrict: trailing data after JSON value")
	// ErrDepthExceeded 表示嵌套过深。
	ErrDepthExceeded = errors.New("jsonstrict: nesting too deep")
)

// maxDepth 限制嵌套层数，避免递归检查被深层输入拖垮。
const maxDepth = 32

// maxKeyRunes 是错误信息里 key 名的最大字符数。
const maxKeyRunes = 40

// Check 遍历整个 JSON 文档，拒绝任何 object 出现重复 key，并要求整段只有一个 JSON 值。
//
// 错误信息只包含 key 名和固定描述，不包含 key 对应的原始值。
func Check(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))

	if err := checkValue(decoder, 0); err != nil {
		return err
	}

	// 值之后只允许空白，否则视为尾部垃圾。
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return ErrTrailingData
		}
		return ErrTrailingData
	}

	return nil
}

// checkValue 递归检查一个 JSON 值（object、array 或标量）。
func checkValue(decoder *json.Decoder, depth int) error {
	if depth > maxDepth {
		return ErrDepthExceeded
	}

	token, err := decoder.Token()
	if err != nil {
		// 语法错误交给调用方按无效 JSON 处理，这里只做透传。
		return err
	}

	delim, ok := token.(json.Delim)
	if !ok {
		// 标量：无需继续。
		return nil
	}

	switch delim {
	case '{':
		return checkObject(decoder, depth)
	case '[':
		return checkArray(decoder, depth)
	default:
		// 不该出现的结束符，交给上层按无效 JSON 处理。
		return errors.New("jsonstrict: unexpected closing delimiter")
	}
}

// checkObject 检查 object 的 key 唯一性，并递归检查其值。
func checkObject(decoder *json.Decoder, depth int) error {
	seen := make(map[string]struct{})

	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}

		key, ok := keyToken.(string)
		if !ok {
			return errors.New("jsonstrict: object key is not a string")
		}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("%w: %q", ErrDuplicateKey, truncateKey(key))
		}
		seen[key] = struct{}{}

		if err := checkValue(decoder, depth+1); err != nil {
			return err
		}
	}

	// 消费 object 的结束符。
	_, err := decoder.Token()
	return err
}

// checkArray 递归检查数组元素。
func checkArray(decoder *json.Decoder, depth int) error {
	for decoder.More() {
		if err := checkValue(decoder, depth+1); err != nil {
			return err
		}
	}

	_, err := decoder.Token()
	return err
}

// truncateKey 按 rune 截断 key 名，避免把超大字段名写进错误信息。
func truncateKey(key string) string {
	runes := []rune(key)
	if len(runes) <= maxKeyRunes {
		return key
	}
	return string(runes[:maxKeyRunes]) + "..."
}
