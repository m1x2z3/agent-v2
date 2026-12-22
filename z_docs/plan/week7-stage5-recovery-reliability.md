# 第七周第五阶段：故障恢复与可靠性

- 基线：`main@8ab6728`。**第 5/6 阶段，方案已确认，实施 6/6 步已完成，等待阶段验收。**
- 依据：[第七周总体计划](agent-v2-mainline-first-17-weeks.md)、[第一阶段](week7-stage1-async-run-persistence.md)、[第二阶段](week7-stage2-redis-publisher.md)、[第三阶段](week7-stage3-worker-consumer.md)、[第四阶段](week7-stage4-async-api.md)及[协作约定](../../AGENTS.md)。
- 第七周共六个阶段：1. 异步任务契约与持久化；2. Redis Streams 与 Publisher；3. Worker 消费执行与 ACK；4. 异步 API 提交、查询、取消及审批衔接；**5. 故障恢复与可靠性**；6. 端到端验收。本文只展开第五阶段。
- 当前已具备：异步 Run 持久化、Publisher、单 Worker 消费执行、异步 HTTP 提交/查询/取消和审批衔接。
- 当前未具备：发布事实核对、Pending 具体消息读取、恢复证据持久化、故障记录查询和受控恢复入口。
- 本阶段不是“自动重试阶段”。任何无法证明副作用未发生的窗口都保留为待核对，不自动再次执行。

## 1. 目标与非目标

### 1.1 唯一目标

为已有异步 Run 主链增加最小、可审计、可重复核对的故障恢复能力：

1. 发现并记录 `pending + attempted_at`、`unknown`、`published` 但 Stream 证据缺失等投递窗口；
2. 通过 Redis publication marker 和 Stream entry 的正向证据，确认“消息确实已发布”，然后单向补写 PostgreSQL `published`；
3. 读取 Consumer Group 的具体 Pending 消息，识别 `running + Pending`、终态 + Pending、非法消息和绑定冲突；
4. 对已能证明安全的动作提供受控入口：
   - 仅对正向发布证据确认 `published`；
   - 仅对 `pending` 且尚未写入 `attempted_at` 的 Run 允许人工触发一次 Publisher；
   - 仅对数据库已确认终态且消息绑定完整的 Pending 消息补 ACK；
   - 对无法证明副作用安全的任务建立待核对记录，不重放 Agent、工具或 Issue 写入；
5. 保持数据库业务状态、异步投递状态和 Redis Pending 事实可分别查询，不用新的恢复字段替代既有 Run 状态机。

阶段演示目标：

- Publisher 在 Redis 已写入、PostgreSQL 回写未知后，恢复核对可以依据 marker 和 Stream entry 将 Run 补为 `published`，且不追加第二条 Stream 消息；
- `unknown` 且 Redis 没有正向证据时，恢复命令只产生 `publish_unconfirmed` 记录，不重发；
- Worker 在 `queued -> running` 后停止，扫描能记录 `worker_in_progress_unconfirmed`；恢复入口拒绝自动重新执行；
- 终态已提交但 ACK 丢失时，恢复入口在再次核对绑定后只补 `XACK`，不重复调用模型或工具；
- 非法或绑定冲突的 Pending 消息有固定死信记录，错误中不出现消息正文、工具数据或 Redis 原始诊断。

### 1.2 非目标

- 不实现自动重试、指数退避、重试次数、自动 `XAUTOCLAIM`、租约、Worker 心跳或多 Worker 自动接管。
- 不对 `unknown`、`pending + attempted_at` 或“找不到 marker”的情况自动重发；Redis 缺少正向证据不等于可以证明没有副作用。
- 不自动把 `running + Pending` 改为 `queued`、`failed` 或 `canceled`，不再次执行 Agent、模型、工具、审批恢复或 Issue 写入。
- 不引入 Kafka、通用 Outbox/Inbox、事件溯源、Checkpoint/Replay、通用调度器或第二套业务状态机。
- 不改变现有 `RunStatus`、`AsyncDispatchStatus`、Publisher Lua 脚本、Worker 执行分流和审批状态机的含义。
- 不新增公开 HTTP 恢复 API，不允许普通业务用户通过 Run 取消接口或查询接口执行恢复操作。
- 不把 Redis 的 Pending 数量当作数据库状态，不把数据库 `running` 当作业务执行已成功。
- 不覆盖 Redis 主从切换、持久化丢失、eviction、网络分区、跨版本兼容和生产多实例拓扑；这些需要单独环境验收或后续可靠性专项。
- 不存储或输出 Question、Prompt、Answer、完整模型输出、工具参数/结果、JWT、MCP Token、数据库 DSN、Redis 密码或幂等键。

## 2. 设计决策与核心契约

### 2.1 恢复记录不是第二套任务状态

现有字段继续是权威事实：

```text
agent_runs.status
  -> 业务执行状态：queued/running/waiting_approval/.../终态

agent_runs.async_dispatch_status
  -> Redis 投递事实：pending/published/unknown

Redis Consumer Group Pending
  -> 消费领取与 ACK 事实

async_recovery_cases
  -> 只记录核对证据、故障分类和受控动作结果
```

`async_recovery_cases` 不能驱动业务执行，也不能覆盖上述三个事实。它只用于：

- 让故障经过进程重启后仍可查询；
- 防止同一故障被重复记录成无限多条；
- 保存固定分类和安全动作的审计结果；
- 为第六阶段端到端验收提供可核对的故障证据。

### 2.2 恢复记录模型

新增迁移 `0018_async_recovery.sql`，创建 `async_recovery_cases`，并只放开投递事实的单向
`unknown -> published` 证据确认迁移；不改变 Run 业务状态机。建议字段如下：

| 字段 | 约束 | 含义 |
| --- | --- | --- |
| `case_id` | 主键，服务端生成 | 恢复记录 ID，不接受命令行传入 |
| `dedupe_key` | 唯一，小写 SHA-256 | 由固定分类、租户、Run、Stream ID 计算，避免重复扫描重复建记录 |
| `tenant_id` | 可空；非空时必须有 `run_id` | 从已核对的数据库/消息绑定取得 |
| `run_id` | 可空 | 能够核对到 Run 时保存；不能核对时为空 |
| `stream_id` | 可空，符合 Redis Stream ID 格式 | 只保存消息 ID，不保存正文 |
| `kind` | 固定枚举 | 故障类别，不接受自由文本 |
| `state` | `open`、`awaiting_review`、`resolved` | 当前记录是否仍待处置 |
| `dispatch_status` | 可空，固定为三种投递状态 | 发现时的数据库投递事实 |
| `pending_idle_ms` | 可空且非负 | 发现 Pending 时保存空闲时间摘要 |
| `delivery_count` | 可空且非负 | 发现 Pending 时保存 Redis 投递次数 |
| `observed_at` | 数据库时间 | 最近一次观察时间 |
| `resolved_at` | 可空 | 受控动作完成时间 |

`kind` 只允许以下值：

```text
publish_unconfirmed
publication_confirmed
publication_conflict
published_stream_missing
worker_in_progress_unconfirmed
worker_running_without_pending
terminal_pending
invalid_stream_entry
stream_binding_conflict
orphan_stream_entry
```

表中不增加 `detail`、`raw_error`、`payload`、`question` 或 JSON 诊断列。不能表达为固定分类的底层错误不写入恢复表，只返回稳定错误并保留原始事实不变。

### 2.3 Redis 正向发布核对

新增 Redis 适配层的受控接口，不暴露任意命令：

```go
type RecoveryRedis interface {
    GetPublicationMarker(context.Context, string, string) (string, bool, error)
    ReadStreamEntry(context.Context, string, string) (RedisStreamMessage, bool, error)
    ListPendingMessages(context.Context, string, string, int) ([]RedisPendingMessage, error)
}
```

`RedisPendingMessage` 只包含：

```text
StreamID
Consumer
Idle
Deliveries
```

具体规则：

1. `GetPublicationMarker` 使用现有固定 `publicationKey(tenantID, runID)` 规则，不接受调用方提供 Redis key；
2. marker 必须是合法 Stream ID；非法 marker 只能形成 `publication_conflict`，不能被当作已发布；
3. `ReadStreamEntry` 只按固定 Stream 和合法 Stream ID 读取一条 entry，不能返回任意 Redis 原始回复；
4. marker 对应 entry 必须通过 `DecodeConsumerEntry`，并与 PostgreSQL 恢复快照逐项比较：租户、Run、会话、消息、请求、创建者、模式、模型、版本、期限、两个摘要、审批绑定和 Stream ID；
5. marker 和 entry 都存在且完整匹配时，才是正向发布证据；
6. marker 缺失、entry 缺失、entry 非法或绑定冲突均不能证明“未发布”，只能记录待核对或冲突；
7. 不扫描全量 Stream 正文寻找 Run，不把 Stream 中的任何正文或未知字段写入恢复表。

### 2.4 PostgreSQL 恢复快照和单向确认

新增 Store 只读快照方法，例如：

```go
GetAsyncRecoverySnapshot(
    context.Context,
    tenantID string,
    runID string,
) (AsyncRecoverySnapshot, error)
```

返回值只包含恢复所需的固定标量：

- Run 状态和模式；
- 异步投递状态、Stream ID、`attempted_at`、`published_at`；
- 租户、Run、会话、用户消息、请求和创建者 ID；
- 模型、版本、期限、输入摘要、profile 摘要和审批人 ID；
- 不返回 Question、审批提案正文、模型结果、工具参数或工具结果。

新增单向确认方法，例如：

```go
ConfirmAsyncPublishFromEvidence(
    context.Context,
    tenantID string,
    runID string,
    streamID string,
) (bool, error)
```

仅允许：

```text
queued + pending  + attempted_at != NULL -> published
queued + unknown  + attempted_at != NULL -> published
```

并要求原有 `async_stream_id`、`async_published_at` 仍为空、Stream ID 合法、绑定未改变。方法只能写入 `async_stream_id` 和发布确认时间，不能改变 Run 业务状态、期限、摘要或审批绑定。已是 `published` 时只返回已确认，不覆盖原事实。

`pending + attempted_at = NULL` 不通过该方法确认，因为它没有已发起 Redis 写命令的数据库事实；该状态只能由受控入口显式触发一次既有 Publisher。

### 2.5 Pending 发现和 Worker 崩溃证据

恢复扫描固定使用：

```text
XPENDING stream group - + limit
  -> 只取得 ID、consumer、idle、deliveries
XRANGE stream id id
  -> 读取对应固定字段
DecodeConsumerEntry
  -> 取得安全的定位/核对字段
Store.GetAsyncRecoverySnapshot
  -> 读取 PostgreSQL 权威状态
```

扫描不执行 `XCLAIM`、`XAUTOCLAIM`、`XACK` 或模型调用。

`ASYNC_RECOVERY_PENDING_IDLE` 是服务端配置的正数观察阈值。只有 Pending 空闲时间达到阈值时，才把 `running + Pending` 记录为 `worker_in_progress_unconfirmed`；较新的 Pending 只计入本次报告，不把正在执行的任务误报为崩溃。

以下情况必须记录：

| 数据库状态 | Redis 证据 | 记录与动作 |
| --- | --- | --- |
| `pending/unknown`，尝试已开始 | marker + entry 完整匹配 | `publication_confirmed`；受控 `reconcile` 可单向补 `published` |
| `pending/unknown`，尝试已开始 | 无正向证据 | `publish_unconfirmed`，保持原状态，不重发 |
| `pending/unknown` | marker/entry 不合法或绑定不一致 | `publication_conflict`，保持原状态，不执行 |
| `published` | 已知 Stream ID 缺失或不匹配 | `published_stream_missing`，保持 `published`，不降级 |
| `running` | 对应 Stream entry Pending 且达到阈值 | `worker_in_progress_unconfirmed`，不接管、不重放 |
| `running` | 达到阈值但没有对应 Pending | `worker_running_without_pending`，不猜测成功/失败 |
| `succeeded/failed/canceled/need_input/waiting_approval/pending_verification` | 对应 entry 仍 Pending | `terminal_pending`，只允许核对后补 ACK |
| 任意消息 | 缺字段、重复字段、未知字段或无法绑定 Run | `invalid_stream_entry` / `stream_binding_conflict` / `orphan_stream_entry`，不执行 |

### 2.6 受控恢复入口

新增可信本机维护命令 `cmd/async-recovery`。它不自动迁移数据库，不接受业务 Token，不是普通 HTTP API；操作者必须已经拥有目标 PostgreSQL 和 Redis 的受控连接配置。

命令只提供以下动作：

```text
async-recovery scan
async-recovery reconcile
async-recovery inspect -tenant-id <id> -run-id <id>
async-recovery publish-unattempted -tenant-id <id> -run-id <id>
async-recovery ack-terminal -tenant-id <id> -run-id <id>
```

动作边界：

1. `scan`：只扫描并输出固定分类计数；可以写入/更新恢复记录，但不改变 Run 或 Redis Pending；
2. `reconcile`：执行唯一允许的自动安全动作：
   - 正向 marker + entry 证据完整匹配时补 `published`；
   - 终态 Run 的 Pending entry 完整匹配时补 `XACK`；
   - 其他情况只记录，不重发、不接管、不执行；
3. `inspect`：读取单个 Run 的安全恢复快照和关联记录；不输出正文、提案、工具数据或 Redis 原始错误；
4. `publish-unattempted`：仅允许 `queued + pending + attempted_at=NULL`，调用现有 `Publisher.PublishAsyncRun` 一次；若 Publisher 抢占后结果未知，保持既有 `unknown` 事实并记录 `publish_unconfirmed`；
5. `ack-terminal`：仅允许数据库已确认终态、Stream entry 完整绑定且仍在当前 Consumer Group Pending 中；ACK 未确认时保持记录为 `open`；
6. 不提供 `retry-unknown`、`requeue-running`、`claim-pending`、`force-fail` 或 `force-success` 命令。

命令输出只返回稳定状态、计数和必要的 Run/Stream 标识，不返回 Question、Prompt、Answer、幂等键、凭证、DSN、密码、原始错误、Redis 地址或消息字段。

## 3. 调用链与数据流

### 3.1 投递事实核对

```text
cmd/async-recovery reconcile
  -> Store.ListAsyncRecoveryCandidates
  -> 对 pending/unknown/published 读取固定恢复快照
  -> Redis.GetPublicationMarker(固定 publication key)
  -> Redis.ReadStreamEntry(固定 stream + marker)
  -> DecodeConsumerEntry
  -> 与 PostgreSQL 快照逐字段比较
  -> 完整匹配：Store.ConfirmAsyncPublishFromEvidence
  -> 不匹配/无证据：Store.UpsertAsyncRecoveryCase
```

数据库更新失败、提交结果未知或 Redis 读取失败时，不猜测结果，不把恢复记录标成 `resolved`。

### 3.2 Pending 核对

```text
cmd/async-recovery scan/reconcile
  -> Redis.ListPendingMessages(固定 stream/group)
  -> ReadStreamEntry(每个 Pending ID)
  -> DecodeConsumerEntry
  -> Store.GetAsyncRecoverySnapshot(tenant_id, run_id)
  -> 比较 Stream ID、绑定、状态和投递事实
  -> 写入固定恢复分类
  -> 仅 terminal + 完整绑定允许 ack-terminal/reconcile 补 ACK
```

恢复服务不把 Pending entry 交给 `Worker.ProcessMessage`，避免扫描过程意外调用 Agent 或改变 `queued -> running`。

### 3.3 不确定窗口

```text
pending + attempted_at / unknown + 无正向 Redis 证据
  -> 记录 publish_unconfirmed
  -> 保持原数据库事实
  -> 禁止自动发布和重放
```

```text
running + Pending 达到观察阈值
  -> 记录 worker_in_progress_unconfirmed
  -> 保持 running 和 Pending
  -> 禁止自动接管、重置、失败收尾和再次执行
```

## 4. 失败路径与安全边界

| 情况 | 必须观察到的行为 |
| --- | --- |
| Redis 不可用 | 扫描/核对返回固定 Redis 故障分类；不修改 Run，不把未核对记录标成已解决 |
| marker 不存在 | 不能证明未发布；`pending + attempted_at`/`unknown` 保持原状态并记录 `publish_unconfirmed` |
| marker 存在但 Stream entry 缺失 | 记录 `publication_conflict` 或 `published_stream_missing`；不回滚 `published`，不重发 |
| Stream entry 非法 | 不调用 Worker，不 ACK；记录固定死信分类，不回显正文 |
| Stream 与数据库绑定不一致 | 不执行、不 ACK、不修正数据库或消息；记录 `stream_binding_conflict` |
| `unknown` 有完整正向证据 | 只允许单向补写 `published`；不新增 Stream entry |
| `pending + attempted_at=NULL` | 只有显式 `publish-unattempted` 才允许调用一次 Publisher；失败后按既有事实分类 |
| `pending + attempted_at!=NULL` | 不允许 `publish-unattempted`，只能核对或待人工复核 |
| `running + Pending` 未达到观察阈值 | 只报告近期 Pending，不记录为崩溃，不接管 |
| `running + Pending` 达到观察阈值 | 记录待核对，不改状态，不重放 Agent、工具或写操作 |
| 终态 + Pending | 先重新核对 Stream/数据库绑定，确认后才补 ACK；ACK 失败保留 Pending |
| 运行中任务没有 Pending | 记录 `worker_running_without_pending`，不猜测执行结果 |
| Store 补写提交结果未知 | 保持原事实并保留 `open/awaiting_review`，不重复调用同一恢复动作 |
| 恢复记录重复扫描 | 使用固定 `dedupe_key` 更新观察时间和摘要，不产生重复记录 |
| 维护命令参数非法 | 在连接数据库/Redis前拒绝，错误不回显原始参数或配置 |
| 操作者取消命令 | 不因取消而伪造已恢复；已提交动作按结果未知处理，要求后续 `inspect` |

## 5. 改动文件

### 5.1 生产代码与迁移

| 文件 | 职责 |
| --- | --- |
| 新增 `internal/store/migrations/0018_async_recovery.sql` | 创建固定字段的恢复记录表；不改 Run 状态机，不增加自动重试字段 |
| 新增 `internal/store/async_recovery.go` | 恢复快照、正向投递确认、恢复记录的幂等写入/查询和终态核对 |
| `internal/store/store_test.go`、`internal/store/postgres_integration_test.go` | 更新迁移清单和版本断言，最后一步补恢复表集成验证 |
| `internal/queue/redis_client.go` | 增加 publication marker、Stream entry 和 Pending 摘要读取的受控适配 |
| 新增 `internal/queue/recovery.go` | 定义 Redis 恢复边界、Pending 安全类型和固定 Stream/marker 核对辅助 |
| `internal/queue/consumer.go`、`internal/queue/protocol.go` | 复用严格消息解码和固定协议校验，不扩展到任意 Redis 命令 |
| 新增 `internal/recovery/service.go` | 编排 PostgreSQL 快照、Redis 证据和唯一安全恢复动作；不调用 Agent |
| 新增 `cmd/async-recovery/main.go` | 可信本机 `scan/reconcile/inspect/publish-unattempted/ack-terminal` 入口 |
| `internal/config/config.go`、新增 `internal/config/async_recovery.go`、`.env.example` | 增加 Pending 观察阈值、扫描上限和固定维护配置校验 |
| `README.md` | 记录恢复命令、事实边界、未知结果不重发和不支持自动接管的限制 |

### 5.2 明确不改

- 不改 `internal/httpapi` 的公开异步接口和取消语义；
- 不改 `internal/queue/publisher.go` 的一次性投递边界和 Lua 去重脚本；
- 不改 `internal/queue/worker.go` 的 Agent 执行、ACK 和 `running + Pending` 行为；
- 不改 `internal/store/async_worker.go` 的领取状态机和审批恢复链；
- 不新增 HTTP 恢复路由、租约表、重试字段、死信 Stream、Outbox/Inbox 或事件表；
- 不修改 `internal/agent`、`internal/auth` 的业务执行和权限状态机。

## 6. 分步实施步骤

本阶段共 6 步。生产代码先分步实现；新增和调整的单元测试、PostgreSQL/Redis 集成测试及完整验收统一放在第 6 步。第 1～5 步只运行受影响的既有测试、格式、编译和静态检查，并记录待补测试清单。每完成一步停下，等待 Owner 明确“继续”。

### 第 1 步：冻结恢复数据模型和 Store 契约

- 新增 `0018_async_recovery.sql`，创建固定字段的 `async_recovery_cases`，并放开
  `unknown -> published` 的单向证据确认；
- 实现 `AsyncRecoverySnapshot`、恢复分类/状态常量、恢复记录幂等写入与安全查询；
- 实现 `GetAsyncRecoverySnapshot` 和 `ConfirmAsyncPublishFromEvidence`；
- 只允许单向补写 `published`，不接触 Redis、不接入命令入口；
- 更新迁移装载清单的待补测试记录。

待补测试：迁移登记、恢复表约束、重复记录去重、`pending/unknown -> published` 的条件更新、已发布/已领取/终态拒绝和敏感字段不落库。

### 第 2 步：实现 Redis 正向证据和 Pending 读取

- 在 `internal/queue` 增加读取 publication marker、按 ID 读取 Stream entry、列出 Pending 摘要的最小接口；
- 复用固定 publication key 和 `DecodeConsumerEntry`，拒绝任意 key、Stream、命令或字段；
- 将 Redis 原始错误转换为稳定分类，不输出地址、密码、原始回复或消息正文；
- 不在本步改变 Run，不 ACK，不调用 Worker。

待补测试：marker 缺失/非法、entry 缺失/多条、Pending 元数据解析、连接失败和字段脱敏。

### 第 3 步：实现发布事实核对和有界补写

- 新增 `internal/recovery/service.go` 的投递核对流程；
- 对 `pending + attempted_at`、`unknown` 和 `published` 读取数据库快照，检查 marker、entry 和完整绑定；
- 完整正向证据只调用 `ConfirmAsyncPublishFromEvidence`；没有正向证据只写 `publish_unconfirmed`；
- 对 `pending + attempted_at=NULL` 暴露受控的一次性 `PublishUnattempted` 方法，复用现有 Publisher，不复制发布逻辑；
- 不实现 `retry-unknown`，不因 Redis 查询不到消息而重发。

待补测试：发布已确认、未知后确认、无证据、冲突、Stream 缺失、补写失败和 Publisher 结果未知。

### 第 4 步：实现 Worker Pending 扫描和死信记录

- 扫描固定 Consumer Group 的 Pending 摘要和对应 Stream entry；
- 按观察阈值识别近期 Pending、`running + Pending`、终态 + Pending、无 Pending 的 running、非法消息和绑定冲突；
- 写入 `worker_in_progress_unconfirmed`、`terminal_pending`、`worker_running_without_pending`、`invalid_stream_entry`、`stream_binding_conflict` 或 `orphan_stream_entry`；
- 扫描过程不得调用 `ProcessMessage`、`XCLAIM`、`XAUTOCLAIM`、`XACK`、Agent 或工具；
- 记录必须只包含固定分类和安全元数据，不保存消息字段正文。

待补测试：Pending 空闲阈值、终态识别、running 证据、非法消息、跨租户/绑定冲突、重复扫描和无敏感数据记录。

### 第 5 步：接入可信恢复命令和安全动作

- 新增 `cmd/async-recovery`，实现 `scan`、`reconcile`、`inspect`、`publish-unattempted`、`ack-terminal`；
- `reconcile` 只执行正向发布确认和终态补 ACK；
- `publish-unattempted` 只允许没有 `attempted_at` 的 queued Run，且只尝试一次；
- `ack-terminal` 重新核对完整绑定后才 ACK；ACK 未确认不标记解决；
- 不提供未知结果重发、running 接管、强制失败、强制成功和手工改状态命令；
- 更新 `.env.example`、README 和命令帮助文本，明确维护命令不自动迁移、不接受业务 Token。

待补测试：参数拒绝、命令输出脱敏、动作权限边界、重复执行幂等、取消/超时后的结果未知处理和真实子进程退出码。

### 第 6 步：集中补齐测试并完成阶段验证

- 新增/调整 Store、Queue、Recovery、Config 和 CLI 的确定性测试，覆盖成功路径及关键失败路径；
- 新增显式 PostgreSQL 集成测试：0018 迁移、恢复表约束、正向补写、重复扫描、终态核对和并发条件更新；
- 新增显式 Redis 集成测试：marker/Stream entry 核对、Pending 元数据、终态补 ACK、连接失败和专用资源清理；
- 新增真实 `cmd/async-recovery` 子进程测试，使用隔离 PostgreSQL/Redis，验证取消、退出码和敏感输出；
- 执行第 8 节全部命令，回填本方案实际证据、未执行项和限制；通过阶段审查前不提交、不推送、不进入第六阶段。

## 7. 测试范围

### 7.1 Store 和迁移

覆盖：

1. `0018` 从 `0017` 升级、重复迁移、checksum、失败回滚和历史 Run 不变；
2. 恢复表的固定枚举、非负计数、Stream ID 格式、租户/Run 配对和唯一 `dedupe_key`；
3. `pending/unknown + attempted_at` 的正向补写，已 `published` 的幂等读取，以及 running/终态/无尝试状态的拒绝；
4. 补写和恢复记录并发时最多一个调用改变投递事实；
5. 恢复记录不保存 Question、Prompt、Answer、工具数据、凭证、DSN、密码或幂等键；
6. `GetAsyncRecoverySnapshot` 不返回消息正文、审批提案或模型/工具结果。

### 7.2 Queue/Redis

覆盖：

1. publication marker key 只能由固定 tenant/Run 规则生成；
2. marker 缺失、非法、entry 缺失、entry 多条、entry 字段非法和绑定冲突；
3. Pending ID、Consumer、Idle、Deliveries 的解析和上限；
4. 读取错误只返回稳定分类，不回显 Redis 原始诊断；
5. 终态消息只补 ACK，不执行 Agent；
6. `running + Pending` 不调用 `XACK`、`XCLAIM`、`XAUTOCLAIM` 或执行入口。

### 7.3 Recovery Service

覆盖：

1. 发布正向证据补写 `published`；
2. 无证据保持 `pending/unknown` 并记录 `publish_unconfirmed`；
3. `published` Stream 缺失只记录，不降级、不重发；
4. Pending 观察阈值区分近期消息和待核对消息；
5. 非法、孤儿和绑定冲突消息只记录固定死信分类；
6. `reconcile` 只执行正向补写和终态 ACK；
7. 未尝试 Run 的显式一次发布，及发布结果未知后的不重发；
8. 数据库提交结果未知、Redis ACK 结果未知和 Context 取消不伪造解决结果。

### 7.4 CLI/进程

覆盖：

1. 子命令、参数、重复参数、上限和缺少配置在连接外部依赖前失败；
2. `scan`、`inspect`、`reconcile` 输出只包含固定状态、计数和必要标识；
3. `publish-unattempted`、`ack-terminal` 的允许/拒绝边界；
4. 维护命令不自动迁移数据库、不读取业务 Token、不调用 Agent/模型/MCP；
5. 子进程正常退出、外部连接失败、取消和输出断管的退出码及安全错误。

Fake Store/Redis 只能证明控制流和错误分类；真实 PostgreSQL/Redis/子进程验证必须单独报告，不能把 Fake 结果描述为真实可靠性验收。

## 8. 验证命令

在仓库根目录逐条执行，Go 使用固定绝对路径。默认测试不读取开发 `.env`，不连接未显式声明的 PostgreSQL、Redis、MCP 或真实模型。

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
  "$GO" test -mod=readonly ./internal/config ./internal/queue ./internal/recovery ./internal/store ./cmd/async-recovery \
  -count=1 -timeout=25m

env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly -race -p 1 \
  ./internal/config ./internal/queue ./internal/recovery ./internal/store ./cmd/async-recovery \
  -count=1 -timeout=30m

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
  "$GO" test -mod=readonly -race -p 1 ./internal/store ./internal/recovery ./cmd/async-recovery \
  -run '^TestIntegration(AsyncRecovery|AsyncRun|AsyncDispatch|AsyncWorker|Migrate)$' \
  -count=3 -v -timeout=30m
```

显式 Redis 集成测试：

```bash
: "${REDIS_TEST_ADDR:?需要显式设置专用本机 Redis 测试地址}"
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race -p 1 ./internal/queue ./internal/recovery ./cmd/async-recovery \
  -run '^TestIntegrationRedis(Recovery|Consumer|Publisher)$' \
  -count=3 -v -timeout=20m
```

阶段完成时另执行：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly ./... -count=1 -timeout=35m
env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=40m
rg -n 'AsyncRecovery|GetPublicationMarker|ListPendingMessages|ConfirmAsyncPublishFromEvidence|async-recovery|worker_in_progress_unconfirmed' \
  internal cmd z_docs -g '*.go' -g '*.md' -g '!*_test.go'
```

判定要求：

- 普通测试、race、vet、build、`go mod verify`、格式检查和 `git diff --check` 分别记录退出码；
- 无匹配测试、Skip 或只执行 `-list` 不能记为真实集成通过；
- 未设置 `DATABASE_TEST_URL` 或 `REDIS_TEST_ADDR` 时，分别明确写“未执行”，不写“通过”；
- 必须实际覆盖正向发布确认、无证据不重发、Pending 发现、终态补 ACK、`running + Pending` 不接管、非法消息和绑定冲突；
- 真实 Redis 测试只使用专用 Stream/Group/Consumer 资源，不执行共享实例 `FLUSHDB`；
- Fake 结果不能冒充真实 PostgreSQL、真实 Redis 或真实模型/MCP 验收。

## 9. 阶段完成标准与后续边界

本阶段完成标准：

1. `pending + attempted_at`、`unknown`、`published` 缺失证据和 Pending 消息均可被发现并形成固定恢复记录；
2. 只有完整正向 Redis 证据能补写 `published`；
3. 未尝试任务可以由可信维护入口显式触发一次发布，未知结果不会再次发送；
4. 终态 Pending 可以在重新核对后补 ACK；
5. `running + Pending` 只形成待核对证据，不自动接管、不重放、不伪造结果；
6. 恢复记录、CLI 错误和测试输出均不泄露敏感数据；
7. Fake、PostgreSQL、Redis、进程级验证和未执行项均被分开记录。

第六阶段只做第七周端到端验收、故障复演和总体审查材料，不在第六阶段新增恢复机制。以下能力仍不属于本阶段：

- Redis 主从/持久化/网络分区下的自动恢复；
- 多 Worker 租约、自动接管和公平调度；
- 业务副作用的 exactly-once 保证；
- 自动重试策略、退避、限流和死信投递系统；
- 线上监控、告警、指标平台和长期审计系统。

本方案写入后停止，等待 Owner 确认；未获实施授权前不修改生产代码、不运行实现步骤、不提交或推送。

## 10. 第 1 步实施记录

本步完成恢复数据模型和 Store 最小契约，未接入 Redis、Worker、HTTP 或维护命令。

### 10.1 实际改动

- 新增 `internal/store/migrations/0018_async_recovery.sql`：
  - 创建 `async_recovery_cases`；
  - 固定恢复分类、记录状态、投递状态和非负 Pending 摘要约束；
  - 增加唯一 `dedupe_key` 和按状态/Run 查询索引；
  - 只放开 `unknown -> published` 的单向投递事实确认，不改变 Run 业务状态迁移。
- 新增 `internal/store/async_recovery.go`：
  - 增加脱敏的 `AsyncRecoverySnapshot`；
  - 增加恢复记录分类、幂等写入和解决入口；
  - 增加 `ConfirmAsyncPublishFromEvidence`，只允许已有尝试事实补写 `published`；
  - 不读取或保存 Question、Prompt、Answer、工具数据、凭证或 Redis 原始诊断。
- 未修改既有测试断言；迁移数量和 PostgreSQL 集成清单按第 6 步统一适配。

### 10.2 本步验证

已执行：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/store/async_recovery.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/store ./internal/config ./internal/queue
git diff --check
```

结果：

- `internal/config`：通过。
- `internal/queue`：通过。
- `internal/store`：失败，原因是既有 `TestEmbeddedMigrationsAreUsable` 仍要求 17 个迁移，当前嵌入迁移已为 18 个；本步未修改该断言，避免提前补阶段末测试。
- 未执行真实 PostgreSQL、Redis、恢复命令或进程级验证。

本步完成后停等 Owner 确认，不自动进入第 2 步。

## 11. 第 2 步实施记录

本步完成 Redis 正向发布证据和 Pending 摘要的受控读取，未修改 Run、未执行 ACK、未调用 Worker。

### 11.1 实际改动

- 修改 `internal/queue/protocol.go`：
  - 增加 `RecoveryRedis` 最小接口；
  - 只暴露 publication marker、单条 Stream entry 和 Pending 摘要读取。
- 修改 `internal/queue/redis_client.go`：
  - 增加固定 `publicationKey(tenantID, runID)` 的 marker 读取；
  - 增加按合法 Stream ID 使用 `XRANGE` 读取单条 entry；
  - 增加使用 `XPENDING ... - + limit` 读取 `StreamID`、Consumer、Idle、Deliveries；
  - 限制 Stream、Group、Consumer、租户和 Run 标识的输入格式及 Pending 上限；
  - Redis 原始错误统一转换为稳定错误，不回显地址、密码、原始回复或消息正文；
  - 复用已有 Stream ID 校验和固定字段解码边界。
- 未新增正式测试；按阶段约定统一在第 6 步补齐。

### 11.2 本步验证

已执行并通过：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/queue/redis_client.go internal/queue/protocol.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/queue
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/queue
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/queue -count=1
git diff --check
```

未执行真实 Redis 集成测试，原因是未提供专用 `REDIS_TEST_ADDR`；本步不把 Fake 或既有 Queue 单元测试描述为真实 Redis 验收。

本步完成后停等 Owner 确认，不自动进入第 3 步。

## 12. 第 3 步实施记录

本步完成发布事实核对和有界补写，未实现 Pending 扫描、ACK、Worker 接管或维护命令。

### 12.1 实际改动

- 新增 `internal/recovery/service.go`：
  - 增加恢复服务及最小 Store、Publisher、Redis 边界；
  - `ReconcilePublish` 读取 PostgreSQL 快照，核对 marker、Stream entry 和固定绑定字段；
  - 只有完整正向证据才调用 `ConfirmAsyncPublishFromEvidence`；
  - marker 缺失、entry 缺失、entry 非法或绑定不一致时只写固定恢复分类，不重发；
  - 已 `published` 的 Run 只做证据完整性核对，不降级数据库状态；
  - `PublishUnattempted` 仅允许 `queued + pending + attempted_at=NULL`，复用现有 Publisher 一次；
  - Publisher 返回未知结果时写入 `publish_unconfirmed`，不再次调用 Publisher；
  - 结果和错误不包含消息正文、Redis 原始诊断或其他敏感字段。
- 未新增正式测试；按阶段约定统一在第 6 步补齐。

### 12.2 本步验证

已执行并通过：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/recovery/service.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/recovery ./internal/queue ./internal/store
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/recovery ./internal/queue ./internal/store
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/queue ./internal/recovery -count=1
git diff --check
```

`internal/recovery` 当前无正式测试文件；命令输出的 `[no test files]` 不计为测试覆盖。

未执行真实 PostgreSQL、Redis 或恢复命令验证，原因是本步尚未接入命令入口且未提供专用外部测试配置。

本步完成后停等 Owner 确认，不自动进入第 4 步。

## 13. 第 4 步实施记录

本步完成 Worker Pending 扫描和固定故障记录，未执行 ACK、XCLAIM、XAUTOCLAIM、Worker、Agent 或工具调用。

### 13.1 实际改动

- 修改 `internal/store/async_recovery.go`：
  - 增加 `ListAsyncRecoveryRunning`；
  - 只返回异步 `running` Run 的租户和 Run ID，不读取正文或执行结果。
- 修改 `internal/recovery/service.go`：
  - 增加 `ScanPending`；
  - 读取固定 Stream/Consumer Group 的 Pending 摘要和对应 Stream entry；
  - 复用 `DecodeConsumerEntry` 严格拒绝非法字段、重复字段和未知字段；
  - 核对消息与 PostgreSQL 快照的租户、Run、会话、消息、请求、模型、摘要、审批绑定及 Stream ID；
  - 终态 + Pending 记录 `terminal_pending`；
  - `running + Pending` 仅在达到空闲阈值时记录 `worker_in_progress_unconfirmed`，近期消息只计数；
  - 没有对应 Pending 的 `running` Run 记录 `worker_running_without_pending`；
  - 非法、孤儿和绑定冲突分别记录固定分类；
  - 扫描过程不改变 Redis Pending 和 Run 状态。
- 未新增正式测试；按阶段约定统一在第 6 步补齐。

### 13.2 本步验证

已执行并通过：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/store/async_recovery.go internal/recovery/service.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/recovery ./internal/queue ./internal/store
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/recovery ./internal/queue ./internal/store
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/queue ./internal/recovery -count=1
git diff --check
```

`internal/recovery` 当前无正式测试文件；命令输出的 `[no test files]` 不计为测试覆盖。

未执行真实 PostgreSQL、Redis 或 Worker 故障复演，原因是本步尚未接入维护命令且未提供专用外部测试配置。

本步完成后停等 Owner 确认，不自动进入第 5 步。

## 14. 第 5 步实施记录

本步接入可信本机恢复命令和两类受控安全动作，未提供未知结果重试、运行中接管、强制成功或强制失败。

### 14.1 实际改动

- 新增 `cmd/async-recovery/main.go`：
  - 增加 `scan`、`reconcile`、`inspect`、`publish-unattempted`、`ack-terminal`；
  - 参数在连接 PostgreSQL/Redis 前校验；
  - 不读取业务 Token、不自动迁移数据库；
  - 输出只包含固定状态、计数和必要定位标识。
- 修改 `internal/recovery/service.go`：
  - 增加 `AckTerminal`；
  - 重新读取终态 Run、Pending 摘要和 Stream entry，完整绑定核对后才执行单条 ACK；
  - ACK 未确认时不解决恢复记录；
  - ACK 成功后才把对应 `terminal_pending` 记录标记为 resolved。
- 修改 `internal/queue/protocol.go`：
  - `RecoveryRedis` 增加受控单条 ACK 边界。
- 修改 `internal/config/config.go`、`internal/config/redis.go`、`internal/config/config_test.go`：
  - 增加 `ASYNC_RECOVERY_PENDING_IDLE`，默认 `1m`；
  - 增加 `ASYNC_RECOVERY_PENDING_LIMIT`，范围 `1～1000`，默认 `1000`。
- 修改 `.env.example` 和 `README.md`：
  - 记录恢复阈值、扫描上限、命令用法和安全边界。
- 未新增正式测试；按阶段约定统一在第 6 步补齐。

### 14.2 本步验证

已执行并通过：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/config/config.go internal/config/redis.go internal/config/config_test.go internal/recovery/service.go cmd/async-recovery/main.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/config ./internal/recovery ./internal/queue ./internal/store ./cmd/async-recovery
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/config ./internal/recovery ./internal/queue ./internal/store ./cmd/async-recovery
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/config ./internal/queue ./internal/recovery -count=1
git diff --check
```

命令探针已验证：

- `--help` 输出固定用法；
- 非法子命令在连接外部依赖前以非零状态退出；
- 缺少 `tenant-id/run-id` 在连接外部依赖前以非零状态退出。

`internal/recovery` 当前无正式测试文件；`[no test files]` 不计为测试覆盖。未执行真实 PostgreSQL、Redis、终态补 ACK 或子进程外部依赖验收。

本步完成后停等 Owner 确认，不自动进入第 6 步。

## 15. 第 6 步实施记录

本步集中补齐确定性测试并完成阶段验证。未执行真实 PostgreSQL、Redis 或故障复演，因为当前环境未设置专用 `DATABASE_TEST_URL` / `REDIS_TEST_ADDR`。

### 15.1 实际改动

- 修改 `internal/store/store_test.go`：
  - 迁移基线从 17 项更新为 18 项；
  - 增加 `0018_async_recovery.sql` 和 `async_recovery_cases` 关键约束的嵌入迁移断言。
- 修改 `internal/store/postgres_integration_test.go`：
  - 迁移名称清单增加 `0018_async_recovery.sql`；
  - 核心表和并发迁移检查增加 `async_recovery_cases`。
- 修改 `internal/config/config_test.go`：
  - 覆盖恢复 Pending 空闲阈值和 Pending 上限的有效值、默认值及非法/超上限值。
- 新增 `internal/recovery/service_test.go`：
  - 覆盖完整 marker + Stream entry 证据补写 `published`；
  - 无证据只记录 `publish_unconfirmed`；
  - `running + Pending` 阈值、无 Pending 的 running；
  - 终态 Pending ACK 成功和 ACK 未确认不 resolve；
  - `publish-unattempted` 拒绝已尝试/unknown Run。
- 新增 `cmd/async-recovery/main_test.go`：
  - 覆盖非法参数、帮助输出和依赖连接前的参数失败。

### 15.2 实际验证

已执行并通过：

```text
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/config/config_test.go internal/recovery/service_test.go internal/store/store_test.go
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race ./internal/config ./internal/queue ./internal/recovery ./internal/store ./cmd/async-recovery -count=1
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go mod verify
git diff --check
```

命令探针已验证：

- `cmd/async-recovery --help` 输出固定用法；
- 非法子命令、缺少 `tenant-id/run-id` 在连接外部依赖前失败；
- 未设置 `DATABASE_TEST_URL` 和 `REDIS_TEST_ADDR`，因此真实 PostgreSQL、Redis、终态 ACK 和故障复演未执行。

本阶段第六步已完成，等待 Owner 阶段验收；未经明确授权不提交、不推送、不进入下一阶段。
