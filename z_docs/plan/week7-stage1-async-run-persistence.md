# 第七周第一阶段：异步任务契约与持久化

- 基线 `main@4b41a9c`。**第 1/6 阶段，方案待确认，实施 0/6 步。** 以下均为拟议契约。
- 依据：[第七周总体计划](agent-v2-mainline-first-17-weeks.md)、[第六周第四阶段](week6-stage4-approval-resume.md)、[第六周第五阶段](week6-stage5-write-reliability.md)、[第六周总体验收](week6-stage6-acceptance.md)及[协作约定](../../AGENTS.md)。
- 第七周共六个阶段：**1. 异步任务契约与持久化**、2. Redis Streams 与 Publisher、3. Worker 消费执行与 ACK、4. 异步 API 提交/查询/取消及审批衔接、5. 故障恢复与可靠性、6. 端到端验收。本文只展开第一阶段。
- [第六周总体复审](../code_review/week6-overall-review.md)已通过，人工复演、理解核对、独立修改及整周确认仍需向 Owner 核实。按总体计划第 4.5 节，开工前先确认前一周已闭环，再确认本阶段的表结构、Store 契约和授权期限；本次拟案不代替确认或实施授权。

## 1. 目标与非目标

### 1.1 唯一目标

把异步任务的**受理事实、状态机和执行参数快照**持久化到现有 `agent_runs`，使后续 Publisher、Worker 和查询接口都能以数据库为准判断：

1. Run 是否是异步任务；
2. 新任务是否已持久化但尚未领取，如何与原有执行中、等待审批及终态区分；
3. 任务执行时必须使用哪一个模型/profile 版本、哪一个用户输入快照和哪一个绝对截止时间；
4. 同一个幂等请求重放时返回原 Run，不重新创建用户消息、不重置期限、不改变快照；
5. 数据库提交失败或提交结果未知时，调用方不能把 Run 当作已投递，也不能盲目发布消息。

验收场景：在隔离 PostgreSQL 中提交一次任务，关闭连接池，再从新连接查原 Run、用原键重放。仍只有一条用户消息和一条 `queued` Run，原输入、配置指纹、期限与请求关联不变，审批、工具、助手消息和 Issue 均无新增。**`queued` 只表示数据库已受理、尚未领取，不证明 Redis 已收到消息。**

### 1.2 非目标

- 不接入 Redis、Publisher、消费组、ACK、Pending、重试、死信或 Worker。
- 不新增异步 HTTP 提交、查询、取消接口，不修改现有同步接口的响应状态码和 DTO。
- 不实现自动扫描、领取、取消、恢复或后台调度。仅在 Store 和隔离测试中创建异步记录；在有界发现、过期处置和恢复路径可用前，禁止放开实际业务流量。
- 不建设 Outbox/Inbox、通用 Checkpoint/Replay、租约接管、公平调度、背压或 exactly-once 框架。
- 不引入 Gin，不替换现有 `net/http`。
- 不新增模型供应商、配置中心或第八周的配置管理；profile hash 只作为可信执行配置快照的不可变指纹。
- 不把 Prompt、Question、Answer、完整模型输出、工具参数、工具结果、JWT、MCP Token、数据库 DSN 或幂等键写入日志、错误或快照字段。

## 2. 核心契约

### 2.1 异步与同步的区别

`RunMode` 仍保持 `auto`、`documents`、`create_issue` 三种业务模式。异步不是新的业务模式，而是 Run 的执行方式：

| 维度 | 同步 Run | 异步 Run |
| --- | --- | --- |
| 初始状态 | `running` | `queued` |
| 请求断开 | 当前行为不变 | 受理事务仍受调用 Context 限制；明确提交后断开不取消任务 |
| 投递事实 | 不适用 | `async_dispatch_status=pending` 表示尚无投递确认，不证明消息从未发送 |
| 输入 | 当前用户消息 | 同一条用户消息，另保存不可变 `async_input_hash` |
| 执行配置 | 当前同步调用链 | 保存 `model` 与不可变 `async_profile_hash` |
| 截止时间 | 受当前同步请求约束 | 保存服务端计算出的绝对 `async_deadline_at` |
| 重放 | 原同步 Run 规则 | 只返回原异步 Run，不重新排队、不刷新快照、不延长期限 |

`StartRun` 继续创建同步 `running` Run；新增 `StartAsyncRun` 只创建异步 `queued` Run。调用方不能通过普通 `StartRun` 传入 `queued`，也不能直接指定数据库状态。

### 2.2 状态机

下面是业务状态边界。**本阶段只开放起点 `INSERT -> queued`**，不提前允许缺少领取条件的状态更新。后续箭头说明已有流程如何衔接，不是 `0014` 放开的权限。

```text
异步起点（本阶段）：
queued
  ├─> running       后续：仅成功领取的一方执行
  ├─> failed        后续：如尚未领取便已到期
  └─> canceled      后续：明确取消

普通 auto/documents：
running ──> succeeded | failed | canceled

create_issue：
running ──> need_input | waiting_approval | failed | canceled
waiting_approval ──> pending_verification | canceled
pending_verification ──> succeeded | failed

任何终态都不因重复消息、同键重放或迟到的投递确认重新执行。
```

约束细节：

1. `queued` 只能用于异步 Run；同步 Run 不能插入或更新为 `queued`。
2. `queued` 必须没有 `assistant_message_id`、`analysis_summary`、`document_answer`、错误字段、token 用量或审批关联；`finished_at` 必须为 `NULL`。
3. 领取、超时和取消须在对应阶段追加迁移，按原状态和不可变绑定条件更新，互斥竞争。Publisher 的确认即便晚于领取也不能把 Run 改回 `queued`。Redis Pending 与 `pending_verification` 没有转换关系。
4. `queued` 的 `create_issue` 仍必须保留申请人、指定审批人、`execution_version=1` 和异步截止时间；但审批单只能在后续 Worker 完成草拟后创建，queued 状态本身不能挂审批单。
5. `queued` 过期仍显示原持久状态，不能凭查询改成已失败。以后领取必须锁后用新语句检查 `clock_timestamp() < async_deadline_at`，到期不得调用模型。等待审批和已批准待核对均不再受排队期限驱动。
6. 后续 Worker 对 `create_issue` 最多执行到草拟终态或 `waiting_approval`。仍仅由首次同意明确提交后发一次性引用，执行及核对沿用第六周事务 A/B/C。禁止往队列放恢复引用，不能从重放、重启或重复消息重新创建 Issue。

### 2.3 执行参数快照

异步 Run 增加以下持久化字段。字段只存在于异步 Run；同步 Run 的对应字段必须全部为 `NULL`。

| 字段 | 类型 | 契约 |
| --- | --- | --- |
| `async_contract_version` | `integer` | 当前只允许 `1`；表示异步持久化契约版本，不等同于模型或工具版本。 |
| `async_deadline_at` | `timestamptz` | 锁后按第 2.4 节计算，有限且晚于 `created_at` 和插入时的数据库时钟。 |
| `async_profile_hash` | `text` | 64 位小写 SHA-256 十六进制指纹，固定本次执行配置，不固化用户角色、团队授权或外发许可。 |
| `async_input_hash` | `text` | 64 位小写 SHA-256 十六进制指纹；由 Store 根据规范化后的用户消息、租户、创建者、会话、模式和指定审批人计算，不接受调用方直接传入。 |
| `async_dispatch_status` | `text` | 初始固定为 `pending`，表示已提交数据库但尚未被本阶段之外的 Publisher 确认；后续阶段再扩展 `published`、`unknown` 等值。 |

现有 `agent_runs.model` 继续作为模型名快照；现有 `tenant_id`、`created_by`、`conversation_id`、`id`、`request_id`、`user_message_id`、`mode` 和 `idempotency_key` 继续承担关联与幂等契约。不会复制 Question 或模型输出正文。

`async_input_hash`：按顺序编码 `async-run-input-v1`、`tenant_id`、`created_by`、`conversation_id`、规范化 `mode`、原 `approver_user_id`（无则空串）、规范化 `question`。每项均为 8 字节大端无符号字节长度加 UTF-8 原字节，拼接后算 SHA-256，转小写十六进制。问题只在受理时规范化一次；读回必须使用绑定的原 `messages` 行，检查同团队、原会话、原 ID 和 `role=user`，按存储原文重算，不再次裁剪。摘要用于查错，不代替原始输入、逐字段幂等比较或授权。

`async_profile_hash`：由可信服务端为实际模式生成。v1 沿用上述编码，依次绑定 `async-run-profile-v1`、模式、模型名、非密钥模型参数指纹、Prompt 指纹、Schema 指纹、工具目录与版本指纹、执行策略指纹。各指纹为规范化内容的 SHA-256 小写十六进制；无该能力用空串，不使用不稳定的 map 遍历顺序。实际组装和解析随真实调用方接入，届时固定各组件的字节序列和测试向量。本阶段用合成指纹验证 Store 的格式校验与原值保存，不让 Store 反向依赖 Agent、供应商或配置模块。

指纹只能核对配置，不能从摘要还原 Prompt。后续执行必须找到与原指纹相符的配置并重新比对，否则停止，不能换用最新默认值。当前权限和外发白名单仍在使用时复查；不承诺冻结文档库、外部工具结果或模型回答。

### 2.4 截止时间与身份

异步 Run 保存可信业务归属和执行上下文，但不保存任何登录凭证：

- 保存 `tenant_id`、`created_by`、`conversation_id`、`run_id`、`request_id` 和用户消息关联。
- 可信调用方只传已验签的 [CurrentIdentity.ExpiresAt](../../internal/auth/identity.go) 和服务端独立正任务预算，不接受客户端指定的期限。取锁且确认新建后，Store 读取一次数据库时间 `t`，以 `min(t + TaskBudget, CredentialExpiresAt)` 截断到 UTC 微秒，作为唯一持久化的 `async_deadline_at`。无有效预算、凭证已失效或插入前已跨期则回滚。不得取事务开始时间、`DATABASE_TIMEOUT` 或 HTTP 剩余时间代替。
- 该上限包括排队和执行，不是授权凭据。原凭证接近过期会缩短任务寿命；换新凭证重放也不能续期。不单列登录过期时间，不保存 JWT、MCP Token、角色或密码。后续 Worker 从数据库取归属，重新校验当前身份和权限，不能把任务期限当作登录成功证明、伪造新登录或放宽[委托时效检查](../../internal/auth/mcp_delegation.go)。如需突破原授权期限，先另行确认。
- 同步 `create_issue` 的 `ParentDeadline` 不变。异步 `create_issue` 入队时固定 `draft_deadline_at = async_deadline_at`、`execution_version=1`；其余两种模式的 Workflow 三列仍为 `NULL`。挂单后仍从审批创建时起独立计时 24 小时，不自动关闭已批准待核对的 Run。

## 3. 数据库迁移设计

### 3.1 新迁移

新增 `internal/store/migrations/0014_async_runs.sql`，只追加迁移，不修改 `0001` 至 `0013` 的原始字节。复用[迁移执行器](../../internal/store/migrate.go)的互斥锁、校验和及逐版本事务。升级已有环境前停旧版 API、MCP 和其他写入方，核对历史版本及表结构；确认 `0014` 登记成功、读写进程统一升级后才恢复。失败保留原库，不自动降级或带异步数据混跑旧程序。

迁移包含：

1. 为 `agent_runs` 增加上述五个异步字段。
2. 扩展 `agent_runs_status_valid`，允许 `queued`，并由新约束保证只有完整异步快照可以使用该状态。
3. 扩展 `agent_runs_finished_at_matches_status`，使 `queued` 与 `running`、`waiting_approval`、`pending_verification` 一样必须没有 `finished_at`。
4. 用 `num_nonnulls` 或显式 `IS NOT NULL` 防止半套字段因 SQL `NULL` 漏过。同步行五列全空且非 `queued`；异步行五列齐全、创建者非空、状态只能为 `queued`、版本为 `1`、投递状态只能为 `pending`，两项摘要匹配 `^[0-9a-f]{64}$`，期限有限且晚于创建时间。沿用[原归属外键和幂等唯一键](../../internal/store/migrations/0005_business_ownership.sql)及原请求唯一键。
5. `queued` 结果和用量各列均须为 SQL `NULL`，包括三个错误字段；保留[文档结果约束](../../internal/store/migrations/0003_document_answer.sql)和 Workflow 字段限制。仅异步 `create_issue` 另加两期限相等检查。
6. 在[原行级保护](../../internal/store/migrations/0012_run_approvals.sql) `agent_runs_workflow_guard()` 的普通模式提前返回之前处理三种异步模式：插入时检查仍未过期；更新时只要旧行或新行是异步就拒绝，包括同步转异步、清空绑定、延长时限、改状态或改投递事实。纯同步逻辑原样保留，包括历史归属认领。不要给后续阶段预留无条件跳转。
7. 以 [0013 的最新函数](../../internal/store/migrations/0013_run_reconciliation.sql) 为基准替换 `check_workflow_pair()`，仅把无审批单的异步 `create_issue + queued` 纳入合法组合。保留原有两条延迟约束触发器、批准后的失败码和时间条件。`approvals_guard()` 不改，挂单仍只认未超期的 `running`。
8. `tool_calls` 是子表，Run 上的 `CHECK` 不能排除它。对工具记录新增或改挂到另一 Run 的写入加定向触发器，按新 `(tenant_id,run_id)` 拒绝 `queued` 父行。同步成功收尾仍可在同一事务先插工具、再更新父行。只读详情和重放另查实际工具行，不能靠返回空切片证明从未写入。

不在 `0014` 创建 Redis Stream ID、重试次数、消费者名称、租约、死信表或通用事件表。后续阶段若需要新增投递状态值或字段，必须追加新的迁移并单独审查。

### 3.2 历史兼容

- `0001` 至 `0013` 的既有同步 Run、审批单、Issue 结果和核对终态保持原值。
- 历史同步 Run 不补造异步快照、不补造 profile hash、不迁移成 `queued`。
- 旧版已存在的 `create_issue` 约束和 `0013` 的结果核对保护必须继续有效；新迁移不能让手工审批或 `pending_verification` 退化为异步任务。
- [核对升级用例](../../internal/store/run_reconciliation_migration_integration_test.go)在 `0012` 上用当前 `StartRun`、挂单及恢复准备历史数据。查询引用新列后，最后一步改用仅测试可见、符合 `0012` 的历史写入夹具，保留原状态组合、真实触发器及 `0013` 升级前后、冲突和故障回滚证据。只改读取投影解决不了旧表上调用新 SQL 的问题；不得给生产代码增加探测列的回退分支。
- 对 `identity_migrations_integration_test.go`、`run_approval_migration_integration_test.go` 和上述六表历史比对，仅在跨版本比较时从 Run 投影排除本次新增五列，另断言五列全空。保留同版本 `reconciliationSnapshot` 的完整行断言及所有中间版本预期。
- 迁移计数由 13 增至 14；`store_test.go`、`postgres_integration_test.go` 以及所有按历史版本构造数据库的用例在最后一步统一调整。中间步骤因旧断言失败时如实记录，不删除或放宽原测试。

## 4. Store 契约与调用链

### 4.1 新增 Store 入参

新增 `Store.StartAsyncRun(ctx, params StartAsyncRunParams) (Run, bool, error)`（`ctx` 为 `context.Context`）。`StartAsyncRunParams` 复用同步 Run 的可信归属、会话、消息、请求、模式、模型和审批人字段，不含 `ParentDeadline`；额外接收以下受控输入：

```go
type AsyncExecutionParams struct {
    ContractVersion     int
    ProfileHash         string
    TaskBudget          time.Duration
    CredentialExpiresAt time.Time
}
```

`StartAsyncRunParams` 不接受 `Status`、`AsyncInputHash`、`DispatchStatus`、审批结论、Stream ID 或队列消息正文。Store 负责：

1. 与 [StartRun](../../internal/store/runs.go) 共享公共字段校验，异步问题按[现有 HTTP 规则](../../internal/httpapi/runs.go)去首尾空白后 1 至 4000 个 Unicode 字符，合法 UTF-8、无 NUL；幂等键去首尾空白后 1 至 128 个可见 ASCII 字节。空模式归一为 `auto`，仅 `create_issue` 接受并要求合法非本人候选和原 Workflow Run ID 格式。同步的期限校验仍只在同步入口执行；
2. 校验版本、指纹、正预算及非零可信到期时间；时效判断在锁后进行；
3. 用同一规范化问题计算 `async_input_hash`；
4. 在一个短事务内追加 user message、插入 `queued` Run 和 `async_dispatch_status=pending`；
5. 只在明确提交成功后返回 `created=true`；提交回滚或结果未知时返回对应错误，不向后续 Publisher 交付“已投递”结论。

`Run` 增加可空 `Async *AsyncExecutionSnapshot`，只映射五个持久化字段，同步为 `nil`。输入、快照及包含它们的类型脱敏，内部字段不参与 JSON 序列化；不修改现有 HTTP DTO。不得把 `TaskBudget` 或原凭证另存进快照。

### 4.2 创建事务

```text
可信身份与服务端快照
  -> StartAsyncRun 参数校验
  -> 检查调用 Context 仍有效
  -> 开启 READ COMMITTED 短事务
  -> 锁团队 -> 预查键确定锁集合 -> 按序锁全部相关账号 -> 同序锁成员
  -> 锁本人会话
  -> 查同一 tenant + created_by + idempotency_key
  -> 比较同步/异步方式、会话、规范化问题、mode、指定审批人
  -> 已命中：原绑定校验 -> 释放只读事务 -> 原 Run，created=false
  -> 未命中：锁后复核资格和预算 -> 追加 user message + 插入 queued Run
  -> 明确提交 -> 新 Run，created=true
```

事务复用现有 `StartRun` 的查重、[消息追加](../../internal/store/conversations.go)和约束分类，不复制第二套幂等实现。三种异步模式均先用 `lockTeamMemberTenant` 锁团队，再复用 [lockApprovalActors](../../internal/store/approval_tx.go) 按 `COLLATE "C"` 去重排序，先账号后成员，最后按团队和本人锁会话 `FOR UPDATE`。预查仅选锁集合；会话锁后不反向锁已有 Run。

新建及重放都要求当前账号启用、凭证未失效且为本团队 Developer、Maintainer 或 Admin。新建 `create_issue` 再要求指定人为本团队另一名有效 Maintainer 或 Admin。已有键不探测新候选，也不因原指定人后来失权而重建。Viewer 仍可读本人历史但不得提交或重放。异步普通模式只锁申请人，不把空候选送入账号查询。

1. 幂等查重范围仍是 `(tenant_id, created_by, idempotency_key)`。同一键的同步 Run 与异步 Run 即使 mode、问题和会话相同，也必须返回 `ErrIdempotencyConflict`，不能把一种执行方式误当成另一种重放。
2. 完全相同的异步重放只读取原 Run，`created=false`；不追加消息、不刷新会话、不改变期限、两项指纹或投递状态，也不触发投递。
3. `findRunByKey` 普通命中和 `replayAfterConflict` 共用同一比较：执行方式、会话、问题原文、规范化模式、精确审批人。新候选 Run/消息/请求 ID、服务端模型、预算或配置指纹变化不定义新请求。原任务期限已过也只返回原记录。
4. 仅 `23505` 且约束名为 `agent_runs_idempotency_unique` 时，整体回滚成功后在原预算内按同一权限和归属只读重查一次。查无、回滚失败或其他唯一冲突均不能当重放成功。即使团队锁串行化了两笔异步受理，也要覆盖同步与异步竞争。
5. `create_issue` 异步新建只保存申请人和指定审批人的持久化绑定，不创建审批单、不调用模型、不生成 Issue、不写工具记录、不发送 Redis。
6. 用户消息与 queued Run 必须同事务提交；任一步失败整体回滚，不能留下孤立消息或没有消息的 Run。
7. 操作预算取调用 Context 和 Store 超时较早者。提交前取消不发 `COMMIT`，明确回滚沿用 [knownCommitRollback](../../internal/store/issue_creation.go) 分类；三种异步模式无法确定结果时均返回 `ErrRunCommitUnknown`、零值 Run、`created=false`，优先保留未知分类。已确认提交不因随后断连改判。用 `rollbackTeamMemberTx` 独立清理，清理失败保留错误链，不用清理预算做业务写。
8. 未知结果只允许用独立连接按原团队、本人和候选 Run ID 通过 `GetRunResult` 查证，核对原会话、用户消息、请求 ID、模式及快照。查无、查询故障或不一致均不是明确回滚，不重新提交、不触发发布。禁止用可能插入的 `StartAsyncRun` 探测提交结果。

### 4.3 读取与完整性校验

本阶段调整 Store 的现有只读路径，使 queued Run 不被误报为普通 running，也不被当作已完成：

- `GetRunResult` 和同键重放：三种模式均用同一语句快照读取原消息及 Run，验证第 2.3 节绑定和无结果条件，检查有无实际工具或关联审批，不以 `COALESCE` 空串掩盖错误列。只返回原记录和内部快照，不返回输入正文；保留 Workflow 专用证据查询，不拼接分流前后的记录。
- `ListRuns`：只投影本页所需元数据并检查五列形状、状态和审批组合，不加载问题或提案、不重算正文指纹、不逐条读取详情；列表不是执行凭证。保留原排序、上限和旧 Workflow 过期候选批量锁后重读。
- `run_issue_snapshot.go`：允许无审批的 `create_issue + queued` 事实组合，验证异步字段齐全、用户消息存在且 `async_input_hash` 与原消息重算值一致；queued 有任何助手、工具、结果或审批证据都判为损坏。
- `deriveRunStatus`：只处理现有同步草拟/审批超时规则；本阶段不把 `queued` 按时间自动改成失败。
- `findRunByKey` / `replayAfterConflict`：读取并比较同步/异步执行方式；重放返回原快照，不触发新的受理或投递。

所有异步读取都按团队、当前有效成员、启用账号及本人会话与 Run 过滤，不给审批人或其他 Admin 开放代查。哈希只作为内部完整性字段，不进入 HTTP 响应、日志、错误文本或普通审批详情。`FinishRun`、`FailRun`、草拟收尾、挂单、核对均须拒绝 `queued`，保留原 `running` 守卫，不新增绕过方法。

## 5. 失败路径

| 情况 | 必须观察到的行为 |
| --- | --- |
| 契约版本、指纹、预算、可信到期时间非法，或锁等待期间凭证到期 | 格式错误在 SQL 前拒绝；锁后无有效期则拒绝，跨期插入整体回滚，不留消息或 Run。 |
| Question、身份、会话、模式或审批人不合法 | 复用现有字段级校验和权限错误，不回显问题、幂等键或快照原值。 |
| 同键完全相同的异步请求 | 返回原 queued/后续状态，`created=false`，不刷新期限、不重写快照、不产生第二条消息。 |
| 同键请求在同步与异步之间变化 | `ErrIdempotencyConflict`，不泄露原 Run 的敏感字段，不追加消息。 |
| 同键改变会话、问题、模式或审批人 | `ErrIdempotencyConflict`，不覆盖原任务绑定。 |
| 同时竞争相同幂等键 | 只有一笔创建；失败方只在具体幂等唯一约束冲突且事务已回滚后重查一次。 |
| 用户消息插入、Run 插入、锁等待或数据库约束失败 | 整体回滚；不把部分写入返回为成功。 |
| COMMIT 返回连接断开、`40003` 或结果未知 | 返回提交未知；不发布、不重试、不把任务标为已投递，后续由查询/恢复阶段处置。 |
| 入队后有人修改消息、快照、模式或归属 | 后续 Store 读取重算 hash 或触发数据库不变式失败；Worker 不执行，不把损坏数据当作正常失败。 |
| queued 行出现审批、工具、助手、结果、用量或 finished_at | 读取和数据库约束均拒绝；不把它降级为空结果或自动修复。 |
| 历史版本、校验和、结构不符或迁移失败 | 停止升级，失败版本回滚，不改写历史数据；报告冲突但不输出业务正文。 |

## 6. 改动文件

### 6.1 生产与迁移

| 文件 | 职责 |
| --- | --- |
| 新增 `internal/store/migrations/0014_async_runs.sql` | 新增 queued、异步快照字段、投递初始状态、状态迁移和不可变约束；不改旧迁移。 |
| 新增 `internal/store/async_runs.go` | 受理入参、只读快照、参数校验、输入摘要、期限计算、异步创建与提交分类。 |
| `internal/store/runs.go` | 扩展 `Run` 读模型、同步/异步幂等比较及公共校验复用；保持同步 `StartRun` 行为不变。 |
| `internal/store/run_queries.go` | queued 列表投影、异步快照校验和不派生 queued 超时。 |
| `internal/store/run_issue_snapshot.go` | 允许并严格校验无审批 queued 的 `create_issue` 快照。 |
| `internal/store/run_document_answer.go` | 仅在需要时同步状态枚举/文档结果兼容校验，不扩展业务模式。 |
| `internal/store/store_test.go`、`postgres_integration_test.go` 及历史迁移测试 | 最后一步统一更新迁移数量、文件清单和旧版本兼容夹具。 |
| `README.md` | 实施完成后补充迁移版本 14 和“queued 不等于已投递”的最小运行说明，不写未实现的 Redis/Worker 使用示例。 |

### 6.2 明确不改

本阶段不改 `internal/httpapi`、`cmd/server`、`cmd/mcp-server`、`internal/agent` 的生产调用链，不增加 Redis 依赖、环境变量、Stream 名称、Worker 进程或公开 API。后续阶段需要这些边界时另行实施。

## 7. 测试范围

所有新增和调整测试集中在本阶段最后一步；前面生产步骤只运行已有相关测试、格式、编译和必要静态检查，并记录迁移断言暂时失败。

### 7.1 单元测试

新增 `internal/store/async_runs_test.go`，由 `TestAsyncExecutionValidation`、`TestAsyncDeadlineUsesEarlierLimitAndUTCPrecision`、`TestAsyncInputHashVectorAndBinding`、`TestAsyncSnapshotValidation` 和 `TestStartAsyncRunValidatesBeforeDatabase` 覆盖：

- 版本、预算、两种上限取较早者、UTC 微秒截断、恰好到期、指纹格式、问题长度、模式和审批人组合校验；
- `async_input_hash` 的固定向量、Unicode、空审批人和 `create_issue`；
- 同一逻辑输入 hash 稳定，问题、模式、会话、租户或指定人任一变化都会改变 hash；
- `queued` 结果字段校验、同步/异步字段互斥；
- 同步与异步同键被识别为幂等冲突；
- 确定性 Fake 区分明确提交、明确回滚、提交未知、清理失败；用合成标记验证普通格式、`GoString`、错误和测试报告不含正文、指纹、幂等键、凭证、DSN 或数据库诊断。

### 7.2 PostgreSQL 集成测试

新增 `internal/store/async_runs_integration_test.go`、`async_runs_migration_integration_test.go`，入口 `TestIntegrationAsyncRun`、`TestIntegrationAsyncRunMigration`，使用专用本机 PostgreSQL 和隔离 schema：

1. 空库和 `0013` 带历史记录升级、并发与重复迁移。用 `fs.ReadFile` 原字节构造历史，仅在内存中的 `0014` 副本注入失败，验证列、约束、触发器、版本登记一起回滚，原校验和、未认领行、已批准待核对和已收尾记录不变。
2. `StartAsyncRun` 的三种 mode 创建一条消息和一条 queued Run；create_issue 有申请人/指定人绑定但没有审批单。
3. 同键串行、并发、重开连接重放；断言消息与 Run 只有一份，期限、profile hash 和 input hash 不改变。
4. 同键同步/异步双向冲突；改变会话、问题、模式、审批人，跨团队、同团队不同人及原候选失权。用独立连接和锁屏障区分普通命中与命名约束冲突重查，单测或受控事务单独命中重查分支，不靠并发次数猜测路径。其他唯一冲突、追加后失败整笔回滚。
5. queued 没有助手、工具、文档结果、审批、错误、用量和完成时间；`GetRunResult`/`ListRuns` 返回一致的 queued。
6. 直接 SQL 尝试同步转异步、半套字段、跳到 `running` 或终态、修改快照、写结果、插入或改挂工具行、挂审批均须失败。用既有同步收尾、草拟、审批及核对方法操作 queued，核对六表无变化；另有同步成功对照。
7. 原消息被篡改、hash 缺失、profile 格式错误、deadline 无效和非法状态组合均无法被读取为可执行任务。
8. 复用 [workflowLostCommit](../../internal/store/run_approval_tx_integration_test.go) 和 `commitProbe`，三种模式分别观察数据库已提交但客户端未收到确认。只命中目标提交一次，返回未知，独立连接读回原记录；另测明确回滚和查证失败。证据区分协议探针与 Fake。
9. 三种模式覆盖四角色、账号禁用、成员移除、申请人或候选降级、自审、他人会话、跨团队拒绝、本人 Viewer 可读不可提交。通过锁屏障验证先撤权与先受理、锁超时、取消、凭证等待跨期、受理后断连和到期只读不改状态，不靠固定睡眠。
10. 复跑旧同步问答、文档成功和拒答、审批暂停恢复、A/B/C 丢确认及核对测试。核对调用点，证明没有 HTTP、Agent、MCP 生产入口提交异步 Run。

测试只使用确定性 Fake 和本机真实 PostgreSQL；Fake 不能代替真实 Redis/Worker，后两者本阶段明确未验收。

## 8. 实施步骤

每一步完成后汇报实际改动、命令、失败、未执行项和待补测试，停等 Owner 明确确认；“继续”只推进已经确认的下一步。

| 步骤 | 交付 | 本步验证与待补项 |
| --- | --- | --- |
| 1 | 固定基线，抽取公共 Run 入参校验，新增异步类型、快照字段模型和 hash 规范；不接数据库迁移。 | 跑现有 Store/Run 单元测试、编译、`gofmt`、`go vet`；记录新 hash 和参数边界测试留到第 6 步。 |
| 2 | 新增 `0014_async_runs.sql`，扩展状态、字段互斥、Workflow 配对和不可变保护。 | 跑现有迁移加载/编译检查；迁移计数相关旧断言暂时失败必须记录，不修改测试掩盖。 |
| 3 | 实现 `StartAsyncRun` 的锁序、权限、两条查重路径、同步/异步冲突判断、消息和 Run 原子提交及提交分类。 | 跑已有 `StartRun`、会话锁、成员锁和错误分类测试；记录异步创建、并发、提交未知待补。 |
| 4 | 接通 `GetRunResult`、`ListRuns`、Issue 快照及重放完整性校验，复核所有旧写入口拒绝 queued。 | 跑既有查询、审批、Issue 核对和文档结果测试；记录 queued 读取、hash 篡改和非法组合待补。 |
| 5 | 同步维护 README 的迁移/运行边界，并完成生产代码自检；不接 HTTP、Redis 或 Worker。 | 跑目标包编译、静态检查、`git diff --check`；确认日志、错误和 String/GoString 无敏感快照。 |
| 6 | 集中补齐第 7 节测试，修正迁移计数及旧版夹具，执行第 9 节全部验证。 | 回填本文，分列 Fake、本机 PostgreSQL、未执行项与已知限制。核对实际 diff，按协作约定八维度自检后停等独立审查安排。 |

本阶段新增或修改的生产和测试方法、函数，代码本体超过 20 行，必须在关键步骤处写中文体内注释，说明对应代码在什么条件下做什么、为什么这样处理、失败如何退出；不能只写函数头注释或逐行复述代码。

## 9. 验证命令

在仓库根目录用 Bash 分条执行，停等后重新设置变量。中间步骤按改动选择已有测试，每步运行编译、格式和必要静态检查。第 6 步同一版本跑全量。禁止读取 `.env`、连接开发库或输出 DSN。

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

env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/store ./internal/auth ./internal/httpapi \
  ./internal/agent ./internal/tool ./internal/issue ./internal/mcpclient \
  ./cmd/server ./cmd/mcp-server -count=1 -timeout=15m

env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store ./internal/httpapi \
  ./internal/agent ./internal/auth -count=1 -timeout=15m

env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
git ls-files --others --exclude-standard
```

带库只使用显式导出的专用本机回环测试库，先按 [validateRestartDSN](../../cmd/server/main_integration_test.go) 核对目标和参数，预检 `public.vector 0.8.7`。缺环境或预检不通过即停带库部分，记为未完成。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
```

通过预检后执行带库定向回归，第 6 步确认新增用例全部命中并执行两轮带库全量：

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegration(AsyncRun.*|Migrate.*|StartRun.*|ListRuns.*|FinishRun.*|RunApproval|IssueReconciliationMigration|IssueReconciliation|IssueWriteLostCommitResponse|TeamMemberLockBudgetAndCoordination)$' \
  -count=3 -v -timeout=20m

env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
```

第 6 步另执行无库定向与全量、依赖校验和生产调用点核查：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store -run '^Test(Async|StartAsyncRun)' -count=3 -v -timeout=2m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
rg -n 'StartAsyncRun\(|RunStatusQueued' internal cmd -g '*.go' -g '!*_test.go'
```

判定要求：

- 普通测试、race、vet、build、格式检查和 `git diff --check` 分别记录退出码；Skip、无匹配和只执行 `-list` 不算通过。
- 带库测试必须注明 PostgreSQL 版本、pgvector 版本、Fake 范围和隔离 schema；真实 Redis、真实模型和完整 HTTP 异步流程本阶段未执行。
- 提交未知、并发幂等、跨模式冲突、queued 无结果和输入 hash 不一致必须有实际命中证据，不能以代码阅读或覆盖率代替。
- 阶段完成后只报告 Store 持久化能力和限制。未开放异步生产入口，不把“数据库已 queued”描述为“已投递”或“Worker 已执行”。确认隔离 schema 清理后停等，不自动提交或编写下一阶段方案。

## 第一步实施记录（2026-12-18）

- 已完成本步生产代码：
  - `internal/store/async_runs.go`：新增 `RunStatusQueued`、`AsyncDispatchStatusPending`、`AsyncExecutionParams`、`AsyncExecutionSnapshot`，并实现异步参数格式校验和固定长度前缀的 `asyncInputHash`。
  - `internal/store/runs.go`：`Run` 增加内部异步快照；拆分 `normalizeRunStartParams` 与 `validateStartRun`，同步入口继续校验 `ParentDeadline`，后续异步入口可复用公共字段校验。
- 未改迁移、HTTP、Agent、MCP、Redis、Worker 或公开 DTO；未新增测试，按方案统一留到第 6 步。
- 输入摘要规则已固定为 `async-run-input-v1` 域、租户/用户/会话/模式/审批人/规范化问题的 8 字节大端长度前缀编码；摘要和执行参数类型均提供脱敏 `String`/`GoString`。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go test -mod=readonly ./internal/store` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go test -mod=readonly -race ./internal/store` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go vet -mod=readonly ./internal/store` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go build -mod=readonly ./...` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `gofmt -l internal/store/async_runs.go internal/store/runs.go`、`git diff --check` | 通过。 |
| 默认 Go 缓存路径验证 | 未通过，原因是沙箱无权读取 `/Users/mengxiangzhi/Library/Caches/go-build`；切换仓库内缓存后相同命令通过。 |

待第 6 步补齐：异步摘要固定向量和边界、异步参数错误与脱敏断言、真实 PostgreSQL 迁移/持久化/并发/提交未知验证。第 2 步前停等 Owner 确认，不自动实施下一步。

## 第二步实施记录（2026-12-18）

- 已完成本步生产迁移：
  - 新增 `internal/store/migrations/0014_async_runs.sql`，为 `agent_runs` 增加异步契约版本、期限、配置指纹、输入摘要和投递状态字段。
  - 新增 `queued` 状态及 `finished_at` 约束分支；同步 Run 保持五个异步字段全空，异步 Run 只允许完整的 v1 `queued/pending` 快照。
  - 增加 `queued` 的结果、错误、用量和助手消息为空约束；`create_issue` 异步 Run 的 `draft_deadline_at` 必须与 `async_deadline_at` 相同。
  - 替换 Run Workflow 行级保护和跨表最终组合核对，保留 `0012`、`0013` 的同步审批/核对组合；异步 Run 本步只允许插入，不能修改状态、绑定、快照或投递事实。
  - 新增工具记录父状态触发器，禁止 `queued` Run 插入或挂接 `tool_calls`。
- 复核并修正了 PostgreSQL `CHECK` 三值逻辑：异步字段完整性改用 `num_nonnulls`，期限匹配显式要求两端非空，避免半套快照因表达式结果为 `NULL` 而绕过约束。
- 未改 `0001` 至 `0013`，未接入 `StartAsyncRun`、Redis、Publisher、Worker、HTTP、Agent 或 MCP；未新增测试，按方案统一留到第 6 步。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `git diff --check` | 通过。 |
| SDK `gofmt -l internal/store/async_runs.go internal/store/runs.go` | 通过，无输出。 |
| `go build ./...` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go vet ./internal/store` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go test ./internal/store` | 失败，唯一失败为旧迁移数量断言仍期望 13，实际嵌入迁移为 14；按方案留待第 6 步统一调整，未修改测试掩盖。 |
| `go test -race ./internal/store` | 同上，唯一失败为旧迁移数量断言 13/14；未发现 race 报告。 |
| `DATABASE_TEST_URL` PostgreSQL 集成测试 | 未执行：环境变量未设置。尝试启动隔离 PostgreSQL 17 临时实例时被沙箱禁止共享内存，未连接任何项目数据库。 |

待第 6 步补齐：迁移数量及历史夹具、真实 PostgreSQL 约束/触发器/升级回滚验证，以及异步创建和读取测试。第二步完成后停等 Owner 确认，不自动实施第三步。

## 第三步实施记录（2026-12-18）

- 已完成本步生产代码：
  - `internal/store/async_runs.go`：新增 `StartAsyncRunParams` 和 `Store.StartAsyncRun`，实现三种模式的异步受理事务。
  - 受理事务按团队、账号、成员、本人会话的固定顺序加锁；申请人要求当前启用且具备 Developer、Maintainer 或 Admin 权限，`create_issue` 另要求指定审批人为另一名启用的 Maintainer 或 Admin。
  - 在锁后用数据库时钟计算 `min(db_now + TaskBudget, CredentialExpiresAt)`，转为 UTC 微秒并拒绝已跨期任务；`create_issue` 同步保存 `draft_deadline_at` 和 `execution_version=1`。
  - 用户消息和 `queued/pending` Run 在同一事务提交；明确回滚不返回成功，提交结果未知返回 `ErrRunCommitUnknown` 和零值结果。
  - 增加冲突后的异步重查，重新执行权限/归属锁序；异步重放只读取原 Run，验证输入摘要和完整快照，不刷新原期限、模型、配置指纹或投递状态。
  - `internal/store/runs.go`：同步入口遇到 `queued` Run 不再误判为同步重放；幂等查询继续复用公共绑定比较，Workflow 字段读取保持兼容。
- 未接入 `GetRunResult`、`ListRuns`、Issue 快照读取、HTTP、Agent、MCP、Redis 或 Worker；未新增测试，按方案统一留到第 6 步。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| SDK `gofmt`、`git diff --check` | 通过。 |
| `go build ./...` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go vet ./internal/store` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go test ./internal/store -run '^TestRun'` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go test -race ./internal/store -run '^TestRun'` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go test ./internal/store -run 'TestRun|TestEmbeddedMigrationsAreUsable'` | 失败，仍仅为旧迁移数量断言 13/14；未修改测试掩盖。 |
| PostgreSQL 异步受理、并发幂等和提交未知验证 | 未执行：`DATABASE_TEST_URL` 未设置，且本机临时 PostgreSQL 受沙箱共享内存限制未能启动。 |

待第 6 步补齐：`StartAsyncRun` 成功/失败/并发/提交未知集成测试、迁移数量和历史夹具调整，以及与查询和完整性校验的联调。第三步完成后停等 Owner 确认，不自动实施第四步。

## 第四步实施记录（2026-12-18）

- 已完成本步生产代码：
  - `internal/store/runs.go`：`GetRunResult` 读取并校验异步五列；对 queued Run 核对用户消息角色、原始消息内容重算的 `async_input_hash`，拒绝助手消息、错误、工具用量或其他执行结果；同步/异步字段继续保持互斥。
  - `internal/store/async_runs.go`：抽出统一的异步快照列校验，供重放、详情和列表读取复用；缺列、错版本、非法摘要、期限或投递状态均返回 `ErrInvalidAsyncRunData`。
  - `internal/store/run_queries.go`：列表读取校验异步快照形状和 queued 状态，但不读取问题正文、不重算输入摘要、不改变公开 `RunSummary` 投影。
  - `internal/store/run_issue_snapshot.go`：允许无审批的 `create_issue + queued` 快照；校验原用户消息摘要，并拒绝 queued 的审批、工具、助手、结果和完成状态。
- 未改 HTTP、公开查询 DTO、Redis、Publisher、Worker、Agent 或 MCP；已有同步收尾路径仍通过 `status='running'` 守卫拒绝 queued。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| SDK `gofmt`、`git diff --check` | 通过。 |
| `go build ./...` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go vet ./internal/store` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| Store 查询、Issue、文档、审批相关定向测试 | 通过。 |
| Store 查询、Issue、文档、核对相关 race 定向测试 | 通过。 |
| `TestEmbeddedMigrationsAreUsable` | 失败，唯一原因仍为迁移数量断言 13/14；按方案留到第 6 步统一调整，未修改测试掩盖。 |
| PostgreSQL 异步读取、hash 篡改和非法组合验证 | 未执行：`DATABASE_TEST_URL` 未设置，且本机临时 PostgreSQL 受沙箱共享内存限制无法启动。 |

待第 6 步补齐：queued 三种模式读取、create_issue 无审批快照、原消息篡改、半套字段和工具/审批污染的 PostgreSQL 集成测试；迁移数量和历史夹具调整。第四步完成后停等 Owner 确认，不自动实施第五步。

## 第五步实施记录（2026-12-18）

- 已更新 `README.md`：
  - 运行顺序和 MCP 启动顺序登记到 `0001`～`0014`。
  - 新增 `0014_async_runs.sql` 的迁移说明和升级边界。
  - 明确 `queued` 只代表数据库受理，不代表 Redis 投递成功或 Worker 已执行。
  - 明确本阶段尚未接入异步 HTTP、Redis、Publisher、Worker、领取、取消、恢复和自动过期处置。
  - 记录异步 Run 只保存不含凭证的归属与执行快照，不保存 JWT、Prompt、完整模型输出、工具参数或工具结果。
- 已完成生产代码自检：异步摘要、用户输入、幂等键、凭证和数据库连接信息没有进入新增日志或错误文本；类型的 `String`/`GoString` 仍为脱敏固定文本。
- 未新增 HTTP、Redis、Publisher、Worker 或测试；未修改 `.idea/.gitignore`、`AGENTS.md` 等已有用户改动。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `gofmt -l cmd internal` | 通过，无输出。 |
| `git diff --check` | 通过。 |
| `go build ./...` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| `go vet ./...` | 通过；使用仓库内 `GOCACHE=$PWD/.gocache`。 |
| 生产代码敏感信息扫描 | 通过；未发现异步输入、摘要、幂等键、凭证或 DSN 被拼入日志/错误。 |

第五步完成后停等 Owner 确认，不自动实施第六步测试补齐和整体验收。

## 第六步实施记录（2026-12-18）

- 已补齐测试与迁移断言：
  - `internal/store/store_test.go`：完整迁移版本由 13 更新为 14，并校验 `0014_async_runs.sql` 的异步字段、queued 工作流核对和工具记录保护。
  - `internal/store/postgres_integration_test.go`：真实迁移清单加入 `0014_async_runs.sql`；历史版本测试仍按各自目标版本构造，不修改 `0001`～`0013`。
  - `internal/store/async_runs_test.go`：覆盖异步参数校验、任务预算与凭证期限取较早者、UTC 微秒截断、输入 Hash 固定向量和绑定变化、快照完整性及脱敏格式。
  - `internal/store/async_runs_integration_test.go`：覆盖三种模式的 queued/pending 持久化、同键重放、消息/Run/审批/工具/Issue 数量、`GetRunResult`、`ListRuns`、同步/异步幂等冲突、旧同步收尾拒绝 queued、工具子表保护和 queued 状态跳转保护。
- 未改生产 HTTP、Agent、MCP、Redis、Publisher 或 Worker；异步入口仍只有 Store 契约，不代表已投递或已执行。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/store -count=1` | 通过；包含新增异步单测和迁移断言。 |
| `go test -race ./internal/store` | 通过。 |
| `go vet ./...` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过，无输出。 |
| `go test ./...` | 未全量通过：`internal/store` 通过；其他包有沙箱禁止本机 TCP/Unix socket 监听的既有测试失败，另有 Git 临时目录环境告警导致的既有 Git 夹具失败。 |
| `go test -race ./...` | 未全量通过：同样受沙箱禁止本机监听影响；未观察到 Store race。 |
| `DATABASE_TEST_URL` 真实 PostgreSQL 集成测试 | 未执行，环境变量未设置；新增 `TestIntegrationAsyncRun*` 已编译但按门控跳过，不能视为真实 PostgreSQL 验收通过。 |
| 生产代码敏感信息检查 | 通过；异步输入、Hash、幂等键、凭证和 DSN 未进入新增日志或错误文本。 |

第六步完成，当前阶段仅在 Fake 和编译层面通过；真实 PostgreSQL 的迁移、受理、并发、约束、读取和提交未知验收待提供专用回环数据库后执行。下一步停等独立审查安排，不自动提交或编写第二阶段方案。
