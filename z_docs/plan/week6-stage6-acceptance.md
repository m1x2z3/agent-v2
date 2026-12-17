# 第六周第六阶段：写操作、Workflow 与人工审批整周集成验收

- 整周审查从周前基线 `5a9a8d8` 算起；第六阶段从 `main@6ed883f` 算起。第 6/6 阶段，第 8/8 步实施与自检已完成，待正式审查、人工复演及 Owner 理解核对，整周尚未闭环。
- 依据：[总体计划第 6 周及理解门槛](agent-v2-mainline-first-17-weeks.md)、[协作约定](../../AGENTS.md)、[第五周本机验收边界](week5-stage5-acceptance.md)。第五周 Owner 闭环记录须单独核实。[第五阶段独立复审](../code_review/week6-stage5-write-reliability.md)只作历史对照，不计入本阶段结果。

## 1. 目标与非目标

唯一增量：用一条可独立复演的申请、审批、执行、核对链路，证明 **`create_issue` 在指定人同意前从未执行，首次合法同意后至多执行一次，结果未知时不会再写一次**。以真实登录、生产 HTTP 入口、Eino 图、服务重启和隔离 PostgreSQL 为主证据，单独记录人工决定与自动化模拟。

| 前序交付 | 本阶段要回答的问题 |
| --- | --- |
| [1. 写入契约](week6-stage1-create-issue.md) `5a3688e` | 实际写入是否逐字段等于获批提案？目标行如何防重？新建内容能否被旧读工具外发？ |
| [2. 人工审批](week6-stage2-approvals.md) `362370f` | 谁能看、谁能决定？手工单、错单、重放能否触发写入？ |
| [3. Eino 编排](week6-stage3-eino-workflow.md) `2154006` | 真实编译图是否走对分支？模型是否只能草拟而无法批准？ |
| [4. 暂停与恢复](week6-stage4-approval-resume.md) `47b9a2e` | 等待期间请求是否已结束？无模型重启后，谁能按原提案继续？ |
| [5. 写操作可靠性](week6-stage5-write-reliability.md) `6ed883f` | 丢失确认、回滚或结果冲突后，能否核对原事实并阻止重复写？ |

不新增生产路由、工具、表、依赖、配置或恢复机制。不把写工具加入模型或 MCP 目录，不做外部工单、定时任务、Redis、通用重试或补偿。不用验收脚本代替审批人，不承诺跨系统 exactly-once。前序实现缺失、契约冲突或需改生产代码时，先报告并停等安排，不在验收步骤中补实现。

### 验收口径

1. 自动化必验使用确定性 HTTP Fake 对话和 Embedding，真实 API、独立 MCP Server、真实回环 HTTP/SDK 和专用本机 PostgreSQL/pgvector。真实模型非默认门槛，未经单独授权不调用。
2. 自动化可以用两个账号测试权限，但**整周确认前还要由 Owner 在独立登录会话亲自核对并决定一次 Workflow 申请**。两账号可由同一位 Owner 分别操作，不称为两个自然人参与。无需为演示开自审例外。
3. 对本机单库，分别验证 PostgreSQL 已提交但驱动未收到确认、HTTP 成功响应丢失、事务真实回滚。只有目标而没有同事务结果属于异常数据，不冒充正常断连窗口。

### 已有入口与待补证据

| 现有测试（本阶段须重跑） | 能证明什么，不能替代什么 |
| --- | --- |
| [TestApprovalResumeDebugFlow](../../cmd/server/approval_resume_integration_test.go) | 已覆盖同键并发、同文案手工单、等待中重启、无模型决定和重放。`Store.GetIssue` 返回 `ErrIssueNotSeed` 不能证明 MCP 和 Agent 拒绝外发。 |
| [TestWriteReliabilityDebugFlow](../../cmd/server/write_reliability_integration_test.go) | 已有 HTTP 丢响应、B 回滚、C 核对与历史收尾、重启、超时及损坏证据场景。不同 Run 不能拼成一笔申请的全过程。 |
| [TestIntegrationIssueReconciliation](../../internal/store/run_reconciliation_integration_test.go)、`TestIntegrationIssueWriteLostCommitResponse` | 复用锁竞争、回滚、清理、A/B/C 提交丢确认及独立计数场景。Store 测试不能证明进程重启或实际 HTTP 行为。 |
| [TestIntegrationIssueReconciliationMigration](../../internal/store/run_reconciliation_migration_integration_test.go) | 复跑 `upgrade`、`legacy_conflict`，核对 `0013` 升级与冲突回滚，不能只数迁移文件。 |
| [TestReconcileIssueRunHTTP](../../internal/httpapi/run_reconciliation_test.go)、`TestIssueReconciliationEvidence`、`TestWriteReliabilityResponseLossProbe` | 分别验证 HTTP 边界、证据判定和丢响应探针本身；均不能替代真实进程和数据库故障注入。 |

本阶段主要缺口是第 3.1 节到第 4.3 节的**同一笔申请**。第 1 至 7 步只核实已有覆盖，缺失断言和人工复演准备入口统一留到第 8 步。

## 2. 核心契约与数据流

```text
申请人 POST /conversations/{id}/runs，mode=create_issue
  -> 认证、本人会话、同键查重、StartRun
  -> Eino 分类 -> 一次草拟 -> 服务端判断风险
      -> 信息不足：need_input，结束
      -> 需审批：同一事务存 pending 审批 + waiting_approval Run，返回 202，结束
                       此时可停止 API；重启不消费审批
指定人 GET /approvals/{id} -> 核对完整提案 -> POST /approvals/{id}/approve 或 reject
  -> 无模型恢复图：事务 A
      -> 拒绝：rejected + canceled，结束
      -> 首次同意：approved + pending_verification
          -> 仅 A 明确提交后，消费一次性引用 -> 事务 B 重新校验
              -> Issue + 原会话助手消息 + 最小工具记录 + succeeded 同一提交
申请人 GET /runs/{id} -> 必要时 POST /runs/{id}/reconcile，事务 C
  -> 读取原结果 / 保持待核对 / 仅在证据充分时结束未提交的 Run
```

- `approval_required` 是内部图结果；只有挂单提交后才有 `waiting_approval`。等待不占用 HTTP 请求、事务、数据库连接或原 JWT。启动、查询、重复决定、同键重放和 C 都不能生成恢复引用。
- `approved` 只证明决定。审批接口的 `changed` 表示决定是否首次生效，C 的 `changed` 只表示是否关闭了未提交的 Run；二者都不是写入凭证。成功须由原 Run、审批、原操作目标、消息与工具记录共同证明。
- 申请按团队、申请人、幂等键查重，核对会话、规范化问题、模式和精确候选 ID。手工单独立去重，不关联 Run。目标按 `(tenant_id,create_operation_id)` 唯一，逐项比对原绑定，成功证据随目标保留；审批单创建后 24 小时是执行期限，不是去重期限。
- 手工和 Workflow 单分别按 `issue-approval-binding-v1`、`issue-run-approval-binding-v1` 重算，后者另含原 Run 和执行版本。不能只比摘要或文字；批准人、工具版本、执行版本、目标未占用和有效期在 A、B 分别复查。只有 B 可以调用包内 `createIssueTx`。

## 3. 主流程与证据

### 3.1 同一笔申请贯穿真实重启

复用第四、五阶段的进程用例和[重启夹具](../../cmd/server/main_integration_test.go)，同一场景固定隔离 schema，独立观察连接与服务连接分开。夹具创建账号后必须显式设置申请人为 `RoleDeveloper`、指定人为同团队 `RoleMaintainer`，不能依赖默认角色；另测 Admin 可申请、可受指派但不可免审。预期业务字段来自事先固定的合成样例，不从实际响应反推。

1. 双方独立登录。申请人建私有会话，以新键、显式模式和指定人 ID 发起。验证实际模型请求只含固定指令与本次问题，无历史、身份或工具结果。仅一次草拟，零检索、零回答模型调用。`202 created=true`，一条用户消息、一张待审单、无助手消息、无成功工具记录或完成时间。
2. 申请请求已返回后，查详情、列表、同键重放；同一 Run、审批、提案及期限不变。另用 `POST /approvals` 创建同文案手工单并同意，原 Run 仍等待。足以证明没有写尝试后，再停止并等待首个 API 进程退出。
3. 同库重启 API，不配置模型、不启动 MCP。双方重新登录，验证 GET 可用、POST 创建 Run 及同键重放仍为 `503 MODEL_NOT_CONFIGURED`。指定人只能查审批详情，不能读申请人 Run。核对 Workflow 来源、双方身份、完整原文、工具和执行版本、操作与目标、期限及风险说明。申请人趁原 Run 仍在等待，用 `POST /conversations/{id}/messages` 在原会话追加用户消息；恢复后核对助手消息排在它之后，原消息及序号不变。
4. 指定人只提交本单 `binding_hash`。正常首次决定 `200 changed=true`；申请人查原 Run 得到 `succeeded` 和原编号。核对 `source=created`、申请人为 `created_by`、指定人为 `decided_by`、原文逐字段一致、`open`、负责人为 SQL `NULL`。固定回复只带编号，唯一工具记录只存审批 ID 引用和结果编号。
5. 重复同意 `200 changed=false`，反向决定 `409 APPROVAL_ALREADY_DECIDED`。申请人 GET、空对象核对、再次重启、恢复模型配置后同键重放皆取原结果。逐项比较原请求关联、消息 ID、编号、时间和草拟计量；新请求 ID 独立，缺失用量不补零。重复动作不刷新结果、不再次调用模型、MCP 或写工具。
6. 在同一用例内保留原 Run、审批和实际 `issue_id`，按第 4.3 节验证写后外发，再清理 schema。不得跨测试或分步保存动态编号，也不得用种子、手插记录或另一笔申请替代。

### 3.2 计数与只读对照

下表给出按操作隔离的预期累计值，各列须注明取证层次。回滚、拒绝及断连各用独立申请。草拟次数仅适用于从 HTTP 真正发起的申请；直接构造历史记录或从 Store 开始的场景填“不适用”，不推算模型调用。

| 观察点 | 草拟模型 | B 入口 | `createIssueTx` | 目标 INSERT 尝试 | 已提交目标 / 助手 / 工具 |
| --- | ---: | ---: | ---: | ---: | --- |
| 已等待、查询重放、手工单获批、等待中重启 | 1 | 0 | 0 | 0 | 0 / 0 / 0 |
| 另单拒绝、未决定过期或 A 成功但确认丢失 | 1 | 0 | 0 | 0 | 0 / 0 / 0 |
| 首次批准并完成 B | 1 | 1 | 1 | 1 | 1 / 1 / 1 |
| 上述成功后重复决定、重启、查询、核对、重放 | 1 | 1 | 1 | 1 | 1 / 1 / 1 |
| 另单 B 已插入、收尾失败并回滚，核对前后 | 1 | 1 | 1 | 1 | 0 / 0 / 0 |

- 真实进程：HTTP Fake 计模型调用，`observeResearchMCP` 计回环调用。未配置 MCP 只能证明流程不依赖它，不能填实测零次。`writeFlowProbe` 用零行 INSERT 校准语句级触发器和不随回滚撤销的序列；它统计整个 schema，先完成纯写窗口检查，再导入对照种子和发起只读 Run，分段记录增量。不能用提交行数代替尝试次数。
- Store：按第 7 节独立测 `executeApprovalTx`、`createIssueTx`、`ReconcileIssueRun` 的入口次数。与图分支、SQL 探针互证，不折算成真实进程内部次数。未观测到的项不能填零。
- 每次只读动作及 C 前后，复用 `writeFlowSnapshot`、`reconciliationSnapshot` 在一致快照中比对 `approvals`、`issues`、`agent_runs`、`messages`、`tool_calls`、`conversations` 完整行和时间。仅 C 首次确认未提交时允许排除原 Run 的 `status/error_code/error_stage/error_op/finished_at`，并单独断言这五项的值。其他 Run 和重复 C 不排除字段。
- 给计数和结果比较器做反例：额外一次调用、换目标、替换正文、缺一条快照或跨团队标记必须被发现。合成正文只在内存比较，日志、错误、测试失败和报告不输出凭据、DSN、幂等键、摘要、模型输入输出、业务正文、工具参数或结果。检查 `no-store`、请求关联、单条结束日志和有界采集，溢出不能算通过。

## 4. 失败路径与回归矩阵

### 4.1 入口、权限与并发

| 场景 | 必验结果 |
| --- | --- |
| 普通问答暗示已批准、模型选择写工具、`/agent` 请求写模式、MCP 凭证或工具直调 | 不启动写流程。模型草稿含 `approved`、身份、目标、版本或多余参数必须拒绝，不能降级为合法草稿。合法 `need_input` 返回 `201` 终态，无审批，旧键不重新草拟。 |
| 同键并发、改会话、问题、模式或候选 | 普通命中与唯一冲突重查均覆盖。仅一次草拟、一条用户消息、一套编号、一张单；草拟中 `409 RUN_IN_PROGRESS`，不同请求 `409 IDEMPOTENCY_CONFLICT`，其余合法重放 `200 created=false`。 |
| 两团队、四角色、同人跨团队、其他 Admin、自审、错误摘要 | Viewer 不可申请；指定人必须是当前团队另一名有效 Maintainer/Admin。查详情、决定与核对分别验证权限。错误摘要 `409 APPROVAL_BINDING_MISMATCH`，跨单同文案也不能替换；跨团队和无关用户不可探测资源。 |
| 申请人或审批人降级、移除、禁用，复用旧 Token | 用实际成员变更和独立连接验证草拟期间、A 前、A 与 B 之间、B 等锁时的当前权限。Viewer 仍可 GET 本人历史，不能查完整提案、POST 重放或核对；指定人不代查、代核对。 |
| 重复、并发同意、同意与拒绝竞争 | 仅一个首次决定；拒绝胜出为 `canceled/APPROVAL_REJECTED`，零执行。验证一次性引用的副本并发、消费后回滚、重启均不可再用；不得按 ID 重建。 |
| 目标被占、版本不可用、审批过期 | A 首次同意前提失败不记录同意，未过期仍可拒绝。A 后 B 检查失败须保留 `approved`，仅已排除本操作写入时以 `ISSUE_EXECUTION_PRECONDITION_FAILED` 或 `APPROVAL_EXPIRED` 收尾。绑定损坏不能按普通前提失败处理。 |
| 草拟进程退出、等待过期、锁等待跨期 | 详情、列表与重放一致地只读派生 `ISSUE_DRAFT_TIMEOUT` 或未决定的 `APPROVAL_EXPIRED`，迟到草稿不能挂单。锁后新语句重读，不误报已提交的决定；`approved` 不自动变过期或失败。 |

复跑严格输入与边界、两种绑定固定向量、来源互斥、同操作不同绑定、异操作同编号、同键跨团队、并发去重和不可变约束。按 [0013 升级顺序](../../README.md#0013-升级顺序)在隔离库验证：

1. 从空库及 `0009` 至 `0012` 各版合成存量升级到 [0013](../../internal/store/migrations/0013_run_reconciliation.sql)。先停旧版 API/MCP 和写入，预检历史 `mode=create_issue` 且 `error_code=ISSUE_WRITE_NOT_COMMITTED`。有冲突立即停，禁止改写旧行或跳过迁移；另在冲突夹具验证迁移自身会拒绝并回滚。
2. 核对 `0013` 替换 `0012` 的延迟校验后，新失败码只允许关联 `approved + failed`、`reconciliation/verify` 且 `finished_at` 有限并不早于 `expires_at`。缺字段、无审批冒用、未到期等反例必须被拒绝。
3. 检查并发迁移、重跑、失败回滚、旧校验和及种子、手工单和历史 Run 快照。确认 `schema_migrations` 登记版本 13，API 和 MCP 均为新版后才恢复业务。

### 4.2 断连与结果核对

仅原团队仍有申请资格的本人能 `POST /runs/{id}/reconcile`。只接受一个 JSON `Content-Type` 和单个空对象 `{}`，拒绝查询串（含裸 `?`）、任何 `Idempotency-Key`（含空值）、重复头、附加参数及重试指令。核对不调用模型、MCP 或 B，不改审批和目标。

- 本人非写 Run、未批准或未决定即到期（只读派生 `APPROVAL_EXPIRED`）返回 `409 RUN_NOT_RECONCILABLE`。具备入口权限但非本人、跨团队或不存在返回 `404 RUN_NOT_FOUND`。已批准且 B 已确认 `APPROVAL_EXPIRED` 或 `ISSUE_EXECUTION_PRECONDITION_FAILED` 时，C 返回 `200 changed=false`，保留原失败。
- 核对响应丢失、`RUN_COMMIT_UNKNOWN` 或 `504` 后先 GET 原 Run；仍为 `pending_verification` 才可再次显式调用 C。未到期且查无结果时等到原期限再核对。不得重试 B、重发 COMMIT 或自动重新申请。`500 INTERNAL_ERROR` 停止操作，交 Owner 核查。

| 注入或竞争 | 必须观察到的事实及处置 |
| --- | --- |
| 开始或挂单提交未知 | 有响应时 `RUN_COMMIT_UNKNOWN`。查原资源；不补挂、不重复草拟、不额外 `FailRun`。 |
| A 已提交但确认丢失 | `APPROVAL_COMMIT_UNKNOWN`，独立连接可见 `approved + pending_verification`，无引用。重复同意不进入 B。与 A 明确回滚、A 明确提交后进程退出分开记录。 |
| B 插入后消息或收尾失败 | 观察到写尝试，整笔 B 回滚，A 保留。无明确终态且可响应时 `APPROVAL_EXECUTION_UNCONFIRMED`。未到期查无仍待核对；不能以一次未命中推断失败。 |
| B 已提交但确认丢失 | 不向审批人交付暂定执行结果，不追加失败。独立连接、原 Run GET 和 C 均证明完整原成功，C `changed=false`。 |
| 审批 HTTP 成功响应丢失 | 回环转发器已完整收到成功响应，客户端未收到。真实进程重启后重新登录、查原单、重复决定、查原 Run、核对、重放，结果和尝试数不变。 |
| B 与 C、两个 C 竞争 | B 先锁并成功，C 即使跨期也读原成功。C 先锁且到期，锁后确认操作与目标均不存在、无助手关联与工具记录、迟到 B 无法再执行，才允许一次 `failed/ISSUE_WRITE_NOT_COMMITTED`、`changed=true`；原审批仍已批准。重复 C 不刷新时间。 |
| C 收尾已提交但确认丢失 | `RUN_COMMIT_UNKNOWN`，不能报告 `changed=true`。原 Run 可查已关闭，重复 C `changed=false`，不重发原提交。 |
| 锁超时、数据库故障、证据残缺或冲突 | 不得按查无处理。另构造异常数据验证目标孤立、来源不符、绑定或结果错配返回 `500 INTERNAL_ERROR`，不补造快照、不覆盖决定，交 Owner 核查。分开验证局部超时、整请求超时、取消和清理失败。 |

真实提交丢确认沿用 [workflowLostCommit](../../internal/store/run_approval_tx_integration_test.go)，对 A、B、C 分别只命中一次目标 `COMMIT`，实际观察数据库成功帧、驱动未取得确认，并用正常连接取证。普通 EOF、Fake、超时或只丢 HTTP 响应都不能顶替。仅限经允许的专用本机测试连接，不改变生产 TLS 设置。

认证与核对两个位置分别验证阻塞：整请求仍有效时，局部数据库超时或子上下文取消为 `500 INTERNAL_ERROR`；整请求到期为 `504 REQUEST_TIMEOUT`。只读回滚跨期或只读结果迟到须丢弃暂定结论，明确提交的 `changed=true` 不因随后超时被改写；提交未知优先保留 `RUN_COMMIT_UNKNOWN`。客户端已取消不再写响应。逐项核对 `auth_timeout`、`late_result`、`cancellation`、`slow_body`、`cleanup_deadline` 与实际进程锁探针。

新增临期场景复用 `historicalApproval` 或 `historicalWriteFlowRun`，创建时一次写入合法时间与绑定，用数据库时钟、`workflowBarrier` 或 `waitWriteFlowExpiry` 有界同步。保留并运行第四阶段中使用 `ageWorkflowApproval`、`nearApprovalDeadline` 的旧回归，但修改既有时间或停用触发器的用例不作合法跨期证据。不得改生产时钟、靠固定睡眠或等待 24 小时；精确等于期限用确定性单测。

复跑 `locks` 和 `concurrent` 下的 `execution_commit`、`execution_rollback`、`verify_live`、`verify_expired`、`two_closers`，分别记录谁先持锁、谁在等待、谁提交及锁后读取结果。B 与 C 都须按团队、账号、成员、Run、审批的固定顺序取所需锁，不能把“等够时间”当作排除迟到执行的证据。

### 4.3 写后外发与旧链路

1. 复跑 `TestReaderRejectsCreatedBeforeApproval`，核对 [Reader](../../internal/issue/reader.go) 在白名单检查前把 `ErrIssueNotSeed` 映射为外发拒绝。`TestIntegrationIssueLifecycle`、`TestWorkflowReadOnlyBoundary`、`TestMCPResearchDebugFlow` 作种子与只读链路对照，不能替代以下新建行场景。
2. 第 3.1 节成功后，从独立连接核实实际新行，按 [issueApprovalEntries](../../cmd/server/mcp_research_integration_test.go) 为原团队、实际编号、精确内容哈希配置旧白名单，同时配置获准种子。启动同库独立 MCP Server，接入 `observeResearchMCP`。用新会话和只含编号的查询，避免把原申请中的合成正文标记带入读请求。
3. 通过 MCP SDK 直调及 Agent `auto` 实际路由分别验证：获准种子可读；新建行 `get_issue` 返回 `MODEL_ACCESS_NOT_APPROVED`，Agent 返回 `403`，不能伪装为未找到；另一具备读取权限但无此编号的团队得到正常 `found=false`。
4. 核对拒绝后没有继续把工具结果发给模型，读请求的模型输入、错误体、日志和工具快照均无新建正文。读 Run 失败时无助手回复或成功工具快照。单独核算读流程自己的 Run 和消息，确认原申请、审批及 Issue 不变，不把读 Run 的正常落库算成重复写。
5. 复跑实际 Eino 图四条分支。`auto` 文档加 Issue 联查保留 5 次对话、2 次 MCP 工具调用及逐轮输入校验；`documents` 保留单次检索、引用、两类拒答和非法证据失败。两条只读路径不创建审批、不修改 Issue。旧模式成功和失败重放均不增加外部调用。
6. 核对 MCP 目录仍为四项只读工具，Git、日志和时间的本地路由不变；复跑认证、成员管理、私有归属、种子重导、MCP 同址重启与在途中断。恢复写操作不依赖 MCP，MCP 恢复也不能触发写操作。

## 5. 拟改动文件

只在有证据缺口时补测试，优先扩展前序实际交付的用例。不新建第二套进程管理、数据库夹具或笼统的整周大测试。

| 文件 | 本阶段职责 |
| --- | --- |
| `cmd/server/approval_resume_boundary_integration_test.go`、`approval_boundary_roles_integration_test.go`、`approval_manual_integration_test.go` | 复用原进程夹具，分别串联第 3.1 与 4.3 节同一申请、检查撤权与草拟边界、提供显式开启的人工准备入口。 |
| `cmd/server/write_reliability_integration_test.go` | 复用六表快照、写尝试计数、合法临期及响应丢失夹具；仅在发现缺口时补断言。 |
| [Issue 进程测试](../../cmd/server/issue_integration_test.go)、[MCP 联查测试](../../cmd/server/mcp_research_integration_test.go) | 复用旧白名单、两团队和观察器，必要时在恢复流程增补写后外发隔离子用例。 |
| `internal/store/` 下的 `run_approval_integration_test.go`、`run_reconciliation_integration_test.go`、`run_reconciliation_migration_integration_test.go`，以及 `internal/agent/approval_resume_test.go`、`internal/httpapi/run_reconciliation_test.go` | 仅按缺口补迁移、调用证明、竞争顺序、异常证据和断言反例。不得降低原例强度或加入生产探针。 |
| [README](../../README.md)、本文 | 根据实际交付就地补最短复演顺序、验收记录、未完成项和已知限制。不重复各阶段接口设计。 |
| `z_docs/code_review/week6-overall-review.md`、[总体计划](agent-v2-mainline-first-17-weeks.md) | 分别留到正式总体审查及 Owner 确认闭环时再更新。本次不创建审查结论、不改周状态。 |

## 6. 实施步骤

本阶段没有生产改动。第 1 至 7 步只核对、运行已有用例和记录证据；**所有新增或调整测试集中在第 8 步**。每步后汇报文件、实际命令、退出码、失败、未执行及待补项，停等 Owner 明确确认。必需环境缺失或发现产品问题时停止对应验收，不能靠后续成功覆盖。

| 步骤 | 交付与检查 |
| --- | --- |
| 1 | 固定周前及阶段基线、HEAD、暂存、未暂存和未跟踪文件。核实第五周 Owner 确认项及前五阶段实际 diff、审查或实施记录、写入口、依赖、迁移及测试名。分列已有覆盖、需重跑和待补项。 |
| 2 | 预检本机专用库、扩展和临时 Git，验证 `0013` 升级与冲突回滚、历史兼容、API/MCP 启动退出、计数正向对照及清理。 |
| 3 | 验证图分流、严格解码、角色、手工审批和模型伪造批准；记录允许与拒绝两类证据。 |
| 4 | 复跑 `TestApprovalResumeDebugFlow`，逐点核对等待、无模型重启、同意、成功及重放。记录同一申请尚缺的观察点，不跨用例拼接。 |
| 5 | 验证同键、决定竞争、撤权、过期、版本与目标变化、一次性引用及锁后读取。区分历史改时夹具和合法跨期证据。 |
| 6 | 复跑 A/B/C 丢确认、B 回滚、HTTP 丢响应、锁竞争、超时及三组 Store 计数；核对成功、待核对、确认未提交和证据冲突四种结果。 |
| 7 | 跑现有 Reader、只读链路、MCP 重启和脱敏检查。核对真实新建行外发测试与人工复演入口是否齐备，列出第 8 步清单。 |
| 8 | 集中补同一申请至写后外发的用例、其他缺失断言及必要的人工准备入口。验证反例，同一版本跑第 7 节定向和全量回归，记录结果与限制。完成八维度自检后停等正式审查安排，不代替人工决定。 |

第 8 步新增或调整的方法和函数，代码本体超过 20 行时在关键步骤加中文注释，说明对应代码做什么、为何这样验证，以及失败时如何处理。

## 7. 验证命令

以下命令按步骤执行，实际结果见第 9 节。仓库根目录用 Bash 分条运行，停等后重新设置变量。先核对两条基线和当前源码中的测试名，`-list` 仅盘点，不是通过。禁用真实供应商与项目仓库读取，子进程用无 `.env` 的临时目录和白名单环境。

### 7.1 基线与无库定向

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
WEEK_BASE=5a9a8d8
STAGE_BASE=6ed883f
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
git status --short --branch
git log --oneline "$WEEK_BASE"..HEAD
git diff "$WEEK_BASE"..HEAD
git diff "$STAGE_BASE"..HEAD
git diff --cached
git diff
git ls-files --others --exclude-standard
rg -ni 'createIssueTx\(|insert into issues|ReconcileIssueRun\(|pending_verification|compose.NewGraph' internal cmd -g '*.go' -g '!*_test.go'
env -u GOROOT GOTOOLCHAIN=local "$GO" version
git --version
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/agent ./internal/auth ./internal/issue ./internal/tool ./internal/store \
  ./internal/httpapi ./internal/mcpclient ./cmd/server ./cmd/mcp-server ./cmd/embedding-smoke -list '^Test'
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/agent ./internal/auth ./internal/issue ./internal/tool ./internal/store ./internal/httpapi ./internal/mcpclient ./cmd/server \
  -run '^Test(WorkflowDebugFlow|WorkflowConcurrentIsolation|ApprovalResumeGraph|AuthorizeRoleMatrix|ReaderRejectsCreatedBeforeApproval|PrepareCreateIssue.*|RunApprovalBinding|ApprovalBindingAndIntegrity|IssueReconciliationEvidence|ApprovalHTTP.*|WorkflowHTTPBoundary|IssueRunHTTPBoundary|ReconcileIssueRunHTTP|RunDocumentsAndAutoConcurrentIsolation|MCPAgentDebugFlow|MCPNoRetryAfterCall|WriteReliabilityResponseLossProbe)$' \
  -count=3 -v -timeout=10m
```

### 7.2 本机预检与带库定向

确认显式导出的 `DATABASE_TEST_URL` 是专用本机测试库，按 [validateRestartDSN](../../cmd/server/main_integration_test.go) 核对回环主机和参数限制。不得输出连接串、使用开发库或自动补配环境。先预检 `public.vector 0.8.7`，失败即停。按步骤选用下列定向用例，随机 schema 独立清理；带库按包串行，保留用例内部的真实并发。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegration(Migrate.*|IssueMigration.*|CreateIssue|Approvals|RunApproval|IssueReconciliationMigration|IssueReconciliation|IssueWriteLostCommitResponse|StartRunConcurrentSameKey|TeamMemberLockBudgetAndCoordination|ListRunsStatesOrderAndReadOnly)$' \
  -count=3 -v -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^Test(ApprovalDebugFlow|ApprovalResumeDebugFlow|WriteReliabilityDebugFlow)$' -count=3 -v -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./cmd/server ./cmd/mcp-server \
  -run '^Test(Integration(AuthenticationLifecycle|BusinessAuthorization|IssueLifecycle|QueryAfterRestart|DocumentAnswerAfterRestart)|TeamMembershipManagementDebugFlow|WorkflowReadOnlyBoundary|MCP(ResearchDebugFlow|RecoveryDebugFlow|ProcessLifecycle|ProcessRestartAtSameAddress))$' \
  -count=1 -v -timeout=20m
```

### 7.3 Store 独立计数

通过第 7.2 节预检后，按当前源码定位三个函数的首个基本块，每个场景单独运行。按 `executeApprovalTx`、`createIssueTx`、`ReconcileIssueRun` 顺序核对计数：`first_success` 为 `(1,1,2)`，`reconcile_only` 为 `(0,0,2)`，`late_execution` 为 `(1,0,2)`。最后一组须验证 C 收尾后迟到的 B 被拦在创建前。检查实际断言与 SQL 计数，不能用覆盖率百分比替代。

```bash
: "${DATABASE_TEST_URL:?须先通过本机专用库预检}"
rg -n '^func (\(s \*Store\) )?(executeApprovalTx|createIssueTx|ReconcileIssueRun)\(' internal/store -g '!**/*_test.go'
PROFILE_DIR=$(mktemp -d)
for SCENE in first_success reconcile_only late_execution; do
  PROFILE="${PROFILE_DIR:?}/$SCENE.out"
  env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
    "$GO" test -mod=readonly -covermode=atomic -coverprofile="$PROFILE" ./internal/store \
    -run "^TestIntegrationIssueReconciliation$/^${SCENE}$" -count=1 -v -timeout=3m || break
  rg '/(approval_execute|issue_creation|run_reconciliation)\.go:' "$PROFILE" || break
done
```

每组分别记录命中子用例和首块计数，失败或中断后其余场景记为未执行，不能以循环退出码判定通过。核对完清理本轮私有临时目录及覆盖文件。

### 7.4 第 8 步新增用例与全量检查

第 8 步在固定源码上重跑第 7.1 至 7.3 节及下列检查。逐个确认关键子用例实际命中，尤其 `TestIntegrationIssueWriteLostCommitResponse` 的 `approval`、`execution`、`reconciliation`。三轮回归不代表可靠性统计。

```bash
: "${DATABASE_TEST_URL:?带库回归须先通过本机专用库预检}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^Test(ApprovalResumeCreatedIssueBoundary|ApprovalBoundaryRoles|ApprovalBoundaryExit)$' -count=3 -v -timeout=20m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check "$WEEK_BASE"..HEAD
git diff --check "$STAGE_BASE"..HEAD
git diff --cached --check
git diff --check
git status --short --branch
```

`gofmt -l` 要求无输出，未跟踪文件另查。记录每条命令退出码、实际命中分支、失败及重跑原因，用 `-v` 或 `-json` 逐项确认跳过明细，不能仅凭包级 `ok`。每轮检查 API、MCP、转发器、Fake、数据库连接、隔离 schema 和临时 Git 清理；异常退出、注入未命中、`no tests to run`、Skip、未执行与产品失败分列。

## 8. 人工复演与完成标准

**人工复演**：用已验收的本机隔离环境、同版本服务及受控合成输入。申请人会话发起并拿到 `202`，等待中重启 API；指定人会话独立登录，查看完整提案、目标和风险，亲自选择同意或拒绝并提交对应摘要。申请人查原 Run，重复相同决定后再查。成功演示须有一次亲自同意并取得原编号；若选择拒绝，记录真实结果，另起新申请，不改签。断连分支另由 Owner 独立运行第五阶段定向用例，不在人工流程中破坏数据库。

按 [README 人工复演](../../README.md#本机人工复演) 显式开启 [TestApprovalManualRehearsal](../../cmd/server/approval_manual_integration_test.go#L21)，复用隔离库和进程，有界等待人工 HTTP 操作并清理，默认全量测试不等待。仅由 Owner 本地提供临时登录凭据，不输出凭据、Token、摘要或正文，不代填批准、不自动提交决定、不修改生产认证。超时或中断记为未完成。

以下门槛分别记录，初始均为待完成。自动化通过不代表人工已操作，人工未完成也不抹去已取得的自动化结果。

| 门槛 | 判定 |
| --- | --- |
| 自动化验收 | 第 3、4 节正反例均有实际证据，第 7 节全部必验检查通过且清理完成。分列 Fake、真实本机版本、真实进程、故障注入、真实模型及未执行项。缺少同一申请的完整链路、真实库、进程、调用计数或关键故障证据即未完成。 |
| 人工复演 | Owner 在两个独立登录会话亲自完成上述申请、重启、核对、批准和取回原编号。自动化双账号、调试入口可启动或仅完成拒绝都不能替代。 |
| 正式总体审查 | 按实际周前基线至最终 HEAD 加工作树审查并重新验证。依 [AGENTS.md](../../AGENTS.md) 逐项给出代码规范、逻辑正确性、异常处理、性能、并发安全、安全性、可维护性、可测试性的结论、证据和建议。问题按严重程度定位，修复和复审另等授权。 |
| Owner 理解核对 | 能画出审批和 Run 的状态迁移，解释模型为什么不能批准、为什么 A 和 B 分离、何时可再次核对 C、为什么不能重试 B 或重发 COMMIT；能独立做一个约定的小改动并跑对应测试，例如增加一个伪造审批字段的拒绝样例。实际 diff 纳入审查。 |

实施方完成第 8 步只表示材料待审。正式审查通过、人工复演及理解核对完成并经 Owner 明确确认后，才能在总体计划记录第六周在约定边界内闭环。第六周没有后续阶段，不自动提交、推送或转入第七周。

## 9. 分步实施记录

### 第 1 步：基线、写入口与测试盘点

**范围**：只更新本文。第 7.1 节 Git、源码检索与版本命令均退出 0。`main@6ed883f` 比本地 `origin/main` 多 1 个提交。`5a9a8d8..HEAD` 为第 1 节列出的五次提交，实际 diff 涉及 106 个文件（35 个生产 Go 文件、56 个 Go 测试文件、4 个迁移、11 个文档及配图），新增 15515 行、删除 190 行。`6ed883f..HEAD` 和暂存区为空；未暂存的 `.idea/.gitignore`、`AGENTS.md` 为已有改动，未跟踪文件仅本文。整周、暂存及未暂存的 `git diff --check` 均退出 0，未跟踪文件另查。

**历史记录**：

- [第五周总体复审](../code_review/week5-overall-review.md)通过，但[总体计划](agent-v2-mainline-first-17-weeks.md#L545)和[第五周验收记录](week5-stage5-acceptance.md#L679)仍待 Owner 确认。未找到后续明确闭环记录，不能用第六周提交代替确认。待 Owner 核对本地与 MCP 工具分界、两套 JWT、当前权限复查、重启仅恢复新请求及 Fake 验证限制。
- 第六周[第一](../code_review/week6-stage1-create-issue.md)、[第二](../code_review/week6-stage2-approvals.md)、[第四](../code_review/week6-stage4-approval-resume.md)、[第五](../code_review/week6-stage5-write-reliability.md)阶段有通过的复审记录。[第三阶段](week6-stage3-eino-workflow.md#L483)有实施、自检及实际提交 `2154006`，未找到单独正式审查报告；整周审查仍须覆盖该差异。

**实际写入口与依赖**：

| 路径 | 本次源码核对 |
| --- | --- |
| 申请与挂单 | [持久化 Run](../../internal/httpapi/runs.go#L251) 经 `StartRun`、[草拟图](../../internal/agent/workflow.go#L241) 后，提案走 [PauseIssueRun](../../internal/store/run_issue_draft.go#L130)。[手工单](../../internal/store/approval_create.go#L200)独立插入，不绑定 Run。 |
| 决定 A 与执行 B | [决定图](../../internal/agent/approval_decision.go#L131)调用 `DecideApproval`，仅[明确提交的首次 Workflow 同意](../../internal/store/approval_decisions.go#L72)生成一次性引用。[执行事务](../../internal/store/approval_execute.go#L108)是 `createIssueTx` 唯一生产调用方。 |
| Issue 落库 | 生产 Go 中只找到[业务创建](../../internal/store/issue_creation.go#L186)与[种子导入](../../internal/store/issue_seed.go#L125)两处 Issue INSERT；后者由 [issues-seed](../../cmd/issues-seed/main.go#L120) 调用。未发现模型或 MCP 直接调用创建。 |
| 核对 C | [认证核对入口](../../internal/httpapi/run_reconciliation.go#L65)调用 `ReconcileIssueRun`，仅[条件收尾](../../internal/store/run_reconciliation.go#L178)更新原 Run，不调用 B 或写 Issue。 |

`go.mod`、`go.sum`、`.env.example` 和 `internal/config` 在五次提交中无改动，沿用 Eino `v0.9.23`、pgx `v5.13.0` 和 MCP Go SDK `v1.9.1`。迁移仅追加 `0010` 创建来源与操作唯一性、`0011` 手工审批、`0012` Run 与审批绑定、`0013` 核对失败约束，`0001` 至 `0009` 未改。本步未执行迁移。

**执行结果与待办**：

| 分类 | 本步证据或后续安排 |
| --- | --- |
| 已盘点 | Go `1.25.1 darwin/arm64`、Git `2.39.5`。第 7.1 节 `go test -mod=readonly ... -list '^Test'` 退出 0，10 包共 605 个顶层测试；补列 `./internal/structuredoutput` 21 个，退出 0。整周 diff 新增的 39 个顶层测试均可列出。第 7.2 节四组表达式分别匹配 2、19、3、11 个测试，均未在本步执行。 |
| 已运行 | 第 7.1 节无库 `-race -count=3` 匹配 8 包 22 个顶层测试。首跑 `internal/agent`、`internal/httpapi`、`internal/mcpclient`、`cmd/server` 因沙箱禁止 `httptest` 绑定 `[::1]:0` 报 FAIL；统计管道退出 0 不代表 Go 通过。允许本机回环监听后直接重跑同一 Go 命令，退出 0，未见竞争报告。 |
| 需重跑 | 第 2 至 7 步按场景核对真实库、进程、故障注入与计数。第 3 步另核对未被第 7.1 节定向表达式选中的 `TestDecodeIssueDraft`、`TestIssueDraftAuthorization`。第 8 步重新跑定向、全量和静态检查。 |
| 待补 | `TestApprovalResumeCreatedIssueBoundary` 当前匹配 0 项。第 8 步补同一申请跨重启、追加消息、批准、核对、重放到新建行外发隔离的证据。现有审批进程测试自动提交决定，第 7 步再核实人工准备条件。 |

未连接数据库、未启动独立 API/MCP 业务进程，未调用真实模型，未执行人工复演或正式总体审查。第 1 步到此停止，等待 Owner 确认。

### 第 2 步：本机环境与真实库预检

**范围**：只更新本文。第 7.2 节 `DATABASE_TEST_URL` 非空检查退出 1，暂停带库验收。以下独立无库预检沿用第 7.1 节禁用外部依赖的环境：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/gitrepo ./internal/store ./cmd/server ./cmd/mcp-server ./cmd/embedding-smoke \
  -run '^Test(RepositoryMainFirstParentAndIdentity|EmbeddedMigrationsAreUsable|RestartDSNGuard|RestartLogAssertions|MCPProcessLogLimit|DatabaseURLGuard|DatabaseConfigIgnoresRuntimeOverrides|DatabaseErrorsAreSafe)$' \
  -count=1 -v -timeout=2m
```

首跑退出 1，仅临时 Git 用例失败；同一命令在沙箱外重跑退出 0，8 项均 PASS，无 Skip。

**已确认**：

- Go `1.25.1 darwin/arm64`、Git `2.39.5` 可用。
- 本机 PostgreSQL 工具链为 `17.12 (Homebrew)`；`pg_config` 可用，`vector.control` 的默认版本为 `0.8.7`。这只证明本机安装内容，不证明测试库已连接并可验收。
- [TestEmbeddedMigrationsAreUsable](../../internal/store/store_test.go#L234) 通过，确认嵌入迁移共 13 份，`0013_run_reconciliation.sql` 位于末项并包含替换后的 `check_workflow_pair` 和 `ISSUE_WRITE_NOT_COMMITTED` 约束。
- [TestRestartDSNGuard](../../cmd/server/main_integration_test.go#L280)、[TestRestartLogAssertions](../../cmd/server/main_integration_test.go#L645)、[TestMCPProcessLogLimit](../../cmd/mcp-server/main_integration_test.go#L49)、[TestDatabaseURLGuard](../../cmd/embedding-smoke/main_test.go#L181)、`TestDatabaseConfigIgnoresRuntimeOverrides`、`TestDatabaseErrorsAreSafe` 在同一无库定向 `-race` 命令中通过。
- [TestRepositoryMainFirstParentAndIdentity](../../internal/gitrepo/repository_test.go#L26) 首跑读到 3 条记录但第一父链断言失败。沙箱内以精简环境执行 `git --version` 退出 0，标准错误另有 106 字节 `confstr` 临时目录警告。[Git 夹具](../../internal/testutil/git.go#L29)合并标准输出和错误，可能干扰编号比较。未修改代码，未将首跑失败归为产品缺陷。

**首次预检的阻塞项（本步续验已解除）**：

- 当前 shell 的 `DATABASE_TEST_URL` 未设置；按 [validateRestartDSN](../../cmd/server/main_integration_test.go#L257) 约束，须显式提供仅指向 `localhost`、`127.0.0.1` 或 `::1` 的专用 PostgreSQL 测试库，或另获 Owner 授权搭建隔离临时实例。不能从 `.env` 自动补齐，不能输出 DSN，也不能使用开发库。
- 因此本步未执行 `TestPgvectorRoundTripAndRanking`、`TestPgvectorPreservesPublicObjects`，未执行 `TestIntegrationIssueReconciliationMigration` 的真实升级/`legacy_conflict`、Store 带库回归、API/MCP 双进程启动、随机 schema 清理或计数探针。无库迁移数量测试通过不等于真实数据库迁移通过。
- 本次未启动 API/MCP 服务，未建立数据库连接或创建 schema，尚无服务退出或带库清理证据。

**续验环境**：经 Owner 确认，用 `initdb` 和 `pg_ctl` 新建临时 PostgreSQL `17.12 (Homebrew)`，核实数据目录及 `listen_addresses=127.0.0.1`。在专用库安装 `public.vector 0.8.7`，以非超级用户、SCRAM 认证和随机端口运行测试。仅向测试子进程显式注入 `DATABASE_TEST_URL`，未读取开发 `.env`，未使用开发库。Git 只用临时合成仓库，对话及 Embedding 使用 HTTP Fake，不代表真实模型通过。

**续验命令**：沿用第 7.1 节 `GO` 和 `FAKE_ENV`。第 7.2 节按本步范围拆组，加 `-json` 逐项核对 PASS、Skip 和失败。进程组另含启动失败、迁移失败及临时 Git 入口。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -timeout=2m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store \
  -run '^TestIntegration(Migrate.*|IssueMigration.*|IssueReconciliationMigration)$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store \
  -run '^TestIntegration(CreateIssue|Approvals|RunApproval)$/^upgrade$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./cmd/server ./cmd/mcp-server \
  -run '^Test(Integration(QueryAfterRestart|GitCommitsLifecycle)|WorkflowReadOnlyBoundary|MCPProcess(StartupFailures|Lifecycle|MigrationFailure|RestartAtSameAddress))$' -count=1 -timeout=20m
```

| 续验组 | 实际结果（四组均退出 0，无 Skip、无失败） |
| --- | --- |
| 向量预检 | 2 项各 1/1。向量读写和余弦距离排序正确，`public` 关系与扩展未变。 |
| 空库与迁移 | 11 个顶层用例各 3/3。空库登记 13 版，验证并发、重复、故障回滚、历史校验和及锁期限。[0012 升级至 0013](../../internal/store/run_reconciliation_migration_integration_test.go#L12) 的 `upgrade`、`legacy_conflict` 各 3/3：旧码冲突拒绝升级，注入失败保留旧约束和快照，并发成功仅登记一次；非法收尾被拒绝，合法收尾可读。 |
| 历史兼容 | 从 [0009](../../internal/store/issue_creation_integration_test.go#L285)、[0010](../../internal/store/approvals_integration_test.go#L87)、[0011](../../internal/store/run_approval_migration_integration_test.go#L13) 升级至 `0013` 的 `upgrade` 子用例各 3/3。分版本验证旧种子及哈希、已创建行、手工单和历史 Run 不变，失败可回滚。未将三个父用例的其他分支计为已跑。 |
| 进程与计数 | 7 项各 1/1。真实 API 重启查询、临时 Git 与 CLI、API/MCP 联动、MCP 启动失败、正常生命周期、迁移失败不监听、同址重启通过。[双表探针](../../cmd/server/mcp_research_integration_test.go#L99)零行更新对照为 `(0,0) → (1,0) → (1,1)`；`auto`、成功重放、另一团队、`documents`、拒绝写意图和失败重放的审批及工单写尝试增量均为 `(0,0)`，快照不变。 |

**清理及边界**：各组结束后查询专用库，非系统且非 `public` 的 schema、除观察连接外的同库连接、`public` 关系均为 0，扩展仍为 `0.8.7`。测试临时目录剩余条目为 0，`pg_ctl` 等待停库后删除本次临时目录并确认不存在。后续带库验证须重新准备隔离环境。双表探针不替代第 6 步 B/C 入口计数或第 8 步同一申请的写后外发验证。

第 2 步已完成，等待 Owner 确认后进入第 3 步。

### 第 3 步：图分流、严格解码与手工审批

只更新本文。沿用第 7.1 节变量和第 2 步的临时库隔离方式，重新创建仅监听本机回环地址的 PostgreSQL `17.12`，使用非超级用户。先跑无库定向，再按第 2 步的 `-json` 命令重跑 pgvector 两项预检，最后执行以下带库测试。六组命令均退出 0，无失败、无 Skip，定向 `-race` 未报告数据竞争。

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race -json ./internal/agent ./internal/auth ./internal/structuredoutput ./internal/tool ./internal/store ./internal/httpapi ./internal/mcpserver \
  -run '^Test(WorkflowDebugFlow|WorkflowConcurrentIsolation|DecodeIssueDraft|IssueDraftAuthorization|ApprovalResumeGraph|AuthorizeRoleMatrix|AuthorizeRequiresIdentity|PrepareCreateIssue.*|RunApprovalBinding|ApprovalBindingAndIntegrity|ApprovalHTTP.*|ApprovalSlowBody|WorkflowHTTPBoundary|IssueRunHTTPBoundary|MCPDispatcherCatalog|MCPHandlerStreamableFlow)$' \
  -count=3 -timeout=10m
# 仅在专用库通过第 2 步向量预检后运行以下四组。
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store -run '^TestIntegrationApprovals$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store -run '^TestIntegrationRunApproval$/^authorization$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./cmd/server -run '^TestApprovalDebugFlow$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./cmd/server \
  -run '^Test(ApprovalLongTenantIDs|IntegrationAuthorizationGate|IntegrationBusinessAuthorization|WorkflowReadOnlyBoundary)$' -count=1 -timeout=20m
```

| 实测范围 | 允许与拒绝证据 |
| --- | --- |
| 无库 7 包，21 个顶层用例各 3/3 | [真实编译图](../../internal/agent/workflow_test.go#L46)按入口分别进入 `auto`、`documents`、`need_input`、`approval_required`。即使问题声称已批准，也不能改变分支。两种草拟各调用 HTTP Fake 一次、工具零次；[身份复查](../../internal/agent/issue_draft_test.go#L125)分别覆盖调用前及交付前的身份、团队、权限和取消变化。 |
| 严格解码与禁止模型批准 | [解码器](../../internal/structuredoutput/issue_draft_test.go#L10)接受合法提案和澄清，17 个非法样例各 3/3。模型在 `need_input` 中夹带 `approved=true` 被[草拟图](../../internal/agent/issue_draft_test.go#L47)拒绝，未交付结果；[参数解析器](../../internal/tool/create_issue_test.go#L107)拒绝额外身份、目标、版本与批准字段。HTTP Fake Store 下合法澄清返回 `201`、无审批，提案挂单返回 `202`。 |
| 只读与写工具边界 | [HTTP 边界](../../internal/httpapi/agent_test.go#L161)拒绝非法入口及伪造批准，普通问答额度内请求写工具返回 `502 AGENT_FAILED`，额度耗尽后不执行第七次调用。回环 [MCP SDK](../../internal/mcpserver/handler_test.go#L29)直调写工具返回 `-32602`。独立 API/MCP 进程 `TestWorkflowReadOnlyBoundary` 通过，拒绝写意图及失败重放均无审批或 Issue 写尝试。 |
| 真实库与角色 | 向量预检 2/2。`TestIntegrationApprovals` 的 11 组和 `TestIntegrationRunApproval/authorization` 各 3/3。结合[角色矩阵](../../internal/auth/authorization_test.go#L11)，Viewer 不能申请，Developer 不可决定，Maintainer/Admin 有决定入口仍须本人受指派。无关管理员、跨团队、自审、错摘要及降级后的越权决定均被拒绝。 |
| [手工审批真实进程](../../cmd/server/approvals_integration_test.go#L110) | `TestApprovalDebugFlow` 3/3。无模型重启后指定人可同意，重复同意不再生效，反向决定冲突，另一单可拒绝。创建 6 次、详情、同意、拒绝和最终核对各 3 次，共 18 个探针检查点的 Issue 写尝试增量均为 0；会话、消息、Run、工具记录前后不变。长团队 ID 的 8 种组合及认证、业务授权进程测试各 1/1。 |

**边界与待补项**：真实登录由自动化账号完成，不代替 Owner 决定；未调用真实模型。第 8 步补真实进程下 `need_input` 同键重放不再草拟、同团队指定 Admin 完成决定的正例。模型伪造身份、目标及版本目前主要由参数解析器覆盖，补有效 `propose_issue` 夹带这些字段及 `approved` 的反例，断言不能挂单或写入。

每组带库测试后，额外 schema、其他同库连接及 `public` 关系均为 0，`public.vector` 保持 `0.8.7`。测试临时目录无剩余条目，临时实例已停止并删除。第 3 步已完成，等待 Owner 确认后进入第 4 步。

### 第 4 步：等待审批、无模型重启与结果重放

仅更新本文。`main@6ed883f`，沿用第 7.1 节变量和第 2 步的隔离方式，新建仅监听本机回环的 PostgreSQL `17.12` 实例，使用专用库和非超级用户。重跑第 2 步的 `-json` 向量预检，两项均 PASS，退出 0。随后单独执行：

```bash
: "${DATABASE_TEST_URL:?须先通过本机专用库预检}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./cmd/server \
  -run '^TestApprovalResumeDebugFlow$' -count=3 -timeout=20m
```

[TestApprovalResumeDebugFlow](../../cmd/server/approval_resume_integration_test.go#L112) 3/3 PASS，退出 0，无 Skip、失败或竞争报告。每轮同一隔离 schema 内启动 3 次真实 API，两个测试账号重新登录。下表是**每轮全场景累计值**，包括主申请和拒绝、过期、执行回滚三笔独立申请。INSERT 计数已扣除[零行校准](../../cmd/server/approval_resume_integration_test.go#L132)，不等于已提交行数。

| 检查点 | HTTP Fake 草拟 | Issue INSERT 尝试 | 已提交 Issue / 助手 / 工具 |
| --- | ---: | ---: | --- |
| [8 个同键请求](../../cmd/server/approval_resume_integration_test.go#L17)指向同一 Run，仅一次 `202 created=true`，一张待审单、一条用户消息 | 1 | 0 | 0 / 0 / 0 |
| 审批人读申请人 Run 返回 `404`；同键重放、同文案手工单获批后，主申请仍为 `waiting_approval` | 1 | 0 | 0 / 0 / 0 |
| 另三笔申请挂单后停止首进程；[无模型重启](../../cmd/server/approval_resume_integration_test.go#L205)后同键 POST 返回 `503 MODEL_NOT_CONFIGURED`，跨团队决定被拒，另两单分别拒绝、过期 | 4 | 0 | 0 / 0 / 0 |
| [指定人同意主申请](../../cmd/server/approval_resume_integration_test.go#L219)后申请人查得 `succeeded` 和原提案编号。重复同意 `changed=false`，反向决定 `409` | 4 | 1 | 1 / 1 / 1 |
| [另一单注入工具记录写入失败](../../cmd/server/approval_resume_integration_test.go#L243)，返回 `500 APPROVAL_EXECUTION_UNCONFIRMED`，该单 B 的新增数据全部回滚 | 4 | 2 | 1 / 1 / 1 |
| [恢复模型配置再启动](../../cmd/server/approval_resume_integration_test.go#L258)，主申请 GET 和同键重放去除本次 `request_id` 后与原结果一致。故障单再次同意未生效，仍为 `pending_verification`；申请人降为 Viewer 后仅可读本人 Run，不能重放或读完整审批 | 4 | 2 | 1 / 1 / 1 |

**结果与限制**：主申请首次决定 `changed=true`，审批响应不含 Issue 编号。申请人详情保留原编号、固定回执、草拟用量和唯一工具记录。第二次启动未配置 MCP，只证明恢复不依赖它；`ErrIssueNotSeed` 不是实际外发验证。`ageWorkflowApproval` 仅用于另一单的旧过期回归，不作为合法跨期证据。未调用真实模型，自动化账号不替代 Owner 决定。

**留到第 8 步**：当前申请人为 [bootstrap Admin](../../internal/store/identity_bootstrap.go#L85)，指定人为 Maintainer。第 3.1 节的新用例需显式设置 Developer，核对草拟请求内容、等待前后列表和绑定期限、无模型新键请求、等待中追加消息后的序号、获批字段与实际落库行、原申请的 C 和六表快照，再用同一编号做 MCP/Agent 外发验证。不能借用其他测试的结果填补这些观察点。

两组测试后，额外 schema、其他同库连接及 `public` 关系均为 0，`public.vector` 仍为 `0.8.7`。测试临时目录无剩余条目，临时实例已停止并删除。第 4 步已完成，等待 Owner 确认后进入第 5 步。

### 第 5 步：同键、竞争决定与一次性执行

仅更新本文，`main@6ed883f`。沿用第 7.1 节变量和第 2 步的隔离方式。首个临时实例先用 SQL 核实 `public.vector 0.8.7`，执行下方带库第一组及同参数的 `-run '^TestIntegrationIssueReconciliation$'`，均退出 0。该实例未先跑两项向量测试，因此以新实例按顺序预检后的定向复跑为准，不提前计入第 6 步验收。

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^Test(RunApprovalBinding|ApprovalBindingAndIntegrity|ApprovalVersionAndInsertErrors|CreateIssueRequestValidation|IssueReconciliationEvidence)$' \
  -count=3 -v -timeout=10m

# 新实例先执行第 2 步的两项 -json 向量预检，再串行执行以下两组。
: "${DATABASE_TEST_URL:?须先通过本机专用库预检}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store \
  -run '^TestIntegration(CreateIssue|Approvals|RunApproval|StartRunConcurrentSameKey|TeamMemberLockBudgetAndCoordination|ListRunsStatesOrderAndReadOnly)$' \
  -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store \
  -run '^TestIntegrationIssueReconciliation$/^(ineligible|other_outcomes)$' -count=3 -timeout=20m
```

向量预检 2/2 PASS；无库 5 项、带库第一组 6 项及第二组 2 个子场景各 3/3 PASS。命令均退出 0，无失败、Skip 或数据竞争报告。以下计数按单轮、单场景记录。

| 场景 | 实测结果 |
| --- | --- |
| [同键](../../internal/store/runs_integration_test.go#L244)与[挂单](../../internal/store/run_approval_integration_test.go#L170) | 普通 Run 20 路同键只落一条消息和一个 Run。写流程 8 路同键仅一次新建，重复挂单不再发号。普通命中和直接调用冲突重查两条路径均复用原请求，改问题、会话、模式或候选均冲突。 |
| [决定竞争](../../internal/store/run_approval_integration_test.go#L272) | 8 路同意、4 同意加 4 拒绝均只有一次 `changed=true`；混合组恰有 4 次反向冲突，重放不交付引用。混合组未输出胜者，不能断言两种胜者都出现过。独立[拒绝用例](../../internal/store/run_approval_integration_test.go#L447)验证取消且无引用。 |
| [一次性引用](../../internal/store/approval_resume.go#L21) | 全同意组中原引用与浅副本共享消费标记，8 路执行仅一次成功，另 7 次为 `ErrApprovalResumeConsumed`。只创建 1 条 Issue、1 条工具记录，等待中追加消息后助手序号为 3。[提交回滚及三种写入故障](../../internal/store/run_approval_tx_integration_test.go#L37)均未恢复引用，快照不变。 |
| [撤权与占用](../../internal/store/run_approval_locks_integration_test.go#L103) | 挂单前禁用审批人，审批单为 0。审批人降级后，A 等锁结束拒绝同意，Run 仍等待；B 等锁后发现降级或目标被占，保留 `approved`，以 `ISSUE_EXECUTION_PRECONDITION_FAILED` 收尾，INSERT 尝试为 0。已有同操作时返回证据冲突，不补写成功。 |
| [手工单版本停用与目标变化](../../internal/store/approval_tx_integration_test.go#L18) | 向决定事务注入可执行版本 2，原 v1 首次同意失败，仍可查看、重放和拒绝，旧同意不变。编号或操作被占也阻止首次同意但不阻止拒绝。损坏的 Workflow 版本被绑定校验拒绝，不等同于合法旧版本停用。 |

**跨期证据分两类**：

- 首次写入即绑定合法时间：[手工单](../../internal/store/approval_tx_integration_test.go#L256)到期前已排队，数据库时钟到期后放锁，决定失败，仍未决定。[历史 Workflow 单](../../internal/store/run_reconciliation_integration_test.go#L42)真实等到期限后，未决定单只读派生 `APPROVAL_EXPIRED`，不可核对；已批准单由 B 记录过期失败，核对不改写。[三条草拟](../../internal/store/run_approval_locks_integration_test.go#L399)到期后列表批量复核，派生 `ISSUE_DRAFT_TIMEOUT`，迟到挂单失败，快照不变。[边界单测](../../internal/store/run_approval_test.go#L58)覆盖到期前后各 1 微秒及精确相等，已批准不会自动过期。
- 仅作旧回归：[nearApprovalDeadline](../../internal/store/run_approval_locks_integration_test.go#L19)停用触发器并改写既有时间和摘要。`B_expired` 等锁跨期后 0 次 INSERT，`insert_expired` 发出 1 次条件 INSERT 但落 0 行。`snapshot/execution` 在 B 提交前只读到待核对，重放等锁后读到成功；`snapshot/inflight` 的详情和列表等 A 提交后读到待核对，未误报过期。这四项不计作合法临期夹具的证明。

**第 8 步待补**：用首次绑定合法时间的单据复核上述四项及详情、列表、重放的一致性；明确覆盖两种竞争胜者、Workflow 首次同意前的目标占用和版本停用、旧 Token 下双方在不同时间点撤权。当前[执行事务](../../internal/store/approval_execute.go#L105)使用固定版本，未实测 A 与 B 间版本切换，不用损坏绑定替代。涉及生产契约调整时先停等确认。

本步未启动业务进程、未调用真实模型、未进行人工决定。两个回环 PostgreSQL `17.12` 实例各组结束后额外 schema、其他同库连接及 `public` 关系均为 0，`public.vector` 保持 `0.8.7`；复跑测试临时目录无残留。两实例均已停止并删除。第 5 步结束，等待 Owner 确认后进入第 6 步。

### 第 6 步：断连、回滚与核对是否重复写入

仅更新本文，`main@6ed883f`。沿用第 7.1 节变量，按第 2 步新建回环 PostgreSQL `17.12` 专用库，使用非超级用户。两项向量预检各 1/1。无库命令先用 `-v`，因显示截断再改用 `-json` 逐项统计，6 项各 3/3。带库按包串行，事务组 19 个子场景、核对组 11 个一级子场景、丢确认 3 个子场景、真实进程用例均各 3/3。各命令退出 0，无失败、Skip 或数据竞争报告。

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -json -race ./internal/agent ./internal/store ./internal/httpapi ./cmd/server \
  -run '^Test(ApprovalResumeGraph|IssueReconciliationEvidence|ApprovalHTTPFailures|IssueRunHTTPBoundary|ReconcileIssueRunHTTP|WriteReliabilityResponseLossProbe)$' \
  -count=3 -timeout=10m

# 先执行第 2 步的 -json 向量预检。
: "${DATABASE_TEST_URL:?须先通过本机专用库预检}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store \
  -run '^TestIntegrationRunApproval$/^transactions$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./internal/store \
  -run '^TestIntegrationIssue(WriteLostCommitResponse|Reconciliation)$' -count=3 -timeout=20m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./cmd/server \
  -run '^TestWriteReliabilityDebugFlow$' -count=3 -timeout=20m
```

**真实提交与明确回滚**：[故障连接](../../internal/store/documents_integration_test.go#L334)读到 PostgreSQL 的 `CommandComplete(COMMIT)`，消费到 `ReadyForQuery` 后向驱动返回 EOF。[三笔独立故障](../../internal/store/run_reconciliation_integration_test.go#L626)均用正常连接复查；HTTP 错误映射与图调用次数另由 Fake 验证，不声称同一 HTTP 请求经历了数据库断连。

| 注入位置 | 观察结果 |
| --- | --- |
| 开始或挂单 | [事务测试](../../internal/store/run_approval_tx_integration_test.go#L38)确认提交后分别可查 `running`、`waiting_approval`，未交付暂定值。[HTTP Fake](../../internal/httpapi/issue_runs_test.go#L157)返回 `RUN_COMMIT_UNKNOWN`，草拟分别 0、1 次，未补挂或追加失败。 |
| A：批准 | 丢确认返回 `ErrApprovalCommitUnknown`，不交付引用。原单已批准，重复同意不再发引用。到期前 C 保持 `pending_verification`，到期后才关闭，Issue 为 0。明确回滚则仍等待审批。[图测试](../../internal/agent/approval_resume_test.go#L41)中 A 未知或 A 后取消均未调用 B。 |
| B：执行 | 丢确认不交付暂定结果，独立连接查到 `succeeded`，原目标、助手消息、工具记录各一条，C `changed=false`。明确回滚、消息或工具写入失败均不留下部分结果，原批准保留，引用不能再用。 |
| C：核对 | 丢确认返回 `ErrRunCommitUnknown`，未报告 `changed=true`。原 Run 已为 `failed/ISSUE_WRITE_NOT_COMMITTED`，再次核对不变。[更新零行或提交明确失败](../../internal/store/run_reconciliation_integration_test.go#L415)均未交付暂定结论。 |

**锁竞争**：[B](../../internal/store/approval_execute.go#L50) 和 [C](../../internal/store/run_reconciliation.go#L94) 均先锁团队，再锁所需账号、成员、Run 和审批；B 另锁会话。用数据库阻塞关系与数据库时钟确认等待，锁后重新读证据。[锁测试](../../internal/store/run_reconciliation_integration_test.go#L453)中撤权先提交则 C 拒绝；C 先锁成员则撤权等到只读核对结束。团队、成员或证据查询局部超时均不交付结果。

| [竞争用例](../../internal/store/run_reconciliation_integration_test.go#L509) | 先持锁者与等待者 | 放锁后的结果 |
| --- | --- | --- |
| `execution_commit` | B 已插入，C 排队，B 跨期提交 | C 读到成功，不改写，1 条 Issue。 |
| `execution_rollback` | B 已插入，C 排队，B 跨期回滚 | C 确认未提交，首次关闭，0 条 Issue。 |
| `verify_live` | C 未到期先锁，B 排队 | C 只读回滚释放锁，B 首次执行成功，1 次 INSERT。 |
| `verify_expired` | C 到期后先锁，B 排队 | C 提交关闭，B 返回 `ErrApprovalResumeState`，0 次 INSERT。 |
| `two_closers` | 两个 C 都在团队表锁后排队，持锁事务回滚 | 仅一个 C 提交变更，另一个读到相同终态；再次核对不刷新时间。 |

**真实进程**：[每轮四次 API 启动](../../cmd/server/write_reliability_integration_test.go#L495)，两个账号重新登录。下表按三笔独立申请分列增量。[探针](../../cmd/server/write_reliability_integration_test.go#L221)以零行 INSERT 校准，语句级序列不随回滚撤销。每轮累计 HTTP Fake 草拟 2 次，回环 MCP 观察器请求增量 0，目标 INSERT 尝试 3 次，最终 Issue、助手、工具各 1 条。

| 申请 | 草拟 / INSERT / 提交 Issue | 核对结论 |
| --- | --- | --- |
| [审批成功响应丢失](../../cmd/server/write_reliability_integration_test.go#L21) | 1 / 1 / 1 | 转发器读完首次批准的 `200 changed=true`，客户端收到 EOF。GET 原 Run 成功，重启、重复同意、核对和恢复模型后的同键重放均无新增写入。 |
| 另单工具记录写入失败 | 1 / 1 / 0 | `500 APPROVAL_EXECUTION_UNCONFIRMED`，B 回滚。未到期无结果仍为 `pending_verification`，C 不改变状态。 |
| 合法临期历史单，同样回滚 | 不适用 / 1 / 0 | 等数据库到期后 C 首次 `changed=true`，仅允许原 Run 的五列变化，核实失败码、`reconciliation/verify` 和完成时间，审批仍为 `approved`。重启后 C `changed=false`。 |

**异常与超时**：另在隔离库破坏成功单的工具结果，C 返回 `500 INTERNAL_ERROR`，六表快照和尝试数不变。[Store 反例](../../internal/store/run_reconciliation_integration_test.go#L355)拒绝孤立目标、来源、绑定、消息和工具错配。[真实进程锁探针](../../cmd/server/write_reliability_integration_test.go#L431)分别阻塞认证与核对，局部预算先耗尽为 `500 INTERNAL_ERROR`，整请求先到期为 `504 REQUEST_TIMEOUT`。`cleanup_deadline` 丢弃回滚期间超时的只读结论；[HTTP 测试](../../internal/httpapi/run_reconciliation_test.go#L68)覆盖 `auth_timeout`、`cancellation`、`late_result`、`slow_body`：客户端取消不再写响应，提交未知优先于请求超时，迟到的只读结果丢弃，明确已提交的变更保留。

**Store 独立计数**：按第 7.3 节逐场景执行，`-v` 换为 `-json`，分别解析 `atomic` 覆盖文件的三个首块；每项命中 1/1，退出 0，无 Skip。列顺序为 [executeApprovalTx](../../internal/store/approval_execute.go#L50)、[createIssueTx](../../internal/store/issue_creation.go#L119)、[ReconcileIssueRun](../../internal/store/run_reconciliation.go#L25)，不是进程内部次数。

| 场景 | 三个入口实测次数 | SQL 与结果 |
| --- | --- | --- |
| `first_success` | `(1, 1, 2)` | 首次核对不阻止合法执行，1 次 INSERT；成功后再核对不写。 |
| `reconcile_only` | `(0, 0, 2)` | 到期收尾和重复核对均未进入执行，0 次 INSERT。 |
| `late_execution` | `(1, 0, 2)` | C 已关闭，迟到的原引用进入 B，但在调用创建函数前被拒绝，0 次 INSERT。 |

**边界与第 8 步待补**：[现有协议探针](../../internal/store/run_approval_tx_integration_test.go#L17)用布尔值记录成功帧，能确认命中，不能精确计次；[提交次数断言](../../internal/store/run_reconciliation_test.go#L112)使用替身。补真实目标 COMMIT 发送与成功帧各一次的断言。A 明确提交后进程退出、C 的 HTTP 成功响应丢失未单独注入，不能以图取消或审批 HTTP 断连代替。未调用真实模型，未进行人工决定。

每组带库命令结束后，额外 schema、其他同库连接和 `public` 关系均为 0，扩展仍为 `0.8.7`。测试临时目录无剩余条目，已停库并删除本次实例及覆盖文件。第 6 步结束，等待 Owner 确认后进入第 7 步。

### 第 7 步：只读链路、MCP 恢复与脱敏

仅更新本文，`main@6ed883f`。沿用第 7.1 节变量，按第 2 步新建仅监听回环地址的 PostgreSQL `17.12`，使用专用库和非超级用户。无库定向 10 包 23 个顶层测试各 3/3；第 2 步 `-json` 向量预检 2/2 后，带库进程组 11 项各 1/1。全部命令退出 0，无失败、Skip 或数据竞争报告。`-list` 仅盘点入口，不计作测试通过。

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -json -race ./internal/issue ./internal/agent ./internal/httpapi \
  ./internal/mcpclient ./internal/mcpserver ./internal/auth ./internal/config ./internal/store ./cmd/server ./cmd/mcp-server \
  -run '^Test(ReaderRejectsCreatedBeforeApproval|ReaderApprovalAndFailures|ReaderBudgetCoversQueryAndApproval|ReaderParentCancellationAndConstruction|WorkflowDebugFlow|WorkflowConcurrentIsolation|RunDocumentsAndAutoConcurrentIsolation|MCPDispatcherCatalog|MCPAgentDebugFlow|MCPNoRetryAfterCall|MCPSelectedWireCatalog|MCPProtocolErrorsDoNotEchoInputs|SafeProtocolResponsePreservesResultsAndBoundsErrors|MCPResearchEvidence|RestartLogAssertions|MCPProcessLogLimit|TokenRestartEncodingAndRedaction|MCPConfigDoesNotExposeSecret|ConfigRedaction|UserCredentialsAreRedacted|RunApprovalBinding|ApprovalBindingAndIntegrity|IssueReconciliationEvidence)$' \
  -count=3 -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./cmd/server -list '^Test(Approval.*|.*Manual.*|WriteReliability.*|.*CreatedIssue.*)$'

: "${DATABASE_TEST_URL:?须先通过本机专用库预检}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -json -race -p 1 ./cmd/server ./cmd/mcp-server \
  -run '^Test(Integration(AuthenticationLifecycle|BusinessAuthorization|IssueLifecycle|QueryAfterRestart|DocumentAnswerAfterRestart)|TeamMembershipManagementDebugFlow|WorkflowReadOnlyBoundary|MCP(ResearchDebugFlow|RecoveryDebugFlow|ProcessLifecycle|ProcessRestartAtSameAddress))$' \
  -count=1 -timeout=20m
```

| 检查点 | 实际证据与边界 |
| --- | --- |
| 新建行与种子 | [Store](../../internal/store/issues.go#L172) 对 `created` 返回 `ErrIssueNotSeed`。[Reader](../../internal/issue/reader.go#L79) 在哈希和白名单前拒绝外发。[Fake 测试](../../internal/issue/reader_test.go#L25)返回 `ErrModelAccessNotApproved`、空结果，白名单调用 0 次。真实库[种子导入](../../cmd/server/issue_integration_test.go#L147)首次新增 50 条，重导跳过 50 条且快照不变。两者不能替代同一新建行经 MCP 和 Agent 的实测。 |
| 图和只读对照 | [实际编译图](../../internal/agent/workflow_test.go#L46)的 `auto`、`documents`、`need_input`、`approval_required` 节点顺序和调用次数符合预期。[双表探针](../../cmd/server/mcp_research_integration_test.go#L99)零行更新校准 `(0,0) → (1,0) → (1,1)`；`auto`、成功重放、另一团队、`documents`、拒绝写意图、失败重放的审批和 Issue 写尝试增量均为 `(0,0)`，双表快照不变。 |
| 联查与拒答 | [双进程联查](../../cmd/server/mcp_research_integration_test.go#L321)每次 `auto` 对话 5 次，依次调用文档和 Issue 各一次，逐轮核实两团队各自输入。`documents` 单次检索，核实引用、[无结果与证据不足](../../cmd/server/document_answer_integration_test.go#L171)。非法证据在回答前失败；未获准种子作为第二个工具时返回 `403`，未继续调用模型。成功及失败重放均未新增外部调用。 |
| 权限与路由 | 认证、成员管理、[业务归属](../../cmd/server/business_authorization_integration_test.go#L15)与查询重启通过。[真实 SDK](../../cmd/mcp-server/main_integration_test.go#L255)目录仅文档、Issue、Git、日志四项，获准种子可读，另一团队无记录时 `found=false`，降级或内容变更后拒绝。[Agent 本地时间、Git、日志](../../cmd/server/mcp_research_integration_test.go#L389)在 MCP 停止后仍可用，未向 MCP 发请求。 |
| 同址重启与中断 | [恢复测试](../../cmd/server/mcp_recovery_integration_test.go#L214)分别停服和在检索中终止 MCP，失败 Run 没有回答或成功工具快照；在途分支未重发工具调用。保持 API、登录和会话不变，原地址重启 MCP 后新请求成功，旧结果查询和重放不变。此场景未安装双表写探针，不能借用另一用例的零次计数。 |
| 脱敏 | [日志反例](../../cmd/server/main_integration_test.go#L645)、[采集上限](../../cmd/mcp-server/main_integration_test.go#L49)、协议错误不回显、凭据及 Run 格式化测试通过。[双进程日志检查](../../cmd/server/mcp_research_integration_test.go#L545)未检测到超限或预设敏感标记。现有标记不含尚未串联的新建行正文。 |

**入口核实**：`-list` 仅命中 3 个审批测试和 2 个写可靠性测试。未找到 `TestApprovalResumeCreatedIssueBoundary`。现有[恢复流程](../../cmd/server/approval_resume_integration_test.go#L227)自动提交决定并在 Store 检查新建来源；[手工单测试](../../cmd/server/approvals_integration_test.go#L212)也自动提交。README 描述了 HTTP 操作，但没有按第 8 节准备隔离服务并等待 Owner 独立操作的入口。

**第 7 步结束时列出的第 8 步清单**：

1. 按第 3.1 节补同一申请的真实登录、等待、无模型重启、追加消息、决定、落库、核对和重放。明确 Developer 与 Maintainer 角色，逐项对照提案、期限、消息序号、计量、六表快照及写尝试。
2. 用原申请实际新行和获准种子配置精确白名单，经 SDK 与 Agent 新会话分别核实种子成功、新建行拒绝、其他团队查无。检查模型后续调用、错误体、工具快照和日志；分开统计读 Run 与原写入。补 MCP 恢复窗口的双表对照及计数、快照和脱敏比较器反例。
3. 补第 3、5 步列出的澄清重放、模型伪造字段、指定 Admin、两种竞争胜者、旧 Token 撤权、目标与版本前提、合法临期和锁后重读。不能用损坏绑定代替版本切换；如需改变生产契约先停等确认。
4. 补第 6 步的目标 COMMIT 发送与成功帧精确计数、A 提交后进程退出及 C 成功响应丢失，分开验证不再执行 B。
5. 补显式启用、有界等待的本机人工准备入口和 README 最短复演说明，不自动批准。按第 7 节在同一版本完成定向、全量、静态检查及八维度自检；人工决定和正式审查分别记录。

本步未调用真实模型，对话和 Embedding 使用 HTTP Fake，Git 使用临时合成仓库。两组带库命令后额外 schema、其他同库连接及 `public` 关系均为 0，`public.vector` 保持 `0.8.7`。测试临时目录无剩余条目，临时实例已停止并删除。未做人工复演或整周验收。第 7 步结束，等待 Owner 确认后进入第 8 步。

### 第 8 步：补齐跨进程证据与实施自检

范围为 `main@6ed883f` 工作树中的测试、README 和本方案。未更改生产 API、模型、依赖或迁移。第 1 至 7 步的缺口清单是当时的盘点，当前证据如下。

| 实测窗口 | 证据与结论 |
| --- | --- |
| 同一申请 | [Developer 发起、Maintainer 决定](../../cmd/server/approval_resume_boundary_integration_test.go#L32)。首次 `202`；只接受固定指令和本次问题。比对原请求、待审摘要、24 小时绑定及同文案手工单。无模型重启后 GET 正常，新键和原键 POST 均为 503；在原会话追加消息后首次同意，原消息、追加消息、回执的序号依次为 1、2、3。核对实际创建者、决定人、原文、操作、编号和最小工具记录。 |
| 执行与重放 | 等待、同意后、重启重放后的累计「草拟、目标 INSERT 尝试、已提交目标」分别为 `(1,0,0)`、`(1,1,1)`、`(1,1,1)`。同向重复 `changed=false`，反向 `409 APPROVAL_ALREADY_DECIDED`，核对和同键重放不改六表。首进程回环 MCP 请求增量 0；无模型恢复未启动 MCP，不将其列作实测 0。 |
| 写后读取 | [两种入口](../../cmd/server/approval_resume_boundary_integration_test.go#L229)使用同一实际新行和种子的精确白名单。SDK 及 Agent 各自得到种子成功、新建行拒绝、另一团队查无。Agent 三轮各一次工具请求，对话调用分别 4、2、4 次。拒绝返回 `403 MODEL_ACCESS_NOT_APPROVED`，无后续回答、助手消息或工具快照；模型请求和日志未见合成正文。原写会话逐行不变，读 Run 单列统计。[MCP 恢复](../../cmd/server/mcp_recovery_integration_test.go#L213)的停服、在途终止两分支也均未写审批或 Issue。 |
| 输入与权限 | [真实登录](../../cmd/server/approval_boundary_roles_integration_test.go#L10)下 `need_input` 为 201，重放不再草拟。合法提案夹带批准、双方身份、目标或版本共六种，均 `502 AGENT_FAILED`。草拟响应前分别降级双方；A 前用原 Token 对双方分别降级、移除、禁用，读写资格随成员状态变化。恢复后指定 Admin 首次批准成功。 |
| 决定、撤权、跨期 | [目标占用与停用 v1](../../internal/store/run_approval_integration_test.go#L31)阻止首次同意，仍可拒绝；[两种首个决定](../../internal/store/run_approval_integration_test.go#L65)均让反向请求排队且只返回冲突。A 后 B 前审批人降级见[前提失败](../../internal/store/run_reconciliation_integration_test.go#L341)；B 等锁时双方降级、移除及禁用见[锁测试](../../internal/store/run_approval_locks_integration_test.go#L103)，均保留已批准且零 INSERT。合法历史单复核 `B_expired`、`insert_expired`、`execution`、`inflight` 及 `waiting`；[过期重放](../../internal/store/run_approval_locks_integration_test.go#L288)与详情列表一致，未改六表。 |
| 故障注入 | [协议计数](../../internal/store/documents_integration_test.go#L334)在 `approval`、`execution`、`reconciliation` 各自只发出一个完整 COMMIT、观察一次成功帧，驱动未获确认。[API 中断](../../cmd/server/write_reliability_integration_test.go#L377)以原会话锁阻塞 B，独立语句看见 A 已提交后终止并回收 API，重启后保持待核对，未尝试 INSERT。此时 B 已进入锁等待，不声称未进入 B。另单正常收到 C 首次变更及[转发器丢弃首次 C 响应](../../cmd/server/write_reliability_integration_test.go#L579)分开验证；后者先 GET 原 Run，再核对 `changed=false`，没有重试 B。 |
| 反例 | [计数器](../../internal/store/documents_integration_test.go#L343)拒绝缺失和多次发送或确认；[快照](../../cmd/server/approval_resume_boundary_integration_test.go#L151)在独立回滚事务中检出换目标、改正文和删工具记录。[逐轮证据](../../cmd/server/mcp_research_evidence_test.go#L217)拒绝跨团队、缺失、重复及错序输入；[脱敏反例](../../cmd/server/main_integration_test.go#L645)与申请、决定各一条结束日志检查通过。 |

**排查和重跑**：以下为补测试期间的失败，均未调整生产代码或跳过原有测试。

- 新建行读取前两次定向退出 1：实际 403 和错误码符合预期，通用错误助手没有该文案，改为逐字段断言完整错误响应；随后与恢复、写可靠性合跑退出 0。
- 首次 Store 子集退出 1：`approved_first` 误要求未提交的事务体返回引用。[实际签发点](../../internal/store/approval_decisions.go#L72)在外层确认提交之后；修正为未提交时引用必须为空，两种胜者均重跑三次。
- 权限和中断首次合跑编译退出 1：测试类型名误用 `store.Role`，修正为 `store.MembershipRole` 后退出 0。以上各次临时库均已停止并清理。

**验证口径**：复用第 2 步已授权的本机一次性 PostgreSQL 17.12，随机回环端口、普通测试角色、`public.vector 0.8.7`。每次带库运行前两项向量预检均通过。仅向测试子进程注入专用库；对话和 Embedding 使用 HTTP Fake，Git 使用临时合成仓库。Go 1.25.1 darwin/arm64，Git 2.39.5。第 7 节测试用 `-json` 代替 `-v`，带库 race 统一加 `-p 1`；独立核对包退出码、用例命中及 Skip。计数取自各自场景的 `atomic` 首块，不把 Store 次数套用到进程内。

| 第 7 节检查 | 结果 |
| --- | --- |
| 7.1 测试枚举、无库定向 race | 退出 0；22 个顶层测试各 3 次，无跳过。另跑 `Test(CommitProbeCounts\|MCPResearchEvidence\|RestartLogAssertions\|RestartDSNGuard)` 三轮 race，退出 0。 |
| 7.2 Store、原审批与可靠性、旧链路 | 退出 0；Store 19 项各 3 次，原进程 3 项各 3 次，旧链路 11 项各 1 次，均无跳过。 |
| 7.3 `executeApprovalTx / createIssueTx / ReconcileIssueRun` | 三次退出 0；`first_success=(1,1,2)`，`reconcile_only=(0,0,2)`，`late_execution=(1,0,2)`。 |
| 7.4 新增三项进程定向 | 退出 0；`ApprovalResumeCreatedIssueBoundary`、`ApprovalBoundaryRoles`、`ApprovalBoundaryExit` 各 3 次，无跳过。 |
| 7.4 无库普通、race | 两次退出 0，各 668 个顶层通过事件。各 265 个 skip 事件中 3 个为无测试包，262 个为测试或子测试（数据库、向量、外部环境或人工条件不满足）；部分父用例有子项跳过，不能据此判定带库路径通过。 |
| 7.4 带库普通、race | 两次退出 0，各 845 个顶层测试通过，0 个失败；各 11 个 skip 事件为下列 8 个测试和 3 个无测试包。未报告数据竞争。 |
| 7.4 静态检查 | `vet -mod=readonly ./...`、`build -mod=readonly ./...`、`mod verify` 均退出 0；`gofmt -l cmd internal` 无输出。周基线至 HEAD、阶段基线至 HEAD、暂存和工作树的 `git diff --check` 均退出 0。另查未跟踪文件、文档链接和 Bash 语法。 |

带库两轮跳过的用例完全一致，均不计为通过：

- 外部模型与质量材料：`TestRealDocumentImportAcceptance`、`TestRealDocumentSearchAcceptance`、`TestRealDocumentAnswerQuality`、`TestDocumentQualityReviewArtifacts`、`TestRealDocumentAnswerAcceptance`、`TestRealAgentDocumentSearchAcceptance`。
- 外部项目及人工操作：`TestRealProjectGitReadOnly`、`TestApprovalManualRehearsal`。
- `go list` 核实 `cmd/agent-smoke`、`cmd/llm-smoke`、`internal/testutil` 无测试文件，不是三项测试。

各组通过后的测试临时目录无残留；数据库复查额外 schema、其他同库连接、`public` 关系均为 0，`public.vector` 保持 `0.8.7`。临时实例已停止，数据目录与计数文件已清理。未读取开发库配置，未运行真实供应商或外部项目测试。全量启动后只补了两处测试注释和文档，未改可执行逻辑；补注释后重新执行了定向反例、格式、vet 及构建检查。

**八维度自检**（仅本步改动，不替代整周独立审查）：

| 维度 | 结论和证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过。格式检查无输出，长流程按[申请、重启、决定及读取](../../cmd/server/approval_resume_boundary_integration_test.go#L32)添加中文注释。 | 保留按场景划分的测试文件。 |
| 逻辑正确性 | 通过。[独立落库核验](../../cmd/server/approval_resume_boundary_integration_test.go#L202)、两种决定胜者及三组独立计数均符合预期。 | 继续分开核实批准事实和创建结果。 |
| 异常处理 | 通过。[提交确认丢失](../../internal/store/run_reconciliation_integration_test.go#L666)、进程退出与 HTTP 丢响应各有命中证据，核对不补写。 | 保留三类独立注入，不合并为单一断连断言。 |
| 性能问题 | 通过。无生产改动；[人工等待](../../cmd/server/approval_manual_integration_test.go#L105)有总预算并按偏移消费日志，[模型输入](../../cmd/server/issue_integration_test.go#L47)限制每次 1 MiB。 | 继续限制等待与采集量；本轮非性能压测。 |
| 并发安全 | 通过。两轮全量 race 无报告；[锁屏障](../../internal/store/run_approval_locks_integration_test.go#L49)观测阻塞与数据库时钟，故障池原子计数。 | 保留真实阻塞条件，避免固定睡眠。 |
| 安全性 | 通过。[旧 Token](../../cmd/server/approval_boundary_roles_integration_test.go#L88)、[写后读取](../../cmd/server/approval_resume_boundary_integration_test.go#L321)、日志及白名单反例通过。 | 人工复演仍限本机合成账号，不复用生产凭据。 |
| 可维护性 | 通过。复用[进程管理](../../cmd/server/main_integration_test.go#L447)、[响应断连夹具](../../cmd/server/write_reliability_integration_test.go#L39)和原历史单，未增加生产探针。 | 固定指令变更时同步审查测试指纹。 |
| 可测试性 | 通过。计数、六表快照、模型证据和日志均有反例；定向无跳过，全量已逐项分列。 | 人工入口默认跳过，另由 Owner 独立实操。 |

**限制和下一步**：未发现本步必须修改的问题。首次同意前版本不可用由决定事务参数模拟，B 仍使用[固定执行版本](../../internal/store/approval_execute.go#L105)，没有在 A 与 B 间热切版本；未以损坏绑定代替。实测只覆盖所列本机版本和故障窗口，不外推到其他环境。人工入口只完成实现与默认跳过检查，未启用，未替 Owner 提交任何决定。正式总体审查、人工复演、理解核对和 Owner 确认均待安排；不更新周状态，不自动提交或推进下一周。
