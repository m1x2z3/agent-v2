# 第七周第二阶段：Redis Streams 与 Publisher

- 基线 `main@a85d3da`。**第 2/6 阶段，方案待确认，实施 0/6 步。**
- 依据：[第七周总体计划](agent-v2-mainline-first-17-weeks.md)、[第七周第一阶段](week7-stage1-async-run-persistence.md)、[第六周写可靠性方案](week6-stage5-write-reliability.md)及[协作约定](../../AGENTS.md)。
- 本阶段只处理“数据库已受理的异步 Run 如何形成 Redis Stream 投递事实”。不开放异步 HTTP，不启动 Worker，不领取、不 ACK、不执行模型或工具。
- 第七周六个阶段仍为：1. 异步任务契约与持久化；**2. Redis Streams 与 Publisher**；3. Worker 消费执行与 ACK；4. 异步 API 提交/查询/取消及审批衔接；5. 故障恢复与可靠性；6. 端到端验收。本文只展开第二阶段。

## 1. 目标与非目标

### 1.1 唯一目标

为已经提交为 `queued`、且 `async_dispatch_status=pending` 的异步 Run 增加一个受控 Publisher，使其能够：

1. 从 PostgreSQL 读取并核对原 Run 的不可变绑定和执行快照；
2. 生成不含用户问题、模型输出、凭证、工具参数和工具结果的最小 Stream 消息；
3. 将消息写入指定 Redis Stream，并在 Redis 内按 `(tenant_id, run_id)` 做有限的重复发布抑制；
4. 先用数据库条件更新占住一次投递尝试，再在 Redis 明确返回 Stream ID 后把数据库投递事实更新为 `published`；
5. 无法判断 Redis 命令是否执行时，把结果归类为 `unknown`，不自动重试、不把它伪装成失败或成功；
6. 让后续 Worker 能以数据库中的 `published`/`unknown`/`pending` 状态和 Redis 消息字段为依据继续实现领取与恢复。

验收场景：在隔离 PostgreSQL 和 Redis 中准备一条异步 `queued` Run，Publisher 成功发布后，Stream 只包含一条可解析的最小消息，Run 记录保存同一个 Stream ID 和 `published`；同一 Run 的重复调用不再产生第二条消息；明确的 Redis 连接前置失败仍为 `pending`；写命令结果未知时返回未知分类且不自动重试。

### 1.2 非目标

- 不新增异步 HTTP 提交、查询、取消或重放接口，不修改现有同步接口和 DTO。
- 不接入 `cmd/server` 的业务请求链，不让当前服务因为 Redis 不可用而无法启动；没有异步 HTTP 入口就不向线上流量发布任务。
- 不实现 Worker、消费组、`XREADGROUP`、领取、ACK、Pending 检查、重试、死信、超时处置或任务执行。
- 不把 PostgreSQL 与 Redis 封装成分布式事务，不宣称 Outbox、exactly-once 或跨进程无损发布。
- 不在 Redis 消息中保存 `Question`、Prompt、Answer、完整模型输出、工具参数、工具结果、JWT、MCP Token、数据库 DSN 或 `Idempotency-Key`。
- 不通过 Redis 消息中的 `tenant_id` 或 `created_by` 直接授予权限；后续 Worker 必须回数据库重新校验归属、当前身份和执行权限。
- 不引入通用消息总线、事件溯源、Checkpoint/Replay、租约接管、公平调度或多供应商队列抽象。
- 不提前修改 `compose.yaml` 接入 Redis；第八周统一处理受控部署编排。本阶段真实 Redis 测试只使用显式指定的本机隔离实例。

## 2. 核心契约

### 2.1 Publisher 输入和调用边界

Publisher 只接受可信调用方提供的租户和 Run 定位信息：

```go
type PublishAsyncRunParams struct {
    TenantID string
    RunID    string
}
```

它不接受 Stream 名称、消息正文、用户身份、模型配置、期限、输入摘要或 Redis ID。Stream 名称来自服务端配置；其余字段从 PostgreSQL 中读取。当前阶段不开放 HTTP 调用，测试和后续阶段内部调用 `Publisher.Publish`。

调用链固定为：

```text
可信调用方
  -> Publisher.Publish
  -> Store.LoadAsyncPublishEnvelope
  -> 校验 queued + pending + 完整快照 + 原消息绑定
  -> Store 条件写入 attempted_at，抢到一次尝试资格
  -> Redis 原子去重脚本：已存在标记则返回原 Stream ID，否则 XADD + 保存标记
  -> Store.MarkAsyncRunPublished
  -> 返回 confirmed / unknown / not-attempted
```

Publisher 只负责投递，不读取模型、不执行工具、不创建审批、不改变 Run 的业务状态。它成功后 Run 仍是 `queued`；`published` 只描述 Redis 投递事实，不描述 Worker 已领取或业务已执行。

### 2.2 数据库投递状态

第一阶段已有 `async_dispatch_status=pending`。本阶段追加迁移 `0015_async_dispatch.sql`，允许以下值：

| 状态 | 允许的字段 | 含义 |
| --- | --- | --- |
| `pending` | `async_stream_id=NULL`、`async_published_at=NULL`；`async_dispatch_attempted_at=NULL` 表示尚未开始尝试，非空表示尝试已开始但最终事实尚未确认 | 只有 `attempted_at=NULL` 的行可以进入一次 Publisher 尝试；已有尝试时间的行不能再次发送。 |
| `published` | Stream ID、尝试时间、发布时间全部存在 | Redis 明确返回了 Stream ID，数据库已记录该事实。 |
| `unknown` | Stream ID 和发布时间必须为空，尝试时间存在 | 已发起 Redis 写命令，但无法判断命令是否在 Redis 生效；本阶段禁止自动重试。 |

新增字段：

| 字段 | 类型 | 契约 |
| --- | --- | --- |
| `async_stream_id` | `text` | Redis 返回的 Stream ID；只允许 `^[0-9]+-[0-9]+$`，仅 `published` 有值。 |
| `async_dispatch_attempted_at` | `timestamptz` | 数据库时钟记录的发布尝试时间；`unknown` 和 `published` 必须有值。 |
| `async_published_at` | `timestamptz` | 数据库确认写入 `published` 的时间；只在 `published` 有值。 |

其他四个异步快照字段、Run 归属、会话、用户消息、模式、模型、期限、配置摘要和输入摘要继续保持第一阶段的不可变约束。所有异步 Run 仍必须是 `queued`，本阶段不把它更新为 `running`。

`0015` 只允许以下数据库变化：

```text
pending/attempted_at=NULL -> pending/attempted_at=数据库当前时间
pending/attempted_at=非空 -> published
pending/attempted_at=非空 -> unknown
published -> published   （幂等读取，不改变已有事实）
unknown  -> unknown      （只读返回，不重新尝试）
```

Publisher 必须先调用 Store 的条件更新：仅当 Run 仍为 `queued/pending` 且 `async_dispatch_attempted_at is null` 时写入数据库时钟；受影响行数为 0 时重新读取事实，已 `published` 返回原 Stream ID，已有尝试时间或 `unknown` 均不得发送 Redis。这样可把并发 Publisher 和进程在 Redis 调用前崩溃的窗口记录为“已有未确认尝试”，交给后续恢复阶段核对。

不能修改 `tenant_id`、Run ID、消息关联、模式、模型、期限、两项摘要、审批绑定、Workflow 期限或业务状态。`published`、`unknown` 不能回到 `pending`，也不能被 Publisher 清理或覆盖；`pending` 的非空尝试时间也不能被清空。后续领取、取消、超时和执行状态变更须追加独立迁移。

### 2.3 Redis Stream 消息

Stream entry 使用固定字段，不写 JSON 正文，不把不稳定的 map 序列化作为协议：

| 字段 | 来源 | 约束 |
| --- | --- | --- |
| `schema_version` | Publisher 常量 | 当前为字符串 `"1"`。 |
| `tenant_id` | Run 快照 | 与数据库行一致；Worker 仍须回库核对。 |
| `run_id` | Run 快照 | 与数据库行一致。 |
| `conversation_id` | Run 快照 | 用于回库读取会话和用户消息。 |
| `user_message_id` | Run 快照 | 用于回库读取原始用户消息。 |
| `request_id` | Run 快照 | 仅用于关联；不得写入日志。 |
| `created_by` | Run 快照 | 用于回库复查创建者权限。 |
| `mode` | Run 快照 | `auto`、`documents` 或 `create_issue`。 |
| `model` | Run 快照 | 受理时保存的模型名，不切换为最新默认值。 |
| `async_contract_version` | Run 快照 | 当前为 `"1"`。 |
| `async_deadline_at` | Run 快照 | UTC RFC3339Nano；Worker 必须再与数据库值比较。 |
| `async_profile_hash` | Run 快照 | 64 位小写 SHA-256，只是配置指纹。 |
| `async_input_hash` | Run 快照 | 64 位小写 SHA-256，只是原消息完整性指纹。 |
| `approver_user_id` | Run 快照 | 无值时不发送该字段；`create_issue` 时由 Worker 回库核对。 |
| `execution_version` | Run 快照 | `create_issue` 为 `1`，其他模式为 `"0"`。 |

消息中不出现 `Question`。Worker 后续必须以 `tenant_id + run_id` 读取并校验原消息，不能信任队列字段直接执行。Publisher 生成字段时按固定字段顺序写入 `XADD` 参数；测试比较完整字段集合和字节值，避免消息协议随 map 遍历顺序漂移。

### 2.4 Redis 去重和事实边界

本阶段使用一个最小 Lua 脚本在 Redis 内完成“查发布标记、写 Stream、保存 Stream ID”三步原子操作：

```text
GET publication-marker-key
  -> 已存在：返回原 Stream ID，不再 XADD
  -> 不存在：XADD stream * fields...；SET marker-key stream-id；返回新 Stream ID
```

标记键由服务端固定前缀和受校验的 `tenant_id`、`run_id` 组成，不使用用户可传入的任意 Redis key。标记不设置短 TTL；本阶段不负责清理，也不允许 Redis eviction 破坏发布去重假设。即便 Redis 持久化丢失或标记被人工删除，仍不能把该机制描述成 exactly-once，后续 Worker 必须依据 Run 状态和业务幂等约束防止重复副作用。

Redis 脚本成功只证明 Redis 返回了 Stream ID；随后 PostgreSQL 更新仍是独立步骤。存在以下已知窗口：

1. `XADD` 已成功，数据库更新失败或提交结果未知：Redis 可能已有消息，数据库可能仍为 `pending` 且已有 `attempted_at`；Publisher 返回 `unknown`，不自动再次发布。
2. Redis 请求结果未知：不能判断脚本是否完成，Publisher 返回 `unknown`，不自动再次发布。
3. 数据库读取或参数校验失败，尚未抢到投递尝试：保持 `pending/attempted_at=NULL`，返回明确的未尝试错误。
4. Redis 明确拒绝命令且客户端能证明脚本未执行：仍保留已写入的 `attempted_at`，尽力标记 `unknown`，不自动清除尝试事实；只有在抢资格前失败才可以保持可重试的 `pending`。

第七周第五阶段再实现对这些窗口的发现、核对和有界处置。本阶段不增加“看起来像恢复”的自动重试入口。

### 2.5 结果分类

Publisher 对调用方提供稳定的内部结果，不返回 Redis 原始错误、DSN、密码或消息正文：

```go
type PublishAsyncRunResult struct {
    Status   PublishStatus // confirmed, already_published, unknown
    StreamID string         // 只在 confirmed/already_published 有值
}
```

错误分类至少包括：

- `ErrAsyncRunNotPublishable`：Run 不存在、非异步、不是 `queued`、不是可尝试的 `pending`，或快照完整性失败；
- `ErrAsyncPublishNotAttempted`：配置、参数或 Redis 连接前置检查失败，未发送写命令；
- `ErrAsyncPublishUnknown`：写命令已发起但结果未知，或 Redis 成功后数据库记录确认失败；
- `ErrAsyncPublishPersistence`：明确知道 Redis 已返回，但数据库更新明确回滚；错误链保留内部分类，外部文本不暴露 Redis 细节。

同一个 Run 的后续调用：

- `published`：只读已有 Stream ID，返回 `already_published`，不访问 Redis；
- `unknown`：直接返回 `ErrAsyncPublishUnknown`，不访问 Redis；
- `pending + attempted_at=NULL`：允许一次发布尝试；
- `pending + attempted_at!=NULL`：视为已有未确认尝试，直接返回 `ErrAsyncPublishUnknown`，不访问 Redis。

### 2.6 Redis 配置

在 `internal/config` 增加最小配置，不把 Redis 接线到现有 server 启动：

| 环境变量 | 默认值 | 约束 |
| --- | --- | --- |
| `REDIS_ADDR` | `127.0.0.1:6379` | `host:port`，端口为 `1～65535`；支持受控 Compose 服务名，不接受空值、URL、路径或 query。 |
| `REDIS_PASSWORD` | 空 | 可选；只传给 Redis 客户端，不进入错误、日志、`String` 或测试报告。 |
| `REDIS_DB` | `0` | `0～15`。 |
| `REDIS_STREAM` | `agent-v2:async-runs` | 固定非空 ASCII 名称，限制长度和控制字符；不由请求覆盖。 |
| `REDIS_TIMEOUT` | `5s` | 必须大于 0；覆盖一次 Redis 连接/命令操作。 |

`config.Load` 读取并验证这些值，但现有 `cmd/server` 和 `cmd/mcp-server` 不创建 Redis 客户端、不 Ping Redis、不因 Redis 未启动而失败。Publisher 的构造函数显式接收 Redis 配置，后续异步 API 或 Worker 阶段负责装配。配置读取仍不发起网络请求。

## 3. 失败路径与安全边界

| 情况 | 必须观察到的行为 |
| --- | --- |
| Run 不存在、跨租户、不是 `queued` 或快照不完整 | 不连接 Redis，不产生 Stream entry，返回安全错误。 |
| Run 已 `published` | 不连接 Redis，直接返回原 Stream ID。 |
| Run 已 `unknown` | 不连接 Redis，不自动重试，返回未知分类。 |
| 发布参数、Stream 名称或 Redis 配置非法 | 在发送命令前拒绝；不回显配置原值、密码或 Run 正文。 |
| 数据库读超时、取消或连接失败 | 不发送 Redis；保持数据库状态不变。 |
| 数据库条件更新未抢到尝试资格 | 重新读取事实；已发布返回原 ID，已有尝试或未知均不访问 Redis。 |
| Redis 明确前置不可达且尚未抢到写入资格 | 保持 `pending/attempted_at=NULL`，返回 `not attempted`。 |
| Redis 命令执行结果未知，或已经开始尝试但无法证明命令未执行 | 不更新为 `published`，尽力写 `unknown`；不自动重试。 |
| Redis 明确返回 Stream ID，但数据库更新明确失败 | 不重发；尽力写 `unknown`，返回持久化失败并附带未知风险，后续阶段核对。 |
| 数据库更新提交结果未知 | 不重发；返回 `unknown`，不把已写 Redis 或数据库状态猜成确定值。 |
| 并发 Publisher 调用同一个 Run | Redis 脚本返回同一 Stream ID；数据库条件更新最多确认一次，不能产生两个可见发布事实。 |
| Redis 标记键丢失、被驱逐或被人工删除 | 不宣称 exactly-once；本阶段只记录已知限制，Worker 和后续恢复阶段必须依靠业务幂等继续保护。 |
| Stream 字段被手工篡改或缺少字段 | Worker 阶段拒绝执行；本阶段不从 Stream 反向修复数据库。 |

日志和错误只允许包含固定错误码、状态和非敏感计数；禁止输出 Stream 字段完整内容、问题正文、配置指纹、输入摘要、请求关联值、幂等键、Redis 密码和原始 Redis 错误文本。

## 4. 改动文件

### 4.1 生产代码与迁移

| 文件 | 职责 |
| --- | --- |
| 新增 `internal/store/migrations/0015_async_dispatch.sql` | 增加 Stream ID、尝试时间、发布时间，扩展投递状态检查和异步行级保护，只允许先占用尝试时间，再进入 `published/unknown`。 |
| 新增 `internal/store/async_dispatch.go` | 读取并校验 Publisher envelope，记录 `published`/`unknown`，复用第一阶段异步快照核对，不读取或返回问题正文。 |
| 新增 `internal/queue/publisher.go` | Redis Stream Publisher、固定字段顺序、Lua 去重脚本、Redis 错误分类和数据库确认编排。 |
| 新增 `internal/queue/publisher_test.go` | 使用确定性 Redis/Store Fake 覆盖消息字段、重复发布、错误分类、取消和敏感信息脱敏。 |
| 新增或调整 `internal/config/redis.go`、`internal/config/config.go` | 解析和校验 Redis 配置，不发起连接，不改变现有服务启动依赖。 |
| `internal/config/config_test.go` | 增加 Redis 默认值、边界、端口、数据库编号、Stream 名称和密码脱敏测试。 |
| `go.mod`、`go.sum` | 只增加一个 Redis 客户端依赖，锁定版本并保持 `go mod verify` 可重复。 |
| `internal/store/store_test.go`、`internal/store/postgres_integration_test.go` | 迁移数量由 14 更新为 15，保留历史版本和 checksum 断言。 |
| `internal/store/async_dispatch_integration_test.go` | 隔离 PostgreSQL 下验证发布事实迁移、状态条件更新、并发确认、提交未知和旧同步数据不变。 |
| `README.md` | 只补充 `0015` 和“published 不等于 Worker 已执行”的边界，不写异步 HTTP 或 Worker 使用示例。 |

### 4.2 明确不改

- 不改 `internal/httpapi`、`cmd/server`、`cmd/mcp-server` 的生产请求接线；
- 不改 `internal/agent`、`internal/tool`、MCP 和现有同步 Run 收尾；
- 不改 `compose.yaml`，不添加 Redis 容器；
- 不新增 Worker 入口、消费组、ACK、Pending 或死信表；
- 不把 Stream 消息内容加入现有 Run/HTTP JSON DTO。

## 5. 测试范围

所有新增和调整测试集中在本阶段最后一步；前面步骤只运行受影响的既有测试、编译、格式和静态检查，并记录迁移数量暂时失败。Fake 不能冒充真实 Redis 验收，真实 Redis 必须单独报告。

### 5.1 单元测试

新增 `internal/queue/publisher_test.go` 和必要的 Store 单元测试，覆盖：

1. envelope 只由数据库快照产生，固定字段顺序和字段集合；
2. 问题正文、Prompt、Token、工具数据、幂等键、密码、DSN 和原始 Redis 错误不会进入消息、错误、`String`、`GoString` 或测试输出；
3. `pending/attempted_at=NULL` 成功发布返回 `confirmed`，Stream ID 和数据库确认值一致；
4. `published` 重复调用不访问 Redis，返回 `already_published`；
5. `unknown` 重复调用不访问 Redis，不自动重试；
6. Redis 前置连接失败、明确命令拒绝、命令结果未知分别进入 `not attempted`、明确失败或 `unknown`；
7. 抢到 `attempted_at` 后 Redis 返回成功但数据库标记失败、数据库提交结果未知时不再次 XADD；
8. Redis Lua 去重脚本请求的 key、stream、字段顺序和参数不允许被普通入参覆盖；
9. Context 取消、超时、nil client、无效配置和超长字段都能稳定退出；
10. 并发调用同一 Run 的 Fake 探针只允许一个调用抢到 `attempted_at`，其他调用得到相同 Stream ID 或明确未知/冲突结果，不能再次 XADD。

### 5.2 PostgreSQL 集成测试

新增 `internal/store/async_dispatch_integration_test.go`，使用显式 `DATABASE_TEST_URL` 和随机隔离 schema：

1. 从 `0014` 升级到 `0015`，校验三个新列、状态约束、触发器和迁移登记；重复迁移幂等；
2. 历史同步 Run、历史审批 Run、`queued/pending` Run 均保持原数据；迁移失败时 schema、checksum 和业务行全部回滚；
3. `pending -> published` 需要合法 Stream ID、尝试时间和发布时间；缺字段、格式错误、倒序时间和跨字段修改均失败；
4. `pending/attempted_at!=NULL -> unknown` 只保留尝试时间；`unknown` 和 `published` 不能回到 `pending`，不能改变 Run 绑定和业务状态；
5. `MarkAsyncRunPublished` 的条件更新在并发下最多确认一次；重复确认返回原事实，不重复改写时间；
6. 异步 Run 仍不能插入助手、工具、审批、结果、用量或 `finished_at`；同步 Run 的收尾和审批回归继续通过；
7. PostgreSQL 提交确认丢失 Fake/探针分类单独验证，不能把“读回成功”描述成 Redis 与数据库联合事务。

### 5.3 真实 Redis 集成测试

仅在显式设置 `REDIS_TEST_ADDR` 时执行，使用专用 DB 或随机前缀，不读取 `.env`，不连接开发 Redis：

1. 连接、脚本加载、XADD、Stream ID 解析和字段读取；
2. 同一 `(tenant_id, run_id)` 连续发布只产生一条 entry，重复调用返回同一个 Stream ID；
3. 两个真实 Publisher 进程并发发布同一 Run，验证 Redis 脚本去重；
4. Stream 中不存在问题正文、凭证、幂等键和完整工具数据；
5. 清理专用 stream、marker key 和测试 DB；清理失败必须报告，不能用 flushdb 破坏共享实例。

真实 Redis 测试不覆盖网络断电、Redis 主从切换、持久化丢失、eviction 或跨版本兼容；这些属于后续故障恢复阶段或单独环境验收。

## 6. 实施步骤

每一步完成后汇报实际改动、验证命令、失败、未执行项和待补测试，停等 Owner 明确确认；“继续”只推进已确认的下一步。生产方法或函数代码本体超过 20 行时，关键步骤必须有中文注释，说明执行条件、业务目的、执行结果和失败处理。

| 步骤 | 交付 | 本步验证与待补项 |
| --- | --- | --- |
| 1 | 固定 Redis 配置、Stream 消息字段协议、发布结果分类和最小客户端边界；新增依赖与配置解析，但不接 Store、不接 Redis 网络。 | 跑配置与现有包测试、`go mod verify`、构建、`gofmt`；记录真实 Redis 与 Publisher 测试留到第 6 步。 |
| 2 | 新增 `0015_async_dispatch.sql`，扩展投递字段、状态约束和“先占用尝试时间、再确认结果”的行级保护。 | 跑迁移加载和现有 Store 编译检查；迁移数量相关旧断言暂时失败必须如实记录，不改测试掩盖。 |
| 3 | 新增 Store 的异步发布 envelope 读取、一次性抢占 `attempted_at` 与投递事实更新方法，核对 queued/pending、绑定、原消息和摘要；不连接 Redis。 | 跑已有 Store 查询、异步持久化、迁移及提交分类测试；记录状态转换、并发和提交未知待补。 |
| 4 | 实现 Redis Stream Publisher、Lua 去重脚本、固定字段编码和 Redis/数据库错误分类；只允许显式内部调用。 | 跑无网络单元测试、静态检查和编译；记录真实 Redis、命令结果未知和双进程并发待补。 |
| 5 | 同步最小 README、配置示例和安全边界说明，核对生产调用点仍未接入 HTTP/server/Worker。 | 运行 `rg` 调用点检查、`git diff --check`、`gofmt`、`go vet`、`go build`；确认无敏感日志和无异步公开入口。 |
| 6 | 集中补齐 Store、Publisher、迁移和真实 Redis 测试，修正迁移夹具，执行完整验证并回填本文。 | 分列 Fake、PostgreSQL、真实 Redis 和未执行项；阶段复查前停等，不自动提交或进入第三阶段。 |

## 7. 验证命令

在仓库根目录逐条执行，使用绝对 Go 路径；不读取 `.env`，不连接开发库或未声明的 Redis。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
  WEEK6_MANUAL=0
)

git status --short --branch
git log -1 --oneline
env -u GOROOT GOTOOLCHAIN=local "$GO" version

env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/config ./internal/store ./internal/queue \
  -count=1 -timeout=15m

env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/config ./internal/store ./internal/queue \
  -count=1 -timeout=15m

env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
git ls-files --others --exclude-standard
```

带 PostgreSQL 测试只使用显式导出的专用本机测试库：

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u REDIS_TEST_ADDR -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegration(AsyncRun|AsyncDispatch|Migrate|StartRun|ListRuns|RunApproval|IssueReconciliation)' \
  -count=3 -v -timeout=20m
```

真实 Redis 测试需要显式导出隔离地址，不得用 `REDIS_ADDR` 代替：

```bash
: "${REDIS_TEST_ADDR:?需要显式设置专用本机 Redis 测试地址}"
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/queue \
  -run '^TestIntegrationRedisPublisher$' -count=3 -v -timeout=10m
```

阶段完成时另执行：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
rg -n 'PublishAsyncRun|LoadAsyncPublishEnvelope|MarkAsyncRunPublished|async_dispatch_status|XREADGROUP|XACK|Worker|StartAsyncRun' \
  internal cmd -g '*.go' -g '!*_test.go'
```

判定要求：

- 普通测试、race、vet、build、`go mod verify`、格式检查和 `git diff --check` 分别记录退出码；
- Skip、无匹配、只执行 `-list` 或未设置外部服务地址不能记为通过；
- Fake Redis 只能证明 Publisher 协议和错误分类，不能代替真实 Redis 脚本、Stream 和并发验证；
- 真实 Redis 通过不代表网络断电、持久化丢失、主从切换、eviction 或 exactly-once 已验证；
- 必须实际命中 `pending` 成功、已发布重放、结果未知、数据库确认失败和并发去重路径，不能用代码阅读或覆盖率代替；
- 阶段结论只覆盖“投递事实与 Publisher”；不把 `published` 写成 Worker 已领取或任务已执行，不把 Redis 去重标记写成通用 exactly-once；
- 确认测试 Redis 和 PostgreSQL 隔离资源清理完成后停等独立审查，不自动提交或拟定第三阶段方案。

## 8. 方案调整说明

相较第一阶段原计划，本阶段明确补充三个必要边界：

1. 第一阶段的 `async_dispatch_status` 只有 `pending` 且异步行级保护禁止任何更新，因此必须追加 `0015`，不能在 Publisher 中绕过数据库触发器直接改状态；
2. Redis `XADD` 与 PostgreSQL 更新不是一个事务，且发布前后都可能丢失确认，因此必须先持久化一次性 `attempted_at`，再使用 `unknown` 分类并禁止自动重试，不能把 `pending` 直接解释为发布失败；
3. 仅使用“先查库再 XADD”无法阻止多个 Publisher 产生重复 Stream entry，因此增加 Redis 内部最小 Lua 去重标记；它只减少同一 Run 的重复投递，不扩大为通用消息事务或 exactly-once 保证。

## 第一步实施记录（2026-12-18）

- 已完成：
  - `internal/config/redis.go`：新增 `RedisConfig`、默认值和 `REDIS_ADDR`、`REDIS_PASSWORD`、`REDIS_DB`、`REDIS_STREAM`、`REDIS_TIMEOUT` 解析；校验 host:port、DB 范围、Stream 可见 ASCII 和正超时。
  - `internal/config/config.go`：将 Redis 配置纳入 `Config`；配置加载只解析，不创建客户端、不 Ping Redis。
  - `internal/queue/protocol.go`：新增发布参数、结果状态、稳定错误分类、固定投递信封和最小脚本客户端接口；类型格式化均脱敏。
  - `internal/queue/redis_client.go`：新增 go-redis v9 适配器，仅创建客户端对象，未接入 Publisher 或现有服务启动。
  - `.env.example`：补充 Redis 配置示例，密码保持空值。
  - `go.mod`、`go.sum`：加入 `github.com/redis/go-redis/v9 v9.17.3` 及其校验依赖。
- 未完成且按计划留到第 6 步：
  - Redis 配置的新增边界单元测试；
  - `0015` 迁移、Store envelope 和 `attempted_at` 抢占；
  - Publisher、Lua 去重、真实 Redis、PostgreSQL 集成和提交未知验证。
- 明确未接入：HTTP、`cmd/server`、`cmd/mcp-server`、Agent、Worker、消费组、ACK、Pending、异步 API 和任何 Redis 网络探测。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go test -mod=readonly ./internal/config ./internal/queue` | 通过；队列包当前无新增测试，按方案留到第 6 步。 |
| `go test -mod=readonly ./internal/store` | 通过。 |
| `go vet -mod=readonly ./...` | 通过。 |
| `go build -mod=readonly ./...` | 通过。 |
| `go mod verify` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过。 |
| 初次 `go mod tidy` | 未通过，原因是默认 Go 缓存目录无权限；切换仓库内临时缓存后成功，未归因于产品代码。 |
| Redis 网络探测 | 未执行；本步明确不连接 Redis。 |

## 第二步实施记录（2026-12-18）

- 已完成：
  - 新增 `internal/store/migrations/0015_async_dispatch.sql`，为 `agent_runs` 增加 `async_stream_id`、`async_dispatch_attempted_at` 和 `async_published_at`。
  - 扩展异步字段完整性约束：`pending` 可记录一次 `attempted_at`，`published` 必须有合法 Stream ID、尝试时间和确认时间，`unknown` 只能保留尝试时间。
  - 替换异步 Run 行级保护：Run 继续保持 `queued`，只允许首次写入 `attempted_at`，以及从已有尝试事实转为 `published`/`unknown`；绑定、期限、摘要、模式和业务状态不可变。
  - 未接入 Publisher、Redis、Store 发布方法、HTTP、Worker、ACK、Pending 或自动重试。
- 待第 6 步补齐：
  - 迁移数量和历史夹具从 14 更新为 15；
  - PostgreSQL 真实迁移、约束、并发更新和提交未知验证；
  - Publisher/Redis 集成测试。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go test -mod=readonly ./internal/store -run 'Test(EmbeddedMigrations|Migrate|AsyncRun)'` | 未通过；唯一失败为 `TestEmbeddedMigrationsAreUsable` 仍预期 14，实际嵌入迁移为 15，按方案留到第 6 步统一调整。 |
| `go build -mod=readonly ./...` | 通过。 |
| `go vet -mod=readonly ./internal/store` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过。 |
| `DATABASE_TEST_URL` | 未设置；真实 PostgreSQL 迁移/约束验证未执行。 |

## 第三步实施记录（2026-12-18）

- 已完成：
  - 新增 `internal/store/async_dispatch.go`，提供异步发布 envelope 读取、一次性抢占数据库 `attempted_at`、读取当前投递事实，以及记录 `published/unknown` 的 Store 方法。
  - envelope 只读取固定 Run 绑定、配置摘要和审批关联；在数据库内读取原用户消息并重算输入摘要，不向调用方返回消息正文。
  - 抢占使用 `queued + pending + attempted_at is null` 条件更新和数据库时钟；抢占失败只返回未取得资格，不自动访问 Redis。
  - `published/unknown` 更新只允许基于已有 `attempted_at`，不改变 Run 的 `queued` 状态、业务绑定或快照字段。
  - 扩展异步快照投影，使 Run 查询、Issue 查询和幂等重放都能读取新的投递事实字段。
  - 未连接 Redis，未实现 Publisher、Lua 去重、HTTP、Worker、ACK、Pending 或恢复逻辑。
- 待第 6 步补齐：
  - Store 的 PostgreSQL 真实状态转换、并发抢占、绑定损坏和提交未知验证；
  - Publisher/Redis 集成测试以及迁移数量和历史夹具从 14 更新为 15。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go test -mod=readonly ./internal/store` | 未通过；唯一失败为 `TestEmbeddedMigrationsAreUsable` 仍预期 14，实际嵌入迁移为 15，按方案留到第 6 步统一调整。 |
| `go build -mod=readonly ./...` | 通过。 |
| `go vet -mod=readonly ./internal/store` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过。 |
| `DATABASE_TEST_URL` | 未设置；真实 PostgreSQL 状态转换、并发和提交未知验证未执行。 |

## 第四步实施记录（2026-12-18）

- 已完成：
  - 新增 `internal/queue/publisher.go`，实现显式内部 Publisher。
  - 使用固定 Lua 脚本在 Redis 内完成“读取发布标记 -> `XADD` -> 保存 Stream ID”；发布标记 Key 由服务端前缀和经过编码的 tenant/run 生成，调用方不能注入任意 Key 或 Stream。
  - Publisher 先调用 Store 抢占一次 `attempted_at`，再编码固定字段顺序的 Stream entry；消息不包含 Question、幂等键、Prompt、Token、工具参数或工具结果。
  - Redis 返回成功后写回 `published`；Redis 错误、Stream ID 非法或结果无法确认时记录 `unknown`，不自动重试。
  - 已处理并发抢占失败、已发布重放和未知状态读取；Publisher 未接入 HTTP、server、Worker、ACK、Pending 或恢复流程。
- 待第 6 步补齐：
  - Publisher 无网络单元测试、Fake Redis 协议测试；
  - 真实 Redis Lua、Stream、并发和数据库确认失败验证；
  - 迁移数量和历史夹具从 14 更新为 15。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go build -mod=readonly ./...` | 通过。 |
| `go vet -mod=readonly ./internal/queue ./internal/store` | 通过。 |
| `gofmt -l internal/queue internal/store`、`git diff --check` | 通过。 |
| `DATABASE_TEST_URL`、`REDIS_TEST_ADDR` | 未设置；真实 PostgreSQL/Redis 验证未执行。 |

## 第五步实施记录（2026-12-18）

- 已完成：
  - 更新 `README.md` 的迁移清单和运行说明，补充 `0015_async_dispatch.sql` 及异步投递事实边界。
  - 明确当前 Publisher 仅是内部显式调用，不接入 HTTP、server 启动流程或 Worker。
  - 补充 Redis Stream 的安全边界：只承载固定投递信封，PostgreSQL 仍是 Run 和业务事实权威；Redis 去重不等于 exactly-once。
  - 更新 `.env.example` 的 Redis 阶段说明，明确服务启动不会创建客户端、连接或 Ping Redis，Stream 不接受请求覆盖。
  - 通过调用点扫描确认没有 `XREADGROUP`、`XACK` 或 Worker 实现，也没有异步 HTTP 公开入口。
- 待第 6 步补齐：
  - Store、Publisher、迁移和真实 Redis 测试；
  - 迁移数量及历史夹具从 14 更新为 15；
  - 完整阶段验收和安全日志复核。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `rg` 调用点扫描 | 通过；仅发现内部 Publisher/Store 定义和既有异步持久化代码，未发现 HTTP/server/Worker/ACK 接线。 |
| `go test -mod=readonly ./internal/config ./internal/store ./internal/queue` | 未通过；唯一失败为 `TestEmbeddedMigrationsAreUsable` 仍预期 14，实际嵌入迁移为 15，按方案留到第 6 步统一调整。 |
| `go build -mod=readonly ./...` | 通过。 |
| `go vet -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过。 |
| `DATABASE_TEST_URL`、`REDIS_TEST_ADDR` | 未设置；真实 PostgreSQL/Redis 验证未执行。 |

## 第六步实施记录（2026-12-21）

- 已完成：
  - `internal/store/store_test.go` 和 `internal/store/postgres_integration_test.go` 更新为 15 个迁移，并增加 `0015_async_dispatch.sql` 的嵌入登记断言。
  - 新增 `internal/queue/publisher_test.go`，使用确定性 Store/Redis Fake 覆盖固定字段顺序、去重 Key/Stream、敏感字段不进入消息、首次发布、已发布重放、未知重放、Redis 失败后的 unknown，以及已有尝试后禁止再次访问 Redis。
  - `internal/config/config_test.go` 增加 Redis 地址、DB、Stream、超时和密码脱敏边界测试。
  - Publisher 改为依赖内部 Store 接口，保持生产使用 `*store.Store`，同时允许单元测试隔离数据库。
  - 修正 Stream ID 校验，要求恰好一个 `-` 且两侧只能是数字。
  - 完成普通测试、race、构建、`vet`、`go mod verify`、格式和 diff 检查。
- 未执行：
  - `DATABASE_TEST_URL` 未设置，未执行真实 PostgreSQL 迁移、约束、并发更新和提交未知验证。
  - `REDIS_TEST_ADDR` 未设置，未执行真实 Redis Lua、Stream、并发和结果未知验证。
  - Fake Redis 通过只证明 Publisher 协议和错误分类，不代表真实 Redis 或网络故障场景通过。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go test -mod=readonly ./internal/config ./internal/queue ./internal/store -count=1` | 通过。 |
| `go test -mod=readonly -race ./internal/config ./internal/queue ./internal/store -count=1` | 通过。 |
| `go test -mod=readonly ./... -count=1 -timeout=25m` | 通过；沙箱内首次执行因禁止本地监听失败，授权在沙箱外重跑后通过。 |
| `go test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m` | 通过；在沙箱外执行。 |
| `go vet -mod=readonly ./...` | 通过。 |
| `go build -mod=readonly ./...` | 通过。 |
| `go mod verify` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过。 |
| 调用点扫描 | 通过；未发现 HTTP、server、Worker、`XREADGROUP` 或 `XACK` 接线。 |
