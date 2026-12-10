# 第四周第三阶段：get_issue 租户隔离只读工具

- 方案确认及开始实施日期：2026-12-09。
- 前置条件：第四周第二阶段已按 Owner 指令提交 `3bada19`；周目标见[总体计划](agent-v2-mainline-first-17-weeks.md)，业务边界见[前置决策记录](week4-confirmed-boundaries.md)。
- 实施基线：独立仓库 `main` 分支，HEAD 为 `3bada19cc19621d5cb18e7632febc1e7ada011c8`；第 1 步开始时工作区干净。
- 当前状态：第 14 步正式测试、Debug 用例、全量验证及八维度审查已完成，14/14 步完成。普通/race、vet、build 和格式检查通过；审查无必须修改项。Owner 已确认并提交 `d2c5ce0`。验证仅为本机 PostgreSQL 17.12 与 Fake 模型，开发库未迁移。
- 本阶段共 14 步，每完成一步停等 Owner 明确确认；“继续”只授权下一步，不自动实施全部剩余步骤。实施者以 Owner 当次指令为准，不自动委派其他模型。
- 所有新增和调整的测试统一在第 14 步交付；中间步骤运行相关已有检查，如实记录失败或编译失败，不增加生产兼容绕过，不删除或跳过既有测试掩盖问题。
- 本文是已确认方案的文件版本，后续调整就地更新；发现范围或契约缺口先报告，未经确认不改变 API、依赖、数据结构或边界。

## 1. 目标与非目标

### 1.1 唯一主增量

让 Agent 在当前用户权限范围内查询本团队 Issue，返回查询结果，并沿用既有 Run 持久化、查询和幂等机制。

Owner 已确认：

1. Developer、Maintainer、Admin 可以读取本团队全部 Issue；Viewer 不可执行。暂不增加项目级或逐条读取授权。
2. 数据来源为本机 PostgreSQL 中的合成种子数据，不接外部工单平台；通过独立 CLI 显式导入，每租户固定 50 条。
3. 模型外发另按“团队、Issue 编号、内容哈希”白名单批准；可读取不代表可外发。
4. 合法查询在本团队找不到 Issue 时，工具正常返回未找到，Agent 可以解释结果；数据库故障、权限不足与外发未批准不伪装成未找到。
5. 本阶段必须完成真实数据库、登录、CLI、服务器及重启验收，模型使用确定性 Fake；不启用真实模型验收。

### 1.2 非目标

- 不增加 Issue HTTP API、编辑功能、搜索或列表。
- 不增加 Git/日志工具、MCP、通用权限框架、通用 Repository、动态工具注册中心或新依赖。
- 不增加项目表、Issue 历史版本表、外发许可表或工作流。
- 不改变 `documents` 文档问答模式，也不顺带扩展 `agent-smoke` 的演示范围。
- 不自动迁移开发库、创建实际账号/团队、认领旧数据、修改真实 `.env` 或调用真实模型。
- 不自动提交、推送或进入下一阶段；Git 工具、日志工具及第四周整体验收仍属后续工作。

## 2. 核心契约

### 2.1 数据与 Store 查询

- 新增 `internal/store/migrations/0006_issues.sql`，只创建 `issues`，不修改旧迁移，不在迁移中插入数据。
- 使用 `(tenant_id, issue_id)` 复合主键；`tenant_id` 外键关联 `tenants`，不级联删除。不为编号另建跨租户唯一约束。
- 业务字段为 `issue_id`、`title`、`description`、`kind`、`status`、`assignee`；另保存 `created_at`、`updated_at`。负责人只表示合成显示名称，不关联账号，也不授予访问权限。
- 编号为 1～64 字节 ASCII 字母、数字、下划线或连字符，精确匹配，不修剪。
- 标题非空、最多 200 字符；描述非空、最多 4096 UTF-8 字节；负责人允许为空、最多 64 字符。文本拒绝非法 UTF-8 和 NUL，数据库和 Go 校验保持一致。
- `kind` 固定为 `bug`、`requirement`；`status` 固定为 `open`、`in_progress`、`resolved`、`closed`。本阶段不实现状态修改或流转。
- Store 提供 `GetIssue(ctx, tenantID, issueID)`。参数化 SQL 同时限定团队和编号，一次查询；租户身份原样校验，不修剪、不回退 `local`。
- 不存在返回 `ErrIssueNotFound`；查询故障、无效持久化数据另行包装，不把数据库异常统一归为不存在。
- 数据库已有单次操作预算继续适用，继承父级更短期限，不为查询延长整请求预算。

### 2.2 内容哈希

- 使用 SHA-256，先写域标记 `issue-model-content-v1`，随后按固定顺序编码 `issue_id`、`title`、`description`、`kind`、`status`、`assignee`。
- 每个字段先写大端 uint64 字节长度，再写原始 UTF-8 字节；输出 64 位小写十六进制。不做修剪、大小写归一化或其他会改变原文的转换。
- 不包含时间戳、租户或哈希自身。租户由白名单另外绑定；本阶段工具不输出时间戳，所有可变业务输出字段都参加哈希。
- 从实际读取的字段重新计算哈希，不信任数据库缓存摘要；内容变化后，即使编号相同也不能沿用旧内容的批准。
- 读取和种子候选输出复用同一哈希规则，不分别手写两种序列化方式。

### 2.3 种子数据与 CLI

- 新增独立 `cmd/issues-seed`，无业务参数，仅支持帮助；不接受目标团队、Token 参数或外部数据文件。
- Token 只从进程环境 `AGENT_ACCESS_TOKEN` 获取，不从 `.env` 补齐。复用 JWT 验签与当前身份查询，要求当前团队 Admin。
- 固定数据集 `issue-demo-v1` 使用 `ISSUE-001`～`ISSUE-050`，覆盖两种类型、四种状态、不同负责人、未分配及相似标题。内容是可检查的非敏感演示资料，不读取用户文件或真实业务数据。
- 种子导入在一个事务内完成：锁定当前租户行，串行化同团队导入；批量插入缺失项并核对已有内容。相同则跳过，任一同编号内容不同则整体回滚，不覆盖已有记录。
- 重复执行不更新时间戳，不把相同内容描述为更新；不同团队独立导入。Store 写入只服务种子准备，不增加通用 CRUD。
- 提交结果不确定必须单独报错；提交成功后的输出失败不能描述为回滚。内部保留必要原因，外部只输出固定安全分类。
- CLI 不迁移数据库、不创建账号/团队、不调用模型；数据库结构由服务启动或现有测试夹具准备。
- 成功 stdout 返回 JSON，包含数据集版本、新增/跳过数量及 50 项白名单候选；不输出 Issue 正文、Token 或连接串。
- 白名单候选不是批准：CLI 不修改配置，Owner 检查演示内容后另行配置并重启。输出失败时，允许在核对状态后利用幂等重跑取得候选。

### 2.4 模型访问配置

新增 `ISSUE_MODEL_ACCESS_ALLOWLIST`，条目形状如下；占位符不是真实可加载的哈希：

```json
[
  {
    "tenant_id": "local",
    "issue_id": "ISSUE-001",
    "content_hash": "<64位小写十六进制>"
  }
]
```

- 默认空数组，不允许外发已有 Issue 内容；进程环境优先，显式空值清空批准，不回退 `.env`。
- 原始配置上限 64 KiB、最多 256 项。拒绝未知/重复字段、非法条目、通配符及重复团队/编号；同一团队/编号只允许一项哈希批准。
- 字段严格匹配；团队和编号原样保存，不通过修剪匹配另一身份。编号规则与 Store 一致，哈希必须是 64 位小写十六进制。
- 任一错误使整份配置加载失败，不能部分批准；格式化与错误不输出原始配置内容。
- 加载后不可变，变更需重启生效；不得自动批准新种子候选或变更后的哈希。
- 复用已有严格 JSON 解析机制，保持 `config -> store` 等现有依赖方向，不抽取通用许可框架。

### 2.5 工具与 Reader

- 新增 `get_issue` v1，参数只允许 `{"issue_id":"ISSUE-001"}`；沿用 8 KiB 原始参数上限。
- 严格拒绝重复键、未知字段、非法 UTF-8 和非法编号；禁止模型传入租户、用户、数据源或许可信息。参数错误不回显字段值或任意未知字段名。
- 成功结果包含 `schema_version: 1`、`data_source: "seed"`、`found: true` 和 `issue`；`issue` 包含六个业务字段及 `content_hash`，不直接序列化整个 Store 记录。
- 未找到结果为 `{"schema_version":1,"data_source":"seed","found":false,"issue":null}`，正常交给 Agent 说明本团队未找到。
- 使用具体 `issue.Reader` 编排 Store 查询与外发检查，不新增泛化 Repository。先取得当前团队记录；不存在正常返回，存在时才核对该编号及内容哈希的许可。
- 因而未找到不要求配置不存在记录的白名单；无白名单仍可返回未找到，但不得返回任何已有 Issue 内容。数据库故障始终报错，不模拟空结果。
- 未批准内容不进入工具成功结果、后续模型请求或 Run 工具快照；不能先返回正文再过滤。
- Reader 查询和校验共享 `DATABASE_TIMEOUT`，身份复查沿用现有上限；两者均继承整请求剩余期限。编码后的 JSON 最多 32 KiB，超限明确失败，不截断字段。
- `NewExecutor` 增加明确的 `*issue.Reader` 参数；nil 时不公布 `get_issue`，直接调用返回未知工具。生产服务器注入 Reader，`agent-smoke` 传 nil 并保持时间工具演示。
- 配置空白名单不等于工具未装配；存在 Reader 时仍公布工具，由执行时判断查询结果与批准范围。

### 2.6 权限及主流程

- 增加 `OperationGetIssue`：Developer、Maintainer、Admin 允许；Viewer 拒绝。
- 增加 `OperationSeedIssues`：仅当前团队 Admin 允许；不是全平台初始化权限。
- 用户/团队只来自可信身份。模型每次要求执行 `get_issue` 时，Executor 先复查当前账号、成员关系和角色，再进行业务查询。
- 本地 CLI 仍是受控本机入口，持有数据库和验签配置，不宣称能隔离掌握这些配置的本机操作者。
- 通过既有 `POST /agent` 和 `POST /conversations/{id}/runs` 的 `auto` 模式调用，不新增 HTTP 路由。
- `documents` 模式仍只走既有文档问答链；无模型配置时继续返回既有执行不可用错误，不为此增加成功假结果。

调用链：

```text
业务入口认证与角色检查
  -> Agent 分析/决策
  -> Executor 识别 get_issue
  -> Recheck 当前身份并执行 OperationGetIssue 授权
  -> Reader / Store 按可信团队和编号查询
  -> 不存在：正常未找到；存在：计算内容哈希并检查外发许可
  -> 有界工具结果
  -> Agent 回答
  -> 沿用已有 Run 收尾、私有归属及幂等重放
```

检查工具权限前可能已经调用分析/决策模型；外发拒绝保证的是 Issue 内容不进入后续模型，不宣称整个拒绝请求零模型调用。

## 3. 失败路径与兼容

| 场景 | 行为 |
| --- | --- |
| 非法模型工具参数 | 沿用工具失败分类，不执行 Issue SQL，不回显参数。 |
| 账号失效、成员移除、角色不足 | 沿用既有 401/403，不查询 Issue。 |
| 当前团队不存在该编号 | 正常返回 `found:false`；不能查询其他团队寻找同编号记录。 |
| 已有内容缺少批准或哈希变化 | `403 MODEL_ACCESS_NOT_APPROVED`，不产生含该内容的成功工具结果。 |
| Issue 数据库故障或非法持久化数据 | `500 INTERNAL_ERROR`；保留内部原因，不伪装成未找到或模型故障。 |
| Issue 局部读取超时 | 内部读取故障，保留 Context 原因；若整请求已经到期，优先使用整请求超时分类。 |
| 整请求超时或客户端取消 | 继续使用现有 504/取消行为，不重置请求预算。 |
| 工具 JSON 超限或编码失败 | 明确工具失败，不裁剪正文制造看似完整的成功结果。 |
| 种子已有内容冲突 | 整个事务回滚，不改写任何已有行。 |
| 种子提交结果不确定 | 单独报告不确定状态，不宣称成功或已回滚。 |

- 持久化执行失败继续使用既有失败 Run 收尾；成功结果沿用已有工具记录保存和幂等重放，不增加 Run 状态或表。
- 日志和错误响应不包含标题、正文、工具参数/结果、Token、配置原值或数据库诊断；错误链保留 `errors.Is/As` 能力，不单独记录解包后的敏感原因。
- 不增加权限缓存、外发许可热更新或历史快照回收；本阶段批准检查作用于新的 Issue 工具查询。

## 4. 改动文件与职责

以下为计划改动范围，不表示文件已经创建：

| 模块 | 文件 | 职责 |
| --- | --- | --- |
| Store | `internal/store/migrations/0006_issues.sql`、`internal/store/issues.go`、`internal/store/issue_seed.go` | 表约束、类型/哈希、租户精确查询及种子事务。 |
| Issue 业务 | `internal/issue/reader.go`、`internal/issue/demo.go` | 实际查询与外发编排、固定演示数据；不创建空框架。 |
| 配置 | `internal/config/issue_model_access.go`、`internal/config/config.go` | Issue 白名单解析、不可变读取与配置加载。 |
| 权限 | `internal/auth/authorization.go` | Issue 查询和种子导入角色矩阵。 |
| 工具 | `internal/tool/issue.go`、`internal/tool/executor.go` | 参数/输出、目录、身份复查及实际执行。 |
| 启动入口 | `cmd/issues-seed/main.go`、`cmd/server/main.go`、`cmd/agent-smoke/main.go` | 显式种子命令、生产装配及构造器调用适配。 |
| HTTP | `internal/httpapi/agent.go` | Issue 外发拒绝及内部读取错误的稳定分类；Run 复用既有映射。 |
| 文档 | 本方案、总体计划、前置决策、`README.md`、`.env.example` | 真实进度、运行顺序和配置示例。 |
| 测试 | 对应包的 `*_test.go`、`*_integration_test.go` 及必要既有测试适配 | 第 14 步统一交付，不以跳过测试保持绿色。 |

不顺带重构未触及模块；新增目录必须有本阶段真实职责。代码注释使用中文，关键流程解释目的、约束及失败处理原因。

## 5. 分步实施

| 步骤 | 交付 | 当前状态 |
| --- | --- | --- |
| 1 | 落盘方案，同步第二阶段已提交状态和第三阶段索引；核对工作区，不覆盖其他改动。 | 已完成 |
| 2 | 新增 Issue 表迁移及数据库约束，不对开发库执行迁移。 | 已完成 |
| 3 | 实现 Issue 类型、字段校验、内容哈希和 Store 精确租户查询。 | 已完成 |
| 4 | 实现种子写入事务、幂等核对、冲突回滚及提交结果分类。 | 已完成 |
| 5 | 固定 50 条演示数据及 `issue-demo-v1` 标识。 | 已完成 |
| 6 | 增加 `OperationGetIssue` 和 `OperationSeedIssues` 角色规则。 | 已完成 |
| 7 | 实现种子 CLI 的认证、当前团队导入和白名单候选输出。 | 已完成 |
| 8 | 实现 Issue 模型访问配置加载及不可变查询接口。 | 已完成 |
| 9 | 实现 Reader 的查询、未找到、内容哈希批准检查及安全错误包装。 | 已完成 |
| 10 | 实现 `get_issue` 参数、输出、目录、身份复查和 Executor 依赖调整。 | 已完成 |
| 11 | 完成服务器装配、HTTP 错误映射及既有生产调用方适配，保持文档模式和时间工具行为。 | 已完成 |
| 12 | 更新 README、环境示例和触及代码中的过时注释，明确迁移、登录、导入、人工批准、重启及调用顺序。 | 已完成 |
| 13 | 核对生产调用链、失败收尾和范围；整理待补测试，运行生产构建与静态检查，不宣称阶段验收通过。 | 已完成 |
| 14 | 集中新增和调整全部测试，执行验证并输出八维度审查记录，停等 Owner 确认。 | 已完成，等待阶段确认 |

中间步骤继续运行相关已有测试和必要检查。构造器或行为变更导致旧测试失败时如实记录，第 14 步统一适配；不得通过删除用例、无条件 Skip、生产测试字段或认证绕过消除失败。

## 6. 测试与验收

### 6.1 测试范围

- 单元测试：字段及哈希稳定性、字段变化使哈希改变、严格参数、白名单优先级与整份拒绝、角色矩阵、输出边界、安全错误、缺少 Issue 依赖。
- 隔离 PostgreSQL：迁移重复执行与表约束；精确租户 ID；不同团队相同编号但不同内容；未找到和数据库故障。
- 种子事务：首次、重复、并发导入；已有内容冲突整体回滚；不同团队互不影响；提交结果分类与输出失败后的状态说明。
- Agent/HTTP：工具目录；成功、未找到、无批准、内容变化失效、显式重新批准、跨团队批准无效；权限降级、成员移除、账号禁用和失败 Run 收尾。
- 外发边界：检查 Fake 模型实际收到的请求内容，不只断言 HTTP 状态；未批准的 Issue 不得进入成功工具结果、后续模型请求或 Run 工具快照。
- 真实进程：真实登录/JWT、种子 CLI、服务器、测试数据库与确定性 Fake 模型；覆盖两个团队、四种角色、保存/重启查询/幂等重放、查询不改 Issue 和日志脱敏。
- Debug：提供 `TestIssueAgentDebugFlow` 串联测试，使用隔离真实 PostgreSQL 和 Fake 模型，明确需要 `DATABASE_TEST_URL`，不称为无外部依赖单测。
- 既有回归：保留时间工具、文档检索、文档回答、业务授权及私有资源访问测试，不以新工具为理由削弱既有安全或失败路径断言。

### 6.2 验证命令

Go 使用绝对路径并移除外部 `GOROOT`；执行前确保真实模型和额外 smoke 开关未启用。下列为第 14 步应执行的命令，不表示已执行。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

# 无外部数据库的普通回归，环境门控 Skip 单独记录。
env -u GOROOT -u DATABASE_TEST_URL -u PGVECTOR_TEST \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./... -count=1 -timeout=15m

# 事先由验证环境提供指向专用测试库的 DATABASE_TEST_URL。
# 测试使用随机 schema；不得指向开发库或自动读取真实 .env 填入凭据。
env -u GOROOT -u PGVECTOR_TEST \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./... -count=1 -timeout=15m

env -u GOROOT -u PGVECTOR_TEST \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=15m

env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

数据库门控未启用或环境不可用时，必须记录未执行/Skip，不能将普通测试代替真实数据库和进程验收。若子进程需要定位 Go，则为该测试进程显式补充 SDK 的 `bin` 到 `PATH`，不改用户全局环境。

### 6.3 报告与停等

- 逐项说明实际通过、失败、Skip 和未执行项；区分真实数据库、合成业务数据、Fake 模型和真实模型。
- 按 `AGENTS.md` 覆盖代码规范、逻辑正确性、异常处理、性能、并发安全、安全性、可维护性、可测试性八项，每项提供结论、证据及处置建议。
- 包含当前阶段及剩余工作、改动文件、行为变化、验证结果、必须修改的发现和已知限制。
- 无问题也须等待 Owner 明确确认，不自动提交或进入 Git 工具阶段。

## 7. 实施记录

### 第 1 步：方案落盘与基线

- 已核实 `main` 分支和基线 `3bada19cc19621d5cb18e7632febc1e7ada011c8`，开始时工作区干净。
- 本步仅新增本方案，并同步总体计划、前置决策与第二阶段提交状态；保留第二阶段历史验证记录。
- 未创建生产或测试代码，未创建 Issue 表，未执行数据库迁移、种子导入、账号初始化或模型调用。
- 未读取或修改真实 `.env`，未提交或推送。
- 实际检查：`git diff --check` 无输出；新增方案另用 `git diff --no-index --check -- /dev/null ...` 检查，无空白错误输出（退出码 1 表示新文件与空文件有差异）；24 处本地 Markdown 链接均存在。改动范围只有上述 4 份计划文档。
- 未运行 Go 测试、race、vet、build 或真实环境验收：本步没有代码或数据库变更，这些验证不计为通过；本阶段最终验收仍按第 6 节执行。
- 已完成 1/14 步，剩余 13 步。下一步仅为新增 Issue 表迁移及约束，等待 Owner 明确确认。

### 第 2 步：Issue 表迁移及约束

- 新增 `internal/store/migrations/0006_issues.sql`：只创建 `issues`，不修改旧迁移、不插入数据。
- 结构：`(tenant_id, issue_id)` 复合主键；`tenant_id` 外键关联 `tenants(id)`，不级联删除；业务字段 `title`、`description`、`kind`、`status`、`assignee` 及 `created_at`、`updated_at`。
- 约束与 §2.1 一致：编号 1～64 字节 ASCII 字母/数字/下划线/连字符；标题非空且最多 200 字符；描述非空且最多 4096 UTF-8 字节；`kind` 与 `status` 固定枚举；负责人允许 NULL/空、最多 64 字符。未为编号建立跨团队唯一约束。
- 未迁移开发库，也未写入种子数据。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 隔离 schema 应用全部迁移 | 成功，迁移数量为 6。 |
| 临时约束探针（已删除） | 同一编号跨团队可共存；非法编号、空标题、超长标题、超长描述、非法类型、非法状态、缺失团队、超长负责人均被拒绝。 |
| 既有迁移数量断言 | 预期失败：`store_test.go` 与 `postgres_integration_test.go` 仍期望 5，第 14 步统一调整。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 未新增 Store 查询、类型或哈希；未运行全量测试、race、vet、build 之外的真实业务验收。
- 迁移数量断言失败是计划内的测试待调整项，不代表迁移失败。
- 已完成 2/14 步，剩余 12 步；下一步仅为 Issue 类型、字段校验、内容哈希与 Store 精确租户查询。停等 Owner 确认。

### 第 3 步：Issue 类型、校验、哈希与查询

- 新增 `internal/store/issues.go`：`Issue` 投影、`IssueKind`/`IssueStatus` 固定枚举、`ErrIssueNotFound`、`ErrInvalidIssueData`。
- `ValidateIssue` 与 §2.1 一致：团队/编号只校验不修剪；标题非空且 ≤200 字符；描述非空且 ≤4096 UTF-8 字节；负责人允许空且 ≤64 字符；拒绝非法 UTF-8、NUL 与未知枚举。
- `IssueContentHash` 使用 SHA-256，先写域标记 `issue-model-content-v1`，再按 `issue_id/title/description/kind/status/assignee` 顺序写大端 uint64 长度与原始 UTF-8 字节；不包含租户和时间戳。
- `GetIssue(ctx, tenantID, issueID)` 用一条参数化 SQL 同时限定团队与编号；不存在返回 `ErrIssueNotFound`，读取到非法持久化数据返回包装后的 `ErrInvalidIssueData`，查询故障保留 Context 分类。
- 未新增 CLI、模型访问配置、工具或种子写入；未迁移开发库。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 隔离 schema 临时探针（已删除） | 查询返回六项业务字段；标题变化后哈希改变且为 64 位小写十六进制；不存在编号与另一团队同编号均返回 `ErrIssueNotFound`。 |
| Store 单元测试 | 仅 `TestEmbeddedMigrationsAreUsable` 仍断言 5 个迁移而失败，按计划第 14 步调整。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 哈希尚无固定测试向量与边界用例，待第 14 步补齐；种子写入与 CLI 未开始。
- 已完成 3/14 步，剩余 11 步；下一步仅为种子写入事务、幂等核对与冲突回滚。停等 Owner 确认。

### 第 4 步：种子写入事务与幂等核对

- 新增 `internal/store/issue_seed.go`：`SeedIssues(ctx, tenantID, seeds)` 在单事务内导入。
- 先完整校验入参、团队一致性与输入内重复编号，并预计算内容哈希；任一非法直接返回，不开启事务。
- 事务内 `select ... from tenants where id=$1 for update` 锁定团队行，串行化同团队导入；团队不存在返回 `ErrIssueSeedTenantNotFound`。
- 读取当前团队已有行并重新校验、计算哈希：内容相同计入跳过且不更新时间戳；编号相同内容不同返回 `ErrIssueSeedConflict`，不返回部分计数并整体回滚。
- 缺少项通过一条 `unnest` 批量插入；空负责人存 NULL，读取时折叠为空字符串，哈希保持一致。
- 提交结果按既有认领事务的方式分类：明确回滚返回普通失败，发送 COMMIT 后断线/超时返回 `ErrIssueSeedCommitUnknown`；提交成功后才返回新增/跳过数量。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 首次导入 2 条 | `Inserted=2, Skipped=0`。 |
| 重复导入相同内容 | `Inserted=0, Skipped=2`，行数与时间戳不变。 |
| 同编号内容变化 | 返回 `ErrIssueSeedConflict`，结果为零值，事务回滚，未插入同批缺失项。 |
| 不同团队同编号 | 可独立导入。 |
| 团队不存在 | 返回 `ErrIssueSeedTenantNotFound`，不隐式创建团队。 |
| 生产构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 首次探针把不同团队的种子与目标团队混用，按预期得到入参错误；修正探针后单独验证了团队不存在分类，非产品缺陷。
- 固定 50 条演示数据、CLI 与并发导入专项测试留后续步骤；迁移数量断言仍待第 14 步调整。
- 已完成 4/14 步，剩余 10 步；下一步仅为固定演示数据集与 `issue-demo-v1`。停等 Owner 确认。

### 第 5 步：固定演示数据

- 新增 `internal/issue/demo.go`：`DemoDatasetVersion = "issue-demo-v1"`、`DemoIssueCount = 50`、`DemoIssues(tenantID)`。
- 编号固定为 `ISSUE-001`～`ISSUE-050`；10 个非敏感主题各重复 5 次并带场景序号，形成相似标题；两种类型交替、四种状态循环、负责人包含 alice/bob/carol/dave 与未分配。
- 每次调用返回新切片，修改返回结果不影响后续导入或候选输出；字段均通过 `store.ValidateIssue`，内容哈希复用 Store 规则。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 数量与编号 | 50 条，`ISSUE-001`～`ISSUE-050` 连续且唯一。 |
| 覆盖 | bug/requirement 各 25；四种状态齐全；未分配 10 条；10 个相似主题。 |
| 字段与哈希 | 全部通过 Store 校验，内容哈希可计算。 |
| 副本隔离 | 修改返回切片不改变下一次调用。 |
| 构建、格式、差异检查 | 通过、干净。 |

限制与停等：

- 首次探针把“相似标题”误判为“重复标题”，按前缀重新统计后通过；不是数据集缺陷。
- 候选输出与 CLI 留第 7 步；未连接或迁移开发库。
- 已完成 5/14 步，剩余 9 步；下一步仅为 `OperationGetIssue` 与 `OperationSeedIssues` 角色规则。停等 Owner 确认。

### 第 6 步：Issue 操作角色规则

- 修改 `internal/auth/authorization.go`：新增 `OperationGetIssue` 与 `OperationSeedIssues`，仍在显式 switch 中列举允许角色。
- `OperationGetIssue`：Developer、Maintainer、Admin 允许；Viewer 拒绝。
- `OperationSeedIssues`：仅 Admin 允许；不是全平台初始化权限。
- 未改变既有操作矩阵，未增加动态权限框架。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 临时矩阵探针（已删除） | 四角色对两个新操作的允许/拒绝均符合契约，拒绝返回 `ErrPermissionDenied`。 |
| `internal/auth` 既有测试 | 通过。 |
| 生产构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 新操作的正式单元测试留第 14 步，当前探针不计入阶段验收。
- 已完成 6/14 步，剩余 8 步；下一步仅为种子 CLI 的认证、导入与候选输出。停等 Owner 确认。

### 第 7 步：种子 CLI

- 新增 `cmd/issues-seed/main.go`：无业务参数，仅支持 `-h/--help`；Token 只从进程环境 `AGENT_ACCESS_TOKEN` 读取，不从 `.env` 或命令行补齐。
- 复用 `config.Load`/`LoadJWT`、`auth.NewTokenManager`、`auth.NewIdentityService`；验签并查库取得当前身份后检查 `OperationSeedIssues`（仅当前团队 Admin）。
- 调用 `store.SeedIssues` 导入固定 `issue-demo-v1`；不迁移数据库、不创建账号/团队、不调用模型。
- 成功输出 JSON：`dataset_version`、`inserted`、`skipped` 和 50 项 `{tenant_id, issue_id, content_hash}` 候选；不输出正文、Token 或连接串。
- 冲突、团队不存在、存量数据非法、提交结果不确定分别映射为固定安全分类；导入成功后输出失败提示核对状态后幂等重跑，不描述为回滚。

实际验证（隔离 schema，临时测试已删除）：

| 检查 | 实际结果 |
| --- | --- |
| `-h` | 输出用法，退出码 0，不需要 Token。 |
| 无 Token / 多余参数 | 固定错误，退出码 1，不回显参数。 |
| 首次导入 | `inserted=50, skipped=0`，50 项候选哈希均为 64 位小写十六进制。 |
| 重复导入 | `inserted=0, skipped=50`，候选仍为 50 项。 |
| 构建、格式、差异检查 | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 非 Admin 拒绝、冲突回滚、提交不确定与输出失败路径的正式测试留第 14 步；当前成功路径使用临时夹具验证。
- 候选仍需 Owner 人工检查后配置，不由 CLI 自动批准。
- 已完成 7/14 步，剩余 7 步；下一步仅为 Issue 模型访问配置加载。停等 Owner 确认。

### 第 8 步：Issue 模型访问配置

- 新增 `internal/config/issue_model_access.go`：`ISSUE_MODEL_ACCESS_ALLOWLIST`、`IssueModelAccessVersion`、`IssueModelAccessAllowlist`。
- 默认空数组；进程环境优先，显式空值清空批准且不回退 `.env`；原始上限 64 KiB、最多 256 项。
- 复用 `jsonstrict.Check` / `CheckExactFields`：拒绝重复字段、未知字段、第二个 JSON 值、非法条目、通配符、重复团队/编号；任一错误整份拒绝。
- 团队与编号只校验不修剪；编号规则与 Store/迁移一致；内容哈希必须为 64 位小写十六进制。
- 加载后不可变：`ForTenant` 返回副本，`IsApproved` 精确匹配团队+编号+哈希；`String`/`GoString` 脱敏。
- 修改 `internal/config/config.go` 注入配置字段；更新 `.env.example` 说明候选来源、人工批准、内容变化失效与重启要求。
- 未新增 Reader、工具或服务器装配；未连接或迁移开发库。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 合法两条（不同团队同编号） | 加载成功；`IsApproved` 仅匹配对应团队/编号/哈希。 |
| 未知字段、重复团队/编号、大写哈希、通配符团队、非法编号、尾随 JSON | 均整份拒绝。 |
| 空值 | 不批准任何条目。 |
| 只读与脱敏 | `ForTenant` 返回副本；`String` 不含哈希。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |

限制与停等：

- 正式配置单元测试留第 14 步；当前只验证了加载与匹配的主要路径。
- 已完成 8/14 步，剩余 6 步；下一步仅为 Reader 的查询、未找到、内容哈希批准检查与安全错误包装。停等 Owner 确认。

### 第 9 步：Issue Reader

- 新增 `internal/issue/reader.go`：`Reader`、`IssueStore`、`ModelAccess`、`ApprovedIssue`、`ErrModelAccessNotApproved`、`ErrReaderConfig`。
- `LookupApprovedIssue(ctx, tenantID, issueID)` 先用 Reader 超时包裹查询（继承整请求期限），调用 Store 精确查询；不存在返回 `Found:false, nil`。
- 只有记录存在时才用实际读取字段重新计算内容哈希，并通过 `IsApproved` 精确检查团队/编号/哈希；未批准返回 `ErrModelAccessNotApproved`，不返回正文。
- `access == nil` 表示没有任何批准；已有内容仍会被拒绝，未找到仍可正常返回。
- 数据库故障、存量非法数据与输入错误通过固定文本包装，保留 `errors.Is/As` 分类，不输出底层诊断。
- 未新增工具、服务器装配或 HTTP 映射；未连接或迁移开发库。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 未找到且无批准 | `Found=false`、`nil`，不要求白名单包含不存在编号。 |
| 存在且精确批准 | `Found=true`，返回内容哈希。 |
| 同团队其他编号 | 正常未找到。 |
| 内容变化 / nil access | 返回 `ErrModelAccessNotApproved`，不返回正文。 |
| 数据库故障 | 固定文本 `issue: lookup issue failed`，`errors.Is` 保留底层分类。 |
| 缺少依赖或超时非正 | 返回 `ErrReaderConfig`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |

限制与停等：

- 前两次探针分别因 Fake 忽略编号与期望值写错失败；修正 Fake 后通过，非产品缺陷。
- 正式 Reader 测试留第 14 步；编码后 32 KiB 工具上限留第 10 步。
- 已完成 9/14 步，剩余 5 步；下一步仅为 `get_issue` 参数、输出、目录、身份复查与 Executor 依赖调整。停等 Owner 确认。

### 第 10 步：get_issue 工具

- 新增 `internal/tool/issue.go`：`NameGetIssue`、严格参数 `{issue_id}`、稳定输出、32 KiB 上限、参数/查询错误分类。
- `Executor` 增加 `issues *issue.Reader`；`NewExecutor(searcher, identity, issues)`：`issues` 为 nil 时不公布工具，直接调用返回未知工具。
- `Definitions` 在 Reader 非 nil 时追加 `get_issue` 目录；空白名单仍公布工具，由执行时判断是否批准。
- `Invoke` 对 `get_issue` 先复查身份并检查 `OperationGetIssue`，再严格解码参数；租户、用户、数据源与许可不能由模型提供。
- 成功输出固定为 `schema_version=1`、`data_source="seed"`、`found` 和 `issue`（六个业务字段 + `content_hash`，不含租户/时间戳）。
- 未找到返回 `found:false, issue:null`；未批准保留 `issue.ErrModelAccessNotApproved`；数据库/存量数据故障包装为 `ErrIssueLookupFailed` 并保留底层分类；参数错误不触发查询。
- `cmd/server` 与 `cmd/agent-smoke` 暂时传 nil Reader，生产注入留第 11 步。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 目录 | Reader 非 nil 时时间+Issue 两项；nil 时仅时间工具，调用返回未知工具。 |
| 已批准查询 | 输出字段、哈希正确，不含 `tenant_id`/时间戳。 |
| 未找到 | `found:false`、`issue:null`，无错误。 |
| 未批准 | `errors.Is(..., issue.ErrModelAccessNotApproved)`。 |
| 非法参数 | 空对象、非法编号、未知字段、重复键、尾随 JSON 均返回 `ErrInvalidArguments`，未触发 Reader。 |
| Viewer | 返回 `auth.ErrPermissionDenied`。 |
| 数据库故障 | 固定文本、保留底层分类且不泄露诊断。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |

限制与停等：

- 探针曾因解析结构体缺少 JSON tag 误判输出失败；补 tag 后通过，非产品缺陷。
- 既有测试的 `NewExecutor` 调用尚未适配，按计划第 14 步统一调整；生产装配与 HTTP 映射留第 11 步。
- 已完成 10/14 步，剩余 4 步；下一步仅为服务器装配、HTTP 错误映射与生产调用方适配。停等 Owner 确认。

### 第 11 步：服务器装配与 HTTP 分类

- `cmd/server` 的 `buildAgent` 现在构造 `issue.NewReader(st, cfg.IssueModelAccessAllowlist, cfg.Database.Timeout)` 并注入 `tool.NewExecutor`；查询与校验共享 `DATABASE_TIMEOUT`。
- 未配置 `LLM_API_KEY` 时仍在构造 Reader 之前返回 nil Agent，认证与查询不受影响；`agent-smoke` 继续传 nil Reader，保持时间工具演示。
- `internal/httpapi/agent.go` 新增 `MODEL_ACCESS_NOT_APPROVED` 分类：
  - `issue.ErrModelAccessNotApproved` → 403 `MODEL_ACCESS_NOT_APPROVED`；
  - `tool.ErrIssueLookupFailed` → 500 `INTERNAL_ERROR`；
  - 既有身份/角色、文档模式、时间工具与 Run 收尾映射不变。
- 适配 `cmd/server` 测试夹具，为 Issue Reader 提供正的数据库超时；不连接数据库。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建、`gofmt`、`git diff --check` | 通过、干净。 |
| `cmd/server` 既有测试 | 通过（含“构建不探测外部依赖”与检索接线用例）。 |
| HTTP 工具链 403/500 正式用例 | 未执行：`internal/httpapi` 测试仍因旧 `NewExecutor` 调用无法编译，按计划第 14 步适配。 |
| 数据库/模型 | 未运行；开发库未迁移。 |

限制与停等：

- `MODEL_ACCESS_NOT_APPROVED` 与内部错误的端到端断言留第 14 步；当前只完成代码映射与构建检查。
- 已完成 11/14 步，剩余 3 步；下一步仅为 README、环境示例与过时注释更新。停等 Owner 确认。

### 第 12 步：运行说明与配置示例

- 更新 `README.md`：顶部状态改为第三阶段第 1～11 步已完成、第 12～14 步待交付；迁移范围改为 0001～0006；补充 `issues-seed`、`ISSUE_MODEL_ACCESS_ALLOWLIST`、人工批准与重启顺序；工具表新增 `get_issue`；HTTP 错误表新增 `403 MODEL_ACCESS_NOT_APPROVED` 与 Issue 查询故障 `500`；修正“生产不调用 buildAgent”、搜索团队固定 local 等过时描述。
- `.env.example` 在第 8 步已加入 `ISSUE_MODEL_ACCESS_ALLOWLIST` 示例、候选来源、内容变化失效与重启说明；本步复核无需重复修改。
- 未修改代码；未迁移开发库。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `README.md` 关键段落 | 已包含 0006、`issues-seed`、白名单、重启、`get_issue` 与 403/500 分类。 |
| `.env.example` | 已包含 Issue 白名单示例与限制说明。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 真实环境 | 未运行；开发库未迁移。 |

限制与停等：

- README 历史章节仍保留旧阶段记录；顶部与运行说明已标明当前状态，避免把历史能力当成当前验收。
- 已完成 12/14 步，剩余 2 步；下一步仅为生产调用链、失败收尾与范围核对，整理待补测试并运行生产构建与静态检查。停等 Owner 确认。

### 第 13 步：审查问题修复与生产链路核对

2026-12-09，Owner 授权先修复两项审查问题，再完成本步。未提前实施第 14 步，未修改仓库内测试、API、依赖、数据结构或权限边界。

#### 本步改动

- `internal/issue/reader.go`：查询返回后优先检查 Reader 的局部 Context；即使依赖在截止后返回记录或未找到，也不能作为成功。哈希计算与批准检查后再次核对同一预算；查询错误与 Context 原因保留在安全错误链中。
- `internal/store/issues.go`：查询故障复用已有 `claimDBError`，同时保留数据库 cause 和 Context 分类，格式化不暴露数据库诊断。
- `cmd/server/main.go`、`internal/tool/executor.go`：只修正触及调用链的过时注释，明确正式业务入口及 Issue 预算归属。
- 本方案、总体计划、前置决策和 `README.md`：同步至 13/14 步并记录未完成的验证，不另建重复方案。

#### 调用链与失败收尾核对

| 核对项 | 代码证据与结论 |
| --- | --- |
| 生产装配 | `cmd/server/main.go` 的 `buildAgent` 注入真实 Store、身份服务与 Issue Reader；唯一其他生产 `NewExecutor` 调用为 `agent-smoke`，传 nil 保持原时间工具范围。 |
| 路由与模式 | `internal/httpapi/agent.go` 的 `executeAgent` 由 `/agent` 和 Run 共用；auto 进入原工具链，documents 直接进入原文档链，没有新增 Issue HTTP API。 |
| 工具边界 | `internal/tool/executor.go` 的 `Invoke/authorize` 在查询前复查身份并执行 `OperationGetIssue`；团队取自可信身份，参数不能提供团队或许可。`internal/tool/issue.go` 在 Reader 成功后才编码有界结果。 |
| 内容外发 | Reader 先按团队精确查询，再计算实际内容哈希并检查批准；不存在正常返回，未批准不产生成功结果。`internal/agent/tool_loop_runtime.go` 只在工具成功后追加结果及进入下一轮模型。 |
| 失败分类 | `classifyAgentFailure` 优先判断请求 Context；整请求超时为 504、取消不写响应，Issue 局部读取超时与数据库故障为 500，未批准为 403，保留工具阶段标记。 |
| 失败 Run | `internal/httpapi/runs.go` 的 `finishFailedRun/persistFailedRun` 调用既有 `FailRun`，脱离请求取消后由 Store 限制收尾预算；`internal/store/run_completion.go` 不写失败工具快照或 assistant 消息，不覆盖已结束的 Run。 |
| 成功与重放 | 成功 Run 继续使用 `FinishRun` 保存工具结果；已有终态经 `serveRunReplay/GetRunResult` 返回，不重新执行 Agent。不把历史快照重放描述为新的批准检查。 |
| 种子命令 | `cmd/issues-seed/main.go` 验签并检查当前团队 Admin 后导入；Store 错误时不使用结果计数，提交不确定与提交后输出失败分别报告，不自动批准候选。 |
| 范围 | 仅新增 Issue 表及本阶段工具；未改旧迁移、`go.mod/go.sum`、Agent 编排和 Run 状态机；未加入 Git、日志、MCP、热更新或通用注册框架。 |

以上包含代码核对与下列定向验证，不代表新增 Issue 的全部 Run、权限及外发矩阵已经完成正式验收。

#### 第 14 步待补测试清单

所有项目均待交付或适配，不把临时审查探针算作仓库正式测试：

1. 适配 `internal/agent/helpers_test.go`、`internal/httpapi/{helpers,business_debug,business_regression}_test.go`、`internal/tool/{search,tool}_test.go` 的 `NewExecutor` 第三个参数；保留旧工具与业务断言，不通过生产兼容分支绕过。
2. 更新 `internal/store/store_test.go`、`postgres_integration_test.go`、`identity_migrations_integration_test.go` 的迁移数量预期，并新增第六个迁移的结构、约束、重复执行与回滚验证；不能只改数字而丢失旧数据断言。
3. Store：编号/文本/枚举边界、哈希固定顺序与长度编码、六字段变化、租户及时间戳不参与摘要；真实数据库查询隔离、未找到、非法存量和故障。错误断言同时验证 `errors.As` 保留 `PgError`、`errors.Is` 保留 Context，格式化不得泄露诊断。
4. Reader：找到、未找到、无批准、哈希变化、跨团队批准无效；父 Context 取消/超时；依赖在局部到期后返回记录、未找到或错误；哈希/批准阶段预算耗尽，包括批准返回 true/false。检查错误优先级和零值失败结果。
5. 种子与 CLI：固定 50 条及覆盖面；首次、重复、同团队并发、跨团队、内容冲突回滚、数据库错误、提交不确定与提交后输出失败；Token 仅来自进程环境，当前 Admin 权限及候选不是自动批准。
6. 配置：环境优先、显式空值、大小/数量限制、重复键/条目、未知字段、非法 UTF-8、通配符、哈希格式、整份拒绝、不可变副本及脱敏格式化。
7. 权限与工具：两种新增操作的四角色矩阵；缺失 Reader 的目录和调用行为；严格参数、输出形状与上限；身份失效/权限降级后不执行 Issue 查询，仍保留时间工具和文档工具回归。
8. Agent/HTTP/Run：成功、未找到、未批准、内容变化与重新批准、跨团队、局部超时、整请求超时/取消及数据库故障；核对状态码、失败 Run 终态、Stage/Op、无失败工具快照、无后续模型内容外发。
9. 真实进程：专用测试库、两团队四角色、真实登录/JWT、CLI 导入、服务重启查询、幂等重放不调用模型、查询不改 Issue、日志脱敏；对话与 Embedding 使用 Fake，不开启真实模型。
10. 提供 `TestIssueAgentDebugFlow`，明确隔离 PostgreSQL 依赖；完成全量普通/race、vet、build、格式检查及八维度审查，逐项报告失败与 Skip，再停等 Owner。

#### 实际验证

所有 Go 命令使用指定 SDK，并设置 `env -u GOROOT GOTOOLCHAIN=local`；关闭真实模型与额外 smoke 开关。首次沙箱执行因 Go 缓存写权限和 Fake 监听端口被拒而失败，获准后重新执行；权限失败不归为产品回归。

| 验证 | 本步结果 |
| --- | --- |
| `go build -mod=readonly ./...` | 通过。 |
| `go vet -mod=readonly ./...` | 未通过：agent/httpapi/tool 的旧测试缺少 `NewExecutor` 第三个参数，待第 14 步适配。 |
| `go vet -mod=readonly ./internal/issue ./internal/store ./internal/config ./internal/auth ./cmd/server ./cmd/issues-seed ./cmd/agent-smoke` | 通过；不能代替全量 vet。 |
| 关闭数据库开关的全量普通/race 回归 | 均未通过：上述三包测试无法编译，`TestEmbeddedMigrationsAreUsable` 仍预期 5 个迁移、实际 6 个。门控未执行的数据库/真实模型验证不计通过。 |
| 既有临时探针，经 `go test -overlay` 定向 `-race` 复跑 | `TestReviewIssueReaderDeadline` 的找到/未找到分支、`TestReviewIssueQueryKeepsCause` 均由失败转为通过；成功与拒绝控制、种子隔离/幂等/冲突和同团队并发导入探针通过。 |
| `TestReviewIssueProcessFlow` 临时真实进程探针，`-race` | 通过：真实登录、CLI 首次导入 50 条/重复跳过、批准查询、内容变化后 403 且正文未进入后续模型、数据库故障 500。 |
| 已有 `TestIntegrationBusinessAuthorization`、`TestIntegrationQueryAfterRestart`、`TestIntegrationDocumentAnswerAfterRestart`、`TestIntegrationAgentDocumentSearch`，`-race` | 全部通过；验证原业务授权、持久化重启和文档链回归，不能代替 Issue 专项全部用例。 |
| 已有 `TestIntegrationFailRun`，`-race` | failed/canceled 两项通过，不写 assistant/工具记录；新增 Issue 专项收尾断言仍待第 14 步。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过。 |

真实数据库验证仅使用 `agent_v2_test` 的随机隔离 schema 并由夹具清理，本机 PostgreSQL 为 `17.12 (Homebrew)`；对话和 Embedding 均为 Fake。临时探针位于 `/private/tmp`，通过 overlay 注入，未新增或修改仓库测试，不能作为可重复交付的正式测试替代品。本步未重复运行先前采用“失败计数必须清零”额外断言的探索探针，该项不列为本次通过项。

两项已确认生产缺陷已修复并通过既有复现探针。阶段仍未验收：全量测试及 vet 尚不通过，批准阶段超时等正式覆盖待第 14 步交付。开发库未迁移、未创建实际账号、未改真实 `.env`、未调用真实模型、未提交。

- 已完成 13/14 步，仅剩第 14 步集中测试与验收；等待 Owner 明确确认，不自动继续。

### 第 14 步：正式测试与阶段审查

2026-12-09，Owner 授权继续本步。生产行为保持第 13 步修复后的契约；本步只增加/适配测试及更新文档，不增加 API、依赖、表或后续工具。审查范围为 `main` 上相对 `3bada19` 的实际修改与新增文件；不把未跟踪文件漏出审查范围。

#### 交付文件与测试覆盖

| 文件 | 实际交付 |
| --- | --- |
| `internal/store/issues_test.go` | 字段边界；独立长度编码预期、六字段变化及团队/时间戳不参与哈希；提交成功、确定回滚、网络/提交结果未知和发送前取消分类。 |
| `internal/store/issues_integration_test.go` | 真实查询隔离、幂等时间戳不变、冲突与插入/提交失败回滚；四路并发导入；持锁查询超时、数据库原因保留；第六个迁移的约束、重复升级和失败原子回滚。 |
| `internal/issue/reader_test.go` | 固定 50 条数据与副本；批准、拒绝、未找到、内容变化及异常；父级取消/期限、局部到期后依赖仍返回记录/未找到/错误；批准 true/false 返回时预算已耗尽的拒绝。 |
| `internal/config/issue_model_access_test.go` | 配置优先级与显式清空；错误整份拒绝、重复键/条目、大小/数量和格式限制；精确团队匹配、不可变副本、并发读取与安全格式化。 |
| `internal/tool/issue_test.go` | 缺少依赖、目录副本；严格输入和身份复查；固定输出形状、最大合法字段的 JSON 转义与完整性；错误链、拒绝前零查询。 |
| `internal/httpapi/issue_test.go` | 两个 HTTP 执行入口的成功/未找到/未批准/故障/局部超时；执行中角色降级、账号禁用和成员移除；真实捕获 Fake 模型请求，检查外发与日志；请求取消/超时后的 Run 收尾。 |
| `internal/httpapi/issue_debug_test.go` | `TestIssueAgentDebugFlow`：同进程真实 PostgreSQL、登录/JWT、Agent/工具/Reader/Store、结果保存及幂等重放，适合 IDE 单步调试。 |
| `cmd/issues-seed/main_test.go` | 参数、帮助、Token 只来自进程环境、取消、输出/诊断失败及安全错误分类；临时 `.env` 不补齐 Token。 |
| `cmd/server/issue_integration_test.go` | 真实登录和服务器/CLI 进程；50 条候选与内容哈希一致、重复导入、四角色、两团队同内容同编号仍不能共用批准；成功/失败 Run、重启、重放、重新批准、真实 stdout 断管后已提交状态及日志脱敏。 |
| 既有测试适配 | Agent/HTTP/tool 构造器增加明确 nil 参数，保持原工具范围；Store 迁移数量与名称扩至 6 并保留历史数据检查；权限矩阵补两种操作四角色；配置夹具隔离新增白名单环境变量。 |
| `cmd/server/document_search_integration_test.go` | 保留原日志关联断言，但移到既有 `process.stop` 后，等待子进程日志复制完成，消除响应与日志管道不同步造成的误报。 |
| `README.md`、本方案、总体计划、前置决策 | 当前进度、Debug 入口和验证边界；纠正当前运行说明中模型未装配、文档 CLI 固定 local/自动迁移的过时描述。 |

第 13 步临时 overlay 探针未成为生产依赖；本步所有验证使用仓库正式测试，不需要 `/private/tmp` 探针文件。

#### 真实执行结果

命令使用 `/Users/mengxiangzhi/sdk/go1.25.1/bin/go`，统一 `env -u GOROOT GOTOOLCHAIN=local` 和 `-mod=readonly`。真实数据库轮次显式设置 `DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable`；关闭 `PGVECTOR_TEST`、`DOCUMENT_IMPORT_REAL_TEST`、`DOCUMENT_SEARCH_REAL_TEST`、`AGENT_DOCUMENT_SEARCH_REAL_TEST`、`DOCUMENT_QUALITY_REAL_TEST`、`DOCUMENT_QUALITY_REVIEW`。未读取实际 `.env` 或供应商密钥。

| 实际命令/验证 | 结果 |
| --- | --- |
| 不设置数据库开关：`go test ./... -count=1 -timeout=15m` | 通过；门控数据库/真实模型用例 Skip 不计外部验证。 |
| 不设置数据库开关：`go test -race ./... -count=1 -timeout=15m` | 通过，无 race 报告。 |
| 专用测试库：`go test ./... -count=1 -timeout=15m` | 首轮既有文档检索日志关联断言失败；修正测试同步点后全量重跑通过，服务器包 64.735s、Store 27.702s。 |
| 专用测试库：`go test -race ./... -count=1 -timeout=15m` | 全量通过，无 race 报告；服务器包 71.902s、Store 30.862s。 |
| Issue 关键用例连续三轮 `-race -count=3` | `TestIntegrationIssueLifecycle`、`TestIssueAgentDebugFlow`、`TestIssueRequestEndFinalizesRun`、`TestIntegrationIssueConcurrentSeed`、`TestReaderBudgetCoversQueryAndApproval` 全部通过。 |
| 新增数据库门控：移除 `DATABASE_TEST_URL` 后定向 `-v` | 真实 Issue 进程、Debug、Store 查询用例均明确 Skip；没有转连开发库，不计为数据库通过。 |
| `go vet ./...`、`go build ./...` | 均通过；此前旧构造器导致的编译阻挡已消除。 |
| `gofmt -l cmd internal`、`git diff --check` | 均无输出，通过。 |

过程中失败与处置完整记录：

1. 新迁移回滚测试最初用解析后 SQL 重建历史文件，导致历史校验和不匹配。改为读取原始嵌入字节后通过；没有放宽生产防篡改校验。
2. Debug 首轮复用的隔离库夹具只有用户，直接 `CreateTenant` 被 `ErrIdentityNotInitialized` 拒绝。改为用独立测试 Owner 走正式 `BootstrapOwner` 后通过；没有新增认证绕过。
3. 首轮全量数据库测试在文档检索重启时立即查询父进程日志，出现关联记录暂未到达。HTTP 响应与 `exec.Cmd` 日志复制没有同步保证；将同一 request/run ID 断言放到既有进程停止及 Wait 之后。定向重跑及修改后的全量普通/race 均通过；没有删除断言或更改业务日志。

上述均为测试夹具或断言同步问题，未据此修改生产行为。旧构造器/迁移数量适配保留原断言含义；阶段过程中出现过的失败不抹除，不把最后一次成功说成所有轮次从未失败。

#### 八维度审查

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | gofmt、vet、diff 检查；入口 `cmd/issues-seed`，业务 Store/Reader/tool 分层，关键流程中文注释。 | 保持当前职责和注释，不追加无实际用途的框架。 |
| 逻辑正确性 | 通过 | `reader.go:69` 查询/批准预算检查；`TestReaderBudgetCoversQueryAndApproval`、`TestIssueRequestEndFinalizesRun`；真实幂等/回滚/重启用例。 | 保留这两项历史缺陷的正式回归；数据或输出契约改变时同步边界用例。 |
| 异常处理 | 通过 | `issues.go:165` 保留数据库原因；`TestIntegrationIssueQueryErrors`、`TestIssueSeedCommitClassification`；真实断管输出后数据库已提交用例。 | 不单独输出解包后的数据库诊断；提交结果未知不能自动当回滚重试。 |
| 性能问题 | 通过（本阶段范围） | `issues.go:156` 复合主键精确单查询；`issue_seed.go` 批量插入，50 条固定数据；白名单最多 256 条，工具输入/输出有界。 | 不外推为大数据量或高并发验收；当前无证据要求新增索引/缓存。 |
| 并发安全 | 通过 | 全量 race 与三轮四路并发种子测试；团队行锁保证导入串行；配置只读并发测试和结果副本断言。 | 保持构造后只读与事务锁边界，扩展写能力时重新审查。 |
| 安全性 | 通过 | `TestIssueHTTPAndRunBoundaries`；真实两团队相同内容仍拒绝共用批准、四角色、禁用/移除、实际模型请求及日志脱敏断言。 | 继续区分可读取与可外发；历史快照不等于新查询批准，不扩大到公网安全声明。 |
| 可维护性 | 通过 | 实际 diff 无新依赖、HTTP 路由或通用注册框架；原文档链与时间工具回归保留；测试复用现有真实进程和隔离库夹具。 | 不顺带重构未触及模块；新增测试夹具只服务本阶段真实用例。 |
| 可测试性 | 通过 | 正式测试覆盖成功与关键失败，整段比较幂等快照；错误链、模型调用数、DB 零写入等断言；缺测试库明确 Skip，Debug 可同进程断点。 | 保留失败判据与独立校验，不能只断言 HTTP 200 或静默跳过数据库验证。 |

#### 审查发现与已知限制

- 本轮最终无必须修改问题。前两项生产缺陷已有正式回归；不额外列不影响本阶段正确性、安全和验收的风格项。
- 真实外部验证仅为本机 PostgreSQL `17.12 (Homebrew)`、现有 pgvector `0.8.7`、本地 HTTP/JWT 与真实 CLI/服务进程。Issue 数据为合成种子；对话和文档回归 Embedding 都是 Fake，没有调用真实供应商或 Ollama，不代表真实问答质量、其他 PG 版本或公网部署。
- 提交不确定分类由确定性事务 Fake 验证；真实 PostgreSQL 验证覆盖约束导致的明确回滚，未通过破坏网络制造 COMMIT 确认丢失。
- 哈希计算是有字段上限的同步操作，测试覆盖哈希规则与查询/批准阶段耗尽的共同预算；未增加生产时钟注入来强制命中哈希指令内部的截止瞬间。固定输出结构的编码失败、合法字段无法达到的 32 KiB 超限分支不伪造为已触发；已验证最大合法字段经 JSON 最坏转义后仍完整且有界。
- CLI 和 Store 仍面向可信本机操作者；读取权限/外发批准不限制掌握数据库及签名配置者直接操作。配置变更需重启，批准针对新查询，不回收历史 Run 快照。
- 所有数据库写入和迁移均在专用测试库随机 schema 内完成，由测试夹具清理；开发库未迁移、未创建实际账号/团队、未改真实 `.env`、未提交或推送。

完成 14/14 步，本阶段剩余实施步骤为 0，等待 Owner 明确确认。第四周 Git、日志工具及整体验收仍为后续工作，不自动拟方案或继续实施。

### Owner 提交确认

- 上述审查汇报后，Owner 明确要求“提交”，已在 `main` 创建提交 `d2c5ce0452f0e873f491997133d4e08fafd84dc5`，提交信息为“feat: 完成 get_issue 工具、外发审批与阶段验收”；Git 提交时间为 2026-12-09。
- 提交后工作区干净，未推送远端。本记录于 2026-12-10 第四阶段第 1 步补充，不覆盖上文各次实施、验证及停等时的历史结论。
- Owner 随后确认第四阶段方案并要求实施；参见[list_recent_commits 本地 Git 只读工具](week4-stage4-list-recent-commits.md)。第三阶段的真实模型、开发库和其他环境验证限制继续保留。
