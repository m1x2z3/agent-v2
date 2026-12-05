// Package tool 提供受控的只读工具执行边界。
//
// 模型只能通过结构化决策"请求"工具；执行权在这里：名称精确匹配静态白名单、
// 参数经过有界严格解码、每次调用有超时与输出大小上限。时间工具只读本机时钟，
// 文档搜索通过已配置的 Searcher 访问 Embedding 与数据库，不接受用户指定的数据源。
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agent-v2/internal/document"
)

const (
	// toolTimeout 是时间工具的墙钟上限；文档搜索沿用 Searcher 的总预算。
	//
	// 它是墙钟时间，不是 CPU 时间：调试器断点、进程挂起或机器休眠期间时钟照走，
	// 恢复后调用会按契约返回 context.DeadlineExceeded。这是超时的正确语义，
	// 不是缺陷。调试工具代码时请在 Run 模式运行，或在断点处跳过超时检查。
	toolTimeout = 2 * time.Second
	// maxOutputBytes 是时间工具输出序列化后的上限（4 KiB）。
	maxOutputBytes = 4 << 10
	// maxNameRunes 是错误信息里工具名的最大字符数。
	maxNameRunes = 40
)

// 稳定错误。调用方用 errors.Is 判断，不依赖错误文本。
var (
	// ErrUnknownTool 表示工具名不在静态白名单中。
	ErrUnknownTool = errors.New("tool: unknown tool")
	// ErrInvalidArguments 表示参数不是合法的单个 JSON object 或字段不合法。
	ErrInvalidArguments = errors.New("tool: invalid arguments")
	// ErrToolFailed 表示工具执行失败或输出超出大小上限。
	ErrToolFailed = errors.New("tool: execution failed")
)

// 工具名常量。外部只通过这些名称与 Executor 交互。
const (
	NameGetCurrentTime    = "get_current_time"
	NameSearchProjectDocs = "search_project_docs"
)

// Definition 是可信工具目录的一项，用于构造决策提示词。
type Definition struct {
	Name            string
	Description     string
	ArgumentsSchema string
}

// Result 是一次成功执行的输出。
type Result struct {
	ToolName string
	// Output 是已编码的 JSON object；返回前已复制，调用方修改不会影响内部状态。
	Output json.RawMessage
}

// Executor 持有可信工具依赖，构造后不可变；Store 生命周期由调用方管理。
type Executor struct {
	now      func() time.Time
	searcher *document.Searcher
}

// NewExecutor 不联网；searcher 为 nil 时只提供时间工具，不回退内置语料。
func NewExecutor(searcher *document.Searcher) *Executor {
	return &Executor{now: time.Now, searcher: searcher}
}

// Definitions 返回可信工具目录的副本，调用方无法修改内部定义。
func (e *Executor) Definitions() []Definition {
	definitions := []Definition{
		{
			Name:            NameGetCurrentTime,
			Description:     "查询指定时区的当前时间。timezone 可省略，默认 UTC，必须是 IANA 时区名。",
			ArgumentsSchema: `{"timezone":"Asia/Shanghai"}（timezone 可选）`,
		},
	}
	if e.searcher != nil {
		definitions = append(definitions, Definition{
			Name:            NameSearchProjectDocs,
			Description:     "检索当前生效的项目文档，返回最多 3 个完整原文片段及来源。query 必填，最多 200 字符；结果不保证足以回答问题。",
			ArgumentsSchema: `{"query":"Eino"}`,
		})
	}
	return definitions
}

// Invoke 执行一次工具调用。
//
// 名称必须精确匹配白名单；参数由具体工具独立严格解码，不假设调用方已经校验过。
// 调用前后都会检查 Context，取消与超时保留 errors.Is 判断能力。
//
// 时间工具独立限制为 2 秒；搜索由 Searcher 限制总预算，二者都继承父级截止时间。
func (e *Executor) Invoke(ctx context.Context, name string, arguments json.RawMessage) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("tool: %s: %w", truncateName(name), err)
	}

	var (
		encoded json.RawMessage
		err     error
	)

	switch name {
	case NameGetCurrentTime:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, toolTimeout)
		defer cancel()
		var output any
		output, err = e.getCurrentTime(arguments)
		if err == nil {
			encoded, err = json.Marshal(output)
			if err != nil {
				return Result{}, fmt.Errorf("%w: result could not be encoded", ErrToolFailed)
			}
			if len(encoded) > maxOutputBytes {
				return Result{}, fmt.Errorf("%w: result exceeds %d bytes", ErrToolFailed, maxOutputBytes)
			}
		}
	case NameSearchProjectDocs:
		if e.searcher == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, NameSearchProjectDocs)
		}
		encoded, err = e.searchProjectDocs(ctx, arguments)
	default:
		return Result{}, fmt.Errorf("%w: %q", ErrUnknownTool, truncateName(name))
	}
	if err != nil {
		return Result{}, err
	}

	// 编码完成后仍检查父级预算，避免把取消中的结果交给下一轮模型。
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("tool: %s: %w", truncateName(name), err)
	}

	return Result{ToolName: name, Output: append(json.RawMessage(nil), encoded...)}, nil
}

// truncateName 限制错误信息里的工具名长度。
func truncateName(name string) string {
	runes := []rune(name)
	if len(runes) <= maxNameRunes {
		return name
	}
	return string(runes[:maxNameRunes]) + "..."
}
