# 第 2 周第 3 阶段：Run 创建、事务与幂等

- 阶段日期：第 2 周（2026-12-08～2026-12-14）的第 3 个子阶段。
- 前置状态：第 2 周第 2 阶段已提交 `e70c022`（会话/消息持久化 + 两个写接口）。
- 上游依据：主计划第 2 周交付物「创建 Run、查询 Run 的 API」「事务保证消息和 Run 不会只保存一半」「创建 Run 支持基本幂等键和唯一约束」「保存模型、工具、状态、错误分类、Token 和必要摘要」。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。
- 本阶段状态：方案已拟，待项目Owner确认。

## 1. 阶段目标

新增一个**会真正执行 Agent 并把结果落库**的写入口，让「提问 → 模型/工具 → 回答」这条链路第一次进入数据库：

```text
POST /conversations/{conversation_id}/runs
  -> 事务 1：追加 user 消息 + 插入 running Run（幂等）
  -> 执行 Agent（模型 + 只读工具，可能持续数分钟）
  -> 事务 2：写 assistant 消息 + Run=succeeded + token + tool_calls
             或 Run=failed/canceled + 错误分类
  -> 返回 answer / tool_calls / run_id；重放请求返回已存结果
```

完成标准：

1. 一次请求内 user 消息与 Run 同生共死；Agent 执行期间**不持有数据库事务**。
2. 同一幂等键重放：不重复写消息、不重复调用模型，返回第一次的 Run 与结果。
3. 成功 Run 落库：assistant 消息、`analysis_summary`、三个 token 字段、按顺序的 `tool_calls`。
4. 失败/取消 Run 落库：`status` + `finished_at` + `error_code/stage/op`，不留半条 assistant 消息。
5. 数据库里的 Run 行满足第 1 阶段全部 CHECK 约束（状态与 finished_at/error_code/assistant 的对应关系）。
6. 重启服务后数据仍在（本阶段用 SQL 验证，查询 API 属于第 4 阶段）。

## 2. 非目标

本阶段不做：

- GET 查询 API（会话详情、消息列表、Run 列表/详情属于第 4 阶段）。
- 流式/SSE、异步 Worker、队列、Outbox、重试调度。
- 真实身份与租户切换（继续固定 `local`）。
- 失败 Run 的部分工具轨迹（schema 注释约定：`tool_calls` 只记录成功 Run）。
- 修改第 1 阶段迁移或新增表/列；本阶段不需要 schema 变更。
- 修改 `/agent` 的对外契约（无状态入口保持原行为）。
- 上下文裁剪、多轮记忆、Prompt 版本管理。

## 3. 核心决策（需要项目Owner确认）

### 3.1 路由与请求形态

```http
POST /conversations/{conversation_id}/runs
Content-Type: application/json
Idempotency-Key: <可选，1~200 可见 ASCII>

{"content":"帮我排查最近的构建失败"}
```

- 一次请求即完成「追加 user 消息 + 建 Run」，避免客户端两步调用之间出现「消息已写但 Run 没建」的空窗。
- `content` 规则与现有消息接口一致：必填、去空白非空、≤4000 runes、合法 UTF-8、无 NUL。
- 客户端不能指定 `role`、`model`、`run_id`、`user_message_id`、`tenant_id`、`status`。
- `model` 取配置里的 `LLM_MODEL`（由 `cmd/server` 注入 service，不从请求读取）。

### 3.2 幂等语义

- 幂等键来源：`Idempotency-Key` 请求头；去空白后 1~200 字节、可见 ASCII（0x21~0x7E），否则 400。
- 未提供时：服务端生成 `idem_<uuid>`，**不提供重放保护**（文档写明）。
- 首次请求：事务内检查 `(tenant_id, idempotency_key)`；不存在则写入。
- 重放请求（键已存在）：
  - 已结束（`succeeded` / `failed` / `canceled`）→ **200**，返回存储的 answer / tool_calls / 状态，不调用模型。
  - 仍在 `running` → **409 `RUN_IN_PROGRESS`**，提示稍后重试。
- 并发同键：唯一约束兜底；插入冲突时回滚并按「重放」路径重新读取，返回同一条 Run。
- `request_id` 唯一约束：不同键但相同 request ID 属于服务器内部异常 → 500 `INTERNAL_ERROR`，不覆盖旧记录。

### 3.3 引入服务层（`internal/service`）

Run 生命周期是真正的业务编排，不再适合放在 HTTP handler：

```text
httpapi（传输）
  -> service.RunService.Execute
       -> store.StartRun / FinishRun / FailRun / GetRunResult
       -> agent.Run
```

- 理由：两阶段事务、幂等重放、取消后的「脱离 Context 的失败落库」都是业务规则；放在 HTTP 层会让 handler 无法脱离 HTTP 测试。
- `service` 依赖 `*store.Store` 与一个窄 `Runner` 接口（`Run(ctx, question) (agent.Result, error)`），便于用 Fake Runner 做确定性测试。
- 不引入通用 UnitOfWork、事件总线或 Repository 接口层。

### 3.4 取消与超时的落库

- Agent 执行期间客户端断开：**不写 HTTP 响应**，`FailRun(status=canceled, error_code=REQUEST_CANCELED)`。
- 请求预算耗尽（`AGENT_REQUEST_TIMEOUT`）：`FailRun(status=failed, error_code=REQUEST_TIMEOUT)`，HTTP 504。
- 这两条落库必须使用**脱离请求 Context 的短超时 Context**（`context.WithoutCancel` + `DATABASE_TIMEOUT`），否则取消后写不进去。
- 失败落库本身失败：记录错误日志，仍按原错误返回；Run 可能停留在 `running`，属于已知限制（后续阶段加恢复）。

### 3.5 Token 使用量

当前 `llm.Client` 明确不解析 `usage`（第 1 阶段注释：出现真实消费方再加）。本阶段按主计划要求落库 Token，因此：

- `llm.Client` 解析响应里的 `usage.prompt_tokens/completion_tokens/total_tokens`，缺失时视为 0 并标记 `UsagePresent=false`。
- `agent.Result` 增加 `Usage`，汇总一次 Run 内全部模型调用的 token。
- `FinishRun` / `FailRun` 写入三个 token 字段；上游未返回 usage 时写 NULL，不写 0。

### 3.6 错误分类复用

`/agent` 现在有一套 `classifyAgentError`。本阶段把它抽成包内可复用的分类结果（`Kind` + `Code` + `Stage` + `Op`），供两处使用：

- `httpapi` 的无状态 `/agent`：Kind → HTTP 状态（行为不变）
- `service` 的 Run 落库：Kind → `status` + `error_code/stage/op`

不新增 `internal/runerr` 公共包，避免为两个使用方造第三个抽象；先放在 `internal/service`，`httpapi` 调用它（依赖方向 `httpapi -> service -> store/agent`）。若审查认为跨层不合适，可改为 `internal/agent` 下的导出函数。

## 4. Store API 契约

新增 `internal/store/runs.go`：

```go
type Usage struct {
    PromptTokens     *int64
    CompletionTokens *int64
    TotalTokens      *int64
}

type Run struct {
    ID                 string
    ConversationID     string
    UserMessageID      string
    AssistantMessageID *string
    RequestID          string
    IdempotencyKey     string
    Status             string // running | succeeded | failed | canceled
    Model              string
    AnalysisSummary    *string
    ErrorCode          *string
    ErrorStage         *string
    ErrorOp            *string
    Usage              Usage
    CreatedAt          time.Time
    FinishedAt         *time.Time
}

type ToolCall struct {
    ID        string
    RunID     string
    Sequence  int
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
    CreatedAt time.Time
}

type RunResult struct {
    Run       Run
    Answer    string      // assistant 消息内容；失败/运行中为空
    ToolCalls []ToolCall
}

type StartRunParams struct {
    TenantID       string
    RunID          string
    UserMessageID  string
    ConversationID string
    RequestID      string
    IdempotencyKey string
    Model          string
    Question       string
}

type FinishRunParams struct {
    TenantID        string
    RunID           string
    Answer          string
    AnalysisSummary *string
    Usage           Usage
    ToolCalls       []ToolCallParams
}

type ToolCallParams struct {
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
}

type FailRunParams struct {
    TenantID        string
    RunID           string
    Status          string // failed | canceled
    ErrorCode       string
    ErrorStage      string
    ErrorOp         string
    AnalysisSummary *string
    Usage           Usage
}
```

方法：

```go
func (s *Store) StartRun(ctx context.Context, params StartRunParams) (Run, bool, error)
func (s *Store) FinishRun(ctx context.Context, params FinishRunParams) (Run, error)
func (s *Store) FailRun(ctx context.Context, params FailRunParams) (Run, error)
func (s *Store) GetRunResult(ctx context.Context, tenantID, runID string) (RunResult, error)
```

### 4.1 StartRun 事务

```text
Begin
  -> SELECT ... FROM agent_runs
       WHERE tenant_id = $1 AND idempotency_key = $2
       命中：直接返回 (run, false, nil)，回滚空事务
  -> UPDATE conversations SET updated_at = now()
       WHERE tenant_id = $1 AND id = $2
       RETURNING id                        -- 存在性 + 会话行锁
  -> MAX(sequence)+1 + INSERT user 消息（复用第 2 阶段的分配逻辑）
  -> INSERT agent_runs(status='running', ...)
Commit
```

- 会话不存在 → `ErrConversationNotFound`（HTTP 404）。
- 幂等键并发插入冲突（23505）→ 回滚，重新按幂等键查询；查到则返回 `(run, false, nil)`。
- `request_id` 冲突（23505 且不是幂等键）→ `ErrConflict`。

### 4.2 FinishRun 事务

```text
Begin
  -> SELECT ... FROM agent_runs WHERE tenant_id=$1 AND id=$2 FOR UPDATE
       不存在 -> ErrRunNotFound
       status != 'running' -> ErrRunNotRunning
  -> 锁会话行（同 AppendMessage）并分配 assistant 消息 sequence
  -> INSERT assistant 消息
  -> UPDATE agent_runs SET status='succeeded', assistant_message_id=...,
       finished_at=now(), analysis_summary=..., *_tokens=...
  -> INSERT tool_calls（sequence 1..n）
Commit
```

- 工具参数/输出必须是 JSON object：Store 内先校验（`ErrInvalidInput`），DB CHECK 兜底。
- `tool_name` 去空白非空；单次 Run 最多 6 条（与模型预算一致，但 Store 不硬编码上限，只校验非空与 object）。
- 任一步失败整体回滚，Run 仍为 `running`、无 assistant 消息、无工具记录。

### 4.3 FailRun 事务

```text
Begin
  -> SELECT ... FOR UPDATE（同上检查）
  -> UPDATE agent_runs SET status=$status, finished_at=now(),
       error_code/stage/op, analysis_summary, *_tokens
Commit
```

- `status` 只接受 `failed` / `canceled`。
- 已结束的 Run 不能再改 → `ErrRunNotRunning`。
- 不写 assistant 消息、不写工具记录。

### 4.4 GetRunResult

- 按 `(tenant_id, id)` 读取 Run；不存在或跨租户 → `ErrRunNotFound`。
- `answer` 来自 assistant 消息（若有）；`tool_calls` 按 `sequence` 升序。
- 只读视图，不改状态。

## 5. Service 契约

```go
package service

type Runner interface {
    Run(ctx context.Context, question string) (agent.Result, error)
}

type Store interface {
    StartRun(context.Context, store.StartRunParams) (store.Run, bool, error)
    FinishRun(context.Context, store.FinishRunParams) (store.Run, error)
    FailRun(context.Context, store.FailRunParams) (store.Run, error)
    GetRunResult(context.Context, string, string) (store.RunResult, error)
}

type RunService struct {
    store     Store
    runner    Runner
    model     string
    dbTimeout time.Duration // 用于失败落库的 detached Context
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

func (s *RunService) Execute(ctx context.Context, in ExecuteInput) (ExecuteResult, error)
```

执行流程：

```text
1. StartRun
   重放（created=false）:
     status == running      -> return RUN_IN_PROGRESS（HTTP 409）
     status != running      -> GetRunResult -> 返回存储结果（Replayed=true）
2. agent.Run(ctx, question)
3. 成功:
     FinishRun（answer/usage/summary/tool_calls）
       FinishRun 失败 -> 用 detached ctx 尽力 FailRun(INTERNAL_ERROR)；返回持久化错误
     返回 ExecuteResult（Replayed=false）
4. 失败:
     classify(err) -> code/stage/op
     detached ctx 上 FailRun(status=failed 或 canceled)
     返回分类错误 + 已持久化的 Run（HTTP 用它填 run_id）
```

- `Execute` 不依赖 HTTP 类型；错误分类结果以 `Kind`/`Code`/`Message` 表达。
- `FinishRun` 失败时**不吞错**：先尝试标记 failed，再把持久化错误返回给 HTTP（500）。

## 6. HTTP 契约

### 6.1 请求

```http
POST /conversations/conv_<uuid>/runs
Content-Type: application/json
Idempotency-Key: order-2026-12-08-001   (可选)

{"content":"帮我排查最近的构建失败"}
```

- 路径：`/conversations/<id>/runs`，恰好两段；空 ID、额外段、尾斜杠、非法 UTF-8/NUL → 404。
- 请求体：16 KiB、合法 UTF-8、单 JSON object、精确字段 `content`、string、去空白非空、≤4000 runes、无 NUL。
- 头：`Idempotency-Key` 可选，1~200 可见 ASCII；非法 → 400。

### 6.2 响应

成功（首次 201，重放 200）：

```json
{
  "request_id": "req_...",
  "run_id": "run_...",
  "conversation_id": "conv_...",
  "status": "succeeded",
  "answer": "...",
  "tool_calls": [{"tool_name":"get_current_time","arguments":{"timezone":"Asia/Shanghai"},"output":{...}}],
  "created_at": "...",
  "finished_at": "..."
}
```

失败（Run 已落库，响应带 `run_id` 便于后续查询）：

| 场景 | HTTP | code |
| --- | --- | --- |
| 幂等键重放但 Run 仍在执行 | 409 | `RUN_IN_PROGRESS` |
| 会话不存在/跨租户 | 404 | `CONVERSATION_NOT_FOUND` |
| 模型限流 | 429 | `LLM_RATE_LIMITED` |
| 模型超时/请求超时 | 504 | `REQUEST_TIMEOUT` |
| 其他 Agent 失败 | 502 | `AGENT_FAILED` |
| 模型未配置 | 503 | `MODEL_NOT_CONFIGURED`（与 /agent 一致） |
| 持久化失败 | 500 | `INTERNAL_ERROR` |
| 客户端取消 | 不写响应，日志 `status=0` | `REQUEST_CANCELED` |

错误体沿用现有 `errorResponse`（含 `request_id`、可在有 run 时带 `run_id`）。

### 6.3 超时与请求收尾

- 整请求预算复用 `AGENT_REQUEST_TIMEOUT`（默认 6m）；`Store` 的单次操作仍受 `DATABASE_TIMEOUT` 约束。
- 沿用 `beginJSONRequest`：request ID、405/415、连接读 deadline、`closeUnreadBody`、结束日志。
- 结束日志字段：`status`、`duration_ms`、`request_id`、`run_id`、`code`、`tool_call_count`；不含 question/answer/工具参数。
- Handler 构造函数改为接收依赖结构（避免参数继续膨胀）：

```go
type Deps struct {
    Agent              *agent.Agent
    Conversations      conversationStore
    Runs               runExecutor
    Logger             *slog.Logger
    AgentRequestTimeout time.Duration
    PersistenceTimeout  time.Duration
}
func NewHandler(deps Deps) (*Handler, error)
```

## 7. 改动文件

| 文件 | 责任 |
| --- | --- |
| `internal/store/runs.go` | Run/ToolCall/RunResult 类型、StartRun/FinishRun/FailRun/GetRunResult、错误哨兵 |
| `internal/store/runs_test.go` | 无库参数与 Context 前置失败、非法工具 JSON |
| `internal/store/runs_integration_test.go` | 真实库：幂等重放、并发同键、状态迁移、回滚、工具顺序、token、跨租户 |
| `internal/store/conversations.go` | 抽出内部 `appendMessageTx` 供 StartRun/FinishRun 复用（不改外部行为） |
| `internal/service/run.go` | RunService.Execute、重放、失败落库、执行流程 |
| `internal/service/classify.go` | 错误分类（Kind/Code/Stage/Op），供 service 与 httpapi 共用 |
| `internal/service/run_test.go` | Fake Store + Fake Runner：成功、重放、409、失败、取消、FinishRun 失败 |
| `internal/service/classify_test.go` | 分类矩阵：取消/超时/限流/工具失败/未知 |
| `internal/httpapi/runs.go` | 路由、DTO、幂等头解析、错误映射、日志 |
| `internal/httpapi/runs_test.go` | Fake service 的 HTTP 用例 + 真实 TCP 未消费 body |
| `internal/httpapi/handler.go` | `runExecutor` 窄接口、Deps、路由 |
| `internal/httpapi/agent.go` | 改用共享分类；`/agent` 行为不变 |
| `internal/httpapi/agent_test.go`、`handler_test.go`、`conversations_test.go` | 适配 Deps |
| `internal/agent/chain.go` | `Result.Usage` 汇总 |
| `internal/llm/client.go`、`client_test.go` | 解析 usage；缺失时不伪造 0 |
| `internal/llm/*_test.go` | Fake 上游返回 usage 的断言 |
| `cmd/server/main.go` | 构造 RunService；Deps 注入 |
| `README.md` | 新接口、幂等语义、失败落库、验证命令、已知限制 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 实际阶段状态 |

不新增迁移文件；不修改 `internal/tool`、`internal/structuredoutput`、`internal/jsonstrict`。

## 8. 失败路径

| 场景 | 期望 |
| --- | --- |
| 会话不存在/跨租户 | 404，不写消息与 Run |
| 同一幂等键重放（已结束） | 200 + 存储结果，模型调用 0 次 |
| 同一幂等键重放（running） | 409 RUN_IN_PROGRESS，不重复执行 |
| 并发同键 | 唯一约束兜底，只有一条 Run，一方重放 |
| 不同键同 request_id | 500，不覆盖旧记录 |
| Agent 失败 | Run=failed + error 分类，502；无 assistant 消息 |
| Agent 超时 | Run=failed + REQUEST_TIMEOUT，504 |
| 客户端取消 | Run=canceled（detached ctx 落库），不写响应，日志 status=0 |
| 模型未配置 | 503，不写 Run（先检查再 StartRun） |
| FinishRun 失败 | 尽力 FailRun(INTERNAL_ERROR)，返回 500 |
| 失败落库也失败 | 记录日志，Run 可能停留 running（已知限制） |
| 工具参数/输出非 object | 400（Store 校验），整体回滚 |
| 请求体非法（NUL/UTF-8/超长/未知字段） | 400/413/415，Store 调用 0 次 |

## 9. 测试范围

### 9.1 无数据库（确定性）

- Store：空参数、非法 UTF-8/NUL、非法 status、工具 JSON 非 object、Run 不存在时的错误映射（nil pool 前置失败）。
- Service（Fake Store + Fake Runner）：
  - 首次执行：StartRun → Run → FinishRun 调用顺序与参数
  - 重放已结束：不调用 Runner，返回存储结果
  - 重放 running：返回 409 语义错误
  - Agent 失败：FailRun 收到正确 code/stage/op
  - 取消：FailRun 使用 detached Context（断言 ctx 未被取消）
  - FinishRun 失败：尝试 FailRun，返回持久化错误
- Classify：取消/超时/限流/工具失败/未知 的矩阵
- llm：usage 解析与缺失场景
- HTTP（Fake service）：201/200/409/404/400/413/415/429/502/504/500、幂等头校验、ID 失败、取消、日志、真实 TCP 未消费 body

### 9.2 真实 PostgreSQL（唯一 schema）

1. StartRun 首次：user 消息 + running Run，会话 `updated_at` 更新。
2. 同键重放：返回同一条 Run、消息数不变、`request_id` 不覆盖。
3. 并发同键（两 goroutine）：只有一条 Run；都返回同一 ID。
4. FinishRun：assistant 消息、succeeded、finished_at、token、tool_calls 顺序 1..n。
5. FinishRun 于已结束 Run → ErrRunNotRunning。
6. FailRun → failed + error 字段；无 assistant 消息。
7. 工具 JSON 非 object → ErrInvalidInput，整体回滚（Run 仍 running）。
8. 跨租户 GetRunResult → ErrRunNotFound。
9. 不同键同 request_id → ErrConflict。
10. 取消后 detached FailRun 成功写入 canceled。
11. 测试结束无残留 schema/锁。

### 9.3 真实服务验收

- 有 Key：`POST /conversations` → `POST .../runs` → 201 succeeded，psql 核对 assistant 消息、token、tool_calls（若问题触发工具）。
- 同键重放：第二次 200，模型不重复调用（日志/耗时佐证）。
- 不同键：产生第二条 Run 与消息。
- 无 Key：503 MODEL_NOT_CONFIGURED，不写 Run。
- 重启后 SQL 查询 Run 与消息仍在。
- 客户端取消（curl 中途 Ctrl-C）：Run=canceled，无 500 日志。

## 10. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
git diff --check

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./internal/store
```

## 11. 实施顺序

1. `llm` 解析 usage + `agent.Result.Usage` + 测试。
2. `store/runs.go`：类型、StartRun（幂等）、FinishRun、FailRun、GetRunResult + 无库测试。
3. 真实库集成测试（幂等、并发、回滚、工具顺序、token、跨租户）。
4. `service`：分类 + RunService + Fake 测试。
5. `httpapi`：Deps 重构、runs 路由、DTO、头解析、错误映射 + Fake/TCP 测试。
6. `cmd/server` 注入；README 与状态。
7. 全量 + race + 真实库 + 真实服务验收（含重放与取消）。

## 12. 验收标准

- POST .../runs 首次 201、重放 200、running 重放 409。
- user 消息与 Run 同一事务；assistant 消息与工具记录同一事务。
- 失败/取消 Run 均有状态与错误分类，且满足数据库 CHECK。
- Token 来自模型 usage；缺失写 NULL。
- 幂等重放不调用模型、不重复写消息。
- 原有 `/agent`、`/health`、两个会话写接口行为不变。
- 无数据库时普通测试全绿；真实用例实际执行（Skip 需明确报告）。
- 不新增迁移、不引入新框架、不改 `/agent` 契约。

## 13. 需要项目Owner确认的四件事

1. **路由形态**：`POST /conversations/{id}/runs` + body `{"content":...}`（一次请求完成「消息 + Run」）；不采用「先发消息、再引用 message_id 建 Run」的两步式。
2. **幂等头**：`Idempotency-Key` 可选；缺省时服务端生成随机键（无重放保护）；running 重放返回 409。
3. **引入 `internal/service`**：RunService 负责编排、幂等、失败落库；HTTP 只做传输。错误分类先放 `internal/service`，由 httpapi 复用。
4. **Token 落库**：本阶段扩展 `llm.Client` 解析 usage；上游缺失时写 NULL。
