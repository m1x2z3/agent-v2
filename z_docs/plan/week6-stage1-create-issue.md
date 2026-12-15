# 第六周第一阶段：create_issue 写入契约与幂等执行

- 2026-12-15，基线 `main@5a9a8d8`。6/6 步已完成，首审 3 项 P1、3 项 P2 均已关闭，**正式复审通过**，已获提交授权。详见[审查与整改记录](../code_review/week6-stage1-create-issue.md)。
- 依据：[总体计划第 6 周及第 9 节](agent-v2-mainline-first-17-weeks.md)、[原 Issue 查询契约](week4-stage3-get-issue.md)、[协作约定](../../AGENTS.md)。
- 本周共六个阶段：**1. 写工具与幂等执行**、2. 审批系统、3. Eino Workflow 编排、4. 审批暂停与恢复、5. 写操作可靠性、6. 整周集成验收。本文只展开第一阶段。
- 第二阶段审批系统及后续方案单独确认，本阶段不接入审批或生产写入口。

## 1. 目标与非目标

只交付一个内部写能力：为当前团队准备 `create_issue` v1 提案，并在隔离 PostgreSQL 中证明同一操作最多创建一条 Issue，且能核对提交结果。**准备提案不写入，现有生产入口的写执行次数必须为 0。**

### 第一阶段方案决策

| 决策 | 建议 | 直接影响 |
| --- | --- | --- |
| 写入目标 | 沿用本机 PostgreSQL 的 `issues`，新增来源和创建信息。同一行既是目标，也是成功去重证据。 | 不分裂团队编号空间，不新建通用操作表；不代表已接通外部工单系统。 |
| 发起权限 | 当前团队 Developer、Maintainer、Admin 可以申请；Viewer 不可。`create_issue` 始终高风险。 | 任何角色都不能免审批。申请资格不授予审批权，审批人规则另行确认。 |
| 查询与外发 | `get_issue` v1 仅返回合成种子。命中新建记录时明确拒绝外发，沿用 `MODEL_ACCESS_NOT_APPROVED`。 | 不把新内容标成 `seed`，不把已存在伪装成未找到；写入批准和模型外发许可相互独立。 |

不做审批表或 API、Run 状态变更、Workflow、恢复调度、通用重试、Redis、编辑或删除 Issue。不向 Agent、MCP、HTTP、CLI 发布写入口，不增加依赖、配置、注册中心或调试开关。不得为演示临时开放免审批写入。

## 2. 核心契约

### 2.1 提案与身份

模型只能建议以下三个必填字符串，顺序不限：

```json
{"title":"合成示例","description":"合成问题描述","kind":"bug"}
```

- 原始参数最多 8 KiB，合法 UTF-8，单个 JSON 对象。复用 `tool.decodeArguments` 的严格检查，拒绝重复键、大小写别名、尾随值、未知字段、缺失、`null` 和非字符串。拒绝模型指定身份、编号、版本、状态、负责人、风险、审批结论或目标地址。
- 标题非纯空白、最多 200 个字符，描述非纯空白、最多 4096 UTF-8 字节，均拒绝 NUL。`kind` 仅 `bug`、`requirement`。解码后保留原文，不修剪、截断或归一化。固定 `status=open`、未指派（数据库 `NULL`）。复用 `store.ValidateIssue` 对完整记录校验，提交前再次校验。
- `tool.PrepareCreateIssue` 只准备提案。复用 `IdentityRechecker.Recheck`，用返回的新身份调用 `auth.WithIdentity` 和 `auth.Authorize(OperationRequestCreateIssue)`；团队和发起人只取本次可信身份，不能回退旧角色或默认团队。无凭证、角色、`approved` 布尔值进入提案。
- 服务端固定工具名 `create_issue`、版本 `1`、目标为本团队本地 Issue、前提为目标编号未被占用。风险由操作类型决定，不取决于正文、模型或申请人的角色。提案不是授权凭据；不得持久化原 JWT 或在恢复时复用旧身份快照。

### 2.2 操作身份与有效期

- 每个新提案由服务端用 `crypto/rand.Reader` 独立生成两个 16 字节随机值，编码为 `op_` 加 32 位小写十六进制、`NEW-` 加 32 位小写十六进制，分别作为操作 ID 和 Issue 编号。随机源失败终止，不回退时间戳或常量。
- 后续接入审批时，首次接受提案必须在等待前持久化这两个值和完整执行字段。重放同一申请要加载原提案，不能重新准备或生成新 ID。请求 ID、Run ID、HTTP `Idempotency-Key`、标题、摘要或外发 `IssueContentHash` 都不能替代操作 ID。
- 去重键为 `(tenant_id, create_operation_id)`。同一团队同操作仅在发起人、工具及版本、目标编号、标题、描述、类型、初始状态和未指派前提逐项完全一致时返回原结果。比较解码后的类型化字段，不比较 JSON 排版，不只比较摘要。
- 同键不同绑定拒绝，不能换号、覆盖或泄露原结果。不同操作同编号冲突；不同操作不同编号即使文案相同也是两次独立申请。不同团队相同操作 ID 互不影响。
- 成功去重证据随 Issue 保留，无 TTL，不回收或复用操作 ID。本阶段没有更新和删除入口。审批有效期与去重有效期是两件事，过期不得发起新的执行。若未来允许编辑、删除或归档，先重新确认不可变创建证据的保存方式。

### 2.3 数据结构与兼容

新增 `internal/store/migrations/0010_issue_creation.sql`，只扩展 `issues`，不修改 `0001` 至 `0009` 的原始字节。保留现有 `(tenant_id, issue_id)` 主键、团队外键及业务字段约束。

| 字段 | `seed` | `created` |
| --- | --- | --- |
| `source` | 原有合成记录及种子导入 | 仅内部新建操作 |
| `created_by` | `NULL` | 非空，外键指向 `users(id)`，不级联删除，不依赖可移除的成员行 |
| `create_operation_id` | `NULL` | 非空，符合操作 ID 格式 |
| `create_tool_version` | `NULL` | 非空整数，当前只允许 `1` |
| 业务字段 | 保留原约束和时间戳 | 新编号格式，`open`，`assignee IS NULL`，其余沿用原约束 |

1. `source` 非空，迁移中将存量标记为 `seed`，随后去掉临时默认值，插入必须显式指定来源。执行前确认旧数据符合原合成数据约定，来源不明先停下，不按编号猜测。迁移不创建测试数据、不重算哈希、不改原业务字段。
2. 用互斥 `CHECK` 明确各分支的 `IS NULL` / `IS NOT NULL`，不能让 SQL 的空值语义放过半套元数据。对非空操作 ID 建团队内唯一索引，不能用应用层先查代替数据库约束。
3. `SeedIssues` 只显式写 `seed`，`readIssueSeedState` 只读取种子。与已创建记录撞号时按主键冲突整体回滚，不能跳过、覆盖或把其正文列为白名单候选。现有 50 条种子重复导入不变。
4. `Store.GetIssue` 仍按团队和编号一次精确查询。只向上返回种子字段；命中 `created` 返回零值及专用 `ErrIssueNotSeed`，由 `issue.Reader` 在计算哈希、查询白名单之前转为 `ErrModelAccessNotApproved`。未知来源按存量损坏处理。真正不存在仍为 `found:false`，跨团队不探测。
5. [工具输出](../../internal/tool/issue.go)固定 `data_source=seed`，不扩充成功协议。新建正文不得进入 MCP、后续模型输入、工具快照或日志。API 和 MCP Server 均会运行迁移；首笔业务写入前必须确认所有读取进程已升级，不能让旧读取程序把新行当种子。

## 3. 调用链与事务

```text
内部提案：严格解码 -> 复查身份和申请资格 -> 生成双 ID -> 校验完整提案 -> 返回需审批的提案
                                                                      到此结束
隔离库测试：构建固定提案 -> 开启事务 -> 锁定并复查 -> 核对操作和目标 -> 插入或复用 -> 提交
提交结果未知：停止写入 -> 新连接只读核对原团队、操作和完整提案 -> 已确认 / 冲突 / 仍待核对
```

两条路径在本阶段**不连接**。写原语 `createIssueTx` 和核对函数均留在 `internal/store` 包内，不导出接受提案即可写入的方法。正式接入前，必须由可信生产事务核验持久化的真实审批、审批人当前资格、绑定、有效期和资源前提，再在同一事务内调用写原语；不允许调用方传 `approved=true` 或注入放行回调。

1. 事务所有者负责开启 `READ COMMITTED`、提交、清理和总预算；本阶段由同包集成测试驱动。`createIssueTx` 接收现有 `pgx.Tx`，不自行提交或另开连接。所有业务 SQL 参数化，沿用 `DATABASE_TIMEOUT` 并继承父 Context 更短期限。
2. 按[成员管理](../../internal/store/team_members.go)和[本机维护](../../internal/store/identity_writes.go)的顺序，先锁团队 `FOR NO KEY UPDATE`，再锁发起账号 `FOR SHARE`，查询并锁定本团队成员行。检查账号启用、成员存在、角色仍可申请。多账号时按 ID 固定顺序。权限复查先于幂等结果返回，不能用旧结果绕过撤权。事务中不调用模型、MCP 或等待人。
3. 按团队和操作 ID 查询，命中时校验整行并逐项比对，完全一致才返回原编号和原创建时间，不刷新时间戳。未命中再查本团队目标编号，已占用立即冲突。无冲突才插入 `source=created` 的一行。唯一约束竞争按具体约束分类，不将所有 `23505` 当成重放成功。
4. 事务内返回的编号、创建时间和本次是否插入均为暂定结果。只有明确提交成功才能交付；提交前取消则不发送 `COMMIT`。用独立的 5 秒清理预算回滚，忽略已关闭事务，其他清理失败并入原错误链。提交成功后的响应丢失不能反推回滚。
5. 提交分类对齐 [commitIssueSeed](../../internal/store/issue_seed.go)，但不复用种子写入口或种子错误。已知回滚与 `ErrCreateIssueCommitUnknown` 分开。未知时只以新事务查询原操作并核对完整绑定，禁止再次进入写分支；一次未查到、超时或连接失败都不能证明未写入。核对函数仅供内部查证，不暴露按操作 ID 查询他人结果的接口。

本阶段能证明本地目标去重和只读核对，不声称已有可查询的待核对 API、持久化等待、重启恢复或真实人工批准。重复同操作的存储测试是最后一道防线，不代表后续可对重复审批再次调用写工具。

## 4. 失败路径

| 情况 | 必须观察到的行为 |
| --- | --- |
| 参数无效、伪造身份或审批字段 | `ErrInvalidArguments`，不生成有效提案，不写 Issue，不回显任意键名或值。 |
| 账号不存在或禁用、团队成员移除、角色降级 | 区分身份失效、团队拒绝、权限不足；不返回已有结果。查库故障和损坏角色不是正常拒绝。 |
| ID 生成失败、版本不支持、提案字段非法 | 明确区分内部故障、不可用版本、非法输入；不替换版本或改写目标。 |
| 同操作不同内容、不同操作占用同编号、与种子撞号 | 区分操作绑定冲突和目标冲突；原行与时间戳不变。存量非法单列，不作为正常冲突或未找到。 |
| 锁等待超时、插入失败、提交前取消、明确回滚 | 无成功结果，释放锁；保留 `errors.Is/As` 可识别的原因。 |
| 提交期间断连、超时、`40003` 或连接类异常 | 无法证明回滚时按提交未知处理，不报告失败后重试；核对不一致时阻断并报告冲突。 |
| 请求新建记录的模型外发 | 即使旧白名单完全匹配也拒绝；不改变种子命中、未命中和原数据库错误分类。 |

错误、日志、普通及 Go 格式化、测试失败输出不泄露提案、标题、描述、凭证、幂等键、工具结果、DSN 或数据库诊断。复用安全错误包装，不单独记录解包后的原因。

## 5. 改动文件

本阶段文件与职责如下。

| 文件 | 职责 |
| --- | --- |
| `internal/auth/authorization.go` | 增加申请操作与明确角色矩阵；不增加审批权限。 |
| 新增 `internal/tool/create_issue.go` | 严格参数解析、申请资格复查、只生成提案；不改只读 Executor 的目录或分派。 |
| 新增 `internal/store/issue_creation.go` | 类型化提案、ID 与绑定校验、包内写入和核对、提交分类。保持 `tool -> auth -> store` 依赖方向。 |
| 新增 `internal/store/migrations/0010_issue_creation.sql` | 来源、创建者、工具版本、操作标识和约束。 |
| `internal/store/issues.go`、`internal/store/issue_seed.go`、`internal/issue/reader.go` | 来源隔离、种子冲突处理、外发拒绝映射。 |
| `README.md`、本文 | 实施后同步迁移版本、读取限制和实际验证结果；不添加未开放的调用示例。 |

提案和 Store 测试位于 `internal/tool/create_issue_test.go`、`internal/store/issue_creation_test.go`、`internal/store/issue_creation_integration_test.go` 和 `internal/store/issue_creation_tx_integration_test.go`。入口回归涉及 `internal/auth/authorization_test.go`、`internal/issue/reader_test.go`、`internal/agent/chain_test.go`、`internal/agent/mcp_tools_test.go`、`internal/mcpserver/handler_test.go` 及必要的已有集成用例。

迁移回归涉及 `internal/store/` 下的 `store_test.go`、`postgres_integration_test.go`、`identity_migrations_integration_test.go`、`issues_integration_test.go`、`git_repositories_integration_test.go`、`error_logs_integration_test.go`。全量迁移数由 9 改为 10，保留中间版本、历史校验和、回滚及数据不变断言；原直接插入种子的夹具显式写来源。

## 6. 测试范围与验收

| 分组 | 核心用例和判据 |
| --- | --- |
| 提案与权限 | 8 KiB、200 字符、4096 字节的边界与超限，多字节、空白、NUL、非法 UTF-8、重复/未知/伪造字段、缺失和 `null`；四角色、跨团队、复查降级、身份故障、随机源失败。合法提案也没有写调用。 |
| 生产入口关闭 | 本地目录、Agent 分派、MCP `tools/list` 均无 `create_issue`；直接调用和伪造批准均拒绝。复跑现有 Agent 未知工具及真实 MCP 进程目录测试，核对无新写路由或导出写方法。 |
| 迁移与来源 | 从 `0009` 带已有种子升级、故障回滚、重复和并发迁移；核对旧字段与哈希。直接 SQL 验证来源互斥、空值、外键、版本和唯一约束。混合来源后重复导种、撞号回滚、未知来源拒绝；白名单全放行的 Fake 也拿不到新建正文。 |
| 真实数据库幂等 | 相同操作串行、并发和重开连接后均只有一行，恰好一次新增，重放结果和时间一致。同键变更每个绑定字段、异键同目标、异键同文案、两团队同键同编号；并发冲突只有一方成功。 |
| 真实数据库权限与锁 | 申请后禁用、移除、降级均不能写或取旧结果。用独立事务和显式同步控制撤权与写入顺序，验证先获得锁的一方完成后另一方重新判定；覆盖锁超时和释放，不靠固定睡眠。 |
| 故障与核对 | 确定性 Fake 区分未提交、明确回滚、未知和清理失败。隔离库用 `_test.go` 包装 `pgx.Tx`，真实提交后向调用方返回模拟断连；断言只提交一次、核对只读、原行唯一。另测查无、故障、绑定变化。此项是模拟丢失确认，不是实测网络断线。 |
| 脱敏与回归 | 用合成标记验证错误和格式化不含敏感内容；复跑 Issue CLI、登录、团队权限、原 MCP 联合查询及普通/race 全量验证。 |

验收要求：同时有“合法包内写成功”和“生产入口无法写”两组证据。真实数据库缺失、测试跳过、关键负例未触发或原回归失败不能判通过。保留可单独调试的 `TestIntegrationCreateIssue`，其子用例独立建库内隔离 schema 并清理。

## 7. 实施步骤

每一步完成后汇报文件、实际检查、失败和待补用例，停等 Owner 明确确认。第 1 至 5 步只做生产改动及已有验证，新增和调整测试全部在第 6 步完成。关键流程用中文注释解释约束、锁顺序和失败原因。

| 步骤 | 交付 | 本步检查与待补项 |
| --- | --- | --- |
| 1 | 复核基线、旧数据前提和角色决策，新增申请授权。 | 跑已有身份和授权测试；记录四角色、撤权待补。 |
| 2 | 实现严格参数、服务端双 ID、类型化提案、固定风险及身份复查。 | 跑现有工具和 Agent 目录测试；记录输入边界、随机源、无写入口待补。 |
| 3 | 同步落地 `0010`、种子读写、`GetIssue` 来源检查及 Reader 拒绝。 | 跑现有迁移、Issue 和进程回归；旧迁移数与直接插入夹具可能失败，按实际记录，不能放宽约束或提前改测试。 |
| 4 | 实现同事务权限复查、幂等命中、目标冲突和包内插入。 | 复跑 Store 和成员管理既有测试；记录并发、撤权顺序和唯一性待补。 |
| 5 | 完成提交分类、只读核对、脱敏及 README 迁移说明。 | 检查生产调用点、错误链和已有回归；记录提交后丢响应、未查到与故障核对待补。 |
| 6 | 统一补齐第 6 节测试、修正迁移断言和夹具、执行第 8 节验证。 | 逐项回填结果与限制，检查实际 diff，按协作约定八维度自检；正式审查另等安排。 |

## 8. 验证命令

以下命令在仓库根目录运行，每次停等后重新设置变量。分条记录退出码，`-list`、无匹配、Skip 不算通过。复审结果见文末。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
git status --short --branch
git log -1 --oneline
```

中间步骤按实际改动运行相关已有测试和静态检查。第 6 步执行全部命令，无库测试与带库测试分列。

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/auth ./internal/tool ./internal/store ./internal/issue \
  ./internal/agent ./internal/mcpserver -count=1 -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
git status --short
```

仅在显式导出专用回环测试库 `DATABASE_TEST_URL` 后执行带库部分。沿用[第五周验收环境限制](week5-stage5-acceptance.md)，先核对连接目标、隔离 schema 和 `public.vector 0.8.7`，预检失败就停。不得读取开发 `.env`、打印 DSN、迁移开发库或调用真实模型。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store -run '^TestIntegrationCreateIssue$' -count=3 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./cmd/server ./cmd/mcp-server \
  -run '^(TestIntegrationIssueLifecycle|TestMCPResearchDebugFlow|TestMCPProcessLifecycle)$' -count=1 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
```

核对 `gofmt -l` 无输出，另检查未跟踪文件。按 Fake、真实 PostgreSQL、进程、模拟故障、Skip 与未执行分别记录证据；核查子进程退出和隔离 schema 清理。阶段结束停等确认，不自动提交或开始后续实施。

### 第 1 步实施记录（2026-12-15）

- 复核基线 `5a9a8d8`；既有 `issues` 表尚无 `source/created_by/create_operation_id/create_tool_version`，来源隔离和迁移留第 3 步。
- `internal/auth/authorization.go`：
  - 新增 `OperationRequestCreateIssue`；
  - 仅 Developer、Maintainer、Admin 可申请，Viewer 拒绝；
  - 明确申请资格不等于审批或写入权限。
- 未新增工具、MCP/Agent 路由、Store 写入或迁移；第 2～5 步实现。
- 未新增/调整测试（按方案留第 6 步）；已有 auth/tool/agent/mcpserver 测试通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/auth ./internal/tool ./internal/agent ./internal/mcpserver` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 四角色/撤权新增断言 | 第 6 步补。 |

未提交。第 1 步完成后停等 Owner 确认，不自动实施第 2 步。

### 第 2 步实施记录（2026-12-15）

- 新增 `internal/tool/create_issue.go`：
  - `CreateIssueProposal` 类型化提案，字段含操作 ID、Issue 编号、团队/发起人、业务字段、固定 `open`、工具版本 1 和固定高风险；
  - `PrepareCreateIssue` 复用 `decodeArguments`，检查 8 KiB、UTF-8、NUL、标题 200 字符、描述 4096 字节、`bug/requirement`；
  - 复用 `IdentityRechecker.Recheck`、`auth.WithIdentity` 和 `OperationRequestCreateIssue`；
  - 使用 `crypto/rand.Reader` 生成 `op_` + 32 位十六进制、`NEW-` + 32 位十六进制；
  - 生成后用 `store.ValidateIssue` 复核完整记录；
  - 随机源失败返回 `ErrCreateIssueProposal`，不回退时间戳；
  - 提案格式化输出脱敏，不持久化 JWT。
- 未加入 Executor 目录、Agent/MCP/HTTP/CLI；没有写数据库。
- 未新增/调整测试（按方案留第 6 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/tool ./internal/auth ./internal/agent ./internal/mcpserver` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 输入边界/随机源失败/四角色新断言 | 第 6 步补。 |

未提交。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-15）

- 新增 `internal/store/migrations/0010_issue_creation.sql`：
  - 存量 `issues` 标记 `source=seed`；
  - 新增 `created_by`、`create_operation_id`、`create_tool_version`；
  - `seed`/`created` 元数据互斥约束、操作 ID 格式、版本 1、创建者外键和团队内唯一索引。
- `internal/store/issues.go`：
  - `GetIssue` 读取 `source`；`created` 返回 `ErrIssueNotSeed`，未知来源按存量损坏；
  - 种子查询路径不变。
- `internal/store/issue_seed.go`：
  - 种子插入显式 `source='seed'`；
  - 初版误将同团队任意 `created` 当作冲突；整改后只读取本批同号种子，实际撞号由主键拒绝；
  - 不覆盖、不跳过新建记录。
- `internal/issue/reader.go`：`ErrIssueNotSeed` 在哈希/批准前映射为 `ErrModelAccessNotApproved`。
- 未修改 0001～0009 字节；未新增写入原语、审批或生产入口。
- 未新增/调整测试（第 6 步）；直接 SQL 的旧迁移约束/升级夹具需要显式补 `source`。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/issue ./internal/tool ./cmd/server`（无库） | 通过。 |
| `go test ./internal/store`（无库） | 失败：旧断言期望 9 个迁移，实际 10 个；第 6 步更新。 |
| `TestIntegrationIssueMigrationConstraints` | 失败：旧直接插入夹具未写 `source`；第 6 步更新。 |
| `TestIntegrationIssueMigrationUpgradeRollback` | 失败：旧升级快照未包含新来源列；第 6 步更新。 |
| `TestIntegrationIssueLifecycle`（隔离库） | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-15）

- 新增 `internal/store/issue_creation.go`：
  - `CreateIssueRequest` / `CreateIssueResult` 类型化请求与暂定结果；
  - `createIssueTx` 接收现有 `pgx.Tx`，不自行提交；
  - 锁团队 `FOR NO KEY UPDATE`、锁发起账号 `FOR SHARE`、锁成员（初版 `FOR UPDATE`，整改后 `FOR SHARE OF m`），先复查账号/成员/角色；
  - 角色只允许 Developer/Maintainer/Admin；
  - 按团队 + 操作 ID 查重，完整比对绑定后返回原编号/时间；
  - 未命中再检查目标编号占用，最后插入 `source=created`；
  - 唯一约束按操作索引/主键精确分类，不在已失败事务内继续查询；
  - 所有请求字段提交前按 Store 约束校验。
- 未导出接受提案即可写入的方法；未接入审批、提交/核对或生产入口。
- 未新增/调整测试（第 6 步补并发、撤权、锁和幂等）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/store` 相关单测 | 通过。 |
| 迁移计数/旧直接插入夹具 | 仍为第 3 步记录的已知失败，第 6 步更新。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-15）

- `internal/store/issue_creation.go`：
  - 新增 `commitCreateIssue`：提交前检查 Context；`ErrCreateIssueCommitFailed` 与 `ErrCreateIssueCommitUnknown` 分开；未知结果不重试；
  - 新增 `reconcileCreateIssue`：只读按团队/操作核对完整绑定；未找到返回 `ErrCreateIssueReconcileUnconfirmed`，不证明未写入；
  - 不导出写入口，不接入审批或生产调用。
- `README.md`：迁移数更新为 `0001～0010`，补充 `0010_issue_creation.sql` 的来源/创建证据说明，并明确当前没有生产写入入口。
- 未新增/调整测试（第 6 步补提交/核对/脱敏）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/store` 相关单测 | 通过。 |
| 迁移计数/旧直接插入夹具 | 仍为第 3 步已知失败，第 6 步更新。 |
| `gofmt` / `git diff --check` | 干净。 |

未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录（2026-12-15）

- 更新旧迁移测试：
  - 嵌入迁移数量 9→10、版本表和并发/核心表断言；
  - 旧直接 Issue 插入夹具显式补 `source='seed'`；
  - 升级/回滚快照适配来源列。
- 新增 `internal/store/issue_creation_integration_test.go`：
  - 首次创建、同操作重放、不同绑定/目标编号冲突；
  - Viewer 拒绝、提升权限后申请、只读核对找到/未确认；降级、移除、禁用后拒绝由整改补测；
  - created 来源和 `ErrIssueNotSeed`。
- 新增 `internal/tool/create_issue_test.go`：
  - 合法提案、双 ID 格式、固定状态/风险；
  - Viewer、非法参数、随机源失败；提案格式化脱敏。
- 未开放生产写入口；未接入审批/Workflow。

初版实施自检记录（不代表首审通过；当时定向入口未匹配到用例）：

| 检查 | 结果 |
| --- | --- |
| `go test -p 1 ./...`（隔离 PostgreSQL） | 通过。 |
| `go test -race -p 1 ./...`（隔离 PostgreSQL） | 通过。 |
| `go vet ./...` / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |

### 首审整改（2026-12-15）

- 种子只核对本批编号，实际撞号整批回滚。未提交的 `0010` 和 Go 共同校验创建证据；未改 `0001` 至 `0009`。
- 写入依序锁团队、启用账号、成员；新连接的只读核对以单条 SQL 快照同时检查账号、成员和证据。两条路径共用角色判断、存量校验和全字段比较。
- 解析、身份复查、随机源和数据库诊断脱敏；保留提交分类与原始原因，测试事务所有者使用总预算及独立 5 秒清理预算。
- `TestIntegrationCreateIssue` 包含 11 组场景。正式复审在本机隔离 PostgreSQL 中连续执行 3 轮 `-race`，全部通过。无库、带库全量普通和 `-race` 均无失败，详见[复审实测与跳过项](../code_review/week6-stage1-create-issue.md#3-正式复审实测)。
