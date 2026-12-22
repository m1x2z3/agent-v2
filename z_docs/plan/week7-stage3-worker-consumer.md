# 第七周第三阶段：Worker 消费执行与 ACK

- 基线：`main@508c69c`。**第 3/6 阶段，方案待确认，实施 0/6 步。**
- 依据：[第七周总体计划](agent-v2-mainline-first-17-weeks.md)、[第七周第一阶段](week7-stage1-async-run-persistence.md)、[第七周第二阶段](week7-stage2-redis-publisher.md)、[第六周审批恢复](week6-stage4-approval-resume.md)、[第六周写可靠性](week6-stage5-write-reliability.md)及[协作约定](../../AGENTS.md)。
- 本阶段只实现“已发布 Stream 消息由一个 Worker 领取并执行到可持久化结果”的主流程。异步 HTTP 提交、查询、取消和完整故障恢复分别留到后续阶段。

## 1. 目标与非目标

### 1.1 唯一目标

在已经存在的 `published` Stream 消息之上增加一个受控 Worker，使其能够：

1. 创建或确认固定 Redis Consumer Group，并使用 `XREADGROUP` 接收消息；
2. 严格解析 Stream entry，随后回 PostgreSQL 读取权威 Run 和用户消息，不把队列字段直接当作授权结果；
3. 原子地把符合全部绑定条件、尚未过期的 `queued` Run 领取为 `running`；
4. 以数据库保存的用户、团队、模式、模型、期限、输入摘要和配置摘要为准，重新检查当前账号、成员和操作权限；
5. 执行 `auto`、`documents` 或 `create_issue` 三种已有 Agent 分支；
6. 复用已有成功、失败、信息不足和审批挂起收尾逻辑，不重复创建已完成的普通结果或 Issue；
7. 只有数据库已经确认业务收尾后才执行 `XACK`；
8. 领取后进程崩溃时同时留下 PostgreSQL 的 `running` 和 Redis Pending 证据，供后续恢复阶段发现，不在本阶段盲目接管。

阶段演示：

- 已发布的普通异步 Run 被 Worker 领取后执行并进入 `succeeded` 或 `failed`，随后消息从 Pending 中 ACK；
- `create_issue` 只执行到 `need_input` 或 `waiting_approval`，不绕过审批直接写 Issue；
- 重复消息遇到已完成 Run 时不再次调用模型或工具，只 ACK；
- 在 `queued -> running` 后终止 Worker，Run 保持 `running`、消息保持 Pending，下一次启动不会自动重复执行；
- 终态写入后模拟 ACK 失败，重复投递只补 ACK，不重复执行。

### 1.2 非目标

- 不新增异步 HTTP 提交、查询、取消或重放 API，不改变现有同步 HTTP DTO 和状态码。
- 不把 Publisher 的 `published` 解释为已领取、已执行或已成功；只有 Worker 完成数据库收尾后才有执行事实。
- 不实现自动多 Worker 租约接管、`XAUTOCLAIM`、公平调度、背压优化或复杂调度器。
- 不实现有限重试策略、死信 Stream、通用 Outbox/Inbox、事件溯源或 exactly-once 框架；这些属于后续故障恢复阶段。
- 不在本阶段处理 `unknown` 投递事实的自动核对或重发；`unknown` 没有数据库确认的 Stream ID，Worker 不领取。
- 不把 Stream 中的 `tenant_id`、`created_by` 或其他身份字段当作授权凭据，不保存或伪造 JWT、MCP Token。
- 不为 `create_issue` 新增写工具，不改变第六周已有审批绑定、事务 A/B/C、目标占用和结果核对约束。
- 不因请求断连取消已经明确提交的异步 Run；Worker 不使用 HTTP 请求 Context 作为任务生命周期。
- 不在本阶段接入 `compose.yaml` 或要求 HTTP server 必须连接 Redis；Worker 通过独立 `cmd/worker` 入口启动。

## 2. 核心契约

### 2.1 Worker 拓扑与生命周期

本阶段声明并只验证以下拓扑：

- 一个 Worker 进程；
- 一个固定 Consumer Group：`agent-v2:async-workers`；
- 每个 Worker 使用配置提供的唯一 Consumer Name；
- 同一 Consumer Name 不允许并发启动多个 Worker；多 Worker 自动接管不在本阶段开放；
- Worker 启动时使用 `XGROUP CREATE <stream> <group> 0 MKSTREAM`。使用 `0` 是为了让首次启动能够消费 Publisher 已经写入、但尚未被领取的历史消息；
- Worker 退出时停止拉取新消息；正在执行的任务只继承 Worker 的进程 Context，取消后不强行写入成功或失败，保留 `running + Pending` 证据；
- Worker 每次执行任务都新建一个以 `async_deadline_at` 为上限的任务 Context，不复用 HTTP 请求 Context，不因为收到新请求而延长期限。

新增配置只服务 Worker：

| 配置 | 契约 |
| --- | --- |
| `ASYNC_WORKER_GROUP` | 可选但只能为固定值 `agent-v2:async-workers`；不接受请求覆盖 |
| `ASYNC_WORKER_NAME` | 必填的可见 ASCII 名称；同一拓扑内必须唯一 |
| `ASYNC_WORKER_BLOCK` | 正数 Redis 阻塞读取预算；由服务端限制上限 |
| `ASYNC_WORKER_BATCH` | 正整数单次最多领取条数；本阶段建议固定为 `1`，避免单进程并行执行和资源争用 |

Redis Stream 名称继续来自第二阶段的服务端配置。Worker 启动失败时返回固定错误分类，不输出 Redis 地址、密码、原始命令错误或消息字段。

### 2.2 Stream 消息解析与数据库权威

Worker 消费的是第二阶段生成的固定字段集合：

```text
schema_version
tenant_id
run_id
conversation_id
user_message_id
request_id
created_by
mode
model
async_contract_version
async_deadline_at
async_profile_hash
async_input_hash
approver_user_id（create_issue 必须存在）
execution_version
```

解析规则：

1. 必须是 Redis entry 的字符串键值对，键不能重复，不能缺少必需字段，不能出现未声明字段；
2. `schema_version`、`async_contract_version`、`mode`、ID、时间、十六进制摘要和 `execution_version` 必须通过固定格式校验；
3. 不解析、不保存或输出 Question、Prompt、Answer、工具参数、工具结果、幂等键和凭证；
4. 解析后只把 `tenant_id + run_id` 作为数据库定位候选，所有其他字段都必须与数据库重新读取的权威值逐项相等；
5. 数据库原用户消息必须是同租户、同会话、同 `user_message_id`、`role=user`，并按存储原文重算 `async_input_hash`；
6. `async_stream_id` 必须等于本次 Redis entry 的 Stream ID；只有数据库状态为 `published` 的 Run 才能进入 Worker 领取；
7. `unknown`、`pending`、Stream ID 不匹配、摘要不匹配、绑定损坏或模式/版本不一致均不得调用模型或工具，也不得把消息 ACK 掉；保持 Pending，交给后续核对阶段。

### 2.3 消费组与 ACK 边界

Worker 的单条消息流程固定为：

```text
XREADGROUP GROUP group consumer > COUNT 1 BLOCK ...
  -> 严格解析 entry
  -> Store 原子核对并领取 queued Run
  -> 按 Run 快照重新读取身份和权限
  -> 创建独立任务 Context
  -> 执行已有 Agent 分支
  -> 数据库确认业务收尾
  -> XACK
```

ACK 规则：

| 数据库/执行结果 | 是否 ACK | 原因 |
| --- | --- | --- |
| 普通模式成功收尾为 `succeeded` | 是 | 业务结果已成为数据库事实 |
| 普通模式确定失败或取消并已写入终态 | 是 | 不再因消息重放重复执行 |
| `create_issue` 收尾为 `need_input` 或 `waiting_approval` | 是 | 草拟阶段已完成；审批由已有审批入口继续 |
| 消息重放时 Run 已为 `succeeded/failed/canceled/need_input/waiting_approval/pending_verification` | 是 | 业务阶段已经完成或已转入独立审批/核对流程 |
| Run 仍为 `running`，且本次消息对应其已发布 Stream ID | 否 | 可能是领取后崩溃或 ACK 丢失，不能把原 Pending 证据删除 |
| 数据库连接失败、提交结果未知、结果收尾失败 | 否 | 保留 Pending，禁止立即再次执行 |
| 消息解析失败、绑定不一致、`unknown/pending` 投递事实或 Stream ID 不匹配 | 否 | 不能静默丢弃或掩盖故障，后续阶段负责核对/死信 |
| `XACK` 结果未知 | 视为未确认 | 不重新执行；下一次收到重复消息时按数据库终态只补 ACK |

`XACK` 失败不能触发一次新的模型调用。ACK 是消息事实，不是业务执行事实；业务结果必须先由 PostgreSQL 保存。

### 2.4 原子领取和状态迁移

新增 `0016_async_worker.sql`，不新增通用租约表。异步 Run 仍复用现有 `agent_runs`，领取使用条件更新和数据库行锁：

```text
published + queued + binding matches + now < async_deadline_at
    -> running
```

Store 领取方法应返回一个脱敏的内部执行对象，至少包含：

- 已核对的 `Run` 标量；
- 原用户消息正文，仅供本次 Agent 调用，不进入日志、Redis、错误或 `String`/`GoString`；
- 数据库保存的 `async_deadline_at`、`async_profile_hash`、`async_input_hash`；
- `tenant_id`、`created_by`、`conversation_id`、`user_message_id`、`request_id`、`mode`、`model` 和 `approver_user_id`；
- 本次已核对的 Stream ID。

领取必须在一个短事务内完成：

1. 按 `tenant_id + run_id` 锁定团队、Run、会话和用户消息所需的行；
2. 校验 `status='queued'`、`async_dispatch_status='published'`、Stream ID 及全部异步快照；
3. 从数据库原消息重算输入摘要，并确认会话创建者和消息归属；
4. 用数据库时钟检查 `clock_timestamp() < async_deadline_at`；
5. 只有所有检查成功时才执行 `queued -> running`，并提交后才把结果交给 Agent；
6. 任何检查失败整体回滚，不调用模型、不执行工具。

`0016` 需要把现有异步约束从“只能保持 queued”扩展为“异步字段不可变，但允许既定业务状态迁移”：

- `queued -> running`：仅由 Worker 领取；
- `queued -> failed`：仅用于已过期任务的确定失败收尾；
- `running -> succeeded/failed/canceled`：普通 `auto/documents` 复用现有收尾；
- `running -> need_input/waiting_approval/failed`：`create_issue` 复用第六周草拟收尾；
- `waiting_approval -> pending_verification/canceled`、`pending_verification -> succeeded/failed`：保留第六周审批恢复路径；
- 所有 `tenant_id`、Run ID、会话、消息、请求、创建者、模式、模型、审批人、异步期限、两项摘要、投递事实和执行版本继续不可变；
- 成功结果不能在任务期限之后写入；期限后的确定超时只能进入固定失败结果，不能把迟到的模型结果标为成功。

触发器和 `check_workflow_pair()` 必须同时更新，确保异步 `create_issue` 在没有审批单时只允许 `queued/running/need_input/failed`，有审批单时继续使用已有 `waiting_approval/pending_verification/succeeded/failed` 组合。不能以放宽触发器代替 Store 的条件更新。

### 2.5 Worker 身份和权限复查

当前 `auth.IdentityService.Recheck` 只能从 Context 中已有的身份键读取用户和团队，Worker 没有 HTTP Token。因此本阶段新增受控的内部绑定复查入口，例如：

```go
RecheckBoundIdentity(
    ctx context.Context,
    userID string,
    tenantID string,
    executionDeadline time.Time,
) (CurrentIdentity, error)
```

契约：

1. `userID`、`tenantID` 和 `executionDeadline` 只来自已锁定的数据库 Run，不来自 Stream 的身份字段；
2. 重新查询当前用户是否启用、当前团队成员关系和当前角色；未知角色、账号禁用、成员删除或数据库返回绑定不一致均拒绝；
3. 返回的 `CurrentIdentity` 使用数据库当前角色，并把 `executionDeadline` 作为本次后台执行的最晚授权边界；这个时间不是 JWT，不是新签发的登录凭证，也不能被保存或对外返回；
4. Worker 通过 `auth.WithIdentity` 构造执行 Context，再调用 `auth.Authorize`；
5. Agent 和每次工具调用继续使用既有身份复查；MCP 委派只能使用不晚于该执行边界的短期凭证；
6. Worker 不保存、伪造、刷新或转发原 HTTP Token，不把 `created_by` 字段直接当作已授权身份。

复查时机：

- `queued -> running` 前：确认当前身份可以执行 `OperationRunAgent`；
- 调用 Agent 前：用数据库当前身份生成新的执行 Context；
- `create_issue` 草拟入口和工具调用内部：继续沿用已有 `IdentityRechecker.Recheck`，角色变化立即生效；
- 权限在领取后被撤销时，不调用模型或工具；在已开始的只读模型调用中被发现时，按确定失败收尾，不执行写操作。

### 2.6 三种模式的执行分流

Worker 不复制 Agent 内部工作流，只调用现有公开入口：

```text
auto
  -> Agent.Run
  -> FinishRun(mode=auto)

documents
  -> Agent.RunDocuments
  -> FinishRun(mode=documents, DocumentAnswer)

create_issue
  -> Agent.PrepareIssueDraft
  -> NeedInput: FinishIssueDraftNeedInput
  -> Proposal: PauseIssueRun
  -> Error/timeout: async 专用失败收尾
```

具体边界：

- `auto/documents` 的成功收尾继续一次事务写入 assistant message、工具记录、文档结果和终态；
- `create_issue` 不调用 `ResumeApprovedIssue`，不直接执行 `create_issue` 写操作；只有 `PauseIssueRun` 成功挂起后才 ACK；
- Worker 不使用 HTTP 层的 `requestID`、响应 DTO 或错误文本转换逻辑；
- Worker 错误只保存固定 `error_code/error_stage/error_op`，不保存问题、模型输出、工具参数、供应商诊断或 Redis 原始错误；
- 持久化失败、提交结果未知和 Worker 取消都不自动调用另一条执行路径，不通过重放绕过 `running` 保护。

## 3. 调用链与数据流

```text
cmd/worker
  -> config.Load + Worker 配置校验
  -> Store.Open + Migrate
  -> RedisClient
  -> Agent / MCP / tool 依赖
  -> Worker.EnsureGroup
  -> Worker.Run

Redis XREADGROUP
  -> decodeStreamEntry
  -> Store.ClaimAsyncRun
      -> 校验 tenant/run、Stream ID、快照、原消息、摘要、期限
      -> queued -> running
  -> IdentityService.RecheckBoundIdentity
  -> auth.WithIdentity
  -> Agent.Run / RunDocuments / PrepareIssueDraft
  -> FinishRun / FinishIssueDraftNeedInput / PauseIssueRun / FailAsyncRun
  -> Redis XACK
```

数据库是 Run、状态、原始用户消息和业务结果的唯一事实来源。Redis 只记录投递、消费组领取和 ACK 事实；Redis Pending 不能替代 PostgreSQL 状态，PostgreSQL `running` 也不能证明消息已经 ACK。

## 4. 失败路径与处置边界

| 情况 | 本阶段必须观察到的行为 |
| --- | --- |
| Consumer Group 不存在 | 启动时按固定 Stream/Group 创建；创建失败则 Worker 不进入消费循环 |
| Stream entry 缺字段、重复字段、未知字段或格式非法 | 不调用模型/工具，不 ACK；保留 Pending，返回固定解析错误分类 |
| Stream 与数据库绑定不一致 | 不调用模型/工具，不 ACK；不根据 Stream 字段修正数据库 |
| Run 为 `published + queued` 且尚未过期 | 条件领取一次；并发调用只有一个能从 `queued` 改为 `running` |
| Run 已过期且仍 queued | 不调用模型/工具，写入固定过期失败终态后 ACK；写入结果未知则不 ACK |
| Run 为 `running` 且 Stream ID 相同 | 不重新执行，不 ACK，保留 Pending 供后续恢复阶段核对 |
| Run 已成功、失败、取消、need_input、waiting_approval 或 pending_verification | 不重新执行，只 ACK |
| Run 为 `pending/unknown` 投递事实 | 不领取、不执行、不 ACK，等待发布核对阶段 |
| 当前账号禁用、成员删除、角色下降或绑定复查失败 | 不调用模型/工具；若能确定写入固定失败终态则 ACK，否则保留 Pending |
| 模型或只读工具执行失败 | 通过对应 Store 失败收尾；失败已确认后 ACK；收尾失败或提交未知则不 ACK |
| `create_issue` 生成草稿 | 只能进入 `need_input` 或 `waiting_approval`；不直接写 Issue |
| Worker 在领取后崩溃 | PostgreSQL 保持 `running`，Redis 保持 Pending；本阶段不自动重试或接管 |
| 终态已经提交但 `XACK` 失败/结果未知 | 不重新执行；下一次消费按数据库终态补 ACK |
| Redis 读取或 ACK 连接失败 | 不吞错；当前消息不作成功处理，Worker 可继续等待下一轮，退出时保留 Pending |
| 数据库提交结果未知 | 不猜测结果、不重跑模型、不 ACK；后续阶段按数据库和 Pending 证据核对 |

本阶段不把所有异常都改成 `failed`。无法判断数据库是否提交、消息是否完整或是否发生外部副作用时，优先保留 Pending 和可查询事实，避免通过自动重试扩大副作用。

## 5. 改动文件

### 5.1 生产代码与迁移

| 文件 | 职责 |
| --- | --- |
| 新增 `internal/store/migrations/0016_async_worker.sql` | 扩展异步 Run 状态约束、行级状态迁移和 `check_workflow_pair()`；保持异步绑定及投递事实不可变 |
| 新增 `internal/store/async_worker.go` | Stream 与数据库快照核对、原子领取、原消息读取、过期处理和异步失败收尾；不输出问题正文 |
| `internal/store/runs.go`、`internal/store/run_completion.go` | 让已有成功/失败收尾安全支持已领取的异步 `running` Run，并保持同步行为不变 |
| `internal/store/run_issue_draft.go`、`internal/store/approval_execute.go` | 复用并校对异步 `create_issue` 的草拟、审批挂起和后续恢复兼容性，不直接执行新写工具 |
| `internal/auth/identity.go` | 新增按可信数据库绑定读取当前身份的 Worker 入口，禁止从 Stream 字段或 JWT 伪造身份 |
| 新增 `internal/queue/consumer.go` | Consumer Group 创建、`XREADGROUP`、严格 entry 解码、Pending 摘要读取和 `XACK` 编排 |
| 新增或调整 `internal/queue/redis_client.go` | 增加消费组、读取、Pending 和 ACK 的最小 Redis 客户端适配，不暴露任意命令 |
| 新增 `internal/queue/worker.go` | 单 Worker 消费循环、领取/执行/收尾/ACK 主流程；超过 20 行的方法在关键步骤加中文具体注释 |
| 新增 `cmd/worker/main.go` | 独立 Worker 启动入口、配置/数据库/Redis/Agent 装配和优雅退出 |
| `internal/config/redis.go`、`internal/config/config.go`、`.env.example` | 增加 Worker Group/Name/阻塞时间/批量上限配置和边界校验 |
| `internal/store/store_test.go`、`internal/store/postgres_integration_test.go` | 迁移总数、嵌入清单和历史版本夹具更新为 16 |
| `internal/queue/worker_test.go`、`internal/queue/consumer_test.go` | 确定性 Fake 覆盖解析、领取、ACK 和崩溃窗口 |
| `internal/store/async_worker_integration_test.go` | 显式 PostgreSQL 验证领取状态迁移、快照核对、过期和收尾条件 |
| `internal/auth/identity_test.go` | 覆盖按绑定复查当前账号、成员、角色、到期边界和敏感凭证不落库 |
| `README.md` | 增加独立 Worker 的最小启动边界和“running + Pending 交给恢复阶段”的说明，不写异步 HTTP 尚未实现的功能 |

### 5.2 明确不改

- 不改 `internal/httpapi` 的异步提交/查询接口，因为本阶段尚未开放异步 API；
- 不把 Publisher 接入 HTTP 请求链；
- 不新增死信表、重试次数、租约字段、Outbox/Inbox 表或通用事件表；
- 不改 `internal/agent` 的三种公开执行入口和现有工具白名单；
- 不改第六周审批协议的绑定哈希、审批人资格、目标占用和 Issue 结果核对规则；
- 不接入 `XAUTOCLAIM`、多 Worker 自动接管或公平调度。

## 6. 测试范围

新增测试统一放在本阶段最后一步；前五步只运行受影响的已有测试、格式、编译和静态检查，并记录迁移计数或接口未完成导致的暂时失败。所有 Fake 测试只证明协议和控制流，不冒充真实 Redis/PostgreSQL/模型验收。

### 6.1 单元测试

使用确定性 Redis、Store、Agent、Identity 和 ACK Fake 覆盖：

1. Consumer Group 创建参数固定，不能由消息或请求覆盖 Stream/Group；
2. Stream entry 缺字段、重复字段、未知字段、非法 ID、非法时间、错误版本和非法模式均拒绝；
3. `tenant_id + run_id` 只作为定位候选，Stream 其他字段必须与数据库快照逐项匹配；
4. 原消息正文不进入 Redis、错误、日志、`String`、`GoString` 或 ACK 诊断；
5. 并发领取同一 Run 只有一个调用从 `queued` 进入 `running`；
6. 已终态消息不调用 Agent、不调用工具，只发起 ACK；
7. `running` 且 Stream ID 匹配的重放不调用 Agent、不 ACK；
8. `pending/unknown`、Stream ID 不匹配、摘要损坏和权限失败不调用模型/工具且不 ACK；
9. auto/documents 的成功结果走对应 `FinishRun` 参数；
10. create_issue 只走 `FinishIssueDraftNeedInput` 或 `PauseIssueRun`，不会调用 `ResumeApprovedIssue` 或直接写 Issue；
11. Agent 失败、任务截止时间到达、Worker Context 取消、数据库收尾失败分别遵守 ACK/不 ACK 规则；
12. 终态写入后 ACK 失败，重复消息只补 ACK，不重新执行；
13. Worker 身份复查只使用数据库绑定的用户和团队，当前角色变化立即生效，不能使用 Stream 中伪造的身份；
14. Worker 关闭不会把正在执行的 Run 猜测标记为成功或失败，保留可恢复证据。

### 6.2 PostgreSQL 集成测试

仅使用显式 `DATABASE_TEST_URL` 和随机隔离 schema：

1. 从 `0015` 升级到 `0016`，迁移登记、checksum、重复迁移和失败回滚正确；
2. 历史同步 Run、历史审批 Run、`queued/pending`、`queued/published` 数据保持兼容；
3. `published + queued` 的完整绑定可以领取为 `running`，并发领取最多成功一次；
4. 绑定字段、原消息、输入摘要、profile hash、mode、版本或 Stream ID 任一不一致都不能领取；
5. `unknown/pending` 投递事实不能领取，不能被 Worker 改成 `published`；
6. 过期 queued Run 不调用 Agent，能按固定条件进入失败终态；期限之后不能成功收尾；
7. 异步 auto/documents 成功/失败收尾保留异步字段并符合状态触发器；
8. 异步 create_issue 可进入 `need_input`/`waiting_approval`，审批继续使用第六周已有路径；
9. queued、running、审批状态和终态之间不存在绕过触发器的非法迁移；
10. 终态写入后重复执行方法不会写第二条 assistant message、tool call 或 Issue；
11. 数据库收尾回滚或提交结果未知时不产生“已确认完成”的内存结论；
12. 迁移不允许修改异步 Run 的租户、创建者、会话、消息、模型、期限、摘要、审批人和投递事实。

### 6.3 真实 Redis 集成测试

仅在显式设置 `REDIS_TEST_ADDR` 时执行，使用专用 Stream、专用 Group 和唯一 Consumer Name：

1. 创建固定 Consumer Group 并从 `0` 读取已有 entry；
2. 读取固定字段、entry ID、Consumer Group Pending 和 `XACK`；
3. 同一消息领取后未 ACK 时能出现在 Pending，ACK 后从 Pending 中消失；
4. 终态重放只补 ACK，不产生第二次 Agent 调用；
5. 真实 Redis 连接失败、阻塞读取取消和 ACK 失败分类稳定；
6. 测试只清理自己的 Stream/Group/Consumer 资源，不执行共享实例 `FLUSHDB`。

真实 Redis 测试不覆盖网络分区、主从切换、Redis 持久化丢失、eviction、自动接管和跨版本兼容；这些属于第五阶段或独立环境验收。

### 6.4 Agent/身份外部边界

- Agent 测试继续使用 Fake LLM、Fake MCP 和 Fake 工具；不能把 Fake 模型通过写入数据库描述为真实模型成功；
- Worker 的数据库身份复查使用 Fake 只证明调用参数和授权分支，真实 PostgreSQL 身份状态另由集成测试验证；
- 本阶段不要求端到端 HTTP 异步提交，因为异步 HTTP 尚未实现。

## 7. 分步实施

每一步完成后汇报实际改动、验证命令、失败、未执行项和待补测试，停等 Owner 明确确认；“继续”只推进已确认的下一步。生产方法或函数代码本体超过 20 行时，关键步骤必须有中文注释，说明执行条件、业务目的、执行结果和失败处理。

| 步骤 | 交付 | 本步验证与待补项 |
| --- | --- | --- |
| 1 | 固定 Consumer Group、Consumer 配置、Redis 消费接口、entry 严格解码契约和稳定错误分类；不连接数据库执行任务。 | 跑配置、协议、Redis 客户端适配及既有包测试；记录真实 Redis、Worker 和数据库领取测试留到第 6 步。 |
| 2 | 新增 `0016_async_worker.sql`，允许异步 Run 的最小领取/执行/收尾迁移，保持异步绑定、投递事实和审批约束不可变。 | 跑迁移解析、格式、构建和既有 Store 测试；迁移数量相关断言暂时失败必须如实记录，不放宽旧约束掩盖失败。 |
| 3 | 新增 Store 的原子领取、Stream/快照/原消息核对、deadline 检查和固定失败收尾；新增按数据库绑定的 Worker 身份复查入口。 | 跑 Store/Auth 既有测试、编译、`vet`、格式检查；新增 Worker 集成测试留到第 6 步。 |
| 4 | 实现 Consumer Group 管理、`XREADGROUP`、Pending 摘要和 `XACK`；实现 Worker 单条消息控制流，但暂不接三种 Agent 执行分支。 | 跑无网络 Fake 测试和调用点扫描；记录执行收尾、崩溃窗口和真实 Redis 待补。 |
| 5 | 接入 `cmd/worker`，装配 Agent/MCP/工具/身份服务，完成 auto/documents/create_issue 三种分流和既有 Store 收尾；不加入自动接管或重试。 | 跑编译、`vet`、既有 Agent/审批测试和格式检查；记录完整集成测试留到第 6 步。 |
| 6 | 集中补齐 Store、Auth、Consumer、Worker、迁移和真实 Redis 测试，完成阶段验证并回填本文。 | 分列 Fake、PostgreSQL、真实 Redis、模型/MCP 真伪和未执行项；阶段复查前停等，不自动提交或进入第四阶段。 |

## 8. 验证命令

在仓库根目录逐条执行，使用绝对 Go 路径；测试默认不读取 `.env`，不连接未显式声明的 PostgreSQL、Redis 或 MCP。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
  WEEK6_MANUAL=0 PGVECTOR_TEST=0
)

git status --short --branch
git log -1 --oneline
env -u GOROOT GOTOOLCHAIN=local "$GO" version

env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly ./internal/auth ./internal/config ./internal/queue ./internal/store \
  -count=1 -timeout=20m

env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly -race -p 1 \
  ./internal/auth ./internal/config ./internal/queue ./internal/store \
  -count=1 -timeout=25m

env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
```

显式 PostgreSQL 集成测试：

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u REDIS_TEST_ADDR -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./internal/store ./internal/auth \
  -run '^TestIntegration(AsyncRun|AsyncDispatch|AsyncWorker|Migrate|StartRun|RunApproval|IssueReconciliation)|^Test.*BoundIdentity' \
  -count=3 -v -timeout=25m
```

显式 Redis 集成测试：

```bash
: "${REDIS_TEST_ADDR:?需要显式设置专用本机 Redis 测试地址}"
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race -p 1 ./internal/queue \
  -run '^TestIntegrationRedis(Consumer|Worker)$' -count=3 -v -timeout=15m
```

阶段完成时另执行：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly ./... -count=1 -timeout=30m
env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=35m
rg -n 'XREADGROUP|XACK|XPENDING|ClaimAsyncRun|RecheckBoundIdentity|cmd/worker|AsyncWorker' \
  internal cmd -g '*.go' -g '!*_test.go'
```

判定要求：

- 普通测试、race、vet、build、`go mod verify`、格式检查和 `git diff --check` 分别记录退出码；
- Skip、无匹配、只执行 `-list` 或未设置外部服务地址不能记为通过；
- Fake Redis、Fake Store、Fake Agent 和 Fake Identity 只能证明接口控制流，不能代替真实 Redis、PostgreSQL 或模型/MCP 验证；
- 必须实际命中成功领取、重复消息、过期、绑定损坏、权限撤销、三种执行分支、收尾失败、ACK 失败和 Worker 取消路径；
- 阶段结论只覆盖“Worker 消费与执行主链”；不把 `running + Pending` 描述为已恢复，不把单 Worker 验证描述成多 Worker 自动接管；
- 真实 Redis/PostgreSQL 资源清理完成后停等独立审查，不自动提交或拟定第四阶段方案。

## 9. 方案调整说明

相较第二阶段，第三阶段增加以下必要边界：

1. `published` 只能作为“可尝试消费”的投递事实，Worker 仍必须按 Stream ID、快照、原消息和摘要回数据库核对；
2. 异步 Run 必须允许 `queued -> running` 以及已有同步收尾/审批状态迁移，但所有异步绑定和投递事实保持不可变，不能用宽泛触发器放开任意状态跳转；
3. Worker 没有 HTTP Token，不能直接复用只接受 Context 身份的 `Recheck`；新增按数据库可信绑定复查当前身份的受控入口，并将任务期限作为后台执行上限而非凭证；
4. 只有数据库业务收尾确认后才 ACK；ACK 失败不能重跑模型，终态重放只补 ACK；
5. 领取后崩溃由 PostgreSQL `running` 与 Redis Pending 共同留下证据，本阶段不自动接管、不重试、不创建死信，避免在尚未有结果核对能力时重复副作用。

## 10. 第 4 步实施记录（2026-12-15）

本步完成第 4 步约定的 Worker 单条消息控制流，未进入第 5 步的 Agent 分流、业务收尾或 `cmd/worker` 装配。

### 10.1 实际改动

- 新增 `internal/queue/worker.go`。
- `Worker` 固定持有 Redis Consumer、Store、Stream、Consumer Group、Consumer Name、阻塞时间和单条批量大小。
- `EnsureGroup` 在读取前调用固定 Consumer Group 创建接口；`PendingSummary` 只读取 Pending 数量。
- `ConsumeOne` 使用 `XREADGROUP` 读取最多一条消息，空读返回 `no_message`，不把批量消息带入单条控制流。
- `ProcessMessage` 严格调用 `DecodeConsumerEntry`，再把解码后的固定字段映射到 `store.AsyncWorkerClaimParams`。
- `AlreadyHandled` 和过期收尾只有在 `XACK` 返回确认时才报告 `acked`；ACK 失败或未确认保持错误。
- `Claimed` 只报告已领取并保留 Pending，不调用 Agent、不写成功或失败业务结果。
- `ErrAsyncRunInProgress` 不重复执行，也不 ACK，保留 `running + Pending` 证据。
- 解析失败、绑定核对失败、`pending/unknown` 和其他 Store 错误均不 ACK。
- 将 `ConsumerRedis` 的读取接口收紧为 `ReadConsumerMessage`：Redis 适配层固定使用 `COUNT 1`，
  以 `found=false` 表示空读，并拒绝异常多条返回；Worker 不再承担批量列表的数量判断。

### 10.2 本步验证

已执行：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/queue/worker.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/queue ./internal/store ./internal/auth ./internal/config
git diff --check
```

结果：

- `internal/queue` 通过。
- `internal/auth` 通过。
- `internal/config` 通过。
- `internal/store` 唯一失败为既有迁移数量断言：实际嵌入迁移为 `16`，测试仍要求 `15`；该断言按本阶段第 6 步统一更新，本步未修改测试绕过失败。
- 未执行真实 Redis、PostgreSQL、Worker 主循环或 Agent 执行验证。

本步完成后停等 Owner 确认，不自动进入第 5 步。

## 11. 第 5 步实施记录（2026-12-15）

本步完成独立 Worker 入口、单 Worker 消费循环和三种 Agent 执行分流；新增单元测试、PostgreSQL/Redis
集成测试及迁移数量断言修正留到第 6 步。

### 11.1 实际改动

- 扩展 `internal/queue/worker.go`：
  - 增加 `WorkerExecutionStore`、`WorkerAgent` 和 `WorkerIdentity` 最小依赖边界。
  - `Claimed` 结果建立以数据库 `async_deadline_at` 为上限的任务 Context。
  - 使用 `RecheckBoundIdentity` 复查当前数据库账号、团队成员和角色，并通过 `auth.WithIdentity` 注入 Agent Context。
  - `auto` 调用 `Agent.Run`，`documents` 调用 `Agent.RunDocuments`。
  - `create_issue` 调用 `Agent.PrepareIssueDraft`，只进入 `need_input` 或 `waiting_approval`，不调用审批恢复或 Issue 写入工具。
  - 普通模式成功调用 `FinishRun`，确定 Agent 失败调用 `FailRun`；Issue 草拟分别调用
    `FinishIssueDraftNeedInput`、`PauseIssueRun` 或 `FailIssueDraft`。
  - 业务收尾成功后才 ACK；收尾失败、Worker 取消或 ACK 失败均保留 Pending。
  - 增加 `Run` 循环，单条消息错误不伪造成功，等待后继续消费；父 Context 取消时退出。
- 新增 `cmd/worker/main.go`：
  - 独立加载配置、JWT、PostgreSQL、迁移、身份服务、LLM、MCP、工具和 Redis。
  - 启动前校验 Worker 配置和模型配置，不监听 HTTP、不接收 HTTP Token。
  - 使用信号 Context 优雅停止消费；不猜测在途 Run 的结果。

### 11.2 本步验证

已执行：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/queue/worker.go cmd/worker/main.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./cmd/worker ./internal/queue ./internal/auth ./internal/config
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...
git diff --check
```

结果：

- `cmd/worker` 编译通过。
- `internal/queue`、`internal/auth`、`internal/config` 定向测试通过。
- 全量 `build` 和 `vet` 通过。
- 未执行真实 PostgreSQL、真实 Redis、模型/MCP 或 Worker 进程验收。
- 新增 Worker/Store/Auth/Redis 测试留到第 6 步；迁移总数旧断言仍待第 6 步统一更新。

本步完成后停等 Owner 确认，不自动进入第 6 步。

## 12. 第 6 步实施记录（2026-12-15）

本步集中补齐 Worker 消费主链的确定性测试，修复复查中发现的超时收尾和 Issue 失败收尾问题，并完成阶段级验证。

### 12.1 实际改动

- 新增 `internal/queue/consumer_test.go`：
  - 覆盖 Stream entry 缺字段、重复字段、未知字段、非法 Stream ID、版本、时间、模式和摘要；
  - 覆盖 `create_issue` 审批绑定必填；
  - 验证未知字段错误不回显问题正文。
- 扩展 `internal/queue/worker_test.go`：
  - 覆盖 `running` 重放不执行、不 ACK；
  - 覆盖身份复查失败按 `auto` 和 `create_issue` 分别写入正确失败收尾；
  - 覆盖 Issue 失败收尾失败时保留 Pending；
  - 覆盖 ACK 使用已解码的 Stream ID；
  - 覆盖普通模式和 Issue 模式在 deadline 到达后写入 `ASYNC_RUN_EXPIRED`，完成后才 ACK。
- 修复 `internal/queue/worker.go`：
  - Agent、身份复查或授权阶段确认任务 deadline 到达时，统一走固定超时失败收尾；
  - `create_issue` 的身份、权限和超时失败使用 `FailIssueDraft`，普通模式继续使用 `FailRun`；
  - 收尾失败仍不 ACK，避免丢失 Pending 证据。
- 更新 `internal/store/postgres_integration_test.go`，把 `0016_async_worker.sql` 纳入真实迁移版本清单。

### 12.2 验证结果

已执行并通过：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w cmd internal
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1 -timeout=30m
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race -p 1 ./... -count=1 -timeout=35m
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go mod verify
git diff --check
```

- 全量普通测试：通过。
- 全量 race：通过，未发现数据竞争。
- 全量 build：通过。
- 全量 vet：通过。
- `go mod verify`：通过。
- 格式检查和 `git diff --check`：通过。
- `DATABASE_TEST_URL` 未设置，真实 PostgreSQL 集成测试未执行。
- `REDIS_TEST_ADDR` 未设置，真实 Redis 集成测试未执行。
- Agent、MCP 和模型使用 Fake/既有单元测试边界，本阶段未执行真实供应商调用。

### 12.3 阶段边界

本阶段仅确认单 Worker 的消费、领取、执行、业务收尾和 ACK 主链。`running + Pending` 的自动发现、接管、重试、死信和网络故障恢复仍未实现，也未将 Fake 验证描述为真实 PostgreSQL/Redis 验收。
