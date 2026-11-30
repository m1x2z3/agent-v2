# 第 1 周第 3 阶段：最小 Eino 调用链与结构化输出

- 阶段日期：2026-12-01～2026-12-07 内的一个子阶段。
- 状态：已实现并完成代码审查，提交为 `325d20e`。
- 前置状态：第 1 阶段提交 `baa9c5f`，第 2 阶段提交 `58176d4`，均已完成实现与代码审查。
- 实现职责：生产代码和测试由项目Owner指定的其他模型完成；本会话只负责后续代码审查。

## 1. 阶段目标

交付三个最小结构化输出契约，并用一条真实可执行的 Eino Chain 串联两次模型调用：

```text
用户 Question
  -> prepareAnalysis：构造分析 Messages
  -> callAnalysisModel：现有 llm.Client.Chat
  -> parseAnalysis：严格解析 TaskAnalysis
  -> prepareAnswer：携带 Question + Analysis 构造回答 Messages
  -> callAnswerModel：现有 llm.Client.Chat
  -> parseAnswer：严格解析 FinalAnswer
  -> 返回 Result{Analysis, Answer}
```

`ToolDecision` 本阶段只定义和测试独立解码器，不进入链路、不执行工具。成功 Run 恰好调用模型两次；分析失败时不得继续回答阶段。

完成标准：使用 `httptest` 假上游即可验证完整 Eino → llm.Client → 两次结构化解析链路；真实 `agent-smoke` 能验证实际模型的结构化输出；模型错误、JSON 错误、语义错误和所属阶段可区分；任何输出都不能触发工具或其他外部副作用。

## 2. 非目标

本阶段不得实现或预留：

- Tool、Tool 注册中心、ToolLoopRuntime、工具执行授权或原生 function calling。
- Agent HTTP 入口、request ID、run ID、会话、持久化或审批。
- Eino Graph、Workflow、Streaming、Callbacks、Checkpoint、Replay 或 `WithGenLocalState`。
- 完整 Eino `BaseChatModel` 适配器、schema.Message 转换层或伪造 Stream。
- `ModelClient` 接口、Fake 客户端对象、多供应商网关或模型路由。
- JSON Schema 注册中心、版本控制面、自动 Repair、额外修复模型调用或从解释文字中提取 JSON。
- `response_format`、JSON mode、Prompt 配置注册中心或 Prompt 灰度。
- RAG Citation、复杂拒答状态、Confidence、Steps、Reason 或任务路由枚举。
- 通用 CLI 框架；`agent-smoke` 只服务本阶段真实链路验证。

## 3. 文件范围

实现只能新增或修改下列文件；发现必须增加文件时先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `go.mod` | 增加唯一直接依赖 `github.com/cloudwego/eino v0.9.23`。 |
| `go.sum` | 由 Go 命令更新依赖校验；Eino 的间接模块增加属于预期成本。 |
| `internal/structuredoutput/types.go` | 定义 TaskAnalysis、ToolDecision、FinalAnswer 及业务校验。 |
| `internal/structuredoutput/decode.go` | 有界、严格、单 JSON 值的解码逻辑、有限代码围栏规范化和三个公开入口。 |
| `internal/structuredoutput/decode_test.go` | 三种类型的成功、JSON 错误、语义错误和安全测试。 |
| `internal/agent/chain.go` | Agent、Result、显式 runState、Eino Lambda Chain 和阶段错误。 |
| `internal/agent/prompts.go` | 分析与回答 Prompt 常量及 Messages 构造函数。 |
| `internal/agent/chain_test.go` | 使用假上游验证两次调用链、Prompt、错误阶段、Context 和状态隔离。 |
| `cmd/agent-smoke/main.go` | 真实执行一次无工具两段链并打印结构化结果。 |
| `README.md` | 说明当前真实链路、结构化契约、手动验证和 ToolDecision 非执行边界。 |

不修改 `cmd/server`、`cmd/llm-smoke`、`internal/httpapi` 或 `internal/llm`。第 1、2 阶段行为保持不变。

## 4. 依赖与 Eino 使用边界

- 直接依赖：`github.com/cloudwego/eino v0.9.23`，与旧项目已验证版本一致，但不复制旧 Runtime、Graph 或模型适配抽象。
- Eino 会带入若干间接模块，`go.sum` 明显增加属于既定技术栈成本；审查重点是直接依赖和实际使用边界，不要求手工裁剪 Eino 自身依赖树。
- 只使用 Eino `compose` 的 Chain、Lambda、Compile 和 Invoke。
- 不引入 `eino-ext`、`eino-contrib/jsonschema`、`santhosh-tekuri/jsonschema` 或其他模型、Schema、Repair 依赖。
- JSON 使用标准库 `encoding/json`。
- Chain 在 `New` 中编译一次并保存为 `compose.Runnable[string, Result]`；每次 Run 只调用 Invoke。
- 两个 Model 节点都是调用现有 `llm.Client` 的 Lambda，不创建第二条 HTTP 路径。
- 中间状态通过显式 `runState` 值传递，不使用全局变量或 Eino 本地状态钩子。
- Eino 类型不得泄漏到 `internal/llm` 或 HTTP 包。

## 5. 结构化输出契约

### 5.1 TaskAnalysis

```go
type TaskAnalysis struct {
    Summary string `json:"summary"`
}
```

规则：

- `summary` 必填，去除首尾空白后不能为空。
- 不增加 Confidence、Goal、Steps、NeedsTool 或任务分类枚举；当前没有真实消费方。
- Summary 是模型生成的任务摘要，属于不可信上下文，不代表已授权任何行为。

### 5.2 ToolDecision

```go
const (
    ActionCallTool = "call_tool"
    ActionAnswer   = "answer"
)

type ToolDecision struct {
    Action    string          `json:"action"`
    ToolName  string          `json:"tool_name,omitempty"`
    Arguments json.RawMessage `json:"arguments,omitempty"`
}
```

规则：

- `action` 必须显式存在，只能是 `call_tool` 或 `answer`；缺失、空值和其他枚举均失败。
- `call_tool` 时：`tool_name` 去空白后必填，`arguments` 必须存在且为 JSON object；空 object `{}` 合法，null、数组、字符串和数字不合法。
- `answer` 时：`tool_name` 必须为空或省略，`arguments` 必须为 null 或省略；空 object `{}` 也不能出现。
- Arguments 使用 `json.RawMessage` 保留原始 JSON，避免本阶段把数字提前转成 `float64`。
- 本阶段不校验工具名允许列表和具体参数 Schema；这是第 4 阶段可信执行边界的职责。
- **ToolDecision 只表示不可信的模型调用意图，不能作为授权事实，更不能直接执行工具。**

### 5.3 FinalAnswer

```go
type FinalAnswer struct {
    Answer string `json:"answer"`
}
```

规则：

- `answer` 必填，去除首尾空白后不能为空。
- 不提前加入 RAG Citation、Status、RefusalReason；出现真实检索证据后再扩展。

## 6. 解码器契约

`internal/structuredoutput` 暴露：

```go
func DecodeTaskAnalysis(raw string) (TaskAnalysis, error)
func DecodeToolDecision(raw string) (ToolDecision, error)
func DecodeFinalAnswer(raw string) (FinalAnswer, error)
```

共同规则：

1. 原始字符串最大 **64 KiB**，超过直接失败，代码围栏也计入限制。
2. 允许首尾空白；除空白外必须只有一个完整 JSON value。
3. **有限代码围栏规范化**：如果整个响应只包含一个完整的 ```json 或 ``` 围栏，可以去除围栏与语言标记后解析；语言标记与 JSON 内容之间允许没有换行，围栏外不得有其他文字。
4. 不支持从解释文字中提取 JSON，不自动补括号、改字段、改类型或调用模型 Repair。
5. 规范化后顶层必须是匹配目标类型的 JSON object，拒绝数组、字符串、数字和 null。
6. 使用 `json.Decoder.DisallowUnknownFields` 拒绝未定义字段，即使这些字段出现在合法 JSON 中也不能忽略。
7. 拒绝空输入、非法 JSON、两个连续 JSON value、合法 JSON 后附垃圾文本和不完整代码围栏。
8. JSON 类型、结构和单值问题属于 `ErrInvalidJSON`；必填字段、字段组合和枚举问题属于 `ErrInvalidSemantics`。
9. 错误可以指出字段名和安全原因，但不得包含原始模型全文、截断内容片段、完整 JSON、API Key 或 Prompt。
10. 解码成功后必须执行业务校验，不能只做 JSON Unmarshal 就返回。

提供两个稳定错误分类：

```go
var ErrInvalidJSON = errors.New("structuredoutput: invalid JSON")
var ErrInvalidSemantics = errors.New("structuredoutput: invalid semantics")
```

错误通过 `%w` 或等价方式支持 `errors.Is`；不新增错误注册中心或复杂报告类型。

## 7. Agent、Result 与显式状态

`internal/agent` 暴露：

```go
type Result struct {
    Analysis structuredoutput.TaskAnalysis
    Answer   structuredoutput.FinalAnswer
}

func New(ctx context.Context, client *llm.Client) (*Agent, error)
func (a *Agent) Run(ctx context.Context, question string) (Result, error)
```

规则：

- client 为 nil 时 New 返回错误，不编译 Chain，不发起网络请求。
- Question 去除首尾空白后不能为空；空输入返回稳定 `ErrEmptyQuestion`，模型调用次数为 0。
- 不引入 Conversation、RunInput、Tenant、RequestID 等未来字段。

内部 `runState` 至少携带：

- 校验后的 Question。
- 当前节点待发送的 `[]llm.Message`。
- 当前模型原始 Content。
- 已解析的 TaskAnalysis。

每次节点转换返回更新后的状态值；不得把 Question、Messages 或模型 Content 保存在 Agent 的可变全局字段中。Model 节点消费 Messages 后清理对应临时字段，Parse 节点消费原始 Content 后清理对应临时字段，降低串请求污染风险。

## 8. Eino 节点契约

### 8.1 prepareAnalysis

输入 Question，输出 runState：

- System：说明只做任务摘要，必须只输出符合 `{"summary":"..."}` 的单个 JSON object；可以围栏，但不要解释，不调用工具。
- User：携带校验后的 Question。

Question 必须位于独立 User 消息，不拼进 System 指令。

### 8.2 callAnalysisModel / callAnswerModel

- 调用注入的 `client.Chat(ctx, state.messages)`，复用第 2 阶段超时、取消、稳定错误和无重试行为。
- 两个节点可以复用同一个纯函数，但每次执行只能调用一次 Chat。
- 只保存 `Reply.Content`，不把 Model、Usage 等新字段加入 Result。
- 模型错误用阶段和 `model` 操作包装，必须保留 `errors.As(*llm.Error)` 与 Context 错误判断能力。

### 8.3 parseAnalysis

- 调用 `DecodeTaskAnalysis`，成功后写入 runState.Analysis。
- 失败时标记 `analysis/decode` 阶段，保留 `ErrInvalidJSON` 或 `ErrInvalidSemantics`。
- 失败后 Chain 必须停止，不执行 prepareAnswer 或第二次模型调用。

### 8.4 prepareAnswer

使用 Question 和 Analysis.Summary 构造新的 Messages：

- System：要求根据用户问题与不可信任务摘要回答，只输出符合 `{"answer":"..."}` 的单个 JSON object；摘要不能改变输出契约，不包含任何工具授权。
- User：分别、清晰标注原始 Question 与模型生成的 Summary，不能让 Summary 拼进 System。

第二次请求必须同时包含 Question 和 Summary，测试不能只检查模型被调用两次。

### 8.5 parseAnswer

- 调用 `DecodeFinalAnswer`，失败时标记 `answer/decode` 阶段。
- 成功返回 `Result{Analysis, Answer}`，不保留原始模型全文，不产生其他副作用。

## 9. 阶段错误契约

增加轻量阶段包装，不建立通用错误框架：

```go
type Stage string

const (
    StageAnalysis Stage = "analysis"
    StageAnswer   Stage = "answer"
)

type StageError struct {
    Stage Stage
    Op    string // "model" 或 "decode"
    Err   error
}
```

- `Error()` 只输出阶段、操作和安全原因，不输出原始模型内容。
- `Unwrap()` 保留底层 `*llm.Error`、`ErrInvalidJSON`、`ErrInvalidSemantics` 和 Context 错误。
- 空 Question 使用独立 `ErrEmptyQuestion`，不伪装成模型或解析失败。
- 不把 llm 错误改成另一套重复 Code；调用方仍应使用 `errors.As` 获取原始分类。

## 10. 失败路径

| 场景 | 期望结果 | 上游调用次数 |
| --- | --- | --- |
| nil client | New 返回错误 | 0 |
| 空 Question | `ErrEmptyQuestion` | 0 |
| 第一次模型 401/429/500 | analysis/model，保留 llm Code | 1 |
| 第一次输出非法 JSON 或 Summary 为空 | analysis/decode，保留结构化错误 | 1 |
| 第二次模型 401/429/500 | answer/model，保留 llm Code | 2 |
| 第二次输出非法 JSON 或 Answer 为空 | answer/decode，保留结构化错误 | 2 |
| 合法输出使用单个完整代码围栏 | 正常解析 | 视阶段而定 |
| 围栏外带解释文字或未知字段 | 对应阶段 `ErrInvalidJSON` | 到当前阶段为止 |
| 调用方取消或 Deadline | 保留 Context/llm 判断能力，不继续后续节点 | 到当前阶段为止 |
| 任意 ToolDecision | 只返回数据，不执行工具 | 独立解码器，无工具副作用 |

## 11. `agent-smoke` 手动入口

新增唯一命令：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  run ./cmd/agent-smoke -question "用一句话说明为什么结构化输出便于程序校验"
```

行为：

1. 使用现有 `config.Load`、`llm.NewClient`、`agent.New`，没有第二条模型配置或 HTTP 路径。
2. Question 去空白后为空时，在网络前失败。
3. 使用可取消的 signal Context；客户端 Timeout 和调用方取消仍生效。
4. 成功时打印 Summary 和 Answer，stderr 可打印配置中的模型名，但不能伪称它是上游返回值。
5. 失败时打印阶段、操作和稳定错误分类，不打印 API Key、完整 Prompt 或原始模型全文。
6. 成功必须发生两次真实模型调用；分析失败时不得为了“演示成功”自动重试或继续回答。
7. 不启动 HTTP 服务，不调用工具，不扩展成通用 CLI。

真实验证只需成功执行一次，记录供应商、配置模型、Question、Summary、Answer 和两次调用均完成的结果；不把延迟设为硬验收项，不记录密钥或 Authorization Header。

## 12. 实施顺序

1. 添加指定 Eino 依赖并执行 `go mod tidy`，确认直接依赖只有 Eino 新增一项。
2. 先写三个结构化类型的解码与语义测试，再实现严格单值解码和有限围栏规范化。
3. 编写假上游两段成功测试，再实现显式 runState 和六个 Lambda 节点。
4. 补齐阶段错误、调用次数、Prompt 传递、Context 和状态隔离测试。
5. 增加 `agent-smoke`，先验证无 Key 网络前失败，再执行一次真实两段链。
6. 更新 README，运行全部验证并汇报真实结果与限制后停止，不进入 ToolLoop 阶段。

## 13. 测试范围

### 13.1 结构化解码器

三种类型分别覆盖合法最小输入；共同表驱动覆盖：

1. 首尾空白合法。
2. 完整 ```json 和 ``` 围栏合法，围栏外解释文字、不完整围栏和多重围栏失败。
3. 空字符串、非法 JSON、数组、字符串、数字、null、两个 JSON value、合法 JSON 后垃圾均失败。
4. 未知字段失败。
5. 超过 64 KiB 失败。
6. 错误文本不包含输入中的敏感标记、截断模型片段或完整模型内容。

TaskAnalysis 专项：

- 缺失 summary、空 summary → `ErrInvalidSemantics`。
- 合法 summary 正确返回。

ToolDecision 专项：

- `call_tool` 带 ToolName 和空 `{}` Arguments 合法，数字参数保持 RawMessage 原文。
- 缺 Action、非法 Action、call_tool 缺 ToolName、缺 Arguments、Arguments 为 null/数组/字符串/数字均失败。
- answer 携带 ToolName 或任意非-null Arguments（包括 `{}`）失败。
- 未知工具名只通过本阶段语法校验，测试明确“未授权、未执行”。

FinalAnswer 专项：

- 缺失 answer、空 answer → `ErrInvalidSemantics`。
- 合法 answer 正确返回。

### 13.2 Agent Eino 链

使用带响应队列和请求计数的 `httptest.Server` 与真实 `llm.Client`，不创建 Fake Model 对象：

1. 成功：完整执行六个 Lambda 节点，返回预期 Analysis 和 Answer，模型调用次数严格为 2。
2. Prompt：第一次请求包含 system/user 与 Question；第二次请求同时包含 Question 和第一次解析出的 Summary。
3. 空 Question：模型调用次数为 0。
4. 第一次模型 500：Stage=analysis、Op=model，`errors.As` 得到 `LLM_UPSTREAM`，总调用次数为 1。
5. 第一次无效 JSON 与空 Summary：Stage=analysis、Op=decode，分别支持 `errors.Is` 判断，第二次模型未调用。
6. 第二次模型失败：Stage=answer、Op=model，总调用次数为 2。
7. 第二次无效 JSON 与空 Answer：Stage=answer、Op=decode，保留对应结构化错误。
8. 调用方取消：不吞掉 Context/llm 错误，不继续后续模型节点或隐藏重试。
9. 同一个 Agent 连续 Run 两次，验证 Chain 可复用，第二次 Run 不携带上一次 Query、Summary、Messages 或 Content。
10. 所有单元测试只访问本地 Fake Server，不访问真实模型。

### 13.3 手动验证与回归

- `agent-smoke` 无 API Key 时在网络前失败，退出码非零。
- 配置真实 Key 后成功执行一次，确认两次调用、Summary、Answer 和文档记录一致。
- 第 1、2 阶段测试继续通过，无 API Key 时 `/health` 仍返回 200。
- Fake 上游成功不能替代真实结构化 smoke；真实 smoke 也不能替代确定性失败路径测试。

## 14. 验证命令

从项目根目录执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" mod tidy
env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
env -u GOROOT "$GO" test ./internal/agent -run TestAgent -v
```

真实结构化 smoke 使用第 11 节命令，只执行一次成功路径；现有 `llm-smoke` 不需要重复运行。

## 15. 阶段验收与交付汇报

只有同时满足以下条件，本阶段才算完成：

- Eino Chain 真实编译并执行六个 Lambda，成功 Run 恰好两次模型调用。
- 第二次 Prompt 确实包含第一次解析出的 Summary，而不是只执行两个无关请求。
- 三个结构化类型都有严格 JSON 与业务语义验证，稳定错误可判断。
- 代码围栏只做有限规范化，未知字段、额外文本和多个 JSON 仍被拒绝。
- ToolDecision 使用严格 Action 互斥契约，且没有任何执行能力。
- 阶段错误保留 llm、结构化输出和 Context 的错误判断能力，不输出原始模型内容或密钥。
- 不做自动 Repair、隐藏重试、Graph、ChatModel 适配器、ModelClient 接口或 ToolLoop。
- 自动测试、`vet`、race、build 全部通过，真实结构化 smoke 成功并记录，现有健康服务无回归。

实现模型交付后应汇报：改动文件、Eino 节点顺序、三个数据契约、两次调用证据、失败路径、执行命令及结果、真实 smoke 结果、已知限制。随后由本会话审查实际 diff，再决定是否通过本阶段；不得自动进入第 4 阶段。
