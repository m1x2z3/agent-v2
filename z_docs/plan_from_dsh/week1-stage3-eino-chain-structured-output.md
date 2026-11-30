# 第 1 周第 3 阶段：Eino 最小调用链与结构化输出

- 阶段日期：2026-12-01～2026-12-07 内的一个子阶段，排在阶段 2 之后。
- 状态：方案已拟定，待项目Owner确认后实施。
- 上游依据：主计划第 1 周交付物第 3 条「使用一个最小 Eino 调用链，定义 TaskAnalysis、ToolDecision、FinalAnswer 的结构化输出」。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。实施依据以本文件为准，与 `z_docs/plan/` 下其他方案并列，不互相覆盖。

## 1. 阶段目标

在阶段 2 的模型客户端之上，交付一条**真正跑在 Eino 上的最小调用链**，把模型输出变成可被程序使用的结构化数据：

```text
Agent.Run(ctx, question)
  -> 步骤 1：提示词（TaskAnalysis 契约）+ ChatModel  -> 解析为 TaskAnalysis
  -> 步骤 2：提示词（携带 TaskAnalysis）+ ChatModel  -> 解析为 FinalAnswer
  -> 返回 {Analysis, Answer}；任何一环失败都返回带稳定错误码的错误
```

完成标准：

1. 调用链由 Eino（`github.com/cloudwego/eino`）组装，不是手写的 if/else 流程。
2. 模型调用仍然只经过阶段 2 的 `internal/llm.Client`，没有第二条 HTTP 路径。
3. `TaskAnalysis`、`ToolDecision`、`FinalAnswer` 三种结构类型和解析规则明确，解析失败有稳定错误码。
4. 链路的自动化测试全部使用假 `model.BaseChatModel` 与 `httptest`，不访问真实模型。
5. 可以通过一个手动入口对真实模型跑一次，验证结构化输出在真实上游上成立。

## 2. 非目标

本阶段不得实现或预留：

- HTTP 请求入口、`/agent` 路由、request ID、run ID（阶段 5）。
- 工具实现、`ToolLoopRuntime`、工具执行、原生 function calling（阶段 4）。
- ToolDecision 在链路中实际生效；本阶段只定义类型与解析，不执行、不分支（见 §5.4 的取舍）。
- 流式输出 / SSE、多供应商路由、模型降级、重试、修复重试、熔断、缓存。
- 对话历史、会话存储、PostgreSQL、RAG、Embedding、MCP、审批、租户。
- Prompt 模板引擎（gonja 等）、提示词版本管理、配置注册中心。
- 把 `/health` 或 `cmd/server` 接入模型。
- 引入 `eino-ext` 下的任何模型组件（openai 等），见 §4。

## 3. 文件范围

实现只能新增或修改下列文件；如需增加文件，先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `go.mod` / `go.sum` | 增加 Eino 依赖，不引入其它新模块。 |
| `internal/agent/types.go` | 三种结构化类型、解析（含代码块剥离）与字段校验。 |
| `internal/agent/prompts.go` | 提示词常量，与结构化契约一一对应。 |
| `internal/agent/chain.go` | 用 Eino `compose.Graph` 组装链路，暴露 `Agent.Run`。 |
| `internal/agent/eino_model.go` | 把 `llm.Client` 适配成 Eino 的 `model.BaseChatModel`。 |
| `internal/agent/types_test.go` | 解析与校验用例。 |
| `internal/agent/chain_test.go` | 用假 ChatModel 覆盖链路成功与失败。 |
| `internal/agent/eino_model_test.go` | 用 `httptest` 验证适配器的消息转换与错误透传。 |
| `cmd/agent-smoke/main.go` | 手动入口：真实模型跑一次链路并打印结构化结果。 |
| `README.md` | 增加调用链说明与手动验证命令。 |

明确不创建：`internal/agent/runtime`（阶段 4）、`internal/agent/tools`、`internal/prompt`、`internal/httpapi` 的任何改动。

## 4. 依赖（需要项目Owner确认）

唯一新增依赖：`github.com/cloudwego/eino v0.9.23`（本机模块缓存已存在；Go 指令为 1.18，与当前 1.25.1 兼容）。

**代价必须提前说清**：这个模块会带入约 10 个直接依赖和 30 个间接模块，包括 `bytedance/sonic`、`nikolalohinski/gonja`、`eino-contrib/jsonschema`、`ordered-map`、`testify`、`go.uber.org/mock` 等。它们都进入 `go.sum`，会明显增加构建产物体积与审计面。项目主线本来就规划为「Go + Eino」，这是既定成本；但如果你希望只保留最小面，可以选择只引入 `compose` 与 `schema` 子包（仍是同一个模块，依赖树不变）。

不引入 `eino-ext`（模型组件、工具组件等），原因见 §6。

## 5. 结构化输出契约

### 5.1 类型

```go
package agent

// TaskAnalysis 是模型对用户问题的一次结构化分析。
type TaskAnalysis struct {
	Goal  string   `json:"goal"`  // 一句话说明用户真正要解决的问题
	Steps []string `json:"steps"` // 分析步骤，不含工具调用
}

// ToolDecision 是模型对「是否需要工具」的结构化判断。阶段 3 只解析、不执行。
type ToolDecision struct {
	Action    string          `json:"action"`     // "call_tool" | "answer"
	ToolName  string          `json:"tool_name"`  // Action=call_tool 时必填
	Arguments json.RawMessage `json:"arguments"`  // Action=call_tool 时为 JSON 对象
	Reason    string          `json:"reason"`
}

// FinalAnswer 是给用户的最终答案。
type FinalAnswer struct {
	Answer string `json:"answer"`
}

// Result 是一次 Agent.Run 的结果。
type Result struct {
	Analysis TaskAnalysis
	Answer   FinalAnswer
}
```

### 5.2 解析规则

三种类型共用一套解析入口：

```go
func parseJSON[T any](raw string) (T, error)
```

1. 去掉首尾空白；若整体被 ```` ```json ... ``` ```` 或 ```` ``` ... ``` ```` 包裹，先剥离代码块。
2. 整段文本必须**恰好**包含一个 JSON 值；解出第二个值或尾部有非空白字符时返回 `AGENT_INVALID_OUTPUT`。
3. 解码时允许未知字段（上游/提示词演进），但已定义字段类型必须匹配。
4. 解码后按 §5.3 校验，不通过返回 `AGENT_INVALID_OUTPUT`。

### 5.3 校验规则

| 类型 | 规则 |
| --- | --- |
| `TaskAnalysis` | `goal` 去空白后非空；`steps` 允许为空，但每个元素去空白后必须非空 |
| `ToolDecision` | `action` 只能是 `call_tool` 或 `answer`；`call_tool` 时 `tool_name` 非空且 `arguments` 是合法 JSON 对象；`answer` 时忽略 `tool_name` |
| `FinalAnswer` | `answer` 去空白后非空 |

### 5.4 本阶段不接入 ToolDecision 的理由

方案字面要求「定义三种结构化输出」。本阶段**定义类型、实现解析、写测试**，但不把 `ToolDecision` 放进链路，因为阶段 3 还没有任何工具：

- 让模型在「工具目录为空」的前提下做一次决策，会多花一次模型调用，且结果必然恒为 `answer`，无法验证决策本身。
- 阶段 4 的 `ToolLoopRuntime` 才是决策生效的地方，届时接入只需在 `chain.go` 增加一个节点。

如果项目Owner要求本阶段就跑三段式（analysis → decision → answer），代价是每次请求多一次模型调用，实现改动约 20 行，可以按需切换。

### 5.5 错误契约

```go
type Code string

const (
	CodeInvalidOutput Code = "AGENT_INVALID_OUTPUT" // 模型输出不是约定的 JSON 结构
	CodeEmptyQuestion Code = "AGENT_EMPTY_QUESTION" // 输入问题为空（本地校验，不调用模型）
)
```

- `*agent.Error{Code, Stage, Message, cause}`：`Stage` 标明是 `analysis` 还是 `answer`；`Error()` 输出形如
  `agent: AGENT_INVALID_OUTPUT (stage=analysis): response is not valid JSON`。
- 模型层错误（`*llm.Error`）**原样透传**，不重新包装：调用方仍可用 `errors.As` 取到 `llm.Code`。
- 错误文本可包含**截断到 100 字符**的模型输出片段，便于定位；不包含 API Key、提示词全文或请求头。

## 6. 模型接入：适配自有客户端（关键取舍）

用 `internal/agent/eino_model.go` 实现 Eino 接口：

```go
// chatModel 适配 llm.Client 到 Eino 的 model.BaseChatModel。
type chatModel struct{ client *llm.Client }

func (m *chatModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error)
func (m *chatModel) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error)
```

- `Generate`：把 `[]*schema.Message` 转成 `[]llm.Message`（只支持 `system`/`user`/`assistant` 三种 role，其它 role 返回明确错误），调用 `llm.Client.Chat`，把 `Reply.Content` 包成 `schema.AssistantMessage`。
- `Stream`：本阶段直接返回「不支持流式」的错误，不伪造流。
- 不引入 `eino-ext/components/model/openai`，理由：阶段 2 已经交付经过三轮审查的客户端（超时、错误分类、密钥不出日志、回环 HTTPS 约束、重定向禁止），再引一条绕过它的 HTTP 路径会让安全边界分叉。

## 7. 调用链契约

```go
// Agent 是一条最小结构化调用链。
type Agent struct{ ... }

func New(cfg Config) (*Agent, error)
func (a *Agent) Run(ctx context.Context, question string) (Result, error)
```

- `Config` 只包含已经存在的东西：`LLM llm.Config`、`Model model.BaseChatModel`（测试注入用）。不新增环境变量。
- 组装方式：`compose.NewGraph[string, Result]`，节点顺序：

```text
START
 -> prepare_analysis (Lambda: question -> []*schema.Message)
 -> analysis_model   (AddChatModelNode: chatModel)
 -> parse_analysis   (Lambda: *schema.Message -> TaskAnalysis，写入 state)
 -> prepare_answer   (Lambda: TaskAnalysis -> []*schema.Message)
 -> answer_model     (AddChatModelNode: chatModel)
 -> parse_answer     (Lambda: *schema.Message -> FinalAnswer)
 -> END
```

- 中间结果用 `compose.WithGenLocalState` 挂在图级 state 上，不靠全局变量。
- `Run` 负责：问题去空白校验、`graph.Compile` 结果的复用（编译一次，多次 Invoke）、错误转换为 `*agent.Error` 或透传 `*llm.Error`。
- 提示词：`prompts.go` 中的常量，system 消息给出严格的 JSON 契约与「只输出 JSON」要求；user 消息拼接问题文本。不在提示词里塞入与阶段无关的工具描述。

## 8. 失败路径

| 场景 | 期望行为 |
| --- | --- |
| 问题为空或全空白 | `AGENT_EMPTY_QUESTION`，不调用模型 |
| 模型返回非 JSON | `AGENT_INVALID_OUTPUT`（stage=analysis/answer） |
| 模型返回两个 JSON 值 | `AGENT_INVALID_OUTPUT` |
| 模型把 JSON 包在 ```` ```json ```` 代码块里 | 正常解析（约定允许） |
| `goal`/`answer` 为空 | `AGENT_INVALID_OUTPUT` |
| `steps` 含空字符串 | `AGENT_INVALID_OUTPUT` |
| 上游 401/429/5xx/超时/网络失败 | 透传 `*llm.Error`，`errors.As` 可判别 |
| `ctx` 取消 | 透传 `*llm.Error{Code: LLM_CANCELED}` |
| 传入未知 role 的 `schema.Message` | 适配器返回明确错误，不发请求 |

## 9. 测试范围

### 9.1 `types_test.go`

1. 三种类型各自的合法输入（含未知扩展字段、含代码块包裹）。
2. 非法输入表驱动：非 JSON、两个 JSON 值、尾部垃圾、空对象、字段类型错误、必填为空、`steps` 含空串、`action` 非法枚举、`call_tool` 缺 `tool_name`、`arguments` 不是对象。
3. 错误码与 `Stage` 字段正确；截断片段长度不超过 100 字符且是合法 UTF-8。

### 9.2 `chain_test.go`

用假 `model.BaseChatModel`（返回预置文本）覆盖：

1. 正常两段链路：断言 `Result.Analysis` / `Result.Answer`，并断言**第二次调用的提示词里包含第一次的 TaskAnalysis**。
2. 第一次模型返回非法 JSON → `AGENT_INVALID_OUTPUT`，且第二次模型未被调用（计数器断言）。
3. 第二次模型返回空 `answer` → `AGENT_INVALID_OUTPUT`。
4. 模型返回 `llm.Error` → 原样透传，`errors.As` 命中 `*llm.Error`。
5. 空问题 → `AGENT_EMPTY_QUESTION`，模型调用次数为 0。

### 9.3 `eino_model_test.go`

1. `[]*schema.Message` → 请求体的 role/content 映射正确（`httptest` 假上游断言）。
2. 上游 401 时返回 `*llm.Error`，`errors.As` 命中。
3. `Stream` 返回不支持错误，不发起请求。

### 9.4 手动验证

1. `cmd/agent-smoke` 无 Key 时在网络前失败，退出码 1。
2. 配置真实 Key 后跑一次：打印 `goal`、`steps` 数量、`answer` 前 80 字符与耗时。
3. 记录真实结果到 README（与阶段 2 相同格式），不记录 Key。

## 10. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" mod tidy
env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
env -u GOROOT "$GO" test -cover ./internal/...
```

手动：

```bash
env -u GOROOT "$GO" run ./cmd/agent-smoke -question "用一句话说明这个项目在做什么"
```

## 11. 实施顺序

1. 加依赖并跑 `mod tidy`，确认只新增 `cloudwego/eino` 一条直接依赖。
2. 先写 `types_test.go` 与 `types.go`：解析与校验跑通。
3. 写 `eino_model.go` 与 `eino_model_test.go`，用 `httptest` 验证适配器。
4. 写 `prompts.go`、`chain.go`，用假 ChatModel 跑通两段链路。
5. 写 `cmd/agent-smoke`，先验证无 Key 失败，再由项目Owner跑一次真实调用。
6. 更新 README，执行第 10 节全部命令，记录真实结果与限制后停止，不进入阶段 4。

## 12. 阶段验收与交付汇报

只有同时满足以下条件才算完成：

- 依赖只新增 `cloudwego/eino`，`go.sum` 变化经确认。
- 链路真实跑在 Eino 图/链上，模型调用只经过 `internal/llm`，没有第二条 HTTP 路径。
- 三种类型、解析规则、校验规则与错误码全部有测试，且错误码路径逐个命中。
- 适配器的消息映射与错误透传有 `httptest` 测试；`Stream` 明确不支持。
- `cmd/server` 与 `/health` 行为零回归；没有提前实现工具、HTTP 入口、request ID 或 RAG。
- README 与真实行为一致，手动验证结果如实记录。

交付时汇报：改动文件、调用链、类型与错误码、执行命令及结果、真实调用结果、已知限制。随后由审查方核对实际 diff，再决定是否进入阶段 4。

## 13. 需要项目Owner先确认的四件事

1. **是否引入 Eino 及其 30 个间接模块**（§4）。这是本阶段唯一的重大成本。
2. **模型接入走自有客户端适配**，而不是 `eino-ext` 官方组件（§6）。
3. **ToolDecision 本阶段只定义不接入**（§5.4）；如果要三段式链路，请明确。
4. **新增 `cmd/agent-smoke`** 作为手动入口（与 `cmd/llm-smoke` 同构，不扩展到通用 CLI）。
