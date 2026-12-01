# 第 1 周第 5 阶段：同步 Agent HTTP 入口与整体验收

- 阶段日期：2026-12-01～2026-12-07 内的最后一个子阶段。
- 状态：已实现、修复首轮审查问题并经复审通过，提交为 `5cf0e8c`。
- 前置状态：第 1～4 阶段已完成、审查并提交；第 4 阶段代码提交为 `b06f668`。
- 实现职责：生产代码和测试由项目Owner指定的其他模型完成；本会话只负责后续代码审查。

## 1. 阶段目标与非目标

### 1.1 目标

把现有 `Agent.Run` 接入同一个 `cmd/server`，提供唯一的同步 Agent 请求入口：

```text
POST /agent
  -> 有界、严格地解析 Question
  -> 生成 request_id
  -> 生成 run_id
  -> context.WithTimeout(r.Context(), AGENT_REQUEST_TIMEOUT)
  -> Agent.Run(ctx, question)
       -> Analysis -> ToolDecision/只读工具 -> FinalAnswer
  -> 返回答案、工具轨迹、request_id、run_id
```

完成标准：

1. 配置模型后，一次 curl 请求可以真实经过模型和 `get_current_time`，返回非空答案与实际工具轨迹。
2. 未配置模型时服务仍能启动，`GET /health` 保持 200，`POST /agent` 返回稳定 503，不在启动阶段崩溃。
3. 每次 Agent 请求都有服务端生成的 request ID；每次真正进入 `Agent.Run` 的执行另有独立 run ID，成功和失败响应均可关联。
4. HTTP 输入有大小、JSON 结构、字段名和 Question 长度限制；HTTP 错误响应稳定且不泄露内部错误、Prompt、工具参数/结果或密钥。
5. `/health`、现有 Agent/Tool/LLM 行为及 `agent-smoke` 均无回归。
6. 每个 Agent 请求受独立整请求超时约束；客户端断开时取消在途工作，不尝试向已断开的连接写响应。
7. 每个 `/agent` 请求只写一条包含 ID、状态、耗时和可用工具次数的安全结束日志，真实响应与日志可以通过同一对 ID 关联。

### 1.2 非目标

本阶段不得实现或预留：

- SSE、流式响应、异步任务、Worker、Webhook 或长轮询。
- 会话、消息、Run 持久化、Run 查询 API、数据库、缓存或消息队列。
- 幂等键、请求去重、重试、分页或批量请求。
- 登录、JWT、租户、Capability、审批、速率限制、并发上限或权限系统。
- 新工具、新模型供应商、原生 function calling、Tool Registry 或第二套 Agent Runtime。
- 通用中间件链、路由器框架、请求级依赖注入容器、OpenAPI 生成器。
- 新 Go 依赖或 Eino Graph/Workflow。
- 客户端自定义 request ID、分布式 Trace、Metrics 或完整审计系统。

## 2. 文件范围

实现只能新增或修改下列文件；发现必须增加文件时先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `internal/httpapi/handler.go` | 根路由、健康检查、统一错误结构；NewHandler 接收 Agent 与 Logger。 |
| `internal/httpapi/agent.go` | `POST /agent`、请求/响应 DTO、严格输入、Context 调用、稳定错误映射和安全日志。 |
| `internal/httpapi/ids.go` | 使用 `crypto/rand` 生成带前缀的 request/run ID。 |
| `internal/httpapi/handler_test.go` | 适配新构造函数，保留健康检查、404、405 回归。 |
| `internal/httpapi/agent_test.go` | HTTP 契约、完整 Agent 假上游链、错误映射、输入边界、日志与并发测试。 |
| `internal/httpapi/ids_test.go` | ID 格式、随机性、前后缀隔离和随机源失败路径。 |
| `internal/config/config.go` | 新增并校验 `AGENT_REQUEST_TIMEOUT`，默认 6m。 |
| `internal/config/config_test.go` | 新环境变量的默认值、覆盖、非法值和现有配置回归。 |
| `cmd/server/main.go` | 根据现有 LLM 配置构造一次 Client/Agent，传入整请求超时并接入 NewHandler；无 Key 时传 nil Agent。 |
| `.env.example` | 增加 `AGENT_REQUEST_TIMEOUT=6m` 注释，并同步模型配置现在也会影响 cmd/server 的说明。 |
| `README.md` | 当前入口、请求/响应、错误码、无 Key 行为、curl 和真实端到端记录。 |

不修改 `internal/agent`、`internal/tool`、`internal/llm`、`internal/structuredoutput`、`internal/jsonstrict`、`cmd/agent-smoke` 或 `cmd/llm-smoke`。`go.mod`、`go.sum` 不应变化。

## 3. 构造与依赖方向

`internal/httpapi` 暴露：

```go
func NewHandler(
    agentRunner *agent.Agent,
    logger *slog.Logger,
    requestTimeout time.Duration,
) (*Handler, error)
```

约束：

- HTTP 层只依赖现有具体 `*agent.Agent`，不直接依赖 OpenAI 供应商 SDK，也不新增 `AgentService`/`Runner` 接口。
- `agentRunner == nil` 明确表示模型未配置，只影响 `POST /agent`，不影响健康检查。
- logger 为 nil 时使用 `slog.Default()`，避免 nil panic；生产由 `cmd/server` 显式传入现有 JSON Logger。
- requestTimeout 必须大于 0，否则 NewHandler 返回错误；不隐藏回退到第二个默认值。
- Agent 在启动时最多构造一次并被并发复用，不得为每个 HTTP 请求重新编译 Eino Chain。
- 单元测试继续使用 `httptest` 假模型上游 + 真实 `llm.Client` + 真实 `agent.Agent`，不为 HTTP 测试新增 Fake Agent 公共抽象。
- 私有 Handler 可以持有仅供同包测试替换的 ID 生成函数，用于确定性测试随机源失败；生产始终使用 `crypto/rand`。

`cmd/server` 启动规则：

1. 仍先执行现有 `config.Load`，配置解析失败保持启动失败。
2. `cfg.LLM.APIKey` 非空时，依次调用现有 `llm.NewClient`、`agent.New`，任一失败则启动失败且不监听端口。
3. API Key 为空时，不调用 `llm.NewClient`，以 nil Agent 启动服务。
4. 保留现有监听、结构化 ErrorLog、SIGINT/SIGTERM 和优雅退出流程。
5. 将 `cfg.AgentRequestTimeout` 传给 NewHandler；Handler 构造失败同样启动失败。

新增唯一配置项：

```text
AGENT_REQUEST_TIMEOUT=6m
```

- 在 Config 中增加 `AgentRequestTimeout time.Duration`，复用现有环境变量优先级和 `durationValue` 正数校验。
- 默认值取 **6m**，不是 5m：现有最坏路径仅模型和工具预算就约为 `10×30s + 6×2s = 5m12s`，6m 给合法最大路径留出少量调度与本地处理余量。
- 该预算是整个 HTTP Agent 请求的硬上限，不是保证每个请求都运行到上限；模型配置不变更，单次 `LLM_TIMEOUT` 仍独立生效。
- `.env.example` 和 README 同步默认值、单位及非法/非正数启动失败行为。

## 4. HTTP 核心契约

### 4.1 请求

唯一新增路由：

```text
POST /agent
Content-Type: application/json
```

请求体：

```json
{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间"}
```

严格规则：

处理顺序固定为：精确路由匹配 → 生成 request ID → 方法检查 → Content-Type → 有界 body 与 JSON/Question 校验 → 检查 Agent 是否配置 → 生成 run ID → 调用 Agent。这样同一个非法请求不会因是否配置模型而得到不同结果。

1. 只接受 POST；`/agent` 的其他方法返回 405 和 `Allow: POST`。
2. `/agent/`、嵌套路径和其他未注册路径仍为 404，不做尾斜杠重定向。
3. 使用 `mime.ParseMediaType` 校验 Content-Type，媒体类型必须为 `application/json`；允许合法的媒体类型参数。
4. 请求体最大 **16 KiB**，使用 `http.MaxBytesReader` 或等价有界读取，超限返回 413。
5. 请求体必须是合法 UTF-8、单个 JSON object；空 body、null、数组、标量、多个 JSON value、尾部垃圾均返回 400。
6. 复用现有 `jsonstrict.Check` 与 `CheckExactFields`：只允许精确的 `question` 字段，拒绝重复 key、未知字段和 `Question` 等大小写变体。
7. `question` 必须是 string，去除首尾空白后非空，最多 **4000 runes**。body 与 question 两个限制必须同时满足。
8. 不自动修复 JSON，不把整个请求体拼进 Prompt；只把校验、去空白后的 Question 传给现有 `Agent.Run`。
9. 任何输入校验失败都不得调用模型或工具，也不生成 run ID。

### 4.2 成功响应

HTTP 200：

```json
{
  "request_id": "req_018f4f0e-3f2e-4f42-b0f8-3df0f8f3dd65",
  "run_id": "run_4a20a1ec-1bf2-4c7d-b92c-8a4d3c440f0b",
  "answer": "当前时间是……",
  "tool_calls": [
    {
      "tool_name": "get_current_time",
      "arguments": {"timezone":"Asia/Shanghai"},
      "output": {"timezone":"Asia/Shanghai","current_time":"2026-12-01T10:10:39+08:00"}
    }
  ]
}
```

规则：

- `answer` 来自 `Result.Answer.Answer`。
- `tool_calls` 按实际执行顺序映射自 `Result.ToolCalls`；字段为 `tool_name`、`arguments`、`output`。
- Arguments 与 Output 使用 `json.RawMessage` 作为 JSON object 返回，不能二次编码成带转义的 JSON 字符串。
- 无工具时固定返回 `"tool_calls":[]`，不能返回 null。
- 不在本阶段响应中增加 Summary、模型名、Token、耗时、状态枚举或内部错误详情。
- 成功响应同时设置 `X-Request-ID`，值与 body 的 `request_id` 相同；不增加 `X-Run-ID`。

### 4.3 request ID 与 run ID

- 两者都由服务端生成，格式分别为 `req_` / `run_` 加标准 UUID v4 文本。
- 使用 `crypto/rand` 取得 128 bit，并设置 UUID version/variant 位；不引入 UUID 第三方库。
- request ID 在请求进入 `/agent` 后生成，用于该请求的全部成功/错误响应和日志。
- run ID 只在请求校验通过且模型可用、即将调用 `Agent.Run` 时生成。每次调用只生成一次，ToolLoop 内部决策不会生成新 run ID。
- request ID 与 run ID 必须分别随机生成，不能简单复用同一个 UUID 或仅替换前缀。
- 不接受客户端 `X-Request-ID` 覆盖服务端 ID；本阶段没有跨服务可信传递需求。
- ID 只用于本次响应和日志关联，不持久化，不代表可查询的持久 Run。
- 随机源失败返回 500，不能退化为空 ID、固定 ID、时间戳或仅递增计数。

### 4.4 错误响应

沿用统一结构，并为 Agent 请求附带可用 ID：

```json
{
  "request_id": "req_...",
  "run_id": "run_...",
  "error": {"code":"AGENT_FAILED","message":"agent request failed"}
}
```

- `run_id` 仅在已经创建本次 Run 时出现；输入校验失败、方法错误、媒体类型错误和模型未配置时没有 run ID。
- 原 `/health` 和其他 404/405 响应保持现有 JSON 结构，可通过 `omitempty` 复用扩展后的响应类型，不要求它们携带 request ID。
- 所有 Agent 错误响应只要有 request ID，就同时设置相同的 `X-Request-ID`。
- `message` 使用固定文本，不直接返回 `err.Error()`。

稳定映射：

| 场景 | HTTP | code |
| --- | --- | --- |
| 非 POST `/agent` | 405 | `METHOD_NOT_ALLOWED` |
| Content-Type 不是 JSON | 415 | `UNSUPPORTED_MEDIA_TYPE` |
| body 超过 16 KiB | 413 | `REQUEST_TOO_LARGE` |
| 非法 JSON、重复/未知/大小写变体字段、Question 类型错误、空或超长 Question | 400 | `INVALID_REQUEST` |
| Agent 为 nil | 503 | `MODEL_NOT_CONFIGURED` |
| request/run ID 随机源失败 | 500 | `INTERNAL_ERROR` |
| `Agent.Run` 返回取消，或 llm 错误 CodeCanceled | 不写响应 | 无 HTTP code；日志使用 `REQUEST_CANCELED` |
| 整请求 Deadline、Context Deadline，或 llm 错误 CodeTimeout（含上游 408） | 504 | `REQUEST_TIMEOUT` |
| 上游限流，llm.CodeRateLimited | 429 | `LLM_RATE_LIMITED` |
| 其他模型、结构化输出或工具执行错误 | 502 | `AGENT_FAILED` |

真实客户端断开后通常已经没有响应接收方，因此取消路径不写 HTTP 响应、不设置虚构的状态码，结束日志使用 `status=0` 和 `code=REQUEST_CANCELED`。Handler 仍须立即停止 Agent 工作。429 只传达标准限流语义，不增加自动重试或 Retry-After 契约。

## 5. 调用链、日志与敏感边界

### 5.1 调用链

```text
cmd/server
  -> config.Load
  -> 可选 llm.NewClient -> agent.New（仅一次）
  -> httpapi.NewHandler

POST /agent
  -> new request ID
  -> 方法 / Content-Type / body / JSON / Question 校验
  -> new run ID
  -> context.WithTimeout(r.Context(), requestTimeout)
  -> Agent.Run(ctx, question)
  -> DTO 映射
  -> 200 JSON、稳定错误 JSON，或客户端取消时不写响应
```

只使用派生自请求 Context 的整请求超时 Context 调用现有 Agent，并在请求结束时 cancel；不复制 ToolLoop、不直接调用 `llm.Client`、不在 HTTP 层执行工具。现有每次 LLM 调用超时与 6 工具/8 决策/10 模型调用上限保持不变。整请求超时到达后必须取消在途模型/工具工作，不得仅返回 504 而让后台继续执行。

### 5.2 日志

每个 `/agent` 请求只写**一条结束汇总日志**，成功、HTTP 错误、Agent 错误、ID 生成失败和客户端取消都遵循这一规则，不再分别写成功与失败两条日志。至少包含：

- 可用的 `request_id`、可选 `run_id`；request ID 生成失败时允许缺失。
- `status`：实际 HTTP 状态；客户端取消未写响应时固定为 0。
- 总耗时。成功时记录实际 `tool_call_count`；进入 Agent 前失败时固定为 0；Agent 执行失败时省略该字段，因为现有 Agent 不返回部分 Result，不能用 0 冒充实际已执行次数。
- 失败时的稳定 HTTP error code；客户端取消使用 `REQUEST_CANCELED`。
- 对 Agent 错误，可通过 `errors.As` 提取 `StageError.Stage/Op`、通过 llm.Error.Code 或稳定哨兵提取安全分类。

禁止记录：

- Question、请求 body、Prompt、Summary、Answer。
- 工具 Arguments、Output 或完整工具轨迹。
- API Key、Authorization Header、原始模型响应。
- 原始内部 error 文本；只记录已确认安全的稳定分类，避免间接回显非法参数或模型内容。

响应同样只返回固定 code/message 和 ID，不返回 stage/op、上游状态文本或内部错误字符串。

## 6. 失败路径

| 场景 | 期望行为 | 模型/工具副作用 |
| --- | --- | --- |
| 空 body、非法 JSON、未知/重复/大小写变体字段 | 400 + request ID | 0 次，且无 run ID |
| 空 Question、超过 4000 runes、body 超过 16 KiB | 400 或 413，按上表 | 0 次，且无 run ID |
| 错误 Content-Type | 415 | 0 次 |
| 未配置模型 | 503 + request ID | 0 次，健康检查仍正常 |
| request ID 生成失败 | 500 固定错误 | 不进入 Agent |
| run ID 生成失败 | 500 + request ID | 不进入 Agent |
| Analysis/Decision/Answer 上游 500 | 502 `AGENT_FAILED`，含 request/run ID | 到失败点停止，不隐藏重试 |
| 模型输出非法 JSON | 502，不回显模型全文 | 到失败点停止 |
| 未知工具、非法参数、工具失败 | 502，不回显参数或结果 | 不进入 FinalAnswer |
| 单次 LLM 超时、上游 408 或整请求超时 | 504 `REQUEST_TIMEOUT` | 取消在途工作，不再继续后续节点 |
| 上游 429 | 429 `LLM_RATE_LIMITED` | 不自动重试 |
| 调用方取消/客户端断开 | 不写响应，结束日志 status=0、code=REQUEST_CANCELED | Context 取消穿透到模型/工具 |
| FinalAnswer 成功 | 200，返回答案与实际工具轨迹 | 最终回答后无工具路径 |
| 服务收到退出信号 | 保留现有 Shutdown 行为 | 不新增第二套关闭流程 |

失败 Run 不返回貌似成功的 answer 或部分 ToolCalls；只返回错误结构与关联 ID。

## 7. 测试范围

`internal/config` 首先覆盖 `AGENT_REQUEST_TIMEOUT`：默认 6m、进程环境变量与 `.env` 覆盖优先级、合法自定义值、非法 duration、零值和负数；现有 HTTP/LLM 配置行为保持不变。NewHandler 对非正超时返回错误。

### 7.1 原健康检查与路由

- 适配 `NewHandler` 新签名后，现有 GET `/health`、405、404、Content-Type 测试全部保留并通过。
- nil Agent 时 `/health` 仍为 200。
- `/agent/` 为 404；GET/PUT/DELETE `/agent` 为 405 且 `Allow: POST`。
- 非 Agent 路由不新增 request ID 要求。

### 7.2 输入契约

使用表驱动测试逐项覆盖：

1. 合法最小 Question、首尾空白裁剪、4000 runes 边界。
2. 空 body、空白、非法 UTF-8、非法 JSON、null、数组、字符串、两个 JSON value、尾部垃圾。
3. 缺 Question、null、非 string、空字符串、纯空白、4001 runes。
4. 重复 `question`、未知字段、`Question` 等大小写变体。
5. body 恰好 16 KiB 的合法边界（构造需满足 JSON 与 Question 契约）及 16 KiB+1 超限。
6. 缺失/错误 Content-Type 返回 415；`application/json; charset=utf-8` 合法。
7. 上述失败均断言无模型调用、无工具调用、无 run ID、响应不泄露输入内容。

### 7.3 成功链与响应 DTO

用假模型上游和真实 Agent 覆盖：

1. 无工具成功：Analysis → answer 决策 → FinalAnswer，模型恰好 3 次，HTTP 200，`tool_calls` 为非 nil 空数组。
2. 一次 `get_current_time`：模型恰好 4 次，响应包含实际工具名、JSON object 参数和 Output；Answer 与 Agent 结果一致。
3. request/run ID 符合各自前缀和 UUID v4 格式，二者不相同；`X-Request-ID` 与 body 一致。
4. 连续和并发请求：ID 不重复，问题、答案和工具轨迹不串请求，`-race` 无告警。
5. 响应不包含 Summary、内部错误、API Key 或额外调试字段。

### 7.4 错误映射与日志

- nil Agent → 503 `MODEL_NOT_CONFIGURED`。
- Analysis 上游 500、Decision 非法 JSON、未知工具、非法工具参数、FinalAnswer 失败 → 502 `AGENT_FAILED`，响应带 request/run ID，不包含内部 error 文本或敏感标记。
- 上游 429 → 429 `LLM_RATE_LIMITED`，没有隐藏重试。
- 已取消 Context → 不写响应、结束日志 status=0；已过期 Deadline、整请求超时和 llm.CodeTimeout → 504 `REQUEST_TIMEOUT`。
- 整请求超时测试使用真实 Agent 与会阻塞到 Context 取消的假模型上游，确认上游观察到取消、没有后续模型调用，并断言合理的耗时上界，不使用 sleep 猜测后台已经停止。
- ID 生成器第一次失败覆盖 request ID 500；第二次失败覆盖 run ID 500，二者均不调用模型。
- 用内存 Logger 捕获日志，逐类请求断言**恰好一条结束日志**，必要 ID、status、耗时、工具次数与安全分类正确，并断言 Question、Answer、工具参数/结果、测试 API Key、原始模型标记均未出现。

### 7.5 手动真实验收

先验证无 Key：

1. 以空 `LLM_API_KEY` 启动 `cmd/server`。
2. `GET /health` 返回 200。
3. `POST /agent` 返回 503 `MODEL_NOT_CONFIGURED`，进程不退出。

再在配置真实 Key 后启动同一 `cmd/server`：

```bash
curl -i http://localhost:8080/agent \
  -H 'Content-Type: application/json' \
  --data '{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}'
```

真实验收必须满足：

- HTTP 200，request ID 与 run ID 均存在且不同。
- `tool_calls` 至少有一次真实 `get_current_time`，timezone 为 Asia/Shanghai。
- Output 为 JSON object，Answer 非空且与工具时间一致。
- 记录真实响应、工具次数、耗时和配置模型，不记录 Key、Authorization 或完整 Prompt。
- 服务日志中必须恰好有一条本次结束日志，request/run ID、status=200 和工具次数与真实响应一致。
- 若模型没有调用工具，必须如实记录本周真实 HTTP 工具闭环尚未通过，不能手工修改响应或强制伪造轨迹。

Fake HTTP 测试不能替代这次真实 curl；真实 curl 也不能替代输入和失败路径的确定性测试。

## 8. 验证命令

从项目根目录执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
env -u GOROOT "$GO" test ./internal/httpapi -count=1 -v
git diff --check
```

不需要重复运行 `llm-smoke` 或修改 `agent-smoke`。第 5 阶段真实证据以 `cmd/server + curl` 为准。

## 9. 实施顺序

1. 在 config 与 `.env.example` 增加 `AGENT_REQUEST_TIMEOUT=6m` 及配置测试，再扩展 Handler 构造和路由，保持 nil Agent 下健康检查及旧 404/405 测试通过。
2. 实现 request/run ID 生成及失败测试，再实现严格、有界的 Agent 请求解码。
3. 用假模型上游接通无工具 `POST /agent`，固定成功响应、ID、Header 和空 ToolCalls 契约。
4. 接入真实 Agent 的工具路径 DTO，加入整请求超时，补全 429/502/504 错误映射、客户端取消、单条结束日志和并发测试。
5. 修改 `cmd/server` 的可选模型装配与超时传递，验证无 Key 启动和有 Key 构造失败路径。
6. 更新 README，执行全部自动验证，再完成无 Key 健康检查与一次真实 curl 工具闭环，核对响应和日志 ID。
7. 如实汇报结果后停止，等待本会话审查，不进入第 2 周持久化设计。

## 10. 阶段验收与交付汇报

只有同时满足以下条件才算完成：

- 同一个 `cmd/server` 同时提供 `/health` 与同步 `POST /agent`，且只有现有 `Agent.Run` 一条执行主链。
- 请求输入有界、严格，未知/重复/大小写变体字段不会进入模型；无 Key 不影响健康检查。
- request/run ID 由服务端安全随机生成，成功和失败可关联，且不宣称已持久化。
- 响应包含 Answer 与真实结构化 ToolCalls；无工具时为 `[]`，没有额外调试字段。
- HTTP 错误码稳定，429 限流、504 超时与 502 其他 Agent 失败可区分；响应和日志均不泄露 Question、Prompt、模型全文、工具数据、内部错误或密钥。
- 整请求超时和客户端取消都能停止在途工作；取消不写响应，每个请求恰好一条安全结束日志。
- 原 Agent 调用上限、工具白名单、只读边界、Context 取消和结构化解析均保持不变。
- 自动测试、vet、race、build 全部通过，真实 curl 工具路径成功并记录；未成功只能标记验收待完成。
- 没有数据库、异步、SSE、租户、权限、新工具、新依赖或通用框架。

实现模型交付后应汇报：改动文件、HTTP 契约、启动装配、ID 与错误映射、调用链、测试和真实 curl 结果、已知限制。随后由本会话审查实际 diff，再决定第 1 周是否完成。
