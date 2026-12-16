# 第六周第二阶段：人工审批系统

- 拟定日期：2026-12-15。修订日期：2026-12-16。代码基线 `main@5a3688e`。本阶段 7 步已实施，[整改后复审通过](../code_review/week6-stage2-approvals.md)。
- 依据：[总体计划第 6 周](agent-v2-mainline-first-17-weeks.md)、[第一阶段写入契约](week6-stage1-create-issue.md)、[团队权限边界](week4-confirmed-boundaries.md)和[协作约定](../../AGENTS.md)。
- 第一阶段已[复审通过](../code_review/week6-stage1-create-issue.md)并提交。已有内部提案、`0010_issue_creation.sql`、包内写入和只读核对原语；没有生产创建 Issue 的入口。本阶段只新增 `0011_approvals.sql`，不改 `0001` 至 `0010`。
- 本文只展开第 2/6 阶段。实施前核对基线；如实际契约有差异，先报告确认。按第 8 节分 7 步推进，每步完成均停等 Owner 确认。

## 1. 目标与非目标

唯一增量：两个不同的已认证账号能在同一团队内完成一次可持久化、可核对、不可改签的 `create_issue` 审批。申请人创建审批单，指定审批人查阅完整内容后同意或拒绝，服务重启后双方仍可查询结果。

**`approved` 只证明审批人同意了这份提案，不代表已创建 Issue。** 本阶段四个接口均不得调用写原语。未配置模型也能完成审批，不调用 Agent、MCP 或外部工单服务。

### 第二阶段方案决策

| 决策 | 建议 |
| --- | --- |
| 审批人 | 申请人显式指定一名本团队启用的 Maintainer 或 Admin，必须与本人不同。没有合格的第二人就不能申请，不给单人团队开自审例外。 |
| 可见范围 | 仅当前仍有资格的申请人和指定审批人可查。其他 Admin 也不能代审或查看；不授予读取私有会话、Run、消息或其他工具结果的权限。 |
| 有效期 | 数据库创建时起 24 小时，固定不续期。到期未决定的单不能再决定；到期前已同意的单保留审批历史，但不能在到期后首次执行。 |
| 审批内容 | 只支持 `create_issue` v1。申请人提交业务参数和候选审批人 ID，服务端验证并固定完整提案。审批人只能针对看到的那份内容做决定，不能改参数或转交。 |

不做列表、待办推送、撤回、改签、多级会签、管理页面、通用审批引擎。暂不修改 `agent_runs`，不接 Workflow、`waiting_approval`、恢复或执行。本阶段手工创建的独立审批单不关联 Run，也不能在后续按相似文案、操作名或客户端提交的 ID 自动挂到某个 Run 上。

## 2. HTTP 与权限契约

### 2.1 四个接口

仅由 `cmd/server` 现有认证业务入口暴露。统一 API Bearer Token，沿用 `Cache-Control: no-store`、`X-Request-ID`、单一请求预算和结束日志。每次操作独立认证，不持有原申请请求或 Token 等待审批。

| 方法与路径 | 请求 | 成功 |
| --- | --- | --- |
| `POST /approvals` | 必填单个 `Idempotency-Key`；JSON 仅含 `approver_user_id`、`arguments` | 首次 `201`，同键同申请重放 `200`，返回原单当前状态 |
| `GET /approvals/{approval_id}` | 无请求体 | `200`，返回可供人工核对的完整提案和当前决定 |
| `POST /approvals/{approval_id}/approve` | JSON 仅含 `binding_hash` | `200`，返回 `approved` 或同一决定的原记录 |
| `POST /approvals/{approval_id}/reject` | JSON 仅含 `binding_hash` | `200`，返回 `rejected` 或同一决定的原记录 |

申请示例（仅合成数据）：

```json
{
  "approver_user_id": "demo-maintainer",
  "arguments": {"title":"合成示例","description":"合成问题描述","kind":"bug"}
}
```

- 路径精确匹配。审批 ID 由服务端生成，`apr_` 加 32 位小写十六进制，独立于操作 ID、Issue 编号和请求 ID。拒绝非法 ID、额外路径段和尾斜杠。四个接口都拒绝查询参数。
- POST 复用[严格 JSON 读取](../../internal/httpapi/request_decode.go)，要求 `application/json`、最多 16 KiB、单一对象，拒绝未知、重复、大小写变体、缺失、`null` 和错误类型。嵌套 `arguments` 以 `json.RawMessage` 保留，交第 2.3 节的纯解析函数独立执行 8 KiB 上限、精确键名和字段校验。不能重新序列化后再检查大小。
- 仅创建要求幂等键。先检查 `len(r.Header.Values("Idempotency-Key")) == 1`，再把唯一值传给 [parseIdempotencyKey](../../internal/httpapi/runs.go)。缺失、重复（即使值相同）、空值均拒绝；不能照搬 Run 调用处的 `Header.Get`，也不改变既有 Run 行为。
- `approver_user_id` 沿用[团队成员接口](../../internal/httpapi/team_members.go)的精确 ID 规则，最多 4096 字节、不修剪。由申请人在 HTTP 外层提供候选，不是模型参数，也不是审批操作者身份。可由对方通过 `/auth/me` 提供自己的 ID，不增设账号搜索。
- 同意与拒绝由路径决定。`binding_hash` 是详情返回的 64 位小写十六进制值。拒绝提交 `approved`、`status`、操作者、参数补丁、工具版本、有效期、租户或 Run ID。不能用创建接口直接写入同意事实。
- 成功统一显式映射 `request_id` 与 `approval`。基础字段为 `approval_id`、`status`、`created_at`、`expires_at`、`decided_at`（未决定为 `null`）。创建另返回 `created`，决定另返回 `changed`，重放均为 `false`。不返回“已执行”标志。
- 仅授权详情额外返回 `tenant_id`、`requester_user_id`、`approver_user_id`、`decided_by`、`binding_hash` 和 `proposal`。提案展示操作 ID、工具名与版本、目标及前提、Issue 编号、完整标题、描述、类型、初始状态、未指派事实和固定高风险提示。时间按 UTC 输出。只返回明确列出的字段，不序列化整行、凭证、幂等键或申请人的上下文。

### 2.2 谁能做什么

| 操作 | 入口角色检查 | 事务内资源检查 |
| --- | --- | --- |
| 创建及重放 | 第一阶段 `OperationRequestCreateIssue`，Developer、Maintainer、Admin | 当前申请人有效。新建时另验目标审批人当前有效、同团队、具备审批资格、不是本人。 |
| 查详情 | 新增 `OperationReadApproval`，Developer、Maintainer、Admin | 仅本人申请且仍可申请，或本人受指派且仍可审批。无关成员即使是 Admin 也不返回内容。 |
| 同意或拒绝 | 新增 `OperationDecideApproval`，Maintainer、Admin | 必须是指定审批人、账号启用且仍有本团队权限，禁止自审。首次同意另复查申请人及目标前提；拒绝不因申请人失权或目标已占用而被阻止。 |

身份键只来自认证 Context。`auth.Authorize` 是入口检查，不能代替数据库复查。申请人无权替审批人决定；审批人被移除、禁用、降级后，旧 Token 不能继续审批。角色变化不自动改派。当前权限按请求重新判定，不承诺追踪期间所有成员变更历史。

### 2.3 第一阶段能力的拆分与复用

当前 [PrepareCreateIssue](../../internal/tool/create_issue.go) 把解析、复查和双 ID 生成串在一起。手工申请必须在事务内查重后才能分配 ID，不能把整个函数搬入事务，也不能让 Store 反向导入 `tool` 或 `auth`。

| 位置 | 本阶段契约 |
| --- | --- |
| `tool.ParseCreateIssueArguments` | 从 `prepareCreateIssue` 拆出纯解析函数，只返回经校验的标题、描述、类型。沿用 `decodeArguments`、UTF-8、NUL、非空白、标题 200 字符、描述 4096 字节和类别约束。失败只返回安全的 `ErrInvalidArguments`，不查身份、不读随机源、不访问数据库。HTTP 与原提案入口共用；不接入模型。 |
| `auth` 与 `tool.PrepareCreateIssue` | 保留原函数签名、`CreateIssueProposal`、错误分类与格式化脱敏。仍按解析、`Recheck`、`WithIdentity`、`Authorize`、构造双 ID 提案的顺序执行；保留按调用注入随机源的测试能力。审批 HTTP 使用现有认证门禁，身份键来自 Context，Store 在事务内复查当前权限，不另开连接调用 `Recheck`。 |
| `store` | 将双 ID 生成及 `CreateIssueRequest` 构造放在 `issue_creation.go` 的无写入构造函数中，供 Tool 与审批创建共用。输入仅为可信身份键、三项业务字段及按调用传入的随机源；固定 `open`、未指派、版本 1，复用 `validateCreateIssueRequest`。构造函数不接收事务或批准标志，不证明已授权。审批创建另在包内生成 `apr_` ID。 |

生产使用 `crypto/rand.Reader`，操作、Issue 和审批各独立读取 16 字节，分别编码为 `op_`、`NEW-`、`apr_` 加 32 位小写十六进制。任一读取失败都不返回部分结果、不落单、不换号重试；保留可解包原因，不回显诊断。禁止包级可变随机源或生产测试开关。只复用数据构造，不新增导出写方法。

## 3. 持久化与不可变绑定

### 3.1 `approvals` 表

新增 `internal/store/migrations/0011_approvals.sql`，只新增本阶段所需的审批表、约束及该表专用的变更保护。保留历史迁移原文和校验和，不插入示例审批，不建通用快照或事件表。除 `assignee`、`decided_by`、`decided_at` 外，以下列均显式 `NOT NULL`；不能依赖 `CHECK` 拒绝空值。

| 字段组 | 约束 |
| --- | --- |
| `tenant_id`、`approval_id` | 复合业务键 `approvals_id_uq`，团队外键；所有业务读写同时限定团队。下述复审修正用精确等值排斥约束替代原 B-tree 主键。 |
| `requester_user_id`、`approver_user_id` | 非空且不同，分别引用 `users(id)`。不级联删除，不引用可被移除的成员行。 |
| `idempotency_key`、`operation_id` | 分别唯一于 `(tenant_id, requester_user_id, idempotency_key)` 和 `(tenant_id, operation_id)`，约束分别命名 `approvals_request_key_uq`、`approvals_operation_uq`。键为规范化后的 1 至 128 字节可见 ASCII；操作、审批及 Issue 编号严格遵循第 2.3 节格式。 |
| `tool_name`、`tool_version`、`target_kind`、`require_absent` | 固定 `create_issue`、`1`、`local_issue`、`true`。目标是本团队、给定编号、创建时必须不存在的本地 Issue。 |
| `issue_id`、`title`、`description`、`kind`、`initial_status`、`assignee` | 类型化列，沿用第一阶段格式和上限，初始 `open`、负责人为 `NULL`。审批单不外键引用尚未创建的 Issue，也不占用 `issues` 的编号。 |
| `created_at`、`expires_at`、`binding_hash` | 同一数据库时点生成，`expires_at = created_at + interval '24 hours'`。时间为 `timestamptz`，摘要固定格式。 |
| `status`、`decided_by`、`decided_at` | 存储 `pending`、`approved`、`rejected`。待审时决定字段均为空；已决定时二者非空，决定人等于受指派账号，`created_at <= decided_at < expires_at`。显式处理 SQL `NULL`。 |

复审修正：合法长团队 ID 与其他字段合并后可能超过 B-tree 索引行上限。三个非空业务键分别使用 `EXCLUDE USING hash`，用完整 `text[]` 的等值比较约束唯一性。哈希仅定位候选，不能用摘要代替字段相等；不截短身份或幂等键，不额外保存代理键。没有可供外键直接引用的 B-tree 主键。移除没有独立查询用途的参与者索引。查询用相同的数组等值条件，保留指定人和权限检查。

约束之外增加本表专用触发器：插入仅允许 `pending`；更新仅允许一次从 `pending` 到同意或拒绝，逐列保护所有非决定字段，拒绝改签、改参数、改期限、终态重写及删除。相同决定重放走读路径，不执行空更新。防止应用误写，不声称能防掌握数据库管理权限者篡改或伪造身份。

### 3.2 绑定与复核

1. 只使用服务端构造的完整类型化提案。锁后从数据库一次取创建时点并据此计算到期时点，按数据库实际微秒精度生成绑定后一次插入，不先写空摘要再补。风险由 `create_issue` v1 固定为高风险，不接受外部风险值。
2. 按以下顺序编码共 18 项，**域也带长度前缀**：`issue-approval-binding-v1`、`tenant_id`、`approval_id`、`requester_user_id`、`approver_user_id`、`operation_id`、`tool_name`、`tool_version`、`target_kind`、`require_absent`、`issue_id`、`title`、`description`、`kind`、`initial_status`、`assignee`、`created_at`、`expires_at`。不含幂等键、决定字段或请求上下文。
3. 每项写入 8 字节大端无符号整数表示的内容字节数，再写内容，不加字段名、分隔符或结束符。文本为原始 UTF-8；版本为十进制 ASCII，布尔为 ASCII `true`，时间为 UTC Unix 微秒十进制 ASCII，数字不补零。`assignee` 只接受 SQL NULL，编码为长度 1 加单字节 `0x00`，不能用空串或文本 `null` 代替。对拼接结果做 SHA-256，输出 64 位小写十六进制。仅复用 [Issue 哈希](../../internal/store/issues.go)的长度前缀写法，不复用其摘要或直接哈希 JSON。
4. 详情、重放和决定均先确认调用者有权访问，再检查存量字段、状态组合，按原绑定规则重算摘要并与存量值比较。决定时另比对客户端 `binding_hash`。摘要不是授权凭据，不能代替完整提案；以后执行也不得从 Prompt 或摘要重新生成参数。

**固定测试向量**（合成数据，数组只用于展示各项输入；`\n` 解码为一个换行，`null` 按上文编码）：

```json
["issue-approval-binding-v1","issue-team","apr_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","issue-user","reviewer","op_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","create_issue","1","local_issue","true","NEW-cccccccccccccccccccccccccccccccc"," 合成测试 ","第一行\n第二行","bug","open",null,"1700000000123456","1700086400123456"]
```

编码后共 `405` 字节，预期 SHA-256 为 `d7396c7b65e8df7429cb9a1f718954a64163099d1e590d306618963ad772fb92`。测试直接使用这一常量，不用被测函数生成期望值。

### 3.3 历史可核对性与当前可执行性

- `0011` 只允许写入 v1。历史校验按记录原有的字段规则与摘要域进行，不以“当前是否允许新执行”替代完整性检查。未来 Workflow 使用独立域，不重算手工单摘要，本阶段不加 Run 字段或版本注册表。
- 已知规则且绑定有效，但版本不再可执行时，授权详情、创建重放、已决定的同向重放仍可核对；未过期的待审单仍可拒绝。首次同意返回 `409 APPROVAL_PRECONDITION_FAILED`，不改变状态。用确定性单测区分此分支，不为测试放开数据库版本约束。
- 非法、无法按已知规则验证的版本或摘要损坏属于存量异常，返回 `500 INTERNAL_ERROR`，不交付正文、不决定、不回退默认版本。能核对的历史决定不因版本停用而失效，也不等于取得执行许可。

## 4. 状态机与调用链

```text
创建 -> pending -> approved   (指定审批人同意)
                -> rejected   (指定审批人拒绝)
                -> expired    (未决定且数据库时钟已到期限，查询派生)
```

`expired` 是由持久化的 `pending + expires_at` 得到的对外状态，不启动后台任务，也不让 GET 更新数据库。以锁等待结束后的数据库时间为准，等于到期时点也拒绝。已决定记录不改为 `expired`；历史同意不是永久执行许可。

| 当前状态 | 请求 | 结果 |
| --- | --- | --- |
| 未过期 `pending` | 合法同意或拒绝 | 原子记录一次决定，`changed=true`。 |
| 已同意或已拒绝 | 同一合法审批人、同一绑定、相同决定 | `200`，`changed=false`，保留原决定时间，不再检查首次同意所需的目标空闲条件，不触发执行。 |
| 已同意或已拒绝 | 相反决定 | `409 APPROVAL_ALREADY_DECIDED`，不覆盖。 |
| `expired` | 授权及绑定均通过后的任一决定 | `409 APPROVAL_EXPIRED`，不续期、不改变原提案。 |

### 4.1 创建与重放

```text
认证门禁 -> 校验幂等键、审批人 ID 和原始业务参数 -> 锁团队 -> 按团队、申请人和键预查
  -> 命中：锁定并复查申请人 -> 重读原单、校验绑定并比对申请内容 -> 返回原单或冲突
  -> 未命中：按 ID 排序锁定双方账号 -> 同序复查双方成员和资格 -> 生成提案和审批 ID
            -> 检查目标 -> 固定时间与绑定 -> 插入 pending -> 明确提交后才返回 201
```

- 去首尾空白后的幂等键与 Run 使用独立去重空间。重放按原审批人 ID 和解码后 `title`、`description`、`kind` 逐项比较，字段顺序不影响相等，正文空白差异属于不同内容。
- 预查仅用于确定所需锁，不对外暴露是否命中。不要先锁申请人再补锁排序靠前的审批人。仅 `23P01` 且约束为 `approvals_request_key_uq` 时，先回滚，再在原预算内开新事务重新授权并按原键核对一次；查无原单时不得重新插入。审批 ID、操作 ID 冲突及其他数据库错误均不能当作重放成功。
- 创建路径只调用纯解析函数，不能在查重前调用 `PrepareCreateIssue`。仅未命中且双方资格通过后构造双 ID 和审批 ID。命中、绑定冲突、核对和决定都不得重新生成三种 ID；不得为重放重置期限或创建第二单。
- 原申请人仍有资格时，同键同内容即使已决定、已过期或审批人后来失权，也只返回原单当前状态。修改参数、指定人或重新申请要使用新键，并重新走全部授权检查。旧键随单保留，不自动释放。

### 4.2 查询与决定

```text
认证门禁 -> 锁团队 -> 受限预查参与者 -> 顺序锁账号、成员 -> 复查操作者 -> 锁审批行并重读
  -> 详情：核对可见范围和完整绑定 -> 计算当前状态 -> 返回人工核对所需字段
  -> 决定：核对指定人、存量绑定和提交摘要 -> 处理重放、相反决定及过期
            -> 仅首次同意检查申请人、版本和目标 -> 条件更新 -> 提交 -> 返回决定
```

1. 使用 `READ COMMITTED` 短事务。先锁团队（写请求 `FOR NO KEY UPDATE`，详情 `FOR SHARE`），受限预查仅取必要标识。按[成员管理](../../internal/store/team_members.go)的 ID 字典序去重锁账号 `FOR SHARE`，再同序锁当前团队成员 `FOR SHARE`，最后锁审批行（决定 `FOR UPDATE`，详情和命中重放 `FOR SHARE`）。锁后用新语句重读，按数据库当前时间派生状态。不得持审批锁再反向锁团队或补锁账号。
2. 新申请和同意请求预先按序锁双方，保留申请人资格检查结果，只有新申请和首次同意要求其有效。详情、创建重放和拒绝只要求操作者当前有相应资格。同意重放不因申请人后来失权、版本停用或目标被占用而改写历史。指定审批人本人失权后同意、拒绝及决定重放均不允许。
3. 决定使用条件 `UPDATE ... RETURNING`，同时限定团队、审批 ID、指定审批人、绑定、`pending` 和未过期。所有锁与前提检查后在更新语句中一次取 `clock_timestamp()`，同时用于期限比较和 `decided_at`，不能使用事务开始时间。零行更新复核真实原因，绝不推断成功。
4. 并发同意与拒绝只能有一个生效；任何重放都先重新授权、核验绑定。沿用 `PersistenceTimeout` 和更短的 Store/父级预算，不等待人工输入。审批 Store 自行管理事务，不能依赖第一阶段 `_test.go` 中的事务所有者。提交前取消不发送 `COMMIT`；明确提交、已知回滚和提交未知分开处理。独立 5 秒清理，保留可解包的原始原因及清理异常，提交未确认不交付暂定结果。

### 4.3 与 Issue 写入共用的检查

- 从 [issue_creation.go](../../internal/store/issue_creation.go) 及成员维护现有逻辑中只复用确实共用的团队和账号锁、角色判断、编号占用检查。将“锁定、读取当前角色”与“是否允许此操作”分开；第一阶段只读核对仍用单条语句快照，不能为复用改成多次查询或加写锁。
- 新申请及首次同意在同一事务内检查 `issues` 的 `(tenant_id, issue_id)` 和 `(tenant_id, create_operation_id)`。编号检查包含 `seed` 与 `created`，只取占用事实，不返回正文。新生成的 ID 撞号按内部生成冲突终止；首次同意时已占用按前提变化处理。审批不预留编号，不替代执行时复查。
- 第一阶段真实写入仍先按原操作核对完整绑定，匹配时返回原结果，不能先用“目标必须为空”拒绝合法重放。审批不得调用 `createIssueTx` 后回滚试写，不增加 `dryRun`、`approved` 布尔旁路，也不提前实现 Workflow 恢复事务。

## 5. 失败路径

| 场景 | 对外行为 |
| --- | --- |
| 路径未匹配、方法错误、媒体类型错误、外层超限、其余输入非法 | 沿用 `404`、`405 + Allow`、`415`、`413`、`400 INVALID_REQUEST`。认证前不读业务正文。 |
| 无效 API 凭证、MCP Token、账号禁用、成员移除、当前角色不足 | 沿用 `401 + WWW-Authenticate: Bearer` 或对应 `403`；查库故障不能冒充权限不足。 |
| 指定本人、候选账号不存在、非本团队、禁用或无审批资格 | 自审 `403 SELF_APPROVAL_FORBIDDEN`；其余候选不可用统一 `404 APPROVER_NOT_AVAILABLE`，不透露跨团队账号信息。 |
| 入口角色合格但单不存在、跨团队、无关参与者或非指定人代审 | `404 APPROVAL_NOT_FOUND`，不透露审批是否存在及决定。具备决定角色的申请人审批本人单按自审拒绝。 |
| 同键不同请求、提交的摘要不匹配 | `409 IDEMPOTENCY_CONFLICT`、`409 APPROVAL_BINDING_MISMATCH`，不返回原值。 |
| 首次同意时申请人失权、版本不可用、目标已变化 | `409 APPROVAL_PRECONDITION_FAILED`，内部区分原因；保持待审，不替换目标，不当成已拒绝或已执行。 |
| 存量绑定损坏、非法状态、ID 生成失败或撞号、未另行分类的数据库故障 | `500 INTERNAL_ERROR`，不返回部分结果，不用客户端重传修复。 |
| 提交前整请求超时或客户端取消 | `504 REQUEST_TIMEOUT` 或按原取消约定不写响应，不能吞掉底层错误。 |
| 提交结果不确定 | 可响应时优先 `500 APPROVAL_COMMIT_UNKNOWN`。创建方用同键同内容核对；决定方按原 ID 查详情。未确认前不换键、不自动重放决定，查不到不代表已回滚。 |

**多种错误同时存在时，按以下顺序处理：**

1. 路径和方法 -> API 认证 -> 入口角色 -> 查询参数与请求体规则、创建幂等头、参数或摘要格式。Developer 尝试决定本人单时先返回 `403 PERMISSION_DENIED`，不查单。摘要格式非法是 `400`，下文摘要不符指格式合法但值不符。
2. 事务内先复查操作者当前账号、成员和角色。创建命中原键时校验原单及申请内容，改指定人也属于 `409 IDEMPOTENCY_CONFLICT`，不探测新候选人；仅新申请检查自审和候选资格。
3. 详情或决定先核对参与关系。具备决定角色且确认是申请人本人时返回 `403 SELF_APPROVAL_FORBIDDEN`；无关人员、跨团队或无单统一 `404`。指定人降为 Developer 后不再具备审批详情访问资格，查别人的单按 `404`，决定则由门禁返回 `403`。
4. 合法参与者先校验存量完整性，再比对提交摘要。摘要不符优先于终态或过期；匹配才处理终态同向重放或反向冲突。未决定时先判过期，再判断首次同意前提，条件更新仍须检查期限。拒绝不检查申请人资格、版本可执行性或目标空闲。
5. 已发送 `COMMIT` 且无法确认结果时，先识别 `APPROVAL_COMMIT_UNKNOWN`，不能被错误链中的超时或取消覆盖。创建只允许客户端用原键同内容重发，决定只查详情；服务端不自动重试。响应无法送达也不推断事务回滚。

只允许在已授权详情成功响应中交付人工审阅所需的完整提案。日志、错误、测试失败输出及格式化不得包含正文、摘要原值、工具参数、凭证、DSN、幂等键或数据库诊断。沿用统一错误结构，不用 `run_id` 冒充审批 ID。

## 6. 拟改动文件

| 文件 | 职责 |
| --- | --- |
| `internal/auth/authorization.go` | 查询和决定的静态角色矩阵。 |
| `internal/store/migrations/0011_approvals.sql` | 新表、外键、唯一约束、状态合法性及专用不可变保护。 |
| `internal/store/approvals.go`、`approval_create.go`、`approval_tx.go`、`approval_decisions.go` | 类型化记录、绑定、创建、查询、决定、锁及提交分类。无通用状态机或新的仓储层。 |
| `internal/tool/create_issue.go`、`internal/store/issue_creation.go` | 按第 2.3 节拆分纯解析、双 ID 构造，按第 4.3 节共用无写入检查。保持原提案、幂等写入及只读核对契约，不开放写原语。 |
| `internal/httpapi/approvals.go`、`handler.go`、`authorization_gate.go`、`business_dispatch.go` | 精确路由、最小 `approvalStore`、请求和响应、稳定错误映射。只接认证业务分派，旧 `Handler.ServeHTTP` 不提供旁路。 |
| `cmd/server/main.go` | 仿成员 Store 显式传入同一 `storeDB`。`NewAuthenticationHandler` 必须检查审批依赖；禁止未装配仍放行业务或可选参数绕过。 |
| `README.md`、本文 | 实施后同步迁移版本、四个接口、权限、错误与验证结果，明确审批不会写 Issue。 |

最后一步新增 `internal/store/approvals_test.go`、`internal/store/approvals_integration_test.go`、`internal/httpapi/approvals_test.go` 和 `cmd/server/approvals_integration_test.go`，补充 `internal/tool/create_issue_test.go`、`internal/store/issue_creation_test.go`、`internal/auth/authorization_test.go` 及路由、构造器测试。按 `rg -l 'NewAuthenticationHandler\(' --glob '*.go'` 逐个适配现有测试调用点，包括 `cmd/server/error_logs_integration_test.go`。不得只给生产传参数而让回归夹具走别的构造器。

全量迁移断言由 10 改为 11，核对 `internal/store/` 下 `store_test.go`、`postgres_integration_test.go`、`identity_migrations_integration_test.go`、`issues_integration_test.go`、`git_repositories_integration_test.go`、`error_logs_integration_test.go` 以及 [issue_creation_integration_test.go](../../internal/store/issue_creation_integration_test.go) 基线第 340 行。只更新执行全部迁移后的数量与版本清单；保留第 306、336 行的 `0009` 起点和 `0010` 故障回滚断言、历史校验和、种子哈希及第一阶段全部 11 组场景。另测从 `0010` 升至 `0011` 失败回滚后仍为 10。

## 7. 测试与验收

| 分组 | 必须给出的证据 |
| --- | --- |
| 确定性单测 | 精确匹配第 3.2 节向量，逐字段变更、跨单混用、NULL 与空串、微秒及到期等号；覆盖第 3.3 节两类版本故障。纯解析与原提案对相同输入给出一致的业务字段或校验错误，中文和空白不改写；三次随机读取分别失败均无部分结果。 |
| HTTP 与权限 | 两团队四角色、同人跨团队角色差异、其他 Admin、无权指定人、自审、旧 Token 遇降级/移除/禁用、MCP Token、无模型、缺依赖、错误方法、畸形 ID、嵌套重复键和伪造字段、超限及慢请求。补测重复同值/异值幂等头、角色不足且自审、非指定人且错摘要、错摘要且过期、过期且目标已占用，逐项断言第 5 节状态码与错误码。错误和日志脱敏，授权详情完整可核对。 |
| 迁移与约束 | `0010` 带种子和已创建记录升级、重跑、并发和失败回滚；旧数据不变。直接 SQL 尝试越过待审、改写任一绑定字段、伪造决定人、终态回退、删除和半空状态均失败。 |
| 创建及重放 | 8 路同键同内容并发，恰好 1 次新增、7 次重放、库内 1 行，共 1 套三种 ID，时间与摘要一致。按调用注入计数随机源，核对重放和同键异内容冲突的三种 ID 生成增量均为 0，不统计 HTTP 请求 ID。不同申请人或团队可复用键；另验各唯一约束的精确分类、哈希碰撞下不同申请的独立创建与重放。 |
| 决定与竞争 | 8 路同意仅 1 次 `changed=true`、7 次 `false`。另单 1 次同意与 1 次拒绝竞争，仅 1 次生效、另 1 次 `409 APPROVAL_ALREADY_DECIDED`，原决定人和时间不变。终态重放在过期、申请人失权或目标变化后不重新检查首次同意前提。 |
| 锁与撤权 | 独立事务控制先后，确认真实排队。审批人先失权则不能决定或重放；申请人先失权或目标被占用则首次同意失败、仍可拒绝。锁等待跨过期限返回 `409 APPROVAL_EXPIRED`，不写决定字段。保留第一阶段先写后撤权、先撤权后写、只读核对回归。 |
| 提交与错误 | 真实回滚、锁超时和有界清理。测试包装事务模拟真实提交后丢失确认，叠加超时验证未知分类优先。创建用原键取回、决定用详情核对，原行唯一、提交各 1 次、自动重试 0 次。区分模拟断连与真实网络验证。 |
| 真实进程 | `TestApprovalDebugFlow` 用独立登录的两个账号创建、读取、重启后同意、重放、反向冲突；另单拒绝、过期及未授权读取。核对 `approvals` 行及决定时间，前后比对 `issues`、Run、消息和工具记录，并检查审批链没有写原语调用点。 |
| 长团队 ID 回归 | `TestApprovalLongTenantIDs` 用难压缩的 32、2600、2640、2656 字节团队 ID，分别配合 1 和 128 字节申请键。真实登录后逐组验证申请、原键重放、同键异内容冲突、详情、同意及持久化。 |

过期测试用隔离库夹具插入创建时间已早于 24 小时前的合法 `pending` 单，按该记录的实际时间生成正确绑定，不改已落库字段、不增加生产时钟开关。锁等待跨到期用例由持锁事务和数据库时钟的有界轮询同步，确认请求确实排队后再越过期限；等于期限的精确边界另用确定性单测覆盖。

验收既要看到合法的同意和拒绝，也要看到非法操作被拒绝。只展示数据库行数不变不能证明写工具未被调用；核对生产调用链，并在隔离 schema 完成夹具初始化后给 `issues` 安装仅测试用的语句级写探针，用独立序列记录尝试，即使事务回滚也能发现。先用对照写验证探针会计数，再核对四个审批接口的计数增量均为零。真实登录和数据库验证不等于人工操作已实际发生，自动化用两个独立账号模拟双方。Owner 可用两个真实登录会话手工复演。

## 8. 实施步骤

前 6 步只实现生产逻辑、运行相关已有测试和必要静态检查，记录待补项；新增与调整的测试全部留到第 7 步。每步汇报改动、实测结果和遗留项后停等确认。

| 步骤 | 实施内容 | 本步检查及待补用例 |
| --- | --- | --- |
| 1 | 核对 `5a3688e`，拆出纯参数解析及 Store 双 ID 构造，保持原提案入口，增加审批角色操作。 | 复跑授权、提案和随机源已有测试；记录纯解析无副作用和跨团队权限。 |
| 2 | 落地 `0011`、绑定编码、状态校验，分开历史完整性与当前执行资格。 | 复跑迁移与 Issue 用例；记录迁移数的实际失败及待补固定向量、约束测试。 |
| 3 | 复用锁与只读前提检查，按查重结果分配 ID，完成创建、重放、受限查询及审批提交分类。 | 复跑 Store 既有回归；记录并发创建、重放零发号、提交未知与过期派生。 |
| 4 | 完成同意和拒绝、条件更新、锁后复查，复用审批提交分类。 | 检查锁顺序、事务清理及写入口隔离；记录争用、撤权和故障测试。 |
| 5 | 实现 HTTP 双层解析、单一幂等头校验、响应投影和第 5 节错误优先级。 | 复跑已有 HTTP 输入、预算和日志用例；记录组合错误及决定绑定。 |
| 6 | 一次接入认证路由、必需依赖和服务器，更新实际使用文档。 | 构建生产程序。构造器签名变化造成的旧测试编译失败照实记录，不加兼容绕过。 |
| 7 | 统一适配既有夹具和迁移断言，补齐第 7 节测试并执行第 9 节。 | 回填实际验证、失败与限制，按八维度自检，正式审查另等安排。 |

## 9. 验证命令

沿用[第一阶段第 8 节](week6-stage1-create-issue.md)的环境隔离和完整回归要求，不读取开发 `.env`、不打印连接串、不调用真实模型。每次停等后重新设置变量，分条记录退出码。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
git status --short --branch
rg -n 'NewAuthenticationHandler\(' cmd internal -g '*.go'
rg -n '\b(createIssueTx|commitCreateIssue|reconcileCreateIssue)\b' cmd internal -g '*.go' -g '!*_test.go'
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/auth ./internal/tool ./internal/store ./internal/httpapi ./cmd/server -count=1 -timeout=10m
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

仅使用显式导出的回环专用测试库、随机隔离 schema 和 `public.vector 0.8.7`。预检失败即停。审批 Store 和进程测试按入口定向执行，避免其他测试通过掩盖遗漏。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegrationApprovals$' -count=3 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegrationCreateIssue$' -count=3 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^(TestApprovalDebugFlow|TestApprovalLongTenantIDs)$' -count=1 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^(TestTeamMembershipManagementDebugFlow|TestIntegrationBusinessAuthorization)$' \
  -count=1 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
```

验收逐名核对 `=== RUN` 与最终 `--- PASS`：两项 pgvector 预检各 1 次，两个 Store 入口各 3 次（每轮审批与第一阶段各 11 组，审批另核对 `unique_conflict/hash_collision` 及 `retired_version`），四个进程入口各 1 次。定向入口或必测子场景缺失、`no tests to run`、Skip、失败都不能判通过；仅有退出码 0 或 `-list` 不算证据。核对上面的生产代码搜索结果及实际调用链，确认四条审批路径都没有 Issue 写入调用，并分别记录写探针增量为 0。

核对未跟踪文件、格式、进程退出及隔离数据清理。分列 Fake、真实 PostgreSQL、进程、模拟故障、手工复演、Skip 与未执行项。本阶段只验收审批；不据此声称写入和 Workflow 恢复已通过。

### 第 1 步实施记录（2026-12-16）

- 复核基线 `5a3688e`，第一阶段提交内容与审批方案前提一致。
- `internal/tool/create_issue.go`：
  - 新增纯函数 `ParseCreateIssueArguments`，只做 8 KiB/UTF-8/精确键/字段边界校验，不查身份、不生成 ID；
  - 保留 `PrepareCreateIssue` 原签名，内部改为“纯解析 → 身份复查 → Store 构造 → 提案”；
  - 移除包级可变随机源；测试通过 `prepareCreateIssue` 的按调用 `io.Reader` 注入。
- `internal/store/issue_creation.go`：
  - 新增 `NewCreateIssueRequest`，按调用传入随机源生成双 ID、固定 `open`/版本 1，不查身份、不开启事务、不写库；
  - 随机源失败保留 `ErrCreateIssueIDGeneration` 分类和原始原因，不回退时间戳；
  - 原写原语和请求校验未改变行为。
- `internal/auth/authorization.go`：
  - 新增 `OperationReadApproval`（Developer/Maintainer/Admin）；
  - 新增 `OperationDecideApproval`（Maintainer/Admin）。
- 调整既有提案测试夹具：不再引用被移除的内部 `createIssueArguments`，改用 JSON object；没有删除测试或放宽断言。
- 未新增审批表、HTTP 路由、事务写入或决定逻辑；第 2 步起实现。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/auth ./internal/tool ./internal/store ./internal/issue`（无库） | 通过。 |
| `go vet ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 纯解析无副作用、审批新操作四角色/跨团队断言 | 已在实现中保持无副作用；新增矩阵断言按方案留第 7 步。 |

未提交。第 1 步完成后停等 Owner 确认，不自动实施第 2 步。

### 第 2 步实施记录（2026-12-16）

- 新增 `internal/store/migrations/0011_approvals.sql`：
  - `approvals` 表、团队/用户外键、审批/操作 ID 格式、v1 工具/目标/未指派约束；
  - 24 小时到期、绑定摘要格式、状态与决定字段互斥；
  - `(tenant_id, requester_user_id, idempotency_key)` 和 `(tenant_id, operation_id)` 唯一；
  - 专用触发器只允许 `pending` 插入、一次 `pending -> approved/rejected`，保护全部绑定字段、禁止删除和伪造决定人。
- 新增 `internal/store/approvals.go`：
  - `Approval` / `ApprovalBinding` 类型化投影；
  - 18 项长度前缀绑定编码，`assignee NULL` 编码为长度 1 的单字节 `0x00`；
  - `ValidateApproval` 核对完整绑定、摘要、状态/决定组合；
  - `ApprovalStatusAt` 以数据库时间派生 `expired`，等于到期时点即过期。
- 固定向量探针（临时执行后移除）得到预期 `405` 字节摘要：
  `d7396c7b65e8df7429cb9a1f718954a64163099d1e590d306618963ad772fb92`。
- 未实现创建、查询、决定、HTTP、随机审批 ID 生成或生产路由；第 3 步起实现。
- 未新增正式测试（按方案第 7 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `0011` 应用后 `TestIntegrationCreateIssue` | 原记录为通过；前 6 步复测时 `upgrade` 失败，见文末。 |
| `go test ./internal/store` | 失败：迁移数旧断言仍为 10；四个升级快照夹具未包含 0011 新表/函数。均为待第 7 步适配。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-16）

- 新增 `internal/store/approval_create.go`：
  - `CreateApprovalRequest` / `CreateApprovalResult`；
  - `CreateApproval`：团队锁、申请键受限预查、重放申请人复查、按用户 ID 排序锁双方、申请人/审批人资格检查、目标/操作占用检查、三 ID 生成、数据库时钟固定 24 小时、18 项绑定摘要、pending 插入、提交分类；
  - 同键重放不重新生成 ID，不重置期限；参数/指定人不同返回幂等冲突；
  - `GetApproval`：团队锁、当前操作者账号/成员复查、仅申请人和指定审批人可见，其他成员统一未找到；
  - `commitApproval`：明确失败与提交未知分开；提交未知不重试；
  - `ErrApproval...` 分类（不存在、幂等冲突、双方不可用、自审、目标占用、ID 生成、提交失败/未知）。
- 新增 `Approval` 的 `RequestKey` 字段，仅用于 Store 重放，不进入绑定摘要和对外投影。
- 复用第一阶段的团队/账号锁、角色判断、双 ID 构造和目标检查；没有调用 `createIssueTx`。
- 未实现同意/拒绝、HTTP、决定锁和过期更新；第 4～6 步实现。
- 未新增正式测试（第 7 步）；先做编译/回归检查。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `TestIntegrationCreateIssue`（隔离库，含 0011） | 原记录为通过；前 6 步复测时 `upgrade` 失败，见文末。 |
| `go test ./internal/store`（无库） | 仅 `TestEmbeddedMigrationsAreUsable` 旧计数 10→11 失败，待第 7 步。 |
| `gofmt` / `git diff --check` | 干净。 |
| 并发创建/重放零发号/提交未知/查询受限正式断言 | 第 7 步补。 |

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-16）

- 新增 `internal/store/approval_decisions.go`：
  - `DecideApprovalRequest` / `DecideApprovalResult`；
  - `DecideApproval`：团队锁、参与关系预查、指定审批人检查、按决定类型锁审批人（首次同意另锁申请人）、`FOR UPDATE` 重读、摘要/终态/期限判断；
  - 终态同向重放返回 `changed=false`，相反决定返回 `ErrApprovalAlreadyDecided`；
  - 首次同意检查申请人当前资格、目标/操作占用；拒绝不因申请人失权或目标变化受阻；
  - 条件 `UPDATE ... RETURNING` 同时限制指定审批人、绑定、pending 和未到期，CTE 只取一次数据库时钟；
  - 零行更新重读并分类为已决定/过期/前提失败，不推断成功；
  - 提交复用 `commitApproval`，未知结果不重试。
- 新增 `readApprovalForUpdate`；决定路径不再使用无锁读取或 `FOR SHARE` 冒充写锁。
- 通过临时隔离库探针验证创建 → 受限查询 → 同意链路（探针已移除，正式测试留第 7 步）。
- 未实现 HTTP、响应投影、过期派生接口和真实进程测试。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| 临时隔离库创建/查询/同意探针 | 通过。 |
| `TestIntegrationCreateIssue` | 原记录为通过；前 6 步复测时 `upgrade` 失败，见文末。 |
| `go test ./internal/store` | 仍仅旧迁移计数 10→11 失败，待第 7 步。 |
| `gofmt` / `git diff --check` | 干净。 |
| 并发同意/拒绝、撤权、锁等待、提交未知正式断言 | 第 7 步补。 |

未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-16）

- 新增 `internal/httpapi/approvals.go`：
  - 创建请求精确字段 `approver_user_id` + `arguments`；`arguments` 保留为 RawMessage 后交 `ParseCreateIssueArguments`，不使用重新序列化；
  - 创建必须恰好一个 `Idempotency-Key`，重复同值也拒绝；先检查 `Header.Values` 再调用 `parseIdempotencyKey`，不改变 Run 行为；
  - 四个操作均拒绝查询参数；GET 拒绝非空 body；修复后在路由匹配时校验审批 ID，摘要在读取后校验；
  - 成功响应统一 `request_id` + `approval`，创建 `created`、决定 `changed`，详情额外返回提案和参与者字段；
  - 审批 ID/摘要/正文不进入错误、日志或摘要字段；
  - Store 错误映射为自审、审批人不可用、未找到、幂等冲突、摘要不符、已决定、过期、前提失败、提交未知等稳定响应；
  - 提交未知优先于超时/取消。
- `Handler` 增加 `approvals approvalStore` 字段；本步没有接入路由或构造器，`nil` 时返回 `AUTHORIZATION_NOT_READY`，不静默放行。
- 详情状态使用 Store 刚补的数据库时钟派生 `expired`；创建重放同样派生，不把 expired 写回数据库。
- 未新增正式 HTTP 测试（第 7 步）；已有 httpapi 测试通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/httpapi`（无库） | 通过（已有测试，未覆盖新增路由）。 |
| `go vet ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 新增审批路由/构造器/组合错误测试 | 第 6、7 步。 |

未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录（2026-12-16）

- `internal/httpapi/handler.go`：
  - 新增 `/approvals`、`/approvals/{id}`、`/approvals/{id}/approve|reject` 精确路径；
  - 空 ID、额外路径段、尾斜杠及非法 UTF-8/NUL 继续返回未匹配。
- `authorization_gate.go`：
  - 创建走 `OperationRequestCreateIssue`；
  - 详情走 `OperationReadApproval`；
  - 决定走 `OperationDecideApproval`；
  - 请求预算沿用 `PersistenceTimeout`。
- `business_dispatch.go`：审批创建/详情/决定进入对应 Handler；详情先做查询前置检查，写请求先做 JSON Content-Type 检查。
- `NewAuthenticationHandler` 增加必需 `approvalStore` 参数；nil 构造失败。生产 `cmd/server` 传入同一 `storeDB`；旧测试调用点逐个补 `fakeApprovalStore`，没有增加可选依赖或免认证旁路。
- `README.md`：补四个审批接口、权限/不执行语义、`0011` 迁移及迁移数。
- 未新增正式审批 HTTP 测试（第 7 步）；已有 httpapi 回归通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/httpapi`（无库） | 通过；旧测试未覆盖新增路由。 |
| `go test ./cmd/server ./cmd/mcp-server ./internal/... -run '^$'` | 测试二进制编译通过。 |
| `go vet` / `gofmt` / `git diff --check` | 通过/干净。 |
| 路由、权限、构造器缺失依赖、真实进程审批链 | 第 7 步补。 |

未提交。第 6 步完成后停等 Owner 确认，不自动实施第 7 步。

### 前 6 步审查修复与复测（非阶段验收）

- HTTP 按团队成员规则校验候选用户 ID，畸形审批路径在认证前返回 404，详情统一放入 `approval`。事务复查区分账号禁用、成员移除、角色不足和参与关系；自审与同键冲突按第 5 节排序。
- `0011` 使用团队复合主键、规范幂等键、指定决定人和左闭右开的决定时间约束。Store 同步核验，存量异常与客户端摘要不符分开。未修改 `0001` 至 `0010`。
- 按团队、全部账号、成员、审批行顺序加锁，复用成员锁及 Issue 角色与目标检查。仅首次同意要求申请人仍有资格、当前版本可用和目标空闲；查库故障不转为业务冲突。原写入路径仍先核对完整操作，未增加生产写入口。
- 明确使用 `READ COMMITTED`，独立 5 秒预算清理。提交未知和随机源失败保留可解包原因；仅申请键唯一冲突且回滚成功时，在原预算内另开事务重新授权并只读核对一次。

| 检查 | 本轮结果 |
| --- | --- |
| 构建、`go vet ./...`、`go mod verify`、`gofmt -l cmd internal`、Git 空白检查 | 通过。首次预检编译发现搬移中的同名校验函数，移除重复定义后重新执行。 |
| 无库 `go test ./...` 和 `-race`（auth、tool、store、httpapi、cmd/server） | 均失败：`TestEmbeddedMigrationsAreUsable` 仍期望 10，实际 11；未报告其他失败或数据竞争。未启用的外部用例不算通过。 |
| 本机 PostgreSQL 17.12、`public.vector` 0.8.7 | 两项 pgvector 预检通过。带库 `-race` 的 `TestIntegrationCreateIssue` 运行 1 次，11 组中 10 组通过，`upgrade` 失败（`issue_creation_integration_test.go:340` 仍要求 10）。 |
| 带库 `go test ./internal/store` | 8 个顶层测试失败：内嵌迁移、建表、并发迁移，以及身份、Issue、Issue 创建、Git 仓库、错误日志升级。失败断言均包含旧数量 10；组合断言短路，尚不能据此确认后续快照比较。 |
| 仓库外临时 `-race` 探针，随机隔离 schema、真实登录和进程 | 创建、详情、重启后决定、重放、反向冲突、自审、降级/移除/禁用、摘要损坏、过期及错误顺序通过。数据库和 Go 均拒绝越界决定时间及非法键。8 路同键创建仅新增 1 单、随机读取共 48 字节；8 路同意仅 1 次更改。独立连接在预查后插入同键记录，同内容取回原单、异内容冲突，均未重新发号。语句级写探针对照有效，审批链 `issues` 写尝试增量为 0。 |
| 故障探针 | 隔离库暂时改名目标表，首次同意返回 500 并保留 SQLSTATE。三次随机读取分别注入失败，验证无部分结果、原因可解包和格式化脱敏。模拟提交明确失败、未知、提交前取消、清理预算与版本不支持分支通过；不是实际网络断连。 |

本轮只修复前 6 步，未改正式测试、未运行真实模型、未做手工复演。第 7 步仍需补齐第 7 节正式测试、适配迁移断言、复核历史快照并完整执行第 9 节验证。

### 第 7 步实施记录

本步只改测试与本文。第 6 节列出的 7 个迁移测试文件已适配 `0011`，全量期望为 11，保留历史起点、失败回滚、种子和已创建 Issue 快照。前 6 步记录的 8 个迁移相关失败均已复测通过。`auth`、`tool`、`store`、`httpapi` 和 `cmd/server` 增加角色、参数、审批事务、HTTP 和进程测试，未改生产接口、历史迁移或依赖。

#### 第 9 节实测

| 检查 | 结果与证据 |
| --- | --- |
| 无库 / Fake | 5 个相关包、全量普通和全量 `-race` 分别退出 0。无库时审批集成与进程入口明确 Skip，下列带库结果另计。 |
| 本机 PostgreSQL 17.12、`public.vector` 0.8.7 | `TestPgvectorRoundTripAndRanking`、`TestPgvectorPreservesPublicObjects` 各 1 次 PASS。带库 `-p 1 ./...` 普通和 `-race` 均退出 0。 |
| 审批与第一阶段回归 | `TestIntegrationApprovals` 首次 `-race -count=3` 每轮 9 组通过、`upgrade` 失败，原因见下。修正后连续 3 轮每轮 10 组 PASS。`TestIntegrationCreateIssue` 独立 `-race -count=3` 每轮 11 组 PASS。 |
| 真实进程 | `TestApprovalDebugFlow`、`TestTeamMembershipManagementDebugFlow`、`TestIntegrationBusinessAuthorization` 定向 `-race` 各 1 次 PASS。两个独立登录会话在无模型服务上完成申请、核对、重启后同意、重放、反向冲突、另单拒绝、过期和撤权检查。 |
| 写入隔离 | `cmd/server/approvals_integration_test.go:259` 语句级探针对照写计数为 1，此后创建、详情、同意、拒绝的 Issue 写尝试增量分别为 0、0、0、0。Issue、会话、消息、Run、工具记录快照未变。核对构造器及生产调用链，三项 Issue 写入/核对原语只命中 `internal/store/issue_creation.go` 定义与注释。 |
| 故障验证 | 真实锁超时、延迟约束触发器导致的提交回滚、查表失败通过。创建及同意分别真实提交 1 次，包装事务模拟确认丢失并叠加超时，均返回提交未知；原键或详情取回唯一原单，未自动重试。未实际断网。 |
| 补强断言后定向复测 | 全量命令启动后仅继续调整测试。实际主键与操作 ID 碰撞、跨团队复用、发号计数和 19 个不可变字段断言随审批集成再跑 3 轮 `-race` 均 PASS；审批 HTTP 5 项和真实审批进程再跑 `-race` 均 PASS。无库审批单测及 `vet` 复跑通过。 |
| 静态与清理 | `go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、两项 `git diff --check` 均退出 0，格式检查无输出。子进程已退出。全部测试结束后只读核对专用库：测试 schema 0，其他连接 0。 |

首次升级失败来自测试夹具：使用了去除首尾空白的 `m.sql` 重建旧文件，但 `internal/store/migrate.go:235` 对原始字节计算校验和，导致升级前就出现历史校验和不符。改用 `fs.ReadFile`，并断言故障确实命中 `0011`，回滚后仍为 10、无审批表、历史快照不变；并发升级和重跑后为 11。未修改历史 SQL 或放宽校验。

外部专项单独核对：`TestRealDocumentImportAcceptance`、`TestRealDocumentSearchAcceptance`、`TestRealDocumentAnswerAcceptance`、`TestRealAgentDocumentSearchAcceptance`、`TestRealDocumentAnswerQuality`、`TestRealProjectGitReadOnly` 因开关关闭 Skip。未调用真实模型或 Ollama，未做人工评分及 Owner 手工复演。版本测试分别检查历史完整性与不支持版本的首次同意错误分类，未在真实库停用 v1。

#### 八维度自检（非正式审查）

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过。`gofmt` 无输出、`vet` 通过，`internal/store/approvals_integration_test.go:86` 注明保留迁移原字节的原因。 | 保留分层测试和关键约束注释。 |
| 逻辑正确性 | 通过。`internal/store/approvals_test.go:28` 固定向量、微秒边界与终态；`approval_tx_integration_test.go:17` 核对错误优先级和重放。 | 固定向量继续独立于编码器。 |
| 异常处理 | 通过。`internal/store/approval_tx_integration_test.go:305`、`:354` 区分提交未知、明确回滚与查询错误，`internal/httpapi/approvals_test.go:276` 验证映射与调用次数。 | 保留真实回滚与模拟故障的区分。 |
| 性能问题 | 通过。`internal/store/approvals_integration_test.go:211` 重放和同键异内容随机读取均为 0；`approval_tx_integration_test.go:117` 八路并发共读 48 字节。 | 保留计数断言；未做吞吐量压测。 |
| 并发安全 | 通过。两类全量 `-race` 未报竞争；`internal/store/approval_tx_integration_test.go:117`、`:213` 验证同向仅生效一次、反向仅一方成功、真实锁等待后撤权及到期。 | 继续按数据库阻塞关系和时钟同步。 |
| 安全性 | 通过。`internal/httpapi/approvals_test.go:175`、`:234` 检查路由、角色和输入；`cmd/server/approvals_integration_test.go:19` 覆盖跨团队、其他 Admin、MCP 凭据、旧 Token 与日志脱敏。 | 保留越权反例和写探针对照。 |
| 可维护性 | 通过。`internal/store/approvals_integration_test.go:15` 统一注册 10 组场景，事务与 HTTP 测试分文件，既有迁移保持原样。 | 后续迁移仍分别核对历史起点和全量终点。 |
| 可测试性 | 通过。`internal/store/approvals_integration_test.go:339` 固定随机源核对真实约束名和 SQLSTATE；`cmd/server/approvals_integration_test.go:259` 探针能发现零行写入尝试。 | 保留定向入口，Skip 不计通过。 |

第 7 步自检完成时尚未正式审查。以上为当时的实施记录，索引方案和版本测试以以下复审结果为准。

### 正式复审

上轮两项 P2 已关闭：修复长团队 ID 导致的索引行超限，补齐有效 v1 停用与未知历史版本的区分。长团队 8 组真实进程用例、真实哈希碰撞与停用版本事务回归通过。四个接口没有尝试写入 Issue。带库、无库全量普通及 `-race` 均退出 0。详见[八维度复审、验证及迁移边界](../code_review/week6-stage2-approvals.md)。未推进第 3 至第 6 阶段。
