# 第四周第一阶段：本地账号登录与可信身份

- 日期：2026-12-08。
- 前置条件：第三周已完成；第四周业务边界见[前置决策记录](week4-confirmed-boundaries.md)。
- 状态：本阶段 20 步已完成；认证专项测试、Debug 流程、隔离 PostgreSQL/真实进程验收、全量普通/race 和八维度审查通过。随后按 Owner 要求总体复审并重新验证，通过后已获提交授权，提交记录以 Git 历史为准。开发库未升级，业务门禁保持生效，业务隔离尚未实现，不推进后续阶段。下方实施记录保留当时状态，以末尾提交前复审记录为最新结果。
- 本文件是一个阶段的实施方案，不是第四周全部阶段的展开；20 步均服务于本阶段登录闭环。
- 每完成一步都停等 Owner 明确确认。“继续”只表示推进下一步，不自动执行全部剩余步骤。
- 遵守 [AGENTS.md](../../AGENTS.md)：代码和关键流程注释使用中文、生产代码与相应测试同步交付、不擅自扩界、不自动提交。

## 1. 目标与非目标

### 1.1 本阶段目标

打通以下链路：

```text
Owner 本机维护命令创建账号及成员关系
  -> 用户使用真实账号密码登录
  -> 确定本次登录的团队
  -> 获得有效期 1 小时的 JWT
  -> 携带 Token 查询数据库中的当前身份
```

本阶段结束时应能验证：密码确实校验、Token 确实验签、团队不能伪造、禁用与成员变化在下次检查生效，且未完成隔离的旧业务 HTTP 接口无法被访问。

### 1.2 明确不做

- 不实现业务数据隔离、业务接口及工具的角色权限矩阵、研发工具或旧会话创建者回填；这些属于后续阶段。
- 不增加注册页面、自助注册、用户管理后台、密码找回或重置、第三方登录、刷新 Token、服务端登出或单 Token 撤销。
- 不修改 Agent 推理链、文档检索算法、第三周质量标准；不调用真实对话模型验收登录。
- 不建立通用身份网关、策略引擎、分布式限流、权限缓存或用于后续功能的空包和占位表。
- 不删除、复制或重新归属现有业务数据；本阶段身份表不向旧业务表追加外键或用户字段。

### 1.3 已确认的过渡边界

- 本阶段生产入口只逐步开放健康检查、登录和当前身份查询。旧业务 HTTP 路由暂时返回 `503 AUTHORIZATION_NOT_READY`，待下一阶段补齐隔离后恢复。
- 本机维护命令由持有数据库访问权限的可信 Owner 操作，不是普通团队 Admin 自助管理接口。本阶段不把本机权限当作团队 Admin 授权能力已经实现。
- 账号重新启用或成员关系恢复后，尚未过期的旧 Token 可以按当前权限恢复使用；不增加凭证代次或撤销记录。
- 现有文档导入、检索等 CLI 仍是可信本机工具，不宣称它们已经具备用户级授权。

## 2. 核心契约

### 2.1 数据与 Owner 初始化

仅新增当前登录和维护流程直接需要的三张表：

| 表 | 当前职责与约束 |
| --- | --- |
| `users` | 用户 ID、唯一规范化用户名、密码哈希、禁用状态及时间记录；不保存明文密码。 |
| `tenants` | 团队 ID、显示名称、不可变的创建者用户 ID 及时间记录；创建者外键指向用户。 |
| `memberships` | 用户与团队联合唯一，外键指向两张身份表；角色仅允许 `viewer/developer/maintainer/admin`。 |

- 新增顺序迁移 `0004_identity.sql`，不修改已经应用的三个迁移文件。根据实际查询增加必要索引，不提前创建业务授权结构。
- 首次初始化在同一事务内创建 Owner 用户、`local` 团队和 Admin 成员关系；提交前失败全部回滚，提交响应丢失则明确报告结果未知，不宣称回滚。密码哈希在事务外计算。
- `local` 团队不可变的创建者记录永久确定初始 Owner，供下一阶段认领旧会话使用；角色和成员关系变化不改变创建者。
- 重复或并发初始化只能有一次成功，不得覆盖账号、密码或初始 Owner。非初始化维护操作要求已经初始化。
- 本阶段不提供删除用户、删除团队或改写团队创建者的命令，不设置“最后一个 Admin 必须保留”等未确认的产品规则；恢复操作由可信本机 Owner 完成。
- Store 负责 SQL、必要事务及约束错误分类；认证包依赖实际调用的最小 Store 接口，Store 不反向依赖认证实现。

第 4 步落表细节（沿用现有 `text` ID、`timestamptz` 和不级联删除的约定）：

- `users`：`id/username/password_hash/disabled/created_at/updated_at`；`disabled` 默认为 false，用户名按 C 排序规则唯一，只允许已规范化的小写形式、3～64 个可见 ASCII 字符。密码列只存非空哈希文本；算法、格式及参数严格校验在第 8 步实现，不在 SQL 内实现密码算法。
- `tenants`：`id/name/created_by/created_at/updated_at`；ID 和名称非空，`created_by` 必须引用已有用户。创建者固定由后续维护 Store 的插入流程写入，不提供应用更新路径；和现有文档不可变规则一样，不增加触发器来禁止持有数据库写权限者直接 SQL 修改。
- `memberships`：`user_id/tenant_id/role/created_at/updated_at`；主键 `(user_id, tenant_id)` 同时支撑按用户列团队和指定成员查询；外键分别引用用户和团队，角色四选一且无默认值。当前只建立主键、用户名唯一约束所需索引，不为后续业务额外建索引。
- 不自动插入 `local` 团队、Owner 或成员；原业务数据中的 `tenant_id` 保持原样，本步不绑定身份表。`updated_at` 的更新由后续 Store 写入负责，不增加自动更新时间触发器。

第 5 步只读契约：

- `GetUserByUsername(ctx, username) (UserCredentials, error)`：接收已经规范化的用户名，精确匹配；不存在返回 `ErrUserNotFound`，禁用账号仍返回真实 `Disabled` 与哈希，是否允许登录由后续认证服务决定。凭据类型的常规格式化和 JSON 不输出字段，禁止将单独的哈希字段写入日志。
- `ListUserMemberships(ctx, userID) ([]Membership, error)`：单条 LEFT JOIN 读取用户和团队成员关系，按团队 ID 的 C 顺序返回；用户不存在返回 `ErrUserNotFound`，存在但无团队返回非 nil 空切片。成员结果只包含团队 ID、名称和角色，不读取密码哈希。
- `GetUserIdentity(ctx, userID, tenantID) (UserIdentity, error)`：单条 LEFT JOIN 同时读取用户 ID、用户名、禁用状态和指定团队成员关系；用户不存在返回 `ErrUserNotFound`，用户存在但无成员关系时 `Membership=nil`。保留禁用状态，后续认证可先判断账号禁用再判断成员缺失，不把两种状态归为同一错误。
- 身份 ID 按原值匹配，不通过修剪空白变成另一个身份；仅拒绝空白、NUL 或非法 UTF-8。角色固定为 `viewer/developer/maintainer/admin`；数据库中的异常角色或不完整成员记录返回 `ErrInvalidIdentityData`，不默认成 viewer，不返回部分结果。
- 三个读取共享已有 `DATABASE_TIMEOUT` 约定，保留取消/超时分类，其余数据库错误只含固定操作名，不回显 SQL、用户名、哈希或 DSN。不查询旧业务数据、不写库、不引入认证包或权限缓存。

第 6 步初始化 Store 契约：

- `BootstrapOwner(ctx, BootstrapOwnerParams) error` 接收调用方生成的 `UserID`、已规范化 `Username`、已生成的 `PasswordHash` 和 `TenantName`；团队 ID 固定为 `local`，角色固定为 Admin。参数整体格式化/JSON 脱敏，不接收明文密码，不在本步实现命令。
- 事务显式采用 READ COMMITTED，先获取 `tenants` 的 SHARE ROW EXCLUSIVE 表锁，再检查 `local` 是否存在；该锁仅用于低频初始化，使并发初始化串行，普通身份读取不受该锁阻塞。已有 `local` 返回 `ErrIdentityAlreadyInitialized`，不修复、覆盖或复用已有账号。
- 用户 ID 或用户名唯一冲突返回 `ErrIdentityConflict`；其他数据库失败保留固定操作上下文及取消/超时分类，不回显数据库原始错误。三个插入和提交共用一次数据库超时预算，失败执行独立有界回滚。
- COMMIT 之前失败可以回滚；尝试提交后无法确认结果时返回 `ErrIdentityCommitUnknown`，不得宣称全部回滚或自动重试。旧业务表不读取、不更新。
- 首次成功、重复/并发、冲突、逐步失败回滚、提交结果未知、取消/超时、敏感数据与旧数据保留均列入最后一步待补测试；第 19 步另做真实数据库/进程验收。

### 2.2 账号、密码与本机命令

第 7 步维护 Store 契约：

- `CreateUser(ctx, CreateUserParams) error` 接收调用方生成的 ID、规范化用户名和已生成哈希，创建默认启用用户；不自动加入团队，不覆盖重复账号，凭据参数整体脱敏。
- `CreateTenant(ctx, CreateTenantParams) error` 接收团队 ID、名称和已有创建者用户 ID，只创建团队，不隐式添加成员或赋权；成员由 `SetMembership` 单独设置，不允许覆盖任何既有团队（包括 `local`）的创建者。
- `SetMembership(ctx, userID, tenantID, role) error` 校验四种固定角色；不存在则新增，存在则仅更新角色与 `updated_at`，保留 `created_at`。重复设置同一角色不更新时间。
- `RemoveMembership(ctx, userID, tenantID) error` 仅移除指定关系；用户/团队存在但关系不存在返回 `ErrMembershipNotFound`，不把误操作静默当作成功。
- `SetUserDisabled(ctx, userID, disabled) error` 只更新禁用状态及 `updated_at`，重复设置同一状态不更新业务时间；不删除成员、不改哈希或用户名，不改旧 Token。
- 五个方法均在短事务内检查 `local` 初始化标记，缺失返回 `ErrIdentityNotInitialized`；标记及必要的父记录用行级 KEY SHARE 锁保护，不沿用初始化的全表排他锁。创建者或目标用户不存在返回 `ErrUserNotFound`，团队不存在返回 `ErrTenantNotFound`，已知唯一冲突返回 `ErrIdentityConflict`。
- 复用初始化的提交结果未知与有界回滚规则；把已有提交/清理逻辑提为身份写入专用辅助函数，不引入通用事务框架。所有维护只供后续可信本机命令使用，不构成普通 Admin 授权接口，不增加密码修改、删除用户/团队或最后一个 Admin 保护。
- 本步新增生产文件 `internal/store/identity_writes.go`，初始化复用事务收尾辅助逻辑；新增测试均延后第 20 步，现有相关测试与静态/构建检查照常执行。

- 用户名去除首尾空白、转为小写，限定 3～64 个 ASCII 字符；命令与登录复用同一规范化及验证规则，拒绝空白和控制字符。
- 密码保留原文，不裁剪、不做 Unicode 归一化；要求有效 UTF-8、15～128 个字符且不超过 512 字节。
- 使用 Argon2id，参数固定为内存 19 MiB、迭代 2 次、并行度 1、随机盐 16 字节、输出 32 字节。固定 `golang.org/x/crypto v0.55.0`，不升级当前 Go SDK。
- 每次生成使用独立随机盐；严格解析哈希格式、版本、长度及参数。损坏或异常参数是内部数据错误，不得进行无界计算，也不得伪装成密码错误。
- 密码验证使用恒定时间比较；不存在账号时也执行占位哈希校验，不能通过跳过主要密码工作区分账号是否存在。
- 维护入口为 `cmd/auth-admin`，提供 `bootstrap/create-user/create-tenant/set-membership/remove-membership/set-user-status`。
- `bootstrap` 与 `create-user` 的密码只从进程环境变量 `AUTH_ADMIN_PASSWORD` 读取，不从命令参数、日志或示例中的真实值传递；命令不回显密码、哈希或数据库连接串。
- 成员角色变更和账号状态变更只更新当前状态，不修改旧 Token。新团队的创建者明确关联已有用户，不根据角色或创建时间猜测初始 Owner。

第 8 步密码模块契约：

- Owner 已确认引入 `golang.org/x/crypto v0.55.0` 及其要求的间接依赖 `golang.org/x/sys v0.47.0`（原为 `v0.29.0`）；保持 Go 1.25.1，不顺带升级其他依赖。
- 新增 `internal/auth/password.go`，不依赖 Store 或 HTTP。`NormalizeUsername` 先修剪首尾空白，再验证可见 ASCII 和长度，最后只转换 ASCII 大写，避免 Unicode 字符被小写映射成合法账号。
- `ValidatePassword` 保留原始 UTF-8 字节，按字符数和字节数检查约定范围；`HashPassword` 使用系统安全随机源生成盐，返回固定参数 PHC 字符串。私有随机读取辅助入口只为后续确定性故障注入，不开放弱随机配置。
- `VerifyPassword(password, encoded) (bool, error)` 先检查编码总长度、固定算法/版本/参数、盐与输出的严格无填充 Base64 及字节长度，再执行 Argon2id 和恒定时间比较。不匹配为 `false, nil`；异常输入/损坏哈希分别报固定错误，不附带明文、哈希或随机源原始错误。
- `VerifyPlaceholderPassword(password) error` 对格式合法的密码执行相同参数的占位校验，丢弃比较结果，不能用来认证成功；占位值不属于真实账号、不写库。第 14 步再接不存在账号的登录分支。
- 密码计算同步执行，不用后台 goroutine 模拟取消；第 13～14 步限制并发并在计算前后检查请求状态，计算结束前不能释放额度。本步不增加限流、Token、命令或登录接线。

第 9 步命令契约：

- `auth-admin bootstrap -username <name> -tenant-name <name>` 与 `auth-admin create-user -username <name>`；不接受用户 ID、密码或哈希参数。用户 ID 由安全随机源生成 16 字节并编码为十六进制，团队 ID 仍固定为 `local`。
- 密码仅通过 `os.LookupEnv("AUTH_ADMIN_PASSWORD")` 读取，不进入 `.env` 配置加载流程、不修剪；缺失或非法时在联网前拒绝。参数解析屏蔽 flag 原始错误，拒绝未知/重复/位置参数；帮助不读取密码、不加载配置、不联网。
- 复用 `config.Load` 获取数据库配置，不构造模型客户端；共用配置的现有校验仍生效。生成哈希在数据库事务外完成，连接与写入共用由 `DATABASE_TIMEOUT` 限定的命令预算，计算前后检查取消。
- 不自动迁移；目标库须由现有迁移入口预先升级。未初始化时 `create-user` 拒绝，重复 `bootstrap` 不覆盖。只提供两个子命令，不提前实现团队维护命令。
- 成功 stdout 输出单行 JSON（`status=created`、`user_id`），不回显用户名、团队名称或凭据。错误仅写 stderr，退出码 1；帮助或成功为 0。提交未知优先于取消/超时显示；提交后输出失败明确说明数据已提交，不能宣称回滚或自动重试。
- 新增 `cmd/auth-admin/main.go`，更新 README 和 `.env.example` 中的操作说明；本步不自动创建真实账号。专项单测第 20 步补齐，真实数据库/进程验收仍在第 19 步。

第 10 步命令契约：

- `create-tenant -tenant-id <id> -tenant-name <name> -created-by <user-id>`：团队 ID 由操作者提供，创建者必须已存在，不隐式加入成员。
- `set-membership -user-id <id> -tenant-id <id> -role <viewer|developer|maintainer|admin>`：新增或设置成员角色；`remove-membership -user-id <id> -tenant-id <id>`：只移除关系。
- `set-user-status -user-id <id> -status <enabled|disabled>`：显式设置状态，不提供 toggle 或默认状态，避免参数遗漏意外启停账号。
- 四个命令不读取或校验 `AUTH_ADMIN_PASSWORD`，不执行哈希、不生成用户 ID。按原值校验并传递 ID，不修剪成另一身份；拒绝未知、重复、位置参数及其他子命令的专属参数。
- 复用配置、数据库预算、既有 Store 初始化检查及提交未知处理；不迁移、不增加 HTTP/普通 Admin 授权。创建团队冲突、用户/团队/成员缺失分别输出固定错误，不回显参数。
- 原两个账号命令成功输出保持不变；创建团队只输出 `{"status":"created"}`，设置角色/状态为 `{"status":"updated"}`，移除成员为 `{"status":"removed"}`。updated 表示期望状态已设置，也涵盖相同值的无变化成功，不声称一定修改过行。
- 本步只修改现有命令与必要文档；新增单测第 20 步补齐，真实维护数据验收第 19 步执行，不代为修改开发库。

### 2.3 Token 与身份

- 使用 `github.com/golang-jwt/jwt/v5 v5.4.0`，仅允许 HS256，不自行实现 JWT 签名算法。
- `AUTH_JWT_SECRET` 为标准 Base64 编码的 32 字节随机密钥，无默认值；服务器启动时缺失或无效就失败，不存在认证关闭开关或开发默认密钥。
- `AUTH_JWT_ISSUER` 默认 `agent-v2`，`AUTH_JWT_AUDIENCE` 默认 `agent-v2-api`。配置仍遵循现有环境变量优先规则，错误和格式化输出不能泄露密钥。
- 必须验证算法、签名、`iss/aud/sub/tenant_id/iat/nbf/exp`；签发时 `iat=nbf`，`exp=iat+3600`，拒绝缺失、非法时间关系或超过 1 小时的凭证，不设置额外时钟宽限。
- Token 不包含可直接用于授权的角色；每次受保护请求都从数据库取得当前用户、成员关系及角色，不缓存权限。
- 只接受单个 `Authorization: Bearer ...`，Token 最长 4 KiB；拒绝重复认证头，不接受查询参数或 Cookie 作为 Token 来源。
- 身份 Context 使用私有类型键，仅保存当前验证成功的身份，不保存密码、哈希或完整 Token；普通请求字段不能覆盖用户与团队。
- Token 不续期、不刷新，重启后使用同一密钥且权限仍有效的未过期 Token 可继续使用；更换密钥后旧签名不再有效。
- JWT 配置只在认证服务器使用处要求有效；现有导入、检索等 CLI 不因缺少 JWT 密钥而失效。

第 11 步配置契约：

- 新增 `internal/auth/config.go` 的 `JWTConfig`，包含标准 Base64 密钥字符串、Issuer、Audience；`Validate` 严格要求密钥解码后恰为 32 字节且编码规范。发行者/受众要求非空有效 UTF-8，不含控制字符；不验证随机熵，不用格式通过冒充密钥来源安全。
- 新增 `internal/config/jwt.go` 的 `LoadJWT()`，仅供后续认证入口显式调用。复用已有 `.env` 读取、进程环境优先与首尾空白修剪规则；密钥缺失/空值报错，Issuer/Audience 缺失/空值取已确认默认值。进程空值不回退到 `.env`。
- `JWTConfig` 的普通格式化、Go 格式化和 JSON 均不输出密钥、发行者或受众原值；错误只指出环境变量及约束，不包装 Base64 原始错误。禁止直接记录 Secret 字段。
- `config.Load()` 及现有 Config 结构保持不变，当前 CLI/受限服务器不调用 `LoadJWT`，不因缺少 JWT 配置失败。第 16 步认证装配再强制调用，缺失/无效配置拒绝认证服务器启动；本步不增加关闭认证的开关。
- `.env.example` 只保留空密钥和默认 Issuer/Audience，README 提供 `openssl rand -base64 32` 手动生成说明，不代为生成、输出或提交真实密钥。Token 库依赖、签发与验签留第 12 步。

第 12 步 Token 契约：

- 新增 `internal/auth/token.go`，引入已确认 JWT v5.4.0（无传递依赖升级）。`NewTokenManager(JWTConfig)` 校验并持有解码密钥的私有副本，生产时钟固定为 `time.Now`，私有构造函数支持最后一步注入可控时钟。
- `Sign(userID, tenantID) (string, error)` 精确接收非空有效 UTF-8、无 NUL 的 ID，签发固定 HS256；`iat=nbf` 为当前整秒，`exp=iat+3600`。Token 仅含约定身份与注册 Claims，不写角色，不查库。
- `Verify(token) (TokenIdentity, error)` 先限制 4 KiB 及紧凑编码字符，再由库验证固定算法、签名、Issuer/Audience、过期和生效时间。时间采用整数秒字段，拒绝缺失、浮点或字符串时间；要求 `iat=nbf`、`0<exp-iat<=3600`，不容忍时钟偏差。时间限制为非负 Unix 秒且不超过年份 9999，避免畸形值导致溢出。
- Verify 成功只返回 UserID/TenantID；角色、禁用和成员状态在后续数据库身份检查中决定。输出整体格式化/JSON 脱敏，不返回原 Token 或部分身份。
- 错误区分无效凭证、非法签发身份、未初始化组件与签发失败；库解析错误不直接暴露，过期/签名错误等均作为无效凭证供 HTTP 后续统一 401。签发结果超长明确失败，不返回客户端无法验证的凭证。
- Manager、Claims 和身份结果的常规格式化脱敏。原 Token 返回字符串为敏感凭证，调用方只能在成功登录响应传递，不能写日志。没有刷新、撤销、HTTP/Bearer 解析、数据库权限、真实密钥或账号创建。

### 2.4 HTTP 接口与错误

| 接口 | 输入与行为 |
| --- | --- |
| `GET /health` | 保留现有进程健康检查，不返回账号、团队或凭证信息。 |
| `POST /auth/login` | 严格 JSON：`username/password/tenant_id?`。先验证密码，再选择当前成员关系所属团队并签发 Token。 |
| `GET /auth/me` | Bearer 验签后读取数据库当前身份，通过类型化 Context 传递并返回用户、团队和角色。 |

登录仅一个团队时自动选定；多个团队且没有选择时，在密码验证成功后返回 `409 TENANT_SELECTION_REQUIRED` 与本人团队选择列表，不签发 Token，也不增加中间凭证。客户端携带原账号密码及选定团队重新登录。

登录成功响应包含 `request_id/access_token/token_type/expires_in` 和用户、团队、当前角色；`token_type=Bearer`、`expires_in=3600`。选择团队响应沿用统一错误信封，在顶层附加团队选项；不得在验证密码之前暴露团队信息。

| 条件 | 对外行为 |
| --- | --- |
| 用户不存在、密码错误或用户被禁用 | 登录统一返回 `401 INVALID_CREDENTIALS`，不区分具体原因。 |
| 登录已验证密码但没有成员关系，或选择未加入的团队 | `403 TENANT_ACCESS_DENIED`，不暴露其他团队的信息。 |
| 缺少、无效或过期 Token，Token 用户不存在或被禁用 | 当前身份接口返回 401，不返回底层验签错误。 |
| 已验签但当前成员关系被移除 | 当前身份接口返回 403；恢复后未过期 Token 可恢复使用。 |
| 当前角色变化 | 返回数据库当前角色，不沿用签发时的信息。 |
| 超过登录尝试额度或密码计算并发额度 | `429 LOGIN_RATE_LIMITED`，携带 `Retry-After`。 |
| JSON、字段或输入非法；方法或媒体类型错误；请求体过大 | 沿用现有 400/405/415/413 及稳定错误结构。 |
| 数据库故障、随机源失败、损坏哈希或内部错误 | 500；内部保留可分类原因，对外及日志不回显敏感细节。 |
| 请求超时或取消 | 超时为 504；取消沿用现有取消处理，不在取消后签发 Token。 |

- 认证请求预算固定 5 秒，复用严格 JSON、16 KiB 请求体上限、请求 ID、结束日志及已有慢请求体处理方式。
- 两个认证接口的成功和错误响应都设置 `Cache-Control: no-store`；不得记录用户名、密码、Token、签名密钥或请求体。
- 密码计算不能被 Context 立即中断；进入计算前后检查取消，计算结束前不释放并发名额，不启动脱离请求生命周期的后台计算。

### 2.5 限流与生产入口

- 进程内滚动 60 秒窗口，全局最多 60 次登录尝试、每个规范化账号最多 5 次；成功与失败都计入尝试，不通过重复成功绕过频率限制。
- 先执行全局限制，再登记账号状态；清理过期记录，最多保留 60 个账号条目。最多并行执行 2 次密码哈希，不排队。
- 窗口限制的 `Retry-After` 按剩余等待秒数向上取整，并发满时返回 1 秒；测试使用可控时钟和同步信号，不依赖睡眠碰时序。
- 限流只承诺单进程内生效，重启清空；不信任转发 IP 请求头，不实现分布式限流或账号持久化锁定。
- 默认监听地址调整为 `127.0.0.1:18080`（Owner 在第 2 步后要求避开 8080），只接受字面回环地址；拒绝通配地址、局域网地址及依赖 DNS 解析的主机名。
- 生产装配固定使用只允许本阶段路由的入口；已注册的旧业务路由返回 `503 AUTHORIZATION_NOT_READY`，未知路由仍为 404，没有配置绕过开关。
- 拒绝的业务请求不得调用业务 Store、Agent 或模型；未消费的 body 采用现有关闭处理，避免响应被自动 drain 拖住。
- 生产启动不构造对话模型或检索客户端，认证不依赖 Ollama 与对话服务。现有 Agent 构造和业务 Handler 组件测试继续保留，不把组件直调描述为生产授权验证。
- 在原有 HTTP 结构内复用路径识别、请求处理和错误写出，避免复制整套路由和另造通用中间件框架。

第 13 步登录保护契约：

- 新增 `internal/auth/login_guard.go`，固定本节额度，不新增环境变量、依赖、数据库表或 HTTP 接线。`NewLoginGuard()` 构造进程内共享实例，私有时钟支持第 20 步确定性测试。
- `Acquire(ctx, username) (release func(), err error)` 使用现有 `NormalizeUsername` 统一账号键；非法账号或已取消请求不登记尝试。有效请求先清理过期时间戳，再检查并登记全局尝试，然后检查并登记账号尝试，最后申请并发名额。
- 全局已满不登记新状态；账号限流仍消耗本次全局额度，并发已满仍消耗本次全局和账号额度。成功与后续失败、取消均不退还已登记的窗口次数，防止失败或重复成功绕过限制。
- 采用互斥锁原子更新窗口和并发数，临界区不执行数据库、密码计算或其他外部工作。全局最多 60 个时间戳，每个账号最多 5 个时间戳；只为已登记全局尝试的账号创建状态，过期账号随请求清理，因此账号条目最多 60 个。
- 窗口使用 `(now-60s, now]`，刚满 60 秒的记录过期；`LoginLimitError.RetryAfter` 是向上取整的等待秒数，并发已满固定为 1 秒。错误不含账号或具体限流类别，不做账号存在性判断。
- 成功返回可重复调用但仅生效一次的释放函数；调用方必须立即 `defer release()`，同步完成验证后才释放。不监听取消自动释放、不启动后台计算或清理 goroutine；取消及失败分支通过 defer 释放，计算前后取消检查由第 14 步串联。
- 本步仅实现组件，最多放行 2 个登录验证流程来约束其中的密码计算；登录服务和 HTTP 尚未接入，不能宣称入口已有登录限流。

第 14 步登录服务契约：

- 新增 `internal/auth/login.go`，提供 `NewLoginService` 和 `Login(ctx, LoginInput)`；Store 最小接口仅包含已有 `GetUserByUsername`、`ListUserMemberships`，签发接口仅包含 `Sign`，共享第 13 步的 `LoginGuard`。不修改 Store、数据库、依赖、HTTP 或服务器接线。
- 输入包含用户名、密码与可选团队 ID（空串表示未选择）。复用账号规范化、密码校验；非空团队 ID 必须满足 Token 身份格式，不修剪 ID。非法输入不查库、不消耗登录次数。
- 申请名额后立即 defer 释放，读取账号并同步验证密码。不存在账号使用固定占位哈希并丢弃匹配结果；禁用账号仍验证存储哈希，之后统一拒绝。不存在、禁用或密码错误返回同一凭据错误；损坏哈希和数据库故障保留内部错误分类，不伪装成凭据错误。
- 密码通过且账号未禁用后才查询成员列表。零团队或指定未加入团队返回团队访问拒绝；未指定且仅一团队自动选定，多团队返回选择错误和本人团队列表，不附带 Token。指定团队按精确 ID 匹配，不泄露未加入团队的信息。
- 登录成功结果包含 Token、用户 ID、规范化用户名及选中成员关系；HTTP 的 Bearer/3600 秒和统一响应封装留第 16 步。选择响应仅含团队选项，其他错误返回零结果。输入、结果整体 fmt/JSON 脱敏，后续 HTTP 必须显式构造响应 DTO。
- 在数据库操作和密码计算前后、签发前后检查取消；密码计算同步执行，不提前释放额度，签发期间取消则丢弃结果。内部操作错误保存可解包原因，但 Error/GoString 仅含固定操作名，禁止记录解包后的原始错误。
- 生产密码校验固定使用真实 Argon2id，私有校验函数字段仅供第 20 步以同步信号测试取消/并发路径；正常流程测试继续使用真实密码和 JWT 算法。
- 账号和团队读取是先后两次数据库快照，不宣称阻止读取后发生的权限变化；每次受保护请求重新检查当前账号/成员状态由第 15 步实现。本步不提供当前身份服务或缓存权限。

第 15 步当前身份服务契约：

- 新增 `internal/auth/identity.go`，`NewIdentityService` 接收仅含 `Verify` 的凭证接口和仅含已有 `GetUserIdentity` 的 Store 接口；`Authenticate(ctx, token)` 返回类型化 `CurrentIdentity`（用户 ID、用户名及成员关系值）。不接受调用方另传用户或团队 ID，不改 Store/SQL。
- 先验签，失败不得查库；仅凭通过验证的 UserID/TenantID 查询当前账号和该团队成员关系，每次调用重新查询，无权限缓存。不签发或刷新 Token，不依赖登录限流或密码计算。
- 无效/过期凭证、用户不存在或禁用统一返回 `ErrUnauthenticated`，供后续 HTTP 映射 401；账号禁用优先于成员缺失。成员缺失返回已有 `ErrTenantAccessDenied`，供后续映射 403；恢复账号/成员后，仍有效的旧 Token 可按当前数据库状态恢复使用。
- 其他验签组件错误、数据库错误保留操作和可解包原因，不归入 401/403；错误文字及整体格式化不泄露原始凭证或底层敏感内容。Store 返回的用户/团队必须与签名身份一致，否则作为内部身份数据错误拒绝。
- 验签和数据库调用前后检查取消；任何失败均返回零身份。成功复制成员值，不把 Store 的成员指针传给调用方，不返回 Token/密码/哈希；结果整体 fmt/JSON 脱敏，后续 HTTP 显式构造响应。
- “当前”指本次数据库语句快照，变化在下一次检查生效；不撤销凭证、不追踪在途任务。Bearer 提取、私有 Context 键及 `/auth/me` 仍留第 17 步，本步不开放任何路由。

## 3. 文件范围与调用链

第 17～18 步本轮契约（Owner 授权一起完成）：

- 第 17 步新增 `internal/httpapi/identity.go`，接入精确 `GET /auth/me`；认证入口必须同时装配 Login 和 Authenticate 依赖。复用 GET 方法/body/request ID/日志流程，认证入口查询预算固定 5 秒，不改变旧业务组件的预算。
- 仅允许一个 Authorization 字段值，大小写不敏感的 Bearer scheme 后使用一个空格和非空 Token；拒绝重复认证头、逗号合并值、额外空白、非紧凑 JWT 字符及超过 4 KiB 的 Token。Cookie/查询参数不作为凭证来源，有有效头时也不能用普通参数覆盖签名身份。
- 缺失/非法/过期凭证、用户不存在或禁用统一 401 UNAUTHENTICATED，并带 WWW-Authenticate: Bearer；成员缺失 403 TENANT_ACCESS_DENIED，内部故障 500，超时 504，取消不写响应。带请求体 GET 返回 400 并关闭连接，不读取慢 body；方法不支持返回 405 Allow: GET。
- 成功后通过私有类型键把 CurrentIdentity 值传给响应步骤，Context 不存 Token/密码/哈希；200 仅返回 request_id/user{id,username}/tenant{id,name}/role。所有结果 no-store，错误和日志不泄露凭证或身份原值。
- `cmd/server` 用同一 TokenManager/Store 构造 IdentityService 并注入认证入口；不接业务接口、不构造模型、不生成真实账号或密钥，不引入身份缓存。
- 第 18 步仅在本方案记录完整 Debug 用例设计和待补覆盖，不新增测试代码。HTTP 主流程使用 Fake Store 与真实密码/JWT；精确时间边界在 auth 同包测试使用私有可控时钟，不为跨包测试开放生产时钟接口。真实数据库/进程验收仍留第 19 步，全部新增/调整单测仍留第 20 步。

第 16 步登录 HTTP 接线契约：

- 新增 `internal/httpapi/login.go`，通过最小 Login 接口调用登录服务；`NewAuthenticationHandler` 必须接收登录依赖，继续复用受限分发，只开放 `/health` 和精确匹配的 `/auth/login`。保留 `NewRestrictedHandler` 作为原门禁组件供回归，生产不使用它作为配置失败的兜底。
- `POST /auth/login` 复用 beginJSONRequest/readStrictJSONObject，固定总预算 5 秒、16 KiB 请求体上限；必填 username/password，可选 tenant_id，出现时均必须是字符串（拒绝 null）。空 tenant_id 表示未选择；字段校验与账号规范化由登录服务完成。只从 JSON 取登录字段，不从请求头或查询参数补齐身份。
- 200 响应明确为 request_id/access_token/token_type/expires_in/user/tenant/role，其中 user 为 id/username，tenant 为 id/name；Bearer、3600 秒，角色来自所选成员关系。409 使用统一 error 信封，顶层 tenants 只含本人团队 id/name，不携带 Token。
- 映射输入错误 400、凭据错误 401 INVALID_CREDENTIALS、团队拒绝 403 TENANT_ACCESS_DENIED、选择团队 409 TENANT_SELECTION_REQUIRED、限流 429 LOGIN_RATE_LIMITED（Retry-After 秒数）；其余内部错误 500。超时 504，取消不写响应；返回成功或选项前复查请求取消，错误文本固定，不输出底层异常。
- 所有登录响应 no-store；方法、媒体类型、读取或校验失败沿用现有关闭未读 body 及唯一结束日志。日志仅请求 ID、状态、耗时、安全分类，不记录用户名、密码、团队选项或 Token。
- `cmd/server` 在连接数据库前显式 LoadJWT 并构造 TokenManager；迁移后构造共享 LoginGuard/LoginService 和认证入口。不构造 Agent/模型/Searcher，不创建账号或生成密钥；业务路径继续 503，`/auth/me` 仍为 404。
- 本步不修改测试文件。已有普通回归照常执行；真实进程门禁夹具仍缺少 JWT 配置、仍断言登录路径 404，需在第 19～20 步更新并验证，不能把当前 Skip 描述成生产接线验收通过。

| 范围 | 预计改动 |
| --- | --- |
| `internal/store/` | 新增身份迁移、身份查询和维护事务及单元/真实数据库测试；更新依赖迁移列表的既有测试。 |
| `internal/auth/` | 按当前职责增加密码、Token、限流、登录与当前身份服务及对应测试；只在首次实现时创建包和文件。 |
| `cmd/auth-admin/` | 本机维护命令及参数、错误、事务和进程测试。 |
| `internal/config/` | 回环地址和认证配置，沿用现有配置读取及脱敏方式，配套测试。 |
| `internal/httpapi/` | 生产门禁、认证路由、可信身份 Context 和安全边界测试；同一职责集中，不按每个微小方法拆文件。 |
| `cmd/server/` | 生产装配、明确暂停受门禁影响的旧进程用例、新认证进程验收；保留业务组件及评分测试。 |
| 依赖与文档 | 在实际引入依赖时修改 `go.mod/go.sum`；随行为同步 `.env.example`、README、本方案及前置决策记录。 |

```text
本机维护：
  命令解析 -> 读取密码环境变量 -> 密码哈希 -> Store 维护事务

登录：
  HTTP 严格输入校验 -> 登录限流与并发保护 -> 用户查询与密码验证
  -> 查询当前团队成员关系 -> 单团队自动选择 / 多团队明确选择
  -> 签发绑定用户与团队的 Token -> 安全响应

当前身份：
  Bearer 提取 -> JWT 验证 -> 数据库当前用户、成员关系及角色
  -> 类型化身份 Context -> 当前身份响应

旧业务请求：
  生产入口门禁 -> 503，业务 Store / Agent / 模型调用次数均为 0
```

## 4. 二十步实施

说明：以下每个编号都算一步。第 1～5 步已完成，第 6～17 步生产代码已实现但待补测验收，第 18 步测试设计已完成，第 19～20 步尚未开始；每步完成时记录改动、实际测试和限制，并停等。步骤依赖顺序执行，不因为已有工具或依赖可用就提前实现后续能力。

实施顺序调整（Owner 于 2026-12-08 确认）：从第 6 步起，新增和调整的单元测试统一放到最后的第 20 步实现并执行。下列各步列出的单测场景作为待补覆盖清单，不再要求在该步编写；中间仍运行相关已有测试及编译、格式、静态检查，如实记录失败和待补覆盖，不提前宣称验收通过。第 1～5 步已经交付的测试保持不变。真实数据库与进程验收仍按第 19 步执行，不与单元测试混同；每步停等规则不变。

### 第 1 步：方案落盘与基线记录

- 状态：已完成，Owner 已确认继续第 2 步。
- 保存本文件，同步已经确认的过渡门禁、本机 Owner 权限及旧 Token 恢复语义，不修改生产代码。
- 检查分支、已有 diff 和 Go 版本；运行不启用真实数据库、Embedding、对话模型的现有测试，区分通过、失败和 Skip。
- 验证文档差异及步骤覆盖；实际记录见第 6 节。原有其他未提交文件保持不动。

### 第 2 步：限制服务监听地址

- 状态：已实现并完成本步验证，Owner 已确认继续第 3 步。
- 只完成默认回环地址与地址验证；同步配置注释、`.env.example` 和运行说明。
- 测试 IPv4/IPv6 回环、通配地址、非回环 IP、主机名、非法端口和配置优先级，保留既有配置回归。
- 本步不增加认证接口，不声称已有登录或业务授权。

### 第 3 步：关闭尚未隔离的业务入口

- 状态：已实现并完成本步验证，Owner 已确认继续第 4 步；详见第 6 节实施记录。
- 接入固定生产门禁，保留健康检查；此时登录路由尚不存在，不提前返回假登录结果。
- 测试已知业务路由返回 503、未知路径 404、健康检查、慢请求体及业务调用次数为零。
- 暂停第 5.2 节列出的七个旧业务进程入口，并给出统一明确原因；保留组件测试，更新当前可用接口说明。
- 本步之后直到后续隔离阶段，不得为调试或测试添加生产门禁绕过配置。

### 第 4 步：创建身份表迁移

- 状态：已实现并完成本步验证，Owner 已确认继续第 5 步。
- 新增三张身份表及必要约束、索引，不创建真实账号，不改旧业务表。
- 真实 PostgreSQL 验证从旧库升级、重复迁移、约束、失败回滚及旧数据保留；更新原有迁移数量断言。
- 迁移先在测试隔离 schema 验证，不在本步启动开发服务或自动升级开发数据库。

### 第 5 步：实现身份读取 Store

- 状态：已实现并完成本步验证，Owner 已确认继续第 6 步；仅完成读取与测试，不接登录接口或账号维护。
- 集中实现登录所需账号读取、团队成员列表以及用户与指定团队当前身份查询。
- 成员与角色查询使用一致的数据库读取，不通过多次无关联查询拼出互相矛盾的身份。
- 覆盖正常结果、不存在、无成员关系、禁用、角色值、数据库失败、超时和取消；不得泄露哈希和原始 SQL 错误。

### 第 6 步：实现首次 Owner 初始化事务

- 状态：生产代码已实现，Owner 已确认继续第 7 步；新增单测按约定延后到第 20 步，不代表初始化验收通过。
- 实现一次性创建用户、`local` 团队及 Admin 成员关系，记录不可变初始 Owner。
- 覆盖首次成功、重复初始化、并发初始化、任一步失败回滚及历史业务数据不变。
- 此处只接收已生成的密码哈希，不在事务里计算密码，也不提供生产测试账号。

### 第 7 步：实现其他身份维护 Store

- 状态：生产代码已实现，Owner 已确认继续第 8 步；新增单测按约定延后到第 20 步，不代表维护行为验收通过。
- 实现创建用户、创建团队、成员设置或移除、用户启用或禁用，验证初始化前置条件。
- 覆盖重复账号、未知用户或团队、非法角色、角色修改、移除恢复及数据库错误分类。
- 验证维护操作不会改变初始 Owner 或现有业务记录。

### 第 8 步：实现密码生成与验证

- 状态：生产代码已实现，Owner 已确认继续第 9 步；依赖连带升级已确认，新增单测仍延后到第 20 步，不代表密码模块验收通过。
- 引入已选定密码依赖，完成统一账号输入校验、Argon2id 哈希、严格解码与比较。
- 测试正确和错误密码、随机盐、中文与空白、上下限、非法 UTF-8、损坏哈希和随机源失败。
- 第 20 步补测时使用实际密码算法，不用 Fake 哈希代替算法验证；本步不增加登录或 Token。

### 第 9 步：提供账号初始化与创建命令

- 状态：生产代码已实现，帮助及缺少密码拒绝路径已运行；Owner 已确认继续第 10 步，专项单测延至第 20 步，真实写库未验收。
- 增加 `cmd/auth-admin`，先提供 `bootstrap` 和 `create-user`，复用已完成的 Store 与密码模块。
- 测试密码只取进程环境、参数校验、重复执行、事务失败、退出码、错误及输出脱敏。
- 不在命令参数或文档写入真实密码；本步不自动创建实际 Owner 账号。

### 第 10 步：补齐团队、成员及状态维护命令

- 状态：生产代码已实现，帮助及联网前拒绝路径已运行；Owner 已确认继续第 11 步，单测与真实维护验收待后续步骤完成。
- 增加 `create-tenant/set-membership/remove-membership/set-user-status`，沿用同一个命令入口，不另建管理框架。
- 测试正常维护、非初始化状态、非法用户或团队、角色变更、成员恢复、账号启用与禁用。
- 明确这些是可信本机 Owner 操作，不能以此验收普通团队 Admin 的权限。

### 第 11 步：增加 JWT 配置

- 状态：生产代码已实现，未接认证服务器；Owner 已确认继续第 12 步，专项测试待第 20 步补齐。
- 增加签名密钥、发行者、受众的配置与脱敏，更新 `.env.example`，提供生成随机密钥的操作说明但不生成或提交真实密钥。
- 测试配置优先级、缺失或无效密钥、格式化输出脱敏；服务器最终接线前保留配置测试，不建立认证关闭开关。
- 验证导入与检索等现有 CLI 在没有 JWT 配置时不受影响。

### 第 12 步：实现 Token 签发与验证

- 状态：生产代码已实现，未接入登录或 HTTP；Owner 已确认继续第 13 步，新增单测仍留第 20 步。
- 引入已选定 JWT 依赖，完成固定算法、必需 Claims、1 小时有效期及可控时钟。
- 测试正常签发验签、精确到期边界、篡改、算法混淆、密钥错误、发行者或受众错误、字段缺失和非法时间关系。
- 本步只负责凭证可信度，不把验签成功等同于当前成员权限有效。

### 第 13 步：实现有界登录保护

- 状态：生产代码已实现；Owner 已确认继续第 14 步，新增单测仍留第 20 步。
- 完成全局、账号滚动窗口及密码计算并发额度，状态有界、无等待队列。
- 用可控时钟测试额度边界、过期释放、账号规范化、状态上限和 `Retry-After`。
- 用同步信号和 race 验证并发安全及名额释放，包括取消、失败、计算尚未结束的路径；不依赖睡眠碰概率。

### 第 14 步：串联登录服务与团队选择

- 状态：生产代码已实现，未接入 HTTP 或服务器；Owner 已确认继续第 15 步，新增单测仍留第 20 步。
- 连接限流、账号读取、密码验证、成员列表和 Token 签发，返回单团队成功、多团队待选择或安全错误。
- 覆盖不存在与禁用账号、占位哈希、错误密码、单/多/零团队、未加入团队、数据库失败、签发失败与取消。
- 不提前暴露团队列表；所有依赖使用最小接口，正常密码与 Token 路径继续使用真实算法。

### 第 15 步：实现当前身份服务

- 状态：生产代码已实现；Owner 已确认继续第 16 步，新增单测仍留第 20 步。
- 在验签后读取当前账号、成员和角色，形成类型化身份，不缓存权限。
- 覆盖禁用、移除成员、角色变化、恢复账号或成员后旧 Token 恢复、数据库故障及过期。
- 明确“下一次检查生效”，不增加中断在途业务或撤销全部 Token 的机制。

### 第 16 步：接入登录 HTTP

- 状态：生产代码已实现；Owner 已授权第 17～18 步一起完成，新增单测仍留第 20 步，真实进程验收留第 19 步。
- 接入 `POST /auth/login` 与认证依赖构造，复用严格解码、请求预算、统一错误及日志；生产装配开始要求合法 JWT 配置。
- 测试成功、409 团队选择、400/401/403/405/413/415/429/500/504，以及重复或未知字段、`no-store` 和敏感信息不泄露。
- 同步生产启动路径，使登录不构造或探测模型；旧业务门禁继续保持关闭。

### 第 17 步：接入当前身份 HTTP

- 状态：生产代码及最终认证装配已实现，新增单测仍留第 20 步，未完成专项或真实验收；本轮与第 18 步一起完成后停等。
- 接入 `GET /auth/me`，严格提取 Bearer，填充私有类型身份 Context，完成最终生产装配。
- 测试重复认证头、错误凭证来源、普通参数伪造身份、当前角色变化、慢请求体、取消及稳定错误响应。
- 验证缺少密钥拒绝启动、无模型配置仍可登录，以及旧业务路由持续返回 503。

### 第 18 步：整理可直接 Debug 的完整流程单测设计

- 状态：完整 Debug 用例及补测范围设计已落盘（见本文件实施记录）；测试尚未编写，本轮与第 17 步一起完成后停等。
- 整理一条确定性流程用例的输入、断言与依赖，串联真实密码哈希、HTTP 登录、真实 Token 签发验签、当前身份，以及变更成员状态后的拒绝与恢复；本步只在本方案记录设计，第 20 步再实现测试。
- Store 使用可控 Fake，时钟可控；用例不依赖 PostgreSQL、Ollama 或真实模型，明确不能代替真实数据库验证。
- 规划用例名、Debug 入口和关键断点，汇总第 6～17 步待补测试清单；完整流程用例不替代各模块成功与失败路径覆盖。

### 第 19 步：真实数据库与进程验收

- 使用回环测试数据库的随机隔离 schema、真实维护命令及服务器进程，创建两团队和覆盖四种角色的测试账号关系。
- 验证初始化、登录、多团队选择、禁用恢复、成员移除恢复、角色变化、同密钥重启后 Token 可用、错误密钥拒绝。
- 验证真实密码算法和签名算法、旧业务门禁、无模型依赖及业务数据未改动；清理测试进程与隔离 schema。
- 不操作实际 Owner 账号，不向开发库灌种子数据，不调用真实对话模型。结果明确标为真实 PostgreSQL/进程验证。

### 第 20 步：集中实现单测、全量验证、总体审查与收尾

- 集中新增和调整第 6～17 步的单元测试，实现第 18 步设计的 Debug 流程用例，逐项核对待补覆盖清单；不以集成验收代替单元测试。
- 执行测试、race、vet、构建、格式及 diff 检查，区分普通测试、真实数据库、暂停项与未执行项。
- 按八维度说明结论、证据、处置建议；完整报告当前阶段、剩余工作、改动文件、行为变化、发现及限制。
- 更新 README、配置示例、本方案的实际状态，不提前标记业务隔离或第四周整体完成。
- 有问题时报告并停等安排修复；无问题也停等确认，不自动修复、提交、推送或拟下一阶段。

## 5. 测试、验证与限制

### 5.1 验证命令

下面的命令在相应实现步骤实际执行；第 1 步仅执行第 6 节记录的基线，不宣称已经完成后续验证。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
env -u GOROOT GOTOOLCHAIN=local "$GO" test ./... -count=1 -timeout=15m
env -u GOROOT GOTOOLCHAIN=local "$GO" test -race ./... -count=1 -timeout=20m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

真实数据库测试显式使用下列回环测试库，测试助手只能创建、清理自己的随机隔离 schema，不能改开发库或其他 schema：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT GOTOOLCHAIN=local "$GO" test ./... -count=1 -timeout=15m
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT GOTOOLCHAIN=local "$GO" test -race ./... -count=1 -timeout=20m
```

- 按 Owner 后续确认的规则，中间步骤运行已有定向测试并记录待补范围，新增测试集中第 20 步交付；同阶段补齐后才可验收。
- `DOCUMENT_IMPORT_REAL_TEST`、`DOCUMENT_SEARCH_REAL_TEST`、`PGVECTOR_TEST` 等现有外部验证按需要显式开启，结果单列；未开启不能算真实验证通过。
- 本阶段不重跑付费真实回答质量采集；普通基线和认证验收显式关闭真实模型开关，不能意外继承为开启。
- 测试被沙箱或环境限制拦截时如实记录，获准后重跑；不得把环境失败、脚本失败和产品失败混为一谈。

### 5.2 临时暂停的旧业务进程验收

第 3 步门禁已生效，以下七个入口已明确暂停，不删除原断言，不把“预期 200”改成 503 后声称旧功能通过：

1. `TestIntegrationQueryAfterRestart`
2. `TestIntegrationAgentDocumentSearch`
3. `TestIntegrationDocumentAnswerAfterRestart`
4. `TestIntegrationDocumentQualityCollection`
5. `TestRealAgentDocumentSearchAcceptance`
6. `TestRealDocumentAnswerAcceptance`
7. `TestRealDocumentAnswerQuality`

统一说明“第四周第一阶段暂时关闭业务 HTTP，待下一阶段隔离完成后恢复”。保留 Agent、Store、HTTP 组件、数据集和评分测试；新认证进程验收只证明认证范围，不能替代原业务能力验收。

### 5.3 已知基线风险

- 历史记录中 `TestIntegrationStartRunDifferentConversationsSameKey` 有并发偶发失败；当前用例仍复用由同一个幂等键生成的 Run/Request ID。本阶段单独记录是否复现，不擅自修复，也不排除用例制造全绿。
- 第 1 步未连接真实数据库，因此不能依据本轮普通基线判断该并发风险已消失；历史参考见[第三周第四阶段实施记录](week3-stage4-agent-document-search-integration.md)。
- 本机回环 HTTP、单进程限流和 1 小时 JWT 仅服务于受控本机范围，不代表公网认证、分布式限流或生产高并发能力已验证。
- 认证成功不等于业务授权完成；本阶段业务接口关闭，也不能证明业务隔离已经通过。
- 若实施发现需要新增依赖、改变既定 API/数据结构或调整上述边界，先报告停等确认，在原方案内同步变更，不另建重复方案版本。

## 6. 实施记录

### 第 1 步：方案落盘与基线记录（2026-12-08）

交付：

- 将已确认的 12 步方案保存到本文件，并在不扩大阶段范围的前提下细化为 20 步；每步明确产出、验证和停等点。
- 同步前置决策记录中的门禁、本机 Owner 管理及未过期旧 Token 恢复语义，增加总体计划到本阶段的导航。
- 当前分支为 `main`，Go 版本为 `go1.25.1 darwin/arm64`；未修改生产代码、测试、迁移、依赖或实际服务配置。
- 保留已有总体计划修改及其他未提交文件；本次不提交。

实际验证：

| 验证 | 结果 |
| --- | --- |
| 第一次 `go test ./... -json -count=1 -timeout=15m` | 失败：沙箱禁止本机 TCP/Unix socket 监听，出现 `bind: operation not permitted`，不能算产品测试通过。 |
| 获准在沙箱外以同样测试选择重跑 | 退出码 0；14 个有测试的包通过，2 个命令包没有测试文件。 |
| 测试事件统计 | 2049 条通过事件、176 条 Skip 事件，包含子测试；不能把事件数当成顶层用例数。 |
| 外部验证边界 | 明确移除数据库测试 URL、真实导入/检索/pgvector/Agent/质量采集及本地评分入口开关；176 条 Skip 未算作通过，没有连接真实数据库或模型做验收。 |
| race、vet、构建、格式检查 | 本步未执行；仅文档改动，不冒充完整代码审查。后续编码步骤及第 20 步按范围执行。 |
| 文档差异、链接、步骤完整性 | `git diff --check` 通过；三个文档的本地链接、尾随空白和代码块闭合检查通过；实施章节编号严格为 1～20。 |
| 文档检查脚本首次运行 | 步骤计数误把“实施记录”的第 1 步标题也纳入，报告 21 项；限定到实施章节后通过，属于检查脚本范围问题，未删减方案或实施记录。 |

本轮基线命令显式清除外部验收开关后执行：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u PGVECTOR_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -json -count=1 -timeout=15m
```

基线测试原始结果只保存在本机临时目录，不提交到仓库：

- 首次受限运行：`/private/tmp/agent-v2-week4-stage1-baseline.jPisg9/tests.jsonl`
- 获准重跑：`/private/tmp/agent-v2-week4-stage1-baseline.jPisg9/tests-approved.jsonl`

当时停在第 1 步；Owner 随后确认继续第 2 步，结果如下。

### 第 2 步：限制服务监听地址（2026-12-08）

交付与行为变化：

- `internal/config/config.go`：默认地址改为 `127.0.0.1:8080`；加载配置时使用 `netip.ParseAddrPort` 校验数字回环地址与 0～65535 端口，不执行 DNS/服务名解析，不引入依赖。
- 接受 IPv4 回环、IPv6 回环及映射回环地址；拒绝空主机、通配地址、非回环 IP、主机名、非法端口与 zone。端口 0 保留系统分配临时端口语义，不保证指定端口一定可绑定。
- 进程环境、`.env`、默认值的优先级不变：空值回到安全默认值，明确非法的值直接拒绝，不回退；错误只包含字段名与约束，不回显原配置。
- `internal/config/config_test.go`：新增 35 类地址在两种配置来源下的用例、4 个优先级边界，并更新既有配置测试中的地址和默认值预期。
- `cmd/server/main_test.go`：新增 `TestRunRejectsInvalidHTTPAddrBeforeDatabase`，使用 5 个非法地址与无效 DSN，验证失败发生在数据库初始化之前；不需要真实数据库。
- 同步服务器注释、`.env.example`、README 及阶段状态；没有修改实际 `.env`、迁移、数据库、模型调用或业务路由。

实际验证：

| 验证 | 结果 |
| --- | --- |
| 首轮定向测试 | 沙箱禁止写 Go 构建缓存，setup 失败；测试未实际执行，不算产品失败或通过。 |
| 获准重跑定向配置与启动测试 | 通过；新增成功/失败地址、优先级、脱敏及数据库初始化前拒绝路径均通过。 |
| 全项目 `go test ./... -json -count=1 -timeout=15m` | 退出码 0；14 个有测试的包通过，2 个命令包没有测试；2131 条通过事件、176 条 Skip 事件，包含子测试。 |
| 全项目 `go test -race ./... -json -count=1 -timeout=20m` | 退出码 0；同为 14 个包通过、2131 条通过事件、176 条 Skip，没有竞争报告。 |
| `go vet ./...`、`go build ./...` | 均通过，退出码 0。 |
| 改动 Go 文件 `gofmt -l`、`git diff --check` | 无输出，通过。 |

全量测试和 race 显式移除了 `HTTP_ADDR`、`DATABASE_TEST_URL`、真实导入/检索/pgvector/Agent/质量采集及本地评分入口开关。未执行真实数据库、真实模型或开发服务启动验收，Skip 不记为通过；第 3 步所列七个旧进程用例尚未加暂停逻辑，本轮仍按原有环境门控 Skip。测试原始结果：

- 普通测试：`/private/tmp/agent-v2-week4-stage1-step2.BzvoZp/tests.jsonl`
- race：`/private/tmp/agent-v2-week4-stage1-step2.BzvoZp/race.jsonl`

限制与停等：

- 共用 `config.Load()` 校验地址，因此沿用旧通配 `HTTP_ADDR` 的本机 CLI 也会拒绝该配置；README 已提供数字回环地址和环境覆盖方法，没有自动修改用户的 `.env`。
- 本步仅完成回环监听限制；没有登录、用户授权或业务入口门禁，旧业务接口仍保持既有行为。
- 已完成 2/20 步，剩余 18 步；下一步是第 3 步“关闭尚未隔离的业务入口”。本步未提交，停等 Owner 确认，不自动继续。

#### 第 2 步追加调整：默认端口改为 18080（2026-12-08）

- Owner 要求避开容易冲突的 8080，因此将默认地址改为 `127.0.0.1:18080`；只调整本步，不推进第 3 步。
- 同步配置示例、服务注释、当前 README 调用示例和默认值测试；配置覆盖测试使用不同于默认端口的夹具，避免覆盖行为失效后断言仍然通过。
- 本地 `.env` 原本为 `HTTP_ADDR=:18080`；本次仅将此项改为 `127.0.0.1:18080`，其他配置不动，不读取或记录其他配置值，不提交 `.env`。
- 前文第 2 步首轮交付与验证是调整前的历史记录；本次调整后的验证结果另行记录，不冒用之前的通过结论。

追加验证：

- 全量普通测试退出码 0：14 个有测试的包通过、2 个命令包无测试文件；2131 条通过事件、176 条 Skip 事件（含子测试）。显式关闭真实数据库与模型相关验收，Skip 不算通过。
- 配置与启动边界定向 `-race` 通过：`go test -race ./internal/config ./cmd/server -run 'TestHTTPAddr|TestLoad|TestProcessEnv|TestEmpty|TestRunRejectsInvalidHTTPAddrBeforeDatabase' -count=1`；本次未重跑全项目 race。
- `go vet ./...`、`go build ./...`、改动 Go 文件的 `gofmt -l` 与 `git diff --check` 均通过。
- 本地 `.env` 的地址项确认已更新，且该文件仍被 Git 忽略；未启动或重启开发服务，未连接真实数据库或模型验收。
- 普通测试原始结果为 `/private/tmp/agent-v2-port18080.ZPaCW8/tests.jsonl`。本次未提交，仍停在第 2 步。

### 第 3 步：关闭尚未隔离的业务入口（2026-12-08）

交付与行为变化：

- `internal/httpapi/authorization_gate.go`：新增固定生产入口 `NewRestrictedHandler`，只持有日志与请求 ID 生成器，不接收业务 Store、Agent 或放行开关。健康检查保持 GET 200、其他方法 405；已知业务路径任意方法均返回 `503 AUTHORIZATION_NOT_READY`，未知路径及未实现的登录、身份路径为 404。
- `internal/httpapi/handler.go`：生产门禁与旧业务分发共用精确路径识别函数，保留尾斜杠、非法 ID 等原有 404 边界；`NewHandler` 仍供业务组件回归，不装配到生产。`request.go` 同步请求日志作用范围注释。
- `cmd/server/main.go`：启动仍连接数据库并执行已有迁移，随后固定装配门禁；不调用 `buildAgent`，不构造对话模型、Embedding 客户端或 Searcher。有无 Key 均不能访问旧业务；本步不增加身份表或修改业务数据结构。
- `internal/httpapi/authorization_gate_test.go`：覆盖业务路径/方法矩阵、未知路径、健康检查、零业务调用、日志脱敏、随机源失败、并发与真实 TCP 慢请求体。正向控制调用原业务 Handler，证明 Fake 能记录调用，旧组件未被整体改成拒绝。
- `cmd/server/authorization_gate_integration_test.go`：新增真实服务子进程与隔离 PostgreSQL 验收；已有 `main_integration_test.go` 共用启动探针改用门禁响应的 request ID 对应子进程日志，不能把其他监听进程误当成启动成功。
- 第 5.2 节七个入口所在六个旧验收文件仅增加统一暂停调用，保留原业务断言。同步 `.env.example`、README、本方案、前置决策和总体计划，明确当前可用接口与旧组件/历史验收的区别。

门禁请求不消费 body，不执行参数解析或业务查询；沿用未读 body 关闭连接保护，避免服务端自动 drain 等待慢上传。无 body 时保持连接复用。响应设置 `no-store`，每个业务拒绝生成新的 request ID 并只记录一条安全日志，不生成 Run，不记录 URL 中的资源 ID、请求头、业务内容或内部随机源错误。

实际验证：

| 验证 | 结果 |
| --- | --- |
| 定向门禁单测与 server 包编译 | `go test ./internal/httpapi ./cmd/server -run '^TestRestrictedHandler\|^TestIntegrationAuthorizationGate$' -count=1 -timeout=3m` 退出码 0；此轮未提供数据库，进程验收 Skip，随后单独真实执行。 |
| 全量普通测试 | `go test ./... -json -count=1 -timeout=15m` 退出码 0；14 个有测试包通过、2 个命令包无测试；2231 条通过事件、177 条 Skip 事件，含子测试，不当成顶层用例数。 |
| 全量 race | `go test ./... -race -json -count=1 -timeout=20m` 退出码 0；同为 14 个包通过、2231 条通过事件、177 条 Skip；无竞争报告。 |
| 真实 PostgreSQL + 子进程门禁 | `TestIntegrationAuthorizationGate -race -count=1 -v -timeout=5m` 通过，本机 PostgreSQL `17.12 (Homebrew)`；有/无 Key 两轮均核对业务与迁移全表快照不变、上游调用为零、健康检查与未知路径正确、日志脱敏。只创建和清理测试自己的随机 schema；子进程均退出。 |
| 七项旧验收暂停确认 | 提供测试库并将 `AGENT_DOCUMENT_SEARCH_REAL_TEST=1`、`DOCUMENT_QUALITY_REAL_TEST=1` 后，只选择上述七项入口，全部立即 Skip 且给出统一原因；没有读取真实凭据或调用模型，不算七项业务验收通过。 |
| `go vet ./...`、`go build ./...` | 均通过，退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 均无输出，通过。 |

所有 Go 命令使用指定 SDK、`env -u GOROOT GOTOOLCHAIN=local`。普通和 race 全量运行显式清除 `HTTP_ADDR`、`DATABASE_TEST_URL`、真实导入/检索/pgvector/Agent/质量采集及本地评分开关；所需缓存与测试监听经许可在沙箱外执行。本步测试未出现失败；没有用阅读代替执行，也没有把 Skip 算作通过。

本步八维度自检（不替代第 20 步的阶段总体审查）：

| 维度 | 结论、证据与处置建议 |
| --- | --- |
| 代码规范 | 通过；`authorization_gate.go:11` 有中文关键流程注释，格式、vet 通过；无需修改。 |
| 逻辑正确性 | 通过；`authorization_gate_test.go:13`、`:89` 的路径/方法矩阵及真实进程验收通过；无需修改。 |
| 异常处理 | 通过；`authorization_gate_test.go:192` 验证随机源失败安全返回 500，不泄露内部原因；无需修改。 |
| 性能问题 | 通过；`authorization_gate.go:23` 不读 body、不查业务库、不调用模型，TCP 早返回测试通过；未做容量压测，不宣称高并发性能，当前无需修改。 |
| 并发安全 | 通过；`authorization_gate_test.go:214` 的 32 并发请求与全量 race 通过，无共享请求状态；无需修改。 |
| 安全性 | 通过；`cmd/server/main.go:104` 只装配受限入口，零业务调用及响应/日志敏感标记断言通过；不是已完成身份或租户隔离，无需本步扩界。 |
| 可维护性 | 通过；`handler.go:197` 共用既有精确路径规则，复用日志和慢 body 保护，不新增框架或绕过配置；无需修改。 |
| 可测试性 | 通过；`authorization_gate_test.go:142` 含 Fake 计数正向控制，`authorization_gate_integration_test.go:23` 验证真实生产装配；旧验收明确暂停而非改成功断言，无需修改。 |

本步自检未发现必须修改的问题。已知限制与停等：

- 未执行真实 Ollama 或对话模型，本次只验证其零调用；不把本机 PostgreSQL 结果推及其他版本。
- 未重跑全量真实数据库套件，历史 `TestIntegrationStartRunDifferentConversationsSameKey` 在本轮普通/race 中因无数据库 Skip，不能据此认定已修复或不再复现。
- 登录、JWT、身份表、业务隔离仍未实施；业务关闭不是隔离通过。本机 CLI 仍仅供可信操作者，未新增用户级授权。
- 未修改本地 `.env`、开发库或启动开发服务，未提交。已完成 3/20 步，剩余 17 步；下一步仅为第 4 步“创建身份表迁移”，停等 Owner 明确确认。

原始验证结果只保存在本机临时目录，不提交到仓库：

- 普通测试：`/private/tmp/agent-v2-week4-step3.CMb9Hh/tests.jsonl`
- race：`/private/tmp/agent-v2-week4-step3.CMb9Hh/race.jsonl`
- 真实数据库与进程：`/private/tmp/agent-v2-week4-step3.CMb9Hh/gate-postgres.txt`
- 七项暂停入口：`/private/tmp/agent-v2-week4-step3.CMb9Hh/paused-tests.txt`

### 第 4 步：创建身份表迁移（2026-12-08）

交付与行为变化：

- 新增 `internal/store/migrations/0004_identity.sql`：只创建 `users`、`tenants`、`memberships`，包含非空、用户名规范化与唯一、成员联合主键、角色枚举及身份外键约束；不创建账号/团队，不建立 Token 表、触发器或级联删除，不向旧业务表新增列或外键。
- 新增 `internal/store/identity_migrations_integration_test.go`：真实 PostgreSQL 验证身份数据读回、默认值、一人多团队、合法角色变更、成员移除不改变创建者、非法约束、旧库升级、重复迁移及失败回滚。夹具仅用于测试表结构，`fixture-hash` 不是真实密码哈希，不用于登录。
- `internal/store/store_test.go`、`postgres_integration_test.go`：嵌入迁移与全量迁移断言更新为四个版本，并检查三张新表；并发迁移沿用既有锁测试。`run_document_migrations_integration_test.go` 固定验证历史 v2 -> v3，不将新增迁移混入旧版本测试范围。
- `cmd/server/main_integration_test.go`、`cmd/docs-import/main_integration_test.go`、`cmd/docs-search/main_integration_test.go`、`internal/store/document_search_integration_test.go` 的数据库快照增加三张身份表，保持零额外写入断言覆盖完整表集合。`cmd/server/main.go` 仅同步迁移注释，本步未改变生产 HTTP 装配。
- 同步 README、总体计划、前置决策与本方案；前三份历史 SQL、迁移执行框架、依赖和实际 `.env` 均未修改。

失败路径与数据边界：

- 在内存迁移副本末尾注入不存在表查询，确实执行前三张身份表 DDL 后失败；断言三张表均不存在、迁移版本仍为 3、所有旧业务数据与旧迁移记录的完整快照不变。错误只返回固定迁移失败信息，不回显注入语句。
- 成功升级和重复迁移均保留旧数据，只新增版本 4，三张新表起初为空；不要求旧 `local` 数据已有关联的身份表记录。
- 缺失父记录、重复用户名/成员、无效角色、非规范用户名和空值由对应 SQLSTATE 拒绝。每个反例使用单独事务并回滚；合法长度和标点用户名另有正向验证，不靠“全部拒绝”通过测试。
- 创建者不可变与更新时间维护是后续应用 Store 的写入契约；此步数据库只有外键/非空等行级约束，不宣称已有数据库级不可改写保护或密码安全验证。

实际验证：

| 验证 | 结果 |
| --- | --- |
| 迁移装载定向单测 | `TestEmbeddedMigrationsAreUsable`、`TestLoadMigrations*`、`TestMigrate*` 通过。 |
| 真实数据库定向迁移验收 | `go test ./internal/store -run '^TestIntegration(Identity\|Migrate\|RunDocumentMigration\|DocumentMigration)' -count=1 -v -timeout=5m` 通过；覆盖新身份迁移和旧迁移回归。 |
| 无外部数据库全量普通 / race | 两次均退出码 0；14 个有测试的包通过、2 个命令包无测试；每次 2231 条通过事件、180 条 Skip 事件（含子测试）。 |
| 本机数据库全量普通 / race | 两次均退出码 0；14 个有测试的包通过、2 个命令包无测试；每次 2632 条通过事件、16 条 Skip 事件（含子测试），无竞争报告。包含真实服务门禁、Store 与 CLI 回归。 |
| 历史 Run 并发风险 | `TestIntegrationStartRunDifferentConversationsSameKey` 在真实数据库普通/race 两轮均通过；未修改该用例或实现，不据此认定历史偶发风险已修复。 |
| `go vet ./...`、`go build ./...` | 均通过，退出码 0。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出，通过；前三份 SQL 和 `go.mod/go.sum` 无 diff。 |

上述 Go 命令使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`。全量普通/race 显式清除真实模型、pgvector smoke 与质量复核开关；数据库组仅增加 `DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable`。真实验证使用本机 PostgreSQL `17.12 (Homebrew)` 和既有 `public.vector 0.8.7`；仅创建/清理随机测试 schema，不操作开发库。测试首轮及全量均无失败，故障注入是预期失败路径断言，不是测试失败。

数据库组 16 条 Skip 包括七项明确暂停的旧业务进程验收、六项未启用的 pgvector smoke、两项未启用的真实文档模型验收、一项未启用的本地质量复核；均未计为通过。没有调用真实 Ollama 或对话模型，HTTP 上游使用 Fake，不能等同于真实模型验证。

本步八维度自检（不替代阶段总体审查）：

| 维度 | 结论、证据与处置建议 |
| --- | --- |
| 代码规范 | 通过；`0004_identity.sql:1` 有中文范围及关键约束注释，测试集中在身份迁移文件，gofmt/vet 通过；无需修改。 |
| 逻辑正确性 | 通过；`identity_migrations_integration_test.go:27`、`:72`、`:153` 覆盖正反边界、默认值、升级及旧数据保留；无需修改。 |
| 异常处理 | 通过；身份迁移故障注入确认 DDL/版本一起回滚且错误脱敏，非法数据断言 SQLSTATE；无需修改。 |
| 性能问题 | 通过；`0004_identity.sql:11`、`:38` 使用当前账号/成员查询所需的唯一与主键索引，没有额外扫描、回填旧表或重复索引；未进行容量压测，当前无需扩展。 |
| 并发安全 | 通过；`postgres_integration_test.go:177` 真实并发迁移通过，全量 race 无竞争；不把迁移并发测试当作后续账号初始化并发验收。 |
| 安全性 | 通过；参数化测试输入，迁移无真实账号/密钥，外键无级联删除，既有受限 HTTP 入口回归通过；密码校验与授权仍待实现，不扩大本步结论。 |
| 可维护性 | 通过；复用现有事务迁移框架，历史 SQL 不改，历史版本测试与最新版本测试分别维护；无需新增框架。 |
| 可测试性 | 通过；真实 PostgreSQL 正反用例、内存副本故障注入、旧表全行快照及已有身份数据重迁移断言通过，Skip 单列；无需修改。 |

本步自检未发现必须修改的问题。已完成 4/20 步，剩余 16 步；下一步仅为第 5 步“实现身份读取 Store”，停等 Owner 确认。未创建真实账号，未升级开发库，未启动开发服务，未提交；以后手动运行会迁移的 server/docs-import 入口才会对其目标库应用新迁移。

原始结果只保存在本机临时目录，不提交：

- 定向数据库验收：`/private/tmp/agent-v2-week4-step4.6YlXf4/migrations-postgres.txt`
- 普通 / race：`/private/tmp/agent-v2-week4-step4.6YlXf4/tests.jsonl`、`/private/tmp/agent-v2-week4-step4.6YlXf4/race.jsonl`
- 真实数据库普通 / race：`/private/tmp/agent-v2-week4-step4.6YlXf4/postgres-all.jsonl`、`/private/tmp/agent-v2-week4-step4.6YlXf4/postgres-race.jsonl`

### 第 5 步：实现身份读取 Store（2026-12-08）

本步改动：

- 新增 `internal/store/identity_queries.go`，集中定义账号凭据、成员角色、当前身份及三个只读方法，具体契约见第 2.1 节。
- 新增 `identity_queries_test.go`，覆盖输入边界、无连接池、取消/超时、非正预算、成员空值组合、角色校验及凭据格式化/JSON/slog 脱敏。
- 新增 `identity_queries_integration_test.go`，使用真实 PostgreSQL 隔离 schema，覆盖正常读取、不存在与空列表、精确 ID、注入式输入、禁用和成员移除、角色变更、损坏数据、数据库失败、事务提交可见性、锁等待取消/超时及并发读取。
- 同步 README、本方案、前置决策记录与总体计划；无依赖、迁移、HTTP 或 Agent 生产接线变化。

关键行为：只读用户与成员信息，不认证、不授权、不缓存角色。当前身份用单条 SQL 读取；无成员关系仍保留账号禁用状态。列表和身份不读取密码哈希，测试通过临时重命名哈希列反向验证。失败不返回部分身份或凭据，不输出原始数据库错误。密码哈希仅检查基本形状，不代替后续密码算法与参数验证。

实际验证：

| 验证 | 结果 |
| --- | --- |
| 身份定向单元测试 | `go test ./internal/store -run '^TestIdentity\|^TestMembershipColumns\|^TestUserCredentials' -count=1 -v` 通过。 |
| 身份真实数据库定向 race | `go test ./internal/store -run '^TestIntegrationIdentityRead' -race -count=1 -v -timeout=3m` 通过，七个顶层用例及其子测试均执行。 |
| 无外部数据库全量普通测试 | `go test ./... -json -count=1 -timeout=15m` 退出码 0；14 个有测试的包通过，2241 条通过事件、197 条 Skip 事件，包含子测试。 |
| 本机数据库全量 race | `go test ./... -race -json -count=1 -timeout=20m` 退出码 0；14 个有测试的包通过，2659 条通过事件、16 条 Skip 事件，包含子测试；无竞争报告。 |
| 历史 Run 并发风险 | `TestIntegrationStartRunDifferentConversationsSameKey` 本轮数据库 race 通过；未改动该实现，不宣称历史偶发风险已修复。 |
| 静态与构建 | `go vet ./...`、`go build ./...` 退出码 0；`gofmt -l cmd internal`、`git diff --check -- .` 无输出。 |

所有 Go 命令使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；全量测试清除真实模型、pgvector smoke 和质量复核开关。数据库组使用本机 `agent_v2_test` 的隔离 schema，不升级开发库。数据库 race 首次命令因连接地址未加引号而被 zsh 的通配符检查拒绝，Go 未执行；修正引号后完整执行通过，属于命令问题，不是产品失败。本步未额外运行“有数据库普通全量”或“无数据库 race 全量”，不借用前一步结果冒充本轮执行。

数据库组 16 项 Skip：七项暂停的旧业务进程验收、六项未开启的 pgvector smoke、两项真实文档模型验收、一项质量产物复核。没有调用真实 Embedding 或对话模型，其他上游使用 HTTP Fake；Skip 不算通过，Fake 不代表真实模型。未进行其他 PostgreSQL 版本或容量压测。

本步八维度自检（不替代第 20 步阶段总体审查）：

| 维度 | 结论、证据与处置建议 |
| --- | --- |
| 代码规范 | 通过；`identity_queries.go:54` 起三个读取集中维护，关键 JOIN、空值与凭据约束有中文注释，gofmt/vet 通过；无需修改。 |
| 逻辑正确性 | 通过；`TestIntegrationIdentityReads`、`TestIntegrationIdentityReadsCommittedSnapshot` 覆盖不存在/空成员、指定团队、实时角色与提交前后状态；无需修改。 |
| 异常处理 | 通过；`TestIntegrationIdentityReadFailures`、`TestIntegrationIdentityReadsRejectCorruptData`、`TestIntegrationIdentityReadsCancelAndTimeout` 验证故障分类及无部分结果；无需修改。 |
| 性能问题 | 通过；三个方法各用一条 SQL，使用已有用户名唯一索引与成员主键，无 N+1；不增加分页或缓存，容量压测未执行。 |
| 并发安全 | 通过；`TestIntegrationIdentityReadsConcurrent` 运行 24 次共享 Store 读取，全量数据库 race 无竞争；无共享可变身份缓存，无需修改。 |
| 安全性 | 通过；参数化 SQL、精确身份匹配，`TestUserCredentialsAreRedacted` 和 `TestIntegrationIdentityReadsKeepCredentialsSeparate` 验证凭据隔离；业务门禁回归通过。不得将本步读能力当成认证授权。 |
| 可维护性 | 通过；复用既有 Store、超时和安全错误约定，成员解码仅由两个真实读取复用，不建立通用身份框架；无需修改。 |
| 可测试性 | 通过；正反断言覆盖合法/损坏数据、无哈希依赖、只读全表快照、实际锁等待及恢复；测试使用隔离 schema，Skip 单列，无需修改。 |

本步自检未发现必须修改的问题。已完成 5/20 步，剩余 15 步；下一步仅为第 6 步“实现首次 Owner 初始化事务”，停等 Owner 确认。未创建真实账号、未升级开发库、未启动开发服务、未提交。

原始日志在本机临时目录 `/private/tmp/agent-v2-week4-step5.1hx3Th`，不提交：`unit.txt`、`identity-postgres.txt`、`tests.jsonl`、`race-postgres.jsonl`。

### 第 6 步：首次 Owner 初始化事务生产实现（2026-12-08）

- 新增 `internal/store/identity_bootstrap.go`：参数校验及整体脱敏、初始化事务、固定 `local`/Admin、重复与用户唯一冲突分类、独立有界回滚、提交结果未知分类。调用方负责生成用户 ID 和密码哈希，没有创建实际账号。
- 事务先锁团队表再检查初始化标记，在 READ COMMITTED 下串行初始化；不使用 UPSERT，不更新既有账号/初始 Owner，不读写旧业务表。未新增依赖、表、HTTP 路由或维护命令。
- README、总体计划、前置决策记录与本方案同步为“生产代码已实现，待补测验收”。本步未改动或新增任何测试文件。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 现有 Store 测试 | 清除 `DATABASE_TEST_URL`，运行 `go test ./internal/store -json -count=1`，退出码 0；319 条通过事件、141 条 Skip 事件（含子测试）。Skip 不算通过；现有测试未调用新增的 `BootstrapOwner`，不代表初始化行为通过。 |
| 静态检查与编译 | `go vet ./...`、`go build ./...` 均退出码 0。 |
| 格式与差异 | `gofmt -l internal/store/identity_bootstrap.go`、`git diff --check -- .` 无输出。 |
| 本步未执行 | 新增单测、初始化真实数据库验收、全量回归与 race；单测集中第 20 步，真实数据库/进程验收第 19 步。 |

上述 Go 命令使用 `env -u GOROOT GOTOOLCHAIN=local` 及指定 SDK；现有 Store 测试日志为 `/private/tmp/agent-v2-week4-step6-store.jsonl`。没有连接开发库、启动服务、调用模型或提交代码。

第 20 步待补覆盖清单：

- 输入边界、nil Store/连接池、非正预算、凭据格式化/JSON/日志脱敏。
- 首次成功：用户启用、团队创建者正确、Admin 关系正确，三表原子创建；旧业务数据全量快照不变。
- 重复与并发初始化：同/不同用户名及 ID 只有一次成功，失败者不残留账号、不覆盖密码/创建者。
- 用户 ID/用户名冲突、缺表/缺列、三个插入各自失败、约束导致提交失败，确认回滚及安全错误分类。
- 锁等待取消、Store/请求超时、提交前取消、提交响应丢失与回滚清理失败，结果未知不得误报回滚或自动重试。
- 表锁与普通身份读取兼容；初始化后读取三个身份方法得到一致结果。

当前推进到 6/20 步，剩余 14 步；第 6 步只是生产实现完成，不是专项验收通过。停等 Owner 确认，下一步仅为第 7 步“实现其他身份维护 Store”。

### 第 7 步：其他身份维护 Store 生产实现（2026-12-08）

- 新增 `internal/store/identity_writes.go`：创建用户、创建团队、设置/移除成员、设置禁用状态；输入精确校验，四角色限定，未初始化、用户/团队/成员缺失和唯一冲突分别分类。
- 五个方法共用短事务初始化检查，KEY SHARE 保护初始化标记及必要父记录，不沿用初始化的整表排他锁。成员角色 UPSERT 只更新角色及更新时间；重复设置相同角色或账号状态保留原业务时间。团队创建者没有更新路径，成员维护不自动启用用户。
- `identity_bootstrap.go` 复用身份专用提交与回滚辅助函数，保持原有提交结果未知及清理语义；出现多个实际写入使用方后才提取，不增加通用事务框架。
- 更新 README、总体计划、前置决策和本方案。未新增依赖、迁移、命令或 HTTP 路由；没有改动或新增测试文件。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 现有 Store 测试 | 清除 `DATABASE_TEST_URL`，运行 `go test ./internal/store -json -count=1`，退出码 0；319 条通过、141 条 Skip 事件（含子测试）。没有调用本步新增维护方法，不能当作维护行为验收。 |
| 静态检查与编译 | `go vet ./...`、`go build ./...` 均退出码 0。 |
| 格式与差异 | 两个改动 Go 文件的 `gofmt -l` 及 `git diff --check -- .` 无输出。 |
| 未执行 | 新增专项测试、真实数据库维护验收、全量回归与 race。新增单测留到第 20 步，真实数据库/进程验收留到第 19 步。 |

Go 命令使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；日志为 `/private/tmp/agent-v2-week4-step7-store.jsonl`。本步无失败测试，Skip 单独记录；未升级开发库、创建实际账号、启动服务或提交。

第 20 步待补覆盖清单：

- 五个入口的合法/非法输入、凭据脱敏、取消、超时、nil Store/连接池和非正预算。
- 未初始化时全部拒绝且零写入；正常维护成功，各自只改变目标记录；创建团队不隐式赋权。
- 重复用户 ID/用户名、重复团队及覆盖 `local` 请求失败；未知创建者、用户、团队和成员关系分类正确。
- 四种角色新增/切换、移除/恢复，禁用/启用恢复；重复相同值时业务时间不变，创建时间、密码、用户名、团队创建者与旧业务快照不变。
- 同一成员并发设置/删除、同用户并发启停、重复创建并发；KEY SHARE 与状态更新兼容，无整表串行瓶颈。
- 数据库缺表/缺列、写入失败、提交结果未知、取消及回滚清理失败；失败无部分结果或敏感错误，已提交状态由读取方法立即可见。
- 复测 BootstrapOwner，确认共用提交/清理逻辑提取未改变原有行为。

当前推进到 7/20 步，剩余 13 步；第 6～7 步均为生产实现完成、待补测验收。停等 Owner 确认，下一步仅为第 8 步“实现密码生成与验证”。

### 第 8 步：密码生成与验证生产实现（2026-12-08）

- 新增 `internal/auth/password.go`：用户名规范化、密码范围校验、Argon2id 生成/严格验证、固定安全错误及占位计算。模块不依赖 Store/HTTP，不提供弱随机配置、可变计算参数或算法回退。
- PHC 格式固定为 `$argon2id$v=19$m=19456,t=2,p=1$盐$输出`；先限制长度和参数，再严格解码盐/输出，拒绝非规范 Base64 后才执行计算。密码字节原样使用，用户名先检查 ASCII 再转小写。
- 生成使用系统安全随机源，随机读取失败不回退、不回显原始原因；校验使用恒定时间比较。占位编码为合成值，只完成同参数计算并丢弃比较结果，不代表真实账号或认证成功。
- `go.mod/go.sum` 只引入已确认的 `x/crypto v0.55.0` 与 `x/sys v0.47.0`；Go 保持 1.25.1。依赖下载首次因缓存写权限被沙箱阻止，经授权下载成功，不属于产品测试失败。没有更新其他依赖版本。
- 同步 README、总体计划、前置决策和本方案；没有新增或调整测试，没有接账号命令、登录、Token、限流或数据库操作。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除数据库及真实模型/质量复核开关，执行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`，退出码 0；14 个有测试的包通过，2241 条通过事件、197 条 Skip 事件（含子测试）。 |
| 新 auth 包 | 当前无测试；本轮只编译，不代表生成、校验或占位计算已实际验收。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | `gofmt -l internal/auth`、`git diff --check -- .` 无输出；依赖 diff 未包含额外版本升级。 |
| 未执行 | 密码专项测试、race、真实数据库、真实模型或完整登录流程；新增单测统一第 20 步。 |

Go 命令使用指定 SDK、`env -u GOROOT GOTOOLCHAIN=local`。全量日志为 `/private/tmp/agent-v2-week4-step8-tests.jsonl`。Skip 不算通过，既有 Fake 回归不代表真实外部验收。未生成或存储真实账号凭据、未升级开发库、未启动服务、未提交。

第 20 步待补覆盖清单：

- 用户名规范化：长度边界、大小写、首尾空白、内部空白/控制字符、非法 UTF-8、非 ASCII 映射风险，以及与 Store 规范化输入约束一致。
- 密码：15/128 码点与 512 字节边界、中文、多字节字符、首尾空白原样保留、不同 Unicode 表示不自动归一化及非法 UTF-8。
- 使用真实 Argon2id 验证正确/错误密码、固定参数与独立参考结果、同密码不同随机盐、可控随机源短读/失败及错误脱敏。
- 损坏哈希：错误算法/版本/成本、字段缺失或多余、错误长度、填充/换行/URL-safe 字符、非规范末尾位；确认拒绝不会触发由存储参数指定的高成本计算。
- 占位计算成功、非法密码拒绝、永不返回认证成功；第 14 步接线后确认不存在账号不能跳过计算或误登录。
- 并发调用与依赖 race 回归；第 13～14 步确认额度直到同步计算结束才释放，取消请求不能留下未计数的后台计算。

当前推进到 8/20 步，剩余 12 步；第 6～8 步均待补测验收。停等 Owner 确认，下一步仅为第 9 步“提供账号初始化与创建命令”。

### 第 9 步：账号初始化与创建命令生产实现（2026-12-08）

- 新增 `cmd/auth-admin/main.go`，只支持 `bootstrap -username ... -tenant-name ...` 和 `create-user -username ...`。复用账号规范化、密码组件和 Store，不新增依赖或迁移。
- 密码只取进程环境，输入/帮助在配置和联网前处理；哈希在事务外生成，用户 ID 使用 16 字节安全随机数的十六进制编码。共用配置仍校验 HTTP/模型参数，但不创建模型客户端、不请求模型。
- 命令不会迁移数据库、不会覆盖重复初始化/账号；成功仅输出状态及用户 ID。固定安全诊断保留冲突、未初始化、提交未知、取消与超时类别，提交成功后的输出错误明确提示先核对状态。
- 更新 README、`.env.example` 及计划进度。未新增测试文件，未运行实际初始化或建账号；第 10 步的团队/成员/状态命令未实现。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除数据库、密码和真实模型/质量复核开关，执行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试）。新增命令包无测试，不将编译当作写库验收。 |
| 帮助进程 | 移除 `AUTH_ADMIN_PASSWORD` 后 `go run ./cmd/auth-admin -help` 退出码 0，输出固定用法；不读密码/配置、不联网。 |
| 缺少密码拒绝进程 | 移除 `AUTH_ADMIN_PASSWORD` 后执行 `create-user -username example-user`，退出码 1，固定提示环境变量必需；为预期拒绝，不是产品测试失败，不进入配置加载和写库。 |
| 静态、构建及格式 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 退出码 0；gofmt 已执行，`git diff --check -- .` 无输出。 |
| 未执行 | 账号命令专项单测、真实数据库账号写入、race、模型调用。新增单测留第 20 步，真实数据库/进程联合验收留第 19 步。 |

Go 命令使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`，已有回归日志为 `/private/tmp/agent-v2-week4-step9-tests.jsonl`。同步 stdout/stderr 写入沿用现有导入 CLI 的方式，未提供阻塞输出的强制超时，不把数据库预算描述为覆盖所有输出耗时。未升级开发库、未创建真实账号、未启动服务、未提交。

第 20 步待补覆盖：

- 两命令的成功链路、规范化用户名、真实密码哈希验证、用户 ID 形状及仅输出安全字段。
- 帮助、缺失/未知/重复/位置参数、误传密码参数；非法输入不联网、不回显任何参数值。
- 只有 `.env` 密码仍拒绝、进程缺失/空值/非法密码拒绝、首尾空白保留；配置错误不泄露 DSN 或其他配置。
- 缺表不自动迁移、未初始化拒绝创建、重复初始化/用户名及事务失败；三表状态和旧业务快照、未知提交不自动重试。
- SIGINT/SIGTERM、哈希前后及连接/写入取消、随机源故障；提交成功后输出失败/短写、stderr 失败与退出码语义。

当前推进到 9/20 步，剩余 11 步；新增流程待补测验收。停等 Owner 确认，下一步仅为第 10 步“补齐团队、成员及状态维护命令”。

### 第 10 步：团队、成员及状态维护命令生产实现（2026-12-08）

- 修改 `cmd/auth-admin/main.go`，同一入口接入 `CreateTenant`、`SetMembership`、`RemoveMembership`、`SetUserDisabled`。原 `bootstrap/create-user` 参数及成功输出保留；密码读取、哈希与随机用户 ID 只在这两个命令执行。
- 按子命令注册参数，统一拒绝重复项；ID 精确传递，角色限定四值，状态限定 enabled/disabled 且必填。用户、团队、成员缺失和身份冲突输出固定分类，不回显参数。
- 成员/状态设置成功表示目标状态已设置，不保证有实际变化；创建团队不自动赋权，禁用不移除成员。只供可信本机操作者调用，不实现普通 Admin 授权。
- 同步 README 的六种命令、`.env.example` 的密码适用范围以及三份计划进度；不改 Store、密码模块、依赖、数据库结构或 HTTP。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除数据库、密码及真实模型/质量复核开关，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试）。auth-admin 仍无测试，不能当成新维护功能验收。 |
| 帮助进程 | `go run ./cmd/auth-admin -help` 退出码 0，列出六种命令及密码范围；不联网。 |
| 缺失状态拒绝 | `set-user-status -user-id example-user` 退出码 1，固定提示必须 enabled/disabled，在配置加载前拒绝。 |
| 非法角色拒绝 | `set-membership -user-id example-user -tenant-id example-team -role invalid` 退出码 1，固定提示四种角色，在配置加载前拒绝。 |
| 无密码团队命令 | 移除 `AUTH_ADMIN_PASSWORD`，设置 `HTTP_ADDR=invalid` 后执行合法 `create-tenant` 参数；退出码 1，报配置加载失败而非缺密码。配置失败阻止联网，没有执行写库。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0；gofmt 检查和 `git diff --check -- .` 无输出。 |
| 未执行 | 新命令专项单测、真实数据库维护成功/失败路径、race；单测第 20 步补齐，真实数据库/进程验收第 19 步执行。 |

拒绝探针的退出码 1 是预期结果，不属于产品测试失败。Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`，回归日志为 `/private/tmp/agent-v2-week4-step10-tests.jsonl`。同步输出阻塞限制沿用第 9 步。没有新增或改动测试文件，没有升级开发库、创建实际数据、启停真实账号、启动服务或提交。

第 20 步待补覆盖：

- 六命令各自必填参数、未知/重复/跨命令参数与位置参数；帮助不读取环境或联网，非法值不回显。
- 新四命令在密码缺失、空值及非法值时仍走正常维护分支，不调用哈希或随机 ID 生成；旧两命令仍要求有效密码。
- 创建团队、四角色设置/修改、成员移除/恢复、账号禁用/恢复；非初始化、未知用户/团队/成员和重复团队分类正确。
- 原账号命令回归、固定 JSON 输出及无变化设置语义；Store 错误、取消/超时、未知提交、输出失败/短写和脱敏。
- 真实数据库确认初始 Owner、团队创建者、密码及旧业务记录不被改写；普通团队 Admin 授权仍不在本机 CLI 验收范围。

当前推进到 10/20 步，剩余 10 步；新增流程待补测验收。停等 Owner 确认，下一步仅为第 11 步“增加 JWT 配置”。

### 第 11 步：JWT 配置生产实现（2026-12-08）

- 新增 `internal/auth/config.go` 的 `JWTConfig` 和格式校验：标准带填充 Base64、恰为 32 字节、规范编码；Issuer/Audience 为非空有效 UTF-8 且无控制字符。错误不携带配置原值；整体 fmt/Go 格式化及 JSON 脱敏，仍禁止单独记录密钥字段。
- 新增 `internal/config/jwt.go` 的显式 `LoadJWT()`，复用现有环境/.env 优先级与修剪规则。Secret 无默认值；Issuer/Audience 默认 `agent-v2`/`agent-v2-api`；校验失败返回零值配置。没有修改通用 `Load` 或现有 Config 结构。
- `.env.example` 新增空 Secret 和两个默认值；README 说明手动安全生成方式、当前入口尚不要求 JWT、第 16 步装配时必须校验。不生成真实密钥，不增加 Token 库或其他依赖。
- 同步总体计划及前置决策记录；未改动生产 server/CLI 接线、Store、数据库或测试文件。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试）。原配置默认值与已有 CLI 组件回归通过。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | 新增文件 `gofmt -l`、`git diff --check -- .` 无输出。 |
| 未执行 | JWT 配置专项单测、race、真实数据库/模型、认证服务器启动拒绝验收；当前入口尚未接 JWT，不能用已有测试证明新校验已验收。 |

Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；回归日志为 `/private/tmp/agent-v2-week4-step11-tests.jsonl`。数据库及外部验证 Skip 不算通过；本轮没有失败测试。未读取或改写本地 `.env`、生成真实密钥、升级开发库、创建账号、启动服务或提交。

第 20 步待补覆盖：

- 进程环境优先于 `.env`、空进程值遮蔽文件值、默认 Issuer/Audience、首尾空白、配置文件缺失及解析失败。
- Secret 缺失/空值、长度偏差、无填充/URL-safe/错误填充/换行/非规范末尾位、解码后非 32 字节；固定错误不泄露任何输入。
- Issuer/Audience 空白、控制字符、非法 UTF-8；校验失败返回零值，无部分配置。
- JWTConfig 值和指针的 fmt、Go 格式化、JSON 与 slog 脱敏，直接构造配置的 Validate 一致性。
- 通用 Load 和原 CLI 在缺失/非法 JWT 值时不要求认证配置；第 16 步接线后认证服务器必须拒绝缺失/非法配置，不能引入绕过开关。

当前推进到 11/20 步，剩余 9 步；新增功能待补测验收。停等 Owner 确认，下一步仅为第 12 步“实现 Token 签发与验证”。

### 第 12 步：Token 组件生产实现（2026-12-08）

- 新增 `internal/auth/token.go`，通过已确认的 `github.com/golang-jwt/jwt/v5 v5.4.0` 签发和验证；本步仅增加该直接依赖与校验和，没有升级传递依赖。
- `NewTokenManager` 验证配置并持有私有密钥副本；`Sign` 固定 HS256、`iat=nbf`、`exp=iat+3600`。`Verify` 限制编码和 4 KiB 大小，校验签名、算法、Issuer/Audience、身份及必需整数时间，拒绝非法关系或超过 1 小时的时长。
- 验证只返回用户/团队身份，不写入角色、不读取数据库、不进行授权。每次验证独立解析器与 Claims；生产时钟为 `time.Now`，私有构造支持后续确定性测试。
- 错误不泄露凭证或底层解析内容；组件和身份整体格式化脱敏，身份 JSON 脱敏。Claims JSON 用于签名，原始 Token 字符串属于敏感数据，均禁止写入日志。
- 同步 README、总体计划及前置决策；未改动 HTTP、server、Store 或测试，没有生成真实密钥或账号。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关后，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试），无失败。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | `gofmt -l internal/auth/token.go`、`git diff --check -- .` 无输出。 |
| 未执行 | 新增 Token 专项测试、race、真实数据库/模型、登录或重启验收；已有回归不能证明新增签发/验签逻辑已验收。 |

Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；回归日志为 `/private/tmp/agent-v2-week4-step12-tests.jsonl`。Skip 不算通过。没有读取或修改本地 `.env`、升级开发库、启动服务或提交。

第 20 步待补覆盖：

- 真实 HS256 正常签发/验签、仅返回身份、不包含角色；签发整秒与固定 3600 秒时长。
- 精确过期边界、未来 iat/nbf、缺失/null/浮点/字符串时间、非法时间关系和超出 1 小时或日历范围。
- 篡改、错误密钥/发行者/受众、缺失身份、none/HS384/非对称算法混淆、编码字符与 4 KiB 边界。
- 无效配置、空组件/时钟、非法签发身份、过长结果、失败返回零身份；错误及整体格式化脱敏。
- 可控时钟、并发与 race、同密钥重新构造可验签、更换密钥拒绝；后续集成覆盖当前数据库权限检查。

当前推进到 12/20 步，剩余 8 步；新增功能待补测验收。停等 Owner 确认，下一步仅为第 13 步“实现有界登录保护”。

### 第 13 步：有界登录保护生产实现（2026-12-08）

- 新增 `internal/auth/login_guard.go`，提供 `NewLoginGuard`、`Acquire` 与 `LoginLimitError.RetryAfter`；沿用 `NormalizeUsername`，不新增通用限流框架、环境变量或依赖。
- 互斥锁内清理过期记录，并依次登记全局、账号次数及并发名额。滚动窗口固定 60 秒，全局 60 次、每账号 5 次；账号最多 60 个，每条时间戳切片容量有界，键独立复制避免保留较大原始请求字符串。
- 最多同时放行 2 个验证流程，不排队；限流返回向上取整的重试秒数，并发满返回 1 秒。已登记次数不因后续拒绝、失败或取消而退还。
- `Acquire` 登记前检查取消；成功返回通过 `sync.OnceFunc` 保护的释放函数。取消不自动释放，调用方必须 defer 并同步完成密码计算；第 14 步负责连接实际登录和计算前后取消检查。
- 同步 README、总体计划及前置决策。未改测试、HTTP、服务器或 Store，未接入真实登录。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关后，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试），无失败。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | `gofmt -l internal/auth/login_guard.go`、`git diff --check -- .` 无输出。 |
| 未执行 | 登录保护专项单测、race、真实数据库/模型或 HTTP 验收；已有回归不覆盖新增限流及并发保护，不能称为专项验收通过。 |

Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；回归日志为 `/private/tmp/agent-v2-week4-step13-tests.jsonl`。Skip 不算通过。未读取或修改本地 `.env`、升级开发库、创建真实账号/密钥、启动服务或提交。

第 20 步待补覆盖：

- 可控时钟验证滚动窗口、刚满 60 秒的过期边界、亚秒等待向上取整、全局第 61 次与账号第 6 次拒绝。
- 大小写及首尾空白使用同一账号额度；非法账号不登记，限流错误及组件格式化不泄露账号。
- 账号拒绝仍占全局次数，并发拒绝仍占两层次数；成功、失败与后续取消不返还窗口额度。
- 大量不同账号下全局最多 60 个记录、账号最多 60 项且各自最多 5 个记录；跨窗口清理，过期键被删除。
- 用同步信号验证仅两次并发进入、第三次立即拒绝、重复/并发释放仅生效一次、失败 defer 释放；窗口过期不能释放仍在计算的名额。
- 请求进入前及等待临界区时取消不占额度；取得名额后取消不提前释放，计算完成后才可进入下一请求。结合第 14 步验证真实调用方所有返回路径。
- 并发 Acquire/释放的 race、空组件拒绝、独立进程实例额度重置。测试不依赖睡眠碰时序。

当前推进到 13/20 步，剩余 7 步；新增功能待补测验收。停等 Owner 确认，下一步仅为第 14 步“串联登录服务与团队选择”。

### 第 14 步：登录服务生产实现（2026-12-08）

- 新增 `internal/auth/login.go`：输入规范化与校验 -> 共享 LoginGuard -> 账号读取 -> 真实密码验证 -> 本人成员列表 -> 团队选择 -> Token 签发。只依赖两个 Store 读取方法和一个签发方法，不新增数据库查询或依赖。
- 不存在账号使用占位哈希，匹配结果不能授予身份；禁用账号仍计算存储哈希后统一拒绝。未验证密码前不读取团队列表；损坏哈希与数据库故障返回保留原因的安全操作错误。
- 支持单团队自动选择、多团队未选返回选择错误和本人列表、指定团队精确匹配；零团队和未加入团队拒绝，选项和错误不携带 Token。成员列表读取时用户已删除也统一拒绝登录。
- 登录成功返回凭证、用户 ID、规范化用户名和成员快照；输入/结果整体格式化与 JSON 脱敏，错误只含固定操作名。后续 HTTP 显式映射响应，不直接序列化内部结构。
- 取得并发名额立即 defer 释放，计算同步完成；取消检查覆盖查询、计算与签发前后，签发期间取消丢弃 Token。没有后台计算，不提前归还额度。
- 更新 `password.go` 包说明以反映认证服务的 Store 依赖，同步 README、总体计划及前置决策；没有改动 Store、HTTP、服务器接线或测试。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关后，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试），无失败。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | `gofmt -l internal/auth/login.go internal/auth/password.go`、`git diff --check -- .` 无输出。 |
| 未执行 | 新增登录流程专项测试、race、真实数据库/HTTP/模型验收；已有回归不覆盖本步新增登录链，不能称为专项验收通过。 |

Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；回归日志为 `/private/tmp/agent-v2-week4-step14-tests.jsonl`。Skip 不算通过。没有读取或修改本地 `.env`、升级开发库、创建真实账号/密钥、启动服务或提交。

第 20 步待补覆盖：

- Fake Store + 真实密码及 JWT：单团队自动登录、多团队明确选择、规范化账号查询、签发身份及返回角色一致；验证失败不能调用签发。
- 多团队待选择只返回本人列表，选项切片与依赖不共享；零团队、未加入团队、精确 ID 匹配，错误不能夹带部分身份或 Token。
- 不存在账号确实执行占位计算且不能登录；禁用账号/错误密码统一错误且不查团队；损坏哈希与普通不匹配分类不同。
- 两次 Store 调用的故障与超时、读取成员前账号被删除、签发失败；errors.Is/As 保留原因而错误文本不泄露原始敏感值。
- 限流拒绝不触达 Store/密码/签发，成功、失败、待选择及取消均释放名额，不退窗口次数。
- 用私有校验函数与同步信号验证计算期间取消仍持有名额，计算完成返回取消且不查团队/签发；签发前取消不调用，签发期间取消丢弃结果。
- 输入非法不查库、不消耗次数；整体 fmt/Go/JSON 脱敏、空服务拒绝及共享服务的并发/race。正常成功流程不使用 Fake 密码或 Fake 签名代替算法验证。

当前推进到 14/20 步，剩余 6 步；新增功能待补测验收。停等 Owner 确认，下一步仅为第 15 步“实现当前身份服务”。

### 第 15 步：当前身份服务生产实现（2026-12-08）

- 新增 `internal/auth/identity.go`：`IdentityService.Authenticate` 先调用 Token 验签，再调用已有 `GetUserIdentity` 查询当前账号及指定团队成员。输入不接受外部用户/团队覆盖，无权限缓存，无签发或刷新。
- 无效凭证、用户不存在或禁用统一返回 `ErrUnauthenticated`；禁用优先于成员缺失，成员缺失返回 `ErrTenantAccessDenied`。其他依赖故障保留操作及可解包原因，不能误判为普通 401/403。
- 校验 Store 返回的用户与团队匹配签名身份；成功复制成员值返回当前用户名、团队及角色，不泄露原 Token。所有错误返回零身份，取消检查覆盖验签和查询前后。
- 不增加 SQL、迁移、依赖或配置；只同步 README 与进度文档，不改 HTTP/服务器，不创建身份 Context。权限变化在下一次检查生效，恢复后旧 Token 仍须验签通过才可使用。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关后，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试），无失败。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | `gofmt -l internal/auth/identity.go`、`git diff --check -- .` 无输出。 |
| 未执行 | 当前身份专项单测、race、真实数据库/HTTP/模型验收；已有回归不覆盖新增身份服务，不等于专项验收通过。 |

Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；回归日志为 `/private/tmp/agent-v2-week4-step15-tests.jsonl`。Skip 不算通过。本步未修改本地 `.env`、升级开发库、创建真实账号/密钥、启动服务或提交。

第 20 步待补覆盖：

- Fake Store + 真实 JWT：成功身份、四种当前角色；每次调用重新查询，角色变化不沿用旧角色，查询参数只来自签名身份。
- 空/非法/过期 Token 拒绝且 Store 零调用；用户不存在/禁用统一拒绝，禁用且无成员仍优先认证拒绝。
- 移除成员返回团队访问拒绝；恢复成员或账号后同一未过期 Token 恢复成功，过期后即使恢复也拒绝。
- Store 返回错误用户/团队时内部错误拒绝，不将依赖错误归为 401/403；数据库超时、取消、验签组件未初始化等错误保持可分类及零身份。
- 取消发生在调用前、验签期间、数据库查询期间均丢弃结果；正常验签后仅一次身份查询。
- 返回成员值不共享 Store 指针；结果/服务/错误整体格式化和结果 JSON 脱敏，错误原因不得直接记录。
- 空组件、并发读取与 race；只使用确定性同步信号，不以睡眠模拟权限变化或取消。

当前推进到 15/20 步，剩余 5 步；新增功能待补测验收。停等 Owner 确认，下一步仅为第 16 步“接入登录 HTTP”。

### 第 16 步：登录 HTTP 生产接线（2026-12-08）

- 新增 `internal/httpapi/login.go`：严格 JSON 字段类型解码、登录服务调用、成功/选择团队 DTO 和稳定错误映射；复用请求 ID、请求体上限、5 秒连接读取 deadline、唯一结束日志与未读 body 关闭逻辑。登录成功及错误均 no-store。
- `handler.go` 增加共享登录路径识别及最小登录依赖；`authorization_gate.go` 在关闭未读 body 之前分发登录，其他业务始终拒绝。旧 NewRestrictedHandler 仅保留为无登录依赖的门禁回归组件，不作为生产启动失败兜底。
- `cmd/server/main.go` 强制 LoadJWT/构造 TokenManager，失败在数据库连接/迁移之前退出；迁移后装配共享 LoginGuard/LoginService 和 NewAuthenticationHandler，不构造 Agent、模型或 Searcher。`/auth/me` 尚未接线。
- 更新 `internal/config/jwt.go` 注释、`.env.example`、README 及进度文档。没有改测试、Store、迁移、模型调用或依赖，没有创建真实账号、密钥或修改本地 `.env`。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有全量普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关后，运行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试），无失败。包含旧门禁组件回归，不代表新登录 HTTP 已验收。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | 本步 Go 文件 `gofmt -l`、`git diff --check -- .` 无输出。 |
| 未执行 | 登录 HTTP 专项单测、race、真实数据库/服务进程/模型验收；未运行实际服务，也未用 Fake 冒充真实登录验收。 |

Go 使用指定 SDK 和 `env -u GOROOT GOTOOLCHAIN=local`；回归日志为 `/private/tmp/agent-v2-week4-step16-tests.jsonl`。Skip 不算通过。没有新增 Skip 或修改旧断言；已有真实进程门禁测试尚缺 JWT 配置且仍预期登录 404，需在第 19～20 步按新行为更新，不能把普通回归通过描述为该测试已通过。

第 20 步待补覆盖：

- Fake 身份 Store + 真实密码/JWT 串联 HTTP 成功、单/多团队选择、401/403/409、429 Retry-After；校验响应字段及选择结果无 Token。
- 严格 JSON 的缺失/null/类型错误、未知/重复/大小写字段、尾随值、UTF-8、16 KiB 边界，405 Allow、415；输入失败不调用登录服务。
- 全部状态的 no-store、request ID、唯一结束日志、敏感值不出现在错误或日志；随机源失败、500 分类、不直接序列化内部结构。
- 5 秒总预算覆盖真实 TCP 慢 body、读取失败、客户端取消、计算/签发后超时不回传 Token；未读取 body 的早返回不阻塞。
- 缺失/非法 JWT 拒绝服务器启动且不连接数据库；合法配置时无模型仍能装配登录，旧业务始终 503，当前身份路径本步仍 404。
- 第 19 步真实进程验收更新历史门禁夹具的签名配置和登录路由断言；第 20 步补齐对应单测，不删除旧业务零调用和日志安全断言。

当前推进到 16/20 步，剩余 4 步；新增功能待专项和真实验收。停等 Owner 确认，下一步仅为第 17 步“接入当前身份 HTTP”。本步未提交。

### 第 17 步：当前身份 HTTP 与最终认证装配（2026-12-08）

- 新增 `internal/httpapi/identity.go`，严格提取唯一 Bearer 凭证，调用 Authenticate，成功后通过私有 Context 键传递身份并显式构造响应；请求参数/Cookie 不作为凭证来源或覆盖已签名身份。失败不把身份放入 Context。
- 复用 GET 请求的 request ID、no-store、结束日志、方法及 body 检查；认证构造固定 5 秒查询预算。带 body 请求不读取，直接拒绝并关闭连接，不等待慢 body。
- 登录与当前身份共享安全错误映射及用户/团队 DTO；401 UNAUTHENTICATED 带 Bearer challenge，403 成员拒绝，500 内部错误，504 超时，取消不写响应。没有刷新 Token、缓存权限或业务授权放行。
- `NewAuthenticationHandler` 移至认证分发文件并强制接收两种认证服务；服务器以同一 Store/TokenManager 构造 IdentityService。仅开放健康、登录和当前身份，其他业务始终 503；保留无认证独立门禁组件的回归行为。
- 未改测试、Store、迁移、依赖或真实配置，未启动服务、生成账号/密钥或提交。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 已有普通回归 | 清除 JWT、数据库、密码及真实模型/质量复核开关后，执行 `go test -mod=readonly ./... -json -count=1 -timeout=15m`；退出码 0，14 个有测试包通过，2241 条通过、197 条 Skip 事件（含子测试），无失败。 |
| 静态与构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式与差异 | 本步 Go 文件 `gofmt -l`、`git diff --check -- .` 无输出。 |
| 未执行 | 新认证路由专项单测、race、真实数据库/进程/模型验收。旧组件回归不能证明两个新认证 HTTP 已验收；历史真实进程夹具仍待适配。 |

使用指定 Go SDK、`env -u GOROOT GOTOOLCHAIN=local`；日志 `/private/tmp/agent-v2-week4-step17-tests.jsonl`。没有将 Skip 算作通过。

第 20 步追加覆盖：

- Authorization 缺失/重复/大小写键重复、空值、多个合并值、错误 scheme、额外空白、换行、非法字符和 4 KiB 边界；Bearer scheme 大小写兼容。非法头不得调用认证服务。
- 仅 query/cookie 提供 Token 仍 401；合法头加伪造 user_id/tenant_id 参数、身份请求头或已有 Context 身份，也必须按实际认证结果返回。
- 200 精确响应字段、无凭证/密码/哈希；401 challenge、403、500、504、取消、405 Allow、body 拒绝、no-store、唯一结束日志和敏感值不泄露。
- 私有 Context 只在成功后填充；响应步骤缺少该键时拒绝，不回退外部数据；结果与 Store 指针不共享。
- 真实 TCP 慢 body 不阻塞错误响应、数据库操作受 5 秒预算限制；并发与 race 留最后一步。
- 生产装配缺任一认证依赖拒绝；无模型可使用认证，持有有效 Token 的旧业务请求仍 503；历史真实进程测试更新 JWT 和两个认证路由断言。

### 第 18 步：完整 Debug 用例设计（2026-12-08）

本节是已完成的设计，不是已实现/已通过的测试。第 20 步才创建测试文件。

#### 主用例

- 计划文件：`internal/httpapi/authentication_flow_test.go`，同包 `httpapi`。
- 用例名：`TestAuthenticationDebugFlow`，可在 IDE 直接 Debug。计划命令：`go test ./internal/httpapi -run '^TestAuthenticationDebugFlow$' -count=1 -v`（现在没有该用例，不能用“无测试可运行”的退出码冒充通过）。
- 使用 `httptest.NewRecorder` 直接调用真实 NewAuthenticationHandler，经过真实路由、解码、LoginService、LoginGuard、密码/JWT 及 IdentityService；不替换核心算法为 Fake。
- Fake 只实现三种身份读取方法，以互斥锁保护用户/成员状态、操作计数及查询参数；返回成员/列表副本，提供明确的状态修改方法。业务 Store 与模型不注入。
- 使用合成用户名/密码/团队、测试专用固定 32 字节密钥，绝不读取 `.env` 或真实凭据。密码运行时通过真实 HashPassword 生成；盐随机但断言不比较哈希字面值，匹配行为确定。
- 一名用户有 A/B 两团队，分别 Admin/Viewer；团队 C 不属于该用户。正常 HTTP 主流程在 1 小时有效期内完成，不等待时间推进、不以 sleep 测过期；精确时间另见下节。

| 顺序 | 请求/状态变化 | 必须断言 |
| --- | --- | --- |
| 1 | 错密码登录 | 401；只读账号并做密码验证，不读成员，不返回 Token。 |
| 2 | 正确密码，不选团队 | 409；只返回 A/B 的 id/name，无 C，无 Token；成员读取在密码通过之后。 |
| 3 | 正确密码选择 C | 403；无团队列表和 Token，不能泄露 C 是否存在。 |
| 4 | 正确密码选择 A | 200；Bearer/3600、用户和 A/Admin 正确，Token 可由同一真实管理器验签为该用户/A。保存 Token A，不打印。 |
| 5 | 用 Token A 请求 /auth/me，并带伪造 B 的参数/身份头 | 200，仍为 A/Admin；Store 查询参数严格为签名中的用户/A，Context 身份与响应一致。 |
| 6 | 移除 A 成员，重用 Token A | 403；证明没有权限缓存。 |
| 7 | 恢复 A 为 Developer，重用 Token A | 200，角色为 Developer 而非登录时 Admin。 |
| 8 | 禁用用户，重用 Token A | 401；同时移除成员时仍优先 401；不返回旧身份。 |
| 9 | 恢复账号及 A 成员，重用 Token A | 200；未修改、刷新或重新签发 Token。 |
| 10 | 用正确密码选择 B（第五次登录尝试） | 200，Token B 仅绑定 B/Viewer；Token A 再查仍绑定 A。次数不超过账号窗口额度，避免主流程意外被限流遮蔽。 |
| 11 | 将 Token A 负载中的 tenant_id 改成 B，保留原签名 | 401，Store 零新增调用；验证断言确实能发现篡改，而非只改未生效的编码位。 |
| 12 | 只用 Cookie/query 携带 Token；重复 Authorization | 401，Store 零新增调用。合法头的正向成功请求仍需通过，不能以全部拒绝作弊。 |
| 13 | 带 Token A 访问旧业务路径 | 503 AUTHORIZATION_NOT_READY，不触发认证查询、业务 Store 或模型。 |

每个请求断言 no-store、响应 request_id 与头一致、恰好一条结束日志；401 当前身份带 WWW-Authenticate。扫描日志不得含合成用户名/密码、Token、密钥、团队名或注入错误标记。成功响应允许协议要求的身份/Token，错误响应不允许；409 仅放行明确的本人选项。

#### 精确时间与故障用例

- `internal/auth/identity_test.go` 中的 `TestIdentityLifecycleWithControlledClock` 使用同包私有 `newTokenManager` 和确定性时钟，同一 Token 验证有效、成员移除/恢复、禁用/恢复和角色变化；设置到 `iat+3599s` 成功、`iat+3600s` 拒绝且不查库，不使用 sleep。
- Token 模块单测负责未来 iat/nbf、过长时长、必需 Claims、算法/密钥/Issuer/Audience 及编码边界。HTTP 主流程不为这些测试增加公开时钟参数。
- HTTP 参数化用例单独覆盖零/单团队、输入非法、超时、取消、Store/签发/请求 ID 故障和限流；不把所有失败塞入共享状态主流程。
- 取消/并发用同步通道控制密码计算和 Fake 查询，确认计算结束前名额不释放；LoginGuard 同包使用私有时钟测试滚动窗口，race 检查共享状态。
- 单独验证重建同密钥 TokenManager 仍能验签、更换密钥拒绝；进程重启及 PostgreSQL 行为仅由第 19 步真实验收证明。

#### Debug 断点与补测索引

建议按顺序设置函数断点：`serveLogin` -> `LoginService.Login` -> `LoginGuard.Acquire` -> `VerifyPassword` -> `selectLoginMembership` -> `TokenManager.Sign` -> `serveIdentity` -> `bearerToken` -> `IdentityService.Authenticate` -> Fake `GetUserIdentity` -> `writeIdentity`。私有 Context 可在 `identityFromContext` 查看；不要在调试输出中打印凭据。

| 范围 | 第 20 步需补齐内容 |
| --- | --- |
| 第 6～7 步 | Owner 初始化和维护事务、约束、并发、回滚与错误分类；保留真实数据库与普通测试边界。 |
| 第 8～10 步 | 真实密码算法、参数/损坏编码、脱敏；维护 CLI 参数、联网前拒绝、身份生成及失败返回。 |
| 第 11～12 步 | 配置优先级/密钥格式/脱敏；JWT 真实算法、时间、字段、大小与错误分类。 |
| 第 13 步 | 窗口边界、全局/账号计数、状态上限、并发和释放，使用可控时钟与信号。 |
| 第 14～15 步 | 登录团队分支与取消；当前身份生命周期、不缓存、签名身份绑定、零结果与操作错误。 |
| 第 16～17 步 | 两个 HTTP 接口的成功/失败、安全响应、慢请求体、请求预算、身份 Context、生产装配及门禁。 |

以上索引不替代各实施记录的详细待补清单。Fake 通过不等于 PostgreSQL 通过，真实密码/JWT 通过也不等于 HTTP 进程或完整业务隔离通过。

Owner 随后授权合并执行第 19、20 步，结果如下。不操作实际 Owner 账号或开发库，不自动提交。

### 第 19～20 步：真实验收、集中补测与总体审查（2026-12-08）

#### 交付与改动文件

本轮不修改生产契约、生产代码、依赖或迁移，只新增测试、适配历史验收夹具并更新真实状态：

- `internal/auth/{password,token,login_guard,login,identity}_test.go`：密码参数及输入边界、JWT 编码/Claims/时间、登录额度、取消、团队选择、当前身份生命周期和安全错误。
- `internal/config/jwt_test.go`：密钥必需、文件/进程优先级、默认声明、空进程值遮蔽及无部分配置。
- `internal/httpapi/authentication_flow_test.go`、`authentication_boundaries_test.go`：真实算法的完整 Debug 链、HTTP 协议/错误/日志、可信 Context、取消、真实 TCP 慢 body 和请求预算。
- `internal/store/identity_writes_test.go`、`identity_writes_integration_test.go`：提交/清理错误分类 Fake；真实初始化/维护、并发、约束失败回滚、锁等待超时和时间字段。
- `cmd/auth-admin/main_test.go`、`main_integration_test.go`：六命令参数、错误分类、密码仅取进程、真实写库、密码空白保留、缺表不迁移、提交后输出失败。
- `cmd/server/authentication_integration_test.go`：真实维护 CLI + server + 隔离 PostgreSQL 生命周期；`main_integration_test.go` 增加测试专用 JWT 配置，`authorization_gate_integration_test.go` 更新两个认证路径预期，保留业务零调用/全表快照/日志安全断言。
- 同步 README、本方案、总体计划和前置决策。`.env.example` 已与生产契约一致，本轮没有新增配置，不重复修改。

第 19 步使用 PostgreSQL **17.12 (Homebrew)**、`public.vector` **0.8.7**，所有账号及团队都在随机测试 schema 中创建并清理；两个子进程二进制均启用 race。实际验证两团队与 Admin/Developer/Maintainer/Viewer、登录和选择团队、禁用/移除/恢复、角色变化、同密钥重启可用、换密钥拒绝、无效密钥启动拒绝、模型零调用和旧数据不变。

第 20 步的 `TestAuthenticationDebugFlow` 可直接在 IDE Debug，不需要数据库；使用真实 Handler、LoginService、Argon2id、TokenManager、IdentityService，只有 Store 是带锁 Fake。`TestIdentityLifecycleWithControlledClock` 独立覆盖 `iat+3599s` 成功、`iat+3600s` 拒绝且不查库，未使用 sleep。

#### 覆盖核对

| 原待补范围 | 本轮证据与边界 |
| --- | --- |
| 第 6～7 步身份写入 | `TestIntegrationIdentityMaintenance`、`TestIntegrationBootstrapConcurrentAndRollback`、`TestIntegrationIdentityWriteCancellationAndConcurrency`：初始化/维护、并发获胜者、四角色、缺失分类、重复值时间不变、取消/锁超时、回滚。提交响应丢失和清理失败由 `TestIdentityCommitOutcomeAndCleanup` 注入，不声称实际断网或数据库宕机实验。 |
| 第 8 步密码 | `TestPasswordRoundTrip`、`TestCredentialInputBounds`、`TestPasswordFixedParametersAndCanonicalEncoding`：真实 Argon2id、固定参数参考计算、随机盐、短随机源、损坏格式与多字节边界；错误不回显原数据。 |
| 第 9～10 步维护 CLI | 参数/输出/错误单测与 `TestIntegrationAdminWritesAndCommittedOutputFailure`；真实子进程覆盖全部六命令，缺表不自动迁移，空白密码保留，非法残留密码不影响其他维护，提交成功后短写明确要求核对状态。 |
| 第 11～12 步 JWT | 配置来源、空密钥、规范 Base64、声明/身份/算法/整数日期、过期边界、篡改/密钥轮换、超长签发结果、并发及整体脱敏。真实进程验证 JWT 失败发生在连库前。 |
| 第 13 步登录保护 | 可控时钟校验窗口/亚秒 Retry-After、计数及状态上限、两并发名额、重复并发释放与取消不提前释放；并发 Acquire/race。 |
| 第 14～15 步服务 | 单/多/零团队、未加入、缺失/禁用账号仍计算、损坏哈希、依赖故障、限流零后续调用；查库/计算/签发期间取消丢弃结果。当前身份不缓存、精确签名绑定、值拷贝和恢复后复用旧 Token。 |
| 第 16～17 步 HTTP | 成功 DTO、401/403/409/429/500/504、请求 ID 故障、严格 JSON/16 KiB/415/405、重复 Authorization、Cookie/query 不作凭证、上下文不可伪造、no-store/日志安全、慢 TCP body 和 5 秒预算。 |
| 第 18 步 Debug | 实际实现完整设计的 13 段流程；算法真实、存储 Fake，真实外部验收分列。 |

这些是对关键成功/失败路径的覆盖，不宣称每条源码分支均有故障注入。未进行 CLI 系统随机设备故障或 CLI OS 信号逐时刻中断实验；盐随机失败、服务取消、提交结果未知分别由确定性单测验证，服务进程真实退出使用 SIGTERM。

#### 实际验证结果

所有 Go 命令使用指定 SDK、`env -u GOROOT GOTOOLCHAIN=local` 和 `-mod=readonly`。普通/race 清除数据库、密码/JWT 和真实模型相关开关；真实数据库轮只设置回环 `DATABASE_TEST_URL`，不启用真实模型。

| 检查 | 实际结果 |
| --- | --- |
| 新增认证/配置/CLI 定向测试 | 通过；随后新增 HTTP/Store/进程专项和边界 race 均通过。 |
| 全量普通 `go test ./... -json -count=1 -timeout=15m` | 16 个有测试包通过；2341 条 pass、203 条 Skip 事件，0 fail。 |
| 全量 `go test -race ./... -json -count=1 -timeout=15m` | 16 个包通过；2341 条 pass、203 条 Skip，0 fail，无竞争报告。 |
| 隔离 PostgreSQL 全量 `go test -race ./...` | 16 个包通过；2765 条 pass、16 条 Skip，0 fail，无竞争报告；包含真实维护命令和服务器生命周期验收。 |
| 三轮重复 `-race -count=3` | 初始化并发/维护并发、认证真实进程、业务门禁和历史 Run 并发用例全部通过；27 条 pass、0 Skip、0 fail 事件。 |
| 静态/构建 | `go vet -mod=readonly ./...`、`go build -mod=readonly ./...` 均退出码 0。 |
| 格式/差异 | `gofmt -l cmd internal`、`git diff --check -- .` 无输出。 |

事件数包含子测试，不当作顶层测试数。真实数据库轮的 16 项 Skip 为七项旧业务进程验收、六项未开启的 pgvector 专项、真实文档导入/搜索两项及人工质量审阅产物一项；它们没有算作通过。本轮没有产品测试失败；覆盖率报告读取 Go 缓存曾被沙箱拒绝，授权重跑成功，属于工具权限问题而非产品测试失败。

原始 JSON 结果保存在本机临时目录，不提交：

- `/private/tmp/agent-v2-week4-step20-unit.jsonl`
- `/private/tmp/agent-v2-week4-step20-race.jsonl`
- `/private/tmp/agent-v2-week4-step20-postgres.jsonl`
- `/private/tmp/agent-v2-week4-step20-repeat.jsonl`

#### 八维度审查

审查范围为当前整个第一阶段实际 diff，包括未跟踪的新文件，不只审查方案。

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `internal/auth/password.go:79`、`internal/store/identity_bootstrap.go:30` 有关键流程中文注释；全项目 gofmt/vet/build 通过。入口在 cmd、业务在 internal。 | 无必须修改项。 |
| 逻辑正确性 | 通过 | `internal/httpapi/authentication_flow_test.go:66`、`internal/auth/identity_test.go:29` 和真实生命周期测试通过；时间、团队选择、禁用/恢复、角色变化符合当前契约。 | 保持认证与后续业务授权的边界。 |
| 异常处理 | 通过 | `internal/store/identity_writes_test.go:27` 验证已知回滚/未知提交/独立清理；`cmd/auth-admin/main_integration_test.go:89` 验证提交后输出失败；HTTP 错误与取消测试通过。 | 结果未知仍需操作者核对，不自动重试。 |
| 性能问题 | 通过 | `internal/auth/login_guard.go:54` 有界状态和计算名额测试通过；`internal/store/identity_queries.go` 使用单查询读取当前身份，没有循环逐条查询；慢请求预算实际验证。 | 未做容量压测，不给出吞吐承诺。 |
| 并发安全 | 通过 | 全量与真实 PostgreSQL race 通过；`internal/auth/login_guard_test.go:65` 重复并发释放、`internal/store/identity_writes_integration_test.go:121` 并发初始化及角色设置通过。 | 只声明所测路径，继续保留历史 Run 并发风险记录。 |
| 安全性 | 通过 | `internal/auth/token_test.go:20`、`:87` 校验签名/Claims/时间；完整 HTTP 与 `cmd/server/authentication_integration_test.go:117` 验证篡改、身份来源、当前权限、业务门禁和日志脱敏。 | 仅受控本机范围，不提前开放旧业务。 |
| 可维护性 | 通过 | `internal/httpapi/authorization_gate.go:13` 强制两认证依赖，`internal/auth/login.go:71` 与 `identity.go:53` 按职责编排；共用精确路由、请求生命周期及安全错误映射，无预建网关。 | 无必须修改项。 |
| 可测试性 | 通过 | 新增模块测试、真实算法 Debug、确定性时钟/同步取消、事务故障 Fake、真实 TCP、真实 PostgreSQL 与子进程分别验证；原业务断言保留且暂停原因明确。 | 保留 Fake/真实边界，不用 Skip 或有限测试证明所有部署环境。 |

#### 结论、限制与停等

- 当前为第四周第一阶段，20/20 步完成；本阶段认证范围未发现必须修改的问题，审查通过，等待 Owner 确认，未自动提交。
- 第四周后续的租户/私有会话隔离、业务授权与研发只读工具尚未完成，不继续实施或自动拟方案。七项旧业务进程验收仍须在隔离完成后恢复。
- 本机 PostgreSQL 17.12/pgvector 0.8.7 验证不代表其他版本；没有执行真实模型、付费质量采集、公网部署、容量压测、数据库重启/断电或实际 COMMIT 网络响应丢失实验。
- 历史 `TestIntegrationStartRunDifferentConversationsSameKey` 在全量真实数据库轮及三轮追加 race 中均通过，本次未复现；没有修改相关生产代码或用例，不宣称风险已修复。
- 开发库和实际 Owner 账号未操作，本地 `.env` 未读取或改写，测试账号/密钥只用于随机隔离 schema 或临时进程；不会留下可复用的测试服务。

### 提交前总体复审（2026-12-08）

Owner 指令为“总体审查，如果没有问题就提交”。本轮重新审查整个阶段的实际 diff 与全部新增文件，未修改生产代码或测试，也未发现必须修改的问题；仅补充本次审查记录及文档状态。当前第四周第一阶段 20/20 步完成，后续业务隔离、角色授权和研发工具仍未实施。

重新执行结果（不是复用上一轮缓存结论，测试均 `-count=1`）：

| 检查 | 结果 |
| --- | --- |
| 全量普通测试 | 16 包通过；2341 pass、203 Skip、0 fail 事件，含子测试。 |
| 全量 race | 16 包通过；2341 pass、203 Skip、0 fail，无竞争报告。 |
| 隔离 PostgreSQL 全量 race | 16 包通过；2765 pass、16 Skip、0 fail，真实 server/auth-admin 生命周期及门禁通过。 |
| vet、build、gofmt、diff 检查 | 全部通过；未引入额外依赖、迁移或接口变化。 |

八维度重新核对：

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过；全项目 gofmt/vet/build，`internal/auth/password.go:79` 的参数/转换注释与目录职责符合约定。 | 无需修改。 |
| 逻辑正确性 | 通过；`internal/auth/identity_test.go:29` 时间/权限生命周期、`internal/httpapi/authentication_flow_test.go:66` 完整流程及真实进程回归。 | 不提前计入后续授权能力。 |
| 异常处理 | 通过；`internal/store/identity_writes_test.go:27` 提交分类、`cmd/auth-admin/main_integration_test.go:89` 已提交后输出失败与 HTTP 错误用例重新通过。 | 未知提交仍核对后处理，不自动重试。 |
| 性能问题 | 通过；`internal/auth/login_guard.go:54` 状态有界、计算并发受限，`internal/store/identity_queries.go:129` 单次身份查询，没有 N+1。 | 没有容量压测结论。 |
| 并发安全 | 通过；全量及数据库 race 无报告，`internal/store/identity_writes_integration_test.go:121` 并发初始化及 `login_guard_test.go:65` 释放测试通过。 | 保留历史 Run 偶发风险记录，不宣称已修复。 |
| 安全性 | 通过；`internal/auth/token.go:95` 严格验签、`internal/httpapi/identity.go:85` 唯一 Bearer、`cmd/server/authentication_integration_test.go:117` 真实门禁和日志验证。 | 继续限定受控回环环境。 |
| 可维护性 | 通过；`internal/httpapi/authorization_gate.go:13` 生产依赖强制装配，登录与身份服务职责独立，已有路由/请求辅助逻辑复用。 | 无需修改。 |
| 可测试性 | 通过；真实算法 Debug、确定性时钟、Fake 故障与真实数据库/进程分层验证，所有本轮实际失败数为零，Skip 单列。 | 保留现有断言与七项业务暂停原因。 |

原始日志：`/private/tmp/agent-v2-week4-review-unit.jsonl`、`/private/tmp/agent-v2-week4-review-race.jsonl`、`/private/tmp/agent-v2-week4-review-postgres.jsonl`。

结论：认证阶段复审通过，按授权提交本阶段相关文件，不推送、不推进下一阶段。提交排除无关的旧参考方案、父仓库其他项目和 `.DS_Store`。限制仍为仅本机 PostgreSQL 17.12/pgvector 0.8.7、无真实模型/公网/容量/数据库宕机验收，事务响应丢失只做 Fake 分类测试；七项旧业务验收 Skip 不记通过。
