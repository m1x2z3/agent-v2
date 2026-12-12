# 第四周第六阶段代码审查：团队成员管理授权

- 审查日期：首次审查与整改为 2026-12-11；本次独立总体复审为 2026-12-12。
- 审查范围：本次为 `3b02f04..c5b98a2` 的实际提交差异，共 39 个文件；不是空工作区 diff。历史审查范围和整改过程保留于下文。
- 审查对象：成员 Store、0009 迁移、Owner 成员写锁协调、HTTP 入口、授权映射、测试与文档。
- 审查方式：实际 diff、确定性 Fake、真实 PostgreSQL 17.12 隔离 schema、真实 HTTP 进程、重复并发测试、全量普通/race、vet、build、gofmt、`git diff --check`。
- 当前结论：**2026-12-12 独立总体复审发现的 1 项 P2 已按 Owner 指令修复，原探针、正式回归和修复复核通过，无遗留必须修改问题。** 第 9 节保留修复前证据，第 10 节为本次整改后的结论；Owner 已授权修复后提交，不自动宣称第四周整体验收完成。

## 1. 改动范围

| 文件/模块 | 改动 |
| --- | --- |
| `internal/store/team_members.go` | 成员列表、添加、改角色、移除；参数校验；团队写锁；事务内 Admin 复查；错误分类；提交不确定分类。 |
| `internal/store/identity_writes.go` | Owner `SetMembership`/`RemoveMembership` 改为团队 `FOR NO KEY UPDATE` 后用户 `FOR SHARE`。 |
| `internal/store/migrations/0009_memberships_tenant_index.sql` | `(tenant_id, user_id COLLATE "C")` 分页索引。 |
| `internal/auth/authorization.go` | 新增 `read_team_members`、`manage_team_members`，仅 Admin。 |
| `internal/httpapi/team_members.go` | 四个接口、严格 JSON/查询解析、响应白名单、错误映射。 |
| `internal/httpapi/handler.go`、`business_dispatch.go`、`authorization_gate.go` | 路径识别、授权映射、显式成员 Store 注入与分发。 |
| `cmd/server/main.go` | 注入 `*store.Store`；不自动迁移开发库。 |
| 测试 | Store 集成、HTTP、真实服务 Debug 流程；既有迁移计数与构造器适配。 |
| 文档 | README、总体计划、前置决策、阶段方案。 |

没有新增 Agent 工具、账号搜索、注册、邀请、管理页面、审计表或跨团队管理。

## 2. 实现方首次八维度自审（历史记录）

以下“通过”是首次自审原文；后续总体审查以实际重复测试和 diff 推翻了其无阻塞结论，整改证据见第 7 节。

### 2.1 代码规范：通过

- `gofmt -l cmd internal` 无输出；`git diff --check` 通过。
- 新文件职责集中：Store 在 `internal/store/team_members.go`，HTTP 在 `internal/httpapi/team_members.go`，没有另建通用 Service。
- 关键流程有中文注释：锁顺序、游标分页、自操作拒绝、提交不确定、错误脱敏。
- 路由、错误码、请求/响应类型命名与既有风格一致。
- 未删除或跳过旧测试；仅按新构造器签名和迁移数量更新调用点与断言。

### 2.2 逻辑正确性：通过

- 列表：默认 20、1～100；`limit+1` 判断下一页；`user_id COLLATE "C"` 升序；空游标为首页；末页游标为空；空数组不为 `null`。
- 添加：仅已有启用账号；已是成员返回 409 且不改角色；禁用/不存在账号统一 404。
- 改角色：四角色；相同角色不刷新 `updated_at`；自降级 403；自设 Admin 幂等成功；允许调整禁用成员。
- 移除：仅当前团队；只删成员关系；自移除 403；重复移除 404；不删除账号或历史数据。
- 权限顺序：先锁团队、锁账号、复查 Admin，再判断目标账号可用性；非 Admin 不能借 404/409 差异探测目标。
- 角色变化在既有 Token 的后续请求中生效；真实进程用例覆盖 developer→admin→self-demote、禁用/启用、移除后拒绝。

### 2.3 异常处理：通过

- Store 保留 cause，HTTP 只输出稳定 code/message；未输出用户 ID、用户名、SQL、DSN 或原始错误。
- 401/403/404/409/500/504 分类明确；`MEMBERSHIP_COMMIT_UNKNOWN` 优先于普通超时。
- `readStrictJSONObject` 的未消费 body 会关闭连接；401 设置 `WWW-Authenticate: Bearer`。
- 存储行损坏 `ErrInvalidTeamMemberData` 按 500 处理，不伪装成客户端 400。
- 回滚使用独立有界 Context；回滚失败保留错误链；提交成功后不因响应失败宣称回滚。

### 2.4 性能问题：通过

- 列表单条 SQL，索引匹配团队过滤、C 排序与游标；无 N+1。
- 写入按团队串行，事务只包含必要锁和一条写语句；没有全表扫描或全团队计数。
- 成员响应只构造白名单字段，不加载密码哈希或其他团队关系。
- 未引入缓存、后台任务或额外依赖。

### 2.5 并发安全：通过

- 统一锁顺序：团队 `FOR NO KEY UPDATE` → 用户按 ID 字典序 `FOR SHARE`。
- HTTP 添加/改角色/移除与 Owner 命令共享团队锁；后获得锁的事务复查最新成员状态。
- 隔离 PostgreSQL 测试覆盖：
  - 并发添加同一目标：一次成功、一次 409；
  - 两个 Admin 互相移除：一次成功、后手失去成员关系后被拒；
  - Owner 与 HTTP 并发写同一目标：Owner 成功，HTTP 成功或 409，最终角色为 Owner 设置值。
- 列表锁后复查，认证通过但已失权的请求不能继续读取。
- 未发现锁顺序反转、共享可变状态或数据竞争；`-race` 通过。

### 2.6 安全性：通过

- 团队与操作者只来自认证 Context，不接受 `tenant_id`/操作者 ID 参数。
- 仅 Admin 可读/管理；跨团队目标统一 404，不披露其他团队关系。
- 自降级/自移除 403；HTTP 路径不会移除最后一个有效 Admin（间接保证）；Owner 主动撤销属于可信维护例外。
- 严格 16 KiB JSON、未知/重复字段拒绝、ID 长度/NUL/空白校验、查询参数重复/未知拒绝。
- 错误与日志不输出账号、用户名、请求体、凭据或数据库诊断。
- 未新增网络出口或模型调用；成员管理不依赖模型配置。

### 2.7 可维护性：通过

- 成员类型、参数、错误和锁辅助集中于一个文件；HTTP 解析/映射集中，便于后续测试。
- 复用既有请求预算、request ID、结束日志、`no-store`、统一错误结构，没有第二套框架。
- 迁移只加索引，不改历史数据。
- 已知边界清晰：无审计、无账号发现、无自助注册、无跨团队管理。

### 2.8 可测试性：通过

- 新增 Store 集成测试覆盖列表分页、添加、重复、禁用/缺失账号、权限、自操作、移除、并发与 Owner/HTTP 锁协调。
- 新增 HTTP 测试覆盖四个接口、严格 JSON、未知字段、非法角色、Content-Type、405、403、401、409、503 和内部错误脱敏。
- 新增真实服务 `TestTeamMembershipManagementDebugFlow`：真实登录、添加、重启持久化、角色生效、自降级拒绝、禁用/启用、移除后 Token 被拒。
- 测试使用隔离 schema，结束后 DROP；不使用开发库；模型为 Fake。
- 断言可失败：具体 code/status、数据库最终角色、重启后列表、Token 后置请求状态，而不是只断言非空。

## 3. 实现方首次执行记录（历史记录）

以下单次通过记录不能解释后续复现的随机失败，不能单独作为最终验收依据。

环境：本机 PostgreSQL `17.12`，隔离 schema；Go `1.25.1`；Fake 对话模型；未调用真实模型。

```bash
# 全量普通（有隔离 PostgreSQL）
env -u GOROOT GOTOOLCHAIN=local go test -mod=readonly ./... -count=1 -timeout=15m
# 结果：全部 ok

# 全量 race（有隔离 PostgreSQL）
env -u GOROOT GOTOOLCHAIN=local go test -mod=readonly -race ./... -count=1 -timeout=20m
# 结果：全部 ok

# 无数据库全量普通 / race
env -u DATABASE_TEST_URL ... go test -mod=readonly ./... -count=1
env -u DATABASE_TEST_URL ... go test -mod=readonly -race ./... -count=1
# 结果：全部 ok；数据库用例按门禁 Skip，不计为数据库通过

# 最终定向 race
env -u GOROOT GOTOOLCHAIN=local go test -mod=readonly -race \
  ./internal/store ./internal/httpapi ./cmd/server -count=1 -timeout=10m
# 结果：全部 ok

env -u GOROOT GOTOOLCHAIN=local go vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local go build -mod=readonly ./...
gofmt -l cmd internal
git diff --check
# 结果：vet/build 通过；gofmt 无输出；diff check 干净
```

新增/调整测试：

- `internal/store/team_members_integration_test.go`：`TestIntegrationTeamMembers`
- `internal/httpapi/team_members_test.go`：`TestHTTPTeamMembers`
- `cmd/server/team_members_integration_test.go`：`TestTeamMembershipManagementDebugFlow`
- 迁移计数断言更新为 9，并校验 `0009_memberships_tenant_index.sql`。

## 4. 审查中发现并已修复

以下问题在实现过程中发现，已在最终验证前修复；不是遗留阻塞项：

1. **非 Admin 可通过目标账号错误差异探测账号是否存在。** 原实现先查目标账号再复查 Admin；已调整为锁后先复查 Admin，再判断目标账号，非 Admin 统一 `PERMISSION_DENIED`。
2. **JSON 体读取失败时可能保留未读 body。** 已让问题写入函数接收 `consumed`，未消费时关闭连接，避免慢客户端拖住响应。
3. **Store 行损坏被映射为 400。** 已将 `ErrInvalidTeamMemberData` 改为 500，参数错误仍为 400。
4. **401 未带认证挑战头。** 已补充 `WWW-Authenticate: Bearer`。
5. **迁移 0009 使多处硬编码迁移计数失败。** 已将嵌入式与集成测试的“完整迁移数”更新为 9，并新增 0009 名称/索引断言；故障迁移的中间计数保持原值。

## 5. 已知限制

- 旧 `Handler.ServeHTTP` 仅用于组件回归，团队路由在旧构造路径下仍返回 404；生产必须走 `NewAuthenticationHandler`，四个接口已在该入口验证。
- 没有成员管理审计日志、账号搜索、注册、邀请、账号禁用 HTTP 入口或跨团队管理。
- HTTP 防止自降级/自移除，因此不会通过该入口移除最后一个有效 Admin；可信 Owner 仍可主动撤销全部 Admin 或禁用账号。
- 成员写入按单团队串行，适合当前单实例；未验证多实例下的吞吐或更细粒度锁。
- 真实数据库验证仅本机 PostgreSQL `17.12`；未验证其他版本、数据库重启或故障切换。
- 未调用真实对话模型；未验证真实账号运营流程。
- 开发库未迁移、未创建账号；未提交、未推送。

## 6. 阶段结论

第六阶段 8/8 步实现及总体审查整改已完成，最终回归证据见下节；等待 Owner 复审和明确确认。第四周整体闭环、提交与推送均不自动执行。

## 7. 总体审查发现、整改与最终回归

### 7.1 必须修改问题及处置

1. **并发测试随机失败。** 总体审查在真实 PostgreSQL 中连续运行 50 次失败 28 次，带数据库全量普通测试也随之失败。根因是两个 Admin 互删后固定复用可能已失权的 `admin`。现已改用独立 `owner-operator`；修复后原用例连续 50 次通过，带数据库全量普通/race 通过。
2. **写接口静默接受查询参数。** 三个写 handler 未检查 `RawQuery`，违反已确认契约。现已在成员写路由统一返回 400 `INVALID_REQUEST`，并验证不会调用成员 Store；其他既有 API 未改动。
3. **正式测试覆盖不足。** 已新增 Store 单元和隔离 PostgreSQL 契约/锁测试，扩充 HTTP 严格输入与错误映射，并在真实进程中验证私有会话、消息和 Run 隔离。提交不确定、回滚失败、取消/超时和锁协调不再只依赖已删除的临时探针。
4. **文档状态矛盾。** README 顶部、重复迁移行、前置决策和第五阶段当前状态已同步。初次自审结论明确标为历史记录，当前不宣称复审已通过。

### 7.2 最终实际验证

- 原 `TestIntegrationTeamMembers`：连续 50 次通过。
- 新增 `TestIntegrationTeamMemberContractAndIsolation` 与 `TestIntegrationTeamMemberLockBudgetAndCoordination`：连续 10 轮通过。
- `TestTeamMembershipManagementDebugFlow`：真实 PostgreSQL/真实进程/Fake 模型通过，覆盖重启持久化、权限变化和私有资源隔离。
- 无数据库全量普通与 race：通过；其中数据库门禁用例 Skip，不计作数据库证据。
- 隔离 PostgreSQL 全量普通与 race：全部通过。
- `go vet -mod=readonly ./...`、`go build -mod=readonly ./...`：通过。
- `gofmt -l cmd internal` 无输出，`git diff --check` 通过。
- 临时数据库已删除；开发库未迁移，未创建真实账号，未调用真实模型，未提交或推送。

### 7.3 当前八维度整改结论

| 维度 | 整改后结论 | 证据 |
| --- | --- | --- |
| 代码规范 | 通过 | gofmt/diff 检查通过，职责与中文注释保持。 |
| 逻辑正确性 | 通过 | 写查询串契约已修复；分页、角色幂等、跨团队与历史保留测试通过。 |
| 异常处理 | 通过 | 提交分类、回滚错误链、超时和 HTTP 稳定映射有正式测试。 |
| 性能问题 | 通过 | 0009 实际索引已验证，列表仍为单条有界分页查询。 |
| 并发安全 | 通过 | 原 flaky 夹具修复，50 次重复及全量 race 通过，HTTP/Owner 锁协调有真实数据库证据。 |
| 安全性 | 通过 | 写输入边界修复；私有会话/Run 隔离和错误脱敏通过，未发现敏感信息泄露。 |
| 可维护性 | 通过 | 无新增通用框架；文档状态与当前实现、证据一致。 |
| 可测试性 | 通过 | 成功/失败路径、确定性故障注入、真实数据库与真实进程分别验收。 |

以上是整改后的自检与回归结论，**仍等待 Owner 复审确认**，不冒充独立复审。

## 8. 总体复审发现整改与最终回归（2026-12-11）

总体复审确认第 7 节四项整改有效，同时指出两项仍需修改的问题：方案明确的三个契约场景缺少正式断言，以及服务器启动注释仍描述旧的统一 503 门禁。现已完成以下整改：

1. `TestIntegrationTeamMembers` 新增两个 Admin 并发互相降级。两个 goroutine 均就绪后同时放行，断言仅一个降级成功、后手返回权限不足，最终两名成员分别为 Admin 和 Maintainer。
2. `TestIntegrationTeamMemberContractAndIsolation` 新增 Admin 自设 Admin 幂等成功且不刷新 `updated_at`；新增禁用成员移除成功、成员关系删除且账号继续保留为禁用状态。
3. `cmd/server/main.go` 更新处理器注释，按当前健康检查、认证、业务和团队成员路由分发行为描述，不再宣称业务路径统一返回 503。

本次整改未改变成员管理生产逻辑。最终实际验证结果：

- 含同步屏障的 `TestIntegrationTeamMembers` 连续 50 次通过；契约与锁协调用例连续 10 轮通过。
- 无数据库全量普通与 race 通过，数据库门禁用例 Skip 不计作数据库证据。
- 隔离 PostgreSQL 全量普通与 race 全部通过。
- `TestTeamMembershipManagementDebugFlow` 使用真实 PostgreSQL、真实进程和 Fake 模型通过。
- `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 通过；`gofmt -l cmd internal` 无输出，`git diff --check` 通过。
- 验证所用临时数据库均已删除；未连接或迁移开发库，未调用真实模型，未提交或推送。

两项复审发现均已整改并完成回归，当前等待 Owner 最终验收确认；本记录不冒充新的独立复审。

## 9. 独立总体复审（2026-12-12）

### 9.1 范围与阶段状态

- 实际审查 `git diff 3b02f04..c5b98a2`，共 39 个文件、2841 行新增、57 行删除。开始复审时工作区干净，HEAD 已是第六阶段提交；本次没有提交或撤销该提交。
- 当前为第四周第六阶段。8/8 实施步骤已交付，但仍有下述整改与复审工作；按当前计划，第四周没有另一个已拟定、待实施的阶段，不自动宣称整周验收通过。
- 改动文件按第 1 节归类；额外核对了 `internal/store/team_members_contract_integration_test.go`、`team_members_test.go`、授权测试，以及既有 HTTP 构造器调用点和迁移计数调整。
- 行为变化：新增当前团队 Admin 的成员列表、添加、改角色和移除接口；事务内复查身份，协调 Owner/HTTP 锁顺序，新增成员分页索引。没有新增模型调用、跨团队管理或账号发现入口。
- 本次只修改本审查报告。临时探针通过 Go overlay 加载，未写入仓库生产代码或正式测试。

### 9.2 必须修改的问题

**P2：成员 Store 的必需装配检查缺失。**

- 位置：`internal/httpapi/authorization_gate.go:22`、`:27`、`:36`。新增 `members` 参数后，构造器只验证登录和身份依赖，随后直接赋值；传入 `nil` 仍返回成功。
- 契约依据：阶段方案第 4 节（`z_docs/plan/week4-stage6-team-membership-management.md:76`）明确要求“不使用类型断言或可选依赖绕过装配检查”。
- 影响：遗漏成员依赖时，生产入口仍能构造成功并响应健康检查，直到调用成员接口才在 `internal/httpapi/business_dispatch.go:71`、`:92` 返回 503。装配错误被推迟成运行时缺失能力，并非批准的模型未配置降级场景。当前 `cmd/server/main.go:156` 确实注入 Store，因此不是现有正常启动路径的必现故障，也不是越权问题。
- 复现：临时 `TestReviewMandatoryTeamMemberDependency` 用合法登录服务、身份服务、持久化 Fake 和请求配置，只将成员 Store 设为 `nil`；断言构造失败，实际收到 `nil` error，测试失败。正式 `TestHTTPTeamMembersAuthorizationAndReadiness` 通过，但其 `internal/httpapi/team_members_test.go:317` 明确断言这种错误装配应返回运行时 503，固化了与方案不同的行为。
- 修改建议：在生产构造器中拒绝缺失成员 Store；旧测试调用点显式注入最小 Fake，构造器测试断言缺失依赖返回错误；同步 `internal/httpapi/handler.go:123` 的可选依赖注释及相关分发分支。保留独立 `NewRestrictedHandler` 的既有门禁语义，不扩展为新的降级模式。
- 本次未修复，等待 Owner 安排。

### 9.3 实际验证结果

环境：Go 1.25.1、darwin/arm64；本次新建的临时 PostgreSQL 17.12 集群，回环端口 55487，pgvector 0.8.7。测试使用独立 schema，未读取真实 `.env`、未连接开发库；外部模型和 Embedding 验收开关全部关闭。

| 验证 | 本次结果 |
| --- | --- |
| 无数据库全量普通测试 | 通过；数据库门禁用例 Skip，不计作数据库通过。 |
| 无数据库全量 `-race` | 通过；同样不把 Skip 计作数据库证据。 |
| 隔离 PostgreSQL 全量普通测试 | 通过；Store 包 28.114s、服务器包 93.664s。 |
| 隔离 PostgreSQL 全量 `-race` | 通过；Store 包 29.273s、服务器包 98.739s。 |
| `TestIntegrationTeamMembers -count=50` | 50 次通过，包含重复添加、互降级、互移除及 Owner/HTTP 并发。 |
| `TestIntegrationTeamMemberContractAndIsolation`、`TestIntegrationTeamMemberLockBudgetAndCoordination -count=10` | 各 10 次通过。 |
| `TestTeamMembershipManagementDebugFlow -v -count=1` | 单独复跑通过，测试耗时 5.51s；真实登录、HTTP 服务子进程、重启、权限变化与私有资源隔离，模型为 Fake。 |
| 临时 `TestReviewMembershipUpgradeEightToNine` | 通过；先执行 1～8 迁移并插入身份数据，再升级到 9 并重复迁移，核对身份记录未改变、版本数和分页索引。该探针不等于已补入正式回归测试。 |
| 临时 `TestReviewMandatoryTeamMemberDependency` | **失败**；复现第 9.2 节必需依赖检查缺失。 |
| 正式 `TestHTTPTeamMembersAuthorizationAndReadiness` | 通过；但其中对缺失依赖的预期与方案相反，需随修复调整。 |
| `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal` | 无输出。 |
| `git diff --check 3b02f04..c5b98a2` | 通过，检查的是实际阶段提交差异。 |

执行入口统一使用 `/Users/mengxiangzhi/sdk/go1.25.1/bin/go`，清除 `GOROOT`，设置 `GOTOOLCHAIN=local`。全量命令为 `test -mod=readonly ./... -count=1 -timeout=15m` 和 `test -mod=readonly -race ./... -count=1 -timeout=20m`；带数据库时显式设置本次临时集群的 `DATABASE_TEST_URL`。

执行期间的失败如实保留：

1. 首次沙箱内全量普通测试失败，出现本地 TCP/Unix socket 监听 `operation not permitted`，以及 Git 临时目录 `confstr` 警告导致夹具输出断言失败；相同命令获准在沙箱外重跑通过。据此归为验证环境限制，不计作产品失败。
2. 沙箱内 `initdb` 创建共享内存被拒，授权后在同一个专用临时目录初始化成功；未改动开发数据库。
3. 首次带数据库命令的 URL 未加引号，zsh 因 `?` 通配展开报 `no matches found`，Go 未运行；修正命令引号后重跑通过。这是命令错误，不是产品错误。
4. 必需依赖探针失败属于已复现的产品装配契约偏差，不能用正式套件全绿覆盖该结果。

### 9.4 八维度结论

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | gofmt、实际 diff 空白检查通过；Store 与 HTTP 分别集中于 `team_members.go`，关键事务流程有中文注释。 | 保持现有文件职责；随 P2 修正依赖注释，不另列风格问题。 |
| 逻辑正确性 | 有问题 | 第 9.2 节构造器接受缺失依赖；分页、幂等、自操作及历史保留的正式数据库用例通过。 | 修复必需装配检查并复跑相关用例。 |
| 异常处理 | 通过 | `internal/store/team_members.go:235`、`:258`、`:462` 保留安全错误链、有界回滚和提交不确定分类；`internal/httpapi/team_members.go:240` 统一映射，正式故障注入与超时用例通过。 | 保持现有分类；真实断网/故障切换不宣称已验证。 |
| 性能问题 | 通过 | `internal/store/team_members.go:84` 单条有界分页查询；`0009_memberships_tenant_index.sql:3` 索引经真实数据库检查，未发现 N+1 或外部调用持锁。 | 当前无需改动；本轮不是吞吐或大规模性能验收。 |
| 并发安全 | 通过 | `internal/store/team_members.go:381`、`:402` 与 `identity_writes.go:159` 协调锁顺序；并发 50 次、锁用例 10 轮及全量 race 通过。 | 保留重复并发与锁等待测试；不以本轮测试证明多实例吞吐。 |
| 安全性 | 通过 | `internal/httpapi/team_members.go:89` 从可信身份取得团队/操作者；Store 锁后复查，严格参数与响应字段白名单、两团队隔离、真实进程私有资源隔离均验证。 | 当前未发现必须修改的越权或敏感信息泄露问题；保留 Owner 例外边界。 |
| 可维护性 | 有问题 | `handler.go:123` 与 `business_dispatch.go:71`、`:92` 将必需依赖建模成可选能力，和已确认方案不一致。 | 与第 9.2 节同一问题，一并收敛装配、注释和分发语义，不重复计数。 |
| 可测试性 | 有问题 | 正式测试 `team_members_test.go:317` 接受 nil 后 503，临时方案契约探针失败；其余关键成功/失败、并发、隔离和进程测试通过。 | 将必需依赖契约固化为构造器正式回归测试；使用显式成员 Fake 适配旧调用点。 |

### 9.5 已知限制与停等

- 本次仅证明 PostgreSQL 17.12/pgvector 0.8.7 下的行为，未验证其他版本、多实例压力或数据库故障切换；提交/回滚故障分类主要由确定性 Stub 验证。
- 未调用真实模型或 Embedding。真实 HTTP 进程测试中的模型为 Fake，不能描述为真实供应商验收。
- 8→9 历史数据升级由临时探针补充验收，仓库现有正式测试主要覆盖从零迁移、重复迁移和索引存在。
- 临时 PostgreSQL 已停止，确认 55487 无监听；临时目录仅保留本次夹具与探针。开发库未迁移，未创建真实账号或写入真实配置。
- 当前结论是发现 1 项 P2、等待修复，不是阶段通过。本次未修改生产/测试代码，未提交、未推送，也未自动拟下一阶段方案。

## 10. 装配契约修复与复核（2026-12-12）

Owner 明确要求“修复，然后提交”。本轮只处理第 9.2 节 P2，不改变 HTTP API、数据库结构、权限规则或阶段范围。

### 10.1 修复内容

- `internal/httpapi/authorization_gate.go:30` 在生产构造时拒绝 `members == nil`，返回固定错误和 nil handler；Agent 仍可为 nil。
- `internal/httpapi/business_dispatch.go:70` 删除两个缺少成员 Store 时返回 503 的不可达分支；`handler.go:123` 同步必需装配注释。独立 `NewRestrictedHandler` 门禁不变。
- `internal/httpapi/team_members_test.go:318` 新增 `TestAuthenticationHandlerRequiresTeamMemberStore`，保持其他依赖有效，断言缺少成员 Store 必须构造失败、补齐成员 Store 后无模型也能构造成功，且构造过程不调用认证服务。
- 既有认证、业务、Issue、Git 和日志 HTTP 测试显式注入成员 Fake；`cmd/server/error_logs_integration_test.go:162` 注入该测试已有的真实隔离 Store。缺少登录/身份依赖的原测试保持其余依赖有效，避免误由成员依赖失败掩盖断言。
- 更新当前阶段文档状态；第 9 节失败探针和历史发现均保留，不抹除失败记录。

### 10.2 修复后实际验证

| 验证 | 结果 |
| --- | --- |
| 无数据库全量普通 / race | 全部通过；数据库门禁 Skip 不计为数据库证据。 |
| 隔离 PostgreSQL 全量普通 | 全部通过；服务器包 90.921s、Store 包 29.629s，包含真实成员管理与错误日志 Debug 流程。 |
| 隔离 PostgreSQL 全量 race | 全部通过；服务器包 100.467s、Store 包 31.532s。 |
| 原 `TestReviewMandatoryTeamMemberDependency` 临时探针 | 通过，修复前失败已消除。 |
| `TestAuthenticationHandlerRequiresTeamMemberStore`、`TestHTTPTeamMembersAuthorization` | 单独执行通过；同时包含于全量回归。 |
| 全量 vet、build | 通过。 |
| gofmt、diff 空白检查 | 通过。 |

命令及环境沿用第 9.3 节的绝对 Go 路径、关闭真实模型门禁和专用临时 PostgreSQL 17.12/pgvector 0.8.7。初次格式命令误用 PATH 中的 `gofmt`，因命令不存在未执行，改用指定 SDK 绝对路径后通过；探针首次在沙箱中被 Go 缓存访问权限阻止，授权重跑通过，均非产品测试失败。未连接开发库、未调用真实模型或 Embedding。

### 10.3 八维度复核

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `authorization_gate.go:16`、`handler.go:123` 注释与契约同步，格式检查通过。 | 无需追加修改。 |
| 逻辑正确性 | 通过 | `authorization_gate.go:30` 拒绝缺失依赖；正式构造器用例验证失败与无模型成功两条路径。 | 保留回归断言。 |
| 异常处理 | 通过 | 构造失败返回固定错误和 nil handler，不再延迟为请求期 503；其他 HTTP 错误映射回归通过。 | 保持启动失败语义。 |
| 性能问题 | 通过 | 仅增加构造时常量成本检查，删除请求期兜底，无额外 SQL 或网络访问。 | 无需追加修改。 |
| 并发安全 | 通过 | 未改锁或共享状态，带/不带数据库全量 race 通过。 | 保留现有并发用例。 |
| 安全性 | 通过 | 不改变可信身份来源、权限或响应字段；完整认证/授权及真实进程回归通过。 | 保留隔离边界。 |
| 可维护性 | 通过 | `business_dispatch.go:70`、`:84` 不再将必需能力建模为可选能力，测试显式装配。 | 无需引入新的适配层。 |
| 可测试性 | 通过 | 原失败探针与新增正式构造器测试均通过；既有缺失登录/身份依赖测试仍独立验证。 | 保留正式测试，临时探针不纳入生产。 |

当前第六阶段 8/8 步及已发现问题均已处理，无新增阶段待实施；第四周整体闭环仍由 Owner 确认。真实供应商、其他数据库版本及故障切换仍未验证。本轮按授权提交修复及报告，不推送、不推进下一阶段。
