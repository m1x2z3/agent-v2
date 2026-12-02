# 第 2 周第 4 阶段：Agent 同步执行与 Run 结果落库

- 状态：已审查通过
- 前置基线：第 2 周第 3 阶段已审查通过并提交（代码 `6a72d19`，文档 `916e43b`），已有 `POST /conversations/{id}/runs`、用户消息与 running Run 的事务创建、持久化幂等和冲突语义。
- 合并说明：吸收 DSH 方案的独立 `GetRunResult`、running 重放 409、无模型时建 Run 前 503、共享 Agent 错误分类及取消验收；不引入只有单一调用方的 Service 层，也不采用 FinishRun 失败后的自动二次收尾。
- 本阶段唯一主增量：**新创建的 Run 同步经过现有 Agent 执行，成功或失败结果真实写入 PostgreSQL；相同幂等请求只重放原 Run，不重复执行模型或工具。**

## 1. 目标与非目标

### 1.1 目标

1. 新创建的 Run 在当前 HTTP 请求内同步执行现有 `agent.Agent.Run`，不另建执行框架。
2. 成功时在一个事务内写入：
   - 一条 `assistant` 消息；
   - 0～6 条有序 `tool_calls`；
   - `analysis_summary`；
   - 汇总 Token（上游完整提供时）；
   - `status=succeeded` 与 `finished_at`。
3. Agent 执行失败时，将 running Run 收尾为 `failed`；当前客户端取消时收尾为 `canceled`，保存稳定错误 code/stage/op，不保存原始错误文本。
4. 成功收尾与失败收尾都只能作用于 running Run；并发或重复收尾不能插入重复 Assistant/工具记录。
5. 扩展第 3 阶段幂等重放：
   - 原 Run 已 succeeded/failed/canceled：通过独立 `GetRunResult` 返回数据库原结果；
   - 原 Run 仍 running：返回 409 `RUN_IN_PROGRESS`，不等待、不补执行；
   - 所有重放均不调用 Agent，不使用本次候选 Assistant ID 覆盖原结果。
6. 无模型配置时在 StartRun 之前返回 503，与 `/agent` 一致，不创建必然失败的 Run；无 Key 的历史结果查询留给第 5 阶段 GET API。
7. 从 OpenAI 兼容响应解析可选 `usage`，在一次成功 Agent Run 内汇总所有模型调用；任何一次缺少 usage 时，不伪装成完整总量，数据库 Token 保持 NULL。
8. `/agent` 与 runs 复用同一个 Agent 错误分类 helper；`/agent` 保留现有临时同步执行行为，不写会话、Run、Assistant 或 tool_calls。

### 1.2 非目标

本阶段不做：

- 异步 Worker、队列、Outbox、Inbox、租约、后台 goroutine 执行或任务恢复。
- 服务崩溃后的 running Run 自动接管、重跑或定时失败。
- GET/List Run、Message、Conversation 或 ToolCall HTTP API。
- SSE、流式模型输出、多供应商、模型重试、工具重试。
- 新表、新迁移、事件溯源、Checkpoint、复杂状态机框架或只有单一 HTTP 调用方的 RunService/通用错误包。
- 跨会话历史注入 Prompt；Agent 仍只接收本次 Question。
- 保存失败 Run 的“部分 Answer”或“已执行但尚未返回的部分工具轨迹”。当前 Eino Chain 出错不返回部分 Result，本阶段不为此重构 Chain。
- 修改 `/agent` 的请求/响应契约。
- 真实身份、客户端选择 tenant/model 或权限体系。

已知限制：进程崩溃或结果落库失败仍可能留下 running Run；本阶段只如实报告该边界，不用内存任务、重试循环或伪恢复掩盖它。完整重启查询演示属于第 5 阶段。

## 2. 总体执行与超时边界

### 2.1 不在数据库事务内调用模型

固定调用链：

```text
POST /conversations/{id}/runs
  -> 请求校验、生成当前 request ID
  -> agent == nil：503，不生成实体 ID、不调用 StartRun
  -> 生成候选 run/user message/assistant message ID
  -> StartRun（短事务）
       -> 新创建：user message + running Run，Commit
       -> 已存在：返回原 Run 基本快照，created=false
  -> created=false：
       -> running：409 RUN_IN_PROGRESS
       -> 已结束：GetRunResult，返回原完整结果，不调用 Agent
  -> created=true：
       -> Agent.Run（事务外，使用请求 Context）
       -> 成功：FinishRun（独立短事务）
       -> 失败：FailRun（独立短操作，failed/canceled）
  -> 返回创建结果或稳定错误
```

StartRun 提交后才允许调用 Agent。FinishRun 失败不能回滚已经提交的 user message/Run，也不能撤销已经发生的模型/只读工具调用。

### 2.2 HTTP 与 Store 超时

- `POST /conversations/{id}/runs` 从本阶段起使用 `AgentRequestTimeout` 作为“请求体读取 + StartRun + Agent 执行 + 收尾”的整请求预算，不再使用只有 10 秒量级的 PersistenceTimeout。
- StartRun、FinishRun、FailRun 各自继续使用 Store 的 `DATABASE_TIMEOUT` 作为单次数据库操作上限。
- `/conversations` 和 `/messages` 仍使用 PersistenceTimeout；`/agent` 仍使用 AgentRequestTimeout。
- Agent.Run 使用原请求 Context，客户端取消和整请求 deadline 必须能中断模型调用。
- Agent 已返回后，FinishRun/FailRun 使用 `context.WithoutCancel(requestCtx)`；Store 再添加自己的有界 Timeout：
  - 已计算出的成功结果尽量落库；
  - 原请求超时/取消后仍能写入 failed/canceled；
  - 收尾仍在当前 Handler 内同步等待，不启动脱离请求生命周期的 goroutine。
- 客户端取消仍不写虚构 HTTP 响应；是否成功写入 canceled 通过数据库和日志验证。

## 3. LLM 与 Agent 数据契约

### 3.1 LLM 可选 Usage

在 `internal/llm/client.go` 增加：

```go
type Usage struct {
    PromptTokens     int64
    CompletionTokens int64
    TotalTokens      int64
}

type Reply struct {
    Content string
    Model   string
    Usage   *Usage // 上游未提供 usage 时为 nil
}
```

解析规则：

1. 从 200 Chat Completions 响应的 `usage.prompt_tokens`、`completion_tokens`、`total_tokens` 读取；Usage 整体缺省为 nil，保持现有 Fake 和兼容上游可用。
2. 三个值都必须非负，且 `total_tokens == prompt_tokens + completion_tokens`；非法值按 `LLM_INVALID_RESPONSE` 处理。
3. 解析和错误文本不携带原始模型内容或响应正文。
4. 不因缺少 usage 拒绝有效 Answer；缺少计量与缺少答案是两类问题。

### 3.2 Agent 成功结果汇总

`agent.Result` 增加：

```go
type Result struct {
    Analysis  structuredoutput.TaskAnalysis
    Answer    structuredoutput.FinalAnswer
    ToolCalls []ToolCall
    Usage     *llm.Usage
}
```

- `runState` 持有本次 Run 私有的累计 Usage 和“目前所有模型响应都含 usage”标记。
- `callModel` 与 ToolLoopRuntime 的每次成功 Chat 都必须记录 Usage；两处使用同一个包内私有累计 helper，不能只统计分析和最终回答。
- 全部模型响应都有 usage 时，Result.Usage 返回三项总和；任意一次缺失时返回 nil。
- 累加必须检查 int64 溢出；异常按安全 Agent 失败处理，不能回绕成负数。
- 每次 Run 独立累计，Agent 可并发复用，不能把 Usage 放到 Agent/Runtime 的可变成员。
- 保持现有“失败 Run 不返回部分 Result”契约，本阶段不扩大为部分结果协议。

### 3.3 模型文本与 JSON 的可持久化边界

- TaskAnalysis.Summary 和 FinalAnswer.Answer 在 structuredoutput 语义校验中拒绝 NUL；非法 UTF-8 仍由严格解码边界处理。空值规则不变。
- Store 再次检查 Answer、AnalysisSummary、ToolName 和所有 text ID：合法 UTF-8、非空、无 NUL。
- Tool Arguments/Output 必须是有界、合法 UTF-8、单个 JSON object，拒绝重复 key；递归检查 object key 和字符串值不含 NUL，避免 PostgreSQL jsonb 在收尾事务中报编码错误。
- 不在 Store 错误中回显 Answer、Summary、Arguments 或 Output。

## 4. Store 核心契约

### 4.1 Run 与完整结果模型

```go
const (
    RunStatusRunning   RunStatus = "running"
    RunStatusSucceeded RunStatus = "succeeded"
    RunStatusFailed    RunStatus = "failed"
    RunStatusCanceled  RunStatus = "canceled"
)

type TokenUsage struct {
    PromptTokens     int64
    CompletionTokens int64
    TotalTokens      int64
}

type ToolCall struct {
    ID        string
    Sequence  int
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
}

type Run struct {
    ID                 string
    ConversationID     string
    UserMessageID      string
    AssistantMessageID string // 尚未成功时为空
    RequestID          string
    Status             RunStatus
    Model              string
    AnalysisSummary    string
    ErrorCode          string
    ErrorStage         string
    ErrorOp            string
    TokenUsage         *TokenUsage
    CreatedAt          time.Time
    FinishedAt         *time.Time
}

type RunResult struct {
    Run       Run
    Answer    string // JOIN assistant message 得出，不是 agent_runs 列
    ToolCalls []ToolCall
}

func (s *Store) GetRunResult(
    ctx context.Context,
    tenantID string,
    runID string,
) (RunResult, error)
```

- StartRun 保持第 3 阶段职责：创建、幂等比较并返回基本 Run，不在创建事务里加载答案和工具轨迹。
- created=false 且 Run 已结束时，HTTP 使用 `GetRunResult` 加载完整原结果；running 直接返回 `RUN_IN_PROGRESS`，不做额外查询。
- GetRunResult 按 tenant + Run ID 读取扩展标量字段，并 LEFT JOIN Assistant 消息；不存在或跨 tenant 返回 `ErrRunNotFound`。
- succeeded 时再按 `(tenant_id,run_id,sequence)` 查询工具；running/failed/canceled 不伪造 Answer 或工具记录。
- 没有工具时 ToolCalls 为 nil 或空切片，HTTP 统一输出 `[]`。
- Token 三列必须同时有值或同时为 NULL；发现异常的部分 NULL 数据返回安全错误，不拼出貌似完整的 Usage。
- 一旦读到 succeeded，其 Assistant/工具记录必须与终态同事务可见；成功结果不会覆盖 original request ID、Model 或 CreatedAt。
- GetRunResult 只读、不改状态，并复用 Store 单次操作 Timeout。

### 4.2 成功收尾

新增文件 `internal/store/run_completion.go`：

```go
type FinishToolCallParams struct {
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
}

type FinishRunParams struct {
    TenantID           string
    RunID              string
    AssistantMessageID string
    Answer             string
    AnalysisSummary    string
    ToolCalls          []FinishToolCallParams // 0～6，顺序即执行顺序
    TokenUsage         *TokenUsage            // nil 表示计量不完整
}

func (s *Store) FinishRun(
    ctx context.Context,
    params FinishRunParams,
) (Run, error)
```

固定事务：

```text
校验参数、检查调用方 Context、派生 Store Timeout
Begin
  -> SELECT status FROM agent_runs
       WHERE tenant_id=$1 AND id=$2
       FOR UPDATE
       -> 不存在：ErrRunNotFound
       -> 非 running：ErrRunNotRunning
  -> appendMessageTx(role=assistant, content=Answer)
       -> UPDATE/锁会话、分配 sequence、INSERT assistant
  -> 按切片顺序 INSERT tool_calls
       -> sequence = 1..n
       -> id = tool_1..tool_n（仅在 run 内唯一，无需新随机源）
  -> UPDATE agent_runs
       SET status='succeeded',
           assistant_message_id=$...,
           analysis_summary=$...,
           prompt_tokens/completion_tokens/total_tokens=$...,
           error_code/error_stage/error_op=NULL,
           finished_at=now()
Commit
```

- ToolCall ID 是 run 内确定性 ID，主键为 `(tenant_id,run_id,id)`，不会跨 Run 冲突。
- 任一 Assistant/工具/Run UPDATE 失败，整个收尾事务回滚；Run 保持 running，不能留下半条成功结果。
- ToolCalls 最大 6 条，普通循环 INSERT 即有明确上限，不为本阶段引入 Batch/Copy 框架。
- 返回提交后的 Run；GetRunResult 返回的 ToolCalls 和 RawMessage 做必要复制，不能与调用方或其他查询共享可变底层数组。

### 4.3 失败/取消收尾

```go
type FailRunParams struct {
    TenantID   string
    RunID      string
    Status     RunStatus // 只允许 failed 或 canceled
    ErrorCode  string
    ErrorStage string // 可为空
    ErrorOp    string // 可为空
}

func (s *Store) FailRun(
    ctx context.Context,
    params FailRunParams,
) (Run, error)
```

- 使用同一 running 行锁协议，再以原子 UPDATE 写入 status/error/finished_at。
- 非 running 返回 `ErrRunNotRunning`，不覆盖已有 succeeded/failed/canceled。
- 不写 Assistant 或 tool_calls，不写原始错误 message。
- ErrorCode 必须是非空、合法、长度有界的稳定内部分类；Stage/Op 可为空但也必须有界且不泄露输入。

新增哨兵：

```go
var ErrRunNotFound = errors.New("store: run not found")
var ErrRunNotRunning = errors.New("store: run is not running")
```

这两个错误在 HTTP 收尾路径属于内部编排/持久化失败，不直接暴露 Store 错误文本。

## 5. HTTP 编排与响应契约

### 5.1 Handler 接口与 ID

`persistenceStore` 扩展为当前真实需要的六个方法：

```go
type persistenceStore interface {
    CreateConversation(...)
    AppendMessage(...)
    StartRun(...)
    FinishRun(context.Context, store.FinishRunParams) (store.Run, error)
    FailRun(context.Context, store.FailRunParams) (store.Run, error)
    GetRunResult(context.Context, string, string) (store.RunResult, error)
}
```

- NewHandler 仍接收现有 `*agent.Agent`，不引入 RunService、Executor 注册表或通用依赖容器。
- 请求体验证后先检查 `h.agent`；nil 时返回 503 `MODEL_NOT_CONFIGURED`，不生成候选实体 ID、不调用 StartRun，也不读取或写入任何 Run。
- 仅在模型已配置时，于 StartRun 之前生成候选 `run_`、`msg_` 用户消息和 `msg_` Assistant ID；任何一个随机源失败都返回 500，且不调用 StartRun、不执行模型。
- Assistant 候选 ID 仅 created=true 且 Agent 成功时使用；终态重放完全忽略。
- tool_calls ID 由 Store 按 sequence 确定，不增加 HTTP 随机源。

`/agent` 与 runs 在 `httpapi` 内共用一个私有 Agent 错误分类 helper，集中产出 HTTP status、稳定 code、安全 message、Stage 和 Op；现有 `classifyAgentError` 可作为薄包装保留。该复用发生在当前包内，不新建 Service 或通用错误框架。

### 5.2 created=true 的执行结果

成功：

- HTTP 仍为 `201 Created`，`created=true`，但 `status` 现在是 `succeeded`。
- 返回 Answer、AnalysisSummary、AssistantMessageID、ToolCalls、TokenUsage（完整时）和 FinishedAt。
- 日志只在 StartRun 成功后记录持久化 Run ID，并记录成功工具数量；不记录 Answer、Summary、Arguments、Output。

Agent 失败：

1. 根据现有 `classifyAgentError` 得到当前请求的稳定 HTTP 分类。
2. 写入 FailRun：
   - 当前 Context canceled：`status=canceled`、`error_code=REQUEST_CANCELED`，HTTP 不写响应；
   - 请求或模型 timeout：`status=failed`、`error_code=REQUEST_TIMEOUT`，HTTP 504；
   - 429：`status=failed`、`error_code=LLM_RATE_LIMITED`，HTTP 429；
   - 其余 Agent/结构化输出/工具错误：`status=failed`、`error_code=AGENT_FAILED`，HTTP 502。
3. StageError 存在时只保存其稳定 Stage/Op；不得保存 `err.Error()`。
4. FailRun 成功后，错误响应包含当前 request ID 和原 Run ID，沿用统一 errorResponse。

无 LLM API Key：

- 在候选实体 ID 和 StartRun 之前返回 503 `MODEL_NOT_CONFIGURED`，与 `/agent` 一致。
- 不写 user message、Run、Assistant 或 tool_calls，也不调用 GetRunResult。
- 无 Key 时不再通过 POST runs 重放历史结果；该端点是执行入口，独立历史查询由第 5 阶段 GET API 承担。
- 这取代第 3 阶段“无 Key 新建后保持 running”的临时行为，避免制造必然无人执行的记录。

### 5.3 created=false 的重放结果

- 原 Run running：返回 `409 Conflict`、稳定 code `RUN_IN_PROGRESS`，错误响应包含当前 request ID 和原 Run ID；不调用 GetRunResult 或 Agent，不等待另一个请求，也不自行补执行。
- 原 Run succeeded/failed/canceled：调用 GetRunResult，随后返回 `200 OK`、`created=false`，不调用 Agent。
- succeeded：返回数据库原 Answer、AssistantMessageID、ToolCalls、TokenUsage、AnalysisSummary、FinishedAt。
- failed/canceled：返回该终态及安全 error_code/error_stage/error_op；这是新请求成功读取原 Run，不把旧执行故障重新映射成当前 HTTP 故障。
- 当前 `request_id` 与响应头始终更新；`original_request_id` 和原 CreatedAt 不变。
- Model 始终为原 Run Model，即使当前服务配置已改变。
- GetRunResult 的 ErrRunNotFound、超时或其他错误按安全持久化故障处理，不能退化为执行 Agent。

### 5.4 成功 Run 响应

在现有 runResponse 上做增量扩展：

```json
{
  "request_id": "req_current",
  "original_request_id": "req_original",
  "run_id": "run_original",
  "conversation_id": "conv_1",
  "user_message_id": "msg_user",
  "assistant_message_id": "msg_assistant",
  "status": "succeeded",
  "model": "deepseek-chat",
  "created": true,
  "answer": "最终回答",
  "analysis_summary": "任务摘要",
  "tool_calls": [
    {
      "tool_name": "get_current_time",
      "arguments": {"timezone": "UTC"},
      "output": {"timezone": "UTC", "time": "..."}
    }
  ],
  "token_usage": {
    "prompt_tokens": 120,
    "completion_tokens": 45,
    "total_tokens": 165
  },
  "created_at": "2026-12-08T11:00:00Z",
  "finished_at": "2026-12-08T11:00:03Z"
}
```

- `assistant_message_id`、Answer、Summary、FinishedAt、TokenUsage 在值不存在时省略。
- `tool_calls` 始终输出数组；没有工具为 `[]`。
- failed/canceled 快照增加可选 `error_code`、`error_stage`、`error_op`，不返回内部错误文本。
- 不返回答案以外的原始模型全文、Prompt、Question、Idempotency-Key、API Key 或数据库错误。

### 5.5 收尾持久化失败

新增稳定 HTTP code：`RUN_PERSISTENCE_FAILED`。

- FinishRun 失败：返回 500 `RUN_PERSISTENCE_FAILED`，不能返回未落库的伪 succeeded；Run 可能仍为 running。
- Agent 已失败但 FailRun 也失败：非取消请求返回 500 `RUN_PERSISTENCE_FAILED`，优先说明终态未能持久化；取消请求仍不写响应。
- 不在 FinishRun 失败后自动调用 FailRun：Commit 结果可能不确定，二次收尾可能误覆盖已成功事务。
- 不重试、不后台补偿；日志记录安全 code 和已有 Stage/Op，禁止记录 SQL、原始 PG/LLM 错误或结果内容。

## 6. 失败路径

1. 请求/Header/JSON 校验失败：沿用第 3 阶段结果，不写 Run、不执行 Agent。
2. 无模型配置：在候选 ID 和 StartRun 之前返回 503，数据库零写入。
3. 候选 ID 校验或随机源失败：返回 500，不写 Run、不执行 Agent。
4. StartRun 冲突/未找到/超时：沿用第 3 阶段映射，不调用 Agent。
5. created=false 且 running：409 RUN_IN_PROGRESS；已结束才调用 GetRunResult，任何状态都不执行 Agent。
6. Agent 429、timeout、其他错误：FailRun 后分别返回 429、504、502。
7. 当前客户端取消：尽力写 canceled，不写 HTTP 响应。
8. Agent 成功后 Assistant ID 已提前生成，不允许在执行后才因随机源失败浪费模型调用。
9. Answer/Summary/工具 JSON 编码边界非法：在 Agent 或 Store 前置校验失败，错误不携带原值。
10. FinishRun 任一 SQL 失败：Assistant、tool_calls、succeeded 更新整体回滚。
11. FailRun/FinishRun 目标不存在或已终态：返回哨兵，不覆盖原结果。
12. 两个 FinishRun 或 FinishRun/FailRun 并发：行锁保证只有一个 running→终态转换成功。
13. 收尾数据库超时：安全 500，不宣称成功；不自动重试。
14. GetRunResult 不存在、跨 tenant 或读取失败：安全错误，不重新执行。
15. 进程崩溃：可能留下 running；本阶段明确不恢复。
16. `/agent` 失败或成功：均不调用 StartRun/FinishRun/FailRun/GetRunResult。

## 7. 改动文件

### 7.1 LLM、Agent 与结构化输出

- `internal/llm/client.go`：Usage 解析与校验。
- `internal/llm/client_test.go`：Usage 成功、缺省和非法反例。
- `internal/agent/chain.go`：Result.Usage、runState 累计与成功结果。
- `internal/agent/tool_loop_runtime.go`：决策模型调用接入同一累计 helper。
- `internal/agent/chain_test.go`、`tool_loop_runtime_test.go`：多调用汇总、缺失、溢出和并发隔离。
- `internal/structuredoutput/types.go`、`decode_test.go`：Summary/Answer 的 NUL 边界。

### 7.2 Store

- `internal/store/runs.go`：Run 扩展标量只读模型、`GetRunResult` 与完整结果加载；StartRun 创建协议保持不变。
- `internal/store/run_completion.go`：FinishRun、FailRun、校验与终态事务。
- `internal/store/runs_test.go`：GetRunResult 参数、Context 和安全错误普通测试。
- `internal/store/run_completion_test.go`：无 pool 收尾参数、Context、JSON/Token 校验。
- `internal/store/runs_integration_test.go`：GetRunResult 成功/失败/跨 tenant 和原值保持。
- `internal/store/run_completion_integration_test.go`：真实事务、回滚、并发和双租户测试。

复用 `internal/store/conversations.go` 的私有 `appendMessageTx`，本阶段不修改其公开契约，不引入通用 WithTx。

### 7.3 HTTP 与文档

- `internal/httpapi/runs.go`：执行编排、完整结果重放、响应扩展、失败收尾和持久化错误。
- `internal/httpapi/runs_test.go`：执行/重放/取消/失败测试。
- `internal/httpapi/agent.go`：抽取包内共享 Agent 错误分类 helper，`/agent` 响应行为不变。
- `internal/httpapi/handler.go`：窄接口增加 FinishRun/FailRun/GetRunResult。
- `internal/httpapi/conversations_test.go`：确定性 Fake 扩展及必要共享构造调整。
- `internal/httpapi/agent_test.go`：只在共享分类、Usage 测试或共享 Fake 需要时调整，保持 `/agent` 原断言。
- `cmd/server/main.go`：只更新无 Key 日志和注释，使其同时描述 `/agent` 与新 runs 执行行为；生产依赖接线不变。
- `README.md`：同步执行、成功/失败落库、重放和 running 限制。
- `z_docs/plan/agent-v2-mainline-first-17-weeks.md`：只更新实际实现/审查状态。

不修改 Schema、迁移、配置解析、`.env.example`、go.mod/go.sum、Tool Executor 或 `/agent` DTO。若确需超出文件范围，先报告并等待确认。

## 8. 测试范围

### 8.1 LLM 与 Agent 普通测试

1. 有 usage 的 200 响应正确解析三个值；0 合法。
2. usage 缺省仍可返回 Content，Reply.Usage=nil。
3. 负数、total 不等于两项之和、字符串/小数等非整数类型返回 `LLM_INVALID_RESPONSE`，错误不含响应正文。
4. 无工具成功路径至少三次模型调用全部累计；含工具路径把每次决策也计入。
5. 任意一次 usage 缺失，Result.Usage=nil，不产生部分总和。
6. 多 Run 并发 Usage 不串值；Result/RawMessage 不共享可变状态。
7. 累加溢出安全失败；现有模型/工具失败仍不返回部分 Result。
8. Summary/Answer 的 NUL 反例；原严格 JSON 和工具上限测试全部保持。

### 8.2 Store 普通测试

- FinishRun/FailRun 的空/非法 tenant、Run/Message ID、Answer、Summary、ErrorCode。
- 非法 Status、负 Token、total 不一致、超过 6 个工具、非 object/重复 key/NUL/非法 UTF-8 JSON。
- 预取消 Context 在访问 pool 前返回对应错误。
- 错误不包含 Answer、Summary、工具数据或敏感标记。

### 8.3 真实 PostgreSQL 集成测试

至少覆盖：

1. StartRun 后 FinishRun：Assistant sequence=2、role=assistant、Answer 正确，Run succeeded、Summary、Token、finished_at 完整。
2. 两条工具记录按 sequence 1/2 保存，JSON object 内容一致；无工具时为零行。
3. FailRun failed 和 canceled：error_code/stage/op、finished_at 正确，无 Assistant/tool_calls。
4. GetRunResult succeeded：返回相同 Answer、Assistant ID、工具顺序、Token、Model、original request ID 和 FinishedAt。
5. GetRunResult failed/canceled/running：不伪造 Answer 或工具结果；不存在和跨 tenant 返回 ErrRunNotFound。
6. Assistant ID 重复导致整个 FinishRun 回滚，Run 仍 running，会话 updated_at 不残留。
7. 预置冲突 tool_2，使第二条工具 INSERT 失败：新 Assistant 和第一条工具一并回滚，Run 仍 running。
8. 不存在和跨 tenant Run：ErrRunNotFound，不写消息/工具。
9. 重复 FinishRun/FailRun：第二次 ErrRunNotRunning，原终态和结果不变。
10. 两个并发 FinishRun：一个成功，Assistant/工具各只出现一次。
11. FinishRun/FailRun 并发：只有一个终态获胜；失败方不能覆盖成功或写入额外消息。
12. 行锁等待超时和预取消不写结果；解锁后同一个 Store 可正常收尾。
13. 全部测试继续使用回环 DSN、唯一 schema，只删除本测试 schema；真实执行，Skip 不算通过。

### 8.4 HTTP 确定性测试

1. 新建成功：201、succeeded、created=true，Agent 被调用一次，FinishRun 收到原 Run/Assistant ID、Answer、Summary、工具和汇总 Token；调用顺序严格为 StartRun → Agent.Run → FinishRun。
2. succeeded 重放：先 StartRun、再 GetRunResult，200 返回 Store 原完整结果，Agent/FinishRun/FailRun 均为 0 次，当前 request ID 更新。
3. running 重放：409 RUN_IN_PROGRESS，响应含原 Run ID，GetRunResult 和 Agent 均不调用。
4. failed/canceled 重放：GetRunResult 后返回 200 原终态快照，Agent 不执行。
5. 无 Key：在 StartRun 之前返回 503，StartRun/GetRunResult/Agent/FinishRun/FailRun 全为 0 次，数据库零写入。
6. 429、模型 timeout、其他 Agent 错误：共享分类结果与 FailRun 参数一致，HTTP 分别 429/504/502，响应含原 Run ID；`/agent` 对同类错误的响应保持不变。
7. 当前客户端取消：FailRun 收到 canceled/REQUEST_CANCELED，响应为空；其 Context 不被原请求取消且有数据库 deadline。
8. FinishRun 失败：500 RUN_PERSISTENCE_FAILED，不输出伪成功 Answer，不自动调用 FailRun。
9. FailRun 失败：非取消请求 500，取消请求无响应；日志不泄露原始错误。
10. Assistant 候选 ID 生成失败：StartRun 和 Agent 均不调用。
11. GetRunResult 不存在、超时或其他错误：安全持久化错误，Agent 不执行。
12. 同 key 并发 HTTP 只有一个 created=true 执行方；running 重放方得到 409，不执行 Agent。
13. 既有严格 JSON、Header、路由、真实 TCP 未消费 body 测试保持。
14. `/agent` 全部原测试保持，StartRun/FinishRun/FailRun/GetRunResult 调用均为 0。

## 9. 真实服务验收

### 9.1 确定性完整链路

使用真实 `cmd/server`、真实 PostgreSQL 和本地可控 OpenAI 兼容 Fake 上游，依次返回：Analysis → 一次工具决策 → answer 决策 → FinalAnswer，每次带 usage。

验收：

1. 创建会话并 POST runs，得到 201/succeeded、Answer、Assistant ID、一条工具和完整 Token。
2. SQL 核对 user/assistant sequence=1/2、tool_calls sequence=1、analysis_summary、Token、finished_at。
3. 同 key 重放得到 200 和完全相同的原执行结果；Fake 上游调用数不增加。
4. 重启服务后再次重放仍为原结果，上游调用数仍不增加。
5. 使用阻塞上游让首个请求保持 running，同 key 第二个请求得到 409 RUN_IN_PROGRESS；第二个请求不触发上游调用，随后解除阻塞并确认首个请求成功收尾。
6. 构造 429，首次请求返回 429，数据库为 failed/LLM_RATE_LIMITED，无 Assistant/tool_calls；重放返回 200 的原 failed 快照且不调用上游。
7. 使用阻塞上游发起请求后断开真实客户端连接，等待 FailRun 完成，SQL 确认 canceled/REQUEST_CANCELED、finished_at 非空且无 Assistant/tool_calls。
8. 无 Key 请求返回 503，会话消息和 Run 数均不增加。
9. `/agent` 使用相同 Fake 上游仍按原契约返回，数据库 Run 数不增加。

### 9.2 真实模型验证

若环境提供真实 LLM_API_KEY，再单独执行一次真实模型成功请求并核对 SQL；该结果必须标注为真实模型验证。没有 Key 时明确写“未执行”，不能用本地 Fake 代替宣称。

## 10. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./internal/store

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 ./...
```

真实数据库、真实服务 Fake 上游和真实模型三类证据分别汇报；任何 Skip 或未执行项都不得写成通过。

## 11. 实施步骤

1. 为 LLM Reply 增加可选 Usage，完成解析和非法反例，不先改 HTTP。
2. 在 Agent runState 汇总成功模型调用 Usage，覆盖决策循环和并发隔离，保持失败 Result 契约。
3. 补 Summary/Answer 与工具 JSON 的 PostgreSQL 可持久化边界。
4. 实现独立 GetRunResult 和 RunResult，使 succeeded/failed/canceled 完整结果可读取，同时保持 StartRun 创建协议不变。
5. 实现 FinishRun/FailRun 及真实事务、回滚、并发测试，先证明 Store 终态协议正确。
6. 整理 httpapi 包内共享 Agent 错误分类，扩展 HTTP Fake 和 persistenceStore，接入 created=true 的 Agent 执行与两种收尾。
7. 接入终态 GetRunResult 重放、running 409、无 Key 建 Run 前 503、取消收尾和 RUN_PERSISTENCE_FAILED。
8. 跑普通测试、race、vet、build 和真实 PostgreSQL 全量测试，修复回归。
9. 用真实服务 + 可控上游完成 SQL、重放、running 并发、真实断连取消和重启验收；有条件时另做真实模型验证。
10. 更新 README 和实际状态，提交实现模型交付，等待本会话审查。

方案完成，停等用户确认；不自动开始实现，也不进入第 5 阶段。
