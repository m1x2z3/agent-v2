# 第七周第四阶段：异步 API 提交、查询、取消及审批衔接

- 基线 `main@9e91a6f`。**第 4/6 阶段，实施完成 6/6 步。**
- 依据：[第七周总体计划](agent-v2-mainline-first-17-weeks.md)、[第七周第一阶段](week7-stage1-async-run-persistence.md)、[第七周第二阶段](week7-stage2-redis-publisher.md)、[第七周第三阶段](week7-stage3-worker-consumer.md)及[协作约定](../../AGENTS.md)。
- 第七周六个阶段仍为：1. 异步任务契约与持久化；2. Redis Streams 与 Publisher；3. Worker 消费执行与 ACK；**4. 异步 API 提交/查询/取消及审批衔接**；5. 故障恢复与可靠性；6. 端到端验收。本文只展开第四阶段。
- 本阶段先补 HTTP 到现有 Store、Publisher、Worker 和审批查询/恢复链路的真实连接，再补阶段末测试；不把 Redis 或 Worker 的“存在”当作任务已完成。

## 1. 目标与非目标

### 1.1 唯一目标

让客户端可以安全地：

1. 通过现有 Run 入口提交异步任务，并得到明确的数据库受理事实和 Redis 投递事实；
2. 查询异步 Run 的排队、领取、执行、审批等待、核对和终态；
3. 在任务尚未被 Worker 领取时取消任务，并让迟到消息不再执行；
4. 让异步 `create_issue` 继续使用已有审批 API、审批绑定和批准后恢复流程；
5. 保持现有同步 Run 的默认行为、路径、响应语义和审批状态机不变。

阶段演示目标：

- `POST /conversations/{id}/runs` 使用 `execution=async` 后返回 `202`，Run 为 `queued`，响应明确区分 `pending`、`published` 或 `unknown`；
- 请求断开或客户端重放不会重新追加用户消息、刷新期限、重新发布或重复执行；
- `GET /runs/{id}` 和会话 Run 列表能展示异步投递事实，但不依赖 Redis，也不返回输入摘要、Stream ID、幂等键或执行凭证；
- `POST /runs/{id}/cancel` 只能取消尚未领取的异步 Run；Worker 迟到消费时只补 ACK，不调用模型或工具；
- 异步 `create_issue` 进入 `waiting_approval` 后，审批前不创建 Issue，审批人仍通过已有审批接口批准/拒绝，批准后沿用已有一次性恢复和结果核对。

### 1.2 非目标

- 不修改现有同步 Run 的默认行为、状态码、幂等语义或已有 DTO 的字段含义；省略 `execution` 仍是同步执行。
- 不实现自动重试、Pending 扫描、XAUTOCLAIM、租约、死信、接管、Outbox/Inbox、背压或多 Worker 并发治理；这些属于第五阶段或第九周补强。
- 不因为 Redis 不可用阻断 `cmd/server` 启动；异步任务只能在依赖契约具备时受理，发布结果未知不自动重发。
- 不直接删除 Redis Stream entry，不调用 `XACK` 代替数据库取消，不强制中断已经领取的 Agent、工具或 Issue 写入。
- 不为 `create_issue` 新增审批状态、审批端点或第二套审批恢复逻辑；继续复用现有 `approvals`、`ApprovalDecisionRunner` 和 `ResumeApprovedIssue`。
- 不在本阶段把 `running` 或 `pending_verification` 改成可安全取消；无法证明停止外部执行时不伪造取消事实。
- 不引入 Gin、Kafka、新的模型供应商或第八周配置管理 UI。
- 不把 Question、Prompt、Answer、完整模型输出、工具参数/结果、JWT、MCP Token、数据库 DSN、幂等键、输入摘要或配置指纹写入日志、错误响应、Redis 公开字段或普通 HTTP DTO。

## 2. 核心契约

### 2.1 提交入口

复用现有：

```text
POST /conversations/{conversation_id}/runs
Idempotency-Key: <现有幂等键>
Content-Type: application/json
```

请求体在现有 `question`、`mode`、`approver_user_id` 之外增加一个可选字段：

```json
{
  "question": "查询最近的错误日志",
  "mode": "auto",
  "execution": "async"
}
```

`execution` 只允许：

- 缺省或 `"sync"`：沿用当前同步路径；
- `"async"`：走本阶段异步受理路径。

不接受布尔值、大小写变体、任意其他字符串或查询参数替代 `execution`。`execution` 不是 `RunMode`，不能改变 `auto`、`documents`、`create_issue` 的业务分流。

异步受理调用链固定为：

```text
认证与角色门禁
  -> 严格解析 question/mode/approver/execution
  -> 取得可信服务端 profile hash、任务预算和身份到期时间
  -> Store.StartAsyncRun
      -> 同事务追加 user message + queued Run
      -> 幂等命中只返回原 Run，不追加消息、不刷新期限
  -> 仅对本次 created=true 的 Run 调用 Publisher.PublishAsyncRun
  -> 以 Publisher 已知结果构造 202 受理响应
```

重要边界：

1. `StartAsyncRun` 明确提交成功前不调用 Publisher；提交结果未知时不发布、不重试，并返回提交未知分类。
2. 完全相同的异步幂等重放不再次调用 Publisher。若原任务尚未有投递确认，响应保留数据库当前 `pending`/`unknown` 事实，等待第五阶段处置。
3. Publisher 的 `confirmed` 或 `already_published` 只把投递事实显示为 `published`，不把 Run 改成 `running`，也不表示 Worker 已领取或业务已成功。
4. Publisher 返回未知或持久化确认失败时，不在 HTTP 层盲目重发；响应保留 `unknown` 或“事实待核对”分类，后续查询仍以数据库为准。
5. API 不要求 HTTP 进程装配 Agent 才能受理异步 Run；执行由独立 Worker 完成。服务端必须有可信的异步 profile hash、正任务预算和 Publisher 依赖，否则在写入 Run 前返回固定的 `ASYNC_NOT_READY`。

### 2.2 异步响应

同步响应保持现有结构和字段含义。只有异步 Run 增加一个 `async` 对象，避免把内部投递字段混入所有历史响应：

```json
{
  "request_id": "req_x",
  "run_id": "run_x",
  "status": "queued",
  "created": true,
  "async": {
    "dispatch_status": "published",
    "deadline_at": "2026-12-15T12:00:00Z"
  }
}
```

`async.dispatch_status` 只允许 `pending`、`published`、`unknown`，来自数据库投递事实或本次 Publisher 的明确结果。`deadline_at` 是异步任务截止时间，不是登录凭证，也不延长凭证有效期。

响应不得包含：

- `async_input_hash`、`async_profile_hash`；
- Redis Stream ID、发布尝试时间、Redis key；
- Idempotency-Key、Question、Prompt、审批提案正文或 Worker 内部错误；
- `pending` 时虚构已发布；`unknown` 时改写成失败后重试。

新任务返回 `202 Accepted`。完全相同的幂等重放返回 `200`，不重新受理、不重新发布；查询接口仍按现有 `GET` 状态码工作。

### 2.3 查询

现有两个查询入口继续复用 Store：

```text
GET /runs/{run_id}
GET /conversations/{conversation_id}/runs
```

查询响应对异步 Run 增加同样的 `async` 投影；列表只返回 `dispatch_status` 和必要的截止时间，不加载 Question、审批提案正文、工具参数或模型结果全文。数据库是任务状态和投递事实的唯一权威，Redis 不可用不能使查询失败。

状态展示边界：

| Run 状态 | HTTP 查询含义 |
| --- | --- |
| `queued` | 已持久化，可能 `pending`、`published` 或 `unknown`；不表示已执行 |
| `running` | Worker 已领取，不能据此推断 ACK 已完成 |
| `need_input` | Worker 已结束草拟并需要用户补充信息 |
| `waiting_approval` | 已生成审批单，审批前不创建 Issue |
| `pending_verification` | 已批准但结果需要沿用既有核对流程，不自动重跑 |
| `succeeded`/`failed`/`canceled` | 数据库已保存终态 |

异步 Run 重放与查询都必须复用 Store 的完整性校验；发现消息、摘要、投递字段或审批组合损坏时返回稳定内部错误，不用空结果掩盖损坏。

### 2.4 取消

新增：

```text
POST /runs/{run_id}/cancel
```

请求不得带查询参数或正文。仅允许当前 Run 创建者在同租户内调用，入口至少要求 `OperationCancelRun` 对应的 Developer、Maintainer 或 Admin 角色；Store 再用 Run 所有权和异步字段做最终判断。

取消状态机只开放：

```text
queued (pending/published/unknown) -> canceled
```

取消写入固定的 `error_code=ASYNC_RUN_CANCELED`、`error_stage=http`、`error_op=cancel` 和 `finished_at`。所有异步绑定、期限、审批人、投递事实和消息关联保持不变。

其他状态边界：

- `running`：返回 `RUN_NOT_CANCELLABLE`，不修改状态；不能承诺中断模型、工具或外部写操作。
- `waiting_approval`：不由取消接口改写审批结论；继续使用审批人拒绝流程。取消接口返回不可取消，避免申请人伪造审批决定。
- `pending_verification`：返回不可取消，交给现有核对入口判断目标事实。
- `need_input`、`succeeded`、`failed`、已 `canceled`：终态或独立流程状态，不重新执行；重复取消返回稳定的不可取消/已结束结果，不产生新副作用。

`CancelAsyncRun` 必须使用条件更新与数据库行锁保证和 Worker 领取竞争互斥。取消不删除 Redis 消息；迟到消息进入 `ClaimAsyncRun` 时被识别为已处理，Worker 只 ACK，不调用 Agent、工具或审批恢复。

### 2.5 审批衔接

异步 `create_issue` 的链路为：

```text
HTTP async submit
  -> queued + no approval row
  -> Worker claim
  -> PrepareIssueDraft
  -> need_input 或 waiting_approval
  -> 既有 GET /approvals/{id}
  -> 既有 POST /approvals/{id}/approve 或 /reject
  -> ApprovalDecisionRunner
  -> 既有 ResumeApprovedIssue / pending_verification / succeeded|failed
```

必须保持：

1. `queued` 阶段不创建审批单，不调用 `create_issue`，不写 Issue；
2. 只有 Worker 草拟成功并由 `PauseIssueRun` 在事务内生成审批单后，Run 才进入 `waiting_approval`；
3. 审批详情继续按当前参与人权限返回，提案绑定、审批人资格、工具版本和目标前提不从 HTTP 异步字段重新构造；
4. 首次批准、重复批准、拒绝、过期、目标已存在和结果未知继续使用第六周已有分类；
5. 重启后通过 Run 查询和审批查询继续已有流程，不新增后台自动恢复，不把审批等待扩展成第五阶段的重试/接管。

### 2.6 执行 profile

HTTP 和 Worker 必须使用同一份服务端生成的 profile hash。第八周配置管理尚未实现，因此本阶段只定义不可变的 v1 计算输入：

```text
async-run-profile-v1
mode
LLM model
非密钥模型参数指纹
Prompt/Schema/工具目录与工具版本指纹
执行策略与审批协议版本
```

规范化后计算小写 SHA-256。原始 Prompt、密钥、完整配置和工具参数不进入 Run、日志或响应。API 受理时把对应 mode 的 hash 传给 `StartAsyncRun`；Worker 启动时计算同一 hash，领取后在调用 Agent 前比较，不一致则写入固定失败证据并 ACK，不用最新默认配置执行旧任务。

本阶段不承诺历史缺失 profile hash 可被补造；没有匹配 profile 的异步任务不得执行。

## 3. 改动文件

### 3.1 生产代码与迁移

| 文件 | 职责 |
| --- | --- |
| 新增 `internal/store/migrations/0017_async_api_cancel.sql` | 允许异步 `queued -> canceled`，同步更新异步 `check_workflow_pair()` 和行级状态保护；不改变既有审批状态机。 |
| 新增 `internal/store/async_cancel.go` | `CancelAsyncRunParams`、条件取消、所有权校验、重复取消和不可取消状态分类；不删除 Redis 消息。 |
| `internal/store/runs.go`、`internal/store/run_queries.go`、`internal/store/async_runs.go` | 扩展异步读模型/列表投影与完整性核对，复用现有 `Run`/`RunResult`，保持同步查询行为。 |
| `internal/httpapi/handler.go`、`internal/httpapi/authorization_gate.go`、`internal/httpapi/business_dispatch.go` | 增加精确的 `/runs/{id}/cancel` 路由、方法/权限门禁和异步依赖检查。 |
| 新增 `internal/httpapi/async_runs.go` | 异步请求解析、受理/发布编排、取消处理、稳定错误映射和异步响应投影。 |
| `internal/httpapi/runs.go`、`internal/httpapi/queries.go` | 保持同步分支不变，增加异步创建重放、详情和列表的 `async` 响应投影。 |
| `internal/httpapi/handler.go` 或独立接口文件 | 增加可选 `AsyncPublisher`、异步任务预算和 profile provider；未装配时同步请求仍可用，异步请求在写库前返回 `ASYNC_NOT_READY`。 |
| `internal/auth/authorization.go` | 增加固定 `OperationCancelRun`，只列出角色矩阵，不接收动态操作名。 |
| `internal/config/config.go`、`internal/config/redis.go`、`.env.example` | 增加异步任务预算和 profile 版本/策略输入的最小配置校验；不在配置加载时 Ping Redis。 |
| 新增 `internal/config/async_profile.go` | 以固定规范化顺序计算三种 RunMode 的 profile hash；禁止密钥和正文参与输出。 |
| `cmd/server/main.go` | 创建 Redis client/Publisher 并注入 HTTP Handler；Redis client 只构造不连接，Redis 不可用不能阻断同步服务。 |
| `cmd/worker/main.go`、`internal/queue/worker.go` | 注入并校验当前 profile hash，profile 不匹配时不调用 Agent；不改变单 Worker、ACK 和 Pending 边界。 |
| `internal/httpapi/*_test.go`、`internal/store/*_test.go`、`internal/config/*_test.go` | 第六步集中补齐确定性测试和迁移断言；不删除既有测试。 |
| `README.md`、必要的 API 文档 | 记录 `execution=async`、受理/投递事实、取消边界和 Worker/Redis 可选启动说明，不描述第五阶段尚未实现的自动恢复。 |

### 3.2 明确不改

- 不改 `internal/agent` 的三种业务入口和审批决定图的状态机；
- 不改 `internal/queue/publisher.go` 的重试边界，不在 HTTP 层重复调用 Publisher；
- 不改 Redis Stream 协议字段，不把 Question 或 HTTP 请求体放入 Stream；
- 不改 `internal/store/approval_execute.go` 的写入与核对事务；
- 不引入新的审批表、消息表、租约表、重试字段或死信表；
- 不接入 `compose.yaml` 的第八周整体验收编排。

## 4. 调用链与数据流

### 4.1 异步提交

```text
HTTP request
  -> authorization gate: OperationCreateRun
  -> parse execution=async
  -> identity.ExpiresAt + server task budget + mode profile hash
  -> Store.StartAsyncRun
      -> team/user/member/conversation lock
      -> idempotency lookup
      -> user message + queued Run commit
  -> Publisher.PublishAsyncRun(created Run only)
  -> map confirmed/already_published/unknown/not-attempted
  -> 202 response without Question or Redis diagnostics
```

数据库提交失败、提交未知、权限失败、会话不存在或审批人无效时，不调用 Publisher。发布未知时不把响应改成“执行失败”，也不自动补发。

### 4.2 查询和审批

```text
GET run/list
  -> current identity
  -> Store.GetRunResult/ListRuns
  -> verify async snapshot and approval pairing
  -> map safe async projection

Worker
  -> ClaimAsyncRun
  -> execute existing Agent branch
  -> PauseIssueRun for create_issue
  -> existing approval API/decision graph
  -> existing ResumeApprovedIssue and reconciliation
```

查询只读 PostgreSQL。审批决定仍按当前审批参与者和绑定哈希授权，不因 Run 创建者是异步任务而放宽审批权限。

### 4.3 取消与迟到消息

```text
POST /runs/{id}/cancel
  -> current identity and OperationCancelRun
  -> Store.CancelAsyncRun conditional update
  -> canceled terminal fact
  -> Redis entry remains
  -> Worker ClaimAsyncRun sees AlreadyHandled
  -> XACK only, no Agent/tool/approval execution
```

若取消和领取同时到达，只有一个事务能先完成合法状态迁移；另一个调用根据数据库事实返回已取消或不可取消，不猜测外部执行结果。

## 5. 失败路径

| 情况 | 必须观察到的行为 |
| --- | --- |
| `execution` 缺省/`sync` | 完全沿用现有同步 Run 路径和响应，不调用 `StartAsyncRun`。 |
| `execution=async` 但 Publisher、profile 或任务预算未装配 | 在创建 Run 前返回 `503 ASYNC_NOT_READY`，不追加消息、不留下 queued Run。 |
| 异步 StartRun 参数、权限、会话、审批人或期限非法 | 返回现有稳定错误分类，不调用 Redis，不暴露原始输入。 |
| 异步 Run 数据库提交明确失败 | 不发布，不返回已受理；事务整体回滚。 |
| 异步 Run 数据库提交结果未知 | 返回 `RUN_COMMIT_UNKNOWN`，不发布、不重试，要求通过查询核对。 |
| Publisher 明确确认 Redis 发布 | 返回 `202` 和 `async.dispatch_status=published`；Run 仍为 `queued`。 |
| Publisher 结果未知 | 返回 `202` 和 `async.dispatch_status=unknown`；不自动重发、不伪造失败。 |
| Publisher 未尝试且 Run 已落库 | 返回 `202` 和 `pending`，后续由第五阶段发现/处置；不在本请求里重发。 |
| 同一幂等键完全重放 | 返回原 Run，`created=false`；不追加消息、不刷新期限、不再次调用 Publisher。 |
| 同键改变问题、会话、模式、审批人或 sync/async 执行方式 | 返回 `409 IDEMPOTENCY_CONFLICT`，不覆盖原任务。 |
| 查询时 Redis 不可用 | 查询仍按 PostgreSQL 返回状态；不把 Redis 故障当成 Run 不存在。 |
| 查询发现异步快照、原消息摘要或审批组合损坏 | 返回固定内部错误，不返回正文，不自动修复或执行。 |
| 取消 `queued` Run | 原子写入 `canceled` 终态，保留投递事实和快照，不删除 Stream entry。 |
| 取消 `running`、`waiting_approval`、`pending_verification` 或成功终态 | 返回 `409 RUN_NOT_CANCELLABLE`，不改变审批或执行事实。 |
| 迟到消息对应已取消 Run | Worker 只 ACK，不调用模型、工具或审批恢复。 |
| Worker profile hash 与 Run 不一致 | 不调用 Agent，写入固定失败证据并按既有 ACK 规则收尾。 |
| 异步 `create_issue` 尚未生成审批单 | 不允许审批决定、不写 Issue；Run 只能由 Worker 进入 `need_input`、`waiting_approval` 或确定失败。 |
| 审批批准、拒绝、重复决定、过期、目标已存在或结果未知 | 继续复用第六周错误分类和核对入口，不新增 HTTP 旁路。 |

## 6. 分步实施步骤

本阶段共 6 步。新增和调整的单元测试、集成测试及完整验证统一放在第 6 步；前 1～5 步只运行受影响的既有测试、格式、编译和静态检查，并记录待补测试清单。每完成一步停下，等待 Owner 明确“继续”。

### 第 1 步：冻结异步 HTTP 契约和依赖装配

- 新增 `execution=sync|async` 的严格解析契约、异步响应投影和稳定错误码。
- 为 Handler 增加可选 Publisher、异步任务预算和 profile provider 的最小依赖边界。
- 在 `cmd/server` 构造 Redis client/Publisher；构造阶段不 Ping Redis，Redis 不可用不影响同步服务启动。
- 增加 `ASYNC_TASK_BUDGET` 或等价服务端配置，定义 profile hash 的固定输入和版本。
- 增加取消路由、操作名和方法门禁的骨架，但不在本步实现数据库取消迁移。
- 待补测试：严格 execution 类型、旧同步请求无行为变化、缺少异步依赖时拒绝且不写库、Redis 不可用不阻断启动。

**状态：已完成。** 已冻结请求字段、响应安全投影、异步依赖边界、取消路由骨架、
异步任务预算/profile 配置和 Redis Publisher 的非连接式装配。实际异步提交、数据库取消迁移
及新增测试仍按第 2～6 步执行。

### 第 2 步：接通异步提交和发布结果

- 在现有 Run 创建处理器中分离同步/异步分支；异步分支调用 `StartAsyncRun`，不调用 HTTP Agent。
- 仅在 `created=true` 时调用一次 `PublishAsyncRun`；幂等重放不发布。
- 将 Publisher 的 confirmed/already-published/unknown/not-attempted 映射到 `202` 受理响应，不泄露 Redis 原始错误。
- 调整异步重放逻辑：queued/running 不走同步的 `RUN_IN_PROGRESS` 语义，改为返回当前异步快照；同步 running 仍保持原行为。
- 待补测试：三种 mode、首次受理、完全重放、sync/async 冲突、发布成功、发布未知、发布未尝试和提交未知。

### 第 3 步：接通查询投影和审批状态展示

- 扩展 `GET /runs/{id}` 和会话 Run 列表的安全异步投影，复用 `GetRunResult`/`ListRuns`，不访问 Redis。
- 对 `queued`、`running`、`need_input`、`waiting_approval`、`pending_verification` 和终态校对响应字段。
- 确认异步 `create_issue` 的审批关联只在 Worker `PauseIssueRun` 成功后出现；审批前不返回虚构审批单。
- 校对已有审批详情、批准、拒绝和重启后查询链路，不增加旁路恢复。
- 待补测试：投递状态查询、Redis 断开仍可查询、列表不含敏感摘要、审批等待/批准/拒绝的响应一致性。

### 第 4 步：实现异步取消和迟到消息保护

- 新增 `0017_async_api_cancel.sql`，只开放异步 `queued -> canceled`，同步更新异步工作流组合约束。
- 实现 `Store.CancelAsyncRun` 的条件更新、所有权校验、重复取消和不可取消分类。
- 接通 `POST /runs/{id}/cancel`，保证正文/查询参数拒绝、当前用户和租户隔离、稳定错误映射。
- 核对 Worker 对 `canceled` Run 的 `AlreadyHandled` 分支，迟到消息只 ACK，不执行模型、工具或审批。
- 待补测试：取消与领取并发、pending/published/unknown 三种投递事实下取消、跨租户/他人取消、running/审批等待/终态拒绝、迟到消息不执行。

### 第 5 步：完成 profile 校验和审批恢复衔接

- 让 API 和 Worker 使用同一 profile hash provider；Worker 在调用 Agent 前拒绝不匹配的旧任务。
- 校对异步 `auto/documents` 收尾与既有 HTTP 查询一致，确保不会因 HTTP 断连丢失后台生命周期。
- 校对异步 `create_issue` 的 `need_input -> waiting_approval -> pending_verification/succeeded|failed` 链路，确保审批前无写操作、重复审批不重复创建。
- 更新 `cmd/worker` 的 profile 装配说明；不新增自动恢复、重试、接管或死信。
- 待补测试：profile 漂移不执行、三种 Agent 分流、审批后恢复、重复审批、结果核对和异步查询重启连续性。

### 第 6 步：集中补齐测试、文档并完成阶段验证

- 新增/调整 HTTP、Store、Config 和 Worker 的确定性 Fake 测试，覆盖成功路径与关键失败路径。
- 新增显式 PostgreSQL 集成测试：迁移 0017、异步提交、幂等、查询、取消竞争、状态约束和审批衔接。
- 在显式设置 `DATABASE_TEST_URL` 与 `REDIS_TEST_ADDR` 时分别执行真实 PostgreSQL/Redis 验证；Fake 结果单独报告。
- 更新 README、`.env.example` 和迁移清单，明确 `queued`、`published`、`unknown` 与取消边界。
- 执行第 8 节全部命令，记录每条命令退出码；验证完成后停等独立代码审查，不自动提交或推送。

**状态：已完成。** 已补齐 Worker profile 失败收尾、HTTP 取消和异步重放的确定性测试，
增加 profile hash/config 边界测试、0017 PostgreSQL 集成测试和迁移清单校验；README、
`.env.example` 与本阶段边界说明已同步到 `0017`。完整验证结果将在阶段复审汇报中如实列出。

## 7. 测试范围

### 7.1 HTTP 单元测试

使用确定性 Fake Store、Publisher、Identity 和 Worker 状态，覆盖：

1. 缺省/sync/async execution 解析及未知字段、重复字段、错误类型；
2. 异步三种 mode 的 `202` 受理、响应投影和不调用 HTTP Agent；
3. StartAsyncRun 失败、提交未知、Publisher confirmed/already/unknown/not-attempted；
4. 完全幂等重放不追加消息、不刷新 deadline、不重复 Publisher；
5. sync/async 复用同一幂等键返回冲突；
6. GET 详情与列表展示异步投递事实，不依赖 Redis、不泄露 hash/Stream ID/正文；
7. 取消请求的权限、租户、方法、正文/查询参数、状态边界和稳定错误码；
8. 异步 create_issue 查询审批等待，不在审批前返回 Issue 或执行结果；
9. 所有请求响应、错误和日志不包含测试 Question、Answer、Prompt、Token、幂等键或 Redis 原始错误。

### 7.2 Store 单元与 PostgreSQL 集成测试

覆盖：

- `0017` 迁移登记、重复迁移、失败回滚和历史同步/审批 Run 不变；
- `queued -> canceled` 只允许异步 Run，绑定字段和投递事实不可变；
- pending/published/unknown 三种投递事实都能安全取消；
- 取消与 `ClaimAsyncRun` 并发时最多一个合法状态迁移；
- `running`、`waiting_approval`、`pending_verification` 和终态的取消边界；
- 取消后的迟到消息被 `ClaimAsyncRun` 识别为已处理；
- 异步提交同键串行/并发、消息唯一性、deadline/profile/input hash 不漂移；
- `GetRunResult`/`ListRuns` 的异步投影、损坏快照拒绝和审批组合校验；
- `create_issue` 异步草拟、审批决定、重复审批、目标冲突和结果核对沿用既有约束。

### 7.3 Config、Publisher 和 Worker 测试

覆盖：

- 任务预算、profile hash 固定向量、不同 mode/模型/策略变化会改变 hash；
- 配置格式化、错误和日志不泄露 API Key、密码、DSN、Prompt 或摘要；
- Worker profile 不匹配不调用 Agent，数据库失败收尾/ACK 规则不改变；
- Redis 不可用时 Publisher 结果按 pending/unknown 分类，HTTP 不自动重发；
- 真实 Redis 只在显式 `REDIS_TEST_ADDR` 下执行，不能连接默认开发实例冒充验收。

## 8. 验证命令

在仓库根目录执行，Go 使用固定绝对路径。测试默认不读取 `.env`，不连接未显式声明的 PostgreSQL、Redis、MCP 或真实模型。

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
  "$GO" test -mod=readonly ./internal/auth ./internal/config ./internal/httpapi ./internal/queue ./internal/store \
  -count=1 -timeout=25m

env -u GOROOT -u DATABASE_TEST_URL -u REDIS_TEST_ADDR \
  -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" \
  "$GO" test -mod=readonly -race -p 1 \
  ./internal/auth ./internal/config ./internal/httpapi ./internal/queue ./internal/store \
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
  "$GO" test -mod=readonly -race -p 1 ./internal/store ./internal/auth ./internal/httpapi \
  -run '^TestIntegration(AsyncRun|AsyncDispatch|AsyncWorker|AsyncAPI|Migrate|RunApproval|IssueReconciliation)|^Test.*(Async|BoundIdentity)' \
  -count=3 -v -timeout=30m
```

显式 Redis 集成测试：

```bash
: "${REDIS_TEST_ADDR:?需要显式设置专用本机 Redis 测试地址}"
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race -p 1 ./internal/queue ./internal/httpapi \
  -run '^TestIntegrationRedis(Consumer|Publisher|Worker|AsyncAPI)$' \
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
rg -n 'execution.*async|StartAsyncRun|PublishAsyncRun|CancelAsyncRun|OperationCancelRun|ASYNC_TASK_BUDGET|profile hash' \
  internal cmd z_docs -g '*.go' -g '*.md' -g '!*_test.go'
```

判定要求：

- 普通测试、race、vet、build、`go mod verify`、格式检查和 `git diff --check` 分别记录退出码；
- 未设置外部地址、无匹配测试或只执行 `-list` 不能记为真实集成通过；
- Fake Publisher/Store/Worker 只能证明 HTTP 控制流，不能冒充 Redis/PostgreSQL/模型验收；
- 必须实际覆盖异步受理、重放、查询、取消竞争、迟到消息、三种 mode 和审批衔接；
- 阶段结论只覆盖“异步 API 接入与已存在执行/审批链路衔接”，不把 `pending/unknown` 说成已恢复，不把单 Worker 验证说成多 Worker 接管；
- 真实外部测试未设置时，报告中明确写“未执行”，不写“通过”。

## 9. 阶段边界与后续入口

本阶段完成后应能从 HTTP 受理、查询和取消异步 Run，并继续已有审批链路；但以下问题仍明确留给第五阶段：

1. `pending + attempted_at`、`unknown`、Redis Stream 存在但数据库未确认等投递窗口的扫描、核对和有界处置；
2. `running + Pending` 的崩溃发现、人工/自动恢复策略和重试上限；
3. 简单死信记录、故障证据查询和恢复入口；
4. 多 Worker 接管、租约和更复杂的并发恢复；
5. 不能证明副作用安全时的待核对任务治理。

本方案写入后停止，等待 Owner 确认；未获实施授权前不修改生产代码、不运行实现步骤、不提交或推送。
