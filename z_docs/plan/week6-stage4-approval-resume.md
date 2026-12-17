# 第六周第四阶段：审批暂停与恢复

- 2026-12-15，按 `main@2154006` 调整。第 4/6 阶段，8 步实施记录见文末，整改与验证见[第四阶段复审](../code_review/week6-stage4-approval-resume.md)。
- 依据：[总体计划第 6 周](agent-v2-mainline-first-17-weeks.md)、[写入契约](week6-stage1-create-issue.md)、[人工审批](week6-stage2-approvals.md)、[Eino 分流](week6-stage3-eino-workflow.md)和[协作约定](../../AGENTS.md)。
- 已提交的前置实现：[第一阶段](../code_review/week6-stage1-create-issue.md) `5a3688e` 提供包内同事务写原语，[第二阶段](../code_review/week6-stage2-approvals.md) `362370f` 提供手工审批、`Changed` 和 `0011`，第三阶段 `2154006` 提供 Eino 图及包内草拟入口。第三阶段已完成实施自检，提交不代替独立审查。
- 开工前复核实际提交、迁移和调用点，契约变化先停等确认。只展开本阶段；[第五阶段](week6-stage5-write-reliability.md)的核对事务 C、`/reconcile` 和未提交判定不在本阶段实现。

## 1. 目标与非目标

唯一增量：申请人通过自己的持久化 Run 提出创建 Issue 的请求，收到可查询的等待结果后即可断开。服务重启后，指定审批人用自己的新请求核对并同意，系统按**原提案**执行一次本地写入，把结果交回原申请人的 Run。审批前写工具调用数必须为零。

### 第四阶段方案决策

| 决策 | 建议及可观察的影响 |
| --- | --- |
| 从哪里申请 | 仅 `POST /conversations/{id}/runs` 新增显式 `mode=create_issue` 和 `approver_user_id`。普通问答、`/agent`、MCP 和手工审批单都不能启动写入。 |
| 在哪里暂停 | 一笔事务创建 Workflow 专属审批单并将原 Run 从 `running` 改为 `waiting_approval`。首次返回 `202` 和审批 ID，无助手消息。已有人工审批单不能补挂。 |
| 谁触发恢复 | 复用 `POST /approvals/{id}/approve`。**仅首次同意的事务明确提交后**，在本次审批请求剩余预算内进入一次无模型的 Eino 写入分支。拒绝、重复决定、GET、重放和服务启动都不执行。 |
| 如何保留批准事实 | 同意与执行分两笔短事务。第一笔同时记 `approved` 和 Run 的 `pending_verification`；第二笔在同一 PostgreSQL 事务中创建 Issue、保存最小工具记录、助手回复和 Run 终态。两笔之间中断时，批准不会丢，未确认的执行不会被当作失败重试。 |

`pending_verification` 只表示“批准已记录，尚无可交付的执行结论”，可能尚未调用、正在提交或已经断连。正常请求会立即尝试完成第二笔事务。异常时本阶段提供原 Run 查询和只读核对，停止自动执行；不提供客户端强制重跑、补偿、改签、自动接管或独立恢复 API。不做 Redis、后台 Worker、通用 Checkpoint、Replay、外部工单服务或新配置系统。

## 2. 请求、响应与可见性

### 2.1 发起请求

申请人使用当前团队 API 凭证、自己的会话及单个 `Idempotency-Key`。请求示例仅用合成数据：

```json
{
  "mode": "create_issue",
  "approver_user_id": "demo-maintainer",
  "question": "请创建一个缺陷：合成样例中，提交空表单后未显示必填提示。"
}
```

1. 沿用[认证门禁](../../internal/httpapi/authorization_gate.go)的 `OperationCreateRun`，解析后再检查 `OperationRequestCreateIssue`。团队、申请人只取可信身份。审批人必须是同团队另一名启用的 Maintainer 或 Admin。本人、Viewer、其他团队以及不同身份凭证的处理沿用第二阶段。
2. 复用[严格 JSON 读取](../../internal/httpapi/request_decode.go)和 [Run 问题校验](../../internal/httpapi/runs.go)：16 KiB、精确键名、单对象、问题去首尾空白后 1 至 4000 字符、无 NUL。候选 ID 复用 `validTeamMemberHTTPID`，最多 4096 字节，不修剪。新模式拒绝查询串和重复幂等头，键的内容规则不变。拒绝客户端提交草稿、租户、审批结论、审批 ID、工具版本、操作 ID 或目标编号。
3. 为认证后的持久化 Run 单独解析 `create_issue`，候选必填且非 `null`；省略模式、`auto`、`documents` 均不得携带 `approver_user_id`，包括显式 `null`。不放宽与 [非持久化入口](../../internal/httpapi/agent.go)共用的 `parseRunMode`；`executeAgent` 明确枚举两个旧模式，未知模式不能落入 `auto`。旧 `Handler.ServeHTTP`、裸组件或伪造身份 Context 不能启动新模式。
4. 创建、POST 重放仍遵守无模型时 `503 MODEL_NOT_CONFIGURED` 的既有顺序；查 Run、查审批、做决定及恢复不依赖模型或 MCP。审批 ID 由申请人自行转交指定人，不新增待办列表或通知。

### 2.2 对外契约

| 路径和情况 | 返回及副作用 |
| --- | --- |
| 新 Run 已进入等待 | `202`，`created=true`、`mode=create_issue`、`status=waiting_approval`，另带 `approval:{approval_id,status,expires_at}`。`tool_calls=[]`，没有 `answer`、助手 ID、完成时间或成功提示。 |
| 图返回 `need_input` | `201`，新 Run 的终态为 `need_input`，有 `finished_at`，无审批、助手消息、工具、错误码或执行编号。补充信息必须用新键创建新 Run，旧键重放原结果。 |
| 同键重放 | 已配置模型时，仍在草拟返回 `409 RUN_IN_PROGRESS`；其余状态 `200`、`created=false`，返回当前持久化快照。不同请求返回 `409 IDEMPOTENCY_CONFLICT`。 |
| `GET /runs/{id}`、`GET /conversations/{id}/runs` | 只读 `200`。详情复用重放 DTO，已挂单就保留 `approval` 最小关联。`pending_verification` 时审批为 `approved`，无助手消息、成功工具记录和完成时间；成功详情另含 `issue_id` 及固定回复。列表保留原排序、上限及摘要形状，展示一致的状态和错误码。 |
| `GET /approvals/{id}` | 第二阶段授权及完整提案不变。仅 Workflow 单增加 `source=workflow`、`execution_version=1` 及“同意会触发创建”的固定风险说明。待审详情中的目标编号只是提案，不证明已创建。 |
| 同意、拒绝 | 请求仍只有 `binding_hash`。成功 `200` 仅表示审批决定，保留 `changed` 语义；不要把 Run、会话、问题、助手消息或工具记录交给审批人。执行结果由申请人查原 Run。 |

保持 `request_id` 为当前请求、`original_request_id` 为原申请请求，保留原模型名、用户消息 ID、时间及草拟用量。新模式在首次响应、详情和重放中显式映射，不能依赖只处理文档模式的 `setDocumentAnswer`。列表仅内部读取模式以派生状态。`auto` 不新增字段，文档模式仍独占 `document_answer`。只有第三阶段成功返回有效计量时才保存三列，缺失不是零，恢复不追加模型计量。

遵守[私有归属](week4-confirmed-boundaries.md)：审批资格不授予查看别人 Run 的权限。申请人降为 Viewer 后仍可查询本人历史 Run 和消息，但不能申请、POST 重放或借 Run 读取审批提案。Run 上仅保留最小关联和结果，不返回摘要原值、申请正文副本或审批人资料。完整提案仅通过第二阶段受限详情读取；其他 Admin 也不能代审。所有响应 `no-store`。

## 3. 存储与状态

### 3.1 迁移 `0012_run_approvals.sql`

只追加迁移，保留 `0001` 至 `0011` 原文。复核[核心约束](../../internal/store/migrations/0001_core.sql)、[文档约束](../../internal/store/migrations/0003_document_answer.sql)、[私有归属](../../internal/store/migrations/0005_business_ownership.sql)和[审批约束](../../internal/store/migrations/0011_approvals.sql)。先升级所有读写进程再开放首笔新请求，不能让旧决定处理器处理 Workflow 单。

| 位置 | 约束和用途 |
| --- | --- |
| `agent_runs` | 增加 `approver_user_id`、`draft_deadline_at`、`execution_version`。仅 `create_issue` 三者及创建者必填，候选引用 `users` 且与创建者不同，期限有限，执行版本固定 `1`；其余模式三列全空。保留原幂等唯一键和用户消息关联；历史未认领行不补归属。 |
| 来源互斥 | `approvals` 增加可空 `run_id`，移除 `idempotency_key` 的 `NOT NULL`，保留原键格式检查。新增 `CHECK` 明确要求：手工单 `run_id IS NULL` 且键非空合法；Workflow 单 `run_id IS NOT NULL` 且为[服务端 Run ID](../../internal/httpapi/ids.go)、键为 SQL `NULL`。禁止两者同空、同有、空串或占位键。 |
| 手工防重 | 同一迁移事务内重建同名 `approvals_request_key_uq` 为 `EXCLUDE USING hash ((array[tenant_id, requester_user_id, idempotency_key]) WITH =) WHERE (run_id IS NULL)`。保留 `approvals_id_uq`、`approvals_operation_uq` 对两种来源共同生效。 |
| Workflow 防重与关联 | 新增 `approvals_run_uq EXCLUDE USING hash ((array[tenant_id, run_id]) WITH =) WHERE (run_id IS NOT NULL)`，同 Run 最多一单。`FOREIGN KEY (tenant_id,run_id) REFERENCES agent_runs(tenant_id,id)` 直接引用原主键，不级联。仅审批行保存关联，不在 Run 上复制审批 ID 或提案。 |
| 变更保护 | 扩展 `approvals_guard`，保留原插入、一次决定与禁止删除限制，`run_id` 也不可改。Workflow 插入时锁后核对同团队 `running` 的 `create_issue` Run、有效期限和版本、`created_by` 与申请人一致、候选与指定人一致且非自审。使用 `IS DISTINCT FROM` 等明确拒绝空归属。Run 保护原申请、模式、归属、候选、期限、版本和已存用量，禁止改签、转挂、跳步和终态回退，不影响历史认领。 |

`0011` 比较的是整个数组，两个含相同位置 `NULL` 的数组仍可相等。只放开键的非空限制会让同团队同申请人的第二张 Workflow 单冲突。[手工申请](../../internal/store/approval_create.go)的 `approvalByKey` 预查、重放和冲突重查都显式加 `run_id IS NULL`；按 Run 查单用 `run_id IS NOT NULL` 和对应数组精确等值。只有 `23P01 + approvals_request_key_uq` 才在明确回滚后重查手工键，审批 ID、操作 ID 和 Run 关联冲突不能触发重放。Run 请求仍只识别 `23505 + agent_runs_idempotency_unique`。

不为旧 Run 新建 `(tenant_id,id,created_by)` 宽 B-tree 唯一键，不用哈希排斥键作外键目标，不截断身份。保留手工长 ID 能力；Workflow 验证范围以 `0005` 会话和 Run、[0010 Issue](../../internal/store/migrations/0010_issue_creation.sql)等既有索引可存储的组合为准。若旧表本身无法承载某组合，单列证据并停等，不改历史迁移或宣称支持任意组合。

重建 `agent_runs_mode_check`、`agent_runs_status_valid`、`agent_runs_finished_at_matches_status` 等受影响约束。`running`、`waiting_approval`、`pending_verification` 才允许且必须没有 `finished_at`；仅 `failed/canceled` 有错误码；新模式仅 `succeeded` 有助手消息和结果摘要。新增状态只属新模式，非文档模式引用必须为空。行级保护校验单行迁移；跨表最终组合按第 3.2 节在两表的延迟约束触发器中按原键重读当前行，允许挂单或决定事务内的先后更新，不允许只提交一半。检查持久化状态，不把到期派生当成真实迁移。保留 `pending_verification -> failed` 受限收尾，不在本阶段增加 C。

**两种来源的读取与绑定**：

1. 调整 [approvalColumns / scanApproval](../../internal/store/approval_tx.go) 和 [ValidateApproval](../../internal/store/approvals.go)。扫描时保留 `run_id`、`idempotency_key` 的 SQL 空值区别，先判来源再校验，不用 `COALESCE` 或空字符串掩盖错配。仅 Workflow 需要从同团队原 Run 读取真实 `execution_version`，复核模式、申请人、候选和状态组合；缺 Run、错单或错版本均不可退化为手工单。
2. 手工 `issue-approval-binding-v1` 保留原 18 项及摘要字节。Workflow 第一项**替换为** `issue-run-approval-binding-v1`，其余 17 项原序不动，最后追加 `run_id` 和十进制 ASCII `execution_version`，共 20 项。沿用 8 字节大端长度前缀、原始 UTF-8、UTC Unix 微秒、未指派单字节 `0x00` 和 SHA-256。两种摘要都不含申请键、状态或决定字段。
3. 详情、重放、决定和执行均按持久化事实重算，先验完整性再比客户端摘要。工具版本来自提案，执行版本来自原 Run。能解释的历史版本允许查询、决定重放及拒绝，首次同意和 B 还须支持当前执行；无法解释不能套默认版本或当作普通摘要不符。

### 3.2 合法迁移

```text
running -> need_input                         信息不足，终止本次申请
        -> failed / canceled                  草拟失败、取消或超时
        -> waiting_approval + pending          存好原提案后结束申请请求
             -> canceled + rejected           指定人拒绝
             -> failed + expired              未决定到期，只读派生
             -> pending_verification + approved    首次同意提交
                    -> succeeded + approved   Issue、消息和终态提交
                    -> failed + approved      执行前已确定不能写
                    -> 保持待核对              中断或结果不确定
```

- `running` 仅覆盖草拟，不跨人工等待。进入 Store 短超时前保留父请求截止时间，启动锁后用数据库 `clock_timestamp()` 加**此时父请求剩余预算**固定 `draft_deadline_at`，不能取 `DATABASE_TIMEOUT`、由客户端传入或重放延期。无有效剩余预算不启动。草拟结果和失败收尾均限定原 Run 仍在 `running` 且锁后未超期，迟到结果不得挂单。
- 草拟中进程退出且未收尾，到期限后对外派生 `failed/ISSUE_DRAFT_TIMEOUT`；仍为 `pending` 的等待单达到 24 小时期限后派生 `failed/APPROVAL_EXPIRED`。派生 `finished_at` 取相应期限，明确不是额外写入的完成时间。使用数据库时钟，等于期限也失效，不改已决定记录。原始状态与期限保留，GET 不写库、不启动扫描器。
- 详情、列表和重放共用有效状态规则。`serveRunReplay` 对新模式先读取有效快照，再判断 `409`，不能按原始 `running` 提前返回。对看似过期的记录，在短事务中按固定顺序锁定对应 Run `FOR SHARE`，**锁后用新语句重读**决定和状态，再判断是否过期，防止把正在提交的等待或同意误报为终态。列表只批量复核本页候选，不逐条读详情。审批详情同样遵循第二阶段锁后时钟。已经 `approved` 的待核对项不因时间流逝自动判失败。

## 4. 调用链与事务边界

```text
申请方 POST -> StartRun -> 第三阶段实际图 -> need_input 收尾
                                      -> 原子保存 pending + waiting_approval -> 202
                     申请请求结束；可停止进程，再用同一数据库启动
指定人 POST -> Eino 决定节点 -> 手工单 / 重放 / 拒绝 -> 返回审批结果
                           -> 首次 Workflow 同意已提交 -> 执行并收尾节点 -> 返回审批结果
申请方 GET  -> 原 Run 当前快照，绝不调用执行节点
```

### 4.1 开始与暂停

1. 扩展 [StartRun](../../internal/store/runs.go) 的输入及 `findRunByKey`。`(tenant_id,created_by,idempotency_key)` 命中时统一比较会话、规范化问题、模式和精确候选 ID，包括普通命中和 `replayAfterConflict`。先确认本人会话与当前申请权限，重放不依赖原审批人今天是否仍合格。只有新建需要复查候选。冲突重查只限原幂等唯一约束，不能把其他唯一冲突当成功。
2. 新模式在 [handleCreateRun](../../internal/httpapi/runs.go) 分配助手 ID 前分流。按第 4.4 节先锁团队，受限预查只确定账号锁集合，锁住本人会话后重新查重。命中不探测替换候选；新建才验证双方并原子提交用户消息与 `running`。冲突回滚后在原预算内重新授权、只读重查一次。只有明确提交且 `created=true` 可继续；无事务、锁或连接跨越模型调用。
3. 在 [issue_draft.go](../../internal/agent/issue_draft.go) 导出 `PrepareIssueDraft(ctx, rechecker, question)`，只委托现有 `prepareIssueDraft`：复查同一用户、团队与 `OperationRunAgent`、`OperationRequestCreateIssue`，实际图调用一次模型，交付前再次复查。仅返回脱敏的 `IssueDraftResult{NeedInput *IssueDraftClarification; ApprovalRequired *IssueDraftApproval}` 和错误，两项恰一非空，用量随该项传递。不得暴露 `workflowOutcome`、接受 `Answered`、另行解析模型原文或二次调用模型。
4. [identityService](../../internal/httpapi/identity.go) 目前只声明 `Authenticate`。由 `NewAuthenticationHandler` 显式装配同一 [IdentityService](../../internal/auth/identity.go) 的 `Recheck` 能力，作为 `tool.IdentityRechecker` 传入，不用类型断言失败后跳过检查。HTTP 只映射已校验业务字段和有效计量；本地固定策略为 `create_issue` v1、`high`、`local_issue`、`require_absent=true`、`open`、未指派，不能由模型或客户端修改。
5. `need_input` 走草拟专用条件更新，保存用量，不生成审批、操作、目标或助手 ID。提案才进入 `PauseIssueRun`，重新锁定双方和原 Run，核对团队、创建者、模式、候选、版本、参数和计量。复用 `NewCreateIssueRequest` 和审批发号逻辑，仅此时生成一套 `op_`、`NEW-`、`apr_`，检查目标和操作未占用。用同一数据库微秒时点生成 24 小时期限及绑定，插入 `pending`，再条件更新 Run 和用量，提交成功才返回等待结果。不调用手工审批接口。
6. 草拟收尾均限定原团队、申请人、Run、模式、`running`、无既有结果及 `clock_timestamp() < draft_deadline_at`；挂单更新还须关联本次新单。影响行数不符整笔回滚。模型失败保留 `Stage/Op`，仅父请求仍有效且确认未挂单时才允许一次专用失败收尾；已断开或无预算则依靠期限派生。普通 `FinishRun`、`FailRun` 均须按库中模式拒绝新模式，不能复用 `persistFailedRun` 的 `WithoutCancel` 业务写入。提交未知按第 4.3 节停止。

### 4.2 决定与恢复

在模型可选的 Agent 之外，启动时独立编译一个小型 Eino 恢复图。认证路由 [serveDecideApproval](../../internal/httpapi/approvals.go) 将原来直调 `DecideApproval` 改为调用此图，入口再检查 `OperationDecideApproval`。不保留绕过图的第二条生产决定路径。图不持有原申请 Context、JWT、Prompt、事务或模型客户端；不把审批人伪装成申请人。编译失败禁止启动，不能回退为“只批准、不处理 Run”。

1. **决定节点，事务 A**：复用 [approvalWrite](../../internal/store/approval_tx.go) 的团队锁，[决定预查](../../internal/store/approval_decisions.go)按可信团队及参与关系同时取申请人和可空 `run_id`。按第 4.4 节先锁账号、成员，有关联则先锁 Run 再锁审批。用新语句重读，核对原关联、指定人权限、完整绑定、客户端摘要及状态。手工单严格走原逻辑。相同决定只读返回 `changed=false`，反向 `409`；重放先于首次前提检查，不能因成功后目标已存在误报冲突。
2. 首次 Workflow 决定仅允许 `waiting_approval + pending`，同意和拒绝都用锁后数据库时刻约束 `created_at <= decided_at < expires_at`。拒绝同时写 `rejected` 和 `canceled/APPROVAL_REJECTED`，不写助手消息，不要求目标仍空闲或申请人仍可申请。同意另验申请人、工具与执行版本、目标和操作均满足前提，同时写 `approved` 和 `pending_verification`。两条条件更新必须各命中一行，否则整笔回滚。
3. **分支条件**：仅 A 明确提交且首次同意了 Workflow 单，Store 才返回本次调用专用的一次性恢复引用。引用只定位原团队、审批、Run 和决定人，不携带可替换参数或旧身份，不经 HTTP、JSON、日志或缓存流转。内部字段由 Store 私有构造，所有副本共享同一个消费标记，进入 B **之前**原子消费；零值、伪造、并发第二次使用均拒绝，回滚或超时也不复位。手工单、重放、拒绝、提交未知都没有引用。禁止提供按任意 ID 或 `pending_verification` 重建引用的入口。引用只限制调用次数，不能代替 B 的授权检查。
4. **执行并收尾节点，事务 B**：重新按序取锁，**调用写原语前**按团队、申请人、原会话 `FOR UPDATE`，不能等到 [appendMessageTx](../../internal/store/conversations.go) 才锁会话。等锁结束后用新语句核对原 Run 为 `pending_verification`、原单为 `approved`、决定人等于指定人和本次可信审批人、原绑定和双方当前资格、版本、期限及操作和目标。申请人是 `created_by`，审批人是 `decided_by`。已结束或不匹配不调用写原语；同操作已有行即使字段相同也只核对，不补写成功。
5. **实际插入**：只从已锁定的原提案构造请求，不重新发号。[createIssueTx](../../internal/store/issue_creation.go) 现有路径会先取团队、账号及成员锁，再按操作去重。保留其作为统一写原语入口，包内区分第一阶段原调用和 B 的受限调用，共享插入核心。前者保持授权、去重和既有调用兼容；B 必须传入当前事务已锁定并复核的原单和期限，不倒序补锁，不以布尔开关跳过授权，不导出免审方法。调用前核对 `clock_timestamp() < expires_at`，实际 `INSERT ... SELECT ... RETURNING` 再用 `WHERE clock_timestamp() < $10::timestamptz` 限制原期限（沿用现有 9 个插入参数时）。不用事务起点 `now()`，等于期限即失效。
6. **插入结果**：只接受明确新插入一行且 `Inserted=true`。零行须在事务仍有效时复核数据库时钟、原操作及状态；仅能证明跨期且无本操作时才按前提失败收尾，其他零行、`Inserted=false` 或矛盾证据不得记成功。SQL 约束错误导致事务失败则先回滚，不在失败事务内查询或重新插入。
7. Issue、原会话助手消息、唯一工具记录及 `succeeded` 在 **B 的同一 `pgx.Tx`** 提交。复用 `appendMessageTx` 分配序号，允许等待期间追加其他消息。服务端生成助手 ID，回复固定为 `已创建 Issue：<编号>`，`analysis_summary` 固定为 `已按审批创建 Issue`，不含提案正文。`tool_calls` 仅序号 `1`、`tool_name=create_issue`，`arguments` 和 `output` 分别严格为 `{"approval_id":"<原审批ID>"}`、`{"issue_id":"<原编号>"}`。终态更新限定原状态和已批准关联，必须恰好一行。禁止另开事务调用 [FinishRun](../../internal/store/run_completion.go)。

### 4.3 失败与核对

新模式的 `StartRun`、`need_input`、草拟失败收尾、暂停、A、B（含执行前提失败收尾）均区分未发出提交、明确回滚、明确提交、提交确认丢失。沿用 [knownCommitRollback](../../internal/store/issue_creation.go) 和 [commitApproval](../../internal/store/approval_tx.go) 的分类，不让 `StartRun` 现有通用 `storeOpError` 抹掉未知结果。提交前的暂定结果不得交付；只有明确提交才能返回已保存结果或生成引用。提交未知只按原资源查询，不在请求内重发、再草拟、补挂、再收尾或补发引用。

| 情况 | 必须保留的事实和处置 |
| --- | --- |
| 非法输入、无权限、跨团队、不可用候选、自审、摘要不符 | 沿用原 Run 和审批的 `400/401/403/404/409/413/415` 映射。无权访问和不存在不给出区分资源的线索。不得创建越权 Run、决定或执行。 |
| 草拟期间撤权、模型故障、暂停前提不符 | 保留身份、模型或申请错误分类；按第 4.1 节条件收尾。无审批、无 Issue，重放不得重新调用模型。 |
| 首次决定已过期或首次同意前提不满足 | `409 APPROVAL_EXPIRED` 或 `409 APPROVAL_PRECONDITION_FAILED`，无决定、无写入。前提失败并非人为拒绝，指定人仍可在期限内拒绝。 |
| A 提交后、B 确定撤权、过期、目标被其他操作占用或已知版本不可执行 | 保留 `approved`，仅 B 持锁排除原操作、助手关联和工具记录后条件收尾 `failed`。内部区分原因，Run 对外 `APPROVAL_EXPIRED` 或 `ISSUE_EXECUTION_PRECONDITION_FAILED`。不更换审批人、版本或目标。明确提交后审批接口 `200` 仅确认决定。 |
| 绑定损坏、非法状态组合、操作证据冲突 | 拒绝执行，安全错误 `500 INTERNAL_ERROR`。不得重新生成绑定、把冲突当成功或覆盖已存结果。已批准但无法确认的保留待核对，记录可区分的内部原因。 |
| 启动、`need_input`、草拟失败收尾或暂停提交未知 | `500 RUN_COMMIT_UNKNOWN`。启动未确认时先 GET 原会话 Run 列表，已知原 Run 时查详情；不把候选 ID 当作已提交事实。不能自动用 POST 探测启动结果，原键未落库时 POST 可能创建新申请。确认原 Run 存在后同键重放只读，不二次 `FailRun`。 |
| A 提交未知（含拒绝） | `500 APPROVAL_COMMIT_UNKNOWN`。无引用，不进入 B。即使后来查到已同意，查询和重复决定也不能触发执行。 |
| A 明确批准后 B 未开始、明确回滚、进程退出或提交未知（含前提失败收尾） | 能响应时返回 `500 APPROVAL_EXECUTION_UNCONFIRMED`，固定文案说明决定已记录、执行需核对，不透露私有 Run。未提交则原 `pending_verification` 保留；已提交则查询看到原成功或失败终态，禁止覆盖或重试。已确定的完整性损坏按 `INTERNAL_ERROR` 单独处理。 |
| 超时或取消 | 优先保留提交分类和 A 已批准事实，再看父请求。提交前父请求到期 `504 REQUEST_TIMEOUT`；客户端断开不写虚构响应。A 后预算不足不另起后台请求。新路径不得直接套用 `approvalFailureFor` 或 `writeRunPersistenceError` 对局部 `DeadlineExceeded` 的 `504` 兜底；父请求有效时按对应存储故障处理，保留旧入口语义。 |

**详情与重放的只读核对**：

1. GET 查当前启用账号、有效成员及本人 Run 和会话，允许本人 Viewer；账号禁用、成员移除、跨团队或非本人均拒绝。POST 重放仍查当前申请资格，不要求原审批人今天仍合格。禁止复用要求创建角色的 `reconcileCreateIssue` 或 `readCreateIssueByOperation` 作为历史读取入口；保留其原授权，只共享不带授权副作用的纯证据比较。
2. [GetRunResult](../../internal/store/runs.go) 目前分次加载 Run 和工具，非成功直接返回。新模式用**一条参数化联合查询**在同一快照取证，不能把 `READ COMMITTED` 同一事务的多条语句当同一快照。必要时先按序单独 `FOR SHARE`，锁后用新语句完整重读，不锁外连接可空侧；有行锁的事务不声明 `READ ONLY`，业务上仍不写。列表只批量读取本页投影和复核过期候选，不逐条加载目标或正文。
3. 核对原用户消息、会话归属、Run 与审批组合、原决定人、时间、执行版本和完整绑定。已批准时分别按 `(tenant_id,create_operation_id)` 和 `(tenant_id,issue_id)` 查证，成功须命中同一条 `source=created`，创建者、工具版本、编号、标题、描述、类型、`open`、SQL `NULL` 未指派逐项相同。不得用种子查询 `GetIssue`、同编号或内容摘要替代。
4. `succeeded` 还须核实完成时间、固定摘要、原会话助手消息 ID、角色、固定回复及第 4.2 节的唯一工具记录。工具按序最多取两行识别多写，严格核对 JSON 键、类型与值。非成功必须直接查库确认没有助手关联和该 Run 的任何工具记录，不能用普通 DTO 空切片证明。
5. `pending_verification` 查无原操作和目标仍待核对；若已有操作或目标、两路结果矛盾或快照残缺则 `500 INTERNAL_ERROR`。已明确前提失败且无本操作允许其他操作占用目标。超时、连接故障不是查无。只向申请人投影第 2 节结果，不开放操作 ID 查询；不补写、不执行、不将待核对判为失败。仅适用于本地单库，未决项交 Owner 单列。

### 4.4 锁、预算与隔离

- `READ COMMITTED` 短事务。受限预查只取得待锁 ID。写入顺序固定为团队 `FOR NO KEY UPDATE`、账号按 ID 字节序去重 `FOR SHARE`、成员同序 `FOR SHARE`、原 Run、审批、原会话、目标。A 和 B 对需变更的 Run 和审批 `FOR UPDATE`，B 对已决定审批只需 `FOR SHARE`。按需省略无关锁。`StartRun` 锁会话后不反向锁已有 Run，查重事务结束后再读完整结果。
- 不存在的目标不能靠行锁保护，靠团队锁与[种子导入](../../internal/store/issue_seed.go)的团队 `FOR UPDATE` 互斥，并同[成员变更](../../internal/store/team_members.go)、[身份维护](../../internal/store/identity_writes.go)做竞争验证。历史会话认领属于停写维护，不与本流程并跑。
- A、B 间不持锁，不信任前一笔的身份快照。B 在任何需要等锁的操作结束后再查有效期与目标；授权由 Store 按锁定账号和成员判定，不向 `store` 反向引入 `auth` 或 `agent`。仅使用参数化 SQL、受限条件更新及实际影响行数，数据库唯一约束仍为最后防线。
- 发起使用 `AgentRequestTimeout`；认证、读取决定、A 和 B 共享同一 `PersistenceTimeout`（[当前装配](../../cmd/server/main.go)取 `cfg.DocumentSearchTimeout`），单次 Store 操作受父请求和 `DATABASE_TIMEOUT` 较早者约束。不在模型或人工等待期间占连接。独立 5 秒预算仅释放事务，不做业务写，清理失败保留错误链。每个 HTTP 请求一个 scope、一条脱敏结束日志。日志、错误、格式化和测试失败信息不得带身份凭证、正文、摘要、工具数据、幂等键、DSN 或数据库诊断。

## 5. 拟改动文件

| 文件 | 职责 |
| --- | --- |
| `internal/store/migrations/0012_run_approvals.sql` | 新模式、状态、原主键关联、两条部分排斥约束、来源互斥与跨表保护，保留旧审批记录和摘要。 |
| `internal/store/runs.go`、`run_queries.go`、`run_document_answer.go`、`run_completion.go` | 父请求期限、启动提交分类、两处幂等比较、单快照核对、列表时间投影、文档兼容及普通成功和失败收尾保护。 |
| 新增 `internal/store/run_approval.go`、`run_approval_resume.go` | 草拟专用收尾、挂单、恢复引用、事务 B、固定回复和最小写入记录。复用原消息序号、用量和工具记录校验。 |
| `internal/store/approval_create.go`、`approval_tx.go`、`approvals.go` | 手工查重谓词和精确冲突分类、可空字段扫描、按来源校验、两种摘要和审批详情。 |
| `internal/store/approval_decisions.go`、`issue_creation.go` | 事务 A 的预查和锁序、批准后引用、共享插入核心、原期限条件和纯证据比对。写原语留在包内，无免审导出写方法。 |
| 前序 `internal/agent/issue_draft.go`、新增 `internal/agent/approval_resume.go` | 导出草拟的窄入口；单独编译决定与恢复节点，只依赖两个实际 Store 操作，避免把数据库事务传给图。 |
| `internal/httpapi/runs.go`、`agent.go`、`queries.go`、新增 `issue_runs.go` | 区分模式、候选及同键重放；等待、补充信息、待核对与终态的 DTO 和错误映射。 |
| `internal/httpapi/handler.go`、`identity.go`、`authorization_gate.go`、`business_dispatch.go`、前序 `approvals.go` | 认证业务分派、显式 `Recheck` 依赖和恢复图接线。仅生产认证入口装配新模式，普通组件不暴露旁路。 |
| `cmd/server/main.go`、`README.md`、本文 | 共享同一 Store，恢复图独立于 `buildAgentWithMCP` 装配；实施后记录迁移、接口、无模型重启、双身份复演和实际限制。 |

第 8 步新增 `internal/store/run_approval_test.go`、`run_approval_integration_test.go`、`internal/agent/approval_resume_test.go`、`internal/httpapi/issue_runs_test.go`、`cmd/server/approval_resume_integration_test.go`。按实际依赖调整既有 Run、文档、审批和认证夹具，包括 [HTTP Fake](../../internal/httpapi/test_helpers_test.go) 和 `NewAuthenticationHandler` 测试调用点。无新依赖、环境变量、MCP 工具或通用编排包。

第 8 步同步核查 `internal/store/store_test.go` 和 `postgres`、`identity_migrations`、`issues`、`git_repositories`、`error_logs`、`issue_creation`、`approvals` 对应的 `*_integration_test.go`。仅全量迁移数从 11 改到 12，增加第十二项断言。保留第十一项、[0011 故障回滚](../../internal/store/approvals_integration_test.go)及各中间版本预期；构造历史库用 `fs.ReadFile` 取原字节，不用已修剪的 `migration.sql` 重算校验和。

## 6. 测试范围与通过标准

第 8 步新增五个定向入口：`TestRunApprovalBinding`（来源、摘要和错误分类）、`TestApprovalResumeGraph`（真实编译与分支）、`TestIssueRunHTTPBoundary`（认证和投影）、`TestIntegrationRunApproval`（真实 PostgreSQL）、`TestApprovalResumeDebugFlow`（真实 API 子进程）。已有回归与新增场景分别报告。

| 分组 | 需要的证据 |
| --- | --- |
| 模式与权限 | 合法申请、信息不足、非法参数、大小边界、查询串、重复头、候选缺失或 `null`、旧模式夹带候选、未知模式、伪造批准。`/agent`、裸组件及伪造 Context 拒绝。两团队四角色、自审、旧 Token、跨团队、无关 Admin、同账号不同团队角色。审核人不能读他人 Run；申请人降为 Viewer 后可 GET 本人历史，不可申请、POST 重放或查审批正文，禁用或移除后不可读。 |
| 迁移与存量 | 空库及 `0011` 带普通 Run、文档快照、未认领历史、手工审批各状态及两种 Issue 来源升级、重跑、并发、失败回滚。保留 `TestApprovalLongTenantIDs` 全部 8 组，另测不可压缩长字段历史行可升级和既有索引可承载的长身份 Workflow。直接 SQL 验证错团队、空归属、错申请人、换审批人、转挂、跨模式、跳步、终态回退及仅写一侧提交失败；合法双表事务可提交。 |
| 来源与绑定 | 同团队同申请人不同 Run 可连续挂两单，并可与同键手工单共存。重复挂同 Run、两来源同空或同有、跨来源重复审批 ID 或操作 ID 必须被对应约束拒绝。区分 `23P01` 各约束与 `23505`，核对预查及冲突重查。独立固定向量验证原 18 项逐字节兼容与新 20 项；替换域、Run、版本、原字段、`NULL` 或缺失关联均不能通过。 |
| 草拟与幂等 | 真实图两次身份复查，模型前撤权零调用，交付前撤权丢弃结果和用量。同键并发仅一次草拟、一条用户消息、一套三种 ID、一张单。改审批人、跨会话、跨模式、问题变化均冲突，两个命中路径均覆盖。候选失权后重放仍不重新申请。`need_input`、模型错误、挂单回滚均不留下审批单，普通 `FinishRun`、`FailRun` 不能关闭新模式。 |
| 决定与执行 | 手工同意、错误摘要、拒绝、反向、过期、同意重放、A 提交未知的执行节点调用数为零。首次同意一次进入 B，核对申请人、决定人、提案、版本、操作 ID、编号、消息、工具及计量。已成功重放不要求目标空闲。已有同操作、`Inserted=false`、未知版本和非法状态不得补写成功。 |
| 并发和撤权 | 并发同意、同意与拒绝竞争、等待期间追加会话消息。零值、伪造引用拒绝；原引用及副本并发、B 回滚后重用最多进入 B 一次。独立连接在暂停前、A 前、A 与 B 之间、B 等待团队或会话锁时撤权、占用目标或跨期。用持锁、排队信号和有界数据库时钟同步，验证锁序和无非法写入，不靠固定睡眠。 |
| 期限和读取 | 父预算与 Store 短超时分离。草拟中退出、迟到挂单、在途同意跨期、B 锁后过期、插入条件跨期零行；精确等于期限用确定性用例。区分调用前过期零写尝试与已发 INSERT 但零行。列表批量投影，详情和重放与 B 并发只见完整快照。已成功后过期或审批人离开仍可查。 |
| 只读证据 | 原操作与目标均无、仅命中一路、命中不同记录、异来源、同操作不同绑定、已知失败且他操作占号。覆盖错误助手归属或内容、固定摘要不符、工具缺失或多条、错序、JSON 多字段、非成功残留工具。矛盾报错，查无保持待核对，不能触发写入。 |
| 故障和错误映射 | 启动、`need_input`、失败收尾、挂单、A、B 成功及前提失败收尾分别验证明确回滚和提交后丢确认。覆盖 A 后中断、B 消息或工具失败、查询不可用，验证原子性和三类未知错误优先于父超时，局部超时不误报 `504`。未知不补发引用、不再收尾或执行。注入仅限测试，模拟断连与实际进程退出分列。 |
| 原链路与脱敏 | `auto`、`documents`、手工审批、登录、成员变更、MCP 联查和重启保持原行为。新 Issue 不经 `get_issue` 外发。用合成标记检查成功字段范围、错误体、结束日志、工具快照和格式化输出。 |

**进程验收 `TestApprovalResumeDebugFlow`**：复用[现有重启夹具](../../cmd/server/main_integration_test.go)，同一隔离 schema 使用真实 API 子进程和两个独立账号，模型为可计数的 HTTP Fake。

1. 申请人创建会话并发起新模式，确认已收到 `202`，此时恰好一次草拟、零写工具调用、零目标写尝试、零助手消息。读取详情、同键重放和另建同文案手工单并同意，原 Run 不动。
2. 停止并等待首个 API 进程退出。不配置模型、不启动 MCP，以同一数据库启动新进程。双方重新登录，各自查询被允许的内容。审批人核对完整提案，提交该单的 `binding_hash`。
3. 申请人查到原 Run 成功、原编号及一条助手消息，数据库恰有一条对应 Issue 和一条最小工具记录。重复同意、反向拒绝、再次重启后查询均不增加写入次数。恢复模型配置后再验证原键重放；无模型时 POST 重放仍为 `503`。
4. 用不同申请分别验证拒绝、过期、越权和审批后中断。每项记录 HTTP、数据库和调用证据；不得把两个测试账号模拟审批说成真人手工验收。

分开统计模型调用、B 入口、`createIssueTx` 入口、目标 INSERT 语句尝试和最终提交行数。写原语在 B 实际调用的 `createIssueTx` 入口计数，内部共享核心不重复计数。图和 Store 层用测试范围的计数与同步夹具，进程层复用隔离 schema 的语句级探针和不随回滚撤销的序列，先做正向对照。零行 INSERT 和回滚也算 SQL 尝试；进程探针不能替代包内调用计数。未观测不能记零。

## 7. 实施步骤

第 1 至 7 步只实施生产改动及相关已有检查，统一在第 8 步新增或调整测试。每步完成后汇报改动文件、实际检查、失败和待补测试，停等 Owner 明确确认。中途出现已有测试失败如实记录，不提前改夹具或放宽约束。

| 步骤 | 交付 | 检查与待补项 |
| --- | --- | --- |
| 1 | 核对实际基线，落地 `0012` 的来源互斥、部分排斥、原主键外键、跨表保护及模式、状态定义；同步手工查重谓词。 | 跑现有迁移、审批、Run 用例；记录固定迁移数失败和待补的长 ID、历史升级、两单共存、半提交拒绝。 |
| 2 | 实现启动授权、两处幂等比较、父请求草拟期限、启动提交分类及普通收尾限制。 | 复跑 StartRun、文档模式和并发收尾；记录候选变化、超时、冲突与提交未知待补。 |
| 3 | 导出窄草拟入口，适配双来源扫描、校验及摘要；实现 `need_input`、专用失败收尾和原子挂单。 | 复跑草拟、审批与写原语回归；记录固定向量、两次复查、发号次数、迟到与故障待补。 |
| 4 | 完成审批和 Run 详情、重放的同快照取证、列表批量投影及锁后期限判断；保留文档快照读取。 | 复跑查询及历史重启；记录 Viewer、矛盾证据、跨期竞争、无写及查询次数待补。 |
| 5 | 实现事务 A、一次性引用与 B。按序预锁会话、复查双方和原绑定，实际插入受原期限限制，消息、工具与终态同事务。 | 跑前序审批、Issue 和消息回归；记录撤权、并发消费、跨期零行、双事务及失败收尾提交未知待补。 |
| 6 | 编译无模型恢复图，接管认证决定路由，独立装配并保留 A、B 的错误分类。 | 构建生产程序，检查调用点和无模型路径；记录构造器夹具、分支计数和隐私待补。 |
| 7 | 仅生产认证入口注入真实 `Recheck` 并开放申请，完成独立解析、响应、错误、脱敏和实际运行说明。 | 复跑可执行的 HTTP 与进程回归；记录父子预算、入口隔离、双身份和重启待补。 |
| 8 | 调整全量迁移数及夹具，补齐第 6 节所有测试，逐条执行第 8 节验证。 | 回填实测证据、限制和八维度自检。正式审查另等安排，不自动提交。 |

## 8. 验证命令

以下是实施时的验证要求，不是本阶段验收记录。根目录逐条执行，停等后重新设置变量。第 1 步先确认基线，第 1 至 7 步按变更运行相关既有用例、构建、格式和静态检查；第 8 步补齐五个新入口后执行全部命令。

### 8.1 基线与生产调用链

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
git status --short --branch
git log -3 --oneline
rg -n 'NewAuthenticationHandler\(|Recheck\(|[Pp]repareIssueDraft\(|parseRunMode\(|executeAgent\(|findRunByKey\(|lockRunningRun\(' internal cmd -g '*.go' -g '!*_test.go'
rg -ni 'approvalByKey|scanApproval\(|DecideApproval\(|createIssueTx\(|insert into issues|reconcileCreateIssue\(|pending_verification|ReconcileIssueRun\(' internal cmd -g '*.go' -g '!*_test.go'
rg -n '!= 11|want 11|version == 11|0011_approvals.sql|0012_run_approvals.sql' internal/store -g '*_test.go'
```

核对生产调用点，不用命中数代替调用链审查。审批前无写原语调用，手工单不进入 B，旧组件没有申请旁路，GET 和重放不执行、不调用 C。

### 8.2 已有无库回归

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/store ./internal/agent ./internal/httpapi ./cmd/server -count=1 -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/agent \
  -run '^Test(WorkflowDebugFlow|IssueDraftAuthorization|WorkflowConcurrentIsolation)$' -count=3 -v -timeout=5m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^Test(EmbeddedMigrationsAreUsable|ApprovalBindingAndIntegrity|ApprovalVersionAndInsertErrors|ApprovalCommitAndCleanup|CreateIssueCommitClassification)$' \
  -count=3 -v -timeout=5m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/httpapi \
  -run '^Test(WorkflowHTTPBoundary|ApprovalHTTPGate|ApprovalHTTPStrictInput|ApprovalHTTPFailures)$' -count=3 -v -timeout=5m
```

保留 `TestWorkflowHTTPBoundary` 对缺候选、旧模式夹带候选、只读工具边界的拒绝断言；不能为新增合法路径删除旧反例。

### 8.3 第 8 步新增无库用例及全量检查

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store ./internal/agent ./internal/httpapi \
  -run '^Test(RunApprovalBinding|ApprovalResumeGraph|IssueRunHTTPBoundary)$' -count=3 -v -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
git status --short
```

### 8.4 真实 PostgreSQL 预检及既有回归

沿用[第五周验收边界](week5-stage5-acceptance.md)。仅使用明确导出的回环专用测试库、随机隔离 schema 和 `public.vector 0.8.7`。不读开发 `.env`、不输出 DSN、不迁移开发库、不调用真实模型。每次带库验证先跑预检，两项均须实际通过，失败、跳过或未命中即停。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
```

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegration(MigrateCreatesCoreTables|MigrateConcurrent|MigrateRollsBackOnError|MigrateRejectsModifiedHistory|Approvals|CreateIssue|StartRunConcurrentSameKey|StartRunDifferentConversationsSameKey|DocumentRunConcurrentModes|DocumentRunConcurrentCompletion|ListRunsStatesOrderAndReadOnly)$' \
  -count=3 -v -timeout=12m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^Test(ApprovalDebugFlow|ApprovalLongTenantIDs|WorkflowReadOnlyBoundary|IntegrationBusinessAuthorization|TeamMembershipManagementDebugFlow)$' \
  -count=1 -v -timeout=15m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^Test(IntegrationQueryAfterRestart|IntegrationDocumentAnswerAfterRestart|MCPResearchDebugFlow|MCPRecoveryDebugFlow)$' \
  -count=1 -v -timeout=15m
```

### 8.5 第 8 步新增带库用例及全量检查

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegrationRunApproval$' -count=3 -v -timeout=12m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^TestApprovalResumeDebugFlow$' -count=1 -v -timeout=15m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
```

逐名核对定向用例和必测子场景的 `=== RUN` 与最终 `--- PASS`，记录退出码和失败原因。`no tests to run`、Skip、未执行、缺少入口或子场景均不能判通过，不能只看命令退出码。分列 Fake、真实 PostgreSQL、真实子进程、模拟丢失提交确认和人工复演。检查未跟踪文件、格式、子进程退出和隔离数据清理。只能据此验收本阶段的暂停、首次恢复与故障停止，不能宣称待核对项已自动解决或整周验收完成。

### 第 1 步实施记录（2026-12-16）

- 新增 `internal/store/migrations/0012_run_approvals.sql`：
  - `agent_runs` 增加 `approver_user_id`、`draft_deadline_at`、`execution_version`；
  - 新模式 `create_issue` 与 `running`、`waiting_approval`、`pending_verification` 状态约束；
  - Workflow 字段必须整套存在，审批人外键且禁止自审；
  - `approvals` 增加可空 `run_id`，来源互斥改为手工键非空 / Workflow 键为 SQL NULL；
  - 手工键排斥约束加 `run_id IS NULL` 谓词，Workflow 增加 `(tenant_id, run_id)` 排斥约束；
  - Workflow 单通过原主键外键关联 Run；
  - 扩展审批触发器和 Run 绑定保护，禁止改签、转挂、清空来源或修改执行版本。
- Go 增加 `RunModeCreateIssue`、`RunStatusWaitingApproval`、`RunStatusPendingVerification`；`normalizeRunMode` 和 HTTP 入口仍不开放，留第 2/7 步。
- `approvalByKey` 手工查重显式加 `run_id is null`；Workflow 查重仍待第 3 步。
- `README.md` 迁移数更新到 `0012` 并补充迁移说明。
- 未实现启动/暂停/恢复、摘要、HTTP、执行；未改动 `0011` 字节。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `0012` 应用与 `TestIntegrationCreateIssue` | 通过。 |
| `TestIntegrationApprovals` | 仅 `upgrade` 子用例因旧迁移数/升级快照未适配失败；其余约束、创建、决定、并发、锁、故障通过。 |
| `TestIntegrationIssueMigrationUpgradeRollback` | 旧升级快照未包含 0012 新列/表，待第 8 步适配。 |
| 迁移数断言 | 旧期望 11，实际 12，待第 8 步统一。 |
| `gofmt` / `git diff --check` | 干净。 |
| 固定向量、来源互斥、双单共存、半提交拒绝 | 第 8 步补。 |

未提交。第 1 步完成后停等 Owner 确认，不自动实施第 2 步。

### 第 2 步实施记录（2026-12-16）

- `internal/store/runs.go`：
  - `StartRunParams` 增加 `ApproverUserID`、`ParentDeadline`；
  - `Run` 增加审批人、草拟期限、执行版本投影；
  - `normalizeRunMode` 允许 `create_issue`，但 HTTP 仍未开放；
  - 新建 create_issue Run 时使用父请求剩余预算和数据库 `clock_timestamp()` 固定 `draft_deadline_at`，无预算返回 `ErrRunDraftBudget`；
  - 插入 `approver_user_id`、`draft_deadline_at`、`execution_version=1`；
  - `findRunByKey` 和两条幂等比较加入审批人 ID；
  - 启动提交明确回滚与 `ErrRunCommitUnknown` 分开。
- `internal/store/run_completion.go`：
  - `FinishRun`、`FailRun` 拒绝 `create_issue` Run，返回 `ErrRunWorkflowManaged`；
  - 普通成功参数的 `create_issue` 模式同样拒绝。
- 临时隔离库探针验证 create_issue StartRun 写入三个新字段及普通收尾拒绝，探针已移除。
- 未实现暂停、审批关联、恢复、模型调用或 HTTP；第 3～7 步实现。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `TestIntegrationStartRun*` / `TestIntegrationRun*` | 通过。 |
| `TestIntegrationCreateIssue` | 仅 `upgrade` 旧快照失败；其余通过。 |
| 迁移数断言 | 旧期望 11，实际 12，待第 8 步。 |
| 临时 create_issue StartRun/收尾探针 | 通过。 |
| 候选变化、父预算、提交未知、并发正式测试 | 第 8 步补。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-16）

- `internal/agent/issue_draft.go`：
  - 新增 `IssueDraftResult` 与 `Agent.PrepareIssueDraft` 窄入口；
  - 只返回 `NeedInput` 或 `ApprovalRequired`，不暴露 `workflowOutcome`。
- `internal/store/approvals.go` / `approval_tx.go`：
  - `Approval` 增加 `RunID`、`ExecutionVersion`，扫描保留 SQL NULL；
  - 绑定域按来源切换：手工 `issue-approval-binding-v1` 18 项，Workflow `issue-run-approval-binding-v1` 追加 Run ID/版本；
  - `ValidateApproval` 区分手工键与 Workflow Run 关联。
- 新增 `internal/store/run_issue_draft.go`：
  - `FinishIssueDraftNeedInput`：锁团队/Run，校验 `running`、模式、期限，条件收尾 `need_input`，保存可选用量；
  - `PauseIssueRun`：锁团队、双方账号/成员、Run；生成提案和审批 ID，检查目标，插入 `run_id` 非空、`idempotency_key` 为 NULL 的 pending 审批，条件更新 Run 为 `waiting_approval`；
  - 两路径复用提交分类，不调用 `createIssueTx`。
- `0012` 增加 `need_input` 状态和完成时间约束。
- README 迁移数保持 0012；第 7 步再补完整入口文档。
- 未实现 Approve/拒绝的 Workflow 分支、事务 A/B、恢复图和 HTTP；第 4～7 步实现。
- 未新增正式测试（第 8 步）；临时隔离库探针验证 pause/need_input，已移除。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| 手工审批创建、冲突、决定、并发回归 | 通过。 |
| 临时 pause/need_input 隔离库探针 | 通过。 |
| `TestIntegrationApprovals/upgrade` | 旧升级快照失败，待第 8 步。 |
| 双来源固定向量、挂单回滚、草拟两次复查、发号次数 | 第 8 步补。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-16）

- `internal/store/runs.go`：
  - `Run` 增加审批人、草拟期限、执行版本和最小 `RunApproval` 关联；
  - `GetRunResult` 用一条参数化联合查询同时读取 Run、助手消息和审批关联，并取数据库时钟；
  - 派生 `running` 超过草拟期限为 `failed/ISSUE_DRAFT_TIMEOUT`，`waiting_approval` 超过审批期限为 `failed/APPROVAL_EXPIRED`；
  - 创建模式的文档引用必须为 SQL NULL。
- `internal/store/run_queries.go`：
  - 列表批量读取本页 Run、审批和数据库时钟，不逐条加载详情/正文；
  - 派生状态与错误码和详情保持一致；增加最小审批关联投影。
- `internal/store/run_document_answer.go`：create_issue 模式只允许空文档快照。
- 临时隔离库探针验证 pause 后详情/列表可见 `waiting_approval` 和审批关联，已移除。
- 未实现事务 A/B、恢复图和 HTTP 投影；第 5～7 步实现。
- 未新增正式测试（第 8 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `TestIntegrationStartRun*` / `TestIntegrationRun*` / 手工审批定向回归 | 通过。 |
| `internal/httpapi` / `internal/tool` / `internal/structuredoutput` 无库回归 | 通过。 |
| 临时 Run 详情/列表 workflow 探针 | 通过。 |
| `TestIntegrationApprovals/upgrade` | 旧快照失败，待第 8 步。 |
| 锁后重读、并发详情/列表、跨期精确边界、Viewer 读取 | 第 8 步补。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-16）

- 事务 A：
  - `approval_decisions.go` 预查同时读取 `run_id`，Workflow 单在审批行前先锁原 Run；
  - 首次批准同时把 Run 从 `waiting_approval` 改为 `pending_verification`；
  - 首次拒绝把 Run 改为 `canceled/APPROVAL_REJECTED`；
  - 手工审批仍无 Run 更新，重放行为保持。
- 新增 `internal/store/approval_resume.go`：
  - 一次性 `ApprovalResume` 引用，字段私有，`atomic.Bool` 消费标记；
  - 只有 A 明确提交且首次批准 Workflow 单后创建；零值/伪造/重复使用拒绝。
- 新增 `internal/store/approval_execute.go`：
  - `ResumeApprovedIssue` 在进入 B 前原子消费引用；
  - 锁团队、审批人/申请人、Run、审批和原会话；
  - 校验 `pending_verification + approved`、决定人、Run 关联、版本、绑定和期限；
  - 复用 `createIssueTx` 插入 Issue，要求 `Inserted=true`；
  - 同事务写固定助手回复、唯一 `create_issue` 工具记录和 `succeeded` 终态；
  - 不调用普通 `FinishRun`，不重新发号。
- 临时隔离库探针验证 StartRun → Pause → Decide → Resume → 成功详情，已移除。
- 未实现恢复图、HTTP 接管或失败前提收尾；第 6～7 步实现。
- 未新增正式测试（第 8 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| 手工审批创建/决定/冲突/并发回归 | 通过。 |
| 临时 A/B 隔离库探针 | 通过。 |
| `internal/httpapi` 无库回归 | 通过。 |
| `TestIntegrationApprovals/upgrade` | 旧快照失败，待第 8 步。 |
| A 提交未知、引用并发消费、B 撤权/跨期/回滚、消息/工具回滚 | 第 8 步补。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录（2026-12-16）

- 新增 `internal/agent/approval_decision.go`：
  - `ApprovalDecisionInput/Output`、`ApprovalDecisionRunner`；
  - 两节点图：`decide -> execute/finish`，`execute -> finish`，无模型客户端；
  - `decide` 调用 Store A；有一次性引用才进入 `execute`，否则直接 `finish`；
  - `execute` 调用 `ResumeApprovedIssue`；B 失败以 `ErrApprovalExecutionUnconfirmed` 保留 A 已提交事实；
  - `NewApprovalDecisionRunner` 只编译，不访问数据库。
- `internal/httpapi/approvals.go`：
  - 新增 `approvalDecisionRunner` 依赖，决定路由不再直调 `DecideApproval`；
  - runner 为 nil 返回 `AUTHORIZATION_NOT_READY`，无第二生产路径；
  - 新增 `APPROVAL_EXECUTION_UNCONFIRMED` 错误映射。
- `internal/httpapi/handler.go`、`authorization_gate.go`：注入决定图依赖。
- `cmd/server/main.go`：启动时编译决定图，失败则不启动服务。
- 旧 HTTP 测试用 Fake runner 委托原审批 Fake，保持已有 A 决定测试；新增 graph 专用测试留第 8 步。
- 临时无库 fake 探针验证 graph 编译和 `decide -> finish` 分支，已移除。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `internal/httpapi` 审批 HTTP 定向测试 | 通过。 |
| 临时 graph 编译/无恢复分支探针 | 通过。 |
| 生产决定路由直调 Store | 已移除；无其他生产调用点。 |
| B 分支真实 Store、A 提交未知、执行未确认 | 第 8 步补。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 6 步完成后停等 Owner 确认，不自动实施第 7 步。

### 第 7 步实施记录（2026-12-16）

- `internal/httpapi/runs.go`：
  - `runRequest` 增加 `approver_user_id`；
  - 持久化 Run 使用独立 `parseRunModeForRun`，只在这里接受 `create_issue`；`/agent` 的 `parseRunMode` 保持 auto/documents；
  - 旧模式携带 `approver_user_id`（包括显式 null）拒绝；
  - create_issue 入口检查 `OperationRequestCreateIssue`、自审、候选存在/角色和 `Recheck` 依赖；
  - StartRun 传审批人和父请求绝对期限；
  - need_input 返回 201；审批草稿返回 202 + `approval`；同键重放读取当前 Run；
  - 响应增加 `mode=create_issue` 和最小 `approval` 关联；
  - 草拟失败使用专用 `FailIssueDraft`，不调用普通 `FailRun`。
- `internal/httpapi/handler.go` / `authorization_gate.go`：
  - 从真实 `IdentityService` 注入 `tool.IdentityRechecker`；
  - 缺少 Recheck 或审批图时显式 `AUTHORIZATION_NOT_READY`，不跳过检查。
- `cmd/server/main.go`：启动时编译审批决定图并注入。
- `README.md`：补充 `create_issue` 申请、201/202、审批人、无模型、拒绝和未确认语义。
- 未新增正式测试（第 8 步）；已有 HTTP 与 Store 回归通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `internal/httpapi` 回归 | 通过。 |
| `go vet ./...` | 通过。 |
| 正式 create_issue HTTP/真实 Store/重启恢复/两账号流程 | 第 8 步补。 |
| `TestIntegrationApprovals/upgrade`、迁移数 12 | 第 8 步适配。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 7 步完成后停等 Owner 确认，不自动实施第 8 步。

### 第 8 步实施记录

本步只修改测试和本记录，未改生产代码、依赖、环境变量或历史迁移。正式审查另等 Owner 安排。

| 测试入口 | 实际证据 |
| --- | --- |
| [TestRunApprovalBinding](../../internal/store/run_approval_test.go) | 独立 18/20 项摘要向量、来源与版本错配、时间等值边界、排斥冲突和错误链。 |
| [TestApprovalResumeGraph](../../internal/agent/approval_resume_test.go) | 真实 Eino 编译，Fake 事务边界计数。手工单、同意重放、拒绝、失权、A 未知及 A 后取消不进入 B；首次明确批准进入一次，B 未确认与完整性错误分开。 |
| [TestIssueRunHTTPBoundary](../../internal/httpapi/issue_runs_test.go) | 认证路由、裸组件、伪造身份、严格输入和 16 KiB 边界、两次身份复查、模型失败、各类提交未知、客户端断开不写响应。使用 Fake 身份、模型和存储。 |
| [TestIntegrationRunApproval](../../internal/store/run_approval_integration_test.go) | 真实 PostgreSQL。双来源、同键并发、决定竞争、引用副本、权限、证据损坏。另按职责拆分 [历史迁移](../../internal/store/run_approval_migration_integration_test.go)、[事务故障](../../internal/store/run_approval_tx_integration_test.go) 和 [锁与快照](../../internal/store/run_approval_locks_integration_test.go)，共用一个测试入口。 |
| [TestApprovalResumeDebugFlow](../../cmd/server/approval_resume_integration_test.go) | 同库三个真实本机 API 子进程依次启动并退出。8 路同键申请只有一条用户消息、一个 Run、一张单、一次草拟。无模型进程批准，恢复模型后重放。四张 Workflow 单分别验证成功、拒绝、过期和工具写入中断。另验同键手工单、跨团队、旧令牌降级、日志及工具最小投影。 |

**验证记录**

- 迁移总数更新为 12，继续逐项校验 0011、0012 和中间版本。v3 历史快照只比较原列并另验新列为空。0011 带未认领记录、普通和文档 Run、手工审批各状态、两种 Issue 来源、4096 字节描述，验证 0012 故障回滚、并发升级和重跑。2000 字节团队 ID 完成申请到执行；原手工长 ID 八组保留。
- PostgreSQL 17.12 本机专用回环测试库、随机隔离 schema。两项 pgvector 预检实际通过。既有 8.2 无库回归、8.4 Store 三轮 race、两组服务进程九项 race 回归通过。
- 三个新增无库入口共 41 个测试项，新增 Store 集成入口 66 个测试项（含父项）。各跑三轮 race，逐名核对每轮均运行并通过，无跳过。新增子进程入口普通与 race 均通过。三次启动共 4 次 HTTP Fake 模型调用，语句探针在零行阳性对照后记录 2 次 Issue 插入尝试，其中一次随工具故障回滚，最终 1 条 Issue、1 条助手消息、1 条工具记录。
- 单独用 `-covermode=atomic` 定向核对 `executeApprovalTx` 与 `createIssueTx` 的首个基本块。`concurrency/mixed_false` 分别为 1、1 次；`sources`、`authorization` 与 `locks` 中 `B_revoked|B_occupied|B_expired|timeout` 合计 3、0 次。此为包内计数，不把进程 SQL 探针当作函数入口。`insert_expired` 在发送前等到数据库时钟跨期，观测到一次 INSERT，未提交 Issue。
- 事务故障覆盖启动、澄清、草拟失败、挂单、同意、拒绝、执行成功和执行前提失败。分别注入延迟约束回滚和测试连接丢弃 PostgreSQL 实际 `COMMIT` 成功响应；另验消息、工具故障和非过期零插入。不是生产网络中断或强杀进程试验。
- 初次运行长身份夹具缺 `local` 初始化标记；补齐后原长度复测通过。锁测试初次编译缺 `reflect` 导入，已补齐并复跑。未通过放宽断言、删除测试或修改生产逻辑消除失败。
- 无库和带库（`-p 1`）均完成全量普通及 race 测试，四次命令退出码均为 0。补充的并发、快照与断开连接用例另跑普通和 race 定向回归。`go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、Git 工作区与暂存区空白检查通过。

**八维度自检**

| 维度 | 结论与处置 |
| --- | --- |
| 代码规范 | 通过。沿用既有 Go 测试和隔离库夹具，保持格式检查。 |
| 逻辑正确性 | 通过。按原单、状态组合、影响行数及数据库最终证据判断，保留成功和失败对照。 |
| 异常处理 | 通过。回滚、确认丢失、父子超时与断开连接分组断言，保留分类优先级。 |
| 性能问题 | 通过。三个到期候选一次批量锁定、两次页面查询，保留查询计数。 |
| 并发安全 | 通过。并发申请、决定竞争、引用副本、锁后撤权和跨期使用真实数据库验证，保持有界同步。 |
| 安全性 | 通过。跨团队、角色降级、隐私字段、日志、错误及已创建 Issue 不进入种子读取路径均有反例。 |
| 可维护性 | 通过。复用审批、重启、连接故障夹具，不在生产代码添加故障开关。 |
| 可测试性 | 通过。明确区分 Fake、真实数据库、真实 API 子进程和故障注入；保留对照计数。 |

限制：未调用真实模型或真实 Ollama，未执行人工评分、真实仓库外部验收或真人审批。无库运行跳过的数据库用例不计作数据库验证。两个测试账号模拟审批，未决项仅验证停在 `pending_verification`，不包含第五阶段核对或整周验收。

执行事务 B 的插入路径只返回 `Inserted=true` 或错误。已验证已有操作和非过期零插入均不记成功，未额外注入 `Inserted=false` 且无错误的返回值，未直接覆盖该防御分支。

第 8 步实施后已完成独立审查和整改。两项 P2 及修复后的复测结果见[第四阶段复审](../code_review/week6-stage4-approval-resume.md)。
