# agent-v2

面向研发团队的多租户协作 Agent，采用 Go + Eino 构建。

## 当前状态

**第 2 周第 4 阶段（Agent 执行与 Run 收尾）已审查通过。**

当前 `cmd/server` 启动时连接 PostgreSQL 并自动执行迁移，随后提供健康检查、同步 `POST /agent`，以及三个写接口：`POST /conversations`（建会话）、`POST /conversations/{id}/messages`（追加用户消息）、`POST /conversations/{id}/runs`（创建 Run、同步执行 Agent 并落库结果，支持幂等重放）。`/agent` 仍是无状态临时执行，不写数据库。没有 RAG、流式输出或 GET 查询接口。

完整计划见：[`z_docs/plan/agent-v2-mainline-first-17-weeks.md`](z_docs/plan/agent-v2-mainline-first-17-weeks.md)。

- 计划周期：2026-12-01 至 2027-03-29，共 17 周。
- 旧项目 `../agent` 已暂停，只作为参考，不整包复制代码。
- 本项目从零开始，先贯通核心主线，再补可靠性、安全、性能与平台治理。

## 运行

需要 Go 1.25.1 和可用的 PostgreSQL。**必须从项目根目录启动**，否则找不到 `.env`。

先准备数据库（二选一）：

```bash
# 方式 A：Docker Compose
docker compose up -d --wait postgres

# 方式 B：Homebrew 原生 PostgreSQL（本机已验证）
brew install postgresql@17
brew services start postgresql@17
createdb agent_v2
# 然后在 .env 里设置：
# DATABASE_URL=postgres://localhost:5432/agent_v2?sslmode=disable
```

启动服务（首次启动会自动建表）：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO run ./cmd/server
```

默认监听 `:8080`。健康检查：

```bash
curl -i http://localhost:8080/health
```

```text
HTTP/1.1 200 OK
Content-Type: application/json

{"status":"ok"}
```

`/health` 只表示 HTTP 进程可以响应，不代表模型、数据库或其他依赖健康。

## 配置

优先级：**进程环境变量 > 项目根目录 `.env` > 代码默认值**。未设置或值为空时使用默认值；进程环境变量一旦存在就优先生效，空值不会回退到 `.env`。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HTTP_ADDR` | `:8080` | HTTP 监听地址 |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | 读取请求头超时，必须大于 0 |
| `HTTP_SHUTDOWN_TIMEOUT` | `10s` | 收到退出信号后等待在途请求结束的上限，必须大于 0 |
| `AGENT_REQUEST_TIMEOUT` | `6m` | 单个 `POST /agent` 的整请求上限，必须大于 0 |

数据库配置（只有 `cmd/server` 使用；两个 smoke 命令不连接数据库）：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://agent_v2:agent_v2_local@127.0.0.1:5432/agent_v2?sslmode=disable` | 连接串；连接或迁移失败会导致服务在监听端口前退出。真实 DSN 只放本地 `.env`，不提交 |
| `DATABASE_TIMEOUT` | `10s` | 单次 Open / Migrate 超时，必须大于 0 |
| `DATABASE_MAX_CONNS` | `10` | 连接池最大连接数，必须为正整数 |

连接串不会出现在错误信息或日志里（`String`/`GoString` 只显示是否设置）。

模型配置（`cmd/server`、`cmd/llm-smoke`、`cmd/agent-smoke` 都使用）：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LLM_BASE_URL` | `https://api.deepseek.com/v1` | OpenAI 兼容接口根路径，客户端在其后拼接 `/chat/completions`；明文 `http://` 只允许回环地址（`localhost`/`127.0.0.1`/`::1`）；路径中不允许出现查询或片段（含 `%3F`/`%23` 编码形式） |
| `LLM_API_KEY` | 空 | **空表示未配置模型**：`cmd/server` 仍可启动，`/health` 返回 200、`/agent` 返回 503；真实 Key 只放本地 `.env` |
| `LLM_MODEL` | `deepseek-chat` | 模型名 |
| `LLM_TIMEOUT` | `30s` | 单次调用超时，必须大于 0 |

`.env` 为可选文件：不存在时正常启动；存在但无法解析时启动失败。`.env` 已被 `.gitignore` 忽略，不要提交。需要本地覆盖时复制模板：

```bash
cp .env.example .env
```

自定义端口启动：

```bash
HTTP_ADDR=:18080 $GO run ./cmd/server
```

Duration 解析失败或不大于 0 时，进程输出错误并以非零状态退出；错误只指出环境变量名，不回显配置值。

## 数据库与迁移

迁移文件在 `internal/store/migrations/`，通过 `//go:embed` 打进二进制，运行时不依赖工作目录。`cmd/server` 启动顺序：

```text
config.Load -> signal.NotifyContext -> buildAgent（可无 Key）
  -> store.Open（Ping）
  -> store.Migrate（首次建表，重复启动幂等）
  -> ListenAndServe
```

行为约定：

- 每个迁移文件在独立事务里执行；DDL 与版本记录要么全部提交，要么全部回滚。
- 迁移事务使用固定 `pg_advisory_xact_lock`，两个进程同时启动时串行执行。
- `schema_migrations` 记录 `version`、`name`、`sha256 checksum`；历史迁移被修改会直接报错，不会静默接受。
- 数据库不可达、认证失败或迁移失败时，服务在监听端口前以非零状态退出；连接池在 HTTP 优雅退出之后才释放。
- 没有 down migration；回滚靠新迁移。

查看迁移状态：

```bash
psql agent_v2 -c 'select version, name, length(checksum) from schema_migrations;'
psql agent_v2 -c '\dt'
```

### 会话与消息写入

| 接口 | 说明 |
| --- | --- |
| `POST /conversations` | 建会话；`title` 可选（≤200 runes），返回 `conv_` ID |
| `POST /conversations/{id}/messages` | 追加一条 `role=user` 消息；`content` 必填（≤4000 runes），序号由服务端分配 |

- 租户固定为 `local`（第 4 周接入真实身份后替换），客户端不能指定 `tenant_id`、ID、`sequence` 或 `role`。
- 追加消息在一个事务里完成：锁会话行 → 分配 `sequence` → 插入消息 → 更新 `updated_at`；并发追加不会重号。
- 两个写接口都**不是幂等操作**：客户端重试会创建第二个会话或第二条消息；Run 幂等属于后续阶段。
- 会话/消息写请求使用 `DATABASE_TIMEOUT`（默认 10s）作为整请求上限，与 `/agent` 的 6m 独立。
- 目前没有 GET 查询接口；重启后的数据用 SQL 验证，查询 API 属于后续阶段。

### 创建 Run（同步执行 + 幂等）

```bash
curl -i -X POST http://127.0.0.1:8080/conversations/<conversation_id>/runs \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: review-run-1' \
  --data '{"question":"现在几点"}'
```

首次成功返回 `201`，同一幂等键重放返回 `200`：

```json
{
  "request_id": "req_current",
  "original_request_id": "req_original",
  "run_id": "run_original",
  "conversation_id": "conv_...",
  "user_message_id": "msg_user",
  "assistant_message_id": "msg_answer",
  "status": "succeeded",
  "model": "deepseek-chat",
  "created": true,
  "answer": "最终答案",
  "analysis_summary": "任务摘要",
  "tool_calls": [
    {"tool_name": "get_current_time", "arguments": {}, "output": {"timezone": "UTC", "current_time": "..."}}
  ],
  "token_usage": {"prompt_tokens": 30, "completion_tokens": 15, "total_tokens": 45},
  "created_at": "...",
  "finished_at": "..."
}
```

规则：

- 一个事务写入 user 消息与 running Run；执行结束后第二个事务写入 assistant 消息、`tool_calls`、`analysis_summary`、token 与终态。任一步失败都不留半条数据。
- `Idempotency-Key` **必填**：1~128 字节可见 ASCII。同租户同键、同会话、同问题视为重试：已结束的 Run 直接返回存储结果（不调用模型），仍 `running` 的返回 `409 RUN_IN_PROGRESS`。
- 同键但换会话或换问题 → `409 IDEMPOTENCY_CONFLICT`；不同键复用 request ID → 安全失败（500），事务回滚。
- 无 LLM Key 时在创建之前返回 `503 MODEL_NOT_CONFIGURED`，不写任何记录。
- 模型失败/超时会先把 Run 收尾为 `failed` 再返回：限流 `429`、超时 `504`、其他 Agent 失败 `502`；客户端取消时 Run 落为 `canceled`，不写响应。
- 收尾持久化失败返回 `500 RUN_PERSISTENCE_FAILED`，Run 可能停留在 `running`（已知限制，不会自动重试或补偿）。
- 新接口使用 `AGENT_REQUEST_TIMEOUT` 作为整请求上限，数据库操作仍使用 `DATABASE_TIMEOUT`。

真实 PostgreSQL 集成测试（默认跳过，避免普通测试依赖数据库）：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT $GO test -race -count=1 -v ./internal/store
```

集成测试只接受回环地址，每个测试使用唯一 schema，结束后只删除该 schema。

已知限制：

- 迁移只校验**文件**的 checksum，不检测库里已有表的结构漂移。表结构变更要新增迁移文件，不要手工改历史表或历史迁移。
- 没有 down migration；回滚靠新迁移。

## HTTP 接口

| 请求 | 状态码 | 响应体 |
| --- | --- | --- |
| `GET /health` | `200` | `{"status":"ok"}` |
| 其他方法请求 `/health` | `405`（带 `Allow: GET`） | `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed"}}` |
| `POST /agent` | `200` | 见下方成功响应 |
| 其他方法请求 `/agent` | `405`（带 `Allow: POST`） | `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed"}}` |
| 未注册路径（含 `/agent/`、`/health/`） | `404` | `{"error":{"code":"NOT_FOUND","message":"route not found"}}` |

所有响应都是 `Content-Type: application/json`。错误体只包含稳定的 `code` 和可读的 `message`，不暴露内部堆栈。

### POST /conversations 与 POST /conversations/{id}/messages

```bash
curl -i -X POST http://127.0.0.1:8080/conversations \
  -H 'Content-Type: application/json' \
  --data '{"title":"项目排查"}'
# 201 {"request_id":"req_...","id":"conv_...","title":"项目排查","created_at":"...","updated_at":"..."}

curl -i -X POST http://127.0.0.1:8080/conversations/<conversation_id>/messages \
  -H 'Content-Type: application/json' \
  --data '{"content":"帮我排查最近的构建失败"}'
# 201 {"request_id":"req_...","id":"msg_...","conversation_id":"conv_...","sequence":1,"role":"user","content":"...","created_at":"..."}
```

错误码：405 `METHOD_NOT_ALLOWED`、415 `UNSUPPORTED_MEDIA_TYPE`、413 `REQUEST_TOO_LARGE`、400 `INVALID_REQUEST`、404 `CONVERSATION_NOT_FOUND`、504 `REQUEST_TIMEOUT`、500 `INTERNAL_ERROR`。客户端取消不写响应，结束日志 `status=0`。

### POST /agent

同步执行一次 Agent 请求，内部仍是同一条 Eino 链（分析 → 决策 / 只读工具 → 回答）。

请求：

```http
POST /agent
Content-Type: application/json

{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}
```

- 请求体上限 **16 KiB**；`question` 去空白后非空、最多 **4000** 字符。
- 只允许精确的 `question` 字段：未知字段、重复 key、`Question` 等大小写变体都会被拒。
- 不接受客户端传入的 request ID；两个 ID 都由服务端用 `crypto/rand` 生成（UUID v4）。

成功响应（200，同时带 `X-Request-ID` 响应头）：

```json
{
  "request_id": "req_82c04a00-8c3f-4bc7-9826-ec1710a2d3e2",
  "run_id": "run_51bbe58d-1376-4d9b-934c-713dbf9a2028",
  "answer": "Asia/Shanghai 当前时间是 2026 年 12 月 1 日 14:16:52（UTC+8）。",
  "tool_calls": [
    {
      "tool_name": "get_current_time",
      "arguments": {"timezone":"Asia/Shanghai"},
      "output": {"timezone":"Asia/Shanghai","current_time":"2026-12-01T14:16:52+08:00"}
    }
  ]
}
```

- `tool_calls` 没有工具时是 `[]`，不是 `null`。
- 不返回 summary、模型名、Token 或耗时。

错误响应（带 `request_id`；进入 Agent 的失败还会带 `run_id`）：

```json
{"request_id":"req_...","run_id":"run_...","error":{"code":"AGENT_FAILED","message":"agent request failed"}}
```

| 场景 | 状态码 | code |
| --- | --- | --- |
| 方法不是 POST | 405 | `METHOD_NOT_ALLOWED` |
| Content-Type 不是 JSON | 415 | `UNSUPPORTED_MEDIA_TYPE` |
| 请求体超过 16 KiB | 413 | `REQUEST_TOO_LARGE` |
| 非法 JSON / 未知或重复字段 / 空或超长 question | 400 | `INVALID_REQUEST` |
| 未配置模型（`LLM_API_KEY` 为空） | 503 | `MODEL_NOT_CONFIGURED` |
| ID 随机源失败 | 500 | `INTERNAL_ERROR` |
| 上游限流 | 429 | `LLM_RATE_LIMITED` |
| 整请求超时或单次模型超时（含上游 408） | 504 | `REQUEST_TIMEOUT` |
| 其他模型、结构化输出或工具错误 | 502 | `AGENT_FAILED` |

客户端断开时不写响应，只记录一条 `status=0`、`code=REQUEST_CANCELED` 的结束日志。

每个 `/agent` 请求恰好一条结构化结束日志，包含 `request_id`、`run_id`、`status`、`duration_ms`、`tool_call_count`（成功时）与安全分类（`stage`/`op`/`llm_code`/`tool_error`）；不记录问题、答案、Prompt、工具参数或工具结果。

### 真实端到端记录

2026-12-01，配置真实模型后 `curl` 一次（服务端日志与响应 ID 一致）：

```text
$ curl -i http://127.0.0.1:18081/agent -H 'Content-Type: application/json' \
    --data '{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}'

HTTP/1.1 200 OK
{"request_id":"req_82c04a00-8c3f-4bc7-9826-ec1710a2d3e2","run_id":"run_51bbe58d-1376-4d9b-934c-713dbf9a2028",
 "answer":"Asia/Shanghai 当前时间是 2026 年 12 月 1 日 14:16:52（UTC+8）。",
 "tool_calls":[{"tool_name":"get_current_time","arguments":{"timezone":"Asia/Shanghai"},
                "output":{"timezone":"Asia/Shanghai","current_time":"2026-12-01T14:16:52+08:00"}}]}

# 服务端结束日志
{"level":"INFO","msg":"agent request","status":200,"duration_ms":2836,
 "request_id":"req_82c04a00-...","run_id":"run_51bbe58d-...","tool_call_count":1}
```

未配置 `LLM_API_KEY` 时：`GET /health` 仍返回 200，`POST /agent` 返回 503 `MODEL_NOT_CONFIGURED`，进程不退出。

### HTTP 入口的已知限制

- **handler panic 时日志信息有限**：结束日志写在 `defer` 里，panic 时仍会写出**一条** `status=0`、没有 `code` 的记录，但 panic 原因本身不会进入日志；net/http 负责恢复 panic 并关闭连接。
- **优雅退出可能被长请求拖长**：`HTTP_SHUTDOWN_TIMEOUT` 默认 `10s`，而在途 `/agent` 请求上限是 `AGENT_REQUEST_TIMEOUT`（6m）。退出时若正好有长请求，`Shutdown` 会超时并以非零状态退出；服务端的短超时与请求级长超时目前没有联动。
- **无并发上限与认证**：只保证并发正确性，不限制同时进行的请求数；认证、租户与配额属于后续阶段。

### 请求超时

`AGENT_REQUEST_TIMEOUT` 是单个 `POST /agent` 的整请求上限，默认 `6m`：覆盖 10 次模型调用 × 30s 加 6 次工具 × 2s 的理论最坏路径。超过后返回 504 并取消在途的模型/工具工作。该上限同时约束**请求体读取**（连接级读超时），慢速上传的 body 不会无限期占住请求。单次模型调用仍受 `LLM_TIMEOUT` 独立约束。

## 退出

收到 `SIGINT` 或 `SIGTERM` 后停止接收新请求，最多等待 `HTTP_SHUTDOWN_TIMEOUT` 让在途请求结束，然后退出。

- 正常退出：退出码 `0`。
- 配置加载失败、监听失败（如端口占用）或优雅退出超时：输出错误并以退出码 `1` 退出。

开发时用 `$GO run ./cmd/server` 启动，终端里的 `Ctrl-C`（SIGINT）会正常触发优雅退出。若在脚本里用 `kill -TERM` 终止进程，请对编译后的二进制或 `go run` 的服务子进程发信号：`go run` 的包装进程只处理 SIGINT/SIGQUIT，不转发 SIGTERM，直接杀掉包装进程会留下仍在监听的服务子进程。

## 模型客户端

`internal/llm` 是一个独立的 OpenAI 兼容 Chat Completions 客户端：单次非流式调用、不重试、不跟随重定向、不接入工具调用，也不依赖供应商 SDK。它目前只被 `cmd/llm-smoke` 使用，`cmd/server` 没有接入。

上游失败被映射为稳定错误码（`llm.Error.Code`），错误文本不含 API Key、请求头和上游响应正文：

| 错误码 | 触发条件 |
| --- | --- |
| `LLM_INVALID_REQUEST` | 本地消息不合法，请求未发出 |
| `LLM_CANCELED` | 调用方取消 Context |
| `LLM_TIMEOUT` | 客户端超时、调用方 Deadline 或上游 408 |
| `LLM_TRANSPORT` | DNS、连接、TLS 或响应体读取中断；错误文本附带去掉 URL 的短原因，例如 `transport failure: connection refused` |
| `LLM_AUTH` | 上游 401、403 |
| `LLM_RATE_LIMITED` | 上游 429 |
| `LLM_UPSTREAM` | 其它非 200 状态（含 3xx、400、404、5xx） |
| `LLM_INVALID_RESPONSE` | 200 但响应超过 1 MiB、JSON 非法、无 choices 或 content 为空 |

手动验证一次真实调用（stdout 只有模型文本，诊断信息走 stderr）：

```bash
$GO run ./cmd/llm-smoke
$GO run ./cmd/llm-smoke -prompt "只回复两个字：成功"
```

未配置 `LLM_API_KEY` 时它在发起网络请求之前就失败，退出码 `1`。

### 真实调用记录

| 日期 | 端点 | 上游返回模型 | 结果 | 端到端耗时 | stdout |
| --- | --- | --- | --- | --- | --- |
| 2026-11-30 | DeepSeek 兼容端点（默认 `LLM_BASE_URL`） | `deepseek-flash` | 成功，退出码 `0` | 0.99s、1.01s（两次实测） | `模型调用成功` |

耗时用 `/usr/bin/time -p` 测量编译后二进制的端到端调用（不含构建）。记录中不含 API Key、Authorization Header 或完整 `.env`。

## 结构化调用链与受控工具循环

`internal/agent` 用 Eino `compose.Chain` 串联模型调用，在分析与回答之间插入一个有界决策循环：

```text
Run(question)
  -> prepareAnalysis -> Chat -> parseAnalysis            => TaskAnalysis
  -> ToolLoopRuntime.run                                  <= 有界决策循环
       decision -> Chat -> DecodeToolDecision
         answer   -> 退出循环
         continue -> 不执行工具，下一轮决策
         call_tool-> tool.Executor.Invoke -> 记录 -> 下一轮
  -> prepareAnswer -> Chat -> parseAnswer                 => FinalAnswer
  -> Result{Analysis, Answer, ToolCalls}
```

**调用次数**：无工具成功路径恰好调用模型 **3 次**（分析 + 一次 answer 决策 + 回答）；每次工具调用后多一轮决策。上限是 **6 次工具、8 次决策、10 次模型调用**，达到后强制进入回答，不返回错误。

**只读工具（`internal/tool`）**：

| 工具 | 参数 | 输出 |
| --- | --- | --- |
| `get_current_time` | `{"timezone":"Asia/Shanghai"}`（可省略，默认 UTC；显式空值与非 IANA 的 `Local` 都判非法） | `{"timezone","current_time"}`，RFC3339 |
| `search_project_docs` | `{"query":"Eino"}`（必填，≤200 字符） | 最多 3 条 `{"id","title","snippet"}`，按 `2×标题命中 + 正文命中` 排序，同分按 ID 升序 |

可信执行边界：

- 模型只能给出 `ToolDecision`（不可信意图），**执行权在 `Executor`**：名称精确匹配静态白名单，未知名称一律拒绝。
- 工具参数**不假设**经过结构化解码，`Executor` 自己再做一次有界（≤8 KiB）、单 object、无重复 key、无未知字段的严格解码。
- 单次调用 2 秒墙钟超时；输出必须是合法 JSON object 且 ≤4 KiB（`search_project_docs` 先结构化裁剪，仍超限才报错）。
- 两个工具都是内存/本地时区操作：不写文件、不读磁盘、不访问网络。
- 工具结果作为**不可信数据**进入后续 Prompt，最终回答之后没有任何工具执行路径。

**结构化输出**由 `internal/structuredoutput` 严格解码：64 KiB 上限、只接受单个 JSON object、拒绝未知字段与重复 key、仅做有限的代码围栏规范化（语言标记与内容之间允许没有换行，围栏外不得有其它文字）。

**失败分类**：`ErrInvalidJSON` / `ErrInvalidSemantics` 区分 JSON 与语义问题；外层 `agent.StageError` 标注 `stage`（`analysis`/`tool_decision`/`tool`/`answer`）与 `op`（`model`/`decode`/`execute`），`errors.Is`/`errors.As` 可穿透到 `llm.Error`、`tool.ErrUnknownTool`/`ErrInvalidArguments`/`ErrToolFailed` 与 Context 错误。

| 类型 | 字段 | 规则 |
| --- | --- | --- |
| `TaskAnalysis` | `summary` | 必填、去空白后非空 |
| `FinalAnswer` | `answer` | 必填、去空白后非空 |
| `ToolDecision` | `action`、`tool_name`、`arguments` | `call_tool` 要求工具名非空且参数为 JSON object；`answer` 与 `continue` 要求无工具名、参数为 null 或省略 |

结构化解码的已知边界：

- **重复 JSON 键一律拒绝**（`internal/jsonstrict`），包括嵌套的 `arguments`，不会出现 last-wins 静默覆盖。
- **未知字段一律拒绝**：模型多写一个字段就会整条失败。这是「严格契约」的代价，靠提示词约束。
- 问题长度目前不设上限，输入校验留给 HTTP 入口阶段。
- 调试提示：工具超时是 **2 秒墙钟时间**，在调试器里停在断点上会让它过期并返回 `context.DeadlineExceeded`；这是预期行为，用 Run 模式跑即可。

手动验证：

```bash
# 默认问题就会演示工具路径：输出第一行是 tool_calls[0]
$GO run ./cmd/agent-smoke

# 换成不需要工具的问题时，会看到 tool_calls: (none)
$GO run ./cmd/agent-smoke -question "用一句话说明为什么结构化输出便于程序校验"
```

### 真实工具路径记录

2026-12-01，真实模型的一次调用（退出码 `0`，端到端 2.62s，4 次模型调用）：

```text
# question 是人工补记的输入：程序本身只打印 tool_calls、summary、answer 和 configured_model
question: 请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。
tool_calls[0]: name=get_current_time arguments={"timezone":"Asia/Shanghai"} output={"timezone":"Asia/Shanghai","current_time":"2026-12-01T10:10:39+08:00"}
summary: 查询 Asia/Shanghai 当前时间并用一句话告知
answer: Asia/Shanghai 当前时间是 2026-12-01 10:10:39（UTC+08:00）。
configured_model=deepseek-chat          # 配置值，不是上游返回值
```

工具确实执行了一次：参数由模型给出，时间来自工具而不是模型编造。记录中不含 API Key、Authorization Header 或完整 Prompt。

## 验证

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO fmt ./...
$GO test ./...
$GO vet ./...
$GO test -race ./...
$GO build ./...
$GO test ./internal/agent -run TestAgent -v

# 需要真实 PostgreSQL；未设置 DATABASE_TEST_URL 时这组用例会 SKIP
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  $GO test -race -count=1 ./internal/store

真实服务冒烟（启动后）：

```bash
curl -s -X POST http://127.0.0.1:8080/conversations \
  -H 'Content-Type: application/json' -d '{"title":"冒烟"}'
psql agent_v2 -c "select id, title, updated_at from conversations order by created_at desc limit 1;"
```

## 推进顺序

```text
第 1～8 周：Agent、持久化、RAG、租户、MCP、审批、Worker、配置与部署主线
第 9～14 周：可靠执行、Replay、模型治理、安全、评测、性能与恢复补强
第 15 周：项目冻结、证据、简历与演示
第 16～17 周：岗位投递、模拟面试与反馈补强
```

## 每周验收

每周只有一个主增量，必须同时满足：

1. 能独立运行本周演示。
2. 能解释新增调用链、数据流和失败路径。
3. 能独立完成一个小修改并运行测试。
4. 能在一次集中审查中读完本周 diff。

未达到条件时不进入下一周的新主题。

## 协作约定

具体分工遵循 [`AGENTS.md`](AGENTS.md)：本会话只负责拟具体实施方案和后续代码审查，生产代码与测试由项目Owner指定的其他模型实现。一次只推进一个阶段，方案或审查完成后停下等待明确确认，不自动编码或进入下一阶段。

## 下一步

第 2 周第 4 阶段（Agent 执行与 Run 收尾）已审查通过。其后是查询 API（会话/消息/Run）与完整重启演示；不提前展开后续阶段。
