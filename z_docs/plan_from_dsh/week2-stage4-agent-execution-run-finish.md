# 第 2 周第 4 阶段：Agent 执行与 Run 收尾

- 阶段日期：第 2 周（2026-12-08～2026-12-14）的第 4 个子阶段。
- 前置基线：第 2 周第 3 阶段已提交（`6a72d19`）。`POST /conversations/{id}/runs` 已能原子创建 user 消息与 running Run，并支持幂等重放；Run 目前不会推进状态。
- 上游依据：主计划第 2 周交付物「创建 Run、查询 Run 的 API」「事务保证消息和 Run 不会只保存一半」「保存模型、工具、状态、错误分类、Token 和必要摘要」。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。
- 本阶段状态：方案已拟，待项目Owner确认。

## 1. 阶段目标

让第 3 阶段创建的 Run **真正执行**并落库，补齐主计划的「Agent 执行 + 结果持久化」：

```text
POST /conversations/{id}/runs
  -> 事务 1：StartRun 写 user 消息 + running Run（第 3 阶段，不改）
  -> 执行 Agent（模型 + 只读工具，最长 AGENT_REQUEST_TIMEOUT）
  -> 事务 2（成功）：写 assistant 消息 + Run=succeeded + token + 摘要 + tool_calls
  -> 事务 2（失败）：Run=failed/canceled + error_code/stage/op + finished_at
  -> 返回 answer / tool_calls / usage；幂等重放直接返回存储结果
```

完成标准：

1. 一次请求内 user 消息 → 执行 → assistant 消息/终态，任一步失败不留下半条数据。
2. 成功 Run 落库：assistant 消息、`analysis_summary`、`prompt/completion/total_tokens`、按 sequence 排列的 `tool_calls`。
3. 失败/取消 Run 落库：`status`、`finished_at`、`error_code/stage/op`，不写 assistant 消息与工具记录。
4. 同幂等键重放：已结束的 Run 直接返回存储结果，**不再次调用模型**。
5. 客户端取消后，Run 以 `canceled` 落库，且不写虚构 HTTP 响应。
6. 数据库 CHECK 约束全部满足（succeeded 必须有 assistant 消息；failed/canceled 必须有 error_code 且 finished_at 非空）。

## 2. 非目标

本阶段不做：

- GET/List 查询 API（会话、消息、Run 列表与详情）——第 5 阶段。
- 异步 Worker、队列、Outbox、租约、重启后自动恢复 running Run。
- 流式/SSE 输出。
- 让 `/agent` 落库（保持无状态临时执行）。
- 新表、新迁移、请求指纹列、用户身份/权限。
- 多租户切换（继续固定 `local`）。
- 失败 Run 的部分工具轨迹（schema 约定：tool_calls 只记录成功 Run）。
- 上下文裁剪、多轮记忆、Prompt 版本管理。

已知限制：本阶段仍是**同步执行**，请求会一直占用连接直到模型与工具完成（最长 6 分钟）；没有断线重连后的结果推送，客户端通过重放或第 5 阶段的查询 API 获取结果。

## 3. 核心决策（需要项目Owner确认）

### 3.1 同一端点执行，不新增 /execute

`POST /conversations/{id}/runs` 从「只创建」升级为「创建 + 执行 + 返回结果」：

```text
201 Created   本次新建且执行成功（status=succeeded）
200 OK        命中幂等重放（succeeded / failed / canceled）
409 Conflict  命中幂等键但 Run 仍在 running（并发重放）
```

代价：第 3 阶段「201 返回 running」的响应契约被替换。当前阶段尚未交付给外部客户端，视为开发期契约演进，需要在 README 与响应 DTO 中写清楚。

不采用 `POST /runs/{id}/execute` 两步式：主计划演示是「完成一次 Agent 请求」，一步调用最直接；两步式会引入「已创建但未执行」的中间态与额外幂等规则，本阶段不承担。

### 3.2 引入服务层 `internal/service`

执行编排不再放在 HTTP handler：

```text
httpapi (传输/参数校验/错误渲染)
  -> service.RunService.Execute
       -> store.StartRun
       -> agent.Run
       -> store.FinishRun / store.FailRun
```

理由：两阶段事务、幂等重放、取消后的 detached 落库属于业务规则；放在 handler 里无法脱离 HTTP 测试，也会让 handler 超过 400 行。

依赖方向：`httpapi -> service -> store/agent`，`store` 与 `agent` 不感知 service。

### 3.3 Token 使用量

当前 `llm.Client` 不解析 `usage`（第 1 阶段明确「出现真实消费方再加」）。本阶段按主计划落库 token，因此：

- `llm.chatCompletionResponse` 增加 `usage` 解析（`prompt_tokens` / `completion_tokens` / `total_tokens`）。
- `llm.Reply` 增加 `Usage`，字段缺失时标记 `Present=false`。
- `agent.Result` 增加 `Usage`，汇总一次 Run 内**全部**模型调用（分析、决策、回答）。
- `FinishRun` / `FailRun` 写入三个 token；上游未返回时写 NULL，不写 0。

### 3.4 执行超时：runs 改用 Agent 预算

第 3 阶段的 runs 使用 `DATABASE_TIMEOUT`（10s），因为不执行模型。本阶段整请求改为 `AGENT_REQUEST_TIMEOUT`（默认 6m），Store 每次操作仍受 `DATABASE_TIMEOUT` 约束：

```text
HTTP 请求预算     = AGENT_REQUEST_TIMEOUT
单次 DB 操作       = DATABASE_TIMEOUT
失败落库（detached）= DATABASE_TIMEOUT
```

### 3.5 取消与失败落库

- 客户端取消 / 连接断开：`FailRun(status=canceled, error_code=REQUEST_CANCELED)`，HTTP **不写响应**，日志 `status=0`。
- 请求预算耗尽：`FailRun(status=failed, error_code=REQUEST_TIMEOUT)`，HTTP 504。
- 两次落库都必须使用 `context.WithoutCancel` + `DATABASE_TIMEOUT` 的短 Context；否则取消后写不进去。
- 失败落库本身失败：记录错误日志，按原错误返回；Run 可能停留在 running（已知限制，由第 5 阶段的重启验收记录，不做自动恢复）。

### 3.6 无模型配置时先拒绝，不建 Run

`/agent` 在无 LLM Key 时返回 503 `MODEL_NOT_CONFIGURED`。runs 保持同样语义：

```text
agentRunner == nil -> 503 MODEL_NOT_CONFIGURED，不调用 StartRun，不写任何记录
```

避免每次无配置请求都产生一条必然失败的 Run。

### 3.7 错误分类复用

现在有两个真实消费方（`/agent` 与 Run 收尾），把「Agent 错误 → 稳定 code/stage/op」的分类放进 `internal/service`：

```go
type Failure struct {
    Kind    Kind   // canceled | timeout | rate_limited | model_not_configured | agent_failed | internal
    Code    string // REQUEST_CANCELED / REQUEST_TIMEOUT / LLM_RATE_LIMITED / AGENT_FAILED / INTERNAL_ERROR
    Stage   string // analysis | decision | answer | (空)
    Op      string // model | decode | tool | (空)
    RunID   string
    Message string
}
func Classify(ctx context.Context, err error) *Failure
```

- `service` 用它决定 `agent_runs.error_code/stage/op`。
- `httpapi` 用它把 `Kind` 映射为 HTTP 状态，替换 `serveAgent` 里的私有 `classifyAgentError`，行为保持不变（现有 `/agent` 测试必须原样通过）。
- 不新增 `internal/runerr` 或通用错误框架。

### 3.8 失败 Run 的重放语义

同幂等键重放一个已结束的 Run：

| 存储状态 | 响应 |
| --- | --- |
| `succeeded` | 200，返回存储的 answer / tool_calls / usage |
| `failed` / `canceled` | 200，返回存储的 status 与 error code，不带 answer |
| `running` | 409 `RUN_IN_PROGRESS` |

即「幂等」返回的是**第一次执行的真实结果**，不把失败伪装成成功，也不重复执行。

## 4. Store 契约扩展

沿用 `internal/store/runs.go`，新增类型与方法（不新增文件，避免 Run 类型分裂）：

```go
// Run 增加收尾字段；第 3 阶段字段保持不变。
type Run struct {
    // 既有字段 ...
    AssistantMessageID *string
    AnalysisSummary    *string
    ErrorCode          *string
    ErrorStage         *string
    ErrorOp            *string
    PromptTokens       *int64
    CompletionTokens   *int64
    TotalTokens        *int64
    FinishedAt         *time.Time
}

type Usage struct {
    PromptTokens     *int64
    CompletionTokens *int64
    TotalTokens      *int64
}

type ToolCall struct {
    ID        string
    RunID     string
    Sequence  int64
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
    CreatedAt time.Time
}

type FinishRunParams struct {
    TenantID       string
    RunID          string
    Answer         string
    AnalysisSummary *string
    Usage          Usage
    ToolCalls      []ToolCallParams
}

type ToolCallParams struct {
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
}

type FailRunParams struct {
    TenantID   string
    RunID      string
    Status     RunStatus // failed | canceled
    ErrorCode  string
    ErrorStage string
    ErrorOp    string
    Usage      Usage
}

type RunResult struct {
    Run       Run
    Answer    string
    ToolCalls []ToolCall
}

func (s *Store) FinishRun(ctx context.Context, params FinishRunParams) (Run, error)
func (s *Store) FailRun(ctx context.Context, params FailRunParams) (Run, error)
func (s *Store) GetRunResult(ctx context.Context, tenantID, runID string) (RunResult, error)
```

新增哨兵：

```go
var ErrRunNotFound   = errors.New("store: run not found")
var ErrRunNotRunning = errors.New("store: run is not running")
```

### 4.1 FinishRun 事务

```text
Begin
  -> SELECT ... FROM agent_runs WHERE tenant_id=$1 AND id=$2 FOR UPDATE
       不存在            -> ErrRunNotFound
       status != running -> ErrRunNotRunning
  -> 锁会话并分配 assistant 消息 sequence（复用 appendMessageTx）
  -> INSERT assistant 消息
  -> UPDATE agent_runs SET status='succeeded', assistant_message_id=...,
       finished_at=now(), analysis_summary=..., *_tokens=...
  -> INSERT tool_calls（sequence 1..n）
Commit
```

- 工具参数/输出必须是 JSON object：Store 先用 `json.Valid` + 首字节 `{` 校验，非法返回 `ErrInvalidInput`，不让 DB CHECK 变成 500。
- `Answer` 去空白后非空；`ToolCall.ToolName` 去空白非空；最多 6 条（与 `agent.maxToolCalls` 一致，但 Store 只校验数量上限与单条非空）。
- 任一步失败整体回滚：Run 仍为 running，无 assistant 消息、无工具记录。

### 4.2 FailRun 事务

```text
Begin
  -> SELECT ... FOR UPDATE（同 FinishRun 的存在性/状态检查）
  -> UPDATE agent_runs SET status=$status, finished_at=now(),
       error_code/stage/op, analysis_summary, *_tokens
Commit
```

- `Status` 只接受 `failed` / `canceled`，其余 `ErrInvalidInput`。
- 已结束后再改 → `ErrRunNotRunning`。
- 不写 assistant 消息与工具记录。

### 4.3 GetRunResult

```sql
select r.*, m.content
from agent_runs r
left join messages m
  on m.tenant_id = r.tenant_id
 and m.conversation_id = r.conversation_id
 and m.id = r.assistant_message_id
where r.tenant_id = $1 and r.id = $2;
```

- 不存在或跨租户 → `ErrRunNotFound`。
- `tool_calls` 按 `sequence` 升序返回。
- 只读，不改状态。

## 5. Service 契约

```go
package service

type Store interface {
    StartRun(context.Context, store.StartRunParams) (store.Run, bool, error)
    FinishRun(context.Context, store.FinishRunParams) (store.Run, error)
    FailRun(context.Context, store.FailRunParams) (store.Run, error)
    GetRunResult(context.Context, string, string) (store.RunResult, error)
}

type Runner interface {
    Run(context.Context, string) (agent.Result, error)
}

type Service struct {
    store     Store
    runner    Runner
    model     string
    dbTimeout time.Duration
}

type ExecuteInput struct {
    TenantID       string
    ConversationID string
    RequestID      string
    IdempotencyKey string
    Question       string
}

type ExecuteResult struct {
    Run       store.Run
    Answer    string
    ToolCalls []store.ToolCall
    Replayed  bool
}

func (s *Service) Execute(ctx context.Context, in ExecuteInput) (ExecuteResult, error)
```

执行流程：

```text
1. StartRun
   created=false:
     running -> return RUN_IN_PROGRESS
     其他    -> GetRunResult -> 返回存储结果（Replayed=true，不调用模型）
2. result, err := runner.Run(ctx, question)
3. 成功:
     FinishRun(answer/summary/usage/tool_calls)
       FinishRun 失败 -> detached ctx 尽力 FailRun(INTERNAL_ERROR)，返回内部错误
     返回 ExecuteResult
4. 失败:
     classify(err, ctx) -> code/stage/op/kind
     detached ctx 上 FailRun(failed 或 canceled)
     返回 *Failure（含 RunID 与 Kind）
```

- `Execute` 只依赖 `context`，不依赖 `net/http`。
- `FinishRun` 失败不吞错：先尝试标记 failed，再把持久化错误返回。
- 分类失败（未知错误）默认 `agent_failed` / `AGENT_FAILED`。

## 6. HTTP 契约变化

### 6.1 请求

请求形态不变（第 3 阶段）：

```http
POST /conversations/conv_<uuid>/runs
Content-Type: application/json
Idempotency-Key: <1~128 可见 ASCII>

{"question":"..."}
```

### 6.2 成功响应

首次（201）与重放（200）共用结构：

```json
{
  "request_id": "req_current",
  "original_request_id": "req_original",
  "run_id": "run_...",
  "conversation_id": "conv_...",
  "user_message_id": "msg_...",
  "status": "succeeded",
  "model": "deepseek-chat",
  "created": true,
  "created_at": "...",
  "finished_at": "...",
  "answer": "……",
  "analysis_summary": "……",
  "usage": {"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150},
  "tool_calls": [
    {"tool_name": "get_current_time", "arguments": {"timezone":"Asia/Shanghai"}, "output": {"current_time":"..."}}
  ]
}
```

规则：

- `created` 表示本次是否真的新建；重放为 false。
- 重放使用存储的 answer/tool_calls/usage，不重新调用模型。
- 失败/取消的 Run：响应 `status=failed|canceled`，带 `error` 对象（code 与持久化一致），不含 answer 与 tool_calls。
- 响应不返回 Question、IdempotencyKey、Prompt、原始模型输出。

### 6.3 错误映射

| 场景 | HTTP | code |
| --- | --- | --- |
| 参数/路径/幂等键非法（沿用第 3 阶段） | 400/404/413/415 | 不变 |
| 会话不存在或跨 tenant | 404 | `CONVERSATION_NOT_FOUND` |
| 幂等键冲突 | 409 | `IDEMPOTENCY_CONFLICT` |
| 重放但 Run 仍在 running | 409 | `RUN_IN_PROGRESS` |
| 无模型配置 | 503 | `MODEL_NOT_CONFIGURED`（不建 Run） |
| 模型限流 | 429 | `LLM_RATE_LIMITED` |
| 模型/请求超时 | 504 | `REQUEST_TIMEOUT` |
| 其他 Agent 失败 | 502 | `AGENT_FAILED` |
| 持久化/内部错误 | 500 | `INTERNAL_ERROR` |
| 客户端取消 | 不写响应，日志 `status=0` | `REQUEST_CANCELED` |

失败响应带 `run_id`（Run 已落库时），便于后续查询。

### 6.4 日志

- `msg` 保持 `run request`；字段：`status`、`duration_ms`、`request_id`、`run_id`、`code`、`tool_call_count`。
- `run_id` 只在 Store 成功返回后写入；失败落库成功后也允许记录（它是真实 Run）。
- 不记录 Question、IdempotencyKey、answer、工具参数、DSN 或原始模型输出。

### 6.5 Handler 接线

- `HandlerConfig` 已含 `AgentRequestTimeout` / `PersistenceTimeout` / `RunModel`；runs 使用 `AgentRequestTimeout`。
- Handler 增加窄接口：

```go
type runExecutor interface {
    Execute(context.Context, service.ExecuteInput) (service.ExecuteResult, error)
}
```

- `NewHandler` 增加该依赖（第 4 个参数保持 `HandlerConfig`，避免继续膨胀为 6 个位置参数）：可在 `persistenceStore` 之外单独传入，或在 `HandlerConfig` 里带上 executor——**需要确认**（见 §12）。

## 7. 改动文件

| 文件 | 责任 |
| --- | --- |
| `internal/store/runs.go` | `Run` 收尾字段、`Usage`、`ToolCall`、`FinishRun`、`FailRun`、`GetRunResult`、新哨兵 |
| `internal/store/runs_test.go` | 无库参数校验、非法工具 JSON、状态校验 |
| `internal/store/runs_integration_test.go` | 收尾事务、状态迁移、工具顺序、token、回滚、跨租户、重放读取 |
| `internal/service/run.go` | `Service.Execute`、重放、失败落库、detached Context |
| `internal/service/classify.go` | `Failure`/`Kind` 与分类规则 |
| `internal/service/run_test.go` | Fake Store + Fake Runner：成功、重放、RUN_IN_PROGRESS、失败、取消、FinishRun 失败 |
| `internal/httpapi/runs.go` | 响应扩展、失败渲染、`run_id`、日志 |
| `internal/httpapi/runs_test.go` | Fake executor：201/200/409/429/502/504/503、重放、取消、日志 |
| `internal/httpapi/agent.go` | `classifyAgentError` 改为调用 `service.Classify`，行为不变 |
| `internal/httpapi/agent_test.go` | 仅确认既有断言通过 |
| `internal/httpapi/handler.go` | `runExecutor` 依赖与构造 |
| `internal/httpapi/handler_test.go`、`conversations_test.go` | 适配构造 |
| `internal/llm/client.go`、`client_test.go` | `usage` 解析、`Reply.Usage`、缺失场景 |
| `internal/agent/chain.go` | `Result.Usage` 汇总 |
| `internal/agent/*_test.go` | usage 汇总断言 |
| `cmd/server/main.go` | 构造 service、注入 executor |
| `README.md` | 执行语义、成功/失败/重放示例、running 限制更新 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 实际状态 |

不新增迁移文件；不修改 `internal/tool` 的工具契约、`internal/structuredoutput` 的解码规则、`.env.example` 与依赖。

## 8. 失败路径

| 场景 | 期望 |
| --- | --- |
| 无 LLM Key | 503，不建 Run |
| StartRun 各错误 | 沿用第 3 阶段映射 |
| 重放 succeeded | 200 + 存储 answer/tool_calls/usage，模型 0 次调用 |
| 重放 running | 409 RUN_IN_PROGRESS |
| 重放 failed/canceled | 200 + 存储 status，无 answer |
| Agent 失败 | Run=failed + 分类，502；无 assistant/工具 |
| 模型限流 | Run=failed + LLM_RATE_LIMITED，429 |
| 请求/模型超时 | Run=failed + REQUEST_TIMEOUT，504 |
| 客户端取消 | Run=canceled（detached），无响应，日志 status=0 |
| FinishRun 失败 | 尽力 FailRun(INTERNAL_ERROR)，500；Run 可能停留 running |
| FailRun 失败 | 记录日志，按原错误返回 |
| 工具参数非 object | Store ErrInvalidInput，整体回滚 |
| assistant 消息写入失败 | 整体回滚，Run 仍 running |

## 9. 测试范围

### 9.1 无数据库（确定性）

- Store：新增参数的非法值、工具 JSON 非 object、状态非法、Run 不存在的错误映射（nil pool 前置失败）。
- Service（Fake Store + Fake Runner）：
  - 成功：StartRun → Runner → FinishRun 的调用顺序与参数（answer/summary/usage/tool_calls）
  - 重放 succeeded：不调用 Runner，返回存储结果
  - 重放 running：返回 RUN_IN_PROGRESS
  - Agent 失败：FailRun 收到正确 code/stage/op
  - 取消：FailRun 使用未取消的 Context
  - FinishRun 失败：尝试 FailRun(INTERNAL_ERROR)，返回内部错误
- Classify 矩阵：取消、超时、限流、工具失败、解码失败、未知错误。
- llm：usage 解析、缺失 usage、非整数类型。
- HTTP（Fake executor）：201/200/409/429/502/503/504/500、重放、取消（无响应）、ID 失败、日志字段、旧 `/agent` 回归。

### 9.2 真实 PostgreSQL

1. FinishRun 成功：assistant 消息、succeeded、finished_at、token、tool_calls 顺序 1..n。
2. FinishRun 于非 running Run → ErrRunNotRunning；不存在 → ErrRunNotFound。
3. FinishRun 工具 JSON 非 object → ErrInvalidInput，整体回滚（Run 仍 running、无消息）。
4. assistant 消息 ID 冲突 → 回滚。
5. FailRun：failed/canceled + error 字段；无 assistant 消息。
6. GetRunResult：succeeded 返回 answer 与工具；failed 返回空 answer；跨租户 ErrRunNotFound。
7. 并发 FinishRun 同一 Run：只有一个成功，另一个 ErrRunNotRunning。
8. 收尾不改变 user 消息的 sequence。
9. 测试结束无残留 schema/锁。

### 9.3 真实服务验收

优先使用真实 LLM（有 Key 时）；无 Key 时使用本地 OpenAI 兼容的 Fake 上游（`LLM_BASE_URL` 指向本机）：

```text
1. 创建会话，POST runs（Idempotency-Key: week2-run-1）-> 201 succeeded，含 answer 与 usage
2. 重放同键同问题 -> 200 created=false，answer 完全一致，模型未被再次调用（Fake 上游计数）
3. 换问题同键 -> 409
4. 让 Fake 上游返回 500 -> 502，Run=failed，SQL 核对 error_code
5. 请求中 SIGINT 客户端 -> Run=canceled
6. SQL 核对 assistant 消息、tool_calls、token、finished_at
7. 重启服务后 SQL 仍能查到完整记录（查询 API 属第 5 阶段）
```

## 10. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 ./...
```

## 11. 实施顺序

1. `llm` usage 解析 + `agent.Result.Usage` + 测试。
2. Store：`FinishRun` / `FailRun` / `GetRunResult` + 无库测试。
3. 真实库集成测试（收尾、状态、工具顺序、token、回滚、重放读取）。
4. `service`：`Failure`/`Classify` + `Service.Execute` + Fake 测试。
5. `httpapi`：接入 executor、响应扩展、错误渲染、日志 + Fake 测试；`/agent` 改用共享分类。
6. `cmd/server` 接线；README 与状态。
7. 全量 test/race/vet/build/gofmt/diff + 真实库 + 真实服务验收（Fake 上游或真实 Key）。

## 12. 需要项目Owner确认的四件事

1. **同一端点执行**：`POST /runs` 同步执行并返回最终结果（201 succeeded / 200 重放 / 409 running），不新增 `/execute` 端点；接受第 3 阶段响应契约演进。
2. **超时预算**：runs 整请求改用 `AGENT_REQUEST_TIMEOUT`（6m），DB 操作仍用 `DATABASE_TIMEOUT`。
3. **Token 落库**：扩展 `llm.Client` 解析 usage，`agent.Result` 汇总，缺失时写 NULL。
4. **接线方式**：`NewHandler` 如何接收 executor——(a) 增加独立位置参数，或 (b) 放进 `HandlerConfig`（`HandlerConfig` 目前只有三个值，放进去会让「配置」含义变宽）。建议 (a) 并接受 5 个参数。
