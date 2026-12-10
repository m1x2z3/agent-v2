# 第四周第五阶段：第 16 步最终审查

日期：2026-12-10。

## 当前结论

- 当前阶段：第四周第五阶段 `search_error_logs`。
- 阶段进度：16/16 步已实施、测试和验收完成；本阶段剩余实施步骤 0。第四周普通团队 Admin 成员管理入口及整周收尾仍待另行确认安排，不在本报告的通过范围内。
- 审查结论：通过。实际 diff、正式测试、隔离 PostgreSQL、Fake 模型、真实 HTTP/CLI/重启进程和静态检查均已核对；当前阶段没有必须修改的问题。
- Git 状态：尚未提交，等待 Owner 确认；本次不自动提交或推进下一阶段。

## 改动文件与行为变化

本阶段新增生产实现、测试和迁移，主要包括：

- `cmd/error-logs-seed/`：固定 500 条团队级样例导入 CLI、Token/Admin 检查、安全输出和提交后错误分类。
- `internal/store/error_logs.go`、`internal/store/error_log_seed.go`、`internal/store/migrations/0008_error_logs.sql`：日志字段校验、UTC 时间/哈希、团队隔离查询、幂等种子事务、约束与索引。
- `internal/errorlog/`：有界查询、逐条内容哈希批准、取消/超时及安全错误链。
- `internal/config/error_log_model_access.go`、`internal/tool/error_logs.go`：独立模型外发白名单和 `search_error_logs` 工具。
- `internal/httpapi/agent.go`、`internal/tool/executor.go`、`internal/auth/authorization.go`、`cmd/server/main.go`、`cmd/agent-smoke/main.go`：工具目录、执行前身份复查、HTTP 错误映射和生产装配；沿用既有 Run 收尾与快照回放，不修改 Agent 主链生产代码。
- `internal/store/*_test.go`、`internal/errorlog/*_test.go`、`internal/config/*_test.go`、`internal/tool/*_test.go`、`internal/httpapi/*_test.go`、`cmd/error-logs-seed/main_test.go`、`cmd/server/error_logs_integration_test.go`：正式单测、数据库集成测试、CLI/HTTP/进程验收；同时适配 `internal/agent/helpers_test.go`、`internal/auth/authorization_test.go` 和隔离环境辅助代码。
- `.env.example`、`README.md`、阶段/总体计划、前置决策及本报告：配置示例、Debug 入口、实际进度与验证证据；既有第四阶段提交状态更新保留，不算本次新增功能。

行为变化是：当前团队 Admin 可通过 `error-logs-seed` 导入固定合成日志；Maintainer/Admin 可按明确时间范围和结构化条件查询本团队日志；模型外发必须逐条匹配团队、日志编号和实际内容哈希批准；未批准、越权、查库、行校验和预算故障分别保持稳定错误分类；成功 Run 保存完整工具快照，重放不重新查询日志或调用模型。没有新增日志 HTTP 路由，没有接入线上日志平台，没有自动脱敏，没有重写 Agent 主链或 Run 状态机。

## 实际验证

验证使用 `/Users/mengxiangzhi/sdk/go1.25.1/bin/go` 和 `GOTOOLCHAIN=local`。

| 检查 | 结果 |
| --- | --- |
| 无数据库全量普通测试 | 通过；外部依赖门禁 Skip 未计为真实外部验证。 |
| 无数据库全量 race 测试 | 通过，无 DATA RACE。 |
| 隔离 PostgreSQL 全量普通测试 | 通过；数据库专项用例实际执行，非 Skip。 |
| 隔离 PostgreSQL 全量 race 测试 | 通过，无 DATA RACE。 |
| `go vet -mod=readonly ./...` | 通过。 |
| `go build -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal` | 无输出。 |
| `git diff --check` | 通过。 |

隔离环境为本机 Homebrew PostgreSQL 17.12、`public.vector` 0.8.7，使用临时随机 schema；临时数据库已停止。`TestErrorLogsAgentDebugFlow` 和 `TestIntegrationErrorLogsProcesses` 均实际通过，后者包含真实 server/CLI 子进程、两团队、私有 Run、EPIPE、锁等待期间 SIGTERM 和重启快照回放。模型为确定性 Fake HTTP 服务，不是对真实模型的验收；未读取真实 `.env`，未连接开发库，未调用真实模型或 Embedding。

失败尝试同样保留：初轮 CLI 和数据库时区边界测试发现生产问题，修复后回归；另有未引用测试地址导致的 zsh 通配错误，以及 UTC 测试输入、事务统计快照两处夹具问题，修正后确认真实路径执行。详细命令、原因和最终结果见[阶段方案第 16 步实施记录](../plan/week4-stage5-search-error-logs.md)。下文历史审查中的构造器编译及迁移计数失败已完成正式适配，不代表当前仍失败。

## 八维度审查

### 1. 代码规范：通过

- 证据：`gofmt -l cmd internal` 无输出；启动入口位于 `cmd/`，业务实现位于 `internal/`；测试按 Store、Reader、配置、工具、HTTP、CLI 和进程边界组织。
- 关键流程有中文注释，说明预算继承、批准整批拒绝、事务回滚、快照回放和安全错误分类等不直观约束。
- 建议：保持当前目录职责和中文关键流程注释；后续修改同步维护阶段文档。

### 2. 逻辑正确性：通过

- 证据：`internal/store/error_logs_test.go` 覆盖严格 RFC3339、合法年份 1～9999、UTC 归一化、微秒上限和独立哈希期望；`internal/store/error_logs_integration_test.go` 覆盖半开时间范围、稳定排序、两团队各 500 条、幂等/冲突/并发和迁移升级。
- `internal/httpapi/error_logs_test.go` 与 `cmd/server/error_logs_integration_test.go` 证明成功路径、未批准拒绝、失败 Run 收尾、完整快照及重启回放行为。
- 建议：当前阶段无需修改；未来真实数据源接入时另行定义数据契约和验收边界。

### 3. 异常处理：通过

- 证据：Store、Reader、HTTP、CLI 测试覆盖取消、局部超时、查询/扫描/`rows.Err`/关闭失败、非法存量行、提交未知结果、回滚错误、短写和 EPIPE；测试同时检查 `errors.Is/As` 和对外安全错误分类。
- `cmd/error-logs-seed/main.go` 的输出编码在预检和最终写出共用上限，提交后错误明确区分已提交状态；未知提交结果优先于普通取消/超时。
- 建议：保留当前错误分类和 cause 保留策略；新增故障类型时继续避免输出底层敏感诊断。

### 4. 性能问题：通过

- 证据：查询采用单次参数化 SQL、数据库过滤和 `LIMIT`；种子导入使用批量读写，不做逐条 N+1；工具和输出均有上限。`internal/store/error_logs_integration_test.go` 实际验证两团队各 500 条及并发导入。
- 建议：本阶段没有大规模压测结论；若未来扩大数据量或接入线上来源，再单独安排索引和吞吐测试。

### 5. 并发安全：通过

- 证据：种子事务锁定团队行并在真实 PostgreSQL 中并发导入验证幂等；Reader 使用请求局部状态，批准配置为只读快照；全量 race 普通与数据库模式均通过。
- `cmd/server/error_logs_integration_test.go` 还验证数据库锁等待期间 SIGTERM 后无新增写入，避免把取消误报为已完成。
- 建议：保持无共享可变“当前团队”状态；分布式部署或动态配置刷新不属于本阶段能力。

### 6. 安全性：通过

- 证据：权限测试覆盖四角色、非成员、执行前降级、跨团队同编号/同哈希隔离；关键词控制字符在 SQL 前拒绝；查询参数化；日志摘要、完整模型输出、Token、DSN 和批准数据不写入日志或错误响应。
- `internal/httpapi/error_logs_test.go` 和真实进程验收确认未批准内容不会进入后续模型请求，失败 Run 不保存被拒绝日志内容。
- 建议：当前阶段无需修改；真实线上日志接入前必须重新确认脱敏、权限和模型外发边界。

### 7. 可维护性：通过

- 证据：模型外发配置、日志 Reader、Store、工具和 CLI 分属明确边界；没有新增多供应商网关、日志注册中心或通用故障注入框架；既有 `NewExecutor` 调用点已统一适配。
- `README.md`、阶段方案和前置决策已同步当前真实能力、运行顺序、Debug 入口及限制。
- 建议：后续只在出现第二个真实使用方或实际故障证据时抽象；不要将本阶段合成数据源扩展描述为线上日志平台。

### 8. 可测试性：通过

- 证据：新增正式测试覆盖成功路径和关键失败路径；`cmd/server/error_logs_integration_test.go:125` 的 `TestErrorLogsAgentDebugFlow` 可直接断点跟完整流程；全量普通、race、vet、build、格式和空白检查均已执行。
- 测试明确区分 Fake 模型、真实隔离 PostgreSQL 和真实子进程；数据库门禁 Skip 未被报告为通过。
- 建议：后续新增行为继续在同一阶段交付测试，并保留可重复的隔离环境；真实模型质量测试需单独标注。

## 审查发现

当前阶段没有必须修改的问题。此前中期审查发现的时间格式/年份边界、Reader 超时与错误链、环境示例遗漏，以及第 16 步正式测试暴露的 CLI 短写/提交分类/数据库时区边界问题均已修复并通过回归。

## 已知限制

- Fake 模型通过不等于真实模型能够正确选择工具或生成正确答案。
- 数据库验证仅覆盖 PostgreSQL 17.12 与 `public.vector` 0.8.7，不代表其他版本、生产规模或高并发性能。
- 提交不确定、回滚失败等部分路径使用确定性故障注入；真实数据库验证覆盖事务、约束、并发、锁等待取消和持久化，不冒充所有网络故障。
- 本阶段使用固定、非敏感合成日志，不接入线上日志平台，不提供自动脱敏。
- 开发库未迁移、未导入样例、未写入批准配置；阶段完成仍需 Owner 明确确认后才可提交。

---

## 历史中期审查

日期：2026-12-10。

修复进展：下文保留首次中期审查的原始结论与证据。Owner 随后授权修复的三项问题已完成针对性验证，详见文末；不代表第 16 步或整阶段验收通过。

## 结论与范围

- 当前阶段：第四周第五阶段 `search_error_logs`，审查提交实施的前 15 步。
- 基线：`main` 分支 `7f775b8`，审查当前实际 diff 和未跟踪的新增实现文件。
- 结论：有 3 项必须修改的问题，不能标记本阶段验收通过。
- 剩余工作：修复下列问题，完成第 16 步的正式测试与验收，再复审。本报告不代表第四周整体验收。
- 本次只审查，没有修复生产代码、适配正式测试或提交。临时探针已移除，隔离 PostgreSQL 已停止。

## 必须修改的问题

### 1. [P2] 时间解析未满足严格格式约束，合法年份下界也被拒绝

位置：`internal/store/error_logs.go:63`、`:85`、`:136`。

`ParseErrorLogTime` 使用 `time.Parse(time.RFC3339)`，额外校验只扫描点号小数；实际探针确认下列输入均被接受：

```text
2026-12-01T0:00:00Z
2026-12-01T00:00:00,123456Z
2026-12-01T00:00:00,123456000Z
2026-12-01T00:00:00+24:00
2026-12-01T00:00:00+00:60
```

这与方案的严格 RFC3339、最多 6 位小数秒约束不符，工具参数校验也会继承该问题。另一个探针确认：`0001-01-01T00:00:00Z` 可以解析，但共享校验中的 `IsZero()` 会拒绝这个方案允许的年份下界。

建议：标准解析前显式约束固定宽度时分秒、点号小数及偏移字段范围；UTC 归一化后的年份范围也统一校验。不能将合法的公元 1 年时间简单作为缺失标记，必填参数是否存在应在输入层判断。第 16 步补充上述反例与合法边界回归。

### 2. [P2] Reader 在批准检查耗尽预算时返回错误类别，超时包装还丢失原始 cause

位置：`internal/errorlog/reader.go:82`、`:102`；相关位置 `internal/store/error_logs.go:312`。

确定性 Fake 探针让查询返回合法日志，再让批准检查等待同一个操作 Context 到期后返回 false。实际得到 `ErrModelAccessNotApproved`，不是 `ErrSearchTimeout`。循环只在哈希前检查预算，批准拒绝分支会直接返回，绕过末尾的超时检查。

根据 `internal/httpapi/agent.go:289`、`:295` 的既有分类，此错误会映射到 403，而非局部预算耗尽应有的 500。这里 Reader 行为已直接复现，HTTP 映射结论来自代码核对，未执行完整 HTTP 端到端复现。

另一个 Fake 查询等待预算到期后返回 sentinel，Reader 虽返回超时，但 `errors.Is(err, sentinel)` 为 false：`searchError` 直接替换错误，丢失底层 cause。Store 的 `errorLogQueryError` 在 Context 结束时也有相同的丢失原因问题。

建议：依赖调用结束后及哈希/批准关键边界检查共享预算，父请求取消和局部超时优先于批准拒绝；用安全错误包装保留 cause 与可识别的 Context 分类，但对外错误文本仍不输出底层诊断。补充超时与批准失败同时发生、父请求取消、底层 cause 保留用例。

### 3. [P2] 第 15 步声称完成的环境示例实际上缺失

位置：`.env.example:133`；完成记录 `z_docs/plan/week4-stage5-search-error-logs.md:847`。

实际 `.env.example` 中不存在 `ERROR_LOG_SEARCH_TIMEOUT` 和 `ERROR_LOG_MODEL_ACCESS_ALLOWLIST`，也没有日志批准结构与候选来源说明。阶段文档却写明示例已经完整，README 也引导用户参考该文件。这使运行配置说明与实际交付不一致。

建议：补齐两个变量的默认值、结构、上限、候选来源、人工批准与重启语义，并同步真实完成记录。总体计划和边界文档中的阶段进度也应与实际状态保持一致，不能将计划描述为已交付能力。

## 改动文件与行为

新增生产文件：

- `cmd/error-logs-seed/main.go`
- `internal/config/error_log_model_access.go`
- `internal/errorlog/reader.go`
- `internal/errorlog/demo.go`
- `internal/store/error_log_seed.go`
- `internal/store/error_logs.go`
- `internal/store/migrations/0008_error_logs.sql`
- `internal/tool/error_logs.go`

修改生产文件：

- `cmd/agent-smoke/main.go`
- `cmd/server/main.go`
- `internal/auth/authorization.go`
- `internal/config/config.go`
- `internal/httpapi/agent.go`
- `internal/tool/executor.go`

现有测试调整：`cmd/server/main_test.go`、`internal/config/config_test.go`。

文档范围：`README.md`、`z_docs/plan/agent-v2-mainline-first-17-weeks.md`、`z_docs/plan/week4-confirmed-boundaries.md`、`z_docs/plan/week4-stage4-list-recent-commits.md`、`z_docs/plan/week4-stage5-search-error-logs.md`。其中包含既有规划调整，不全部视为本次实现新增。

行为变化：新增团队隔离的合成错误日志表、固定 500 条种子 CLI、按时间与过滤条件查询、逐条内容批准 Reader、Agent 工具定义/调用与 HTTP 错误分类接线。没有新增 HTTP 路由，没有接入线上日志系统，没有重写 Agent 主链。

## 实际验证

Go 使用 `/Users/mengxiangzhi/sdk/go1.25.1/bin/go`，`GOTOOLCHAIN=local`，取消外部验收门禁环境变量，未读取真实 `.env`、连接开发库或调用真实模型。

| 检查 | 实际结果 |
| --- | --- |
| `go build -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal` | 无输出。 |
| `git diff --check` | 通过。 |
| `go test -mod=readonly ./... -count=1 -timeout=15m` | 失败：tool、agent、httpapi 测试仍按四参数调用 NewExecutor；Store 迁移数量断言仍期望 7，实际为 8。其他包在获准重跑后通过或无测试文件。 |
| `go test -mod=readonly -race ./... -count=1 -timeout=20m` | 失败：同样存在构造器编译错误及迁移数量断言错误；不能称为全量 race 通过。未报告 DATA RACE。 |
| `go vet -mod=readonly ./...` | 失败：旧测试构造器参数未适配。 |
| 临时普通探针与 race 探针 | 均退出 1：各有 8 个失败断言，即五个严格时间反例、年份下界、批准超时类别、超时 cause 保留。race 探针未报告数据竞争。 |

全量测试使用如下环境前缀，避免误开真实外部验证：

```sh
env -u GOROOT -u DATABASE_TEST_URL -u PGVECTOR_TEST \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1 -timeout=15m
```

初次沙箱运行还出现本地 socket、Git confstr、PostgreSQL 共享内存或 Go 缓存权限限制；获准在沙箱外重跑后，这些环境错误消失。上表列出的最终失败不是这些沙箱问题。

新增 `internal/errorlog` 和 `cmd/error-logs-seed` 尚无正式测试文件。计划已明确正式新增/调整测试留到第 16 步，因此这里如实记录未完成验收，不将所有待补测试另列为前 15 步的生产缺陷。

### 真实隔离 PostgreSQL 与 CLI 探针

使用本机 PostgreSQL 17.12（Homebrew）和 public.vector 扩展，在 `/private/tmp/agent-v2-stage5-review.rW39y0` 创建临时集群，仅使用 Unix socket，端口 55485，无 TCP 监听。使用临时数据库、合成账号/团队和临时签名密钥；迁移包含 vector 0.8.7 校验。

以下断言通过：

- 全部 8 个迁移在空库执行，重复迁移幂等。
- 两个团队分别首次插入 500 条；重复导入各跳过 500 条。
- 时间半开区间、同时间按 ID 倒序、limit、团队隔离、空结果非 nil。
- `%` 按字面子串处理，没有变成 SQL 通配符。
- Reader 允许已批准记录，拒绝另一团队复用批准；两条结果只有一条批准时整次失败。
- 内容冲突不覆盖、不产生部分插入；两个并发导入正确补齐缺失记录，最终 500 条。
- 真实 CLI 重复导入返回 0 inserted / 500 skipped 和 500 项候选，输出不超过 256 KiB，不含日志摘要，stderr 为空。
- 使用合法的 600 字符团队 ID 时，CLI 在输出大小预检失败后不进入写入，stdout 为空，目标团队零行。

此外 Fake 工具探针确认 Viewer/Developer 被拒绝且未查询；Maintainer/Admin 可查询；NUL 与控制字符关键词被拒绝，字面空格关键词允许。确定性数据集为 500 条。

这些通过项不抵消临时探针整体的 8 个失败断言，也不替代第 16 步的正式回归测试。

## 八维度审查

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | gofmt 无输出；新增入口在 cmd，业务在 internal；Reader、Store 关键流程有中文注释。 | 保持当前职责划分，修复时同步修改不准确注释。 |
| 逻辑正确性 | 有问题 | `internal/store/error_logs.go:63`、`:136`；五个非法时间被接受，合法年份下界被拒绝。 | 修复问题 1，补边界回归。 |
| 异常处理 | 有问题 | `internal/errorlog/reader.go:86`、`:102`；批准超时类别及 cause 探针失败。 | 修复问题 2，保留安全诊断链。 |
| 性能问题 | 通过（当前有界范围） | `internal/store/error_logs.go:263` 单 SQL 过滤和 LIMIT；迁移第 47 行索引；500 条批量种子实际验证。 | 保持有界查询；本次没有大规模压测结论。 |
| 并发安全 | 通过（本次局部验证） | `internal/store/error_log_seed.go:82` 团队行锁；并发导入断言通过，临时 race 探针无数据竞争报告。 | 第 16 步仍需修好测试并跑通全量 race，不将局部结果扩展为全项目结论。 |
| 安全性 | 有问题（输入边界） | 问题 1 的时间输入约束未落实；角色、团队隔离、NUL 拒绝及逐条批准探针通过。 | 收紧时间边界，保留既有权限与外发隔离，并补正式负例。 |
| 可维护性 | 有问题 | `.env.example:133` 后没有新增日志配置，阶段完成记录却声称已交付。 | 修复问题 3，同步配置使用说明与实际状态。 |
| 可测试性 | 有问题（第 16 步未完成） | tool/agent/httpapi 旧测试编译失败；`internal/store/store_test.go:242` 迁移计数失败；两个新增包无测试文件。 | 第 16 步补齐正式测试及回归，跑通全量检查后再验收。 |

## 已知限制与停等

- 数据库验证仅覆盖本机 PostgreSQL 17.12，不能声称其他版本已验证；普通测试中数据库门禁 Skip 不算数据库通过。
- 未运行完整 Agent + Fake LLM + HTTP + Run 收尾/重启回放验收，未调用真实模型。
- 未专门验证从七迁移存量库升级的 fixture、提交结果不确定故障注入、EPIPE、全部输出大小边界；仍须第 16 步落实。
- Reader 的批准超时使用 Fake 精确触发；不代表普通内存白名单在正常负载下一定触发该竞态。
- 临时探针不作为正式测试交付；已清理，只保留本报告中的验证记录。
- 审查后停止，等待用户安排修复；不自动执行第 16 步、不自动提交。

## Owner 授权后的修复记录

2026-12-10，按“你修一下”的指令修改时间校验、Reader/Store 超时错误处理及环境示例，同步计划进度；未改变公共 API、依赖或数据库结构，未自动提交。

1. 问题 1：严格文本格式检查与标准日历解析组合，UTC 年份范围统一校验，合法公元 1 年起点不再被零值判断拒绝。原反例、合法边界、UTC 跨界和微秒精度探针通过。
2. 问题 2：依赖成功返回、哈希和批准之后检查预算；父请求结束优先，批准中局部超时不再误报未批准。安全包装保留查询 cause 与 Context 分类，`errors.Is/As` 及诊断不泄露探针通过。非法存量行仍归为数据故障，不误报用户参数错误。
3. 问题 3：实际补齐 `.env.example` 的两个日志变量及说明；使用项目的 dotenv 解析器读取示例，验证默认 5s 与空批准通过。历史完成记录已纠正。

验证：上述探针在 store/errorlog/config 三包执行 `-race -count=20` 全部通过；既有 config/server 测试、相关三包 vet、全量生产构建、格式及 diff 空白检查通过。临时探针已从仓库移出，源码保留在 `/private/tmp/agent-v2-stage5-fix.V5D0tg/`。

全量 test 和 vet 本次重跑仍失败，原因仍为旧测试 NewExecutor 参数未适配与 Store 迁移计数（计数只影响 test）。没有删除或跳过既有测试来掩盖失败，也没有将结果标记为通过。全量 race、数据库/模型验收和 HTTP/Run 端到端本次未重跑；正式测试与完整验收仍属第 16 步。
