# 第六周第五阶段：写操作可靠性与结果核对

- 2026-12-15 初稿，按 `main@47b9a2e` 修订。前四阶段已提交：写入契约 `5a3688e`、人工审批 `362370f`、Eino 编排 `2154006`、审批暂停与恢复 `47b9a2e`。**第 5/6 阶段：6 步实施已完成，整改后通过[独立复审](../code_review/week6-stage5-write-reliability.md#独立复审)。**
- 依据：[总体计划第 6 周](agent-v2-mainline-first-17-weeks.md)、[第一阶段写入契约](week6-stage1-create-issue.md)、[第二阶段人工审批](week6-stage2-approvals.md)、[第三阶段编排](week6-stage3-eino-workflow.md)、[第四阶段方案](week6-stage4-approval-resume.md)及[复审记录](../code_review/week6-stage4-approval-resume.md)、[协作约定](../../AGENTS.md)。
- 本次只调整第五阶段。新增一份迁移 `0013` 解决第四阶段约束与新失败码的冲突；不改历史迁移。后续[第六阶段整周验收](week6-stage6-acceptance.md)开始前须将升级目标从 `0012` 对齐到 `0013`，不能用第四阶段验收代替本阶段验证。

## 1. 目标与非目标

唯一增量：`create_issue` 获批后发生断连、进程退出或提交确认丢失，申请人能够**核对原操作的最终结果，而不再执行一次写工具**。能证明已提交就取回原结果，能证明未提交且不会再执行才结束该 Run，证据不够时保持待核对。

### 第五阶段方案决策

| 决策 | 建议和代价 |
| --- | --- |
| 谁能核对 | 新增 `POST /runs/{run_id}/reconcile`，仅本人且当前仍具备申请资格。它只核对一个 Run，最多更新这一个 Run 的失败终态。GET、审批决定和同键重放不承担这个写动作。 |
| 何时能判定未提交 | 沿用原审批的 `expires_at`，即审批单创建后 24 小时，不从批准时重新计时。到期前查无目标保持 `pending_verification`。到期后仍须显式核对，在相同写锁下满足第 3 节全部条件才允许关闭。 |
| 如何记录结论 | 沿用 Run 的 `failed`，用 `ISSUE_WRITE_NOT_COMMITTED` 表示已确认原操作未提交。追加 `0013_run_reconciliation.sql` 并同步 Go 校验，不增加表、列、状态、期限或定时任务。 |
| 是否重试 | 不重试写工具，不补发一次性恢复引用，不自动发起新审批。确认未提交后，仍有业务需要的申请人可用新键重新申请、重新审批。不能把“可以重新申请”理解为服务端代为重跑。 |

不扩展到外部工单系统，不提供批量扫描、后台恢复、通用重试框架、补偿、修改审批、人工指定结果、强制标成功或跨用户管理接口。不新建操作表、事件表或第二套 Run 状态机。`pending_verification` 不因查询次数、服务重启或时间流逝自行变成终态。

## 2. 故障窗口与事实来源

```text
事务 A：pending -> approved，Run -> pending_verification    同一提交
                     |
             仅首次明确提交，发放一次性引用
                     |
事务 B：Issue + 助手消息 + 工具记录 + Run succeeded         同一提交
                     |
          提交结果或 HTTP 响应可能未送达
                     |
申请人 GET 原 Run（只读） -> 必要时 POST reconcile（事务 C）
                               ├─ 读取已经确认的原终态
                               ├─ 仍未确定，保留原状态
                               └─ 排除原操作提交和迟到执行，仅结束原 Run
```

本周的目标和结果在同一 PostgreSQL 数据库。B 在事务内完成 `INSERT` 不代表目标已提交；丢失 `COMMIT` 确认也不代表回滚。**正常的 B 不会只提交 Issue 而丢失 Run 终态。** 若真读到目标已存在但本地结果缺失，按证据冲突处理，不能根据目标行补造工具记录、助手消息或成功状态。

| 故障点 | 可见事实 | 应对 |
| --- | --- | --- |
| 申请、挂单或拒绝提交未知 | 原 Run 可能仍在草拟、等待或已拒绝 | 沿用第四阶段查询及过期规则，不进入本阶段的写结果收尾。 |
| A 未提交或结果未知 | 未决定或已批准，不能从客户端报错推断 | 只查原审批和 Run。若 A 已提交但未取得明确确认，不发引用；若仍未决定，只能按原审批规则另行作出真实决定。 |
| A 明确提交后进程退出，或 B 未开始、执行中断、明确回滚 | 原批准仍有效，Run 可能为 `pending_verification` | 不因调用方确信失败就直接改 Run。原引用不能再次使用；按第 3 节核对。 |
| B 实际提交成功但确认丢失，或审批 HTTP 响应丢失 | 完整成功事实已经存在 | 原 Run 返回原编号、消息、时间和计量。重复同意 `changed=false`，不进入 B。 |
| B 已明确记录执行前提失败 | `approved + failed`，无本次创建结果 | 保留第四阶段原失败原因，不用本阶段错误码覆盖。 |
| 核对事务 C 提交未知 | 原 Run 仍待核对或已记录未提交 | 先查原 Run；仍待核对可再次显式核对。重复 C 不是再次调用 B。 |

结果依据是原团队、原操作 ID、完整提案及同一 Run 的持久化记录。请求 ID、幂等头、审批摘要、相似标题、模型文字、日志、进程是否存活和 HTTP 状态都不能单独证明写入结果。

## 3. 核心契约与数据流

### 3.1 迁移与状态契约

[0012](../../internal/store/migrations/0012_run_approvals.sql) 的行级保护已允许 `pending_verification -> failed`，但 `check_workflow_pair()` 在提交时只接受两个已批准失败码。只改 UPDATE 会在提交时得到 `23514`；只改数据库则 [validWorkflowPair](../../internal/store/approval_tx.go) 仍会拒绝读取。

| 审批和 Run 的事实 | 产生方 | C 如何处理 |
| --- | --- | --- |
| `pending + waiting_approval`，未决定即到期 | 查询只读派生 `expired + failed/APPROVAL_EXPIRED`，不落库 | 未批准，`409 RUN_NOT_RECONCILABLE`。 |
| `approved + failed/APPROVAL_EXPIRED` | B 已确认执行时过期 | 返回原失败，不改为核对失败码。 |
| `approved + failed/ISSUE_EXECUTION_PRECONDITION_FAILED` | B 已确认资格、版本或目标前提不满足 | 保留原失败，允许其他操作占号，不允许本操作有写入。 |
| `approved + failed/ISSUE_WRITE_NOT_COMMITTED` | 仅 C 在到期后核实没有原操作提交 | 返回原失败，重复核对不刷新时间。 |

1. 只追加 `internal/store/migrations/0013_run_reconciliation.sql`。用 `CREATE OR REPLACE FUNCTION check_workflow_pair()` 保留两张表原有的延迟约束触发器、按原键重读、身份比较及所有旧组合，不重建表或改写业务数据。保留 [迁移校验和](../../internal/store/migrate.go) 和 `0012` 的状态迁移、绑定及用量不可变保护。
2. 在 `create_issue` 范围内，无关联单分支将新码加入禁止列表；有单仅在同团队同 Run、双方匹配、`approved + failed` 时新增一个精确分支，要求 `error_stage='reconciliation'`、`error_op='verify'`、`finished_at` 有限且不早于 `expires_at`。拒绝缺失字段和 SQL `NULL`，不能放行任意失败码。数据库约束保护最终组合，不能替代 C 锁后取证、真实时钟和条件更新。手工单、普通 Run、文档模式不变。
3. Go 同步修改 `validWorkflowPair`、`scanApproval` 和 [Run 快照校验](../../internal/store/run_issue_snapshot.go)。新码仅供上述组合，两个读入口共用新码的时间与阶段校验，`scanApproval` 在已有 Run 查询中补取必要字段；无关联分支显式拒绝新码。[FailIssueDraft](../../internal/store/run_issue_draft.go) 不接受该码，普通 `FailRun` 继续禁止收尾 Workflow。非法组合不得按普通草拟失败或 `409` 处理。
4. 升级前核对旧库是否已有冒用新码的 Workflow 数据；有冲突先停下报告，不自动改历史记录。按既有流程升级 API、MCP 等读写进程，确认迁移成功且旧版服务已退出后，才允许首笔 C 收尾。旧版读取逻辑无法解释新终态，不能混用。

### 3.2 核对证据

复用 [issueSnapshotSQL 与 readIssueSnapshot](../../internal/store/run_issue_snapshot.go)。现有返回值 `RunResult` 已丢弃原操作、绑定和数据库时点，不能直接用它证明查无。从现有扫描与校验中提取包内共享逻辑，保留持久化状态、已校验的原单、目标和操作命中情况、结果证据与数据库时间；只读入口仍投影原 `RunResult`，B 保留提交前成功复核，C 只取判定和更新所需字段。不得复制整段 SQL、给 HTTP DTO 增加内部字段或在 C 内用连接池另查一次 `GetRunResult`。

1. 按可信团队、当前用户、Run ID 定位本人 Run 及所属会话，校验 `mode=create_issue`、原用户消息及申请人。按 `(tenant_id,run_id)` 找唯一 Workflow 单，校验指定人与决定人一致、非自审、决定时间合法、原执行版本可解释。重算 `issue-run-approval-binding-v1`，核对完整字段和目标前提。手工单不能凭操作 ID、内容或客户端传参参与核对。
2. 既按 `(tenant_id,create_operation_id)` 查原操作，也按 `(tenant_id,issue_id)` 查原目标。只有两者命中同一条 `source=created` 记录，且申请人、版本、编号、标题、描述、类型、初始 `open` 和 SQL `NULL` 未指派逐项相同，才是本操作的目标证据。原文不裁剪或归一化。不得调用只返回种子的 [GetIssue](../../internal/store/issues.go)，也不能只比 `IssueContentHash`。
3. 成功还需原 Run 为 `succeeded`，完成时间、固定摘要、助手消息归属、角色、固定回复及工具记录全部一致。工具仅一条、序号为 1、名称为 `create_issue`，参数和输出严格对应原审批 ID 和目标编号。待核对或失败时不得有助手关联或任何该 Run 的工具记录。直接查 [tool_calls](../../internal/store/migrations/0001_core.sql)，不能用普通查询对非成功状态返回的空切片充当不存在证明。
4. 只读详情按原约定在同一快照取证。C 锁后通过当前 `pgx.Tx` 另发一条参数化查询，区分未命中、损坏、超时和连接故障。按索引等值查目标和操作，审批沿用 `run_id is not null` 与 `array[tenant_id,run_id]` 等值谓词，工具按序最多取两条。保留 [ListRuns](../../internal/store/run_queries.go) 的摘要形状与跨期批量复查，不逐条读详情。GET、列表和同键重放均不调用 C。
5. 保留原读写权限差异：不能拿第一阶段的 `reconcileCreateIssue` 代替 Run 证据查询，也不能把 C 的申请资格要求套到 Viewer 的 GET。判定时先看持久化组合，不用 `deriveRunStatus` 派生的 `failed` 推断曾获批准。

### 3.3 判定表

以下均以当前用户有权、原 Workflow 审批合法且 `approved` 为前提。先查既有终态和证据冲突，再处理待核对项。审批过期只禁止新的执行，不能否定此前的成功。

| 锁后事实 | C 的结果 | 数据库变化 |
| --- | --- | --- |
| `succeeded` 且成功证据齐全 | `200 succeeded`，`changed=false` | 无，保留原始结果与时间。 |
| 第四阶段执行前提失败，或本阶段已核定未提交；无本操作写入及成功快照 | `200 failed`，原 `error_code`，`changed=false` | 无，包括原先因其他操作占用目标而失败的情形。 |
| `pending_verification`，操作与目标均不存在、没有成功记录，尚未到期 | `200 pending_verification`，`changed=false` | 无。首次执行仍可能在进入 B 的路上。 |
| 同上，已经到期且满足第 3.4 节全部条件 | 明确提交后 `200 failed`，`error_code=ISSUE_WRITE_NOT_COMMITTED`，`changed=true` | 仅原 Run 一行。表示本操作没有已提交的写入，不表示从未尝试过写入。 |
| 待核对却已存在目标或操作（含同编号不同来源）、同操作不同绑定、两条查询命中不同记录、终态与证据不一致 | `500 INTERNAL_ERROR`，内部区分操作冲突、目标冲突、结果残缺等原因 | 无。保留原事实，交 Owner 核查，不自动修复。 |
| 数据库不可用、锁等待超时、未知绑定格式或无法解释的版本 | 按第 4 节返回稳定错误，不能当成查无 | 无确认结论，不发起写入。 |

`failed/ISSUE_WRITE_NOT_COMMITTED` 是原 Run 的终态，不是“可自动重试”的指令。原单仍是 `approved`，不得换号、回退、复用原操作 ID 或再次触发恢复。原键按第四阶段的权限、模型配置和请求一致性规则只重放原 Run。已经成功的记录即使超过审批期限、审批人后来离开或执行程序不再支持新写入，只要仍能校验历史格式，就按原权限读取原结果。

### 3.4 事务 C 与迟到执行

```text
当前申请人认证 -> 复查操作权限 -> 开始 READ COMMITTED 短事务 C
  -> 锁团队 -> 锁本人账号和成员 -> 锁本人 Run -> 锁关联审批
  -> 新语句重读完整证据和数据库时钟 -> 按表判定
  -> 唯一可写分支：带原状态和原绑定条件的 UPDATE ... RETURNING -> 明确提交
```

1. 复用 [lockTeamMemberTenant](../../internal/store/team_members.go) 取团队 `FOR NO KEY UPDATE`，再用 [lockApprovalActors](../../internal/store/approval_tx.go) 只锁申请人账号和成员 `FOR SHARE`，调用 `requireRequester`。按团队、本人和 Run ID 锁 Run `FOR UPDATE` 并核对会话归属，**不要先过滤模式或审批状态**，否则会把本人的普通 Run 误报为不存在。再按唯一 Workflow 关联锁审批 `FOR SHARE`，锁后重读。C 不代表审批人决定，不要求其现在仍有审批权限。
2. **B 先拿锁**：C 必须等其结束。拿锁后用新语句读取已提交状态及 `clock_timestamp()`，不能沿用排队前的快照。即使等待跨过期限，只要 B 已成功，就返回原成功。等不到锁不能推断失败。
3. **C 先拿锁**：未到期不动 Run。已到期且确认没有任何本操作提交、目标冲突或部分结果时，C 持锁将 `pending_verification` 改为 `failed`；迟到的 B 必须锁后重读状态和时效，不能再调用写原语。只靠“过期”或一次普通 `SELECT` 查无都不满足此条件。
4. 更新限定团队、创建者、Run、模式、原 `pending_verification`、同一审批 ID、双方、`approved`、原绑定摘要和执行版本，并再次排除原操作、目标（含种子）、助手关联、结果摘要和工具记录。在 UPDATE 内以一次 `clock_timestamp()` 同时判断 `>= expires_at` 和写实际 `finished_at`，不使用事务起点或到期时间代填。仅设置 `status=failed`、`error_code=ISSUE_WRITE_NOT_COMMITTED`、`error_stage=reconciliation`、`error_op=verify` 和完成时间。`RETURNING` 必须恰好一行，零行或不符回滚并报告；提交成功前不可交付 `changed=true`。不改申请、审批决定、用量、会话、消息、工具或 `issues`。
5. 已核对 [B](../../internal/store/approval_execute.go) 在团队锁后仅锁定待核对 Run，复查期限才调用 [createIssueTx](../../internal/store/issue_creation.go)，实际插入再次限制期限；[种子导入](../../internal/store/issue_seed.go) 使用同一团队行的 `FOR UPDATE`。保持两者原有保护，不给 C 提供恢复引用或写原语。此证明仅限同一主库且无旁路删除、覆盖或创建证据的写方；发现不满足的情况先停下报告。

## 4. HTTP、权限与失败路径

### 4.1 单个 Run 核对

`POST /runs/{run_id}/reconcile`，使用本次 API Bearer Token 和唯一的 `Content-Type: application/json`，请求体只允许空对象 `{}`。复用 `prepareAuthenticatedJSON` 和 [readStrictJSONObject](../../internal/httpapi/request_decode.go)（传 `&struct{}{}`，已有 16 KiB 上限及精确字段检查）。拒绝查询串（含裸 `?`）、空正文、`null`、多值和任何字段，包括 `force`、`retry`、期望状态、审批人、操作 ID、摘要或替换参数。通过 `Header.Values` 拒绝任何 `Idempotency-Key`（含空值和重复头），重复调用依据原 Run 状态去重，不新增申请。

仅通过[认证门禁](../../internal/httpapi/authorization_gate.go)和[业务分派](../../internal/httpapi/business_dispatch.go)开放。新路径独立匹配服务端[生成的 Run ID](../../internal/httpapi/ids.go)（`run_` 加小写 UUID v4，含变体校验），拒绝多余路径段及尾斜杠，不改变原 `GET /runs/{id}` 的 ID 规则。不向旧 `Handler.ServeHTTP`、模型、CLI 或 MCP 增加核对入口。无模型配置仍可使用。

新增 `OperationReconcileIssueRun`，按[现有权限矩阵](../../internal/auth/authorization.go)显式允许 Developer、Maintainer、Admin，Store 再检查当前账号启用、成员有效、角色和本人资源归属。Viewer 仍只能 GET 本人历史，不可变更状态。与申请人不同的指定审批人、其他 Admin 及其他团队均不能代为核对。申请人已离开且无人有权处理时保留现状并交 Owner 核查，不临时增加管理权限。

成功示例是三次独立观察，不代表系统自动轮询：

```json
{"request_id":"req_00000000-0000-4000-8000-000000000001","run_id":"run_00000000-0000-4000-8000-000000000010","status":"pending_verification","changed":false}
```

```json
{"request_id":"req_00000000-0000-4000-8000-000000000002","run_id":"run_00000000-0000-4000-8000-000000000010","status":"failed","error_code":"ISSUE_WRITE_NOT_COMMITTED","changed":true}
```

```json
{"request_id":"req_00000000-0000-4000-8000-000000000003","run_id":"run_00000000-0000-4000-8000-000000000011","status":"succeeded","changed":false}
```

只返回所示字段，`error_code` 仅失败时出现。`200` 表示本次核对有明确观察结果，`changed` 只表示 C 是否明确提交了那一次终态更新，不代表是否创建 Issue。[Run GET](../../internal/httpapi/queries.go) 和[同键重放](../../internal/httpapi/runs.go) 仍按原 DTO 返回失败码、阶段、操作、完成时间、用量及最小审批关联；列表只返回原摘要字段。审批人只通过原审批接口确认决定，不获得申请人的执行快照。

### 4.2 错误与运行约束

| 情形 | 对外行为 |
| --- | --- |
| 路径非法、错误方法、媒体类型错误、超限或请求不合约 | `404`、`405 + Allow: POST`、`415`、`413` 或 `400 INVALID_REQUEST`。沿用先方法、再认证授权、再读正文的约定。 |
| 身份无效、团队或角色权限不足 | 沿用 `401 + WWW-Authenticate: Bearer`、对应 `403`。锁后撤权不能返回已有快照。 |
| 其他人、跨团队或不存在的 Run | `404 RUN_NOT_FOUND`，不透露状态或是否关联审批。 |
| 本人 `auto`、`documents`、草拟中、草拟失败或超时、`need_input`、等待、已拒绝或未决定到期 | `409 RUN_NOT_RECONCILABLE`。仅合法但不适用的组合返回此码；本应有关联却缺失、绑定损坏或非法终态属于完整性故障。 |
| 完整性或数据库故障、C 明确回滚 | `500 INTERNAL_ERROR`，内部保留原因，不能返回 `changed=true`。不能用普通 [FailRun](../../internal/store/run_completion.go) 二次收尾。 |
| 整请求超时或取消 | 提交前整请求到期 `504 REQUEST_TIMEOUT`，客户端断开不写虚构响应。局部数据库超时不冒充整请求超时。 |
| C 已尝试提交但结果未知 | 可响应时优先 `500 RUN_COMMIT_UNKNOWN`，用第四阶段错误结构。原 Run 查询取得最终事实，不重发 `COMMIT`，不把原批准改成失败。A、B 保留第四阶段各自的错误语义。 |

- 沿用[请求作用域](../../internal/httpapi/request.go)的一个请求 ID、一个 `PersistenceTimeout`、`Cache-Control: no-store` 和一条结束日志。Store 从取连接开始只派生一次 `DATABASE_TIMEOUT`，取两者较早期限。锁等待、取证、条件更新共用此预算，不跨请求保留事务，不另起后台核对。
- C 自管短事务，不直接套用每次成功都提交的 `approvalWrite`。未更新分支只回滚释放锁，复用 [rollbackTeamMemberTx](../../internal/store/team_members.go) 的独立 5 秒清理预算，清理失败合并错误、丢弃结果。唯一写分支复用 [commitApproval](../../internal/store/approval_tx.go) 和 [knownCommitRollback](../../internal/store/issue_creation.go)，沿用 [draftCommitError](../../internal/store/run_issue_draft.go) 的 `ErrRunCommitUnknown` 转换，保留 `errors.Is/As` 和[安全错误包装](../../internal/store/conversation_claim.go)。发送前检查取消；提交期间 EOF、超时、`40003`、连接类异常或不能证明回滚的错误均按未知处理。明确提交后不因响应失败反推回滚。
- C 单独映射错误：先保留提交未知，再区分父请求取消、父期限到期和局部故障。父请求仍有效时，局部数据库超时或取消返回 `500 INTERNAL_ERROR`，不能直接落入 [approvalFailureFor](../../internal/httpapi/approvals.go) 的 `504` 兜底或 [issueRunFailure](../../internal/httpapi/runs.go) 的 `RUN_PERSISTENCE_FAILED`。客户端已断开时仅保留安全分类，不写响应。A 保持 `APPROVAL_COMMIT_UNKNOWN`，A 明确批准但 B 执行结果未知保持 `APPROVAL_EXECUTION_UNCONFIRMED`。
- 只记录已经核实归属的 Run ID、请求 ID、固定阶段与安全分类。不得输出审批摘要、操作 ID、业务正文、用户或供应商凭据、提案、工具数据、幂等键、原始数据库错误及 DSN。人工核查按安全关联信息定位，禁止通过修改审批、补造快照或直接重发原操作来“修复”未知结果。

## 5. 拟改动文件

| 文件 | 职责 |
| --- | --- |
| 新增 `internal/store/migrations/0013_run_reconciliation.sql` | 仅替换跨表组合校验函数，支持第 3.1 节新失败组合并禁止无单冒用。 |
| `internal/store/approval_tx.go`、`run_issue_snapshot.go`、`run_issue_draft.go` | 同步 Go 组合校验和草拟失败边界；从现有单快照读取提取共享证据，保留原调用方的授权及返回形状。 |
| 新增 `internal/store/run_reconciliation.go` | `ReconcileIssueRun(ctx, tenantID, userID, runID)`、最小结果（Run ID、状态、失败码、是否变更）、不可核对错误、事务 C 与条件更新。无调用 B 或写工具的依赖。 |
| `internal/store/approval_decisions.go`、`approval_resume.go`、`approval_execute.go`、`issue_creation.go`、`issue_seed.go`、`runs.go`、`run_queries.go` | 核对原锁序、一次性引用、真实写入点、读取与重放，现有行为满足则只回归。 |
| `internal/auth/authorization.go` | 增加核对操作，保留读历史与变更 Run 的角色差异。 |
| `internal/httpapi/handler.go`、`authorization_gate.go`、`business_dispatch.go`、新增 `run_reconciliation.go` | 精确路由、`persistenceStore` 增加一个实际方法、空对象校验、结果投影与错误分类。生产仍用同一 Store，不要求装配 Agent。 |
| `README.md`、本文 | 实施后更新迁移上限和升级顺序，记录“先查原 Run、何时显式核对、何时停下”，明确原键无重跑、已批准不代表已创建。 |

测试全部留在第 6 步：

- 新增 `internal/store/run_reconciliation_test.go`、`run_reconciliation_integration_test.go`、`run_reconciliation_migration_integration_test.go`、`internal/httpapi/run_reconciliation_test.go`、`cmd/server/write_reliability_integration_test.go`。
- 适配 `internal/store/` 下 `store_test.go`、`postgres_integration_test.go` 的嵌入清单与总数，以及 `identity_migrations`、`issues`、`git_repositories`、`error_logs`、`issue_creation`、`approvals`、`run_approval_migration` 对应的 `*_integration_test.go`。只更新完整升级后的版本断言，保留各历史节点、旧校验和与失败回滚断言，不全局替换 `12`。
- 更新 [授权矩阵](../../internal/auth/authorization_test.go)、[HTTP Fake](../../internal/httpapi/test_helpers_test.go) 及受影响的门禁、路由、审批夹具。核对所有 `persistenceStore` 实现及嵌入 Fake，不能用可选断言绕过新方法。仅在测试内复用已有锁、丢确认和进程夹具，不削弱原用例。

预计不改 `go.mod`、`go.sum`、`.env.example`、原迁移、工具目录、Eino 路由或服务器拓扑。不得为故障注入而新增生产开关。

## 6. 测试与验收

### 6.1 必测矩阵

| 分组 | 关键断言 |
| --- | --- |
| 迁移与组合 | 空库至 `0013`、存量 `0012 -> 0013`、重复及并发升级、失败回滚、历史校验和。分别证明原约束拒绝、新约束仅接受目标组合；验证必须到提交点。 |
| 证据判定 | 合法成功、合法失败、尚未到期、精确到期、过期。分别改变绑定、申请人、版本、来源、编号、正文、`NULL`、消息角色、引用、工具序号和记录数，结果不得误判。成功快照不能仅凭 `issues` 行存在就成立。 |
| 异常组合 | `pending_verification` 却有同操作同内容、异内容、同编号其他操作、种子撞号、部分工具结果；`succeeded` 缺目标或助手绑定不符。用隔离测试夹具构造并标注为异常数据，不称为真实 B 的部分提交。禁止自动修复。 |
| 路由与权限 | 两团队四角色、其他 Admin、审批人、禁用、降级、移除、伪造身份、MCP 凭证、无模型、畸形路径、重复头、裸 `?`、空幂等头、非空对象、超限、慢正文、取消、日志及默认格式化脱敏。旧组件无旁路；Viewer 可 GET 本人历史，不可核对。 |
| 判定优先级 | 同为 `APPROVAL_EXPIRED`，未决定派生失败返回 `409`，B 已落库失败返回 `200 changed=false`。非本人 `404`、本人普通 Run `409`、缺失必需审批 `500`。审批人后来失权不影响仍有申请资格的本人核对。 |
| 并发 | 两个 C 同时关闭同一过期项，恰好一次 `changed=true`，其余读取同一终态，时间不刷新。B 先插入、持锁跨期后提交或回滚；C 先锁但未到期或已到期；C 等锁超时及撤权先后顺序。关闭后的迟到 B 不调用写原语，等待跨期不得覆盖成功。 |
| 正常业务 | 审批前和拒绝后写入零次；首次合法批准后至多执行一次。重复同意、反向决定、重放、GET、反复核对、跨进程重启都不增加写尝试。分别保留原成功、B 的两种失败和 C 的失败。 |
| 错误处理 | 提交前取消、条件更新零行、延迟约束明确回滚、提交未知、成功后响应丢失及清理失败。用真实团队锁和成员锁区分局部超时 `500` 与父请求到期 `504`；用 Fake 验证提交未知与超时叠加、断开不写响应、保留安全错误链。 |

### 6.2 升级与新终态回归

`TestIntegrationIssueReconciliationMigration` 在[隔离 PostgreSQL](../../internal/store/postgres_integration_test.go) 复用[历史升级夹具](../../internal/store/run_approval_migration_integration_test.go)的迁移文件子集方法：

1. 先只迁到 `0012`，准备手工单、旧模式 Run、等待、已拒绝、已批准待核对、成功和 B 两种失败的存量快照。对符合 C 收尾条件的待核对项，证明原约束下 UPDATE 可命中一行但 COMMIT 以 `23514` 失败，原行不变。
2. 在测试迁移副本的 `0013` 末尾注入失败，确认版本仍为 12、旧函数仍拒绝新码、历史数据及校验和不变。再用原嵌入文件并发升级、重跑，确认 `0013` 仅登记一次，既有快照不变。独立验证空库完整迁移。
3. 升级后真实 C 能关闭同一待核对项。独立事务负例覆盖无单冒用、未批准、非法失败码、错误或缺失阶段与操作、完成时间早于期限、已结束再改。区分行级拒绝与延迟拒绝，后者必须检查 COMMIT 结果。Go 侧补 `FailIssueDraft` 拒绝新码、损坏组合拒读和第 3.1 节正例。
4. `TestIntegrationIssueReconciliation` 验证关闭后 Store 详情、列表、同键重放、审批详情、重复同意、反向决定及再次 C。Run 仍是同一 `failed`，原审批仍 `approved`，同意 `changed=false` 且无引用，反向 `ErrApprovalAlreadyDecided`，重复 C `changed=false`。按各接口原投影比较失败码、实际完成时间、消息关联、用量（包括缺失）及原请求关联；无助手、目标或工具结果。第 6.5 节再用真实 HTTP 验证反向 `409`、无模型时 GET 和 C 可用、申请重放仍为 `503 MODEL_NOT_CONFIGURED`，恢复模型配置后再验证同键。

### 6.3 临期与竞争夹具

不要把第四阶段的 [nearApprovalDeadline](../../internal/store/run_approval_locks_integration_test.go) 或 [ageWorkflowApproval](../../cmd/server/approval_resume_integration_test.go) 直接用于第五阶段的期限证明：它们会临时关闭保护并修改已有时间。保留原测试。新场景使用以下两组独立数据：

1. **真实申请链路**：正常 HTTP 发起、草拟、挂单、审批、重启和到期前核对，全程使用生产时间，验证 24 小时绑定和零重试。不要为测试把这张单改成已到期。
2. **历史临期单**：仅在 `_test.go` 和独立 schema 中合成初始数据。安排好连接、进程和锁探针后，读取数据库微秒时刻 `t`，取有界且足够完成 A 的窗口 `Δ`，固定 `expires_at=t+Δ`、`approval.created_at=expires_at-24h`。首次插入就给会话、用户消息和 `running` Run 写入有序的历史创建时间，`run.created_at <= approval.created_at`；`draft_deadline_at` 取仍在未来、足够完成挂单的合成期限，满足 `0012` 的插入及状态迁移保护。用完整字段和原 `ApprovalBindingHash` 一次性生成摘要，在同一事务内插入 `pending` 单并把 Run 改为 `waiting_approval`，检查提交及回读。此夹具只证明挂单后的行为，不声称复演了真实草拟耗时。
3. 不关触发器、不修改绑定后时间、不改生产时钟。到期前通过真实 A，按场景保留原引用、放弃引用或注入确认丢失。用独立连接、[workflowBarrier](../../internal/store/run_approval_locks_integration_test.go) 或等效的持锁和排队信号、有界轮询 `clock_timestamp()` 安排先后。先证明 B 已写入但未提交再跨期放行，或先证明 C 持锁再放行迟到 B；明确区分 B 回滚与 B 已提交。未命中窗口或超时判测试失败，不用固定睡眠。等于期限及前后 1 微秒用确定性单测覆盖。

### 6.4 提交确认丢失

`TestIntegrationIssueWriteLostCommitResponse` 分 `approval`、`execution`、`reconciliation` 三个独立用例。复用 [workflowLostCommit](../../internal/store/run_approval_tx_integration_test.go) 及其底层 [documentLostCommitConn](../../internal/store/documents_integration_test.go)。只有被测事务使用丢确认的回环连接池，建库、前置准备和独立观察走正常连接。沿用第四阶段 A/B 故障注入，增加后续 C 与原结果断言，不复制协议解析器。必须观察数据库实际返回 `COMMIT` 成功而驱动未收到确认，再由正常连接核对。未命中目标提交、超时或只收到普通 EOF 都不能当作注入成功。

| 目标事务 | 驱动看到的结果 | 正常连接及后续动作必须证明 |
| --- | --- | --- |
| A | 决定提交未知，无恢复引用 | 原单已批准、Run 待核对、零写入。再次同意不生成新引用；期限前无结论，期限后可显式核对。 |
| B | 执行提交未知，不交付暂定成功 | 实际已有且只有一条原 Issue、一个助手结果和一条工具记录。GET 与 C 读取原成功，`changed=false`，没有第二次写尝试。 |
| C | Run 收尾提交未知，不能报告已修改 | 实际只有原 Run 变成 `failed/ISSUE_WRITE_NOT_COMMITTED`。再次核对 `changed=false`，原时间不变，零目标写入。 |

分开报告确定性 `pgx.Tx` Fake、真实 PostgreSQL 测试连接丢确认、真实进程及 HTTP 响应丢失，不能互相替代。测试连接故障只证明约定本机环境下的行为，不代表生产网络故障覆盖或外部目标已接入。

### 6.5 真实进程复演

`TestWriteReliabilityDebugFlow` 复用[服务重启夹具](../../cmd/server/main_integration_test.go)、[第四阶段双账号、可计数 HTTP Fake 和语句探针](../../cmd/server/approval_resume_integration_test.go)。每条独立场景重新取数：

1. 申请人获得等待结果。审批人通过测试内的回环转发器同意，转发器完整收到服务端成功响应后，向测试客户端断开且不交付响应。确认服务端已成功、调用方没有收到结果，不能只制造一次普通请求超时。
2. 等待 API 子进程退出，同库无模型重启，双方重新登录。审批人查决定并重复同意，申请人查原 Run、核对、再查。恢复模型配置后同键重放，比较原消息、编号、时间、用量和调用计数。
3. 另一个真实申请在隔离库用测试专用故障使 B 在目标插入后、同事务收尾时回滚。确认有写尝试但无已提交目标、助手消息或工具，A 仍在。重启和到期前核对均不重试。另用第 6.3 节历史临期单走真实审批、B 回滚、到期后 HTTP 核对、重启、重复核对及新终态重放。
4. 另验异常证据、越权、超时与原只读路径。`restartDBSnapshot` 和 [snapshotRunTables](../../internal/store/run_document_answer_integration_test.go) 都未覆盖 `approvals`、`issues`。补充本流程专用快照，含这两表及 `agent_runs`、`tool_calls`、`messages`、`conversations` 完整行和时间；并发取证用单语句或同一一致快照。首次关闭只允许第 3.4 节列出的五个字段变化，其他核对分支无行变化。

分开统计草拟模型、MCP、B 入口、`createIssueTx`、SQL 写尝试和最终行数。包内用独立场景及 `-covermode=atomic` 首个基本块计数，区分“仅 C”与“迟到的原 B 被拦截”。进程层用 HTTP Fake 和不随回滚撤销的语句级探针，先以零行 INSERT 校准；不能用行数代替尝试次数，也不能用 SQL 次数代替函数入口。MCP 启用的对照用[回环观察器](../../cmd/server/mcp_research_integration_test.go)，未配置场景只证明不依赖 MCP。每次 C 的模型、MCP、审批变更、B 和目标写尝试增量都必须为零，未观测不能填零。

## 7. 实施步骤

第 1 至 5 步只做生产改动、文档和已有验证，所有测试新增及调整集中在第 6 步。每步结束汇报文件、实际检查、失败与待补清单，停等 Owner 明确确认。第 1 步起固定迁移总数断言可能失败，第 4 步起旧 HTTP Fake 可能因缺方法无法编译；照实记录、继续运行不受影响的检查，第 6 步修正并复跑。不得跳过既有失败、提前改测试或添加绕过认证的生产分支。

| 步骤 | 交付 | 验证及待补项 |
| --- | --- | --- |
| 1 | 核对 `47b9a2e` 以来的实际差异、迁移、B 与种子写入点。按第 3.1 节追加 `0013`、同步 Go 组合校验及草拟失败限制，不开放新写入口。 | 跑既有迁移、审批和 Run 回归。记录升级回滚、旧数据不变、延迟拒绝及新码正反例待补。锁序或单库前提不成立先停。 |
| 2 | 复用单快照提取包内证据；实现 C 的事务内权限、归属、锁后重读、判定及不更新分支。需收尾时只形成内部判定，不提前对外返回失败。 | 复跑成员、历史读取、提交前快照与隔离用例；记录证据损坏、跨团队、撤权、两种过期及精确边界待补。 |
| 3 | 完成 `ReconcileIssueRun` 唯一的条件更新、提交分类、清理及最小返回值；核实已结束 Run 的迟到 B 不调用写原语。 | 跑原提交分类、并发和一次性恢复回归；记录 B/C、C/C、零行、明确回滚及丢确认待补。 |
| 4 | 新增授权操作、精确 POST 路由、`persistenceStore` 必需方法及独立错误映射，仅接入认证分派。 | 构建生产程序，跑已有授权、门禁与 HTTP 回归；记录 Fake 适配、父子超时、断开、严格输入及无模型待补。 |
| 5 | 核对详情、列表、同键重放、审批详情及重复决定能解释新终态且不触发 C 或 B。复核日志脱敏，更新 README 的迁移和操作说明。 | 运行可执行的既有进程验收，记录双账号、六表快照、计数、重启和丢响应待补。 |
| 6 | 统一适配迁移断言及 Fake，补齐第 6 节测试，执行第 8 节全部验证，逐项复核前五步失败。 | 回填实际证据、失败和限制，核对 diff 及未跟踪文件，按八维度自检；正式审查另等安排，不自动提交或进入第六阶段。 |

## 8. 验证命令

以下是实施时的验证要求，不是验收记录。仓库根目录用 Bash 逐条运行，停等后重新设置变量。第 1 至 5 步按变更运行已有回归、构建、格式与静态检查，带库命令一律先过第 8.3 节预检。第 6 步新增六个入口后跑完整矩阵。

### 8.1 基线与调用点

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
git status --short --branch
git log -4 --oneline
git diff --stat 47b9a2e
rg -ni 'createIssueTx\(|insert into issues|update issues|delete from issues|ResumeApprovedIssue\(|ReconcileIssueRun\(|persistenceStore|validWorkflowPair|readIssueSnapshot|ISSUE_WRITE_NOT_COMMITTED' internal cmd -g '*.go' -g '!*_test.go'
rg -n 'check_workflow_pair|ISSUE_WRITE_NOT_COMMITTED|pending_verification' internal/store/migrations
rg -n '!= 12|want 12|0012_run_approvals|0013_run_reconciliation|workflowLostCommit|nearApprovalDeadline|ageWorkflowApproval' internal/store cmd/server -g '*_test.go'
```

检查生产调用链：C 仅来自认证后的核对路由，不经过 Agent、恢复图、`approvalWrite` 或写工具。B 仍是 `createIssueTx` 唯一生产调用方，种子导入不走创建链路。检查新增文件实际内容，不用 `git diff --stat` 代替未跟踪文件审查。

### 8.2 已有无库回归与静态检查

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/auth ./internal/store ./internal/agent ./internal/httpapi ./cmd/server -count=1 -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store ./internal/agent ./internal/auth \
  -run '^Test(EmbeddedMigrationsAreUsable|RunApprovalBinding|ApprovalBindingAndIntegrity|ApprovalCommitAndCleanup|CreateIssueCommitClassification|DocumentCommitClassification|IssueSeedCommitClassification|ApprovalResumeGraph|AuthorizeRoleMatrix)$' \
  -count=3 -v -timeout=5m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/httpapi \
  -run '^Test(IssueRunHTTPBoundary|RunRouteMatching|RestrictedHandlerBusinessRoutes|BusinessAuthorizationPipeline|ApprovalHTTPGate|ApprovalHTTPStrictInput|ApprovalHTTPFailures)$' \
  -count=3 -v -timeout=5m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
git status --short
```

### 8.3 真实 PostgreSQL 预检与已有回归

沿用[第五周验收约束](week5-stage5-acceptance.md)。仅使用显式导出的回环专用测试库，按 [validateRestartDSN](../../cmd/server/main_integration_test.go) 核对目标，随机隔离 schema，预检 `public.vector 0.8.7`。不得读取开发 `.env`、输出 DSN、迁移开发库或访问真实模型。连接丢确认夹具只限获准的本机测试环境，不得更改生产连接设置。预检失败、跳过或未命中即停止带库验证。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
```

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegration(MigrateCreatesCoreTables|MigrateConcurrent|MigrateRollsBackOnError|MigrateRejectsModifiedHistory|Approvals|CreateIssue|RunApproval|ListRunsStatesOrderAndReadOnly|TeamMemberLockBudgetAndCoordination|DocumentPublicationLostCommitResponse)$' \
  -count=3 -v -timeout=15m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^Test(ApprovalResumeDebugFlow|ApprovalDebugFlow|ApprovalLongTenantIDs|IntegrationQueryAfterRestart|IntegrationBusinessAuthorization|WorkflowReadOnlyBoundary)$' \
  -count=1 -v -timeout=15m
```

### 8.4 第 6 步新增入口及全量验证

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/store ./internal/httpapi \
  -run '^Test(IssueReconciliationEvidence|ReconcileIssueRunHTTP)$' -count=3 -v -timeout=5m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m
```

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegration(IssueReconciliationMigration|IssueReconciliation|IssueWriteLostCommitResponse)$' \
  -count=3 -v -timeout=15m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^TestWriteReliabilityDebugFlow$' -count=1 -v -timeout=15m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
```

**包内入口计数**：在 `TestIntegrationIssueReconciliation` 下安排三个独立子场景。下例将 `SCENE` 依次设为 `first_success`、`reconcile_only`、`late_execution` 各跑一次，使用独立临时覆盖文件。按当前源码定位 `executeApprovalTx` 和 `createIssueTx` 的首个基本块，逐个核对计数分别为 `(1,1)`、`(0,0)`、`(1,0)`。后两项的前置只走 A，不先调用 B；迟到场景在 C 明确关闭后才使用首次批准的未消费引用。保留用例断言与 SQL 探针对照，不能用覆盖百分比代替计数。

```bash
SCENE=first_success
PROFILE=$(mktemp)
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -covermode=atomic -coverprofile="$PROFILE" ./internal/store \
  -run "^TestIntegrationIssueReconciliation$/^${SCENE}$" -count=1 -v -timeout=3m
rg -n '^func (executeApprovalTx|createIssueTx)\(' internal/store/approval_execute.go internal/store/issue_creation.go
rg '/(approval_execute|issue_creation)\.go:' "$PROFILE"
```

逐名核对六个新增入口及相关回归的运行、通过次数和退出码，特别是丢确认的 `approval`、`execution`、`reconciliation` 三个子项。`no tests to run`、Skip、注入未命中和未执行不能算通过。分列 Fake、真实本机数据库、真实进程、连接丢确认与 HTTP 丢响应；检查格式、未跟踪文件、临时覆盖文件、子进程退出及隔离数据清理。阶段结论仅限已验证的单库写入和核对，不代表整周已验收或提供通用 exactly-once 保证。

## 9. 分步实施记录

### 第 1 步：迁移与状态契约

- 基线 `47b9a2e`：实施前无生产代码差异。B 仍是 `createIssueTx` 唯一生产调用方，与种子导入先锁同一团队行；未发现其他 Issue 写入点。
- 追加 [0013](../../internal/store/migrations/0013_run_reconciliation.sql)。迁移事务持有 `agent_runs` 共享表锁期间检查旧数据冲突并替换延迟校验函数，期间会阻塞该表写入。审批详情和 Run 快照共用新码校验，草拟失败在开事务前拒绝该码。未开放核对入口。
- 改动前 Store 定向回归通过。改动后第 8.2 节无库回归及三轮定向 `race` 仅 `TestEmbeddedMigrationsAreUsable` 失败：[固定断言](../../internal/store/store_test.go#L242)要求 12 份，实际 13 份。未修改测试。`go vet`、`go build`、`go mod verify`、`gofmt -l` 和 Git 差异格式检查通过。
- 未显式配置 `DATABASE_TEST_URL`，未执行真实 PostgreSQL 预检、迁移或带库回归。第 6 步调整迁移断言，补验第 6.2 节升级、冲突中止、回滚、旧数据不变和延迟拒绝；覆盖新码到期边界、缺失字段、非有限时间、无单冒用、两个读入口及 `FailIssueDraft` 拒绝路径。

### 第 2 步：共享证据与锁后判定

- [Run 快照](../../internal/store/run_issue_snapshot.go)复用原 SQL，分离持久化证据与详情的派生过期投影。原 GET 和 B 提交前复核保留 `readIssueSnapshot` 入口，列表不变。
- [核对判定](../../internal/store/run_reconciliation.go)在调用方的事务内依次锁团队、申请人账号和成员、本人 Run 与关联审批，锁后另发语句核实证据和数据库时间。已确认终态和未到期待核对项保留原状态；到期且可收尾时仅保留原单供条件更新。未接入公开方法，未执行更新或提交。
- 五包无库回归和三轮定向 `race` 仍仅第 1 步的迁移数量断言失败。成员、历史读取、审批绑定及 HTTP 边界的独立三轮 `race` 通过；构建、`vet`、模块校验、格式与 Git 差异检查通过。
- 未配置 `DATABASE_TEST_URL`，未运行真实库的提交前快照、成员锁和隔离回归。现有无库测试未直接覆盖新事务判定；第 6 步补验损坏证据及冲突分类、跨团队和非本人访问、锁后撤权、审批人离开、未批准过期与已批准过期、精确到期和等待跨期。

### 第 3 步：条件收尾与提交分类

- 在 [run_reconciliation.go](../../internal/store/run_reconciliation.go) 增加 `ReconcileIssueRun` 及最小结果。事务 C 复用第 2 步的锁后判定；未收尾分支只回滚释放锁，保持原状态。
- 唯一写分支通过 `closeUncommittedIssueRun` 条件更新同一 Run，限定原申请人、审批 ID、双方、绑定摘要、执行版本、`approved`、`pending_verification`、原审批已到期，并再次排除操作记录、目标记录、助手消息、摘要和工具调用。只写 `status`、`error_code`、`error_stage`、`error_op` 和 `finished_at`；不调用 `createIssueTx`。
- 更新后的提交使用既有 `commitApproval`，并将提交未知转换为 `ErrRunCommitUnknown`；提交前失败、明确回滚和清理失败保留错误链，未提交不返回 `Changed=true`。迟到 B 仍由已有 `pending_verification` 锁和状态检查拦截在写原语之前。
- 五包无库回归和三轮迁移/审批/提交分类 `race` 仍仅 `TestEmbeddedMigrationsAreUsable` 的 12/13 断言失败；独立事务清理、审批恢复图、HTTP 边界定向 `race` 通过。`go vet`、`go build`、`go mod verify`、格式和 Git 差异检查通过。
- 未配置 `DATABASE_TEST_URL`，未执行真实 C/C 并发、B/C 锁竞争、条件更新零行、延迟约束提交、真实提交未知及实际终态回读。第 6 步补齐提交分类和并发测试，先调整迁移数量断言再做阶段验收。

### 第 4 步：认证 HTTP 核对入口

- 新增 `OperationReconcileIssueRun`，Developer、Maintainer、Admin 可进入，Viewer 仍只能读取 Run；Store 继续复查当前申请资格、本人归属和 Run 类型。
- 新增精确 `POST /runs/{run_id}/reconcile` 路由。路径只接受服务端生成的 `run_` 加小写 UUID v4，拒绝额外路径段、尾斜杠和非法 ID；旧 `GET /runs/{id}` 规则未改变，旧 `Handler.ServeHTTP` 未开放新入口。
- 新增 `persistenceStore.ReconcileIssueRun` 和 HTTP 结果投影。请求必须是唯一 `Content-Type: application/json`、严格空对象 `{}`，拒绝查询参数、裸 `?`、空正文、未知字段、重复头及任何 `Idempotency-Key`。接口不依赖模型、Agent 或 MCP。
- [核对处理](../../internal/httpapi/run_reconciliation.go)独立映射错误，优先保留 `RUN_COMMIT_UNKNOWN`，区分整请求到期和局部数据库超时。客户端取消不写虚构响应，归属未确认时不记录路径里的 Run ID。成功响应只返回 `request_id`、`run_id`、`status`、失败时的 `error_code` 和 `changed`。
- 全仓库生产构建、HTTP 生产源码单独 `vet`、`go mod verify`、`gofmt -l cmd internal` 和 Git 差异格式检查通过。无库回归中 Auth、Agent、Server 通过，Auth 和 Agent 已有定向 `race` 三轮通过。Store 无库回归和三轮定向 `race` 均仅 `TestEmbeddedMigrationsAreUsable` 失败（实际 13 份，断言 12 份）。
- `fakeConversationStore` 缺少 `ReconcileIssueRun`，HTTP 普通测试和定向 `race` 未能编译，全仓库 `go vet` 同样失败。未修改测试，未配置 `DATABASE_TEST_URL`，未执行真实 PostgreSQL 和新接口端到端验证。第 6 步适配 Fake 和授权矩阵，补验严格输入、角色和归属、无模型、父子超时、断开、提交未知及日志脱敏。

### 第 5 步：历史查询、重放与操作说明

- 代码核对：[详情和同键重放](../../internal/httpapi/runs.go)共用 `GetRunResult` 和 `runResponseFromResult`，保留 `ISSUE_WRITE_NOT_COMMITTED`、`reconciliation/verify`、原请求关联、完成时间、用量和审批摘要。[列表](../../internal/store/run_queries.go)保留原摘要，`deriveRunStatus` 只对草拟中和等待审批派生超时，不改已批准的待核对项或终态。
- [审批详情](../../internal/store/approval_tx.go)和[重复决定](../../internal/store/approval_decisions.go)共用 `scanApproval` 校验新组合。原审批仍为 `approved`；相同决定不发恢复引用，反向决定返回冲突。[决定图](../../internal/agent/approval_decision.go)无引用时不进入 B。生产调用点中只有认证后的显式核对调用 C。[结束日志](../../internal/httpapi/request.go)不输出原始错误或正文，核对成功后才使用 Store 返回的 Run ID。以上为源码核对，未改生产或测试代码。
- 更新 README 的 [0013 升级顺序](../../README.md#0013-升级顺序)、[核对操作](../../README.md#核对-issue-创建结果)和请求预算，区分已批准、已创建、待核对及确认未提交，说明何时停止操作并交 Owner 核查。
- 生产构建、模块校验、格式和 Git 差异检查通过。Auth、Agent、Server 无库回归通过；Auth 和 Agent 定向 `race` 三轮通过，另单独确认原 Run 格式化脱敏和审批图 Fake 的重放、反向决定、额外引用、首次批准、A/B 未知分支三轮通过。Store 普通和三轮定向 `race` 仍仅迁移数量断言失败（13 份，预期 12 份）；HTTP 普通、定向 `race` 和全仓库 `vet` 仍因旧 Fake 缺少 `ReconcileIssueRun` 无法编译。
- Server 定向 `race` 中 `TestRestartDSNGuard`、`TestRestartLogAssertions`、`TestBuildAgentDoesNotProbeDependencies` 通过，仅验证夹具和构造行为。未配置 `DATABASE_TEST_URL`，第 8.3 节六个 Server 用例均 Skip，未验证真实数据库或进程。第 6 步补验新终态回读、重复决定、双账号重启、六表快照、模型/MCP 和写入调用计数、提交确认与 HTTP 响应丢失、实际日志脱敏。

### 第 6 步：测试适配与可靠性验证

本步仅修改测试和本记录。对照 `47b9a2e` 复核已跟踪差异及新文件，未修改生产行为、依赖或旧迁移。第六阶段未开始。

- 第 1～3 步的固定数量失败已消除：[嵌入清单](../../internal/store/store_test.go#L234)和空库迁移检查补入 `0013`，第 5 节列出的七组历史升级用例只调整完整升级后的数量，原历史版本断言保留。`TestEmbeddedMigrationsAreUsable` 和带库升级回归已通过。
- 第 4～5 步的编译失败已消除：[HTTP Fake](../../internal/httpapi/test_helpers_test.go#L252)补齐必需方法，授权矩阵、受限组件和业务门禁补核对路径。HTTP 普通测试、定向 `race`、全仓库 `vet` 均重新通过。
- 第 8.2 节五包无库普通回归、两组既有定向 `race -count=3`、第 8.4 节无库 `go test ./...` 和 `go test -race ./...` 退出码均为 0。`go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、`git diff --check`、`git diff --cached --check` 均通过。

| 入口 | 本次实际结果 |
| --- | --- |
| [TestIssueReconciliationEvidence](../../internal/store/run_reconciliation_test.go#L14) | 定向 `race` 3/3 通过。期限前后 1 微秒及等于期限、终态、目标冲突、提交和回滚错误链；事务使用 Fake。 |
| [TestReconcileIssueRunHTTP](../../internal/httpapi/run_reconciliation_test.go#L68) | 定向 `race` 3/3 通过。认证、输入、投影、超时、取消及慢正文；Store 使用 Fake。 |
| [TestWriteReliabilityResponseLossProbe](../../cmd/server/write_reliability_integration_test.go#L77) | 额外校准，定向 `race` 3/3 通过。回环上游成功、客户端 EOF；未运行真实审批。 |
| [TestIntegrationIssueReconciliationMigration](../../internal/store/run_reconciliation_migration_integration_test.go#L12) | 带库定向 `race` 3/3 通过。历史冲突、失败回滚、并发与重复升级、行级与延迟拒绝、新终态提交。 |
| [TestIntegrationIssueReconciliation](../../internal/store/run_reconciliation_integration_test.go#L124) | 带库定向 `race` 3/3 通过。真实锁等待、跨期提交及回滚、并发关闭、异常数据、六表快照、终态回读和重放。 |
| [TestIntegrationIssueWriteLostCommitResponse](../../internal/store/run_reconciliation_integration_test.go#L626) | 带库定向 `race` 3/3 通过。`approval`、`execution`、`reconciliation` 各 3/3，均先观察到数据库返回 COMMIT 成功，再截断确认、从独立连接核对。 |
| [TestWriteReliabilityDebugFlow](../../cmd/server/write_reliability_integration_test.go#L384) | 带库定向 `race` 1/1 通过。4 次真实 API 启动，双账号、审批响应丢失、执行回滚、无模型重启、核对和同键重放；回环草拟模型 2 次、MCP 请求 0 次、Issue INSERT 尝试 3 次，最终 Issue、工具记录和助手消息各 1 行。 |

最初未配置 `DATABASE_TEST_URL` 时后四项均 Skip，不计通过。经 Owner 确认，另建仅监听回环地址的 PostgreSQL 17.12（Homebrew）临时实例，两个独立角色和专用库各自显式注入连接配置。两个库的向量读写排序和公共对象保护预检均 2/2 通过，`public.vector 0.8.7`。第 8.3 节既有 Store 10 项各 3/3、Server 6 项各 1/1，带库定向测试均退出 0，无 Skip。未读取开发 `.env`，未使用开发库或真实模型。

**函数入口实测**：三个独立场景各 1/1 通过。按 `atomic` 覆盖文件的首个基本块分别读取 [B](../../internal/store/approval_execute.go#L50)、[创建原语](../../internal/store/issue_creation.go#L119)和 [C](../../internal/store/run_reconciliation.go#L25)，不以 SQL 行数推算调用次数。

| 独立场景 | `executeApprovalTx` | `createIssueTx` | `ReconcileIssueRun` |
| --- | ---: | ---: | ---: |
| `first_success` | 1 | 1 | 2 |
| `reconcile_only` | 0 | 0 | 2 |
| `late_execution` | 1 | 0 | 2 |

**带库全量回归**：普通与 `race` 分别在独立库执行，按顶层用例统计，子测试不重复计数。

| 命令 | 通过 | 跳过 | 失败 | 退出码 |
| --- | ---: | ---: | ---: | ---: |
| `go test -mod=readonly -p 1 ./... -count=1 -timeout=25m` | 841 | 7 | 0 | 0 |
| `go test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m` | 841 | 7 | 0 | 0 |

两轮均未开启以下外部验证，不计通过：真实模型导入、检索与问答（`TestRealDocumentImportAcceptance`、`TestRealDocumentSearchAcceptance`、`TestRealDocumentAnswerAcceptance`、`TestRealAgentDocumentSearchAcceptance`），真实质量采集及产物评分（`TestRealDocumentAnswerQuality`、`TestDocumentQualityReviewArtifacts`），本项目 Git 仓库只读验收（`TestRealProjectGitReadOnly`）。本阶段核对与写入可靠性用例均未跳过。

回归结束后，两库额外 schema 和其他连接均为 0。临时实例正常退出，已确认集群、临时凭据、测试脚本和覆盖文件所在的专用目录已删除。

**实施自检**（仅限已执行范围，不代替正式审查）：

| 维度 | 结论、证据及后续 |
| --- | --- |
| 代码规范 | 通过。`gofmt` 无输出，新增长函数在关键步骤说明条件、动作和结果。 |
| 逻辑正确性 | 通过。期限与状态组合见 `TestIssueReconciliationEvidence`；真实数据库约束和锁后重读均通过三轮回归。 |
| 异常处理 | 通过。Fake 覆盖提交前取消、未知优先、清理失败和错误脱敏；真实 COMMIT 确认丢失与 HTTP 响应丢失分别验证。 |
| 性能问题 | 源码自检通过。[证据读取](../../internal/store/run_issue_snapshot.go#L120)用单条快照，工具只取前两行；未做数据库性能测试。 |
| 并发安全 | 通过。[锁顺序](../../internal/store/run_reconciliation_integration_test.go#L453)和[跨期竞争](../../internal/store/run_reconciliation_integration_test.go#L509)用有界等待，真实并发定向 `race` 三轮通过。 |
| 安全性 | 通过。无库门禁、严格输入、带库撤权和跨团队隔离、进程 MCP 凭证拒绝及日志脱敏断言通过。 |
| 可维护性 | 通过。复用原审批、协议故障及进程夹具；历史临期单只在测试中首次插入，不关闭保护、不调整已签时间。 |
| 可测试性 | 通过。六个计划入口与额外回环校准均实际运行；用独立覆盖文件、语句级探针和六表快照区分函数入口、写尝试与提交结果。 |

**范围限制**：上述结果只证明本机指定版本的单库行为。历史临期单从合成挂单开始，不代表真实草拟耗时；回环模型不是实际供应商，协议夹具不覆盖所有网络故障。第六阶段整周验收另行安排。
