package jsonstrict

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// ErrUnknownField 表示对象 key 与目标结构体的 json 字段名不精确匹配。
var ErrUnknownField = errors.New("jsonstrict: unknown object field")

// CheckExactFields 要求 JSON 对象的所有顶层 key 与 target 结构体的 json 字段名精确匹配。
//
// 为什么需要它：encoding/json 在把 key 匹配到结构体字段时会做大小写不敏感回退，
// 且 DisallowUnknownFields 不会拒绝「已知字段的大小写变体」。于是
// {"action":"answer","Action":"call_tool"} 会被当作同一个字段先后赋值、后者生效，
// 精确重复 key 检查（Check）看不出来，因为它比较的是原始 key 字符串。
//
// 该检查只作用于已知 Schema 的顶层 key，不递归：嵌套 object 的 key 语义由调用方
// 自行负责（例如结构化输出的 arguments 是工具自定义参数，不能按固定 Schema 校验）。
func CheckExactFields(data []byte, target any) error {
	allowed, err := jsonFieldNames(target)
	if err != nil {
		return err
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}

	for key := range object {
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("%w: %q", ErrUnknownField, truncateKey(key))
		}
	}

	return nil
}

// jsonFieldNames 从结构体的 json tag 推导允许的字段名集合。
func jsonFieldNames(target any) (map[string]struct{}, error) {
	value := reflect.ValueOf(target)
	if !value.IsValid() || value.Kind() != reflect.Ptr || value.IsNil() {
		return nil, errors.New("jsonstrict: target must be a non-nil pointer to struct")
	}

	structType := value.Elem().Type()
	if structType.Kind() != reflect.Struct {
		return nil, errors.New("jsonstrict: target must be a pointer to struct")
	}

	names := make(map[string]struct{}, structType.NumField())
	for i := 0; i < structType.NumField(); i++ {
		tag, ok := structType.Field(i).Tag.Lookup("json")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		names[name] = struct{}{}
	}

	return names, nil
}
