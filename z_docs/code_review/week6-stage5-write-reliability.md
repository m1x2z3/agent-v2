# 第六周第五阶段审查：写操作可靠性与结果核对

复审结论：**整改后通过**。初审暂不通过的两个 P2 超时分类问题和一个 P3 注释问题均已关闭，未发现其他必须修改的问题。下文保留初审记录，最新证据见[独立复审](#独立复审)。

对照[第五阶段方案](../plan/week6-stage5-write-reliability.md)审查 `main@47b9a2e` 以来的实际差异和新增文件。范围包括 `internal/auth` 的授权矩阵、`internal/httpapi` 的路由与核对处理、`internal/store` 的审批校验、证据快照、核对事务与迁移 `0013`、各层测试、`cmd/server` 进程复演和 README。IDE 设置及第六阶段方案不属于本次验收。

申请人通过 `POST /runs/{run_id}/reconcile` 核对原操作。已确认的结果不变；只有审批到期且锁后排除目标、原操作及部分结果，才允许将原 Run 关闭为 `failed/ISSUE_WRITE_NOT_COMMITTED`。原审批仍为 `approved`。剩余第六阶段整周验收，尚未进入。

## 初审发现

1. **P2：认证查库局部超时误报为整请求超时。** [认证入口](../../internal/httpapi/authorization_gate.go#L162)在进入核对处理之前调用[共用错误映射](../../internal/httpapi/login.go#L129)。[身份服务](../../internal/auth/identity.go#L125)保留了底层超时错误，`errors.Is(err, context.DeadlineExceeded)` 因此命中，即使父请求仍有效。临时 Go overlay 使用真实 API 进程、PostgreSQL 和有效令牌，先核对不存在的合法 Run 得到 404，再对隔离 schema 的 `users` 加排他表锁阻塞身份查询。整请求 8 秒、数据库 600 毫秒，三次均在 602 至 603 毫秒间返回 `504 REQUEST_TIMEOUT`，预期 `500 INTERNAL_ERROR`。建议核对路径先区分父请求取消、到期和认证内部故障，再决定是否返回 504；保留认证拒绝语义，回归其他门禁调用方。
2. **P2：只读核对清理跨过整请求期限仍返回成功。** [只读分支](../../internal/store/run_reconciliation.go#L60)先形成结果，再由[独立预算回滚](../../internal/store/run_reconciliation.go#L47)释放锁。[响应前检查](../../internal/httpapi/run_reconciliation.go#L71)只处理 `context.Canceled`。真实 PostgreSQL 事务探针将回滚延迟至父请求到期，三轮均得到 `pending_verification`、`changed=false` 和空错误。HTTP Fake 复现相同返回条件，三轮均得到 200，预期 `504 REQUEST_TIMEOUT`。建议在只读结果交付前复查父期限，丢弃超时结果；不要覆盖已明确提交的 `changed=true` 或 `RUN_COMMIT_UNKNOWN`。补齐延迟回滚和响应分类回归。
3. **P3：长函数关键步骤注释不完整。** [scanApproval](../../internal/store/approval_tx.go#L210)超过 20 行，方法体没有关键步骤注释；[readIssueEvidence](../../internal/store/run_issue_snapshot.go#L120)只解释了非成功分支。按[仓库约定](../../AGENTS.md#L46)，补明如何区分手工单和 Workflow 单、如何用 Run 的阶段与时间校验新终态，以及成功时为何必须同时匹配原审批、目标、助手回复和工具记录。

## 初审八维审查

| 维度 | 结论、证据与建议 |
| --- | --- |
| 代码规范 | 有问题。格式检查通过，但两处函数内注释未达到要求，按第 3 项补齐。 |
| 逻辑正确性 | 通过。[条件更新](../../internal/store/run_reconciliation.go#L177)和[延迟约束](../../internal/store/migrations/0013_run_reconciliation.sql#L38)限制新终态。保留到期前后及等于期限的断言。 |
| 异常处理 | 有问题。两组临时探针分别复现局部超时误报 504、父请求超时误报 200，按第 1、2 项整改。 |
| 性能问题 | 通过。[单条快照](../../internal/store/run_issue_snapshot.go#L52)按操作和目标取证，工具最多取两行，列表无新增逐条查询。保持现有查询边界，未做吞吐压测。 |
| 并发安全 | 通过。[锁顺序](../../internal/store/run_reconciliation.go#L89)与执行事务一致；[并发测试](../../internal/store/run_reconciliation_integration_test.go#L471)三轮 race 均通过。保留双方先锁、跨期提交和回滚对照。 |
| 安全性 | 通过。[权限测试](../../internal/store/run_reconciliation_integration_test.go#L211)和[进程测试](../../cmd/server/write_reliability_integration_test.go#L377)覆盖跨团队、撤权、凭证和日志脱敏。保留本人限制及最小响应。 |
| 可维护性 | 通过。[详情投影](../../internal/store/run_issue_snapshot.go#L104)和核对共用证据读取；继续将派生过期与持久化状态分开。 |
| 可测试性 | 有问题。[进程锁测试](../../cmd/server/write_reliability_integration_test.go#L329)允许认证先完成，[取消测试](../../internal/httpapi/run_reconciliation_test.go#L221)到期后只返回错误。应将两组探针场景纳入回归。 |

## 初审验证结果

- 仓库全量测试按顶层用例统计，普通与 `-race` 均使用 `-count=1`。无库各 667 通过、181 跳过、0 失败；带库 `-p 1` 各 841 通过、7 跳过、0 失败。四轮退出码均为 0。带库跳过的是实际模型、质量采集与评分、本项目 Git 仓库验证，不计通过。
- 定向 `-race`：证据判定、HTTP 契约、回环丢响应校准各 3/3，慢正文另跑 40/40。带库迁移、并发核对和提交丢确认各 3/3，审批、执行和核对三个丢确认子项各 3/3。真实进程 `TestWriteReliabilityDebugFlow` 单独运行 1/1，四次启动、回环模型 2 次、MCP 请求 0 次、Issue INSERT 尝试 3 次，最终提交 1 行。
- 独立 `atomic` 覆盖文件首块计数，按执行事务、创建函数、核对函数顺序：首次成功 `(1,1,2)`，仅核对 `(0,0,2)`，迟到执行 `(1,0,2)`。
- **额外探针未通过**：上述第 1 项真实进程三次请求均误报 504；第 2 项真实事务三次命中清理跨期，HTTP Fake 三次均误报 200。两组 overlay 命令退出码均为 1，不属于仓库全量测试。
- `go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、工作区和暂存区差异格式检查通过。
- 环境仅限本机 PostgreSQL 17.12、`public.vector 0.8.7`。首次临时实例启动因 locale 失败，按提示设置 `LC_ALL=C` 后启动成功，三库各两项预检通过。结束时额外 schema、其他连接均为 0，实例已停止，专用目录已清理。未接入开发库或真实模型，未验证生产网络故障或跨库写入。

## 修复验证

1. [核对入口认证](../../internal/httpapi/authorization_gate.go#L165)按整请求状态区分局部故障、到期和客户端断开，其他路由仍沿用原映射。[真实进程测试](../../cmd/server/write_reliability_integration_test.go#L320)分别阻塞认证查询和核对事务：数据库先超时均返回 `500 INTERNAL_ERROR`，整请求先到期均返回 `504 REQUEST_TIMEOUT`，六表快照不变。带库定向 `-race` 1/1 通过。
2. [事务清理后](../../internal/store/run_reconciliation.go#L47)和[HTTP 响应前](../../internal/httpapi/run_reconciliation.go#L71)均丢弃超时的只读结果，不覆盖已提交或提交未知的结论。[真实事务延迟回滚](../../internal/store/run_reconciliation_integration_test.go#L159)、[认证超时](../../internal/httpapi/run_reconciliation_test.go#L79)和[迟到结果](../../internal/httpapi/run_reconciliation_test.go#L279)定向 `-race` 各 3/3 通过，后两项使用 HTTP Fake。
3. 在 [scanApproval](../../internal/store/approval_tx.go#L210) 和 [readIssueEvidence](../../internal/store/run_issue_snapshot.go#L120) 内补明审批来源、绑定和时序校验，以及判定成功所需的目标、消息和工具证据。

修复后全量普通测试和 `-race` 均以 `-count=1` 运行。按顶层用例统计，无库各 667 通过、181 跳过，带库 `-p 1` 各 841 通过、7 跳过，四轮均为 0 失败。带库未开启真实模型、质量评测和本项目 Git 仓库验证。`go vet`、`go build`、`go mod verify`、`gofmt` 和 Git 差异格式检查通过。本机临时 PostgreSQL 17.12、`public.vector 0.8.7` 三库预检均通过，结束时均无额外 schema 或其他连接，实例已停止并清理。

## 独立复审

重新核对 `47b9a2e` 以来的差异和新增文件，按第五阶段方案验证。下列结果来自复审时新建的隔离实例和重新运行的测试，不复用初审或修复时的测试结果。

| 维度 | 结论、证据与建议 |
| --- | --- |
| 代码规范 | 通过。[审批读取](../../internal/store/approval_tx.go#L222)及[证据校验](../../internal/store/run_issue_snapshot.go#L130)已补齐方法体内的来源、时序、绑定和结果校验说明，`gofmt` 无输出。后续逻辑变更时同步维护。 |
| 逻辑正确性 | 通过。[判定](../../internal/store/run_reconciliation.go#L159)只允许批准后仍待核对的到期项进入[条件更新](../../internal/store/run_reconciliation.go#L178)。迁移升级、回滚、非法组合及精确到期回归通过，保留数据库和 Go 两层校验。 |
| 异常处理 | 通过。[认证门禁](../../internal/httpapi/authorization_gate.go#L165)和[响应检查](../../internal/httpapi/run_reconciliation.go#L73)区分局部故障、请求到期及明确提交；[跨期清理](../../internal/store/run_reconciliation_integration_test.go#L159)三轮通过。保留提交未知优先级。 |
| 性能问题 | 通过。[单条证据查询](../../internal/store/run_issue_snapshot.go#L52)限制工具记录为两条，[列表](../../internal/store/run_queries.go#L45)保留批量复查，无新增逐项查询。未压测，后续关注同团队锁等待。 |
| 并发安全 | 通过。[锁后复查](../../internal/store/run_reconciliation.go#L94)与执行使用相同锁顺序；[竞争测试](../../internal/store/run_reconciliation_integration_test.go#L509)三轮均通过，两个关闭者仅一个报告变更。保持锁顺序。 |
| 安全性 | 通过。[归属及撤权](../../internal/store/run_reconciliation_integration_test.go#L249)、[门禁](../../internal/httpapi/run_reconciliation_test.go#L93)和[进程日志检查](../../cmd/server/write_reliability_integration_test.go#L510)通过。保持本人限制及最小响应。 |
| 可维护性 | 通过。[详情投影](../../internal/store/run_issue_snapshot.go#L104)与核对共用证据，派生过期不参与持久化判定；保持原审批、执行、核对的事务边界。 |
| 可测试性 | 通过。[进程锁探针](../../cmd/server/write_reliability_integration_test.go#L320)验证认证和核对两处阻塞，局部超时均为 500、整请求到期均为 504。[迟到结果](../../internal/httpapi/run_reconciliation_test.go#L279)包含明确提交对照。保留六表快照和写尝试计数。 |

### 复审验证

- 无库定向 `-race` 19 项各 3 次，慢正文另跑 40 次，均通过。带库定向 `-race` 迁移、核对、提交确认丢失各 3 次通过，审批、执行和核对三个丢确认子项各 3 次通过；既有 Store 回归 30/30，Server 回归 6/6。定向测试无跳过。
- [真实 API 进程复演](../../cmd/server/write_reliability_integration_test.go#L384)定向 `-race` 通过。四次启动、草拟模型为回环 Fake，调用 2 次，MCP 请求 0 次，Issue 插入尝试 3 次，最终提交 1 行。HTTP 响应丢失与数据库提交确认丢失分开验证。
- 读取独立 `atomic` 覆盖文件首块，按 `executeApprovalTx`、`createIssueTx`、`ReconcileIssueRun` 顺序，首次成功 `(1,1,2)`、仅核对 `(0,0,2)`、迟到执行 `(1,0,2)`。核对与迟到执行均未再次创建 Issue。
- 全量普通与 `-race` 均禁用测试缓存，按顶层用例计，无库各 667 通过、181 跳过，带库 `-p 1` 各 841 通过、7 跳过，四轮均为 0 失败。带库跳过真实模型、质量采集与评分及项目 Git 验收，本阶段用例未跳过。`go vet`、`go build`、`go mod verify`、格式和差异检查通过。
- 首次建库将多条命令合并在一个事务中，PostgreSQL 拒绝建库，已确认回滚。拆分后四个临时库的 pgvector 预检均为 2/2，结束时额外 schema、其他连接均为 0。临时实例已停止并清理。仅验证本机 PostgreSQL 17.12、`public.vector 0.8.7` 单库链路，不代表生产网络、跨库写入或第六阶段整周验收。
