# 第四周第二阶段：业务身份接入、租户隔离与私有会话授权

- 方案确认及开始实施日期：2026-12-09。
- 前置条件：第四周第一阶段已完成并提交；周目标见[总体计划](agent-v2-mainline-first-17-weeks.md)，已确认业务边界见[前置决策记录](week4-confirmed-boundaries.md)。
- 实施基线：独立仓库 `main` 分支，HEAD 为 `f31f0ebfff4fec23315d0ab5b1f1f4463ca6ef40`；第一阶段认证提交为 `fc477ba`。
- 当前状态：第 1～20 步实现及审查问题统一修复已完成，普通回归、本机隔离 PostgreSQL/进程回归、race、vet、build 和原始缺陷探针通过；Owner 随后明确要求提交，已提交 `3bada19`。七项业务进程验收已恢复条件执行，未启用的真实模型用例仍为 Skip；开发库未迁移/认领。详细结果及限制见末尾修复和提交记录，后文各步历史状态不代表当前能力。
- 本阶段共 20 步，每完成一步停等 Owner 明确确认；“继续”只授权下一步，不自动实施剩余步骤。
- 所有新增及调整的测试统一在第 20 步交付。中间步骤运行相关已有测试及必要的构建、格式和静态检查，如实记录失败、编译失败、Skip 和待补测试，不为保持绿色增加兼容绕过。

## 1. 目标与非目标

### 1.1 唯一主增量

将已完成的登录身份接入现有业务链路，恢复受保护的会话、消息、Run 和 Agent 接口，实现“合法操作能成功，越权访问被拒绝”。

完成后应能说明并验证：

1. 请求中的用户、团队和当前角色来自验签及数据库检查，普通输入不能切换身份。
2. 同团队成员之间也不能读取、修改或重放他人的私有会话及其子记录，Admin 不例外。
3. Agent 工具使用本次可信团队，每次执行前重新查询账号、成员及角色，不依赖登录时的旧权限。
4. 团队文档的本地读取许可与对话模型外发许可分别落实；未批准的版本不能进入模型证据。
5. 旧 local 会话经显式命令认领后才对初始 Owner 可见，不以 Admin 身份替代真实归属。

### 1.2 非目标

- 不增加 Issue、Git、日志研发工具，不扩展本阶段以外的工具 Schema。
- 不做逐文档成员授权、会话分享、管理员代查、跨租户查询或租户自动切换。
- 不增加普通团队 Admin 成员管理 HTTP 接口；既有 `auth-admin` 仍为可信本机 Owner 的维护命令。
- 不增加文档导入或检索 HTTP API，继续复用既有 CLI。
- 不建设 RLS、通用权限框架、凭证撤销、权限缓存或热更新外发授权系统。
- 不增加第三方依赖，不为后续阶段创建空包、表或注册中心。
- 不自动升级开发库、初始化实际账号、认领真实历史记录或生成部署密钥；这些操作另经确认。

## 2. 已确认决策与核心契约

本节记录 Owner 在拟方案过程中明确选择的边界，不表示这些能力已经实现。

### 2.1 角色与资源矩阵

| 操作 | 最低角色 | 资源范围 |
| --- | --- | --- |
| 查询会话、消息、Run | Viewer | 当前团队内本人创建的会话及其子记录 |
| 创建会话、追加消息、调用 Agent、创建 Run | Developer | 当前团队；持久化操作必须属于本人会话 |
| 文档检索 | Developer | 当前团队文档库；发送给对话模型还须满足外发白名单 |
| 文档导入、更新 | Maintainer | 当前团队文档库 |
| Admin | 继承上述操作权限 | 不获得读取他人私有会话的权限 |

- 团队文档库是本阶段明确授予 Developer 及以上角色的资源范围，不是所有成员自动拥有全部权限。
- Viewer 不允许通过 POST 重放接口绕过执行权限；可以使用 GET 读取本人的既有结果，读取不触发模型。
- 未知角色、未知操作和缺少可信身份默认拒绝，不能按最低角色或 local 兜底。

### 2.2 可信身份与权限复查

- 复用现有验签、当前身份查询，将私有身份 Context 移至 `auth` 包，供 HTTP、Agent 与工具共同使用。
- Context 只保存身份值，不保存原始 Token；本次状态不能写入共享 Agent、工具执行器或 Store 的可变字段。
- 用户及团队 ID 精确匹配，不修剪后匹配其他身份；请求体、查询参数和模型工具参数不能提供授权身份。
- 受保护入口先验签并查询当前账号及成员关系；Agent 在首次模型调用前检查可信身份和执行权限。
- 每次工具执行前，包括时间工具，使用可信用户与团队重新查询当前账号、成员及角色，不缓存权限。
- 权限变化在下一次检查生效，不承诺强制中断已经开始的操作，不回收已经返回的数据。
- 工具复查不需要把原始 Token 重新塞入 Context；仍保持现有 1 小时凭证有效期和无刷新、无逐 Token 撤销边界。

第 3 步已实现的内部接口：

- `auth.WithIdentity(ctx, identity)` 返回派生 Context 或错误；仅由可信入口传入认证成功的身份，不代替验签或查库。私有键迁至 `auth`，身份按值存储，保留父级预算，不保存原 Token。
- `auth.IdentityFromContext(ctx)` 返回身份值与存在标记；缺少、类型不符或用户/团队 ID 无效时返回零值和 false，ID 不修剪、不回退 local。
- `auth.Authorize(ctx, operation)` 返回通过角色检查的身份或错误；已取消/超时的 Context 返回原错误，缺少身份返回 `ErrUnauthenticated`，角色不足、未知角色及未知操作返回 `ErrPermissionDenied`；nil Context 返回 `ErrIdentityContext`。
- 固定操作为读取会话、读取消息、读取 Run、创建会话、追加消息、创建 Run、执行 Agent、检索文档、导入文档，按第 2.1 节矩阵判断。POST 重放沿用创建 Run 权限，时间工具后续使用 Agent 执行权限，文档更新沿用导入权限。
- `Authorize` 目前只提供角色判断能力，尚未接入业务入口和工具；不能代替后续身份复查、私有资源约束或模型访问白名单。
- `/auth/me` 认证后直接将 `CurrentIdentity` 传入响应函数，不使用 Context 暂存身份；共享身份 Context 留给后续确需 HTTP、Agent、工具跨层传递的业务链路。

第 4 步已实现的内部接口：

- `IdentityService.Recheck(ctx)` 仅从可信 Context 获取用户和团队，不接收普通身份参数，不读取或重新验证 Token。每次重新读取数据库中的账号、成员和角色，不使用旧快照角色提前判断。
- `Authenticate` 与 `Recheck` 共用私有的 `readCurrentIdentity`；前者的身份来源是验签结果，后者是已认证 Context。查询最多 5 秒，同时继承父级更短截止时间，不重置整请求预算。
- 不存在或禁用账号继续返回 `ErrUnauthenticated`，成员缺失返回 `ErrTenantAccessDenied`；用户/团队不匹配、未知角色等坏数据按 `store.ErrInvalidIdentityData` 包装为内部故障；其他查询错误保留原因分类，不能伪装成权限不足。
- 复查返回新的 `CurrentIdentity` 值，不修改原 Context。后续工具接入时必须用新身份替换本次下游 Context 再调用 `Authorize`，不能查完后仍拿旧角色授权；本步尚未接入工具。

### 2.3 HTTP 契约与请求预算

- 保留现有 URL、业务请求字段及成功响应结构；健康检查和登录继续作为公共入口，当前身份及业务入口受保护。
- 已注册路径顺序为：方法检查 -> 建立请求预算 -> 认证及角色检查 -> 内容校验 -> 业务处理；未知路径仍为 404。
- 认证查询最多使用父级剩余预算内的 5 秒，不重新启动整请求预算。
- 每个请求只生成一个 request ID、记录一条结束日志；沿用未消费请求体时关闭连接及实际连接读取 deadline 的处理。
- 不提供无认证业务构造路径、生产绕过配置或“缺少身份时使用 local”的兼容分支。
- 未配置对话模型时，认证和授权查询仍可用，执行请求沿用 `MODEL_NOT_CONFIGURED`，不制造必然失败的新 Run。

### 2.4 归属结构与 Store 范围

- 新增 `0005_business_ownership.sql`，不修改已应用的旧迁移。
- 为 `conversations` 和 `agent_runs` 增加 `created_by`，会话创建者引用用户；Run 通过包含创建者的复合外键关联会话。
- 旧记录保留 NULL，使用 `CHECK (created_by IS NOT NULL) NOT VALID` 保留既有行，同时拒绝新写入或更新后仍无归属的行；不将空字符串作为未认领标记。
- 相关 Store 参数增加必填 `UserID`，详情查询显式接收用户 ID；身份按原值校验和匹配。
- 会话、消息、Run、工具记录查询及写入均校验团队和会话创建者，NULL 归属记录不可见，不能只依靠 HTTP 预检查。
- 消息和工具记录通过既有父子关系继承私有归属，不为每张子表重复添加用户字段。
- 列表继续区分“资源不可访问”和“有权限但列表为空”；保持既有排序、分页、数量及序号边界。

### 2.5 用户级幂等范围

- Run 唯一键改为 `(tenant_id, created_by, idempotency_key)`。
- 同一用户在同一团队跨自己的会话复用键仍冲突，不同用户使用相同键互不影响。
- 同会话、同问题、同模式的重试返回原结果，不重新调用 Agent。
- 正常查重和唯一冲突回滚后的重查使用相同的用户、团队条件；未认领或他人的 Run 不能成为重放来源。
- 历史认领若与已经创建的本人 Run 发生幂等键冲突，必须整体拒绝认领，不修改键、不覆盖或合并记录。

### 2.6 显式历史认领

- 增加可信维护命令 `auth-admin claim-local-conversations`，不接受目标用户参数。
- 从 `tenants` 中 `id='local'` 的 `created_by` 取得首次 Owner；当前 Admin 角色、操作人参数或最近创建的用户不能替代这一记录。
- 在短事务中锁定相关业务表，原子认领尚无归属的 local 会话及其 Run；消息和工具记录随父资源归属。
- 只修改归属，不改变原正文、消息顺序、创建时间、业务更新时间、Run 终态或引用快照。
- 重复执行成功且新增认领数为零；已经归属的记录不重新分配。
- 缺少 Owner、归属不一致、幂等冲突等失败整体回滚；提交结果未知单列，不自动重试。
- 其他团队的未认领记录不处理，继续不可见；不删除旧数据或向其他租户复制数据。
- 命令只输出状态和认领数量，不输出问题、回答、标题、工具内容或幂等键。

第 6 步已实现的内部接口：

- `(*Store).ClaimLocalConversations(ctx) (ConversationClaimResult, error)`：无目标用户或团队参数，只处理 `local` 的 NULL 归属。
- `ConversationClaimResult` 仅包含 `Conversations` 和 `Runs` 两个 `int64` 数量；只有确定提交成功才返回数量，失败或提交未知返回零值。
- local 未初始化返回 `ErrIdentityNotInitialized`；Owner 用户不存在返回 `ErrUserNotFound`；非法创建者 ID 返回 `ErrInvalidIdentityData`。
- 归属不一致返回 `ErrConversationOwnershipConflict`；用户级幂等冲突返回 `ErrConversationClaimIdempotencyConflict`；提交结果不明返回 `ErrConversationClaimCommitUnknown`。数据库故障保留内部原因与取消分类，格式化不输出原始数据库诊断。
- 不根据 Owner 当前角色、成员关系或禁用状态重新选择归属，也不恢复账号/成员关系；认领不等于授予业务访问权限。

第 7 步已实现的命令契约：

- `auth-admin claim-local-conversations` 无业务参数；不接受 `-user-id`、`-tenant-id`、`-created-by` 或位置参数。帮助及参数错误在读取配置和连接数据库之前返回。
- 不读取 `AUTH_ADMIN_PASSWORD`、不计算密码哈希或生成用户 ID，不自动迁移或初始化；目标库须已完成 `0005`，local Owner 须已初始化。实际运行需 Owner 另行确认。
- 成功输出 JSON，仅含 `status: "claimed"`、`conversations`、`runs`；重复执行也保留两个零计数。其他账号维护命令输出结构不变。
- 失败退出码为 1，不输出成功 JSON；归属冲突、认领幂等冲突、身份坏数据和提交未知分别输出固定分类。提交未知优先于取消/超时，提示先核对数据库，不自动重试。
- 提交成功但输出失败沿用既有明确提示，不能描述为认领已经回滚。

### 2.7 文档外发许可

- Owner 选择环境配置版本白名单，不增加数据库许可表或授权管理 API。
- 新增 `DOCUMENT_MODEL_ACCESS_ALLOWLIST`，内容为 JSON 数组，每项仅包含 `tenant_id`、`document_id`、`version_id`；未配置默认空，不能默认全部允许。
- 代码统一使用 `ModelAccess` 命名；“模型访问”特指文档片段可以放入对话模型请求，不表示模型能主动查询数据库，也不表示用户本地读取权限。
- 按结构化 JSON 严格解析，拒绝非法格式、未知字段、重复项及通配符；限制 64 KiB、256 项。配置错误只报告字段与固定约束，不回显配置正文。
- 服务端加载后只读使用，修改需重启；租户、文档和版本精确绑定，更新文档后不自动沿用旧版本批准。
- 面向模型的 SQL 检索仅返回当前生效且在白名单中的版本，过滤必须在排序和 Top-K 之前，不能先取候选再由 Go 丢弃未授权项。
- 当前团队无白名单时拒绝搜索外发；白名单非空但没有当前合规候选时，按获批范围内无召回处理，不退回旧版本、其他团队或未经批准的内容。
- 本地授权文档检索不受对话模型外发白名单限制；该路径只使用本机 Embedding，不代表允许把结果自动发送给对话模型。
- 权限失败、数据库故障与 Embedding 故障保持独立分类，不能伪装成无候选或正常拒答。

### 2.8 CLI 身份与本机边界

- `docs-import`、`docs-search` 和 `agent-smoke` 从进程环境变量 `AGENT_ACCESS_TOKEN` 读取登录 Token。
- 不接受命令行 Token，不从 `.env` 补齐 Token，不打印或记录凭证。
- 复用 JWT 验签及当前身份服务，使用 Token 绑定的团队，分别检查导入、检索或 Agent 执行权限。
- 在业务读取、Embedding 或发布前拒绝未授权命令，不再使用硬编码 local。
- `docs-import` 不再自动迁移；数据库准备统一由服务启动负责，`auth-admin` 继续不自动迁移。
- CLI 仍在受控本机运行，持有数据库和验签配置；不宣称能够隔离掌握这些凭据的本机操作者，也不向普通远程用户分发签名密钥。

### 2.9 失败分类与 Run 收尾

| 情况 | 契约 |
| --- | --- |
| 缺失或无效凭证、账号禁用 | 401，沿用认证错误结构 |
| 非当前团队成员 | 403，沿用团队访问拒绝分类 |
| 角色不足、文档外发未获批 | 分别返回稳定的 403 分类 |
| 不存在、跨团队、非本人资源 | 对应资源的 404，不泄露存在性 |
| 当前权限查询故障 | 内部错误，不伪装成凭证无效或角色不足 |
| 请求取消、请求或上游超时 | 沿用已确认的取消与超时分类，不把工具内部超时随意当成整请求超时 |
| 已创建 Run 后工具复查失败 | 记录失败终态，不返回部分成功或再次执行模型 |
| 收尾提交不确定 | 不追加第二次收尾，不自动重跑模型 |

- 失败和成功收尾均使用开始执行时取得的可信用户与团队，仍验证资源归属。
- 因成员移除或降级导致工具失败时，不再次要求已丢失的执行权限才能写失败终态，避免遗留 running。
- 收尾只服务已经受理的该 Run，不成为重新读取他人记录或绕过 HTTP 认证的入口。
- 日志与错误响应不泄露 Token、密钥、DSN、用户输入、完整模型输出、文档内容、工具数据或幂等键。

## 3. 改动文件与调用链

### 3.1 文件范围

以下是待实施文件范围，不代表本步已经创建这些生产或测试文件。优先修改现有职责文件，新增文件只服务本阶段真实增量。

| 模块 | 计划涉及的文件 | 职责 |
| --- | --- | --- |
| 配置 | `internal/config/config.go`、新增外发配置文件及对应测试、`.env.example` | 版本白名单及入口配置 |
| 身份与授权 | `internal/auth/identity.go`、`context.go`、`authorization.go` 及对应测试 | 当前身份复查、共享可信身份、固定权限矩阵 |
| 迁移与认领 | `internal/store/migrations/0005_business_ownership.sql`、新增认领 Store 文件、`cmd/auth-admin/main.go` 及对应测试 | 创建者结构、约束、显式认领 |
| 会话与消息 | `internal/store/conversations.go`、`conversation_queries.go` 及对应测试 | 创建者绑定、私有查询及追加消息 |
| Run | `internal/store/runs.go`、`run_queries.go`、`run_completion.go` 及对应测试 | 用户级幂等、私有结果查询和安全收尾 |
| 文档检索 | `internal/document/search.go`、`internal/store/document_search.go` 及对应测试 | 模型专用受限检索，Top-K 前过滤 |
| 工具与 Agent | `internal/tool/executor.go`、`search.go`、`internal/agent/chain.go`、`document_chain.go` 及受影响测试 | 每次工具前复查、可信 Context、两种模式授权 |
| HTTP | `internal/httpapi/handler.go`、`identity.go`、`authorization_gate.go`、`request.go`、`conversations.go`、`queries.go`、`runs.go`、`agent.go` 及对应测试 | 统一认证分发、业务身份传递、稳定错误 |
| CLI 与服务器 | `cmd/docs-import/main.go`、`cmd/docs-search/main.go`、`cmd/agent-smoke/main.go`、`cmd/server/main.go` 及对应测试 | Token 接入、业务装配、进程验收 |
| 文档 | `README.md`、本方案、第四周前置决策、总体计划中的阶段索引 | 只记录对应步骤已实现的能力和当前进度 |

### 3.2 HTTP 与 Agent 数据流

```text
HTTP 路径与方法检查
  -> 创建唯一 request scope、建立预算
  -> Bearer 验签 -> 查询当前账号及成员 -> 检查操作角色
  -> auth 私有 Context 中的可信用户、团队
  -> 参数校验
     -> Store：团队 + 会话创建者约束
     -> Agent：检查可信身份及执行权限
        -> 每次工具调用前查询当前账号、成员及角色
        -> 时间工具，或当前团队 + 版本白名单约束的文档检索
        -> 已批准证据 -> 对话模型 -> 原有答案与引用验证
  -> 原可信用户范围内写入 Run 终态或重放既有结果
  -> 统一响应与一条脱敏结束日志
```

### 3.3 CLI 与认领数据流

```text
文档 / Agent 命令
  -> 校验参数及进程 Token -> 读取配置、连接数据库
  -> 验签并读取当前身份 -> 操作角色校验
  -> 使用可信团队执行现有导入、检索或 Agent 流程

可信 Owner 认领命令
  -> 读取现有数据库配置
  -> 从 local 团队读取永久创建者
  -> 短事务锁定、核对与原子认领
  -> 输出状态与数量；冲突回滚，提交未知单列
```

## 4. 实施步骤

每个编号是一个独立步骤；完成后汇报实际改动、已有验证、待补测试和限制，并停等确认。所有新增及调整的测试留第 20 步，不能用中间步骤的编译或旧测试通过代替阶段验收。

### 第 1 步：方案落盘与基线

- 状态：已完成，Owner 已确认继续第 2 步。
- 保存完整方案，记录 Owner 已确认边界、分支和提交基线。
- 同步前置决策，修正 Git 根目录描述，增加总体计划的阶段索引。
- 运行关闭真实数据库与模型开关的现有测试，检查格式及文档差异；结果记入第 6 节。

### 第 2 步：外发白名单配置

- 状态：已完成，Owner 已确认继续第 3 步；新增用例留第 20 步，不代表外发控制已验收。
- 实现结构化解析、边界校验和只读配置对象，更新环境变量示例。
- 记录空配置、格式错误、未知字段、重复项、大小与数量上限等待补测试。

### 第 3 步：可信 Context 与固定权限矩阵

- 状态：生产实现已完成，Owner 已确认继续第 4 步；新增及旧 HTTP 测试迁移留第 20 步，全量测试和 vet 暂未通过。
- 实现共享私有身份 Context、角色与操作映射；未知值和缺少身份默认拒绝。
- 不增加通用策略框架，不把权限数据塞入模型输入。

### 第 4 步：当前身份复查

- 状态：生产实现已完成，Owner 已确认继续第 5 步；复查专用测试留第 20 步，工具接入留后续步骤。
- 扩展身份服务，仅根据可信用户与团队重新查当前账号、成员及角色，不缓存权限。
- 保持不存在、禁用、无成员、坏数据与查询故障的区分。

### 第 5 步：业务归属迁移

- 状态：迁移文件已完成，Owner 已确认继续第 6 步；未执行数据库迁移或历史认领，迁移测试和旧数量断言留第 20 步调整。
- 增加归属字段、关联约束及用户级幂等唯一键，不修改旧迁移、不自动认领数据。
- 迁移只在后续受控测试中验证，不在本步升级开发库。

### 第 6 步：认领 Store 事务

- 状态：生产实现已完成，Owner 已确认继续第 7 步；未执行实际认领，专项测试留第 20 步。
- 实现 local 历史会话及 Run 的原子认领、重复执行、冲突和提交未知处理。
- 保持旧正文、时间、顺序及终态，拒绝越界认领。

### 第 7 步：认领维护命令

- 状态：命令已接入，已验证帮助及非法参数拒绝路径；未实际认领，专项测试留第 20 步，等待 Owner 确认第 8 步。
- 将认领接入 `auth-admin`，不开放任意目标用户参数，只输出状态及数量。
- 不实际认领开发库数据。

### 第 8 步：会话及消息写入

- 状态：生产实现已完成，等待 Owner 确认第 9 步；测试留第 20 步，Store 既有取消用例与迁移数量断言按计划暂未调整。
- 创建会话绑定可信创建者，追加消息校验私有归属。
- 保留原序号分配及并发语义，身份不从正文读取。

### 第 9 步：会话及消息查询

- 状态：生产实现已完成，等待 Owner 确认第 10 步；查询测试留第 20 步，Store 测试当前因旧签名无法编译。
- 查询详情、消息列表按团队与创建者过滤；兼顾非本人 404、空列表和原分页规则。
- 不向响应追加内部权限字段。

### 第 10 步：StartRun 与用户级幂等

- 状态：生产实现已完成，等待 Owner 确认第 11 步；StartRun 测试留第 20 步，Store 测试仍因第 9 步旧签名无法编译。
- 修改创建、查重和冲突重查的完整路径，始终使用相同的用户范围。
- 不允许未认领或他人的 Run 参与重放。

### 第 11 步：Run 查询与重放

- 状态：生产实现已完成，等待 Owner 确认第 12 步；Run 查询测试留第 20 步，Store 测试仍因旧签名无法编译。
- 修改列表、详情、结果及工具记录读取，阻止通过 Run ID 绕过会话归属。
- 保持历史回答、工具与引用快照，不重新执行或重新检索。

### 第 12 步：Run 终态收尾

- 状态：生产实现已完成，等待 Owner 确认第 13 步；收尾测试留第 20 步，Store 测试仍因旧签名无法编译。
- 成功和失败收尾传递原可信用户，统一必要的会话、Run 锁顺序并保留终态保护。
- 权限复查失败可以记录失败终态，不能借此新建任务或读取其他用户数据。

### 第 13 步：模型专用受限文档检索

- 状态：生产实现已完成，等待 Owner 确认第 14 步；检索专项测试留第 20 步，尚未接入 Agent/工具。
- 增加面向模型的受限检索路径，在 SQL Top-K 之前精确过滤批准版本。
- 保留本地授权检索路径，区分许可不足、范围内无候选与真实故障。

### 第 14 步：工具执行授权

- 状态：生产实现已完成，等待 Owner 确认第 15 步；工具与 Agent 测试留第 20 步，当前因构造函数签名无法编译。
- 强制注入身份复查依赖，移除固定 local；时间和搜索工具均在执行前检查当前权限。
- 文档工具同时检查版本外发许可，不允许模型提供授权范围。

### 第 15 步：Agent 两条链与 smoke

- 状态：生产实现已完成，等待 Owner 确认第 16 步；Agent 与工具测试留第 20 步，当前因构造函数签名和缺少身份 Context 无法编译/通过。
- 两条链接通可信 Context，在首次模型调用前检查身份和执行权限。
- 调整 `agent-smoke` 的认证装配，不改变自动与文档模式的既有业务职责。

### 第 16 步：文档 CLI 身份接入

- 状态：生产实现已完成，等待 Owner 确认第 17 步；CLI 测试留第 20 步，`docs-search` 既有预算用例因未提供 Token 暂时失败。
- 导入和检索命令接入进程 Token、当前身份及角色检查，移除硬编码 local。
- 导入不再自动迁移；保持既有输入边界、输出错误与提交未知语义。

### 第 17 步：HTTP 公共认证流程

- 状态：生产实现已完成，等待 Owner 确认第 18 步；HTTP 测试留第 20 步，业务 Handler 尚未接入身份。
- 改造公共 scope，接入认证与角色检查、稳定错误、统一预算及慢请求体拒绝。
- 不重复生成 request ID、记录日志或重置整请求时间。

### 第 18 步：业务 Handler 身份传递

- 状态：生产实现已完成，等待 Owner 确认第 19 步；HTTP 业务 Handler 测试留第 20 步，生产分发仍由门禁 503 保持到第 19 步装配。
- 全部会话、消息、Run 和 Agent Handler 使用可信身份，移除固定租户和无认证业务构造路径。
- Store 和工具失败通过统一、安全分类返回。

### 第 19 步：生产装配与运行说明

- 状态：生产实现已完成，等待 Owner 确认第 20 步；测试补测、迁移/认领与真实验收留第 20 步。
- 恢复服务器完整业务装配，保留无模型时的认证及查询能力。
- 更新 README、环境示例和进度，说明迁移、Owner 初始化、显式认领及白名单重启生效顺序；不增加认证绕过开关。

### 第 20 步首次实现记录（总体审查未通过）

以下保留首次实现的记录，不作为最终验收结论。随后总体审查确认：普通/race 回归虽通过，但七项进程验收仍无条件 Skip，身份复查、历史认领和模型专用检索零覆盖，且存在三项已复现缺陷。修复结果以本节后续记录为准。

- 状态：已完成（测试补齐、真实 PostgreSQL/进程验收、race 与八维度审查均执行）；等待 Owner 阶段验收。
- 统一新增和调整测试，恢复第一阶段门禁导致暂停的业务验收入口，保留各自真实环境开关。
- 完成 Debug 流程、真实隔离 PostgreSQL/CLI/服务器验收、普通与 race 回归、静态检查和八维度审查。
- 汇报失败、Skip 与已知限制后停等，不自动提交、推送或拟下一阶段方案。

## 5. 测试与验收

### 5.1 测试矩阵

| 范围 | 必须覆盖 |
| --- | --- |
| 授权角色 | 两团队、四角色、同角色多人、同用户跨团队不同角色；合法操作成功与非法操作拒绝 |
| 私有资源 | 跨团队、同团队他人会话、Admin 代查、Viewer 写入、未认领资源、伪造身份字段 |
| 权限变化 | 禁用、成员移除、角色降级后下一次 HTTP/工具检查拒绝；恢复后按当前权限使用有效凭证 |
| 迁移和认领 | 空库与旧版本升级、认领前不可见、原数据保持、重复认领、冲突回滚、缺少 Owner、不认领其他团队 |
| Run | 同用户幂等重放、不同用户同键、跨会话冲突、并发创建及冲突重查、终态保护、复查失败后收尾 |
| 文档外发 | 本地授权检索、导入角色拒绝、空白名单、跨团队同文档 ID、版本更新后重新批准、先过滤后 Top-K |
| 故障和安全 | 权限查询故障不伪装拒绝、Embedding/检索故障不伪装空结果、取消和超时、日志与响应脱敏 |
| 启动和进程 | 未配置模型仍能登录及查询、重启后数据和引用快照不变、CLI Token 不出现在参数或日志中 |

- 新增 `TestBusinessAuthorizationDebugFlow`，串联真实密码/JWT、确定性 Store/模型 Fake、登录、创建会话、执行、重放、他人拒绝及角色降级。
- 另以真实 PostgreSQL、CLI 和服务器进程覆盖同一主流程；数据库必须使用回环测试库的随机隔离 schema。
- 未授权入口必须在业务读写和模型调用前拒绝；工具执行途中权限失效的用例要区分之前已合法发生的调用，不能错误断言整次请求模型调用为零。
- 外发断言检查实际交给模型的请求，不能只检查最终答案中没有敏感内容。
- 并发及权限变更优先使用确定性同步，不能靠不稳定 sleep 或只断言“全部失败”完成验收。

### 5.2 验证命令

以下为对应步骤的计划命令，不代表本步已经全部运行。普通回归必须关闭真实外部验证开关，不能意外继承开启状态。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
unset DATABASE_TEST_URL DOCUMENT_IMPORT_REAL_TEST DOCUMENT_SEARCH_REAL_TEST PGVECTOR_TEST
unset AGENT_DOCUMENT_SEARCH_REAL_TEST DOCUMENT_QUALITY_REAL_TEST DOCUMENT_QUALITY_REVIEW

env -u GOROOT -u HTTP_ADDR GOTOOLCHAIN=local "$GO" test -mod=readonly ./... -count=1 -timeout=20m
env -u GOROOT -u HTTP_ADDR GOTOOLCHAIN=local "$GO" test -mod=readonly -race ./... -count=1 -timeout=20m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

真实数据库轮仅额外启用以下测试库，不能沿用开发库 DSN：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT -u HTTP_ADDR GOTOOLCHAIN=local "$GO" test -mod=readonly ./... -count=1 -timeout=20m
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT -u HTTP_ADDR GOTOOLCHAIN=local "$GO" test -mod=readonly -race ./... -count=1 -timeout=20m
```

- 全量测试可追加 `-json` 保存结果，分别统计失败及 Skip，不能把子测试事件数当成顶层测试数。
- 原七项业务进程验收不再因第一阶段门禁无条件 Skip；仍需相应数据库或模型开关，未启用则记未执行。
- Fake、真实 PostgreSQL、真实 Ollama 和对话模型分别报告；本阶段不自动启用付费质量采集或使用未批准内容。
- `gofmt -l` 只检查，不重写无关代码；数据库、服务器和 CLI 验收后清理本次测试自己的进程与 schema。
- 本机验证不代表其他数据库版本、公开部署或生产容量已验证。

### 5.3 审查与结束条件

最终审查实际 diff，并覆盖代码规范、逻辑正确性、异常处理、性能、并发安全、安全性、可维护性、可测试性八项；每项说明结论、证据和处置建议。

报告包含当前阶段与剩余工作、改动文件、行为变化、全部实际验证结果、必须修改的发现和已知限制。有问题等待修复安排；无问题等待 Owner 确认；不自动提交或推进下一阶段。

## 6. 实施记录

### 总体审查修复安排（2026-12-09）

Owner 授权统一修复本轮审查发现，不增加后续阶段功能、不自动提交。

1. Store 的可信用户/团队按原值匹配；修复 HTTP 认证前的唯一请求预算及内部身份故障、模型访问拒绝分类。
2. 移除生产 Handler 的测试身份回退，组件测试显式注入 Context，生产链路通过正式认证入口验证。
3. 在现有测试文件和对应包新增回归：精确身份、多用户幂等、权限复查与失败收尾、历史认领成功/重复/冲突回滚、模型白名单过滤和版本变化；提供 Debug 主流程。
4. 恢复七项业务进程验收的条件执行，适配真实登录、归属与白名单夹具；真实模型仍受显式开关控制，不自动调用。
5. 执行普通/隔离 PostgreSQL/race 回归、vet、build、格式检查，更新真实结果与未执行项，停等 Owner 确认。

范围限于本阶段的 auth、httpapi、store、document、工具/服务器/CLI 测试及现有运行文档。失败路径保持拒绝且不泄露敏感内容；数据库验收只使用测试库随机 schema。

### 第 1 步：方案落盘与基线

- 开始前工作区干净，分支 `main`，独立 Git 根目录为本项目；未读取或修改本地 `.env`。
- 当前 HEAD 为 `f31f0ebfff4fec23315d0ab5b1f1f4463ca6ef40`，认证阶段提交为 `fc477ba`；不修改父仓库。
- SDK 实测为 `go version go1.25.1 darwin/arm64`。
- 当前生产仍装配 `NewAuthenticationHandler`，未接入完整业务 Agent；HTTP 与文档工具组件仍有固定 local，均属于后续步骤待改内容。
- 本轮仅修改方案、前置决策及总体计划阶段索引；无生产代码、测试、数据库、依赖或运行配置变更。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 首轮普通基线 | 退出码 1；测试中的 TCP/Unix socket 监听遇到 `bind: operation not permitted`，沙箱限制导致未完成验证，不能算通过。 |
| 经许可沙箱外重跑 | 同一命令退出码 0，16 个有测试的包通过；2341 条测试 pass、203 条测试 Skip、0 fail 事件，包含子测试；另有 2 个包无测试。 |
| `go vet -mod=readonly ./...` | 退出码 0。 |
| `go build -mod=readonly ./...` | 退出码 0。 |
| `gofmt -l cmd internal` | 退出码 0，无待格式化文件。 |
| 文档检查 | 20 个实施步骤编号连续；19 处本地链接存在；三份文档无尾随空白、代码围栏闭合；`git diff --check` 通过。 |

普通测试实际命令：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u PGVECTOR_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW -u HTTP_ADDR GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -json -count=1 -timeout=15m
```

首轮与授权重跑日志分别保存在 `/private/tmp/agent-v2-week4-stage2-step1-tests.jsonl`、`/private/tmp/agent-v2-week4-stage2-step1-tests-approved.jsonl`，属于临时基线证据，不提交仓库。

限制与停等：

- 本轮仅文档与基线步骤，不是第二阶段代码审查或业务验收。未新增或调整单测，所有计划中的新行为仍待实现。
- 本轮未运行 race、真实数据库、真实 Ollama、真实对话模型或真实业务进程验收；203 条 Skip 未算作通过。首轮失败与随后授权重跑成功均保留，不选择性汇报。
- 未启动开发服务、执行迁移或认领、读取或更改真实密钥；业务门禁继续生效。
- 已完成 1/20 步，剩余 19 步；下一步仅为“外发白名单配置”。停等 Owner 确认，未提交或推送。

### 第 2 步：外发白名单配置

本步改动与真实能力：

- 修改 `internal/config/config.go`，在 `Load()` 中加载 `DOCUMENT_MODEL_ACCESS_ALLOWLIST`；任何配置错误返回零值 `Config`，不交付部分批准。
- 新增 `internal/config/document_model_access.go`，复用 `jsonstrict` 检查，拒绝非法 JSON、非数组、非对象项、重复字段、大小写变体、未知字段、缺失或非字符串 ID、重复三元组及通配符；先限制原始值 64 KiB，再校验不超过 256 项。
- 沿用配置来源优先级：进程环境覆盖 `.env`；未配置、空白值或 `[]` 均没有批准，进程空值不回退 `.env`。
- 团队 ID 保留原值，拒绝空白、无效 UTF-8、NUL 和 `*?[]` 通配字符；文档 ID 对齐现有 Store 的 1～128 个 ASCII 字母、数字及 `._-` 约束；版本 ID 必须是 64 位小写十六进制值。
- 配置对象仅保存私有切片；`ForTenant` 按团队精确匹配并返回副本，nil 或零值均不批准任何版本。错误只含固定字段名和约束，配置对象及版本项的格式化输出脱敏。
- 更新 `.env.example` 的默认空数组、格式、上限及当前未接入检索的说明；同步总体计划和前置决策的步骤状态。
- 未修改 Agent、检索、HTTP 业务处理、测试或数据库；未增加依赖，业务门禁仍生效。当前配置加载不等于后续 SQL 过滤及外发控制已实现。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 首轮已有配置测试 | 退出码 1；沙箱访问 Go 构建缓存被拒绝，出现 `operation not permitted`，未完成验证，不能算通过。 |
| 经许可重跑已有配置测试 | `go test -mod=readonly ./internal/config -count=1 -timeout=2m`，退出码 0。 |
| 已有全量回归 | 退出码 0；16 个有测试的包通过，2341 条测试 pass、203 条测试 Skip、0 fail 事件，包含子测试；另有 2 个包无测试。 |
| 已有配置包 race | `go test -mod=readonly -race ./internal/config -count=1 -timeout=3m`，退出码 0；不代表新增白名单并发用例已覆盖。 |
| 全量静态检查及构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式及差异检查 | `gofmt -l cmd internal` 无输出，`git diff --check` 通过。 |

已有全量回归复跑命令（环境变量名随本步命名调整同步）：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u PGVECTOR_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW -u DOCUMENT_MODEL_ACCESS_ALLOWLIST -u HTTP_ADDR GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -json -count=1 -timeout=15m
```

经许可在沙箱外运行测试、race、vet 和构建，以访问 Go 缓存和测试所需的本机临时监听端口；真实外部验证开关关闭。全量日志保存在 `/private/tmp/agent-v2-week4-stage2-step2-tests.jsonl`，不提交仓库。

第 20 步待补测试：

1. 默认未配置、空白、`[]`、合法多团队多版本；进程与 `.env` 来源优先级，显式空值清空批准；将新环境变量加入 `clearConfigEnv`，避免外部配置污染测试。
2. 非数组、`null`、非对象项、尾随 JSON 或垃圾、过深嵌套、无效 UTF-8、缺失/空白/非字符串 ID、未知字段、大小写变体、重复及转义后重复字段。
3. 文档 ID 的 1/128 字节边界、非法字符；版本长度和小写十六进制约束；团队原值匹配、NUL、通配符；重复三元组拒绝，同文档不同团队或版本不误拒绝。
4. 64 KiB 与 256 项恰好达限、超限；原始值的大量空白不能绕过大小限制；后续项无效时不返回前面的部分批准。
5. nil 和零值无批准、未知团队无批准；修改 `ForTenant` 返回切片或元素不影响内部配置；并发只读；重新加载配置不改变先前对象。
6. 错误及 `%v`、`%+v`、`%#v` 输出不泄露配置值；后续真实链路另验证当前版本限制与 SQL Top-K 前过滤，不能由本步配置测试替代。

限制与停等：

- 本步未新增或调整测试；已有测试通过不证明新增分支均已覆盖，尚未进行第二阶段完整代码审查或业务验收。
- 未运行全量 race、真实 PostgreSQL、Ollama、对话模型或业务进程验收；203 条 Skip 未算作通过。
- 未手动读取或修改本地 `.env`，未启动开发服务、执行迁移或认领，未提交或推送。
- 已完成 2/20 步，剩余 18 步；下一步仅为“可信 Context 与固定权限矩阵”。停等 Owner 确认。

第 2 步命名调整（2026-12-09，Owner 确认）：

- 将该组 `Export` 命名统一调整为 `ModelAccess`，避免与导出文件混淆；环境变量使用 `DOCUMENT_MODEL_ACCESS_ALLOWLIST`，文件使用 `internal/config/document_model_access.go`。
- 同步配置字段、类型、函数、常量、脱敏输出、环境示例和方案引用；不保留旧环境变量别名，未读取或修改本地 `.env`。
- 仅调整命名和语义说明，JSON 字段、解析规则、批准范围与业务门禁不变；未推进第 3 步，未新增或修改测试。
- 按上述复跑命令重新执行已有全量测试：16 个测试包通过，2341 条测试 pass、203 条 Skip、0 fail，包含子测试，另有 2 个包无测试；日志为 `/private/tmp/agent-v2-week4-stage2-step2-rename-tests.jsonl`。
- 配置包已有测试的 race、全量 vet、全量 build、配置包 gofmt 及 `git diff --check` 均通过；源码、示例及文档中旧标识符无残留。未执行真实外部验收，未提交。

### 第 3 步：可信 Context 与固定权限矩阵

本步改动与真实能力：

- 新增 `internal/auth/context.go`，提供 `WithIdentity`、`IdentityFromContext`；以私有类型键保存 `CurrentIdentity` 值，不保存凭证，不修改父级 Context，不引入共享可变请求状态。
- 沿用 `validTokenID` 的用户和团队 ID 格式、长度约束；只校验不修剪。nil Context、取消、无效身份写入明确返回错误，不悄悄换成后台 Context 或保留旧身份作为兜底。
- 新增 `internal/auth/authorization.go`，用固定 `Operation` 常量和 switch 列举角色许可组合；未知值默认拒绝，不引入权限表、动态注册、权限缓存或通用策略框架。
- 修改 `internal/httpapi/identity.go`：移除本包私有键及读取助手。首次实现曾通过共享 Context 传递身份，后按 Owner 要求简化为直接调用 `writeIdentity(identity)`；成功响应字段和现有错误转换不变，响应只使用本次认证结果。
- 未接入业务角色检查、工具身份复查、资源归属或模型访问过滤，未修改 Agent、Store、迁移、依赖、环境示例及测试；业务门禁继续生效。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 已有全量测试 | 退出码 1；`internal/httpapi` 测试包编译失败，不能算全量通过。其他 15 个有测试的包通过，1661 条测试 pass、197 条测试 Skip，包含子测试；另有 2 个包无测试。HTTP 包用例未运行，不能用本轮计数下降表示问题减少。 |
| 编译失败位置 | `internal/httpapi/authentication_boundaries_test.go:92`、`:106` 引用已移除的 `authenticatedIdentityKey`，`:93` 引用已移除的 `identityFromContext`。 |
| 已有 auth 包 race | `go test -mod=readonly -race ./internal/auth -count=1 -timeout=5m`，退出码 0；新增 Context 与权限矩阵用例尚未编写。 |
| 全量 vet | `go vet -mod=readonly ./...` 退出码 1，被同一 HTTP 测试的未定义符号阻断。 |
| 尝试限制 vet 检查 | `go vet -mod=readonly -tests=false ./...` 仍退出码 1，仍编译到上述测试；该尝试未达到单独检查生产代码的目的，不能描述为生产静态检查通过。 |
| auth 包 vet | `go vet -mod=readonly ./internal/auth`，退出码 0。 |
| 全量生产构建 | `go build -mod=readonly ./...`，退出码 0。 |
| 格式及差异检查 | `gofmt -l cmd internal` 无输出，`git diff --check` 通过。 |

已有全量测试实际命令：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u PGVECTOR_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW -u DOCUMENT_MODEL_ACCESS_ALLOWLIST -u HTTP_ADDR GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -json -count=1 -timeout=15m
```

经许可在沙箱外运行 Go 检查；未开启真实外部验证。全量日志保存在 `/private/tmp/agent-v2-week4-stage2-step3-tests.jsonl`，不提交仓库。

第 20 步待补和迁移测试：

1. Context 的值拷贝、返回值修改不影响原值、覆盖旧身份而不修改父级、不同请求互不污染、父级取消及 deadline 继承、不保存原 Token。
2. nil/缺失/错误类型身份、空白 ID、NUL、非法 UTF-8、长度超限；保留带空格但非空白的 ID 原值，不能匹配成另一身份；无效写入不能返回可用的部分结果。
3. 四种角色与九种操作的完整矩阵，包含允许和拒绝；空值、未知角色、未知操作默认拒绝；缺少身份、取消和超时分别返回对应错误，错误不回显身份或未知操作内容。
4. POST 重放使用创建 Run 权限、时间工具使用执行 Agent 权限、导入与更新使用 Maintainer 权限的调用点测试，随后续接入一并补齐；角色允许不能代替资源归属及模型访问白名单。
5. 迁移 `TestAuthenticationIdentityContext`：共享 Context 的存取检查移至 `auth` 包；HTTP 用例改为验证响应只来自实际认证结果，而不读取查询参数或已有 Context 中的伪造身份。同步 `writeIdentity(identity)` 新签名，不再保留“响应函数缺少 Context 身份”的旧断言；认证失败和取消仍须拒绝成功响应。父级伪造身份可用 `auth.WithIdentity` 构造格式合法但用户/团队不同的值，并检查构造错误，确保断言有效。
6. 在 `auth` 包内测试私有键的错误类型，HTTP 测试改走公开内部接口；恢复 HTTP 全包测试和全量 vet 后才可进行阶段验收，不增加兼容键、跳过用例或删除断言。

限制与停等：

- 本步生产实现已完成，但全量测试和 vet 未通过；失败是身份 Context 迁移后旧测试尚未同步，不是本机端口、外部数据库或模型故障。
- 按 Owner 约定未新增或调整测试；auth 的旧用例通过不证明新权限矩阵已经覆盖。未执行全量 race、真实数据库、真实模型或真实业务进程验收，197 条 Skip 未算作通过。
- 未读取或修改本地 `.env`，未启动开发服务、执行迁移或认领，未提交或推送。
- 已完成 3/20 步的生产实现，剩余 17 步；下一步仅为“当前身份复查”。停等 Owner 确认。

第 3 步响应流程简化（2026-12-09，Owner 确认）：

- `/auth/me` 改为 `Authenticate -> writeIdentity(identity)`，删除这条短流程中的 `WithIdentity`、`r.WithContext` 和 `IdentityFromContext` 调用。响应函数只接收本次认证结果，仍检查请求预算；共享 Context 能力保留，待后续跨层业务链路接入。
- 真实运行 `go test -mod=readonly ./internal/auth ./internal/httpapi -count=1 -timeout=5m`：auth 包通过，HTTP 包编译失败，整体退出码 1。原有三处私有符号引用之外，`authentication_boundaries_test.go:98` 仍传入 `*http.Request`，与新的 `auth.CurrentIdentity` 参数不匹配；四处迁移均留第 20 步。
- `go build -mod=readonly ./...` 通过；`go vet -mod=readonly ./...` 仍因旧 HTTP 测试未定义符号失败。修改文件的 gofmt 检查与 `git diff --check` 通过；本轮未重跑全量测试、race 或真实外部验证。
- 未修改测试或依赖，未提交，也未推进第 4 步。

### 第 4 步：当前身份复查

本步改动与真实能力：

- 生产代码仅修改 `internal/auth/identity.go`，增加 `Recheck(ctx)`；缺少可信身份时不查库，不读取凭证或接受外部用户/团队参数。
- `Authenticate` 与 `Recheck` 共用当前身份查询及校验，角色每次取自数据库；账号禁用优先于成员缺失，不把非法角色当成 Viewer 或正常权限不足。
- 身份查询共享 5 秒上限并继承父级剩余预算；查询前后检查取消与超时，丢弃依赖在预算耗尽后返回的结果。`Authenticate` 也补充 nil Context 的明确错误。
- 继续使用现有安全错误包装，保留 `errors.Is/As` 原因，不回显 Token、用户/团队 ID 或数据库诊断；任何失败均不返回部分身份。
- 返回值复制成员数据，不缓存身份、不修改原 Context。复查成功不等于具体操作获准；新角色仍须经过权限矩阵，资源仍须经过归属及模型访问限制。
- 未修改工具、Agent、HTTP、Store、配置、依赖或测试；`/auth/me` 的直接传参保持不变，业务门禁继续生效。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 已有全量测试 | 退出码 1，HTTP 测试包仍编译失败；其他 15 个有测试的包通过，1661 条测试 pass、197 条 Skip，包含子测试；另有 2 个包无测试。不能宣称全量通过。 |
| 已知 HTTP 编译阻断 | `authentication_boundaries_test.go:92`、`:93`、`:106` 仍引用已移除符号，`:98` 仍按旧签名传入请求对象；本步没有增加其他测试失败。 |
| 已有 auth 包 race | `go test -mod=readonly -race ./internal/auth -count=1 -timeout=5m`，退出码 0。 |
| 全量 vet | `go vet -mod=readonly ./...`，退出码 1，被上述 HTTP 测试未定义符号阻断。 |
| auth 包 vet | `go vet -mod=readonly ./internal/auth`，退出码 0。 |
| 全量生产构建 | `go build -mod=readonly ./...`，退出码 0。 |
| 格式及差异检查 | `gofmt -l cmd internal` 无输出，`git diff --check` 通过。 |

已有全量测试实际命令：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u PGVECTOR_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW -u DOCUMENT_MODEL_ACCESS_ALLOWLIST -u HTTP_ADDR GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -json -count=1 -timeout=15m
```

经许可在沙箱外执行 Go 检查，未开启真实外部验证；全量日志为 `/private/tmp/agent-v2-week4-stage2-step4-tests.jsonl`，不提交仓库。

第 20 步待补测试：

1. `Recheck` 缺少/无效可信身份、nil Context、nil 或未初始化服务、预先取消时拒绝且不查库；只使用可信用户/团队原值，外部字符串 Context 键不能切换身份。
2. 同一 Context 连续复查期间账号禁用/恢复、成员移除/恢复、角色升降级立即反映数据库结果；每次查询一次，不调用 TokenVerifier，不依赖旧快照角色。
3. 不存在、禁用、无成员、用户/团队不匹配、未知角色、Store 坏数据和查询故障的分类；禁用且无成员优先按账号失效处理；失败不返回部分身份。
4. 验签依赖返回非法用户/团队 ID 时在查库前拒绝；复用既有 `Authenticate` 生命周期、失败分类和复制语义回归，不改变 Token 过期边界。
5. 查询 Context 不超过 5 秒、不延长父级更短 deadline；依赖期间取消或超时后即使返回成功也丢弃；优先检查传入 deadline 并用确定性同步，避免靠长时间 sleep。
6. 新身份与 Store 返回的成员指针、旧 Context 快照相互独立；并发查询无服务内共享状态；错误格式化脱敏且原因分类可判断。
7. 后续工具实际接入时验证使用新身份授权，不能继续用旧角色，也不能在复查失败后执行工具或模型；该行为不能由当前已有认证测试通过来替代。

限制与停等：

- 新增复查专用测试按约定尚未实现；当前已有认证用例会经过共用查询逻辑，但不等于 `Recheck` 和工具动态权限已完整覆盖或验收。
- 全量测试及 vet 尚未通过；未运行全量 race、真实数据库、真实模型或业务进程验收，197 条 Skip 未算作通过。
- 未读取或修改本地 `.env`，未启动开发服务、执行迁移或认领，未提交或推送。
- 已完成 4/20 步的生产实现，剩余 16 步；下一步仅为“业务归属迁移”，不自动升级开发库。停等 Owner 确认。

### 第 5 步：业务归属迁移

本步改动与真实能力：

- 仅新增生产文件 `internal/store/migrations/0005_business_ownership.sql`；沿用嵌入文件自动发现、事务执行和校验和机制，不改旧迁移或迁移执行器。
- 为会话和 Run 增加 nullable `created_by`，没有默认值、数据回填或认领。`CHECK (created_by IS NOT NULL) NOT VALID` 保留历史 NULL 行，但新增或更新后的行必须有创建者。
- 会话创建者通过外键引用 `users`；新增 `(tenant_id, id, created_by)` 唯一约束供 Run 复合外键引用，防止 Run 与会话的团队或创建者不同。
- 保留 Run 原会话外键：历史 NULL 创建者不参与复合外键检查时，仍保证所属会话存在。消息和工具表不新增归属字段。
- 在同一迁移事务中将 `agent_runs_idempotency_unique` 改为 `(tenant_id, created_by, idempotency_key)`，保留约束名；不修改幂等键正文，历史认领后的冲突交给认领事务整体拒绝。
- 未修改 Store 查询或写入：旧代码尚不提供创建者，因此现在启动自动迁移会导致原业务写入不满足新约束；必须等待后续写入接入和受控验证，不在本步启动服务或升级开发库。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 首轮全量测试 | 退出码 1；多包因沙箱禁止 TCP/Unix socket 监听而失败，另有 HTTP 编译阻断及迁移数量断言失败。未将环境失败判为产品故障。 |
| 经许可重跑全量测试 | 退出码 1；14 个有测试的包通过，1660 条测试 pass、197 条 Skip，包含子测试；另有 2 个包无测试。失败仅为下述 HTTP 和 Store 两包，不能宣称全量通过。 |
| HTTP 编译阻断 | `authentication_boundaries_test.go:92`、`:93`、`:106` 引用已移除符号，`:98` 使用旧响应函数签名，延续此前已知问题。 |
| Store 数量断言 | `store_test.go:242` 的 `TestEmbeddedMigrationsAreUsable` 报告 `embedded migrations = 5, want 4`；旧断言待第 20 步调整，未删除或跳过。 |
| Store race | `go test -mod=readonly -race ./internal/store -count=1 -timeout=5m` 退出码 1，同一迁移数量断言失败，不能算作 race 验证通过。 |
| 全量 vet | `go vet -mod=readonly ./...` 退出码 1，被上述 HTTP 旧测试符号阻断。 |
| Store vet、全量生产构建 | `go vet -mod=readonly ./internal/store`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式及差异检查 | `gofmt -l cmd internal` 无输出，`git diff --check` 通过。 |

全量测试沿用第 4 步命令，关闭真实外部验证开关。首轮日志为 `/private/tmp/agent-v2-week4-stage2-step5-tests.jsonl`，经许可重跑日志为 `/private/tmp/agent-v2-week4-stage2-step5-tests-authorized.jsonl`，不提交仓库。

第 20 步待补测试与受控验证：

1. 更新嵌入迁移数量、版本和文件名断言；回归校验和保护及重复迁移无副作用。
2. 用隔离数据库从 v4 升级，验证历史 NULL 保留，正文、时间、顺序、终态、引用快照和子表数据不变；不将未认领历史数据计为已授权资源。
3. 新增或更新后仍无创建者的会话/Run 被拒绝；合法创建者写入成功，不存在用户或空字符串创建者被拒绝。
4. Run 与会话跨团队或跨创建者的组合被复合外键拒绝；历史 NULL Run 仍受原会话外键保护，不能关联不存在的会话。
5. 同团队同用户同键跨会话冲突，不同用户同键成功；历史认领与已有本人 Run 冲突时整笔认领回滚。
6. 注入迁移失败，确认新增列、约束替换及版本记录整体回滚；验证并发迁移、重复运行和约束状态。
7. 后续 Store 接入后补齐带创建者的既有集成用例，验证资源查询不暴露 NULL/他人归属；本步 SQL 文件不能替代业务层授权。

限制与停等：

- SQL 尚未在真实 PostgreSQL 执行；普通测试、编译及 vet 不证明迁移语法或数据库约束效果，197 条 Skip 不算作通过。
- 按约定未新增或调整测试；未运行全量 race、真实模型或业务服务验收。
- 未读取或修改本地 `.env`，未执行数据库迁移、历史认领、提交或推送。
- 已完成 5/20 步的生产实现，剩余 15 步；下一步仅为“认领 Store 事务”。停等 Owner 确认。

### 第 6 步：认领 Store 事务

本步改动与真实能力：

- 新增 `internal/store/conversation_claim.go`，实现 `ClaimLocalConversations(ctx)`；不接受目标用户/团队参数，不自动初始化或迁移。
- READ COMMITTED 事务先以 SHARE ROW EXCLUSIVE 模式锁定会话和 Run 表，再锁定 local 团队及 Owner 用户记录；检查与写入共用 Store 操作预算，并发认领串行执行。
- 按认领后的归属检查 local Run：NULL 只允许变为初始 Owner，不能将他人的会话或 Run 改给 Owner 来消除不一致；其他用户已经一致的归属保持原样。
- 先更新 NULL 创建者会话，再更新 NULL 创建者 Run，只改 `created_by`，不改正文、时间、顺序、状态、引用或其他团队数据；消息与工具记录不直接修改。
- 用户级幂等唯一约束失败单独分类并回滚全部更改；返回值只包含确定提交后的数量，重复执行返回零。提交前取消与提交后结果未知分开处理，不自动重试。
- 错误包装保留 `errors.Is/As` 的内部原因，常规格式化脱敏；回滚使用独立 5 秒预算，回滚失败保留错误且不返回成功数量。
- 未修改既有生产文件或测试，未接入认领命令和业务入口。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 已有全量测试 | 经许可在沙箱外执行，退出码 1；14 个有测试的包通过，1660 条测试 pass、197 条 Skip，包含子测试，另有 2 个包无测试。不能宣称全量通过。 |
| 已知失败 | HTTP 测试 `authentication_boundaries_test.go:92`、`:93`、`:106` 引用已移除符号，`:98` 使用旧响应签名；Store 的 `store_test.go:242` 仍断言迁移数量为 4，实际为 5。本步未出现其他回归失败。 |
| Store race | `go test -mod=readonly -race ./internal/store -count=1 -timeout=5m` 退出码 1，同一迁移数量断言失败，不能算作通过。 |
| 全量 vet | `go vet -mod=readonly ./...` 退出码 1，被 HTTP 旧测试符号阻断。 |
| Store vet、全量生产构建 | `go vet -mod=readonly ./internal/store`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式及差异检查 | `gofmt -l cmd internal` 无输出，`git diff --check` 通过。 |

上述构建、vet 和 Store race 首次在沙箱内被 Go 缓存目录权限阻断，随后经许可在沙箱外重跑；表中为重跑结果，不把权限错误当作产品失败。全量测试沿用第 4 步命令并关闭真实外部验证开关，日志为 `/private/tmp/agent-v2-week4-stage2-step6-tests.jsonl`。

第 20 步待补测试：

1. nil/取消 Context、未初始化 Store、缺少 local、非法 Owner ID、缺少 Owner 用户；任何失败不返回成功数量，不创建身份记录。
2. 历史会话与全部 Run 原子认领，包括无 Run 会话及 running/各终态 Run；正文、时间、顺序、状态、引用快照和子表记录逐字段保持。
3. 重复执行返回零；已属 Owner、已属他人的一致记录不重分配；其他团队的 NULL 记录不处理。
4. NULL Run 挂在他人会话、非 NULL 归属互相矛盾、缺失父会话等异常整体拒绝；损坏数据仅在隔离测试中构造，不修改真实库约束。
5. 与 Owner 已有 Run 的幂等键冲突、历史待认领记录之间冲突，确认会话更新也回滚；其他用户同键不冲突。
6. 并发认领只累计认领一次，业务写入不能穿过检查/更新窗口；锁等待超时、查询/更新失败和回滚故障分别验证。
7. 提交前取消不调用 Commit；明确回滚、普通服务器拒绝、连接故障、40003、FATAL、提交时超时分类正确；结果未知不自动重试、不返回成功数量。
8. 错误格式化不泄露用户标识、幂等键或 PostgreSQL Detail，同时 `errors.Is/As` 可识别内部原因；Owner 角色变化、禁用或成员移除不改变固定认领对象，也不恢复其权限。

限制与停等：

- 新增逻辑尚无专项测试或真实数据库验证，已有回归通过部分不等于认领事务已验收；197 条 Skip 不算通过。
- 表锁用于低频维护，会暂时阻塞会话和 Run 表的写入（包括其他团队），锁等待受操作预算约束；不是在线高吞吐数据迁移方案。
- 未运行全量 race、真实模型或业务服务；未读取或修改本地 `.env`，未执行迁移/认领，未提交或推送。
- 已完成 6/20 步的生产实现，剩余 14 步；下一步仅为“认领维护命令”。停等 Owner 确认。

### 第 7 步：认领维护命令

本步改动与真实能力：

- 生产代码仅修改 `cmd/auth-admin/main.go`，在帮助、解析和执行分支中接入 `claim-local-conversations`，直接调用 `Store.ClaimLocalConversations(ctx)`。
- 不注册用户/团队/创建者参数；不读取维护密码、不生成用户 ID、不自动迁移、初始化或重试，复用既有配置和整命令数据库超时预算。
- 成功仅返回状态及会话/Run 计数；使用可选指针字段保留认领的零数量，其他命令不增加输出字段。失败不打印成功结果，提交成功但输出失败的原提示保留。
- 显式增加认领归属冲突、幂等冲突、提交未知及身份坏数据的安全分类；原始数据库错误、标识和幂等键不会写入 CLI 诊断。
- 未改 Store、HTTP、数据库结构或测试；实际数据库认领仍需另外确认。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 已有全量测试 | 退出码 1；14 个有测试的包通过，1660 条测试 pass、197 条 Skip，含子测试，另有 2 个包无测试；不能宣称全量通过。 |
| 已知失败 | HTTP `authentication_boundaries_test.go:92`、`:93`、`:106` 引用已移除符号，`:98` 使用旧响应签名；Store `store_test.go:242` 仍断言 4 个迁移，实际为 5。本步无其他回归失败。 |
| auth-admin race | `go test -mod=readonly -race ./cmd/auth-admin -count=1 -timeout=5m`，退出码 0；只证明已有离线用例，真实数据库用例未开启。 |
| auth-admin vet | `go vet -mod=readonly ./cmd/auth-admin`，退出码 0。 |
| 全量 vet | `go vet -mod=readonly ./...`，退出码 1，被上述 HTTP 测试符号阻断。 |
| 生产构建 | `go build -mod=readonly ./...` 和临时 auth-admin 二进制构建均退出码 0。 |
| CLI 帮助探针 | `claim-local-conversations -help` 退出码 0，显示新命令及认领用途。 |
| CLI 非法参数探针 | 分别传入 `-user-id`、`-tenant-id`、`-created-by` 的合成值，以及额外位置参数，四次均退出码 1，只输出固定错误，不回显合成值。 |
| 格式及差异检查 | `gofmt -l cmd internal` 无输出，`git diff --check` 通过。 |

Go 检查经许可在沙箱外使用缓存与 Fake 服务端口；全量测试沿用第 4 步命令并关闭真实外部验证开关，日志为 `/private/tmp/agent-v2-week4-stage2-step7-tests.jsonl`。临时命令位于 `/private/tmp/agent-v2-week4-stage2-step7-auth-admin`，仅运行帮助和非法参数路径，未执行合法认领、未读取项目 `.env` 或连接真实数据库。

第 20 步待补测试：

1. 新命令合法解析、帮助、未知/重复/目标参数及位置参数拒绝；错误不包含参数值，在配置和数据库访问前结束。
2. 残留 `AUTH_ADMIN_PASSWORD` 不影响认领；不生成账号、哈希或身份记录，不执行自动迁移或自动初始化。
3. 隔离数据库验证首次认领数量、重复认领零数量，JSON 严格只包含状态及两个计数，旧命令 JSON 保持原契约。
4. 未初始化、缺失用户、坏身份、归属矛盾、幂等冲突分别安全分类，退出码 1 且无成功输出；数据回滚和跨团队保护承接第 6 步验证。
5. 提交未知与取消/超时同时出现时优先提示核对；短写/断管保留“已提交但输出失败”语义，不能自动重试或暴露原始错误。
6. 取消和整命令预算涵盖连接与 Store 调用；真实 CLI 联合验收在隔离库执行，不以帮助探针替代成功认领验收。

限制与停等：

- 新命令专项单测及真实数据库联合验收尚未执行，197 条 Skip 不算通过；全量测试及 vet 仍有已知阻断，未运行全量 race。
- 未修改本地 `.env`，未迁移或认领开发库，未启动服务、提交或推送。
- 已完成 7/20 步的生产实现，剩余 13 步；下一步仅为“会话及消息写入”。停等 Owner 确认。

### 第 8 步：会话及消息写入

本步改动与真实能力：

- 修改 `internal/store/conversations.go`：`CreateConversationParams` 与 `AppendMessageParams` 增加必填 `UserID`；按原值校验，不修剪、不提供默认身份。
- `CreateConversation` 写入 `created_by`，由数据库外键与 NOT VALID 检查保证新行必须有创建者；创建者不从标题、请求体或参数名推断。
- `appendMessageTx` 在原有「更新父行、加行锁、分配 sequence」的 SQL 上增加 `created_by = 当前用户` 条件；会话不存在、跨团队或不属于该用户统一返回 `ErrConversationNotFound`，不泄露存在性。
- 保留原序号分配、并发行锁语义和消息插入逻辑；消息与工具记录继续通过父资源继承归属，不新增用户字段。
- 未修改 HTTP Handler、Agent、工具、查询接口或测试；`StartRun`/`FinishRun` 调用 `appendMessageTx` 时尚未传 `UserID`，属于第 10、12 步范围，当前会安全失败而不是写入无归属记录。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| auth/config/auth-admin 已有测试 | 全部通过。 |
| Store 已有普通测试 | 退出码 1；`TestConversationWritesHonorCanceledContext` 因测试参数缺少新增的 `UserID`，在 Context 检查前被判为非法输入；`TestEmbeddedMigrationsAreUsable` 仍断言 4 个迁移。两者均属第 20 步待调整范围。 |
| HTTP 包 | 仍被第一阶段旧测试的已移除符号阻断，与第 3～7 步相同，本步未新增失败。 |
| 真实数据库 | 未运行：0005 尚未应用到开发库，本步不执行迁移或认领。 |

限制与停等：

- 未新增或调整测试；业务 Handler 尚未接入可信身份，运行时会因空 `UserID` 安全拒绝写入，不代表完整业务链路可验收。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 8/20 步的生产实现，剩余 12 步；下一步仅为“会话及消息查询”。停等 Owner 确认。

### 第 9 步：会话及消息查询

本步改动与真实能力：

- 修改 `internal/store/conversation_queries.go`：`GetConversation` 增加必填 `UserID` 并在 SQL 中加入 `created_by = 当前用户`；不属于该用户的会话与不存在统一返回 `ErrConversationNotFound`。
- `ListMessagesParams` 增加必填 `UserID`；列表在读取消息前先用 `requireOwnedConversation` 做团队 + 创建者存在性检查，保持「会话不存在」与「有权限但消息为空」的区分。
- 保留原分页语义：`sequence > after_sequence` 升序、读取 `limit+1` 判定 `has_more`、空页保留原游标；未向响应增加内部权限字段。
- Run 列表仍使用旧的团队级 `requireConversation`，留待第 11 步切换到所有者级检查；本步不提前修改 Run 查询。
- 未修改 HTTP Handler、Agent、工具或测试；Handler 仍通过旧接口调用，业务入口继续受门禁保护。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| Store 测试 | 编译失败：`conversation_queries_integration_test.go` 仍按旧签名调用 `GetConversation`/`ListMessages`，按计划留第 20 步调整；本步未新增运行期失败。 |
| 其他已有测试 | auth/config/auth-admin 仍通过；HTTP 包继续被第一阶段旧测试符号阻断。 |
| 真实数据库 | 未运行：0005 尚未应用到开发库。 |

限制与停等：

- 未新增或调整测试；查询归属尚无真实数据库验证，不能宣称私有查询已验收。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 9/20 步的生产实现，剩余 11 步；下一步仅为“StartRun 与用户级幂等”。停等 Owner 确认。

### 第 10 步：StartRun 与用户级幂等

本步改动与真实能力：

- 修改 `internal/store/runs.go`：`StartRunParams` 增加必填 `UserID`，按原值校验，不修剪、不默认。
- 会话锁从团队级改为「团队 + 创建者」：`select ... where tenant_id=$1 and id=$2 and created_by=$3 for update`；未认领（NULL 归属）或他人的会话与不存在统一返回 `ErrConversationNotFound`。
- `findRunByKey` 与冲突回滚后的重查都改为 `(tenant_id, created_by, idempotency_key)` 精确匹配；正常查重与失败重查使用同一用户范围，他人的 Run 不能成为重放来源。
- 新写入的 `agent_runs` 带 `created_by`，与 0005 的复合外键一起保证 Run 与会话归属一致；`appendMessageTx` 收到本次可信用户，继续使用「团队 + 创建者」的父行检查。
- 保留原有事务顺序、行锁、消息序号与冲突分类；同用户跨自己的会话复用键仍返回 `ErrIdempotencyConflict`，不同用户同键互不影响。
- 未修改 `FinishRun`（第 12 步补用户），因此它当前追加 assistant 消息会因缺少用户而安全失败；HTTP Handler 尚未接入身份，业务入口继续受门禁保护。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| Store 测试 | 仍因第 9 步遗留的旧 `GetConversation` 签名无法编译，按计划留第 20 步；本步未新增编译错误。 |
| 其他已有测试 | auth/config/auth-admin 通过；HTTP 包继续被第一阶段旧测试符号阻断。 |
| 真实数据库 | 未运行：0005 尚未应用到开发库，未执行迁移或认领。 |

限制与停等：

- 未新增或调整测试；用户级幂等与私有归属尚无真实数据库验证，不能宣称已验收。
- `FinishRun`、Run 查询与重放在第 11、12 步继续接入用户范围；当前不可用属于预期的中间状态。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 10/20 步的生产实现，剩余 10 步；下一步仅为“Run 查询与重放”。停等 Owner 确认。

### 第 11 步：Run 查询与重放

本步改动与真实能力：

- 修改 `internal/store/run_queries.go`：`ListRunsParams` 增加必填 `UserID`；列表先用 `requireOwnedConversation` 校验会话归属，查询本身再带 `created_by` 条件，他人的会话或 Run 均不可见。
- 修改 `internal/store/runs.go`：`GetRunResult` 增加必填 `UserID`，主查询按 `(tenant_id, id, created_by)` 定位 Run；不存在、跨团队、非本人统一返回 `ErrRunNotFound`，不能通过 Run ID 绕过会话归属。
- 工具记录只在 Run 归属校验通过且状态为 succeeded 后加载，继续按 `sequence` 升序返回；历史回答、工具参数/输出、token 与文档引用快照均按原值读取，不重新执行模型或检索。
- 保留列表排序 `created_at DESC, id DESC`、limit 上界与「资源不可访问 / 空列表」的区分。
- 未修改 HTTP Handler、Agent、工具或测试；Handler 仍通过旧接口调用，业务入口继续受门禁保护。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| Store 测试 | 仍因第 9 步遗留的 `GetConversation` 旧签名无法编译；本步未新增编译错误。 |
| 其他已有测试 | auth/config/auth-admin 通过；HTTP 包继续被第一阶段旧测试符号阻断。 |
| 真实数据库 | 未运行：0005 尚未应用到开发库。 |

限制与停等：

- 未新增或调整测试；Run 私有查询与重放尚无真实数据库验证，不能宣称已验收。
- `FinishRun` 尚未传用户（第 12 步），当前收尾会安全失败；这属于预期的中间状态。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 11/20 步的生产实现，剩余 9 步；下一步仅为“Run 终态收尾”。停等 Owner 确认。

### 第 12 步：Run 终态收尾

本步改动与真实能力：

- 修改 `internal/store/run_completion.go`：`FinishRunParams` 与 `FailRunParams` 增加必填 `UserID`，按原值校验。
- `lockRunningRun` 改为 `(tenant_id, id, created_by)` 定位并锁定 Run；不属于该用户的 Run 与不存在统一返回 `ErrRunNotFound`，不泄露存在性。
- 成功收尾的 `appendMessageTx` 传递同一用户，assistant 消息写入继续经过「团队 + 创建者」会话检查；状态更新增加 `created_by` 条件作为第二道归属保护。
- 失败收尾的状态更新同样增加 `created_by` 条件；只验证资源归属，不要求当前角色或成员关系，避免权限复查失败后遗留 running。
- 收尾统一采用「Run 行锁 -> 会话锁」顺序，与 StartRun 的「会话锁 -> 新 Run 插入」不形成交叉等待；保留 `status='running'` 条件与 `ErrRunNotRunning` 终态保护。
- 未修改 HTTP 编排、Agent、工具或测试；Handler 尚未传用户，当前收尾会安全失败，属于第 18 步前的预期状态。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| Store 测试 | 仍因第 9、11 步遗留的旧签名无法编译，按计划留第 20 步；本步未新增编译错误。 |
| 其他已有测试 | auth/config/auth-admin 通过；HTTP 包继续被第一阶段旧测试符号阻断。 |
| 真实数据库 | 未运行：0005 尚未应用到开发库。 |

限制与停等：

- 未新增或调整测试；收尾的归属与并发保护尚无真实数据库验证，不能宣称已验收。
- HTTP 编排仍在第 18 步接入可信身份；当前 FinishRun/FailRun 因空用户安全失败，不写入无归属终态。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 12/20 步的生产实现，剩余 8 步；下一步仅为“模型专用受限文档检索”。停等 Owner 确认。

### 第 13 步：模型专用受限文档检索

本步改动与真实能力：

- 修改 `internal/store/document_search.go`：新增 `DocumentVersionRef`、`SearchModelChunksParams` 与 `SearchModelDocumentChunks`。
  - SQL 在 `where` 中用 `unnest(文档 ID 数组, 版本 ID 数组)` 精确过滤批准版本，过滤发生在距离排序和 `limit` 之前；不会先取候选再由 Go 丢弃。
  - 仍要求当前生效版本与模型身份兼容；空白名单返回输入错误，有批准但无合规候选时返回空结果，不退旧版本、其他团队或未批准内容。
  - 与本地检索共用输入校验与命中行校验（有限距离、非部分结果），原有 `SearchDocumentChunks` 行为不变。
- 修改 `internal/document/search.go`：
  - `Searcher` 增加只读白名单字段；新增 `NewSearcherWithModelAccess`，原 `NewSearcher` 保持本地检索语义。
  - 新增 `SearchForModel`：先做许可检查（无批准返回 `ErrModelAccessNotApproved`，且不发起 Embedding 或 SQL），再走模型专用检索；`Search` 继续走本地授权路径，不受白名单限制。
  - 本地与模型路径共用输入校验、向量化与错误包装；Embedding、数据库与许可失败保持独立分类。
- 未修改 Agent、工具、HTTP、CLI 或测试；模型专用路径尚无调用方，生产装配留第 15、19 步。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| `internal/document` 已有测试 | 通过；原有本地检索路径行为未变。 |
| Store 测试 | 仍因第 9、11 步遗留的旧签名无法编译，按计划留第 20 步；本步未新增编译错误。 |
| 真实数据库 | 未运行：0005 尚未应用到开发库；模型专用 SQL 尚未执行。 |

限制与停等：

- 未新增或调整测试；白名单 SQL 过滤、无批准拒绝与范围内无召回尚无真实数据库验证。
- 尚未接入工具与 Agent（第 14、15 步），业务链路仍不能使用模型专用检索。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 13/20 步的生产实现，剩余 7 步；下一步仅为“工具执行授权”。停等 Owner 确认。

### 第 14 步：工具执行授权

本步改动与真实能力：

- 修改 `internal/tool/executor.go`：
  - 新增 `IdentityRechecker` 接口，`Executor` 注入身份复查依赖；`NewExecutor(searcher, identity)` 为必填参数，不再有匿名或 local 兜底。
  - 每次 `Invoke` 先确认工具名合法，再调用 `Recheck` 重新查询当前账号、成员和角色；随后用新身份 `WithIdentity` + `Authorize` 判断本次操作权限，然后才执行工具（时间工具同样复查）。
  - 时间工具使用“执行 Agent”权限，文档检索使用“检索文档”权限；缺少复查依赖时返回 `ErrUnauthenticated`（失败关闭）。
- 修改 `internal/tool/search.go`：
  - 删除固定 `searchTenant = "local"`；团队只来自本次复查的可信身份，模型参数不能提供。
  - 检索改走 `Searcher.SearchForModel`，要求当前团队存在批准的版本白名单；未批准返回许可不足，不回退本地检索。
- 生产装配：`cmd/server` 的 `buildAgent`（当前启动不调用）与 `cmd/agent-smoke` 暂时显式传 nil，工具默认拒绝；Agent 链路的身份注入留第 15 步，CLI 装配留第 16 步。
- 未修改 Agent、HTTP、Store 或测试。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| `internal/document`、auth、config、auth-admin 已有测试 | 通过。 |
| `internal/tool`、`internal/agent` 测试 | 编译失败：旧测试仍按单参数调用 `NewExecutor`；按计划留第 20 步统一调整。 |
| Store 测试 | 仍因第 9、11 步旧签名无法编译。 |
| 真实数据库/模型 | 未运行。 |

限制与停等：

- 工具身份复查尚无专项测试；Agent 也尚未把可信身份放入工具调用的 Context（第 15 步），当前工具会按预期拒绝执行。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 14/20 步的生产实现，剩余 6 步；下一步仅为“Agent 两条链与 smoke”。停等 Owner 确认。

### 第 15 步：Agent 两条链与 smoke

本步改动与真实能力：

- 修改 `internal/agent/chain.go`：`Run` 在问题非空后、首次模型调用前执行 `authorizeRun`，从调用方 Context 读取可信身份并检查「执行 Agent」权限；缺失身份返回 `auth.ErrUnauthenticated`，角色不足返回 `auth.ErrPermissionDenied`。
- 修改 `internal/agent/document_chain.go`：`RunDocuments` 同样在首次模型调用前授权；文档检索工具仍由 Executor 复查「检索文档」权限并检查版本外发白名单。
- 修改 `cmd/agent-smoke/main.go`：从进程环境读取 `AGENT_ACCESS_TOKEN`（空值在配置和数据库访问前拒绝）；加载 JWT 配置、打开 Store、验签并查询当前身份，`WithIdentity` 后显式检查「执行 Agent」权限；把 `IdentityService` 注入工具执行器，Tool 执行前会再次复查；不自动迁移数据库，不打印 Token。
- Agent 的工具循环沿用调用方 Context，工具因此能拿到可信身份做复查；不新增模型接口或测试注入入口。
- 未修改 HTTP Handler、Store 或测试；业务 HTTP 仍未接入身份（第 18 步）。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建（含 `cmd/agent-smoke` 二进制） | 通过。 |
| smoke 无 Token 探针 | `AGENT_ACCESS_TOKEN is required`，退出码 1，未读配置或连接数据库。 |
| `internal/document`、auth、config、auth-admin 测试 | 通过。 |
| `internal/agent`、`internal/tool` 测试 | 编译失败：旧测试仍按单参数调用 `NewExecutor`，且未提供身份 Context；按计划留第 20 步调整。 |
| Store 测试 | 仍因第 9、11 步旧签名无法编译。 |
| 真实数据库/模型 | 未运行；smoke 成功路径需要 Token、数据库与模型配置。 |

限制与停等：

- 两条链的授权、工具复查与 smoke 成功路径尚无专项测试；当前 Agent/工具测试编译失败属于已记录的中间状态。
- HTTP 业务入口仍受门禁保护，未在请求层注入身份（第 17、18 步）。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 15/20 步的生产实现，剩余 5 步；下一步仅为“文档 CLI 身份接入”。停等 Owner 确认。

### 第 16 步：文档 CLI 身份接入

本步改动与真实能力：

- 修改 `cmd/docs-search/main.go`：从进程环境读取 `AGENT_ACCESS_TOKEN`，空值在配置、数据库与 Embedding 之前拒绝；加载 JWT 配置、打开 Store、验签并查询当前身份，`WithIdentity` 后检查「检索文档」权限；团队取自身份，删除硬编码 `local`。
- 修改 `cmd/docs-import/main.go`：同样接入进程 Token 与当前身份，检查「导入文档」权限；团队取自身份；**删除自动迁移**，数据库结构由服务启动或既有流程准备。
- 两个命令都保持原参数解析、帮助、输出结构与错误分类；Token 不接受命令行参数、不从 `.env` 补齐、不打印；`-help` 与非法参数仍在配置和数据库访问前结束。
- 未修改 Agent、HTTP、Store 或测试。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建（含两个 CLI 二进制） | 通过。 |
| `docs-search` 无 Token | `AGENT_ACCESS_TOKEN is required`，退出码 1，未读配置或连接数据库。 |
| `docs-search -help` | 正常输出用法，退出码 0，不需要 Token。 |
| `docs-import` 无 Token | `AGENT_ACCESS_TOKEN is required`，退出码 1。 |
| `cmd/docs-import` 已有测试 | 通过。 |
| `cmd/docs-search` 已有测试 | `TestTotalBudgetIncludesDatabaseOpen` 失败：用例未注入 Token，命令在打开数据库前按新契约拒绝；按计划留第 20 步调整。 |
| Store、Agent、工具测试 | 仍因前序旧签名与构造函数变更无法编译。 |
| 真实数据库/模型/Token | 未运行。 |

限制与停等：

- CLI 身份接入尚无专项测试；成功路径需要真实 Token、数据库与 Embedding 配置，本步只验证了拒绝路径。
- `docs-import` 不再自动迁移，开发库结构准备顺序需在运行说明中体现（第 19 步）。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 16/20 步的生产实现，剩余 4 步；下一步仅为“HTTP 公共认证流程”。停等 Owner 确认。

### 第 17 步：HTTP 公共认证流程

本步改动与真实能力：

- 修改 `internal/httpapi/authorization_gate.go`：已注册业务路径不再直接返回 503，而是先执行
  1. 方法检查（按路由给出 `Allow`）；
  2. 生成唯一 request ID 与结束日志状态；
  3. 解析严格的 `Authorization: Bearer`（复用既有 `bearerToken`：拒绝重复头、非法字符和非 Bearer）；
  4. 使用父请求 Context 调用 `IdentityService.Authenticate`（内部最多 5 秒，不重置整请求预算）；
  5. `WithIdentity` 后按路由调用 `auth.Authorize`。
- 通过认证与角色检查后，仍返回 `503 AUTHORIZATION_NOT_READY`；业务 Handler 装配留第 19 步，身份传递留第 18 步。
- 修改 `internal/httpapi/login.go`：`writeAuthenticationError` 增加 `auth.ErrPermissionDenied` → `403 PERMISSION_DENIED`；`ErrUnauthenticated` 继续 401 并带 `WWW-Authenticate: Bearer`，`ErrTenantAccessDenied` 继续 403。
- 认证失败的早返回不读取 body，显式关闭未消费连接；每个请求仍只有一条结束日志。
- 未修改业务 Handler、Store、Agent 或测试。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| 临时门禁探针（已删除） | 无 Token → 401；非法 Token → 401；Viewer 读 → 503 门禁；Viewer 创建 → 403；Developer 创建 → 503；PUT 读路径 → 405 + `Allow: GET`；`/health` → 200；每个请求一条 `business authorization` 日志。 |
| 既有 HTTP 测试 | 仍因第一阶段旧符号无法编译，按计划留第 20 步。 |
| Store、Agent、工具测试 | 仍因前序变更无法编译。 |
| 真实数据库/模型 | 未运行。 |

限制与停等：

- 业务 Handler 尚未接收可信身份，也尚未从生产装配恢复，因此即使认证通过仍返回 503；这不是业务可用。
- 认证前置尚无正式单测；临时探针只覆盖 Fake 身份与拒绝路径，真实 JWT/数据库登录留第 20 步。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 17/20 步的生产实现，剩余 3 步；下一步仅为“业务 Handler 身份传递”。停等 Owner 确认。

### 第 18 步：业务 Handler 身份传递

本步改动与真实能力：

- 修改 `internal/httpapi/request.go`：新增 `requestScope.requireIdentity`，只从请求 Context 读取可信身份；缺失时统一按未认证写 401，不解析 Token、不回退 local。
- 修改 `internal/httpapi/conversations.go`：删除 `localTenantID`；创建会话与追加消息使用身份里的团队和用户，`created_by` 随写入绑定；缺失身份在读取 body 前拒绝。
- 修改 `internal/httpapi/queries.go`：会话详情、消息列表、Run 列表、Run 详情全部使用身份里的团队和用户；接口签名改为 `GetConversation(ctx, tenant, user, id)`、`GetRunResult(ctx, tenant, user, id)`；查询错误分类补充 401/403。
- 修改 `internal/httpapi/runs.go`：StartRun、FinishRun、FailRun 与重放读取全部传递身份；`serveRunReplay`、`finishFailedRun`、`persistFailedRun` 显式接收身份，不再依赖固定租户。
- 修改 `internal/httpapi/agent.go`：`POST /agent` 在读取 body 前要求身份；`classifyAgentFailure` 增加身份/成员/角色/文档外发许可的稳定 401/403 分类，工具与 Agent 的包装错误仍可 `errors.Is` 识别。
- `persistenceStore` 接口同步为新的 Store 方法签名；未修改 Store、Agent、工具或测试。
- 生产门禁仍返回 503，业务 Handler 未接入生产分发；装配与无模型能力恢复留第 19 步。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| `grep localTenantID`（非测试） | 无残留。 |
| HTTP 业务 Handler 运行验证 | 未执行：`internal/httpapi` 测试包仍被第一阶段旧符号阻断，无法在不修改测试的情况下运行；按计划留第 20 步。 |
| Store、Agent、工具测试 | 仍因前序签名变更无法编译。 |
| 真实数据库/模型 | 未运行。 |

限制与停等：

- Handler 的身份传递尚无正式测试或运行探针；生产分发要等第 19 步装配 Store/Agent 后才能验证。
- 旧业务组件测试仍按无身份方式构造，第 20 步需要注入身份 Context 或 Fake 身份。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 18/20 步的生产实现，剩余 2 步；下一步仅为“生产装配与运行说明”。停等 Owner 确认。

### 第 19 步：生产装配与运行说明

本步改动与真实能力：

- 修改 `internal/httpapi/authorization_gate.go`：认证与角色检查通过后不再固定 503，而是把同一个 `requestScope` 交给业务分发；没有认证依赖的独立门禁组件仍保持 503，不会空指针或绕过。
- 新增 `internal/httpapi/business_dispatch.go`：按路由分发到 Agent、会话、消息、Run 的已认证处理函数；JSON POST 复用门禁 scope 补做 Content-Type 与整请求预算，GET 查询补做空 body 检查，不重复生成 request ID、不重复写结束日志。
- 修改 `internal/httpapi/request.go`：`prepareAuthenticatedJSON` 从已认证 Context 派生预算，保留身份；`prepareAuthenticatedQuery` 保持查询不读 body 的既有约束。
- 重构 Handler：`serveX` 负责组件路径的 scope 创建，`handleX` 接收已认证 scope；删除无认证的 `NewHandler` 构造路径，`NewAuthenticationHandler` 现在必须装配认证服务、业务 Store、可选 Agent 与 HandlerConfig。
- 修改 `cmd/server/main.go`：启动顺序保持迁移 → 登录/身份服务 → 构建 Agent（未配置 Key 时为 nil）→ 装配业务 Handler；检索器改用 `NewSearcherWithModelAccess`，工具注入身份复查服务；持久化预算取 `DOCUMENT_SEARCH_TIMEOUT`，执行预算取 `AGENT_REQUEST_TIMEOUT`。
- 更新 `README.md` 与 `.env.example`：说明 0005 迁移由服务启动应用、历史认领命令、白名单作用范围、CLI 的 `AGENT_ACCESS_TOKEN` 来源，以及业务路径的 401/403/415/503 契约。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建 | `go build -mod=readonly ./...` 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| 临时端到端探针（Fake Store/Identity，已删除） | 无 Token → 401；Viewer 读不存在会话 → 404；Viewer 创建 → 403；Developer 创建 → 201；Developer 调用 `/agent` 且无模型 → 503 MODEL_NOT_CONFIGURED；Viewer 消息列表 → 404。每次请求一条日志。 |
| 正式 HTTP/Store/Agent/工具测试 | 仍因前序签名与构造器变更无法编译，按计划第 20 步统一补齐。 |
| 真实数据库/Token/模型 | 未运行；0005 未应用到开发库，未执行认领。 |

限制与停等：

- 生产装配尚无真实 JWT、真实 PostgreSQL、真实模型进程验收；Fake 探针只证明分发、认证与错误分类，不证明真实外部依赖。
- `NewHandler` 已删除，旧组件测试需要迁移到认证构造器并注入身份 Context；这是第 20 步的主要测试工作。
- README 的组件示例来自历史回归；第 20 步补测后需再核对示例与真实行为是否完全一致。
- 未运行全量 race、真实 PostgreSQL、真实模型或业务进程验收；已有 Skip 不计为通过。
- 未读取或修改本地 `.env`，未迁移或认领数据库，未提交或推送。
- 已完成 19/20 步的生产实现，剩余最后一步；下一步仅为“补齐测试、真实验收与审查”。停等 Owner 确认。

### 第 20 步：补齐测试、真实验收与审查

本步改动与真实能力：

- 新增测试：
  - `internal/auth/context_test.go`、`authorization_test.go`：身份 Context 的 nil/取消/非法 ID、回读校验、角色矩阵、缺身份与未知角色拒绝。
  - `internal/config/document_model_access_test.go`：白名单加载、团队隔离、只读副本、脱敏输出，以及非法 JSON、未知字段、重复、空字段、版本格式错误。
  - `internal/tool/tool_test.go`：Viewer 调时间工具被拒、复查依赖错误分类、缺少复查依赖默认拒绝。
  - `internal/httpapi/business_authorization_test.go`：真实认证 Handler 下 401/403/201/503 与每请求唯一 request ID/一条日志、日志不含 Token。
- 调整既有测试到新契约：Store/HTTP/Agent/工具/CLI 全部使用可信身份、用户级归属、模型外发白名单与 `NewExecutor(searcher, rechecker)`；`docs-import` 测试改为“服务/夹具迁移、CLI 不迁移”；认证/门禁进程测试改为 401/403/405 与业务认证日志。
- 修复适配过程中暴露的实现细节：认证 scope 预算从已认证 Context 派生（保留身份）、工具超时检查使用本次执行 Context、Agent 入口取消优先于身份检查。
- 未修改生产语义；未迁移开发库、未认领真实历史、未调用真实模型（按 §1.2 需另行确认）。

本步实际验证：

| 检查 | 实际结果 |
| --- | --- |
| `go build -mod=readonly ./...` | 通过。 |
| `go vet -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出、通过。 |
| 全量普通测试（无 `DATABASE_TEST_URL`） | 全部通过；外部集成用例按门控 Skip。 |
| 全量普通测试（本机 PostgreSQL 17.12，隔离 schema） | 全部通过，含 `cmd/server` 真实进程、`docs-import`/`docs-search` 子进程、HTTP 文档、Store 迁移/归属与工具检索。 |
| 全量 `go test -race`（同上环境） | 全部通过。 |
| 真实对话模型 | 未执行：本机未提供 `LLM_API_KEY`；Fake 通过不代表真实模型质量。 |

限制与停等：

- 开发库 `agent_v2` 未迁移 0005、未执行 `claim-local-conversations`；历史归属认领命令缺少专项 Store 事务测试，当前由迁移/边界测试间接覆盖，需在真实验收时另行确认。
- `internal/httpapi.Handler.testIdentity` 是仅测试构造设置的私有字段，生产构造器不赋值；审查时需确认没有生产路径可触发该回退（当前只有同包测试设置）。
- 未调用真实对话模型，也未做公网/多版本 PostgreSQL 验收；未提交或推送。
- 首次实现曾报告 20/20 步完成；总体审查未通过，该完成声明撤回。Owner 随后授权统一修复，仍需补测及重新验证。

### 总体审查修复结果（2026-12-09）

当前为第四周第二阶段。Owner 授权的四类问题已修复并完成回归，等待确认；未自动提交、推送或进入下一阶段。第四周研发只读工具及整周验收仍待后续阶段，不计入本次成果。

#### 改动与行为

- `internal/store/{conversations,conversation_queries,runs,run_queries,run_completion}.go`：可信团队 ID 保留原值，以 `validIdentityID` 校验，不再将 `" team "` 修剪后访问 `"team"` 的记录。用户归属及用户级幂等继续同时约束读写和收尾。
- `internal/httpapi/{authorization_gate,request,business_dispatch}.go`：方法检查后、认证前建立唯一请求截止时间；认证、读取请求体和业务共用剩余预算，保留更短父级期限及原路由日志分类。
- `internal/auth/identity.go`、`internal/httpapi/{agent,runs}.go`：身份组件/查询故障保留原因并映射 500，不再误报模型 502；模型外发未批准使用独立 403。删除重复写入身份 Context 且忽略错误的分支。
- `internal/httpapi/handler.go` 与组件测试：删除生产 `testIdentity` 回退；测试身份只在 `_test.go` 显式注入，生产构造路径单独覆盖真实登录与授权。
- 新增 `internal/httpapi/business_regression_test.go`、`business_debug_test.go`，`internal/store/business_ownership_integration_test.go`、`conversation_claim_test.go`，`cmd/server/business_authorization_integration_test.go`、`business_fixtures_test.go`；补齐请求预算、工具复查失败收尾、精确身份、跨用户幂等、认领事务及完整授权流程。
- 增强 `internal/auth/identity_test.go`、`internal/document/search_integration_test.go`、`internal/store/document_search_integration_test.go`：覆盖真实复查逻辑、白名单在 TopK 前过滤、版本更新及跨租户隔离、空白名单不发起 IO、数据库错误不伪装成空结果。
- 调整 `cmd/server` 既有重启、文档检索、文档回答和质量采集进程夹具：通过真实登录取得 Token，显式批准合成文档版本；增加更近但未批准的文档，确认不进入模型证据。删除七项无条件业务 Skip，保留真实环境开关。
- 同步 README、`.env.example`、总体计划及前置决策记录，区分当前实现、历史验证与未执行项。保留其他模型原有改动，没有回退其实现。

#### 实际验证

Go 使用 `/Users/mengxiangzhi/sdk/go1.25.1/bin/go`，执行时移除外部 `GOROOT`，设置 `GOTOOLCHAIN=local`。数据库测试仅使用 `agent_v2_test` 中的随机 schema；本机环境为 PostgreSQL 17.12 / pgvector 0.8.7。

| 检查 | 最终结果与证据 |
| --- | --- |
| 全量普通测试（未配置数据库/真实模型开关） | 通过；2389 个测试及子测试 pass 事件、212 个 skip 事件、0 fail。该轮先于最后少量收尾，最终代码又经下列全量普通 PostgreSQL 回归覆盖。日志 `/private/tmp/agent-v2-fix-unit.jsonl`。 |
| `go test -mod=readonly ./... -json -count=1 -timeout=15m`，配置本机测试库 | 通过；2826 个测试及子测试 pass 事件、12 个 skip 事件、0 fail。含真实 JWT、服务器/CLI 子进程与隔离数据库；模型使用确定性 Fake。日志 `/private/tmp/agent-v2-fix-final-postgres.jsonl`。 |
| `go test -mod=readonly -race -coverprofile=... ./... -json -count=1 -timeout=15m`，同一测试库 | 通过；2826 个测试及子测试 pass 事件、12 个 skip 事件、0 fail，无 race 报告。日志 `/private/tmp/agent-v2-fix-final-race.jsonl`，覆盖率文件 `/private/tmp/agent-v2-fix-final.cover`。 |
| 原审查探针重放 | `TestReviewTenantIdentityMustRemainExact`、`TestReviewProductionRequestBudget`、`TestReviewToolIdentityDatabaseFailureClassification` 全部通过；日志 `/private/tmp/agent-v2-fix-original-probes.log`。 |
| `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` | 最终代码通过，退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出，通过。 |

以上事件数包含子测试，不是独立顶层测试数量。覆盖率仅作辅助证据：`IdentityService.Recheck` 80.0%、`Searcher.SearchForModel` 100.0%、`Store.ClaimLocalConversations` 74.5%、`commitConversationClaim` 100.0%、`SearchModelDocumentChunks` 76.0%，总体 87.5%。

12 项 Skip 为：6 项受 `PGVECTOR_TEST` 控制的独立 smoke；真实文档导入、真实文档检索、真实质量采集、质量评审产物、真实文档回答和真实 Agent 文档检索各 1 项。未启用这些开关，不计为通过；其他已执行的 Store 向量集成测试不能替代独立 smoke。

修复过程中出现过失败，均已处理后重跑：组件夹具遗漏身份注入、旧 Store 断言要求修剪团队 ID、新夹具缺少幂等键/重启后 Token、Debug 测试未使用 import；恢复旧进程测试还暴露了路由日志分类丢失，已修复生产分发。首次全量 race 中的新权限变更测试把其主动修改的 `users`/`memberships` 也纳入“无业务写入”快照，导致断言失败；核对差异后仅从该快照排除这两张身份表，业务表仍完整比较，最终普通与 race 均通过。

#### 八维度复核

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `gofmt`/`diff --check` 无输出；生产回退移除，测试夹具限 `_test.go`；预算及身份分类关键注释为中文。 | 保持当前职责划分。 |
| 逻辑正确性 | 通过 | `internal/store/business_ownership_integration_test.go:12`、`:138` 覆盖精确身份及认领；`internal/httpapi/business_regression_test.go:19`、`:74` 覆盖预算及耗尽；原始三项探针通过。 | 本轮无待修问题。 |
| 异常处理 | 通过 | `internal/httpapi/agent.go:283` 保留内部故障分类；`business_regression_test.go:114` 验证失败 Run 收尾；`internal/store/conversation_claim_test.go:15` 覆盖提交结果分类和原因保留。 | 保留稳定对外错误及内部原因链。 |
| 性能问题 | 通过 | `internal/store/document_search_integration_test.go:25` 验证先批准过滤后 TopK；`internal/document/search_integration_test.go:25` 覆盖空白名单无 IO；未增加逐条检索或权限缓存。 | 本次不是容量/负载验收，不能外推吞吐能力。 |
| 并发安全 | 通过 | 全量 PostgreSQL race 无报告；`TestIntegrationClaimLocalConversations` 包含并发认领；请求身份不保存到共享 Handler 字段。 | 不扩大为分布式并发保证。 |
| 安全性 | 通过 | `cmd/server/business_authorization_integration_test.go:15` 覆盖两用户/两团队/四角色、私有归属和权限变化；检索进程测试证明未批准证据未发送；日志敏感信息断言通过。 | 开发库迁移和历史认领仍须单独授权。 |
| 可维护性 | 通过 | 复用已有身份服务、请求 scope 和 Store 校验；不新增依赖、通用权限框架或生产测试开关。 | 后续沿用当前边界。 |
| 可测试性 | 通过 | `internal/httpapi/business_debug_test.go:66` 提供串联 Debug 流程；核心零覆盖路径已补测，原进程门控恢复，真实外部验证与 Fake 分开记录。 | 保留明确环境门控，不将 Skip 描述成通过。 |

本轮复核未发现仍需修改的上述审查问题。已知限制：未调用真实 Ollama/对话模型，未验证其他 PostgreSQL 版本或公网部署；未读取或修改真实 `.env`，未迁移开发库、认领真实历史或创建实际账号。临时日志位于本机 `/private/tmp`，不是仓库永久附件；本节保留可追溯的结果摘要。阶段验收仍等待 Owner 明确确认。

### Owner 提交确认（2026-12-09）

- 在上述修复结果汇报后，Owner 明确要求“提交”；已在 `main` 创建提交 `3bada19cc19621d5cb18e7632febc1e7ada011c8`，提交信息为“feat: 完成业务授权、租户隔离与私有会话访问控制”。
- 提交后工作区干净，未推送远端。此记录更新阶段状态，不修改上文各次验证发生时的历史结论。
- Owner 随后确认第三阶段 Issue 工具方案并要求分步实施；下一阶段见[get_issue 实施方案](week4-stage3-get-issue.md)，第二阶段的外部验证和开发库操作限制继续保留。
