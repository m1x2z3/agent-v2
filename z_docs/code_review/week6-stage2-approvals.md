# 第六周第二阶段复审：人工审批

- 复审结论：**通过**。上轮两项 P2 均已关闭，未发现其他必须修改的问题。
- 基线：`main@5a3688e`。核对[第二阶段方案](../plan/week6-stage2-approvals.md)、实际 diff 和未跟踪的审批文件。第 2/6 阶段，剩余 Workflow、审批暂停与恢复、写入可靠性、整周验收。
- 范围：`internal/auth/authorization.go`、`internal/tool/create_issue.go`、`internal/store/issue_creation.go`、Store 审批文件与 `0011_approvals.sql`、`internal/httpapi` 审批路由和处理器、`cmd/server` 装配、对应测试、迁移断言及 README。排除 IDE 设置及后续阶段方案。
- 行为：同团队申请人和指定审批人可以申请、核对、同意或拒绝。决定只记录结果，不创建 Issue，不关联 Run，不启动 Agent、MCP 或 Workflow。

## 1. 上轮问题与整改

| 级别 | 原因 | 修复与证据 |
| --- | --- | --- |
| P2 | 长团队 ID 和其他字段组成的 B-tree 索引行过大。上轮真实服务可登录，但申请遇到 `54000`、返回 500。 | `internal/store/migrations/0011_approvals.sql:52` 三个非空业务键改用哈希等值排斥约束，移除无独立查询用途的参与者索引。哈希只定位候选，完整字段等值复核。`cmd/server/approvals_integration_test.go:55` 实测 4 种团队长度与 2 种键长度；`internal/store/approvals_integration_test.go:341` 实测不同申请键哈希相同仍可独立创建、按原键取回。 |
| P2 | 直接改历史版本会破坏原绑定，不能证明合法历史版本停用后的行为。 | `internal/store/approval_decisions.go:47` 生产仍传当前写入版本，测试只改变事务内的可执行版本。`internal/store/approvals_test.go:101` 区分合法 v1 与未知版本；`internal/store/approval_tx_integration_test.go:18` 保留真实 v1 和原摘要，首次同意失败后仍待审，可查看、原键重放、拒绝；另一张历史同意单可同向重放且决定时间不变。`internal/httpapi/approvals_test.go:295` 用 Fake 核对前提失败 409 与存量异常 500。 |

## 2. 八维度复审

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `gofmt -l cmd internal` 无输出，`vet` 通过。`0011_approvals.sql:50` 说明索引选择。 | 保留中文约束说明。 |
| 逻辑正确性 | 通过 | `internal/store/approvals_test.go:28` 固定向量与时间边界；长团队 8 组申请、重放、异内容冲突、详情、同意及落库均符合预期。 | 保留完整键比较和历史绑定校验。 |
| 异常处理 | 通过 | `internal/store/approval_create.go:213` 按 `23P01` 和约束名分类，仅申请键竞争可在回滚后核对一次；`approval_tx_integration_test.go:348`、`:397` 区分提交未知、明确回滚和查询故障。 | 不自动重试未知提交。 |
| 性能问题 | 通过 | `internal/store/approval_create.go:101`、`approval_tx.go:177` 查询表达式与索引一致。临时表同形查询计划显示索引扫描及等值复核。8 路同键申请共读取 48 字节随机数。 | 保留发号计数，未做吞吐量压测。 |
| 并发安全 | 通过 | `internal/store/approval_tx_integration_test.go:160`、`:256` 同键只新增一行，同向只决定一次，反向竞争一方生效，锁等待后复查撤权和期限；定向 `-race` 连续 3 轮通过。 | 保持团队、账号、成员、审批行锁顺序。 |
| 安全性 | 通过 | `internal/httpapi/approvals_test.go:175`、`:234` 检查门禁与严格输入；`cmd/server/approvals_integration_test.go:110` 检查跨团队、无关管理员、自审、旧 Token、MCP 凭据和日志脱敏。 | 继续只在授权详情返回完整提案。 |
| 可维护性 | 通过 | `internal/store/approval_decisions.go:155` 仅首次同意检查当前版本；`approvals.go:149` 独立验证历史规则。无全局可变开关，无新增依赖。 | 版本演进保持历史验证与执行资格分离。 |
| 可测试性 | 通过 | `internal/store/approvals_integration_test.go:303` 覆盖真实同键冲突、哈希碰撞、审批及操作 ID 冲突；`cmd/server/approvals_integration_test.go:323` 语句级探针用零行更新作阳性对照。 | 保留难压缩团队 ID 及对照写，避免假通过。 |

## 3. 验证范围

命令见[阶段方案第 9 节](../plan/week6-stage2-approvals.md#9-验证命令)。仅使用本机专用测试库的隔离 schema，未迁移开发库。

- 无库：五个相关包、全量普通测试及全量 `-race` 分别退出 0。审批 HTTP 五项定向 `-race` 通过。数据库依赖用例在无库环境跳过，按带库结果另计。
- PostgreSQL 17.12、`public.vector 0.8.7`：两项 pgvector 预检通过。`TestIntegrationApprovals`、`TestIntegrationCreateIssue` 各自定向 `-race -count=3`，每轮各 11 组均通过，无跳过。
- 带库全量：普通及 `-race` 分别使用 `-p 1 ./... -count=1` 执行，均退出 0，未报告数据竞争。
- 静态检查与清理：`go vet`、`go build`、`go mod verify` 通过；`gofmt`、Git 工作区和暂存区空白检查干净。测试子进程已退出，专用库残留测试 schema 和其他连接均为 0。
- 真实进程：`TestApprovalLongTenantIDs`、`TestApprovalDebugFlow`、`TestTeamMembershipManagementDebugFlow`、`TestIntegrationBusinessAuthorization` 定向 `-race` 各通过一次。两账号自动化登录，无模型服务进程重启后原单仍可核对。四条审批路径的 Issue 写尝试增量分别为 0、0、0、0；生产代码搜索只命中三个 Issue 事务原语的定义及注释。
- 故障边界：在真实事务中注入不同的支持版本，未实际停用生产 v1。真实提交后由包装事务模拟确认丢失，不是真实断网。未做 Owner 手工复演。
- 另行确认 7 项外部专项跳过：真实文档导入、检索、回答、Agent 检索、质量采集、评审产物和真实项目 Git 只读；没有调用真实模型或 Ollama。

## 4. 迁移边界

只修订未提交的 `0011`，不改 `0001` 至 `0010`。若有环境已应用旧草案，应另行确认升级方案，不覆盖历史校验和。审批业务键仍非空且精确去重，但不再有可直接用作外键目标的 B-tree 主键。后续若允许 Workflow 单的申请键为 NULL，应同时将申请键排斥约束限定到手工单，避免数组中的 NULL 被当作相同键；本阶段未开放该能力。
