// Package tool 提供受控的只读工具执行边界。
//
// 模型只能通过结构化决策"请求"工具；执行权在这里：名称精确匹配静态白名单、
// 参数经过有界严格解码、每次调用有超时与输出大小上限。时间工具只读本机时钟，
// 文档搜索通过 Searcher 访问 Embedding 与数据库，Issue 通过 Reader 查询并校验外发批准；
// 两者都只使用可信团队，不接受模型指定的数据源。
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/issue"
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
	NameGetIssue          = "get_issue"
	NameListRecentCommits = "list_recent_commits"
	NameSearchErrorLogs   = "search_error_logs"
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

// IdentityRechecker 在每次工具执行前重新读取当前账号、成员和角色；
// 实现方必须是 auth.IdentityService，不能把登录时的身份快照当权限缓存。
type IdentityRechecker interface {
	Recheck(context.Context) (auth.CurrentIdentity, error)
}

// Executor 持有可信工具依赖，构造后不可变；Store 生命周期由调用方管理。
type Executor struct {
	now       func() time.Time
	searcher  *document.Searcher
	identity  IdentityRechecker
	issues    *issue.Reader
	commits   *gitrepo.Reader
	errorLogs *errorlog.Reader
}

// NewExecutor 注入身份复查及文档、Issue、Git、错误日志读取依赖。
// 对应读取依赖为 nil 时不公布该工具，直接调用返回未知工具；
// identity 为 nil 时所有工具拒绝执行。
func NewExecutor(searcher *document.Searcher, identity IdentityRechecker, issues *issue.Reader, commits *gitrepo.Reader, errorLogs *errorlog.Reader) *Executor {
	return &Executor{now: time.Now, searcher: searcher, identity: identity, issues: issues, commits: commits, errorLogs: errorLogs}
}

// authorize 在每次工具执行前复查当前身份，并用新身份判断本次操作权限。
// 复查发生在模型给出工具意图之后、工具真正执行之前；不缓存结果。
func (e *Executor) authorize(ctx context.Context, operation auth.Operation) (auth.CurrentIdentity, context.Context, error) {
	if e == nil || e.identity == nil {
		// 缺少复查依赖时默认拒绝，不沿用登录快照或 local 身份。
		return auth.CurrentIdentity{}, ctx, auth.ErrUnauthenticated
	}
	identity, err := e.identity.Recheck(ctx)
	if err != nil {
		return auth.CurrentIdentity{}, ctx, err
	}
	// 使用本次查库得到的新身份继续授权；不能拿旧角色判断。
	rechecked, err := auth.WithIdentity(ctx, identity)
	if err != nil {
		return auth.CurrentIdentity{}, ctx, err
	}
	if _, err := auth.Authorize(rechecked, operation); err != nil {
		return auth.CurrentIdentity{}, ctx, err
	}
	return identity, rechecked, nil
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
	if e.issues != nil {
		definitions = append(definitions, Definition{
			Name:            NameGetIssue,
			Description:     "按编号查询当前团队已批准外发的 Issue。issue_id 必填，例如 ISSUE-001；未找到返回 found=false，未批准或查询故障返回错误。",
			ArgumentsSchema: `{"issue_id":"ISSUE-001"}`,
		})
	}
	if e.commits != nil {
		definitions = append(definitions, Definition{
			Name:            NameListRecentCommits,
			Description:     "查询当前团队已登记的本地 Git 仓库 main 第一父链提交摘要。repository_id 必填；目标不明确时应请用户补充，不要猜测或默认选择。limit 可选，默认 5，最多 20。",
			ArgumentsSchema: `{"repository_id":"app-api","limit":5}`,
		})
	}
	if e.errorLogs != nil {
		definitions = append(definitions, Definition{
			Name:            NameSearchErrorLogs,
			Description:     "查询当前团队固定种子错误日志。start_time 和 end_time 必填（RFC3339，最多 6 位小数秒，半开区间）；service/error_type 可选精确匹配，keyword 可选区分大小写字面包含；limit 可选默认 10、最多 20。结果仅为人工确认的非敏感样例。",
			ArgumentsSchema: `{"start_time":"2026-12-01T00:00:00Z","end_time":"2026-12-02T00:00:00Z","service":"auth-api","error_type":"timeout","keyword":"timed out","limit":10}`,
		})
	}
	return definitions
}

// Invoke 执行一次工具调用。
//
// 名称必须精确匹配白名单；参数由具体工具独立严格解码，不假设调用方已经校验过。
// 调用前后都会检查 Context，取消与超时保留 errors.Is 判断能力。
//
// 时间工具独立限制为 2 秒；搜索由 Searcher 限制总预算，Issue/Git/日志查询与批准
// 分别由各自 Reader 限制预算，所有工具都继承父级截止时间。
func (e *Executor) Invoke(ctx context.Context, name string, arguments json.RawMessage) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("tool: %s: %w", truncateName(name), err)
	}

	// 先确认工具名合法，再在任何执行（包括时间工具）之前复查身份。
	var operation auth.Operation
	switch name {
	case NameGetCurrentTime:
		operation = auth.OperationRunAgent
	case NameSearchProjectDocs:
		if e.searcher == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, NameSearchProjectDocs)
		}
		operation = auth.OperationSearchDocuments
	case NameGetIssue:
		if e.issues == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, NameGetIssue)
		}
		operation = auth.OperationGetIssue
	case NameListRecentCommits:
		if e.commits == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, NameListRecentCommits)
		}
		operation = auth.OperationListRecentCommits
	case NameSearchErrorLogs:
		if e.errorLogs == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, NameSearchErrorLogs)
		}
		operation = auth.OperationSearchErrorLogs
	default:
		return Result{}, fmt.Errorf("%w: %q", ErrUnknownTool, truncateName(name))
	}

	identity, recheckedCtx, err := e.authorize(ctx, operation)
	if err != nil {
		return Result{}, fmt.Errorf("tool: %s: %w", truncateName(name), err)
	}

	var (
		encoded json.RawMessage
		execErr error
	)

	switch name {
	case NameGetCurrentTime:
		var cancel context.CancelFunc
		recheckedCtx, cancel = context.WithTimeout(recheckedCtx, toolTimeout)
		defer cancel()
		var output any
		output, execErr = e.getCurrentTime(arguments)
		if execErr == nil {
			encoded, execErr = json.Marshal(output)
			if execErr != nil {
				return Result{}, fmt.Errorf("%w: result could not be encoded", ErrToolFailed)
			}
			if len(encoded) > maxOutputBytes {
				return Result{}, fmt.Errorf("%w: result exceeds %d bytes", ErrToolFailed, maxOutputBytes)
			}
		}
	case NameSearchProjectDocs:
		encoded, execErr = e.searchProjectDocs(recheckedCtx, arguments, identity.Membership.TenantID)
	case NameGetIssue:
		encoded, execErr = e.getIssue(recheckedCtx, arguments, identity.Membership.TenantID)
	case NameListRecentCommits:
		encoded, execErr = e.listRecentCommits(recheckedCtx, arguments, identity.Membership.TenantID)
	case NameSearchErrorLogs:
		encoded, execErr = e.searchErrorLogs(recheckedCtx, arguments, identity.Membership.TenantID)
	}
	if execErr != nil {
		return Result{}, execErr
	}

	// 编码完成后仍检查本次执行预算（含时间工具自己的超时），
	// 避免把已取消的结果交给下一轮模型。
	if err := recheckedCtx.Err(); err != nil {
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
