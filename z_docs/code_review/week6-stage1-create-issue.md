# 第六周第一阶段审查：create_issue 写入契约与幂等执行

- 审查日期：2026-12-15
- 范围：相对 `main@5a9a8d8` 的第一阶段改动，共 26 个文件。包括申请授权、提案、Store、迁移 `0010`、Issue 读取、相关测试、README、[阶段方案](../plan/week6-stage1-create-issue.md#5-改动文件)及本记录。排除 IDE 设置及后续阶段方案。
- 当前进度：第六周第 1/6 阶段。剩余审批、Workflow、暂停与恢复、可靠性、整周验收。
- 首审结论：**未通过，3 项 P1、3 项 P2**。初版普通与 race 套件虽返回成功，但定向命令未匹配测试，原自检对覆盖面的描述过高。
- 正式复审：**通过**。逐项复核整改后的实际改动和测试，首审 6 项均已关闭，未发现其他必须修改的问题。

## 1. 首审发现与整改

| 级别 | 首审问题 | 整改及定位（整改后行号） |
| --- | --- | --- |
| P1 | 同团队任一新建记录会阻断无关种子导入。 | `internal/store/issue_seed.go:150` 仅核对本批同号种子；实际主键冲突整批回滚、计数归零。 |
| P1 | SQL 允许空版本、错误编号、非初始状态和非空负责人；重放遗漏负责人。 | `internal/store/migrations/0010_issue_creation.sql:17` 明确约束；`internal/store/issue_creation.go:126`、`:170` 复用完整校验并区分损坏与绑定冲突，空字符串不等于 SQL NULL。 |
| P1 | 降级、移除或禁用后，核对仍能取得旧结果。 | `internal/store/issue_creation.go:263` 新连接只读事务在同一语句快照内查当前身份和证据，先判权限再返回结果。 |
| P2 | 非法键名、SQL 诊断可能暴露输入。 | `internal/tool/create_issue.go:62` 固定参数错误，依赖异常安全解包；`internal/store/issue_creation.go:51`、`:209` 脱敏结果、查询和插入异常，只有指定唯一约束映射冲突。 |
| P2 | 提交丢失原始原因，事务所有者没有总预算及有界清理。 | `internal/store/issue_creation.go:237` 保留提交分类与底层原因；`internal/store/issue_creation_integration_test.go:40` 按 `READ COMMITTED` 执行，独立 5 秒清理，失败不交付暂定结果。 |
| P2 | 定向测试无匹配，关键失败路径缺失，验收记录不实。 | `internal/store/issue_creation_integration_test.go:15` 提供精确入口，保留原场景并补齐 11 组测试；同步修正方案、README 与本记录。 |

## 2. 八维度复审

本阶段八项均无需额外修改。后续接入审批时应保持当前权限复查、提交未知不重写和新建正文不外发的约束。

| 维度 | 结论 | 证据与处置 |
| --- | --- | --- |
| 代码规范 | 通过 | `gofmt -l cmd internal` 无输出；事务与故障场景拆到 `internal/store/issue_creation_tx_integration_test.go`，保留锁顺序、错误处理和 NULL 语义中文注释。 |
| 逻辑正确性 | 通过 | `internal/store/issue_creation_integration_test.go:101`、`:190`、`:355` 覆盖同键各字段、跨团队、混合来源与损坏证据；保持不同绑定拒绝且不改原行。 |
| 异常处理 | 通过 | `internal/store/issue_creation_test.go:75`、`:96`、`:139` 覆盖精确约束、提交前取消、已知回滚、未知结果和清理失败；继续禁止未知后重写。 |
| 性能 | 通过 | `internal/store/issue_seed.go:153` 按团队、来源、编号数组批量读取，保留批量插入；`internal/store/issue_creation.go:275` 单条核对，无逐条查询或自动重试。 |
| 并发安全 | 通过 | `internal/store/issue_creation_tx_integration_test.go:55`、`:130` 实测撤权先行、创建先行、锁超时与释放，8 路相同操作或竞争下仅新增一次；定向 race 连跑 3 轮。 |
| 安全性 | 通过 | `TestReaderRejectsCreatedBeforeApproval`、`TestAgentUnknownToolFails`、`TestMCPDispatcherCatalog`、`TestMCPHandlerStreamableFlow` 核实拒绝外发与无写入口；数据库触发器和非法键名验证脱敏。 |
| 可维护性 | 通过 | `internal/store/issue_creation.go:170` 共用权限判断、存量校验和绑定比较，`internal/tool/create_issue.go:58` 按调用传随机源，避免可变全局测试钩子；不增加通用框架。 |
| 可测试性 | 通过 | `TestPrepareCreateIssueBounds`、`TestPrepareCreateIssueIdentityAndRandomness` 与 `TestIntegrationCreateIssue` 均命中；真库约束与移除约束后的坏数据校验分开，避免造数失败掩盖产品行为。 |

## 3. 正式复审实测

命令见[阶段方案第 8 节](../plan/week6-stage1-create-issue.md)。统计只计顶层测试，子用例、无测试文件的包不重复计数。

| 项目 | 结果 |
| --- | --- |
| 无库六包 | 普通测试通过。另在 `auth`、`tool`、`store`、`issue`、`agent`、`mcpserver` 中定向执行 12 个顶层 `-race` 测试，覆盖角色、提案边界、提交与清理、外发拒绝及生产入口关闭，全部通过，无跳过。 |
| 无库全量普通 / race | 各 647 通过、171 跳过、0 失败；数据库用例另列。 |
| PostgreSQL 17.12（本机）及 `public.vector 0.8.7` | 两项 pgvector 预检通过；`-race -run '^TestIntegrationCreateIssue$' -count=3` 三轮均通过，无跳过。 |
| 带库全量普通 / race | 两次 `-p 1 ./... -count=1` 各 811 通过、7 跳过、0 失败。跳过的是文档导入、检索、Agent 检索与回答、质量采集和评审产物、真实项目 Git 只读验收；均未计为通过。 |
| 真实进程 | `TestIntegrationIssueLifecycle`、`TestMCPResearchDebugFlow`、`TestMCPProcessLifecycle` 均通过；模型使用 Fake 或不调用。 |
| 故障与补充探针 | 真实提交后包装返回模拟 EOF，独立连接 `READ ONLY` 核对唯一原行；并非真实断网。整改自检时的临时探针因新约束排除了直接写入非空负责人的旧造数步骤。本轮未复跑临时探针，使用正式 `constraints` 和 `invalid_stored_data` 两组分别验证 SQL 约束和 Go 层校验。 |
| 静态检查 | `go vet`、`go build`、`go mod verify` 通过，`gofmt`、`git diff --check` 和暂存区检查干净。 |
| 清理 | 测试命令均已结束，相关子进程、专用库残留 `test_*` schema 和其他连接均为 0，`public.vector` 仍为 0.8.7。 |

## 4. 边界

- 未接入审批 API、审批人校验、Run 状态或 Workflow。
- 未开放 Agent/MCP/HTTP/CLI 的 `create_issue` 写入口。
- 产物中的创建事务由包内测试驱动；没有生产事务所有者。
- 未调用真实模型、未迁移开发库；本阶段新增 `0010`，未改 `0001` 至 `0009`。若其他环境已应用旧草案，不能覆盖迁移校验和，须另行确认升级方案。
- 按 Owner 授权仅提交第一阶段，不推送、不进入下一阶段实施。

以上边界与本阶段“准备提案不写入、生产执行次数为 0”的目标一致。
