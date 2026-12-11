# 第四周第六阶段：团队成员管理授权

- 方案日期：2026-12-11。
- 前置条件：第四阶段已提交 `7f775b8`，第五阶段已完成 16/16 步并提交 `3b02f04`；现有身份表、认证、角色和本机 Owner 维护命令可用。
- 实施基线：`main`，HEAD `3b02f04`；第 1 步开始时工作区干净，现有迁移 `0001`～`0008`。
- 本阶段状态：第 1～8 步实现及总体审查整改已完成。首次总体审查发现写接口查询参数未拒绝、并发测试随机失败、关键测试缺口和文档状态矛盾；已按 Owner 指令修复。原并发用例连续 50 次、新增契约/锁用例连续 10 轮，带/不带隔离 PostgreSQL 的全量普通/race、真实进程、vet、build 和格式检查均通过。当前等待 Owner 复审与确认，不自动宣称第四周闭环。
- 本阶段不自动迁移开发库、不创建真实账号、不写真实密钥或批准配置、不调用真实模型、不自动提交。
- 周目标见[总体计划](agent-v2-mainline-first-17-weeks.md)，已确认权限见[第四周前置决策](week4-confirmed-boundaries.md)。遇到计划缺口或需修改已确认 API、依赖、数据结构和边界时先报告，等待确认。

## 1. 目标与非目标

唯一主增量：为普通团队 Admin 增加受当前团队权限约束的成员管理 HTTP 入口。

已确认边界：

- 入口使用 HTTP API，复用业务 Token 和当前团队身份。
- 添加成员只接受准确 `user_id`，只添加已有账号，不提供全平台账号搜索或注册。
- Admin 可以管理其他成员，包括授予或调整其他成员的 Admin 角色。
- 禁止 Admin 自降级和自移除。
- 本机可信 Owner 命令继续保留既有维护和恢复权限，不受本阶段 HTTP 保护规则限制。

本阶段不做注册、密码重置、账号禁用、邀请流程、管理页面、跨团队管理、成员管理 Agent 工具或审计系统；不删除用户、团队、会话、Run 或历史数据。

不修改团队不可变创建者；成员被移除后再次加入，按既有私有归属规则恢复其自身历史资源访问，不转移历史资源给其他成员。当前团队 Admin 不获得读取其他成员私有会话、消息和 Run 的权限。

## 2. HTTP 契约

所有接口只使用 Token 绑定的当前团队，不接受 `tenant_id` 或操作者 ID 参数。

| 方法与路径 | 请求 | 成功响应 |
| --- | --- | --- |
| `GET /team/members` | 可选 `limit`、`after_user_id` | 200，`request_id`、`members`、`next_after_user_id` |
| `POST /team/members` | `{"user_id":"...","role":"..."}` | 201，`request_id`、`member` |
| `POST /team/members/set-role` | `{"user_id":"...","role":"..."}` | 200，`request_id`、`member` |
| `POST /team/members/remove` | `{"user_id":"..."}` | 200，`request_id`、`status:"removed"` |

成员响应只包含 `user_id`、`username`、`role`、`disabled`，不返回密码哈希、凭据、其他团队关系或私有业务数据。

- 列表默认 20、合法范围 1～100，按 `user_id COLLATE "C"` 升序，使用 `user_id > after_user_id` 的相同排序规则，读取 `limit+1` 判断下一页。有更多数据时游标是本页最后一个已返回用户 ID，末页为空字符串；空结果返回空数组。不提供总数或跨页快照保证。
- JSON 复用严格对象解析和 16 KiB 请求体上限；拒绝未知、重复、缺失、`null` 和错误类型字段。
- ID 必须是非全空白、合法 UTF-8、不含 NUL 的文本，最多 4096 字节；游标使用相同规则。不修剪输入，不改变既有全局身份约束。目标 ID 放在 JSON 而非 URL 路径，避免现有 ID 与路径编码冲突。
- 查询参数拒绝未知、重复及非法值；GET 不接受请求体，写接口不接受查询参数。`role` 精确匹配 `viewer`、`developer`、`maintainer`、`admin`。
- 添加不存在或已禁用账号统一返回 404 `USER_NOT_AVAILABLE`；已有启用账号已是成员时返回 409 `MEMBERSHIP_EXISTS`，不得用添加接口暗中修改角色。
- 修改或移除仅查本团队成员，不存在统一返回 404 `MEMBERSHIP_NOT_FOUND`，不披露目标在其他团队的关系。允许管理已禁用成员，但不恢复账号。
- 相同角色修改成功且不刷新更新时间；重复移除返回 404。自降级、自移除返回 403 `SELF_MEMBERSHIP_CHANGE_FORBIDDEN`；给自己重复设置 Admin 成功。
- 新账号尚无团队时，由 Owner 提供 `auth-admin create-user` 返回的 ID；已有可登录账号也可从 `/auth/me` 获取自身 ID，不新增账号发现接口。

## 3. 数据与并发契约

- 新增 `internal/store/migrations/0009_memberships_tenant_index.sql`，仅在 `memberships` 上增加 `(tenant_id, user_id COLLATE "C")` 索引；不新增表、不修改历史数据、不代为迁移开发库。
- 成员写入事务使用 Read Committed，先对目标团队行加 `FOR NO KEY UPDATE`，再按固定 ID 顺序对操作者和目标用户加 `FOR SHARE`；锁后重新确认操作者仍是启用的当前团队 Admin，再读取本团队成员并写入。
- 同一团队成员写入串行，排队请求按锁后的最新状态判断；操作者被降级、移除或禁用后拒绝。
- HTTP 入口禁止自降级、自移除，且有效操作者账号受锁保护，因此普通 HTTP 管理不会移除最后一个有效 Admin。不增加不可达的“最后一个 Admin”计数兜底；两个 Admin 互相操作时，后获得团队锁的一方必须复查自身是否仍有权限。
- 列表在短事务内对目标团队行和操作者账号加 `FOR SHARE` 并复查权限，再分页读取；不允许认证通过后已失权的请求继续读取成员列表。权限检查不读取密码哈希。
- 既有 Owner `SetMembership`、`RemoveMembership` 加入相同的团队写锁顺序，保持原有维护权限和幂等语义。Owner 主动撤销全部 Admin 或禁用账号属于可信维护例外，不宣称 HTTP 规则能阻止它。

## 4. 调用链、失败路径与改动文件

调用链：现有 HTTP 认证 → 当前团队 Admin 授权 → 严格参数解析 → Store 事务内重新确认操作者 → 团队成员读写 → 安全响应。

- 操作者 ID、团队 ID 只从可信 Context 取得，不从 JSON、查询参数或目标成员信息推导。
- 复用请求 ID、结束日志、`Cache-Control: no-store` 和持久化请求总预算，不重新计时；模型未配置时成员管理仍可用。
- Store 层负责原子权限复查和数据修改，HTTP 层负责稳定响应；不新增没有独立业务用途的 Service 或通用管理框架。
- 事务内账号失效返回 401；操作者成员关系缺失或角色不足分别使用既有团队访问拒绝与权限不足的 403 分类。参数错误 400，方法 405，媒体类型 415，体积 413，请求超时 504，内部故障 500。
- 提交结果不确定使用独立的 500 `MEMBERSHIP_COMMIT_UNKNOWN`，优先于普通超时分类；提示查询状态，不自动重试或宣称回滚。正常客户端取消沿用现有不写响应的行为。
- 保留必要 cause 和可识别错误分类，但日志与错误响应不输出用户 ID、用户名、请求正文、凭据或数据库诊断；成功响应按前述成员字段白名单显式构造。
- 取消后用独立有界 Context 回滚，失败保留错误链，不吞错；提交成功后不因响应失败声称已回滚。

| 文件或模块 | 改动范围 |
| --- | --- |
| `internal/store/team_members.go` | 集中成员类型、参数校验、列表、添加、改角色、移除和必要私有事务辅助函数 |
| `internal/store/migrations/0009_memberships_tenant_index.sql` | 团队成员分页查询所需的最小索引 |
| `internal/store/identity_writes.go` | Owner 成员写入的团队锁协调，不改变既有维护权限 |
| `internal/auth/authorization.go` | 明确的成员读取、管理操作，只允许 Admin |
| `internal/httpapi/team_members.go` | 独立最小成员 Store 接口、请求解析、响应、错误分类 |
| `internal/httpapi/handler.go`、`authorization_gate.go`、`business_dispatch.go` | 固定路径识别、授权映射、独立显式成员 Store 构造参数与分发；不使用类型断言或可选依赖绕过装配检查 |
| `cmd/server/main.go` 及现有构造器调用点 | 注入成员 Store；保持既有认证和业务流程，不重写 Agent |
| 上述对应测试、迁移计数与 HTTP 构造器测试 | 全部在第 8 步新增或调整 |
| `README.md`、总体计划、前置决策、本方案 | 按实际进度同步；新增 API 使用说明在第 7 步交付 |
| `z_docs/code_review/week4-stage6-team-membership-management.md` | 第 8 步新增正式审查报告，不提前创建空报告 |

不增加依赖或运行环境变量，继续维护现有 `.env.example`，不为无新增配置而改动它。

## 5. 八步实施与停等

| 步骤 | 交付与停等边界 | 状态 |
| --- | --- | --- |
| 1 | 保存本方案，同步总体计划、前置决策、README 和第五阶段提交状态；只改文档 | 已完成 |
| 2 | 新增成员类型、参数校验、列表 Store 查询、必要索引迁移和事务权限复查 | 已完成 |
| 3 | 添加成员：已有启用账号检查、重复成员冲突、事务提交、Owner 命令锁协调 | 已完成 |
| 4 | 角色调整：四角色、相同角色幂等、自降级拒绝、事务内权限复查 | 已完成 |
| 5 | 成员移除：仅当前团队、历史数据保留、自移除拒绝、并发行为 | 已完成 |
| 6 | 接入 HTTP：路由、认证授权、严格解析、稳定错误映射、服务器装配 | 已完成 |
| 7 | 运行说明：接口示例、账号 ID 来源、权限生效时点、Owner 例外；修正触及代码中的过时注释 | 已完成 |
| 8 | 全部新增/调整测试、隔离 PostgreSQL/真实进程验收、全量检查、八维度审查及第四周目标核对 | 已完成 |

每一步运行相关已有检查并如实记录失败；新增和调整测试统一留到第 8 步，不删除或跳过旧测试来掩盖不兼容。关键流程使用中文注释。每一步完成后停止，“继续”只授权下一步，不自动提交或推送。

## 6. 测试与验收

- 覆盖四角色、两团队、同账号跨团队不同角色、跨团队拒绝、缺失/禁用账号、未知成员、重复添加、角色幂等、自操作拒绝、分页边界和严格 JSON。
- 覆盖角色变化、成员移除和账号禁用后的后续请求授权；不把登录时身份快照当作持续权限。
- 使用隔离 PostgreSQL 验证迁移 8→9、重复迁移、索引、事务回滚、并发重复添加、两个 Admin 互相降级/移除以及 Owner 修改与 HTTP 写入的锁协调；用可控同步确认锁等待和顺序，不依赖 Sleep 猜测。
- `TestTeamMembershipManagementDebugFlow` 串联真实登录、添加、角色调整、移除和原 Token 后续请求拒绝；同时验证 Admin 不因此获得他人的私有会话和 Run。
- 真实服务器进程验证写入持久化、重启后状态保留，以及后续业务和工具身份复查；涉及模型的既有链路只使用确定性 Fake。
- 覆盖请求/数据库超时、取消、提交不确定、回滚失败、安全错误链和敏感信息不泄露；确定性故障注入与真实数据库证据分别报告。
- 不调用真实模型或 Embedding，不读取真实 `.env`，不连接开发库；使用专用 `DATABASE_TEST_URL` 与隔离 schema。数据库或模型门禁 Skip 不计为通过。
- 审查报告保存到 `z_docs/code_review/week4-stage6-team-membership-management.md`，必须覆盖八个审查维度、实际失败、已知限制和剩余阶段。

第 8 步验证命令，以下是安排，不是已通过记录：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

# 仅在本次验证 shell 关闭真实外部服务验收；不得从真实 .env 补齐配置。
unset PGVECTOR_TEST DOCUMENT_IMPORT_REAL_TEST DOCUMENT_SEARCH_REAL_TEST
unset AGENT_DOCUMENT_SEARCH_REAL_TEST DOCUMENT_QUALITY_REAL_TEST DOCUMENT_QUALITY_REVIEW

# 无数据库模式，Skip 不算数据库验证通过。
env -u GOROOT -u DATABASE_TEST_URL GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./... -count=1 -timeout=15m
env -u GOROOT -u DATABASE_TEST_URL GOTOOLCHAIN=local \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=20m

# 先另行设置专用隔离 DATABASE_TEST_URL，绝不使用开发库地址。
env -u GOROOT GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./... -count=1 -timeout=15m
env -u GOROOT GOTOOLCHAIN=local \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=20m
env -u GOROOT GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./cmd/server -run '^TestTeamMembershipManagementDebugFlow$' -count=1 -v -timeout=3m

env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

第四周目标核对只做已有承诺与实际证据的对照：身份与团队选择、角色权限、私有归属、工具复查、文档及三项研发工具隔离、成员管理。发现新范围先报告，不自动追加实现，不以本阶段完成自动宣称整周闭环；整周是否验收由 Owner 明确确认。

## 7. 实施记录与当前停等

### 第 1 步：方案落盘（2026-12-11）

- 已按 Owner 确认的 HTTP、准确用户 ID、自操作限制、其他 Admin 管理权限和 Owner 维护例外保存八步方案。
- 同步总体计划、前置决策及 README 的当前进度；第五阶段方案和审查报告顶部同步实际提交 `3b02f04`，原历史验证记录保留。
- 本步仅修改 Markdown 文档；未创建迁移、生产或测试代码，未迁移开发库、写配置、运行外部验收或提交。
- 本步验证通过：仅 6 份 Markdown 变化；53 处本地链接目标存在；8 步连续且仅第 1 步已完成；包含新增方案在内的全部改动文档无行尾空白，`git diff --check` 通过。生产测试不适用于本次纯文档变更，阶段测试仍待第 8 步。

### 第 2 步：成员列表 Store 与索引迁移（2026-12-11）

- 新增 `internal/store/team_members.go`：成员公开字段、列表参数及页类型，操作者/团队精确匹配，游标 4096 字节与合法 UTF-8/NUL/全空白校验，Limit 1～100；空游标仅表示首页，不修剪任何 ID。
- 列表使用 Read Committed 短事务，固定先对团队行、再对操作者账号加 `FOR SHARE`，锁后重新检查账号启用状态、本团队成员关系及 Admin 角色。操作者缺失/禁用、成员关系缺失和角色不足分别保留独立错误分类；查询、扫描、提交和回滚错误保留安全错误链，不返回部分页。
- 单条参数化 SQL 按 `user_id COLLATE "C"` 升序并读取 `limit+1`；只有额外行存在时才返回本页最后一个用户 ID 作为游标，末页及空页游标为空，空结果为非 nil 空切片。所有返回行及额外探测行均校验字段形状。
- 新增 `0009_memberships_tenant_index.sql`，仅创建 `(tenant_id, user_id COLLATE "C")` 索引；没有新表、历史数据修改、成员写入、HTTP 接线或 Owner 命令锁调整，后三者仍分别属于第 3～6 步。
- 临时 PostgreSQL 17.12 + `public.vector` 0.8.7 探针最终通过：首次/重复迁移、模拟 8→9 升级、索引存在、C 排序两页及末页/空页游标、Maintainer 拒绝、升级 Admin 后成功、禁用/移除后分别拒绝、跨团队拒绝和输入边界。临时库只使用 Unix socket，结束后停止并删除；探针源码已从仓库移除，不冒充第 8 步正式测试。
- 探针准备阶段有两次未进入产品验收的失败：首次 `initdb` 缺少当前 locale 对应文本搜索配置，改用 `LC_ALL=C`；第二次临时库未安装方案既定 pgvector 前置扩展，补装 `public.vector` 0.8.7 后通过。这两次均为临时环境准备问题，不归因于本步产品代码。
- 无数据库全量普通及 race 测试均只有 `TestEmbeddedMigrationsAreUsable` 失败：既有断言仍为 `embedded migrations = 8`，实际为 9；其余包通过，race 未报告 DATA RACE。该断言适配和新增正式测试按方案留到第 8 步，未删除、跳过或提前修改既有测试，也不宣称全量测试通过。
- `go vet -mod=readonly ./...`、`go build -mod=readonly ./...`、`gofmt -l cmd internal` 和 `git diff --check` 通过。本机专用 `DATABASE_TEST_URL` 未设置，因此既有数据库门禁测试未作为本轮正式数据库验收；上述临时探针单独标注。
- 第 8 步待补测试：完整参数边界、分页恰好满页/超过一页、四角色及两团队矩阵、非法存量行、锁等待与并发权限变化、取消/超时/提交/回滚故障、安全错误链和日志脱敏，并适配全部迁移数量及 8→9 正式集成用例。

第 2 步已完成，剩余 6 步。当前停止，等待 Owner 明确确认后进入第 3 步；不自动实现成员添加、提交或推送。

### 第 3 步：添加成员

- `internal/store/team_members.go` 新增：
  - `AddTeamMemberParams`、`AddTeamMember`；
  - `ErrTeamMemberUserUnavailable`、`ErrTeamMemberMembershipExists`、`ErrTeamMemberCommitUnknown`；
  - `lockTeamMemberTenant`、`lockTeamMemberUsers`、`recheckTeamMemberAdmin`、`commitTeamMemberWrite`。
- 事务顺序：团队行 `FOR NO KEY UPDATE` → 操作者与目标账号按 ID 字典序 `FOR SHARE` → 复查操作者仍为启用当前团队 Admin → 检查目标账号启用/不存在 → 检查成员关系 → 插入。
- 目标不存在或禁用统一 `ErrTeamMemberUserUnavailable`；已是成员统一 `ErrTeamMemberMembershipExists`，添加接口不改角色。
- 非管理员不能通过错误差异探测目标账号：先复查 Admin，再判断目标可用性。
- 提交失败区分已知回滚与 `ErrTeamMemberCommitUnknown`。
- `internal/store/identity_writes.go` 的 `requireMembershipParents` 调整为同一顺序：团队 `FOR NO KEY UPDATE` 后用户 `FOR SHARE`，让 Owner 与普通 Admin 成员写共享团队锁。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 添加已有启用账号 | 成功，返回公开成员字段。 |
| 已是成员 | `ErrTeamMemberMembershipExists`。 |
| 禁用/不存在账号 | `ErrTeamMemberUserUnavailable`。 |
| 非 Admin 操作者（含不存在目标） | 统一 `ErrTeamMemberPermissionDenied`，不泄露目标是否存在。 |
| 禁用/非成员操作者 | 分别 `OperatorUnauthenticated` / `TenantAccessDenied`。 |
| 团队不存在 | `ErrTeamMemberTenantAccessDenied`。 |
| 非法角色 | `ErrInvalidInput`。 |
| 跨团队已有账号加入当前团队 | 成功。 |
| 并发添加同一目标 | 一次成功、一次 `MembershipExists`。 |
| Owner `SetMembership` / `RemoveMembership` | 仍可设置、移除，重复移除返回 `MembershipNotFound`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 既有迁移计数测试 | 仍期望 8、实际 9，按第 8 步统一适配。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 探针首次以不存在目标测试非 Admin，暴露“先查目标再复查权限”的错误顺序；已改为先复查 Admin，再由目标可用性返回 404。
- 另一次 Owner 探针缺少 `local` 初始化行导致 `ErrIdentityNotInitialized`；补夹具后通过，非产品缺陷。
- 正式添加成员/锁协调测试留第 8 步。
- 已完成 3/8 步，剩余 5 步；下一步仅为角色调整。停等 Owner 确认。

### 第 4 步：角色调整

- `internal/store/team_members.go` 新增 `SetTeamMemberRoleParams`、`SetTeamMemberRole`：
  - `ErrTeamMemberMembershipNotFound`、`ErrTeamMemberSelfChangeForbidden`。
- 事务顺序复用团队写锁 → 操作者/目标账号排序 SHARE → 复查操作者 Admin → 拒绝自降级 → 读取目标成员/用户 → 更新角色。
- 相同角色成功且不刷新 `updated_at`；Admin 给自己重复设置 Admin 成功。
- 目标必须是当前团队成员；不存在统一 `ErrTeamMemberMembershipNotFound`，不披露其他团队关系。
- 允许调整已禁用成员角色，但不恢复账号；操作者被降级、移除或禁用后按锁后状态拒绝。
- 非法角色、无效 ID 返回 `ErrInvalidInput`；提交失败复用已知回滚/不确定分类。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| viewer → developer | 成功，返回公开成员字段。 |
| 相同角色重复设置 | 成功，`updated_at` 不变。 |
| 禁用成员改角色 | 成功，账号仍禁用。 |
| Admin 自降级 | `ErrTeamMemberSelfChangeForbidden`。 |
| Admin 自设 Admin | 成功。 |
| 目标非成员/不存在 | `ErrTeamMemberMembershipNotFound`。 |
| 非 Admin 操作者 | `ErrTeamMemberPermissionDenied`。 |
| 禁用操作者 | `ErrTeamMemberOperatorUnauthenticated`。 |
| 非法角色 | `ErrInvalidInput`。 |
| 先降级另一 Admin，再由其管理 | 复查后 `ErrTeamMemberPermissionDenied`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 既有迁移计数测试 | 仍 8 vs 9，第 8 步适配。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式角色/并发测试留第 8 步。
- 已完成 4/8 步，剩余 4 步；下一步仅为成员移除。停等 Owner 确认。

### 第 5 步：成员移除

- `internal/store/team_members.go` 新增 `RemoveTeamMemberParams`、`RemoveTeamMember`。
- 事务顺序复用团队写锁 → 操作者/目标账号 SHARE → 复查 Admin → 拒绝自移除 → 目标必须当前团队成员 → 删除成员关系 → 提交。
- 只删除 `memberships`，不删除账号、会话、Run、Issue、日志或其他历史数据；目标在其他团队的成员关系不受影响。
- 目标不存在/重复移除统一 `ErrTeamMemberMembershipNotFound`；自移除 `ErrTeamMemberSelfChangeForbidden`。
- 允许移除已禁用成员；操作者被移除/降级/禁用后按锁后状态拒绝。
- 两个 Admin 互相操作时，后获得团队锁的一方复查成员关系后失败。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 移除普通成员 | 成功，成员关系删除。 |
| 用户与其他团队关系 | 保留。 |
| 重复移除 | `ErrTeamMemberMembershipNotFound`。 |
| 自移除 | `ErrTeamMemberSelfChangeForbidden`。 |
| 移除已禁用成员 | 成功。 |
| 非 Admin 操作者 | `PermissionDenied` / 已无成员关系时 `TenantAccessDenied`。 |
| 已禁用操作者 | `OperatorUnauthenticated`。 |
| 两个 Admin 互相移除 | 后手失去成员关系，不能再操作。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 既有迁移计数测试 | 仍 8 vs 9，第 8 步适配。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式移除/并发测试留第 8 步。
- 已完成 5/8 步，剩余 3 步；下一步仅为 HTTP 接入、路由、授权、严格解析与装配。停等 Owner 确认。

### 第 6 步：HTTP 接入

- `internal/auth/authorization.go` 新增 `OperationReadTeamMembers`、`OperationManageTeamMembers`，均只允许 Admin。
- `internal/httpapi/handler.go` 新增精确路径：
  - `GET/POST /team/members`
  - `POST /team/members/set-role`
  - `POST /team/members/remove`
- `internal/httpapi/team_members.go` 新增：
  - 独立 `teamMemberStore` 接口；
  - 列表/添加/改角色/移除 handler；
  - 16 KiB 严格 JSON、未知/重复/类型/空值校验；
  - `limit` 默认 20、1～100；`after_user_id` 最多 4096 字节、非空白、无 NUL；
  - 响应只含 `user_id/username/role/disabled`，列表空数组与下一页游标；
  - 401/403/404/409/500 稳定错误码，提交不确定优先 `MEMBERSHIP_COMMIT_UNKNOWN`。
- `NewAuthenticationHandler` 增加显式 `teamMemberStore` 参数；nil 时团队路由返回 503，其他业务不受影响。
- `cmd/server` 注入 `*store.Store`；路由分发复用现有认证、请求预算、request ID、结束日志与 `Cache-Control: no-store`。
- 未新增 Agent 工具、HTTP 管理页面、审计或数据库表。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建、`gofmt`、`git diff --check` | 通过、干净。 |
| `internal/auth` 既有测试 | 通过。 |
| HTTP 端到端用例 | 未执行：`internal/httpapi` 与 `cmd/server` 测试仍使用旧 `NewAuthenticationHandler` 参数，第 8 步统一适配。 |
| 开发库/真实账号 | 未连接、未创建。 |

限制与停等：

- 正式 HTTP/权限/错误映射测试留第 8 步；当前不能称为验收通过。
- 已完成 6/8 步，剩余 2 步；下一步仅为运行说明与过时注释。停等 Owner 确认。

### 第 7 步：运行说明与文档同步

- `README.md`：
  - 顶部状态改为第六阶段第 1～6 步生产代码、第 7 步文档、第 8 步测试未执行；
  - 迁移范围改为 `0001～0009`，迁移表补充 `0009`；
  - HTTP 错误表补充团队成员 403/404/409/500；
  - 新增“团队成员管理”章节：四个接口、示例、账号 ID 来源、角色规则、自操作限制、权限生效时点与 Owner 例外。
- 总体计划、前置决策同步第六阶段第 1～6 步完成、第 7 步文档、第 8 步测试未开始。
- 未修改生产逻辑；未迁移开发库、未创建真实账号。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| README 接口/迁移/错误码 | 已包含四个成员接口、0009 与稳定错误码。 |
| 总体计划/前置决策 | 已同步真实进度，不宣称第 8 步或整周闭环。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 全量测试 | 未执行；HTTP 构造器与迁移计数仍待第 8 步适配。 |
| 开发库/真实账号 | 未连接、未创建。 |

限制与停等：

- 正式接口/权限/Audit 用例留第 8 步。
- 已完成 7/8 步，剩余最后一步；下一步统一新增/调整测试、隔离 PostgreSQL/真实进程验收、全量检查、八维度审查及第四周目标核对。停等 Owner 确认。

### 第 8 步：测试、验收与审查

- 新增 `internal/store/team_members_integration_test.go`、`internal/httpapi/team_members_test.go`、`cmd/server/team_members_integration_test.go`。
- 迁移计数更新为 9，并校验 0009 索引名称。
- 全量普通/race（有/无隔离 PostgreSQL）、定向 race、vet、build、gofmt、`git diff --check` 均通过。
- 真实服务进程验证登录、添加、重启持久化、改角色、自降级拒绝、禁用/启用、移除后 Token 失效；模型为 Fake。
- 八维度审查报告：`z_docs/code_review/week4-stage6-team-membership-management.md`。

限制：开发库未迁移、未创建真实账号；未调用真实模型；未提交。第四周闭环等待 Owner 确认。

### 总体审查问题整改与回归（2026-12-11）

- 写接口在 `readTeamMemberBody` 统一拒绝非空查询串，返回 400 `INVALID_REQUEST`，不改动其他既有路由；三个写接口均有正式回归测试。
- 原并发测试在互删 Admin 后改用独立 `owner-operator`，不再依赖随机幸存者。原用例连续 50 次通过；首次总体审查时同一用例曾连续 50 次失败 28 次，该失败和修复均如实记录。
- 新增 Store 单元测试覆盖提交结果分类、独立有界回滚、错误链脱敏和连接前参数校验；回滚清理提取为等价辅助函数，不改变提交语义。
- 新增隔离 PostgreSQL 契约/锁测试，覆盖四角色授权矩阵、同账号跨团队不同角色、C 排序分页、空页/满页、0009 实际索引、角色幂等、禁用账号、跨团队拒绝、历史会话/Run 保留、HTTP/Owner 团队锁协调、超时无写入和失权复查；连续 10 轮通过。
- HTTP 测试补齐严格 JSON、16 KiB、查询串、写接口成功路径、完整稳定错误映射及提交不确定优先级；真实进程补充 Admin 不能读取其他成员私有会话、消息和 Run。
- README、总体计划、前置决策和第五阶段当前状态已同步；初次自审“通过”保留为历史记录，不冒充本次整改后的独立复审。

最终回归：带/不带隔离 PostgreSQL 的全量普通和 race 均通过；定向真实进程 `TestTeamMembershipManagementDebugFlow` 通过；`go vet`、`go build`、`gofmt -l cmd internal` 和 `git diff --check` 通过。临时数据库已删除，未迁移开发库、未调用真实模型、未提交。当前停止，等待 Owner 复审。
