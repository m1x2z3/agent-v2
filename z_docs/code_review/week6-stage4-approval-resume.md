# 第六周第四阶段复审：审批暂停与恢复

结论：**整改后通过**。两项 P2 已关闭，复审未发现其他必须修改的问题。

基线 `main@2154006`。按[原方案](../plan/week6-stage4-approval-resume.md)核对当前 diff 及未跟踪的阶段文件，范围包括 `cmd/server`、`internal/agent`、`internal/httpapi`、`internal/store`、迁移 `0012`、测试和 README。排除 IDE 设置及后续阶段方案。

申请人通过持久化 Run 发起草拟，缺信息时结束，有提案时原子挂单。指定人首次批准后才尝试一次本地写入，成功结果只交还申请人。手工单、重放、查询与重启不执行。剩余第 5 阶段写操作可靠性与结果核对、第 6 阶段整周验收。

## 发现与整改

| 级别 | 证据与处置 |
| --- | --- |
| P2 | `internal/store/approval_tx.go:122`、`internal/store/approval_decisions.go:55`。原实现识别 Workflow 之前的局部超时落入 `internal/httpapi/approvals.go:371` 的手工单兜底。临时 Go overlay 用实际 API 进程、8 秒父预算和 450 毫秒数据库预算验证：团队锁下 GET、同意，以及成员锁下 GET 均误报 504；成员锁下同意正确返回 500。现在用同一预算做一次限定团队、参与关系及资格的手工来源预查，不返回提案，不代替锁后授权。已识别手工单保留旧语义，来源未确定时按存储故障处理。相同探针复测四项均在 453 至 461 毫秒之间返回 `500 INTERNAL_ERROR`，审批仍待审。 |
| P2 | `internal/store/runs.go:53`、`:80`、`:112`、`:123`。默认格式化可输出原问题、幂等键、回复、摘要或工具字节。按既有类型约定固定 `String` 和 `GoString` 输出，`internal/store/run_approval_test.go:16` 逐项核对 `%v`、`%+v`、`%#v`。未发现生产日志实际泄露。 |

同步修正 README 的迁移上限、审批来源及无模型重启说明。临时探针不入库，正式回归保留真实锁等待与 HTTP 映射测试。

## 八维复审

| 维度 | 结论、证据与建议 |
| --- | --- |
| 代码规范 | 通过。`gofmt`、`go vet`、构建及依赖校验正常。保留锁序、时钟与失败路径的中文说明。 |
| 逻辑正确性 | 通过。`internal/agent/approval_decision.go:129`、`internal/store/approval_execute.go:108` 和 `:204` 限定首次批准、按原绑定创建并核对终态。保留手工单与重放的零执行对照。 |
| 异常处理 | 整改后通过。上述真实进程探针和 `internal/httpapi/issue_runs_test.go:220` 分别验证局部超时与提交分类。继续优先处理提交结果未知，禁止自动重试。 |
| 性能问题 | 通过。`internal/store/run_queries.go:105` 批量复核过期候选；审批详情和决定各增加一次按审批键的布尔查询，不逐行读取。保留查询计数，未做吞吐量压测。 |
| 并发安全 | 通过。`internal/store/approval_resume.go:32` 引用副本共享原子消费标记，`internal/store/run_approval_locks_integration_test.go:103` 验证真实阻塞与撤权。保持团队先于账号和业务行加锁。 |
| 安全性 | 整改后通过。`internal/store/run_issue_snapshot.go:71` 核实归属及有效成员，格式化反例覆盖工具原始字节。保持 HTTP 明确投影和日志字段白名单。 |
| 可维护性 | 通过。`internal/store/approval_tx.go:122` 复用受限来源判定，授权仍依赖事务内重读。审批角色规则变化时同步检查来源查询。 |
| 可测试性 | 通过。`internal/store/run_approval_locks_integration_test.go:127` 分别阻塞来源读取、团队和成员，并用手工单对照。保留真实锁和事务故障用例。 |

## 验证结果

- 修复后重新运行无库全量普通及 `-race`，本机 PostgreSQL 17.12 带库全量普通及 `-race`（各 `-p 1`），四次均退出 0。无库跳过的集成项不计作带库结果。
- 两项 pgvector 预检实际通过，`vector 0.8.7`。测试退出后专用库中 `test_` 前缀的 schema 和其他连接数均为 0。
- 用 `go test -json` 逐名核对三轮 `-race` 的执行和结果（含父项）。无库绑定 11 项、恢复图 16 项、HTTP 15 项；带库 Workflow 69 项、手工审批 37 项、Issue 创建 47 项。每项均运行和通过三次，无跳过。
- `cmd/server` 定向 `-race`：`TestApprovalResumeDebugFlow` 三次启动、4 次 HTTP Fake 模型调用、2 次 Issue 插入尝试、1 次回滚、最终提交 1 行。`TestApprovalDebugFlow` 手工审批零写入尝试。`TestApprovalLongTenantIDs` 八组均通过。
- `go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、工作区和暂存区空白检查通过。
- 限制：两个测试账号模拟审批，未调用真实模型、Ollama 或执行真人审批。测试连接模拟丢失提交确认，未模拟生产断网或强杀进程。`Inserted=false` 且无错误的防御分支未单独伪造。`pending_verification` 只读核对，不包含第 5 阶段补充核对或整周验收。
