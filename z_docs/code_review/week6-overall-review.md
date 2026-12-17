# 第六周总体审查：Issue 申请、审批、执行与结果核对

**代码复审通过，初审 3 项 P2 均已修复，未发现新的必须修改项。** 当前为第 6/6 阶段第 8 步后的总体复审，本周无剩余实施阶段。人工复演、Owner 理解核对和整周确认尚未完成。第 1 至 5 节保留初审记录，最新结果见[第 6 节](#6-修复与复审)。

## 1. 需要修改的问题

### P2-1 已批准的 Run 可以在到期前被核对为确定失败

位置：[validWorkflowPair](../../internal/store/approval_tx.go#L266)、[审批读取](../../internal/store/approval_tx.go#L245)、[Run 证据读取](../../internal/store/run_issue_snapshot.go#L167)、[核对判定](../../internal/store/run_reconciliation.go#L159)、[0013 延迟校验](../../internal/store/migrations/0013_run_reconciliation.sql#L36)。

两个读入口已经取得数据库当前时间，但只用它检查挂单时间。`APPROVAL_EXPIRED` 只检查错误码与状态；`ISSUE_WRITE_NOT_COMMITTED` 检查了完成时间不早于到期时间，却没排除未来的完成时间。C 只对 `pending_verification` 重新判断是否到期，已经落成的错误终态被当作可信事实。

隔离 PostgreSQL 反例：分别用 `workflowFixture`、`workflowPause`、`workflowApprove` 完成真实测试申请和批准，保留未执行的 `pending_verification`，在原审批仍有效时通过独立 SQL 模拟错误写方。保持触发器开启，不修改审批时间，各构造一次：

1. 只把 Run 更新为 `failed/APPROVAL_EXPIRED`，完成时间取当前数据库时间，早于到期时间。
2. 更新为 `failed/ISSUE_WRITE_NOT_COMMITTED`，来源为 `reconciliation/verify`，把完成时间预填为未来的原审批到期时间。

两次均能提交。`GetRunResult`、`GetApproval` 均无错误，`ReconcileIssueRun` 返回 `failed`、原错误码、`changed=false`，之后数据库时钟仍早于原期限。按 [HTTP 映射](../../internal/httpapi/run_reconciliation.go#L65)会返回 200；本反例实测至 Store，未用 HTTP 注入。与[第五阶段证据冲突规则](../plan/week6-stage5-write-reliability.md#32-核对证据)不符。**不是正常 B/C 提前收尾的证据**，也未发现普通客户端可指定这些字段。

建议：两个读入口共用数据库时钟，对这两种持久化失败要求 `expires_at <= finished_at <= db_now`，保留核对来源校验；矛盾时返回完整性错误、HTTP 500，不自行修补。列表投影同步拒绝这类时间矛盾，避免列表与详情结论不一。补期限前、恰好到期、未来时间、合法跨期及无写入断言。不要把未决定单的只读派生过期或其他执行前提失败混入此规则。若要加强数据库约束，需先确认新增迁移及历史预检方案，不改已发布迁移。

### P2-2 人工复演可能把另一张单的首次决定算作原单重放

位置：[重启后等待与最终查库](../../cmd/server/approval_manual_integration_test.go#L68)、[事件匹配](../../cmd/server/approval_manual_integration_test.go#L129)、[生产日志字段](../../internal/httpapi/request.go#L235)。

只有 `run query` 比对原 Run ID。审批详情与两次决定仅按消息名、HTTP 200 和顺序匹配，既不能辨别是谁查看，也不能辨别审批单和 `changed`。原单获批且创建成功后，即使第二次 200 来自另一张手工单的首次决定，末尾 SQL 仍只检查原单成功，与真正重放后的状态相同。

临时内存探针向 `waitManualRequests` 提供申请人查单、原单决定、两次原 Run 查询及两次查询间的另一单决定所对应的日志形状，等待函数正常返回。生产日志无法区分这两种序列。只验证了匹配器，没有操作人工入口或模拟 Owner 确认。该问题影响验收证据，不表示生产接口允许串单执行。

建议：仅在复演夹具内用回环观察器关联指定人查询、原审批 ID、决定方向和两次响应的 `changed=true/false`，核实申请人两次读回同一结果。另单、错人、反向、漏重放均不得完成。不要把凭据、摘要、提案或业务结果写入生产日志；人工阅读和选择仍由 Owner 确认。

### P2-3 本周新增长函数缺少关键步骤中文注释

按[仓库约定](../../AGENTS.md#L46)，函数体超过 20 行必须在关键步骤说明具体操作。Go AST 扫描仅统计 `5a9a8d8..6ed883f` 新增生产 Go 文件中的具名函数，以大括号之间的行数计，以下 12 处体内完全没有注释。该数不含测试、匿名函数或旧文件修改，不代表其余函数的注释质量已全部合格。

| 文件及行号 | 应说明的步骤 |
| --- | --- |
| [workflow.go:55](../../internal/agent/workflow.go#L55)、[237](../../internal/agent/workflow.go#L237) | 输出互斥检查、任务分支与澄清/挂单分流。 |
| [approval_decision.go:69](../../internal/agent/approval_decision.go#L69) | 实际注册决定、执行、结束三个节点，只有拿到一次性引用才能进入执行；同步修正函数头“两节点”。 |
| [httpapi/approvals.go:202](../../internal/httpapi/approvals.go#L202)、[226](../../internal/httpapi/approvals.go#L226) | 身份来源、原单校验与决定结果的最小响应。 |
| [approval_tx.go:63](../../internal/store/approval_tx.go#L63)、[store/approvals.go:167](../../internal/store/approvals.go#L167) | 账号和成员锁序、手工与 Workflow 绑定区别。 |
| [issue_creation.go:63](../../internal/store/issue_creation.go#L63)、[224](../../internal/store/issue_creation.go#L224) | 服务端双编号、固定版本及创建前提。 |
| [run_issue_snapshot.go:13](../../internal/store/run_issue_snapshot.go#L13) | 哪些派生过期候选需要加锁后重新取快照。 |
| [tool/create_issue.go:59](../../internal/tool/create_issue.go#L59)、[92](../../internal/tool/create_issue.go#L92) | 严格参数边界、复查身份与仅生成提案的约束。 |

## 2. 范围与行为

- 周前基线 `5a9a8d8`，`main` 上五次提交 `5a3688e`、`362370f`、`2154006`、`47b9a2e`、`6ed883f`，共 106 个文件，另计当前工作树及未跟踪文件。排除无关的 `.idea/.gitignore` 与协作约定自身修改。
- 前五阶段涉及 `cmd/server/main.go`、`internal/{auth,agent,httpapi,issue,store,structuredoutput,tool}`、迁移 `0010` 至 `0013`、测试及文档。新增提案和幂等写入、手工审批、Eino 分流、挂单和恢复、核对。手工同意不执行；Workflow 首次同意提交后才发一次性引用，执行事务同时保存目标和回执；核对不重试创建。新建行不得走种子外发路径。
- 第六阶段已跟踪改动：`README.md`，`cmd/server/` 的 `issue_integration_test.go`、`mcp_member_direct_test.go`、`mcp_recovery_integration_test.go`、`mcp_research_evidence_test.go`、`write_reliability_integration_test.go`，`internal/store/` 的 `documents_integration_test.go`、`run_approval_integration_test.go`、`run_approval_locks_integration_test.go`、`run_approval_tx_integration_test.go`、`run_reconciliation_integration_test.go`。
- 同时审查未跟踪的[角色边界](../../cmd/server/approval_boundary_roles_integration_test.go)、[人工入口](../../cmd/server/approval_manual_integration_test.go)、[跨进程及写后外发](../../cmd/server/approval_resume_boundary_integration_test.go)与[第六阶段方案](../plan/week6-stage6-acceptance.md)。本阶段补验证与复演准备，无新增生产功能。

## 3. 独立验证

使用 Go 1.25.1，`GOTOOLCHAIN=local`，Go 命令使用仓库指定的绝对路径。全量命令为 `go test -json -mod=readonly -count=1 ./...` 及其 `-race` 版本，带库增加 `-p 1`。分别统计顶层、子项及跳过事件，父用例通过不代替跳过的子项。

| 验证 | 本轮结果 |
| --- | --- |
| 无库普通、race | 各退出 0，26 包、668 顶层与 2613 子项通过，各 262 项跳过、3 包无测试。 |
| 带库普通、race | 各退出 0，26 包、845 顶层与 3174 子项通过，各 8 项跳过、3 包无测试。未报告数据竞争。 |
| 带库定向 race | `TestApprovalResumeCreatedIssueBoundary`、`TestApprovalBoundaryRoles`、`TestApprovalBoundaryExit` 均通过；`TestIntegrationRunApproval` 的 `ordered/preconditions/locks/snapshot` 共 38 个子项通过。定向无跳过。 |
| 独立入口计数 | `TestIntegrationIssueReconciliation` 分场景 `-covermode=atomic`，按 `executeApprovalTx/createIssueTx/ReconcileIssueRun` 首块计数：`first_success` 为 1/1/2，`reconcile_only` 为 0/0/2，`late_execution` 为 1/0/2。仅为 Store 计数，不换算成进程内部调用次数。 |
| 故障与恢复 | 带库两轮均命中 `TestIntegrationIssueWriteLostCommitResponse` 的审批、执行、核对三个子项，以及 `TestWriteReliabilityDebugFlow`、`TestApprovalBoundaryExit`。协议丢确认、进程退出与 HTTP 响应丢失分别测试。 |
| 审查反例 | 仓库外 `go test -race -overlay` 的 `TestReviewEarlyFailure` 两分支、`TestReviewUnrelatedDecision` 均命中，表示复现问题，不算产品通过。 |
| 静态与格式 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...`、`go mod verify`、`gofmt -l cmd internal`、周差异、工作树和暂存区 `git diff --check` 均通过。另查未跟踪实施文件无行尾空白或冲突标记。 |

首次 Store 定向命令误传包参数，设置阶段退出 1，未执行目标测试；修正后得到上表结果。注释探针首次使用 PATH 中不存在的 `go`，改用绝对路径后成功。两次都是审查命令问题。

带库跳过：`TestRealDocumentImportAcceptance`、`TestRealDocumentSearchAcceptance`、`TestRealDocumentAnswerQuality`、`TestDocumentQualityReviewArtifacts`、`TestRealDocumentAnswerAcceptance`、`TestRealAgentDocumentSearchAcceptance`、`TestRealProjectGitReadOnly`、`TestApprovalManualRehearsal`。

## 4. 八维度结论

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 有问题。格式通过，AST 确认 12 个长函数体内无注释，见 P2-3。 | 按业务条件与结果补注释。 |
| 逻辑正确性 | 有问题。P2-1 两种矛盾时间均被认作可信失败；首次合法执行计数正常。 | 校验到期、完成和当前时间的先后关系。 |
| 异常处理 | 有问题。A/B/C 丢确认用例通过，但[核对判定](../../internal/store/run_reconciliation.go#L159)未拒绝 P2-1 的异常终态。 | 矛盾证据返回内部错误，保留原数据，不触发写入。 |
| 性能问题 | 通过。[列表](../../internal/store/run_queries.go#L76)只批量复核过期候选，[工具读取](../../internal/store/run_issue_snapshot.go#L80)限两行。 | 保留批量处理；未做负载压测。 |
| 并发安全 | 通过。[一次性引用](../../internal/store/approval_resume.go#L32)、竞争决定、跨期锁等待及两轮全量 race 未发现重复执行或数据竞争。 | 保留锁序和迟到执行零写断言。 |
| 安全性 | 通过。[旧凭据撤权](../../cmd/server/approval_boundary_roles_integration_test.go#L88)、[写后读取](../../cmd/server/approval_resume_boundary_integration_test.go#L229)及 [Reader 来源拒绝](../../internal/issue/reader.go#L79)通过。未发现生产越权。 | 人工夹具取证不能放宽生产日志边界。 |
| 可维护性 | 有问题。[恢复图](../../internal/agent/approval_decision.go#L68)说明与实际节点数量不一致，关键分流缺少解释，见 P2-3。 | 同步维护图说明与方法体注释。 |
| 可测试性 | 有问题。P2-2 匹配器接受无法证明同单重放的日志，现有时间测试未拦住 P2-1。 | 加入错单、错人、提前过期和未来完成时间反例，保留正常对照。 |

## 5. 边界与下一步

本机回环 PostgreSQL 17.12、`public.vector` 0.8.7、普通测试用户。带库前两项向量预检通过；回收前额外 schema、其他连接、`public` 关系均为 0，扩展版本不变，临时实例已停止并清理。未使用开发库、真实对话或 Embedding 模型、真实业务 Git 仓库。自动化登录与决定不能代替人工复演；没有在 A、B 之间热切执行版本，不外推到其他数据库版本或外部写系统。

本轮仅形成报告，不修改实现、测试、迁移或周状态。等待 Owner 安排修复及复审；人工复演、理解核对和明确确认仍单独进行。

## 6. 修复与复审

### 6.1 范围与结论

从 `5a9a8d8` 至 `6ed883f` 的周增量及第 2 节工作树继续复核，重点复读以下实际改动及其调用路径。第六阶段实施步骤已结束，初审三项已关闭，没有新的必须修改项。本次没有新增生产接口、日志字段、迁移或依赖。

- **P2-1**：[审批详情和决定](../../internal/store/approval_tx.go#L248)、[Run 详情和核对](../../internal/store/run_issue_snapshot.go#L179)、[列表](../../internal/store/run_queries.go#L155)均在派生状态前用同一行的数据库时间检查[持久化组合](../../internal/store/approval_tx.go#L267)。两个失败码都要求已批准、已失败且 `expires_at <= finished_at <= db_now`；`ISSUE_WRITE_NOT_COMMITTED` 还要求 `reconciliation/verify`。未决定单仍只读派生过期，撤权、占号等失败不受此时间限制。增加[边界单测](../../internal/store/run_reconciliation_test.go#L22)和[真实库反例](../../internal/store/run_reconciliation_integration_test.go#L141)。
- **P2-2**：[人工入口](../../cmd/server/approval_manual_integration_test.go#L26)由[回环观察器](../../cmd/server/approval_manual_integration_test.go#L227)转发请求，每次启动使用独立标准 Base64 密钥。先按首次请求编号、双方、Run 和审批单[查出原目标](../../cmd/server/approval_manual_integration_test.go#L82)，重启后[核对五次独立响应](../../cmd/server/approval_manual_integration_test.go#L170)：指定人查单、首次决定、申请人查 Run、同向重放、申请人再查 Run。两次决定必须分别为 `changed=true/false`，最后[核实落库结果](../../cmd/server/approval_manual_integration_test.go#L97)。补充[自动化验证](../../cmd/server/approval_observer_test.go#L12)及[操作说明](../../README.md#L543)。
- **P2-3**：第 1 节所列 12 个函数均补充方法体关键步骤注释，涉及 `internal/agent/{workflow,approval_decision}.go`、`internal/httpapi/approvals.go`、`internal/store/{approval_tx,approvals,issue_creation,run_issue_snapshot}.go`、`internal/tool/create_issue.go`。恢复图说明改为决定、执行、结束三个节点。

### 6.2 实际验证

采用第 3 节 Go 版本、全量命令及计数口径，带库使用独立本机 PostgreSQL 17.12、普通测试角色及 `public.vector` 0.8.7。每个实例先通过两项向量预检。全量期间仅调整测试夹具、反例与文档，生产逻辑保持不变；最终夹具另按下表定向复跑，不把全量结果描述为最后一次测试编辑后重新跑过的全量。

| 验证 | 复审结果 |
| --- | --- |
| 无库普通、race | 各退出 0，26 包、669 顶层和 2615 子项通过，263 项跳过，3 包无测试。 |
| 带库普通、race | 各退出 0，26 包、847 顶层和 3179 子项通过，8 项跳过（同第 3 节清单），3 包无测试。两轮均命中撤权、写后读取、进程退出、丢确认和写可靠性用例；未报告数据竞争。 |
| 最终定向普通、race | `TestIntegrationIssueReconciliation/early_failure` 两个子项、`TestManualFlowEvidence` 批准和拒绝两组、`TestApprovalObserverRestart` 各模式均连续 3 次通过，零跳过。自动化账号实测旧凭证 401，申请人查单 200 不推进步骤，首次批准及重放均关联原目标。 |
| HTTP 独立反例 | 仓库外 `go test -race -overlay` 运行 `TestReviewTimeHTTP`。保留触发器，真实批准后用独立 SQL 分别写入提前过期、未来完成两种错误终态。每种均实测 Run 列表、Run 详情、审批详情、同意重放、结果核对，对应 10 次 `500 INTERNAL_ERROR`，两组六表快照均不变。 |
| Store 独立计数 | 逐场景 `-covermode=atomic` 取[执行](../../internal/store/approval_execute.go#L50)、[创建](../../internal/store/issue_creation.go#L121)、[核对](../../internal/store/run_reconciliation.go#L25)的首块，`first_success` 为 1/1/2，`reconcile_only` 为 0/0/2，`late_execution` 为 1/0/2。 |
| 静态检查与清理 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...`、`go mod verify`、`gofmt -l cmd internal`、提交区间及工作树和暂存区 `git diff --check` 通过，未跟踪实施文件无行尾空白或冲突标记。各临时实例停止前额外 schema、其他同库连接、`public` 关系及测试临时目录残留均为 0，扩展版本未变，实例已清理。 |

验证过程异常：首次单测因沙箱限制 Go 缓存而未启动，授权重跑通过；一次格式检查因 PATH 缺少 `gofmt` 未执行，使用 SDK 绝对路径后通过。首次 AST 探针未读取文件注释表而误报，改用 `ParseComments` 和 `file.Comments`，按函数体位置过滤并去重后得到下表结果。以上均不作为产品测试通过的证据。

### 6.3 八维度复审

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过。格式检查无输出；本周新增生产 Go 文件、`run_queries.go` 和本轮四个相关测试文件中，71 个超过 20 行的具名函数均有体内中文注释。逐项复读第 1 节的 12 处。 | 继续人工检查关键步骤，AST 只验证存在性。 |
| 逻辑正确性 | 通过。[边界测试](../../internal/store/run_reconciliation_test.go#L35)涵盖前后 1 微秒、相等及未来时间，合法跨期与三组入口计数符合预期。 | 保留持久化终态与只读派生过期的区分。 |
| 异常处理 | 通过。[两类反例](../../internal/store/run_reconciliation_integration_test.go#L141)返回完整性错误，HTTP 探针实测 500，未交付错误结论或改写六表。 | 发现冲突继续拒读，不自动补写。 |
| 性能问题 | 通过。[列表](../../internal/store/run_queries.go#L105)只增加两列，不新增逐行查询；观察器响应限 1 MiB，事件队列有界。 | 保持批量读取，未做压力测试。 |
| 并发安全 | 通过。全量及定向 race 无报告；[锁等待](../../internal/store/run_approval_locks_integration_test.go#L49)、迟到执行零创建及[逐请求取证](../../cmd/server/approval_observer_test.go#L123)通过。 | 保持既有锁序及逐步验证。 |
| 安全性 | 通过。[本机转发](../../cmd/server/approval_manual_integration_test.go#L227)固定回环目标，按本轮签名校验登录身份，生产认证与日志不变。旧凭证、错人查单均未获错误认可。 | 保留独立临时账号，不记录正文及凭证。 |
| 可维护性 | 通过。[三节点恢复图](../../internal/agent/approval_decision.go#L68)说明与实现一致，自动和人工共用启动、原单查询与落库核验。 | 保持测试逻辑与生产代码分离。 |
| 可测试性 | 通过。[证据反例](../../cmd/server/approval_observer_test.go#L12)覆盖错人、错单、错向、漏重放、缺失 `changed`、复用响应和目标变化；[重启测试](../../cmd/server/approval_observer_test.go#L96)验证真实 API 与数据库。 | 自动化不替代人工阅读及决定。 |

**已知限制**：时间修复是读取时拒绝矛盾证据，原 `0013` 仍可能允许错误 SQL 提交，并非新增数据库写入约束。未修改历史迁移，不自动修复历史数据。未启用人工入口、真实供应商或业务 Git；对话及 Embedding 使用 Fake。第 5 节的版本与故障窗口限制仍适用。未代替 Owner 完成人工复演、理解核对或整周确认，不更新周状态。
