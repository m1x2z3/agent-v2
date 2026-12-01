# 第 1 周第 5 阶段：同步 Agent HTTP 入口与 request/run ID

- 阶段日期：第 1 周内最后一个子阶段，排在阶段 4 之后。
- 状态：方案已拟定，待项目Owner确认后实施。
- 前置状态：阶段 4 提交 `b06f668`（受控 ToolLoopRuntime 与两个只读工具）。
- 上游依据：主计划第 1 周交付物「提供 `/health` 和一个同步 Agent 请求入口，保留 request ID、run ID、最多 6 次工具调用和默认只读限制」，以及第 9 条「request ID、run ID 可以串联一次任务」。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。

## 1. 阶段目标

把已经跑通的 `agent.Run` 暴露成一个同步 HTTP 接口，让一次请求可以从入口一路追到模型调用与工具执行：

```text
POST /agent {"question":"..."}
  -> 生成/校验 request_id，生成本次 run_id
  -> 请求体严格校验（8 KiB 上限、单 JSON 值、无未知字段、question 非空且 ≤2000 字符）
  -> agent.Run(ctx, question)        <= 复用阶段 4 的同一个链与工具循环
  -> 200 {"request_id","run_id","summary","answer","tool_calls":[...]}
```

完成标准：

1. `/health` 行为不变（无模型配置时仍然 200）。
2. `/agent` 成功路径返回结构化结果，`request_id` / `run_id` 同时出现在响应体与响应头。
3. 所有失败都有稳定 `code`，HTTP 状态与错误类别对应；错误文本不含模型全文、工具参数、上游响应或密钥。
4. 请求体有大小上限、字段严格、question 有长度上限。
5. 客户端断开时 ctx 取消能传到模型调用，不留下继续执行的请求。
6. 每个请求写一条结构化日志（request_id、run_id、状态、耗时、工具次数），不记录问题正文与答案正文。
7. 真实模型演示：`curl` 一次 `/agent`，能同时看到工具执行与结构化答案。

## 2. 非目标

本阶段不得实现或预留：

- 流式输出、SSE、WebSocket。
- 认证、鉴权、租户、配额、速率限制、并发上限。
- 会话（conversation ID）、多轮记忆、历史持久化、数据库。
- 重试、熔断、降级模型、请求队列、异步任务、Worker。
- 指标、追踪、Prometheus、OpenTelemetry。
- CORS、静态页面、OpenAPI 文档生成、管理后台。
- 新的工具、写操作、审批流。
- 改变阶段 4 的调用链、上限或工具契约。

## 3. 文件范围

实现只能新增或修改下列文件；发现必须增加文件时先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `internal/httpapi/handler.go` | `Deps` 结构、路由分发（`/health`、`/agent`）、统一写 JSON。 |
| `internal/httpapi/agent.go` | `POST /agent`：解析校验请求、调用 Runner、组装响应。 |
| `internal/httpapi/ids.go` | request ID 校验/生成、run ID 生成（`crypto/rand`）。 |
| `internal/httpapi/errors.go` | `(status, code)` 映射：agent 错误、`*llm.Error`、Context 超时。 |
| `internal/httpapi/handler_test.go` | 更新为新签名；`/health`、404、405 回归。 |
| `internal/httpapi/agent_test.go` | 成功路径、请求校验、ID、错误映射、超时、并发。 |
| `internal/config/config.go` | 新增 `AGENT_REQUEST_TIMEOUT`（默认 `5m`）。 |
| `internal/config/config_test.go` | 新环境变量的默认值、覆盖、非法值。 |
| `cmd/server/main.go` | 装配 Agent（无 Key 时为 nil）、传入 httpapi、启动日志。 |
| `README.md` | 新增 `/agent` 契约、curl 示例、真实调用记录、已知限制。 |

不修改 `internal/agent`、`internal/tool`、`internal/llm`、`internal/structuredoutput`、`cmd/agent-smoke`、`cmd/llm-smoke`。

## 4. 依赖

无新增依赖。ID 生成用标准库 `crypto/rand` + `encoding/hex`，不引入 UUID 库。

## 5. HTTP 契约

### 5.1 路由

| 方法 | 路径 | 行为 |
| --- | --- | --- |
| GET | `/health` | 保持现状，200 `{"status":"ok"}` |
| POST | `/agent` | 同步执行一次 Agent |
| 其他方法 / 其他路径 | — | 405 `METHOD_NOT_ALLOWED` / 404 `NOT_FOUND`（保持现有语义） |

路径精确匹配，`/agent/`、`/agent/x` 都按 404 处理。

### 5.2 请求

```http
POST /agent
Content-Type: application/json
X-Request-ID: req-manual-001        # 可选

{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}
```

- 请求体上限 **8 KiB**（`http.MaxBytesReader`），超限 → 413 `REQUEST_TOO_LARGE`。
- 严格解码：单个 JSON 值、`DisallowUnknownFields`、拒绝尾部垃圾 → 400 `INVALID_REQUEST`。
- `question` 去空白后非空 → 否则 400 `EMPTY_QUESTION`。
- `question` 长度上限 **2000 字符**（rune 计）→ 否则 400 `QUESTION_TOO_LONG`。
- `X-Request-ID` 可选；提供时必须匹配 `^[A-Za-z0-9._-]{1,64}$` → 否则 400 `INVALID_REQUEST_ID`。
- 未提供时由服务端生成。

### 5.3 响应（成功）

```json
{
  "request_id": "req-7f3a9c...",
  "run_id": "run-2b81...",
  "summary": "查询 Asia/Shanghai 当前时间",
  "answer": "Asia/Shanghai 当前时间是 2026-12-01 11:30:00（UTC+8）。",
  "tool_calls": [
    {
      "tool_name": "get_current_time",
      "arguments": {"timezone":"Asia/Shanghai"},
      "output": {"timezone":"Asia/Shanghai","current_time":"2026-12-01T11:30:00+08:00"}
    }
  ]
}
```

- 响应头同时设置 `X-Request-ID` 与 `X-Run-ID`。
- `tool_calls` 无工具时为 `[]`（固定为空数组，不是 `null`，便于客户端遍历）。
- `arguments` / `output` 原样透传工具的 JSON object。

### 5.4 响应（失败）

沿用现有错误结构，并补充 ID 字段：

```json
{
  "error": {
    "code": "AGENT_INVALID_OUTPUT",
    "message": "the model returned an invalid structured response",
    "request_id": "req-7f3a9c...",
    "run_id": "run-2b81..."
  }
}
```

- 错误响应也必须带 `X-Request-ID` / `X-Run-ID` 头，便于把失败也串起来。
- `message` 是固定描述，不回显模型输出、工具参数、上游响应体或密钥。
- 请求在解析阶段就失败（如 `INVALID_REQUEST`）时，`run_id` 仍然生成并返回。

## 6. 错误码映射

| 来源 | HTTP | code |
| --- | --- | --- |
| 路由不存在 | 404 | `NOT_FOUND` |
| 方法不对 | 405 | `METHOD_NOT_ALLOWED` |
| 请求体超限 | 413 | `REQUEST_TOO_LARGE` |
| JSON 非法 / 未知字段 / 尾部垃圾 | 400 | `INVALID_REQUEST` |
| `question` 空白 | 400 | `EMPTY_QUESTION` |
| `question` 超长 | 400 | `QUESTION_TOO_LONG` |
| `X-Request-ID` 非法 | 400 | `INVALID_REQUEST_ID` |
| 服务启动时未配置模型 | 503 | `AGENT_NOT_CONFIGURED` |
| `agent.ErrEmptyQuestion` | 400 | `EMPTY_QUESTION`（兜底，正常不会走到） |
| `structuredoutput.ErrInvalidJSON` / `ErrInvalidSemantics` | 502 | `AGENT_INVALID_OUTPUT` |
| `tool.ErrUnknownTool` | 502 | `AGENT_UNKNOWN_TOOL` |
| `tool.ErrInvalidArguments` | 502 | `AGENT_INVALID_TOOL_ARGS` |
| `tool.ErrToolFailed` | 502 | `AGENT_TOOL_FAILED` |
| `llm.CodeTimeout` / `context.DeadlineExceeded` | 504 | `LLM_TIMEOUT` |
| `llm.CodeRateLimited` | 429 | `LLM_RATE_LIMITED` |
| `llm.CodeAuth` | 502 | `LLM_AUTH` |
| `llm.CodeUpstream` | 502 | `LLM_UPSTREAM` |
| `llm.CodeTransport` | 502 | `LLM_TRANSPORT` |
| `llm.CodeInvalidResponse` / `CodeInvalidRequest` | 502 | `LLM_INVALID_RESPONSE` / `LLM_INVALID_REQUEST` |
| 请求级超时（ctx deadline 由服务端设置） | 504 | `REQUEST_TIMEOUT` |
| 客户端主动断开（ctx canceled） | — | 不写响应，只记日志（status=0） |
| 其他 | 500 | `INTERNAL_ERROR` |

映射集中在一个函数里，按错误链判断顺序：Context → `*llm.Error` → agent 哨兵 → 兜底。

## 7. 服务装配

### 7.1 启动流程

```text
config.Load()
  -> 构造 logger
  -> buildRunner(ctx):
       cfg.LLM.APIKey 为空       -> runner = nil, 记一条 info（未配置模型）
       llm.NewClient 或 agent.New 失败 -> 启动失败（配置错误应尽早暴露）
  -> httpapi.NewHandler(Deps{Runner, Logger, RequestTimeout: cfg.AgentRequestTimeout})
  -> http.Server{...} 保持现有 ReadHeaderTimeout / ErrorLog / 优雅退出
```

- `/health` 不依赖 Runner，无 Key 时仍返回 200（保持阶段 1 验收）。
- `/agent` 在 Runner 为 nil 时立即返回 503 `AGENT_NOT_CONFIGURED`，不访问网络。

### 7.2 请求级超时

- 新增配置 `AGENT_REQUEST_TIMEOUT`，默认 `5m`（等于 10 次模型调用 × 默认 `LLM_TIMEOUT` 30s 的最坏情况）。
- 每个 `/agent` 请求用 `context.WithTimeout(r.Context(), cfg.AgentRequestTimeout)`。
- 超时后返回 504 `REQUEST_TIMEOUT`；底层仍在等模型时，取消会通过 ctx 传下去。

### 7.3 日志

每个 `/agent` 请求一条结构化日志：

```json
{"level":"INFO","msg":"agent request","request_id":"...","run_id":"...","status":200,"duration_ms":2620,"tool_calls":1}
```

- 不记录 `question`、`answer`、工具参数与工具输出正文。
- 失败请求额外记录 `code`。
- 客户端断开（未写响应）时 `status=0`，仍记录 request_id / run_id。

## 8. 安全与边界

- 请求体有上限，避免超大输入打满内存；question 有长度上限，避免把巨量文本塞进提示词。
- 响应只包含 `summary` / `answer` / 工具轨迹，不包含 Prompt、原始模型全文、API Key。
- 错误 `message` 为固定文案，不拼接上游响应。
- 工具仍是只读的；HTTP 层不提供任何写操作入口。
- 客户端断开即取消：`r.Context()` 直接作为 Agent 的 ctx，不会继续消耗模型调用。
- 本阶段不设并发上限；同一进程内并发请求的安全性由阶段 4 的 `-race` 用例保证，资源上限属于后续平台化阶段。

## 9. 失败路径

| 场景 | 期望 |
| --- | --- |
| `/health` 无 Key | 200 |
| `/agent` 无 Key | 503 `AGENT_NOT_CONFIGURED`，0 次模型调用 |
| 空 body / 非 JSON | 400 `INVALID_REQUEST` |
| 未知字段 `{"question":"x","extra":1}` | 400 `INVALID_REQUEST` |
| 两个 JSON 值 | 400 `INVALID_REQUEST` |
| 9 KiB body | 413 `REQUEST_TOO_LARGE` |
| `question:"   "` | 400 `EMPTY_QUESTION` |
| 2001 字符问题 | 400 `QUESTION_TOO_LONG` |
| `X-Request-ID: bad space` | 400 `INVALID_REQUEST_ID` |
| 模型返回非法 JSON | 502 `AGENT_INVALID_OUTPUT` |
| 模型要求不存在的工具 | 502 `AGENT_UNKNOWN_TOOL` |
| 上游 500 | 502 `LLM_UPSTREAM` |
| 上游 429 | 429 `LLM_RATE_LIMITED` |
| 客户端中途断开 | 不写响应，日志 `status=0`，模型调用被取消 |
| 请求超过 `AGENT_REQUEST_TIMEOUT` | 504 `REQUEST_TIMEOUT` |
| 工具失败 | 502 `AGENT_TOOL_FAILED` |

## 10. 测试范围

### 10.1 `internal/httpapi`

用 httptest + 假 Runner（实现 `Run(ctx, question) (agent.Result, error)`）：

1. `/health` 200；`/health` 405；未知路径 404；`/agent/` 404。
2. 成功路径：200、`summary` / `answer` / `tool_calls` 正确、两个 ID 非空且回显在响应头、`tool_calls` 为空时是 `[]`。
3. `X-Request-ID` 回显；未提供时生成；非法时 400。
4. 请求校验：空 body、非 JSON、未知字段、两个 JSON 值、超 8 KiB、空 question、超长 question。
5. 错误映射：逐一覆盖 §6 表中 agent 错误、`*llm.Error` 各 Code、请求超时。
6. Runner 为 nil → 503。
7. 请求超时：假 Runner 阻塞到 ctx 结束，断言 504 与耗时上界。
8. 客户端断开：ctx 取消后假 Runner 收到取消（用 channel 断言）。
9. 并发 8 个请求：各自 request_id / run_id 唯一，结果不串。
10. 响应头 `Content-Type`、错误响应结构稳定。

### 10.2 `internal/config`

- `AGENT_REQUEST_TIMEOUT` 默认 `5m`；可覆盖；非法/非正数报错。
- 现有变量行为不回归。

### 10.3 真实演示

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

# 启动（会读取 .env）
$GO run ./cmd/server

# 另一个终端
curl -s -X POST http://127.0.0.1:8080/agent \
  -H 'Content-Type: application/json' \
  -H 'X-Request-ID: demo-001' \
  -d '{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}'
```

验收：响应含 `tool_calls[0].tool_name=get_current_time`、`run_id`、`summary`、`answer`；日志里有同一对 ID。

## 11. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" mod tidy
env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
env -u GOROOT "$GO" test ./internal/httpapi -v
```

无 Key 时启动一次，确认 `/health` 仍是 200、`/agent` 返回 503。

## 12. 实施顺序

1. `internal/config` 增加 `AGENT_REQUEST_TIMEOUT` 与其测试。
2. `internal/httpapi`：`Deps`、路由、ID 生成/校验、错误映射（先不接 Agent）。
3. `POST /agent` 处理器与请求校验，用假 Runner 跑通成功与失败用例。
4. `cmd/server` 装配 Agent（无 Key → nil），补启动日志。
5. 请求超时、客户端断开、并发用例。
6. 真实 `curl` 演示，更新 README，执行 §11 全部命令后停止，不进入第 2 周。

## 13. 验收与交付汇报

只有同时满足以下条件才算完成：

- `/health` 无模型配置时仍 200；`/agent` 无配置时 503。
- 成功响应同时返回 `request_id`、`run_id`、`summary`、`answer`、`tool_calls`。
- 每个失败都有稳定 `code`，与 §6 表一致；错误不含模型全文、工具参数、上游正文或密钥。
- 请求体、question、request ID 都有明确边界并有测试。
- 客户端断开能取消模型调用；请求超时返回 504。
- 并发请求的 ID 与结果不串，`-race` 通过。
- 真实模型 `curl` 一次成功，工具轨迹与日志可对应。
- 没有提前实现认证、多租户、持久化、流式或速率限制。

交付汇报包含：改动文件、请求/响应示例、错误码映射、验证结果、真实 curl 输出与日志片段、已知限制。

## 14. 需要项目Owner先确认的五件事

1. **非法 `X-Request-ID` 直接 400**，而不是静默替换成新 ID（§5.2）。
2. **question 上限 2000 字符**、请求体上限 **8 KiB**（§5.2）。
3. **请求级超时默认 `5m`**（等于 10 次模型调用 × 默认 LLM 超时），新增 `AGENT_REQUEST_TIMEOUT`（§7.2）。
4. **无模型配置时 `/agent` 返回 503**，`/health` 保持 200（§7.1）。
5. **本阶段不设并发上限**，只保证并发正确性；资源上限留给后续平台化阶段（§8）。
