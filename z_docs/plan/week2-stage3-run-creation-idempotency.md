# 第 2 周第 3 阶段：Run 创建、事务与幂等

- 状态：已实现、审查通过并提交（`6a72d19`）
- 前置基线：第 2 周第 2 阶段已提交并复审通过（代码 `e70c022`），已有会话/用户消息写接口、事务序号和双租户隔离。
- 合并说明：吸收 DSH 方案的可见 ASCII 幂等键、唯一冲突后有界重查和小型 HandlerConfig；重查仍必须比较会话/问题，不吸收其提前实现 Agent 执行与 Run 收尾的范围。
- 本阶段只创建 `running` Run，不执行 Agent，不写 Assistant 消息、工具记录或 Run 结束状态。

## 1. 目标与非目标

### 1.1 目标

新增一个真实 HTTP 入口：

```text
POST /conversations/{conversation_id}/runs
Idempotency-Key: <客户端生成的 opaque key>

{"question":"..."}
```

完成以下最小闭环：

1. 一个事务内写入 `user` 消息和 `running` Run，任一步失败都不留下半条数据。
2. 使用现有 `(tenant_id, idempotency_key)` 唯一约束支持持久化幂等。
3. 同租户、同幂等键、同会话、同规范化问题：返回原 Run 和原用户消息，不新增记录，不覆盖原 request ID。
4. 同幂等键但换会话或换问题：明确返回冲突，不能静默把旧 Run 当成新请求结果。
5. 同会话并发不同键：消息 sequence 连续；同键并发：只有一个 Run 和一条用户消息。
6. Run 使用服务端配置的模型名，客户端不能指定 tenant、Run/Message ID、request ID、状态或模型。
7. 重启服务后，相同幂等请求仍能返回原 Run。
8. `/agent` 保持现有临时执行行为，本阶段不让它写入 Run。

### 1.2 非目标

本阶段不做：

- Agent/LLM/Tool 调用，不根据 Run 自动执行问题。
- `FinishRun`、`FailRun`、Assistant 消息、ToolCall、Token 或分析摘要写入。
- `succeeded`、`failed`、`canceled` 状态迁移或恢复已存在的 running Run。
- Get/List Run、消息或会话查询 API。
- 新表、新迁移、请求指纹列、Outbox、事件、Worker、租约或重试队列。
- 可客户端选择的 tenant/model，真实身份或权限体系。
- 通用 Tx/UnitOfWork、公共 DB interface、ORM 或全量 Run Repository。
- 修改 `/agent` 的请求/响应契约。

已知限制：本阶段创建的 Run 会保持 `running`，因为执行与收尾属于第 4 阶段；这不是已完成的异步任务系统，也不宣称服务重启后会自动执行。

## 2. Store 核心契约

在 `internal/store/runs.go` 增加当前需要的最小类型：

```go
type RunStatus string

const RunStatusRunning RunStatus = "running"

type StartRunParams struct {
    TenantID       string
    ConversationID string
    RunID          string
    UserMessageID  string
    RequestID      string
    IdempotencyKey string
    Model          string
    Question       string
}

type Run struct {
    ID             string
    ConversationID string
    UserMessageID  string
    RequestID      string // 最初创建 Run 的 request ID
    Status         RunStatus
    Model          string
    CreatedAt      time.Time
}

func (s *Store) StartRun(
    ctx context.Context,
    params StartRunParams,
) (run Run, created bool, err error)
```

新增哨兵：

```go
var ErrIdempotencyConflict = errors.New("store: idempotency key conflict")
```

### 2.1 参数规则

1. Tenant、Conversation/Run/UserMessage/Request ID、Model 去空白后非空，并通过现有 Store `validText` 检查。
2. Question 使用与 `/agent` 一致的规范化：`strings.TrimSpace` 后非空，最多 4000 runes 由 HTTP 校验；Store 仍检查非空、合法 UTF-8 和 NUL。
3. IdempotencyKey 去空白后长度为 1～128 **字节**，且每个字节必须是可见 ASCII（`0x21`～`0x7e`）。内部空格、控制字符、NUL 和非 ASCII 一律拒绝，避免 Unicode 规范化和 Header 编码差异破坏幂等语义。
4. Store 不生成随机 ID、不读取固定 tenant、不读取 LLM 配置；这些值由可信调用方显式传入。
5. RunID/UserMessageID 是本次尝试的候选 ID。幂等重放时忽略候选 ID，返回数据库中的原 ID。
6. Model 只属于新 Run 的服务端执行配置，不属于客户端幂等请求指纹：
   - 同键、同会话、同问题重试时，即使进程后来配置了不同 Model，也返回原 Run 和原 Model。
   - 不覆盖原 Model，不用新配置制造幂等冲突。
7. 每次 StartRun 使用 `context.WithTimeout(ctx, s.timeout)`；参数校验后、访问 pool 前先检查调用方 Context。
8. 错误继续不携带 SQL、Question、IdempotencyKey、DSN 或原始 PostgreSQL 错误。

### 2.2 返回语义

- `created=true`：本事务新插入了一条用户消息和一个 running Run。
- `created=false`：找到完全匹配的已有 Run，返回原记录，未插入任何新行。
- `ErrIdempotencyConflict`：同 tenant 下 key 已存在，但 ConversationID 或规范化 Question 不同。
- `ErrConversationNotFound`：目标会话不存在或不属于当前 tenant。
- 其他唯一冲突，例如不同幂等键复用 request ID：返回安全的非幂等错误，事务回滚；不得误当成成功重放。

## 3. 事务与并发协议

### 3.1 复用消息追加私有 helper

StartRun 出现第二个真实写入方后，可以从 `AppendMessage` 抽取私有：

```go
func appendMessageTx(
    ctx context.Context,
    tx pgx.Tx,
    params AppendMessageParams,
) (Message, error)
```

- helper 只实现当前已有的“更新并锁会话 → MAX(sequence)+1 → INSERT message”协议。
- 不向 HTTP 暴露 tx，不建立通用 WithTx。
- AppendMessage 的公开行为、超时和错误分类必须保持不变。
- StartRun 在同一个 tx 内调用 helper，Role 固定为 `MessageRoleUser`，不能开启嵌套事务。

### 3.2 StartRun 固定顺序

```text
Begin
  -> SELECT id FROM conversations
       WHERE tenant_id=$1 AND id=$2
       FOR UPDATE
  -> SELECT existing Run JOIN user message
       WHERE tenant_id=$1 AND idempotency_key=$2
       -> 找到且会话/问题相同：返回原 Run，created=false，回滚只读事务
       -> 找到但会话/问题不同：ErrIdempotencyConflict，回滚
  -> appendMessageTx
       -> UPDATE conversations SET updated_at=now()
       -> 分配 message sequence
       -> INSERT user message
  -> INSERT agent_runs
       (running, 原候选 Run/Message/Request ID, 当前 Model)
Commit
```

说明：

1. 先锁目标会话，再查幂等键。同会话同键的并发请求因此串行；后进入者能看到前一个已提交 Run。
2. 已有记录查询必须 JOIN 对应 user message，以比较规范化 Question；同时返回原 Run 的全部当前阶段字段。
3. 幂等比较只比较 `ConversationID` 和已规范化的 Question。候选 Run/Message/Request ID 与当前 Model 不参与比较。
4. `created=false` 或冲突路径不能调用 appendMessageTx，不能更新会话 `updated_at`。
5. 新创建路径中，user message 和 Run 使用同一个事务；Run INSERT 失败时消息和会话时间一起回滚。
6. `created_at`、message `created_at` 和会话 `updated_at` 继续由数据库生成。

### 3.3 唯一约束兜底

不同会话不会共享父行锁，因此两个不同会话可能同时使用同 tenant/key 通过“尚未存在”检查：

- 两者分别尝试事务写入。
- 数据库 `agent_runs_idempotency_unique` 只允许一个成功。
- 对明确属于该约束的唯一冲突，失败方必须整体回滚，然后使用**同一个操作 Context** 按 tenant + key 有界重查一次：
  - 查到且会话/规范化问题相同：返回原 Run，`created=false`。
  - 查到但会话或问题不同：返回 `ErrIdempotencyConflict`。
  - 查不到、重查失败或 Context 已结束：返回对应安全错误，不循环重试。
- 不能把失败方已构造的用户消息留在数据库，也不能因为 key 相同就跳过 payload 比较、把另一会话的 Run 当成成功重放。

识别唯一冲突时必须检查 PostgreSQL constraint 名称；不能把 Run 主键、request ID 或其他唯一冲突都映射成幂等重查/重放。重查必须 JOIN user message，并采用与正常重放完全相同的 ConversationID/Question 比较规则。

在当前“同会话先锁父行”的协议下，同会话同键竞争不会依赖唯一冲突重试。整个 StartRun 最多进行一次冲突后重查，不增加无界重试循环。

## 4. HTTP 契约

### 4.1 路由与固定配置

- 精确路径：`/conversations/<一个合法 ID 段>/runs`。
- 空 ID、额外 `/`、尾斜杠、非法 UTF-8/NUL ID 都按未匹配路由 404。
- 将当前 message path 解析收敛为私有、固定的会话子资源 helper，供 `messages` 和 `runs` 两个真实使用方复用；不做通用路由器。
- tenant 继续使用 `local`。
- Model 来自 `cfg.LLM.Model`，由 `cmd/server` 传给 Handler；不能为空或包含非法 UTF-8/NUL。
- 没有 LLM API Key 也允许创建 running Run，本阶段不调用模型。

### 4.2 请求

```http
POST /conversations/conv_<uuid>/runs
Content-Type: application/json
Idempotency-Key: 8f4b0f6c-9a35-4b5f-a43a-example

{"question":"请分析最近的构建失败"}
```

- 请求体规则与 `/agent` Question 一致：16 KiB、合法 UTF-8、单 object、严格字段、单 JSON value。
- 只允许精确字段 `question`；拒绝未知字段、重复 key、大小写变体、错误类型、空值和多个 value。
- Question 去空白后非空、最多 4000 runes，且不含 NUL。
- `Idempotency-Key` 是必需请求头：去空白后 1～128 字节，且每个字节必须是可见 ASCII（`0x21`～`0x7e`）；拒绝内部空格、控制字符、NUL 和非 ASCII。
- 请求体不允许传 `idempotency_key`、`tenant_id`、`model`、`request_id`、`run_id`、`message_id`、`status` 或 role。
- 缺少/非法幂等键使用 400 `INVALID_REQUEST`，Store 调用次数必须为 0。

### 4.3 ID 与 request ID

- 每次 HTTP 请求仍生成新的当前 request ID，并放入 `X-Request-ID`。
- 输入校验通过后生成候选 `run_` 和 `msg_` ID，复用现有生成函数。
- 新创建时，当前 request ID 持久化为 Run 的 original request ID。
- 重放时候选 Run/Message ID 被 Store 忽略；响应必须使用数据库原 ID。
- 当前实现允许在 Store 调用前生成候选 ID，因此随机源失败会使本次重试返回 500，但绝不能产生重复记录或覆盖原记录。本阶段不为此增加 ID 预查询接口。

### 4.4 成功响应

首次创建：`201 Created`

```json
{
  "request_id": "req_current",
  "original_request_id": "req_current",
  "run_id": "run_original",
  "conversation_id": "conv_1",
  "user_message_id": "msg_original",
  "status": "running",
  "model": "deepseek-chat",
  "created": true,
  "created_at": "2026-12-08T11:00:00Z"
}
```

成功重放：`200 OK`

```json
{
  "request_id": "req_new_attempt",
  "original_request_id": "req_current",
  "run_id": "run_original",
  "conversation_id": "conv_1",
  "user_message_id": "msg_original",
  "status": "running",
  "model": "deepseek-chat",
  "created": false,
  "created_at": "2026-12-08T11:00:00Z"
}
```

规则：

- `request_id` 始终是当前 HTTP 请求，与响应头一致。
- `original_request_id` 始终是数据库最初创建 Run 的 request ID。
- `created` 必须显式输出 true/false，不能 omitempty。
- 重放不返回本次候选 ID，不覆盖原 created_at、Model 或 original_request_id。
- 不返回 IdempotencyKey、Question、Token、内部错误或原始模型输出。

### 4.5 错误映射

| 场景 | HTTP | code |
| --- | --- | --- |
| 已匹配路径但方法不是 POST | 405 | `METHOD_NOT_ALLOWED`，`Allow: POST` |
| Content-Type 非 JSON | 415 | `UNSUPPORTED_MEDIA_TYPE` |
| body 超限 | 413 | `REQUEST_TOO_LARGE` |
| body、Question、Idempotency-Key 非法 | 400 | `INVALID_REQUEST` |
| 会话不存在或跨 tenant | 404 | `CONVERSATION_NOT_FOUND` |
| 同 key 换会话或换问题 | 409 | `IDEMPOTENCY_CONFLICT` |
| 请求/Store deadline | 504 | `REQUEST_TIMEOUT` |
| 客户端取消 | 不写虚构响应，日志 status=0 | `REQUEST_CANCELED` |
| request/Run/Message ID 随机源失败 | 500 | `INTERNAL_ERROR` |
| 其他 Store/唯一约束错误 | 500 | `INTERNAL_ERROR` |

复用 `beginJSONRequest`、严格 JSON、ReadDeadline、未消费 body 和统一错误响应。新路由使用 persistenceTimeout，不使用 Agent 的 6 分钟预算。

### 4.6 日志

- 使用独立 msg，例如 `run request`；记录当前 request ID、状态和稳定 code。
- 只有 Store 成功返回后，才把返回的原 Run ID 写入日志状态。
- 创建失败时不能把未持久化的候选 Run ID 记录成真实 Run。
- 重放日志必须使用原 Run ID，不能使用本次被忽略的候选 ID。
- 不记录 Question、IdempotencyKey、原始 Store/PG 错误或完整配置。

## 5. Handler 与生产接线

将当前窄接口扩展为本阶段真实需要的方法，可更名为 `persistenceStore`：

```go
type persistenceStore interface {
    CreateConversation(context.Context, store.CreateConversationParams) (store.Conversation, error)
    AppendMessage(context.Context, store.AppendMessageParams) (store.Message, error)
    StartRun(context.Context, store.StartRunParams) (store.Run, bool, error)
}
```

- 用一个小型 `HandlerConfig` 收敛持续增长的运行参数，不引入完整 Service/Deps 框架：

```go
type HandlerConfig struct {
    AgentRequestTimeout time.Duration
    PersistenceTimeout  time.Duration
    RunModel            string
}
```

- `NewHandler` 仍分别接收 Agent、persistenceStore 和 Logger，第四个参数使用 HandlerConfig；集中校验两个 Timeout 和 RunModel。
- `cmd/server` 分别传入 `cfg.AgentRequestTimeout`、`cfg.Database.Timeout` 和 `cfg.LLM.Model`，继续传真实 Store。
- HTTP 测试 Fake 增加 StartRun，保持确定性并可记录 Context/参数。
- 新接口不要求 `h.agent` 非 nil，不能触发任何模型调用。
- `/agent` 不调用 StartRun，现有 Run ID 仍只用于临时响应和日志。
- 启动、退出顺序保持 Open → Migrate → NewHandler → Listen，以及 HTTP Shutdown → Store.Close。

## 6. 调用链与数据流

```text
POST /conversations/{id}/runs
  -> 当前 request ID
  -> 方法 / Content-Type / 严格 Question / Idempotency-Key 校验
  -> 候选 run/msg ID
  -> StartRun(tenant=local, model=cfg.LLM.Model)
       -> 单次操作 Timeout + Begin
       -> 锁会话
       -> 查 tenant + idempotency key
       -> 匹配则返回原 Run / 不匹配则冲突
       -> 同事务 append user message
       -> INSERT running Run
       -> Commit
  -> 201 created=true 或 200 created=false
```

没有从该路由到 Agent、LLM 或 Tool 的调用边。

## 7. 改动文件

只允许新增或修改以下文件；确需增加时先报告：

| 文件 | 责任 |
| --- | --- |
| `internal/store/runs.go` | Run 类型、StartRun、幂等比较、事务和唯一冲突处理 |
| `internal/store/runs_test.go` | 无数据库参数、Context 和安全错误测试 |
| `internal/store/runs_integration_test.go` | 真实 PostgreSQL 原子性、幂等、冲突和并发测试 |
| `internal/store/conversations.go` | 仅在 StartRun 真实复用时抽取 appendMessageTx，保持公开行为 |
| `internal/httpapi/runs.go` | 新路由、DTO、Header/Question 校验、响应和错误映射 |
| `internal/httpapi/runs_test.go` | 确定性 Fake 的创建/重放/冲突及失败路径测试 |
| `internal/httpapi/conversations.go` | 两个真实子资源共用固定 path helper，不改变 messages 行为 |
| `internal/httpapi/conversations_test.go` | Fake 接口适配及必要的共享 helper 测试 |
| `internal/httpapi/handler.go` | persistenceStore、HandlerConfig、路由和构造校验 |
| `internal/httpapi/handler_test.go`、`agent_test.go` | 仅适配 HandlerConfig 构造，保持原断言 |
| `cmd/server/main.go` | 组装 HandlerConfig，传入 cfg.LLM.Model |
| `README.md` | 创建/重放示例、冲突语义、事务边界和 running 限制 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 只更新实际状态，不提前写成已审查或已提交 |

不修改 Schema、迁移、配置解析、`.env.example`、ID 生成实现、Agent/Tool/LLM 或依赖文件。若确需机械调整其他既有测试，只允许适配上述明确签名变化。

## 8. 失败路径

1. nil Store、非正 Timeout、空/非法 HandlerConfig.RunModel：构造失败，不能监听。
2. 缺少或非法 Idempotency-Key：400，不生成候选实体 ID，不调用 Store。
3. 非法 Question、path 或未消费 body：沿用现有稳定响应和连接处理。
4. request/Run/Message ID 随机源失败：500，不调用 Store，不写空 ID。
5. 会话不存在/跨 tenant：`ErrConversationNotFound`，不写消息或 Run。
6. 同 key 换问题/会话：409，不写消息、不更新会话时间、不覆盖原 Run。
7. 同 key 同请求重放：200 原记录，消息/Run 数不增加，original_request_id 不变化。
8. Run INSERT 失败：用户消息和会话 updated_at 一并回滚。
9. 同 request ID、不同幂等键：安全失败并回滚，不能误判为幂等成功。
10. 同会话同键并发：一个 created=true，其余 created=false，全部返回同一 Run/Message ID。
11. 不同会话同键并发：一个成功，其余幂等冲突；失败方不能留下用户消息。
12. 同会话不同键并发：全部成功，sequence 连续，Run 各自唯一。
13. 会话行锁超时/客户端取消：回滚并保留 Context 分类，解锁后同一 Store 可重试。
14. 服务重启后重放：仍返回原 Run，不依赖内存 Map。
15. `/agent` 和无 Key 行为不回归，不额外产生数据库 Run。

## 9. 测试范围

### 9.1 普通确定性 Store 测试

不依赖 `DATABASE_TEST_URL`，使用无 pool Store 验证：

- 空/非法 tenant、Conversation/Run/Message/Request ID、Model、Question。
- 空、空白、超过 128 字节、内部空格、控制字符、NUL、非 ASCII 的 IdempotencyKey；128 个可见 ASCII 字符合法。
- 非法参数在访问 pool 前返回 `ErrInvalidInput`，不泄露参数值。
- 有效参数 + 预取消 Context 保留 `context.Canceled`。
- 不使用 FakePool 或 SQL Mock。

### 9.2 普通 HTTP Fake 测试

1. 首次创建：201、created=true、固定 local tenant、服务端 Model、候选 run/msg ID、user 消息语义和当前 request ID。
2. 重放：200、created=false，当前 request ID/header 更新，Run/Message/original_request_id/created_at/Model 使用 Fake 返回的原值，不使用候选 ID。
3. 缺少、空白、129 字节、内部空格、控制字符、NUL、非 ASCII 幂等键均 400，Store 调用为 0；1/128 字节可见 ASCII 边界合法。
4. Question 的空值、错误类型、NUL、4001 runes、未知/重复/大小写变体字段、body 超限等反例。
5. 缺少幂等键时不能因模型是否配置而改变响应；h.agent=nil 也能成功创建 Run。
6. ErrConversationNotFound → 404，ErrIdempotencyConflict → 409，ErrInvalidInput → 400，deadline → 504，cancel → 无响应，其他错误 → 500 安全响应。
7. request/run/message ID 生成失败均不调用 Store；响应不含候选 ID。
8. 错误方法、Content-Type、非法/尾斜杠路径和真实 TCP 未消费 body 不阻塞。
9. Fake 收到的 Context 有 persistenceTimeout deadline；Fake 记录需要 Mutex 保护。
10. Store 成功后日志使用返回的原 Run ID；冲突/失败不记录候选 Run ID；日志不含 Question/IdempotencyKey。
11. `/agent` 既有测试全部保持，且其请求不会调用 Fake StartRun。

### 9.3 真实 PostgreSQL 集成测试

沿用回环 DSN、唯一 schema 和清理边界，至少覆盖：

1. StartRun 成功：user message sequence=1、role=user、running Run、original request ID、Model、finished_at/assistant_message_id 为空。
2. 同 key 同会话同问题重放：created=false，返回完全相同 Run/Message/original_request_id，消息/Run 各一条，会话 updated_at 不变。
3. Question 首尾空白规范化后仍视为同一请求；新 request/候选 Run/Message ID 不覆盖原值。
4. 重试时传入不同 Model：仍返回原 Model，不冲突、不更新。
5. 同 key 换问题、同 key 换会话：ErrIdempotencyConflict，原记录不变，新会话无消息且 updated_at 不变。
6. 不同 key 同问题：创建另一 Run 和用户消息，sequence=2。
7. 不同 key 复用 request ID：失败且事务回滚，不能多一条孤立用户消息。
8. 不存在和跨 tenant 会话：ErrConversationNotFound，不写记录。
9. 20 个 goroutine 同会话同 key 同问题：只有一次 created=true，所有结果 Run/Message ID 相同，数据库各一行。
10. 20 个 goroutine 同会话不同 key：全部成功，消息 sequence 恰好 1～20，Run 数为 20。
11. 两个不同会话同 key 并发：一个成功、一个经有界重查和 payload 比较后返回 ErrIdempotencyConflict；失败会话消息数为 0，总 Run 数为 1，不能把成功方 Run 作为重放结果返回。
12. 不同 tenant 使用相同 key：各自独立创建，不互相冲突。
13. 另一事务持有会话行锁时短 Timeout 返回 DeadlineExceeded；解锁后使用**同一个 Store** 重试成功，再正常 Close。
14. 预取消 Context 不写 message/Run，不更新会话时间；失败/冲突后无残留锁和测试 schema。

事务与并发结果必须来自真实 PostgreSQL。唯一冲突断言应检查确实是目标约束，不允许任意错误都让测试通过。

### 9.4 真实服务与重启验收

无 LLM Key 启动服务，先创建一个会话，然后：

```bash
# 首次：201，保存 request_id/original_request_id/run_id/user_message_id。
curl -i -X POST http://127.0.0.1:18080/conversations/<conversation_id>/runs \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: review-run-1' \
  --data '{"question":"持久化幂等验收"}'

# 完全重试：200、created=false，Run/Message/original_request_id 不变。
# 当前 request_id 应是新值。
# 重复上面命令。

# 同 key 换问题：409。
curl -i -X POST http://127.0.0.1:18080/conversations/<conversation_id>/runs \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: review-run-1' \
  --data '{"question":"另一个问题"}'

# 不同 key 同问题：201，用户消息 sequence=2。
curl -i -X POST http://127.0.0.1:18080/conversations/<conversation_id>/runs \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: review-run-2' \
  --data '{"question":"持久化幂等验收"}'
```

用 SQL 验证：第一次请求始终只有一个 Run 和一条消息，original_request_id 没被第二次请求覆盖；第二个 key 创建第二条消息和第二个 running Run。

重启服务后再次使用 `review-run-1` 和同问题，必须仍返回 200 和原 Run/Message ID。缺少 key 返回 400，无 Key 的 `/agent` 仍返回 503，且不会增加 Run。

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

真实测试未运行或 Skip 必须明确报告，不能写成通过。

## 11. 实施步骤

1. 增加 Run 类型、StartRunParams、错误和参数校验，先完成普通 Store 反例。
2. 在第二个真实写入方出现时抽取 appendMessageTx，先确认现有消息测试全部不变。
3. 实现 StartRun 锁会话、查幂等、消息+Run 同事务的基本路径。
4. 补顺序重放、payload 冲突、request ID 冲突和回滚测试。
5. 用真实 PostgreSQL 验证同键/不同键/跨会话并发，只针对明确的幂等唯一约束做一次回滚后重查，并重新比较 ConversationID/Question。
6. 扩展 HTTP 窄接口，增加 HandlerConfig 和 RunModel，接入固定 runs 路径、可见 ASCII 幂等 Header、Question 校验及 201/200 响应。
7. 用 Fake 覆盖创建、重放、冲突、ID 失败、取消/超时、日志和旧 `/agent` 回归。
8. 接入 cmd/server，更新 README 和实际状态。
9. 执行普通 test/race/vet/build/gofmt/diff、真实数据库全量测试和重启幂等验收。
10. 交付 diff 与真实验证结果，等待八维度审查；不自动进入第 4 阶段。
