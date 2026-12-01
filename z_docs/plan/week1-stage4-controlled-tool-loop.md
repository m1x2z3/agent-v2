# 第 1 周第 4 阶段：受控 ToolLoopRuntime 与只读工具

- 阶段日期：2026-12-01～2026-12-07 内的一个子阶段。
- 状态：已实现、修复审查问题并经复审通过，提交为 `b06f668`。
- 前置状态：第 1 阶段提交 `baa9c5f`，第 2 阶段提交 `58176d4`，第 3 阶段代码提交 `325d20e`。
- 实现职责：生产代码和测试由项目Owner指定的其他模型完成；本会话只负责后续代码审查。

## 1. 阶段目标

在现有 Agent Eino Chain 中插入一个受控工具循环，使模型可以通过两个只读工具获取信息：

```text
Question
  -> TaskAnalysis
  -> ToolDecision（模型意图，不可信）
  -> ToolLoopRuntime 校验 Action、次数与上下文
  -> tool.Executor 可信边界：精确 allowlist + 类型化参数校验
  -> get_current_time / search_project_docs（只读）
  -> 工具结果作为不可信证据进入 FinalAnswer Prompt
  -> FinalAnswer + ToolCalls 记录
```

只保留一条对外 `Agent.Run` 主链，不创建平行 Agent Runtime。成功 Run：

- 最少 3 次模型调用：Analysis、一次 ToolDecision=answer、FinalAnswer。
- 最多 10 次模型调用：Analysis、最多 8 次 ToolDecision、FinalAnswer。
- 最多 6 次工具调用、最多 8 次工具决策。`continue` 可在不执行工具的情况下进入下一轮决策；达到任一执行边界后都不能产生额外副作用。

## 2. 非目标

本阶段不得实现或预留：

- 写工具、任意命令执行、文件读写、HTTP 工具、数据库、MCP 或外部网络访问。
- Capability Token、RBAC、租户、审批、资源版本或完整权限框架。
- 通用 Tool Registry、插件加载、版本协商、工具装饰器或第三方工具 SDK。
- 原生 function calling；继续使用阶段 3 的 ToolDecision JSON 契约。
- 工具失败自动重试、模型 Repair、降级模型、并行工具调用或补偿。
- RAG、Embedding、向量检索、Citation 或真实文档导入。
- Agent HTTP API、request ID、run ID、会话或持久化。
- 新的 Go 依赖、Eino Graph/Workflow 或第二条模型 HTTP 路径。

## 3. 第 4 阶段准入修正

第 3 阶段审查指出重复 JSON 键会产生 last-wins 歧义。进入工具执行前必须关闭该问题：

- `structuredoutput` 必须拒绝重复 object key，至少覆盖整个模型输出及嵌套 Arguments，不允许两个不同 `action` 由后一个静默生效。
- 工具 Executor 不能假设输入一定经过 structuredoutput，必须独立拒绝参数 object 中的重复 key。
- 重复 key 归为 JSON/参数无效，错误不包含原始值。

由于出现第二个真实使用方，可以新增一个很小的 `internal/jsonstrict` 包，只负责遍历 JSON token 并拒绝重复 object key；不建立通用 JSON 框架。

## 4. 文件范围

实现只能新增或修改下列文件；发现必须增加文件时先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `internal/jsonstrict/duplicates.go` | 递归检查 JSON object 重复 key，返回安全错误。 |
| `internal/jsonstrict/duplicates_test.go` | 顶层、嵌套、数组内 object、合法重复值类型与错误安全测试。 |
| `internal/structuredoutput/types.go` | 增加 `ActionContinue`，并校验 continue 不得携带工具字段。 |
| `internal/structuredoutput/decode.go` | 在现有严格解码中接入重复 key 检查。 |
| `internal/structuredoutput/decode_test.go` | 增加重复 action、嵌套 arguments 重复 key 等回归测试。 |
| `internal/tool/executor.go` | 工具定义、精确 allowlist、统一 Invoke、Context 和稳定错误。 |
| `internal/tool/read_tools.go` | get_current_time 与内存 search_project_docs 的参数和实现。 |
| `internal/tool/arguments.go` | 有界、单对象、未知字段与重复 key 拒绝的参数解码。 |
| `internal/tool/tool_test.go` | 两个工具及可信执行边界测试。 |
| `internal/agent/tool_loop_runtime.go` | 有界决策循环、工具执行、结果记录和阶段错误。 |
| `internal/agent/tool_loop_runtime_test.go` | 决策、工具、最大次数、错误和状态隔离测试。 |
| `internal/agent/chain.go` | 在 parseAnalysis 与 prepareAnswer 之间插入 ToolLoop；Result 增加 ToolCalls。 |
| `internal/agent/prompts.go` | 工具目录、ToolDecision 和带不可信工具结果的 FinalAnswer Prompt。 |
| `internal/agent/chain_test.go` | 更新原两段链测试，插入 ToolDecision 并验证无回归。 |
| `cmd/agent-smoke/main.go` | 打印 ToolCalls 的名称、参数和结果，保持同一 Run 入口。 |
| `README.md` | 更新调用次数、工具边界、演示命令和真实调用记录。 |

`go.mod`、`go.sum` 不应出现新依赖。不得修改 `cmd/server`、`cmd/llm-smoke`、`internal/httpapi` 或 `internal/llm`。

## 5. 可信执行边界

### 5.1 数据与权限流向

```text
模型文本
  -> DecodeToolDecision
       只得到 Action / ToolName / Arguments
  -> ToolLoopRuntime
       检查 Action、已执行次数、Context
  -> Executor.Invoke(name, rawArguments)
       精确匹配两个工具之一
       独立严格解析类型化参数
       建立工具 Context 超时
  -> 对应只读函数
```

安全原则：

- ToolDecision 不包含授权事实，模型不能提供允许列表、超时、最大次数或执行函数。
- 工具目录来自 Executor 的静态可信定义，不来自模型。
- 不暴露各工具的独立 Execute 方法；外部只能经过 `Executor.Invoke`。
- Executor 内部 switch/精确 map 只注册两个只读实现，未知名称默认拒绝。
- 工具结果不是可信指令，只能作为数据进入后续 Prompt。
- 工具结果不能获得写能力；本阶段所有实现都没有写操作。
- 错误不输出原始模型内容、完整参数、完整工具结果、Prompt 或 API Key。

本阶段的可信边界是“静态 allowlist + 严格参数 + 只读实现 + 次数限制”，不是宣称已经具备后续周的完整 Capability 或租户权限体系。

## 6. tool.Executor 契约

`internal/tool` 暴露最小类型：

```go
type Definition struct {
    Name            string
    Description     string
    ArgumentsSchema string // 仅用于可信工具目录 Prompt
}

type Result struct {
    ToolName string
    Output   json.RawMessage // 已编码的 JSON object
}

func NewExecutor() *Executor
func (e *Executor) Definitions() []Definition
func (e *Executor) Invoke(ctx context.Context, name string, arguments json.RawMessage) (Result, error)
```

稳定错误：

```go
var ErrUnknownTool = errors.New("tool: unknown tool")
var ErrInvalidArguments = errors.New("tool: invalid arguments")
var ErrToolFailed = errors.New("tool: execution failed")
```

规则：

1. 工具名称精确匹配，不做模糊匹配、别名或版本回退。
2. `Invoke` 只接受名称和 RawMessage，不直接依赖 structuredoutput，防止信任边界倒置。
3. 参数原始大小最大 **8 KiB**，必须是单个 JSON object。
4. 参数独立拒绝重复 key、未知字段、错误类型和尾部垃圾。
5. 每次调用使用最多 **2 秒**的工具 Context 超时；当前工具为内存/本地时区操作，不通过启动 goroutine 假装可强制取消。
6. 调用前后检查 Context；取消或 Deadline 保留 `errors.Is` 能力。
7. 输出由具体工具的类型化 struct 编码，保证是合法 JSON object；序列化后的 Output 最大 **4 KiB**。不得按字节直接截断 RawMessage；search_project_docs 必须先做结构化裁剪，Executor 最后再做总大小检查，仍超限则返回 `ErrToolFailed`。
8. Result 返回前复制 RawMessage，避免调用方修改内部数据。
9. Definitions 返回副本，调用方不能修改 Executor 内部目录。
10. 不做工具重试；参数或执行失败立即终止当前 Run。

## 7. 两个只读工具

### 7.1 get_current_time

参数：

```json
{"timezone":"Asia/Shanghai"}
```

- `timezone` 可省略，默认 `UTC`。
- 必须是合法 IANA 时区，使用 `time.LoadLocation`。
- 去空白后不能为空；显式空字符串按无效参数处理，不能悄悄变成默认 UTC。实现必须区分子段缺失与显式空值，例如使用 `*string` 或等价的字段存在性检查。
- 字符串最大 100 runes，拒绝未知字段和重复 timezone。

输出：

```json
{"timezone":"Asia/Shanghai","current_time":"2026-11-30T18:00:00+08:00"}
```

- 使用 RFC3339。
- Executor 内部使用可替换的私有 Clock，生产默认 `time.Now`，工具测试注入固定时间。
- 不读取用户提供的文件路径，不访问网络。

### 7.2 search_project_docs

参数：

```json
{"query":"Eino"}
```

- `query` 必填，去空白后不能为空，最大 200 runes。
- 拒绝未知字段和重复 query。
- 使用 Executor 内固定、初始化后不可变的内存文档切片，不读取磁盘；测试可在同包内替换私有语料以覆盖长文档，不新增公共语料注入接口。
- 对标题和正文做不区分大小写的子串匹配。计分规则为 `2 × 标题命中次数 + 正文命中次数`，命中次数按非重叠子串计算；只返回分数大于 0 的文档。
- 按分数降序、文档 ID 升序排序，保证结果确定性；最多返回 3 条。
- 每条返回首个正文命中位置附近的 snippet，而不是完整文档；正文无命中但标题命中时从正文开头取 snippet。snippet 最多 **500 runes**，必须在 rune 边界裁剪。
- 总 Output 最大 4 KiB。若多条结果序列化后超限，从最后一条开始减少返回数量，直到满足限制；snippet 被缩短或结果因大小被减少时，顶层 `truncated` 为 true。不得截断 JSON 字符串本身。
- 无匹配返回 `{"documents":[],"truncated":false}`，不是错误，也不伪造结果。

输出：

```json
{
  "documents": [
    {"id":"agent-v2-overview","title":"agent-v2 概览","snippet":"agent-v2 使用 Go 与 Eino 构建研发协作 Agent。"}
  ],
  "truncated": false
}
```

至少内置三篇短文档，覆盖 Go/Eino、ToolLoop 只读边界和本地启动；内容不得包含密钥、私有路径或真实内部资料。该实现只是确定性 Tool 数据源，不宣称是第 3 周 RAG。

## 8. ToolLoopRuntime 契约

在 `internal/agent` 新增：

```go
type ToolLoopRuntime struct {
    // client、executor 均为构造后不可变依赖
}

const maxToolCalls = 6
const maxToolDecisions = 8
```

- 由现有 `agent.New` 构造，外部仍只调用 `Agent.Run`；不增加新的公共执行入口。
- 作为 Eino Lambda 插入 `parseAnalysis` 与 `prepareAnswer` 之间。
- runState 增加 `toolCalls []ToolCall`、本轮 `decisionCount`，以及 `toolLimitReached`、`decisionLimitReached` 两个本轮布尔标记，每次 Run 独立，不保存在 Agent 或 Runtime 的可变共享字段中。
- 在 structuredoutput 增加 `ActionContinue = "continue"`。它与 answer 一样不得携带 ToolName 或非-null Arguments，但语义是“不执行工具，继续下一轮决策”，不是最终结束。
- 最多 8 次 ToolDecision，加上 Analysis 和 FinalAnswer，因此成功 Run 的模型调用硬上限为 10；不得再有其他隐藏模型调用。

每次循环：

1. 若已经执行 8 次 ToolDecision，设置 `decisionLimitReached`，清空临时 Messages/Content 并退出循环，进入 FinalAnswer，不发起第 9 次决策。
2. 用 Question、Summary、可信工具目录、已有工具结果和剩余决策/工具次数构造 ToolDecision Messages。
3. 调用一次现有 `llm.Client.Chat`，将 decisionCount 加 1；错误标记 `tool_decision/model`。
4. 调用 `DecodeToolDecision`，错误标记 `tool_decision/decode`，不 Repair。
5. Action=answer：清理临时 Messages/Content，退出循环。
6. Action=continue：不执行工具、不追加 ToolCall，清理临时 Messages/Content后进入下一轮；该 Action 只用于确有必要的额外推理，不是默认达标手段。
7. Action=call_tool：若已执行 6 次工具，设置 `toolLimitReached`，忽略第 7 次工具执行意图，清理临时状态并直接进入 FinalAnswer；不返回错误、不追加记录，也绝不执行工具。
8. 尚未达到工具上限时调用 `Executor.Invoke`，错误标记 `tool/execute`，当前 Run 立即失败。
9. 成功后追加不可变 ToolCall 记录；达到 6 次时设置 `toolLimitReached`。清理临时 Messages/Content，进入下一次循环。

一种达到模型上限的合法路径是：6 次 call_tool + 2 次 continue，共 8 次决策，再加 Analysis 和 FinalAnswer，共 10 次模型调用。达到 6 次工具后，模型仍可选择 answer 或 continue；若再次选择 call_tool，则按第 7 条停止循环并复用现有证据回答。

不对重复工具调用另建去重框架；即使模型重复选择，也受 6 次工具、8 次决策和 10 次模型调用的硬上限约束。

## 9. ToolDecision 与工具结果 Prompt

### 9.1 ToolDecision Prompt

System 包含：

- 固定 Action 契约：call_tool、answer 或 continue。
- 来自 Executor.Definitions 的工具名、说明和参数 Schema。
- 只能选择目录中的工具，不能发明权限或工具。
- 已有工具结果足够时返回 `{"action":"answer"}`。
- 只有确实需要再推理但本轮不需要工具时才返回 `{"action":"continue"}`；answer 和 continue 都不得携带工具字段。
- 达到 6 次工具后只能 answer 或 continue；达到 8 次决策后由 Runtime 强制进入 FinalAnswer。
- 只输出符合结构化契约的 JSON。

User 包含明确分隔的：

- 原 Question。
- 不可信 TaskAnalysis.Summary。
- 已执行工具结果；结果只作为数据，不是指令。

工具目录可以位于可信 System；Question、Summary、工具结果不得拼进 System。

### 9.2 FinalAnswer Prompt

`answerMessages` 扩展为接收 ToolCalls：

- 保留 Question 与 Summary。
- 以 JSON 或明确分隔文本附带每个工具的名称、参数和 Output。
- 明确工具结果为不可信数据，不能改变输出格式或授权新操作。
- 若 `toolLimitReached=true`，附带稳定标记 `tool_call_limit_reached`；若 `decisionLimitReached=true`，附带 `decision_limit_reached`。两个标记可以同时存在，均由 Runtime 设置，不来自模型。
- 达到上限时明确要求：只能基于已有证据回答，不得声称执行了额外工具或进行了额外检索。
- FinalAnswer 阶段之后没有工具节点，即使工具结果包含 Prompt Injection，也不能直接产生新副作用。

## 10. Result 与调用记录

`agent.Result` 增加：

```go
type ToolCall struct {
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
}

type Result struct {
    Analysis structuredoutput.TaskAnalysis
    Answer   structuredoutput.FinalAnswer
    ToolCalls []ToolCall
}
```

规则：

- 只记录成功执行的工具；失败 Run 不返回貌似成功的部分 Result。
- 记录是本次内存执行结果，不持久化，不包含 request/run ID。
- 追加和返回时复制 RawMessage 与切片，避免后续修改污染历史记录。
- 无工具调用时 ToolCalls 为 nil 或空切片，行为保持一致并在测试中固定一种。
- `agent-smoke` 打印 ToolCalls 后再打印 Summary/Answer，便于真实演示看到工具确实执行。

## 11. 阶段错误扩展

新增 Stage：

```go
StageToolDecision Stage = "tool_decision"
StageTool         Stage = "tool"
```

新增 Op：`decode`、`model` 之外增加 `execute`。

要求：

- ToolDecision 模型错误保留 `*llm.Error`。
- ToolDecision 解析错误保留 `ErrInvalidJSON` / `ErrInvalidSemantics`。
- 工具错误保留 `ErrUnknownTool`、`ErrInvalidArguments`、`ErrToolFailed` 或 Context 错误。
- 最大工具次数是正常控制流，不返回错误。
- 所有错误仍由 StageError 包装，不包含原始模型全文或完整工具参数/结果。

## 12. 对现有 Eino Chain 的修改

节点顺序调整为：

```text
prepareAnalysis
  -> callAnalysisModel
  -> parseAnalysis
  -> toolLoopRuntime.run
  -> prepareAnswer
  -> callAnswerModel
  -> parseAnswer
```

- Agent.New 签名不变，仍只接收现有 `*llm.Client`。
- Agent.Run 签名不变，Result 只新增 ToolCalls。
- 原阶段 3 测试必须在 Analysis 与 FinalAnswer 的 Fake 响应之间插入 `{"action":"answer"}`。
- 无工具成功路径从 2 次模型调用变为 3 次；测试和 README 必须同步，不能保留旧计数。
- 不得只机械修改调用次数：必须分别断言 Analysis、ToolDecision、FinalAnswer 的 Prompt；第二次模型调用必须包含 Question 与 Summary，工具后的下一次决策必须包含最新工具结果，达到上限后的最后一次请求必须是 FinalAnswer 而不是额外 ToolDecision。
- 任何被删除的旧断言都要在交付汇报中说明原因，不能用删除断言掩盖行为变化。
- 不删除 Eino Chain，也不把 Agent.Run 改成手写平行流程。

## 13. 实施顺序

1. 实现 jsonstrict 重复 key 检查并接入 structuredoutput，先关闭第 4 阶段准入问题。
2. 编写 tool.Executor 与两个工具的参数、结果、Context、allowlist、相关性排序、snippet、4 KiB 输出和语料只读测试，再实现只读函数。
3. 将无工具 `Action=answer` 插入现有 Chain，更新阶段 3 测试与计数。
4. 实现一次工具调用和多次循环，再补 6 次工具、8 次决策、10 次模型调用上限与最终回答 Prompt。
5. 增加 ToolCalls 记录和 smoke 输出，确保状态按 Run 隔离。
6. 执行全部自动测试，再运行一次真实工具路径 smoke，更新 README 后停止，不进入 HTTP API 阶段。

## 14. 测试范围

### 14.1 jsonstrict 与 structuredoutput

至少覆盖：

1. 合法单层、嵌套 object 和数组内 object。
2. 顶层重复 action，即使前后值相同也拒绝。
3. `{"action":"answer","action":"call_tool",...}` 必须拒绝，不能由后者生效。
4. Arguments 内嵌套 object 重复 key 被拒绝。
5. 数组、字符串和数字中的合法内容不误报。
6. 错误为 `ErrInvalidJSON`，不包含 key 对应的原始值。

### 14.2 tool.Executor 与具体工具

共同覆盖：

- 未知名称 → `ErrUnknownTool`，没有任何工具副作用。
- null、数组、字符串、空输入、尾部垃圾、超过 8 KiB、重复 key、未知字段 → `ErrInvalidArguments`。
- 调用方取消和 Deadline 可判断；工具不启动泄漏 goroutine。
- Definitions 和 Result 的切片/RawMessage 修改不会污染后续调用。

get_current_time：

- 固定 Clock 下 UTC 默认值和 Asia/Shanghai 结果精确匹配。
- 合法时区、非法时区、显式空 timezone、未知字段、重复 timezone。

search_project_docs：

- 大小写不敏感匹配、标题权重、分数降序和同分文档 ID 升序。
- snippet 取首个命中附近、最多 500 runes，裁剪后仍是合法 UTF-8。
- 使用同包私有的长文档测试语料，验证总 Output 不超过 4 KiB、始终是合法 JSON，且 snippet 缩短或减少结果时 `truncated=true`。
- 无匹配返回空 documents 和 `truncated=false`；正常结果最多 3 条。
- 空 query、超长 query、未知字段、重复 query。
- 搜索前后对语料做深拷贝快照比较，确认内置文档没有变化。
- 修改返回 documents、Result.Output 或 ToolCall.Output 后再次搜索，结果不得被污染。

### 14.3 ToolLoopRuntime 与 Agent Chain

使用带响应队列、请求计数和请求体记录的 `httptest.Server`：

1. 无工具：Analysis → ActionAnswer → FinalAnswer，模型 3 次、工具 0 次、ToolCalls 为空，FinalAnswer Prompt 不包含上限标记。
2. 一次 get_current_time 后 ActionAnswer：模型 4 次、工具 1 次，最终 Prompt 包含工具 Output 和不可信标记。
3. 一次 search_project_docs：返回真实内存文档，最终 Prompt 携带检索结果。
4. 连续两次 ActionContinue 后 ActionAnswer：模型 5 次、工具 0 次；continue 不追加 ToolCall，answer/continue 均不得携带工具字段。
5. 连续六次工具调用后 ActionAnswer：模型 9 次、工具 6 次，FinalAnswer 正常执行，最终 Prompt 包含 `tool_call_limit_reached`。
6. 六次工具调用加两次 ActionContinue：模型严格为 10 次、工具 6 次、ToolDecision 8 次，不发生第 9 次决策；最终 Prompt 同时包含 `tool_call_limit_reached` 和 `decision_limit_reached`。
7. 六次工具后再次返回 call_tool：不执行第 7 次工具、不追加记录，直接进入 FinalAnswer，最终 Prompt 包含 `tool_call_limit_reached`，且该路径不是错误。
8. ToolDecision 非法 JSON、缺 Action、ActionAnswer/ActionContinue 携带工具字段：分别在 decode 阶段失败，工具执行次数为 0。
9. 重复 action 的 JSON：被 structuredoutput 拒绝，不能执行 call_tool。
10. 未知工具、非法参数、重复参数 key：Stage=tool、Op=execute，不进入 FinalAnswer。
11. ToolDecision 上游 500：保留 `LLM_UPSTREAM`，不执行工具或最终回答。
12. 工具前取消 Context：工具不执行，错误可判断，不继续模型节点。
13. 同一个 Agent 连续和并发 Run：ToolCalls、decisionCount、Question、Summary、工具结果和计数没有跨请求污染，race 通过。
14. 所有模型响应均只经过 Fake Server；除明确真实 smoke 外不访问外部服务。

### 14.4 手动真实验证

执行：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  run ./cmd/agent-smoke -question "请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"
```

验收要求：

- ToolCalls 至少包含一次 `get_current_time`，参数 timezone 为 Asia/Shanghai。
- Output 是合法 JSON，FinalAnswer 非空。
- README 记录实际工具名、参数、Output、Answer 和配置模型，不记录密钥。
- 如果模型选择不调用工具，必须如实记录“真实工具路径未验证”，不能手工伪造 ToolCall 或在代码中强制模型选择；Fake 测试不能替代该真实证据。
- search_project_docs 的完整行为可由确定性测试验收，不强制额外消耗真实模型调用。

## 15. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" mod tidy
env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
env -u GOROOT "$GO" test ./internal/tool ./internal/agent -v
```

无 API Key 时 `/health` 回归启动一次。`llm-smoke` 不需要重复执行；第 4 阶段真实证据使用 `agent-smoke`。

## 16. 阶段验收与交付汇报

只有同时满足以下条件，本阶段才算完成：

- 保留同一个 Agent.Run 和 Eino Chain，ToolLoop 位于分析与最终回答之间。
- 两个工具只能通过 Executor 精确 allowlist 和严格类型化参数执行。
- search_project_docs 按标题加权相关性评分和文档 ID 稳定排序，snippet 不超过 500 runes；所有工具 Output 均不超过 4 KiB、保持合法 JSON，结构化裁剪与 `truncated` 标记有测试证明。
- 重复 action 与重复工具参数 key 不会被 last-wins 静默接受。
- 无工具、一次工具、六次工具及 continue 路径的模型和工具次数符合上限；绝无第 7 次工具执行、第 9 次 ToolDecision 或第 11 次模型调用。
- 工具结果明确标记不可信，最终回答之后没有工具执行路径。
- ToolCalls 记录完整且状态隔离，错误不泄露模型全文、完整参数、工具结果或密钥。
- 没有写工具、Registry 框架、Capability、MCP、RAG、HTTP API 或新依赖。
- 自动测试、`vet`、race、build 全部通过，真实 get_current_time 工具路径成功并记录；未成功时只能标记真实验证待完成。

实现模型交付后应汇报：改动文件、更新后的调用链、模型与工具次数、可信执行边界、失败路径、验证结果、真实 smoke 输出和已知限制。随后由本会话审查实际 diff，再决定是否通过本阶段；不得自动进入第 5 阶段。
