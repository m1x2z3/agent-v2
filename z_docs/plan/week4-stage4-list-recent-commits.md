# 第四周第四阶段：list_recent_commits 本地 Git 只读工具

- 方案修订日期：2026-12-10；已按 Owner 确认实施数据库管理仓库绑定，本次记录第 18 步测试与审查结果。
- 前置条件：[第四周第三阶段](week4-stage3-get-issue.md)已完成并提交 `d2c5ce0`；周目标见[总体计划](agent-v2-mainline-first-17-weeks.md)，已确认边界见[前置决策](week4-confirmed-boundaries.md)。
- 实施基线：`main`、HEAD `d2c5ce0452f0e873f491997133d4e08fafd84dc5`，第 1 步开始时工作区干净。
- 本阶段状态：18 步实施与验证已完成；第 18 步首次审查发现的 5 项问题已按 Owner 指令修复，复审通过，Owner 已确认并提交 `7f775b8`。带/不带隔离 PostgreSQL 的全量普通/race、真实进程、Fake 模型主流程、本项目 Git 只读及静态检查通过。详见[审查报告第 6 节](../code_review/week4-stage4-list-recent-commits.md#6-修复与复审记录)。
- 本阶段调整为 18 步，增加仓库迁移、Store 读写和受控登记入口；每完成一步停下，等待 Owner 明确确认。“继续”只授权下一步，不自动实施剩余步骤。
- 所有新增和调整的测试统一在第 18 步交付；中间步骤只运行已有测试、构建、格式和静态检查，并如实记录失败。
- 实施范围或契约出现缺口时先报告并等待确认；不擅自增加 API、依赖、数据结构或边界，不自动提交、推送或进入下一阶段。

## 1. 目标与边界

唯一主增量：让自动模式 Agent 在当前团队授权和模型外发批准范围内，查询该团队指定本地 Git 仓库的主线提交摘要。

已确认边界：

- 同一个服务支持多个团队，每个团队支持多个本地仓库，每个仓库只属于一个团队；不是每个团队启动一个服务。当前可信身份的团队必须与目标仓库绑定团队完全一致，其他团队即使拥有 Admin 角色也不能查询或预览该仓库。仓库绑定不自动授予模型外发许可，也不改变用户私有 Run 的访问边界。
- Developer、Maintainer、Admin 可以查询；Viewer 不能发起新的 Agent 工具调用。
- 仓库 ID、名称、所属团队、本地路径和启用状态是数据库业务记录，不再从环境变量加载仓库集合；一次工具调用明确选择一个已登记且启用的 `repository_id`，固定读取其 `main` 第一父链，包含合并提交本身，不展开被合并分支，不提供一次跨仓库聚合。
- 默认返回 5 条，调用方最多请求 20 条；不提供任意分支、路径、未登记仓库或排序参数。
- 外发批准按团队、仓库 ID 和完整提交 ID 逐条配置；本次结果中任一提交未批准，整次查询失败，不静默过滤。
- 结果标明仓库 ID；提交字段只包含完整提交 ID、单行标题和提交时间，不返回作者、邮箱、正文、文件列表、路径、远程地址或 diff。
- 增加受控本机只读预览命令，供当前团队 Admin 查看摘要并生成批准候选；命令不自动批准、不修改配置、不调用模型。
- 增加可信 Owner 本机仓库登记和启停命令，不开放普通团队成员指定服务器路径；登记、启停对后续查询生效，不要求重启服务。

本阶段不做：

- GitHub、GitLab 或其他远程 Git 平台集成。
- Git 写操作、提交、推送、拉取、fetch、文件读取、diff、代码搜索。
- 仓库表以外的新业务表、HTTP 新路由、MCP Server、日志工具或通用权限/命令执行框架。
- 由模型指定仓库路径、团队、分支、提交、命令或外发许可；不增加仓库发现工具、仓库管理 API 或动态注册中心。
- 仓库删除、转移团队、原地更换路径、管理页面、远程克隆和多主机文件系统调度；不搬迁既有文档/Issue 外发策略。

## 2. 核心契约

### 2.1 业务记录、运行参数与外发策略

三类数据分别处理，不能用“配置”统称：

| 类别 | 存放位置 | 变更方式 |
| --- | --- | --- |
| 仓库 ID、名称、所属团队、本地路径、目录身份、启用状态 | PostgreSQL `git_repositories` | 可信 Owner 维护命令；提交后对后续查库生效，无需重启 |
| Git 查询时间预算 `GIT_READ_TIMEOUT` | 环境变量，本地可用 `.env` 提供 | 默认 `5s`，必须为正；变更后重启 |
| 提交模型外发白名单 `GIT_MODEL_ACCESS_ALLOWLIST` | 环境变量，独立安全策略 | 默认无批准；Owner 人工批准后配置并重启，本次不迁入数据库 |

数据库连接、监听地址、JWT 和模型服务配置保持既有规则，不因仓库入库而改动。白名单不是仓库业务记录，也不是普通运行参数；本次只迁移仓库绑定管理，不放宽既有外发安全边界。

环境变量优先，显式空值覆盖 `.env`；超时沿用现有 duration 配置解析规则，默认值不依赖仓库数量。第 2 步删除 `GIT_REPOSITORIES`、`GIT_REPOSITORY_PATH`、`GIT_REPOSITORY_TENANT_ID` 的业务解析与示例；有效配置来源中旧键非空时固定拒绝并提示改用维护命令，不静默忽略、不自动导入数据库。保留并适配已有超时逻辑，不保留双数据源或旧绑定兼容分支。

#### 2.1.1 仓库表与 Store 契约

新增 `internal/store/migrations/0007_git_repositories.sql`（实施前核对序号未被其他改动占用），只建表和约束，不插入仓库、不修改旧迁移。表字段：

| 字段 | 类型与约束 | 用途 |
| --- | --- | --- |
| `repository_id` | text 主键，1～64 字节，`[a-z0-9][a-z0-9_-]{0,63}` | 全局唯一、公开且稳定的仓库别名 |
| `tenant_id` | text，非空，外键引用 `tenants(id)`，不级联删除 | 仓库唯一归属；不设单列唯一约束，一个团队可以多条记录 |
| `name` | text，非空白，最多 200 个字符 | 人可读名称；不作为授权键，不放入模型结果或诊断日志 |
| `local_path` | text，非空，最多 2048 字节，全局唯一 | 登记时得到的规范绝对路径，不允许模型提供 |
| `directory_identity` | text，非空，最多 128 字节，全局唯一 | 登记时取得的目录设备号/文件号，规范十进制 `device:inode`，用于同物理目录去重和查询复查 |
| `enabled` | boolean，非空，默认 true | 控制新的查询是否可读取 |
| `created_at`、`updated_at` | timestamptz，非空，默认 now() | 登记和状态更新记录 |

- ID 原样匹配，不修剪或大小写转换；名称要求有效 UTF-8、无 NUL/控制字符。路径输入有效 UTF-8、无 NUL/控制字符、绝对路径且不修剪；登记端解析符号链接并校验规范路径字节上限，数据库约束与应用层长度约束一致。
- 设备号/文件号由本机文件系统读取并转换为无符号十进制字符串，不由命令参数提供。路径与目录身份两个唯一约束覆盖规范路径重复、符号链接/大小写别名等同目录重复登记，停用也不释放唯一约束。
- 这是当前单台受控主机的仓库登记，不把本机目录身份描述为跨主机通用标识；不新增主机注册表。迁移目录或恢复到其他主机不在本阶段支持范围。
- 迁移不创建默认仓库，不把 `local` 或当前工作目录自动当作归属/路径；不为演示复制旧业务数据。沿用服务现有迁移入口，维护和预览 CLI 不自动迁移；实际开发库执行迁移仍须另获 Owner 授权。
- `RegisterGitRepository(ctx, params)`：只接收已经过本机登记边界校验的参数，校验字段并插入；依靠外键拒绝不存在的团队，唯一约束保证并发登记不重复。相同 ID、团队、名称、规范路径和目录身份重复登记视为幂等成功，保持当前启用状态；任一不可变字段不同返回冲突，禁止覆盖、转移或暗中重新启用。
- `SetGitRepositoryEnabled(ctx, tenantID, repositoryID, enabled)`：按团队与 ID 更新状态；重复设置成功，不改变归属、路径、名称或目录身份。无匹配记录与 SQL 故障分开返回，不能把故障当作未找到。
- `GetEnabledGitRepository(ctx, tenantID, repositoryID)`：一次参数化 SQL 同时限定 `tenant_id`、`repository_id`、`enabled = true`。无记录返回资源不可用，Reader 对不存在、停用、跨团队统一转换为权限拒绝；数据库故障保留安全错误链并报失败，绝不回退环境配置。
- 仓库字段只存一份，不把全量绑定缓存进 Reader。每次工具调用/预览都查当前记录，Reader 不持有共享可变的“当前仓库”。不设“全服务最多 64 个仓库”的旧数组限制；本阶段不增加仓库列表查询。
- 停用提交后开始的查询必须拒绝；已经查到启用记录的在途调用不承诺被强制中断。查询不持有跨 Git 子进程的数据库事务或行锁。已有 Run 仍按私有快照回放，不因停用而重新读取 Git。

#### 2.1.2 提交外发策略

外发批准条目形状：

```json
[
  {
    "tenant_id": "team-a",
    "repository_id": "app-api",
    "commit_id": "0123456789abcdef0123456789abcdef01234567"
  }
]
```

- 未设置、空字符串或 `[]` 表示无批准，`null` 非法；最多 64 KiB、256 项，限制修剪前原始字节数。条目三个字段必填；严格拒绝未知/重复字段、非法类型、尾随 JSON、非法 UTF-8、通配符、重复三元组及非 40 位小写 SHA-1。
- 团队 ID 按既有可信身份 ID 约束校验；仓库 ID 同表约束。ID 应为可公开别名，不包含路径、凭证或敏感项目名。另一逻辑仓库使用新 ID 和新批准，本阶段不提供原地替换。
- 配置加载只校验白名单结构，不查库、不扫描文件系统，也不再要求与内存仓库集合交叉匹配。运行时先查到当前团队的启用仓库，再用实际团队/仓库/提交检查批准；白名单本身不能建立仓库、启用仓库或改变归属。
- 指向不存在仓库、停用仓库或错误团队的格式合法条目允许作为无效候选保留，但不授权任何查询；不能因这些条目存在而拖垮其他仓库或整个服务。配置格式非法仍整体加载失败，不部分放行。
- 不同团队或同一团队不同仓库，即使有相同提交 ID 也不能复用批准。任一选中提交未批准则整次拒绝，不返回部分结果。
- 白名单构造后只读，修改后重启。新增仓库无需重启即可查到记录和由 Admin 预览；要把尚未批准的提交交给模型，仍须人工更新策略并重启。恢复启用同一仓库不自动撤销或重置已有提交批准。
- 错误不回显原始 JSON、路径、名称、凭证或数据库诊断。

### 2.2 工具输入和输出

工具名为 `list_recent_commits`，参数为：

```json
{"repository_id": "app-api", "limit": 5}
```

`repository_id` 必填，格式同仓库表约束；`limit` 可省略，默认 5，范围为 1～20。沿用工具参数 8 KiB 上限及严格 JSON 检查，拒绝非法 UTF-8、`null`、重复字段、未知字段、非整数和任何路径、分支、团队或命令字段。

本阶段不新增仓库发现能力：Owner 将本团队可用的公开仓库别名告知用户，用户在问题中明确目标，模型据此填写 `repository_id`。静态工具描述说明该要求，不嵌入任何团队的仓库列表或路径；目标缺失或不明确时应请求用户补充，不猜测、不默认选择第一项，即使团队只有一个仓库也必须显式传入。工具边界独立校验参数和授权，不依赖模型遵守描述来保证隔离；不存在和其他团队的仓库统一拒绝。

成功结果固定为：

```json
{
  "schema_version": 1,
  "data_source": "local_git",
  "repository_id": "app-api",
  "branch": "main",
  "commits": [
    {
      "commit_id": "0123456789abcdef0123456789abcdef01234567",
      "subject": "单行提交标题",
      "committed_at": "2026-12-10T12:34:56Z"
    }
  ]
}
```

- 时间统一为 UTC RFC3339。
- 标题允许为空，必须是有效 UTF-8、无 NUL 和控制字符，最多 512 字节；不截断制造不完整摘要。
- 输出 JSON 最多 64 KiB，超限整次失败。
- 历史不足请求条数时返回实际条数。
- 空仓库、缺少 `main`、对象损坏、浅克隆或 Git 解析失败均报错，不能伪装成空列表。

### 2.3 Git 读取边界

- 登记时由可信 Owner 命令检查目标目录，规范化路径并读取目录身份，再验证独立仓库边界；成功后才写入数据库，不读取提交摘要或调用模型。路径/物理身份冲突由数据库唯一约束拒绝，失败不留下半成品绑定。
- 服务启动和 Reader 装配不扫描仓库表或全部路径，不因某个仓库目录离线而拖垮其他仓库。查询通过当前身份、角色及按团队过滤的启用记录查找后，才检查目标根目录、`.git`、对象格式并执行 Git。
- 每次查询复查目录的规范路径及设备号/文件号与数据库记录一致；目录消失、被替换或路径重新指向别处均报故障，不自动修改记录或转读其他仓库。只接受 Owner 显式登记的独立、完整、非 bare、SHA-1 仓库；未授权请求不触发 Git 或文件读取。
- 本机目录由可信 Owner 管理，不承诺抵御有本机文件写权限者在检查与 Git 执行间替换目录；现有受控本机运行边界保持不变。
- 固定显式 Git 目录和工作区，拒绝父仓库回退、外置或符号链接 `.git`、链接工作树、共享对象目录、浅克隆、部分克隆和 grafts。不硬编码用户机器目录或以目录名代替真实根目录校验。
- 先解析 `refs/heads/main` 的完整提交 ID，再沿该快照的第一父链读取，查询期间新提交不改变本次结果。
- 使用固定参数和 NUL 分隔输出读取 `%H`、`%s`、`%cI`；明确关闭 diff、notes、装饰、签名检查和分页器，严格校验记录形状、完整 ID 和时间，不依赖空格拆分。
- 通过 `exec.CommandContext` 调用 Git，禁止 shell 拼接；不执行 fetch/pull。
- 子进程使用最小环境，不继承 `GIT_*`、凭证和 trace 设置，并隔离用户/系统 Git 配置；固定使用 `--no-replace-objects`，通过空协议允许列表禁止传输，不依赖新版本才支持的禁止延迟取对象选项。
- 仓库查询、Git 读取、解析和外发校验共享 `GIT_READ_TIMEOUT`，继承父级更短期限；Store 仍遵守既有数据库超时上限，编码后检查父请求是否已结束。不得在查库后重新创建一份完整 Git 预算。
- stdout 限 64 KiB，stderr 限 4 KiB；超限终止并回收进程，设置有限 `WaitDelay`。超时、取消、进程异常退出和输出超限分别保留内部分类，主动终止不得误报客户端取消；不记录原始命令、stderr 或提交内容。

### 2.4 权限与主流程

新增：

- `OperationListRecentCommits`：Developer、Maintainer、Admin 允许。
- `OperationPreviewRecentCommits`：仅当前团队 Admin 允许。

执行链：

```text
业务入口认证与最低角色检查
  -> Agent 分析/决策
  -> Executor 识别 list_recent_commits
  -> 重新读取当前账号、成员、角色
  -> 使用可信 tenant_id + repository_id 查询数据库中的启用仓库
  -> 验证目标路径及目录身份与登记记录一致
  -> 仅在选定仓库快照读取 main 第一父链
  -> 按当前团队、仓库 ID 和提交 ID 逐条检查外发批准
  -> 有界工具 JSON
  -> Agent 回答并沿用既有 Run 收尾/回放
```

团队来自可信身份，仓库路径来自按团队查到的数据库记录；模型只能提交仓库 ID，不能借此切换团队或直接指定文件系统位置。Reader 持有 Store 查询依赖、Git 客户端、超时和只读批准策略，不缓存仓库记录，不维护“当前仓库”共享可变字段。外发拒绝只保证未批准提交不进入后续模型、成功工具结果和新 Run 工具快照，不宣称整次拒绝请求没有发生前置分析/决策模型调用。历史 Run 回放读取包含仓库 ID 的已有快照，不重新查询仓库表、Git 或按当前批准解释历史结果。

`NewExecutor` 显式增加 `*gitrepo.Reader` 依赖；nil 时不公布工具，直接调用按未知工具处理。`cmd/server` 在既有 Store 初始化/迁移后装配 Reader，不按启动时仓库数量决定工具是否公布；空表仍提供静态工具定义，调用无可用目标时权限拒绝，后续登记无需重启即可被查询。`agent-smoke` 传 nil 并保持时间工具演示。无需改动 Agent 循环、Run 状态机或 `documents` 专用链；两个既有 HTTP 执行入口通过 `auto` 模式使用新工具。

### 2.5 本机预览 CLI

- 命令入口为 `cmd/git-commits-preview`，支持帮助、必填 `-repository-id` 及可选 `-limit`，数量和工具一致；帮助不依赖配置、认证或 Git。拒绝重复、未知及位置参数，不接受路径、团队、分支、Token 参数。
- Token 仅从进程环境 `AGENT_ACCESS_TOKEN` 读取，不从 `.env` 补齐；复用 JWT 验签、当前账号/成员查询和 Admin 授权，团队来自可信身份。
- 在任何 Git 读取之前检查 Admin 角色，再按可信团队和仓库 ID 查启用记录；未知、停用与其他团队仓库统一拒绝，其他团队的 Admin 同样拒绝。复用与工具相同的仓库查库、读取和摘要校验，不要求已存在外发批准，否则无法为新提交生成候选。
- 成功 stdout 为完整 JSON，包含目标仓库 ID、本次摘要和 `tenant_id`/`repository_id`/`commit_id` 批准候选。摘要是显式请求的命令结果，不写入诊断日志；候选不等于批准。
- 不自动迁移、创建账号/团队、修改 Git、写批准配置或调用模型。支持取消、短写、断管和固定安全诊断，不使用丢失错误的后台输出。

### 2.6 可信 Owner 仓库维护 CLI

新增 `cmd/git-repositories-admin`，沿用 `auth-admin` 的可信本机运维边界，不是普通团队 Admin 的自助入口。持有数据库凭证且有本机目录访问权的 Owner 可以显式选择目标团队和路径；不借用业务 Token 赋予选择任意服务器路径的权限，不新增全平台 HTTP 管理接口。

```text
git-repositories-admin register -repository-id app-api -tenant-id team-a -name "API" -path /absolute/path/app-api
git-repositories-admin set-status -repository-id app-api -tenant-id team-a -status disabled
git-repositories-admin set-status -repository-id app-api -tenant-id team-a -status enabled
```

- `register` 的四个参数均必填；`set-status` 三个参数均必填，仅接受 enabled/disabled；帮助无需配置或数据库。拒绝重复、未知和位置参数，不接受文件身份、命令、分支或批准字段。
- 登记按“参数校验 -> 目录规范化/身份读取 -> Git 仓库边界检查 -> Store 插入”执行；目标团队须已存在。文件系统检查在 SQL 写事务外完成，不长时间持有表锁或数据库连接；检查后写库仍受目录可信管理限制。
- 创建默认启用，但不授予模型外发许可；完全相同重复登记成功且不改变启用状态。状态更新按可信维护命令显式提供的团队和 ID 定位，幂等执行；停用不要求目录在线，重新启用不改变路径/身份，查询仍须复查。
- 不实现编辑、删除或转移；错误登记通过停用隔离，需更换原有不可变字段时先报告新的维护需求，不偷偷追加通用 CRUD。数据库中的旧记录不会因停用而允许复用其仓库 ID、路径或目录身份。
- 命令只输出固定状态，如 `created`、`unchanged`、`updated`，不回显名称、路径、原始参数或数据库错误。数据库提交后输出失败，明确提示“已提交但输出失败”，不可宣称回滚；重试保持幂等。
- 不自动迁移、不创建团队、不复制/修改 Git、不自动导入旧环境配置、不写外发策略、不调用模型。维护预算复用现有数据库超时并叠加 Git 检查预算，遵守父级取消；所有外部子进程沿用受限客户端。

## 3. 改动职责

- `internal/store/migrations/0007_git_repositories.sql`：仓库表、团队外键、字段约束与路径/物理目录唯一约束。
- `internal/store/git_repositories.go`：记录与参数校验、登记幂等、状态更新、按可信团队查询、固定错误分类；不执行 Git、不访问文件系统、不引入通用仓库框架。
- `internal/gitrepo/client.go`：本地 Git 读取、目录规范化/身份提取与复查、严格解析和固定错误分类；`reader.go` 编排 Store 查询、团队隔离、时间预算与外发检查，不建设通用命令执行框架。
- `internal/config/`、`.env.example`：移除仓库集合业务配置，保留读取预算和提交外发安全策略；旧变量非空时明确提示维护方式。
- `internal/auth/authorization.go`：提交查询及预览的角色矩阵。
- `internal/tool/commits.go`、`internal/tool/executor.go`：工具参数、目录、执行前身份复查和 Git Reader 接入；第 18 步适配 `internal/agent` 等既有构造器测试调用，不重写 Agent 主流程。
- `cmd/server/main.go`、`cmd/agent-smoke/main.go`：显式装配 Git Reader；未装配时不公布工具。
- `cmd/git-commits-preview/`：认证后只读预览和候选输出。
- `cmd/git-repositories-admin/`：可信 Owner 登记和启停入口，复用已定义的 Store 与 Git 客户端，不扩展现有身份管理命令职责。
- `internal/httpapi/agent.go`：权限拒绝、外发未批准、Git 故障和请求超时的稳定错误映射。
- `README.md`、总体计划、前置决策和本方案：只记录当前真实能力、配置、运行顺序和限制。

只增加上述一张仓库业务表及对应迁移，不新增 HTTP 路由、依赖、仓库外发许可表或动态工具注册中心。

## 4. 失败处理

| 场景 | 行为 |
| --- | --- |
| Viewer、非成员、成员移除、账号禁用 | 沿用既有认证/权限错误，不读取 Git |
| 仓库 ID 不存在、停用，或当前可信团队与该仓库归属不一致 | 相同的 `403 PERMISSION_DENIED` 和固定安全提示，不读取 Git，不暴露仓库是否存在 |
| 仓库查询数据库故障或存储记录非法 | `500 INTERNAL_ERROR`，保留安全错误链；不伪装成权限拒绝、不回退配置 |
| 登记时 ID/路径/目录身份冲突、团队不存在或目录非法 | 维护命令失败，无部分写入；完全相同登记才幂等成功 |
| 查询时目录离线、被替换或身份不符 | 仅目标查询失败，不改绑、不自动选其他仓库 |
| 参数非法 | 工具参数错误，不执行 Git，不回显参数 |
| 仓库路径、`main`、对象或解析失败 | `500 INTERNAL_ERROR`，不伪装为空结果 |
| 仓库查询或 Git 局部预算超时 | `500 INTERNAL_ERROR`；整请求已到期时优先映射整请求超时 |
| 任一提交未获当前团队针对该仓库的批准 | 403 `MODEL_ACCESS_NOT_APPROVED`，不返回部分结果 |
| 输出编码或大小超限 | 工具失败，不裁剪或静默丢弃 |
| Agent/持久化失败 | 沿用既有失败 Run 收尾和安全日志 |
| CLI stdout 短写或断管 | 返回失败；若 Git 查询已完成，不描述为回滚或批准已生效 |
| 维护命令数据库已提交但输出失败 | 固定提示已提交及输出失败，非零退出；不得谎称写入回滚 |

请求整体超时与客户端取消保留现有 504/不写响应规则；内部错误保留 `errors.Is/As`，不把局部失败伪装成模型供应商错误。日志和错误响应不得包含仓库绝对路径、完整 Git stderr、提交标题/正文、工具参数/结果、Token、配置原值或数据库诊断。

## 5. 分步实施

| 步骤 | 交付 | 状态 |
| --- | --- | --- |
| 1 | 落盘本方案，同步总体计划、前置决策及第三阶段已提交状态，核对干净基线。 | 已完成 |
| 2 | 调整旧配置：删除仓库集合业务解析，保留读取预算；旧变量明确拒绝并更新 `.env.example`。 | 已完成 |
| 3 | 新增仓库表迁移、团队外键、路径/目录身份唯一约束，不插入或自动认领数据。 | 已完成 |
| 4 | 实现 Store 仓库登记、幂等/冲突分类及启停写操作。 | 已完成 |
| 5 | 实现按团队、仓库 ID、启用状态的 Store 查询与记录校验，区分无记录与数据库故障。 | 已完成 |
| 6 | 增加三元组外发白名单静态解析和不可变查询，不在配置加载时查库。 | 已完成 |
| 7 | 增加提交查询及预览的角色权限规则，明确 Owner 维护命令不是普通 Admin 权限。 | 已完成 |
| 8 | 实现受限 Git 子进程调用、环境隔离、输出限制和回收。 | 已完成 |
| 9 | 实现目录规范化/身份、仓库边界校验、`main` 快照与第一父链解析。 | 已完成 |
| 10 | 实现 Owner 仓库登记/启停 CLI，连接文件检查与 Store，处理幂等及提交后输出失败。 | 已完成 |
| 11 | 实现 Reader 按请求查库、目录复查、共享预算与整批外发检查，不缓存绑定。 | 已完成 |
| 12 | 实现必填仓库 ID 的工具参数、结果编码和稳定错误分类。 | 已完成 |
| 13 | 接入静态工具目录、身份复查和服务端装配；空表不隐藏工具，不泄露仓库清单。 | 已完成 |
| 14 | 接入 Agent/HTTP 错误分类及 Run 收尾/回放，核对启停生效边界。 | 已完成 |
| 15 | 实现预览 CLI 参数、Token、Admin 检查和按团队查库。 | 已完成 |
| 16 | 完成预览摘要与三元组候选输出、取消、短写和断管处理。 | 已完成 |
| 17 | 更新 README、环境示例和运行顺序，核对范围、过时注释及待补测试清单。 | 已完成 |
| 18 | 统一新增/调整测试，完成隔离 PostgreSQL、真实 Git、Fake 模型、全量验证及八维度审查；停等确认。 | 已完成；5 项问题修复后复审通过，Owner 已确认 |

所有测试新增和调整集中在第 18 步；中间步骤不得删除、跳过或弱化既有测试。第 3 步“新增迁移文件”不代表已执行开发库迁移；测试使用显式指定的隔离库。

## 6. 测试与验收

- 配置：读取预算默认/非法值、环境覆盖、旧变量残留拒绝；白名单空值、未知/重复/缺失字段、非法类型、超限、错误哈希、重复三元组与并发只读。配置加载不查库、不读取文件；格式合法的无效引用不导致启动失败且不获得授权。
- 迁移/Store：空库和既有版本升级、重复迁移；至少两个团队、其中一个团队两个仓库。验证外键、主键、路径/目录身份唯一约束、字段上限、同 ID 重试幂等、冲突不覆盖、并发重复登记仅一条记录；启停幂等、重复登记不重新启用，查询无记录与故障区分。旧业务数据不变化。
- 目录与登记：同团队/跨团队重复物理目录、符号链接/大小写别名、无效路径、非目录、外置 `.git`、目录替换及身份不符；不得通过别名共享仓库。服务启动无仓库目录扫描，单仓库离线不阻塞其他仓库。
- 权限：各绑定团队的四种角色、成员移除、账号禁用、角色变化；本团队多个仓库分别成功，未知 ID 和其他团队（含 Admin）以相同错误拒绝；同一账号属于多个团队时，以本次可信身份的团队为准。拒绝请求应在目标文件读取和 Git 调用前结束。并发跨团队、跨仓库调用不得串库。
- Git 临时仓库：默认/最小/最大/超限、合并提交和逆序时间戳、中文和特殊标题、空仓库、缺少 `main`、对象损坏、快照一致性、replace refs、环境污染、外置对象、超时、取消、输出超限和子进程退出；自动化测试不向项目仓库制造提交。
- 外发：仓库绑定不等于外发批准；同团队两个仓库含相同提交 ID 时仍各自批准，其他团队不得凭相同 ID 或旧团队批准绕过绑定；任一未批准整批拒绝；批准后结果完整进入 Fake 模型；新增/改写提交不得沿用旧提交批准。
- Agent/HTTP/Run：两个执行入口、明确目标仓库、缺失 ID 拒绝、未知/停用/越权 ID 同类失败、查询故障为 500、成功/失败 Run、幂等回放、服务重启、日志脱敏；快照携带仓库 ID，回放不查仓库表或 Git。空表启动后登记、启停无需重启即对后续调用生效，批准策略修改仍需重启；在途查询停用边界用同步 Fake 确定性验证。静态目录不泄露其他团队仓库清单；Fake 串联不等于真实模型一定会正确选择仓库。
- 维护 CLI：帮助无配置、严格参数、可信本机边界、团队不存在、目录非法、重复登记、状态变更、无自动迁移/批准、未提交失败与已提交输出失败区别；真正数据库验收使用专用测试库，不靠 Fake 证明唯一约束。
- 预览 CLI：帮助无需装配、必填仓库 ID、非法参数、Token 来源、本团队 Admin 成功、其他团队 Admin/未知/停用仓库在 Git 调用前统一拒绝、三元组候选与工具摘要一致、无自动批准、短写和断管；提供可直接调试的 `TestGitCommitsAgentDebugFlow` 串联身份、仓库查询、Git 摘要和批准。
- 真实边界：本项目真实 Git 只读验证与多仓库临时 Git 验证、Fake 模型分别报告；不修改真实 `.env`、批准配置、开发库或主仓库历史。多个临时仓库证明隔离行为，不描述为已接入多个真实团队业务仓库。

第 18 步执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
# 在本次验证 shell 内关闭额外外部验证，不读取真实 .env 补齐配置。
unset PGVECTOR_TEST DOCUMENT_IMPORT_REAL_TEST DOCUMENT_SEARCH_REAL_TEST
unset AGENT_DOCUMENT_SEARCH_REAL_TEST DOCUMENT_QUALITY_REAL_TEST DOCUMENT_QUALITY_REVIEW

# 无外部数据库模式，普通/race 均不连接数据库。
env -u GOROOT -u DATABASE_TEST_URL GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./... -count=1 -timeout=15m
env -u GOROOT -u DATABASE_TEST_URL GOTOOLCHAIN=local \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=20m

# 以下两条只在显式提供专用测试库 DATABASE_TEST_URL 后执行。
# 不将开发库地址代入，也不将无数据库时的 Skip 记为真实验收通过。
env -u GOROOT GOTOOLCHAIN=local \
  "$GO" test -mod=readonly ./... -count=1 -timeout=15m
env -u GOROOT GOTOOLCHAIN=local "$GO" test -mod=readonly -race ./... -count=1 -timeout=20m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

仓库表交付必须包含专用隔离 PostgreSQL 普通/race 和维护命令/服务进程验收；用显式提供的 `DATABASE_TEST_URL` 执行上述数据库模式，并按既有测试门控设置真实进程用例。未配置时记录 Skip/未完成，不得以无数据库普通测试代替验收。真实 Git、本机 PostgreSQL、Fake 模型和真实模型分别报告，不扩大能力边界。文档编辑本身不授权连接或迁移开发库。

最终审查按 `AGENTS.md` 覆盖代码规范、逻辑正确性、异常处理、性能、并发安全、安全性、可维护性、可测试性八项，每项给出结论、证据和处置建议。报告包含当前及剩余阶段、改动文件、行为变化、实际验证、必须修改的问题和已知限制，完成后停等确认。

## 7. 历史实施记录

以下记录保留各步当时的契约、验证与进度。第 7、8 节中的环境绑定和 14 步安排均为历史方案，已由第 9 节数据库修订取代；当前契约和状态以第 1～6 节及顶部为准。旧第 2 步验证由实施者记录，本次文档修订未独立复跑，不作为数据库方案的通过证据。

### 第 1 步

- 已核实 `main` 分支、独立仓库根目录和提交 `d2c5ce0452f0e873f491997133d4e08fafd84dc5`，开始时工作区干净。
- 已新增本阶段方案；生产代码、测试代码、数据库迁移和配置实现尚未开始。
- 已同步总体计划和前置决策中的第三阶段提交状态；第三阶段方案记录补充本次提交事实。
- 未读取或修改真实 `.env`，未连接开发库，未调用真实模型，未提交或推送。
- 本步运行既有普通测试作为基线；本阶段没有新增或调整任何测试。最终全量普通测试通过，`internal/httpapi` 用时 15.523s。数据库、Ollama、真实对话模型及离线质量评审均未启用，相关门控 Skip 不计外部验证通过。
- 本步未执行 race、vet、独立 build 或真实环境验收：改动仅为文档，阶段验收仍以第 14 步为准，本步基线不表示新功能已实现或验收。
- 文档验证：`git diff --check` 无输出；新增方案使用 `git diff --no-index --check -- /dev/null z_docs/plan/week4-stage4-list-recent-commits.md` 检查，无空白错误输出，退出码 1 表示新文件与空文件有差异；4 份改动文档的 27 处本地 Markdown 链接均存在。
- 当前完成 1/14 步，剩余 13 步。下一步是增加 Git 配置与 `.env.example`，等待 Owner 明确确认。

基线验证过程与失败记录：

1. 首次在沙箱内执行，全量测试失败：需要临时 TCP 或 Unix socket 的 Fake 服务无法监听，报 `bind: operation not permitted`。已申请沙箱外执行，没有修改测试或产品代码。
2. 获准重跑后，`TestDocumentQualityReviewArtifacts` 失败：验证命令误将 `DOCUMENT_QUALITY_REVIEW` 设置为字符串 `0`。该变量不是布尔开关，而是显式选择离线评审目录；测试按既有契约拒绝非法目录名，依据为 `cmd/server/document_quality_review_test.go:66`～72。这是本次验证命令错误，不是新文档或既有产品回归。
3. 修正为移除全部外部验证变量后，重新执行全量普通测试通过。没有读取真实评审文件、调用真实模型、连接数据库，未跳过或弱化用例来消除失败。

最终实际通过的命令：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u PGVECTOR_TEST \
  -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST -u DOCUMENT_QUALITY_REAL_TEST \
  -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1 -timeout=15m
```

### 方案调整：单仓库绑定单团队（2026-12-10）

- Owner 要求将仓库绑定收敛为一个团队，采用单值 `GIT_REPOSITORY_TENANT_ID`；当前身份及批准条目的团队均须与该值精确一致。
- 同步调整配置契约、权限调用链、CLI、失败路径和测试范围，以及总体计划与前置决策；不另建方案版本。
- 本次只调整文档，不实施第 2 步，不修改生产代码、测试、`.env.example` 或真实配置；无需数据迁移。进度保持 1/14，等待 Owner 确认下一步。

### 第 2 步：Git 仓库配置

- 新增 `internal/config/gitrepo.go`：`GitRepositoryConfig{Path, TenantID, ReadTimeout}`、`Enabled()`。
- 新增 `GIT_REPOSITORY_PATH`、`GIT_REPOSITORY_TENANT_ID`、`GIT_READ_TIMEOUT`（默认 5s，必须为正）。
- 路径与团队成组出现：同时为空表示未装配；只设一项整份配置失败；不回退 `local` 或默认路径。
- 路径只做静态校验：绝对路径、有效 UTF-8、无 NUL；不修剪、不解析符号链接，不访问文件系统。
- 团队 ID 为单值：非空、有效 UTF-8、无 NUL/通配符、长度受限；原样保存，不修剪/归一化。
- 进程环境优先；显式空值覆盖 `.env`；错误只带字段与固定约束，不回显路径/团队原值。
- `Config` 增加 `GitRepository` 字段；`.env.example` 增加成组配置与预算示例。
- 未实现外发白名单（第 3 步）、权限、Git 读取、工具、CLI 或 HTTP 映射；未连接或迁移开发库。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 默认未配置 | 未装配，保持零值；`GIT_READ_TIMEOUT` 仍会被解析和校验。 |
| 只给路径 / 只给团队 | 整份配置加载失败。 |
| 路径+团队 | 加载成功，原值保存。 |
| 相对路径、通配符/空白团队、非法超时 | 均加载失败。 |
| `.env` 提供绑定、进程显式空值 | 进程空值清空绑定，不回退 `.env`。 |
| 错误脱敏 | 不包含路径或团队原值。 |
| `internal/config` 既有测试、构建、格式、差异 | 通过、干净。 |

限制与停等：

- 外发批准与仓库绑定的交叉校验留第 3 步；本步不解析 `GIT_MODEL_ACCESS_ALLOWLIST`。
- 正式配置单元测试留第 14 步；当前使用临时探针。
- 既有配置测试要求未装配时保持零值；本步据此在未绑定时返回零值，但仍解析并校验 `GIT_READ_TIMEOUT`。这是实现取舍，不改变“启用时默认 5s”的契约。
- 已完成 2/14 步，剩余 12 步；下一步仅为提交外发白名单解析与不可变查询。停等 Owner 确认。

## 8. 多团队、多仓库修订（2026-12-10）

本节记录环境变量管理绑定的历史版本及实施结果，不作为当前实施依据；后续调整见第 9 节。

- Owner 明确：多个团队分别绑定自己的仓库；每个仓库只属于一个团队；一个团队支持多个仓库。先前把“单个仓库归属唯一”解释成“整个服务只支持一个仓库”不符合该要求，本阶段即支持此关系，不推迟到后续阶段。
- 本次修订原方案、总体计划和前置决策，采用显式仓库 ID、只读绑定集合及团队/仓库/提交三元组批准；不增加数据库表、迁移、HTTP 路由或动态注册框架。仓库发现不在本阶段范围，用户显式提供公开仓库别名。
- 第 2 步已按本修订完成适配：删除旧单仓库配置用法与示例，改为 `GIT_REPOSITORIES` 只读绑定集合；旧键非空时固定拒绝并提示迁移。
- 仍按 14 步推进；当前第 1、2 步完成，第 3～14 步未开始。新增/调整测试仍集中在第 14 步。

### 第 2 步适配记录（多团队、多仓库，2026-12-10）

- 重写 `internal/config/gitrepo.go`：`GitRepository{RepositoryID, TenantID, Path}`、只读 `GitRepositories`、`Enabled()`、`Bindings()`（副本）、`ReadTimeout()`。
- `GIT_REPOSITORIES` 严格 JSON 数组：最多 64 KiB / 64 项；同一团队可重复；`repository_id` 全局唯一；清理后的路径不能重复。
- 仓库 ID 校验 `[a-z0-9][a-z0-9_-]{0,63}`；团队只校验不修剪、拒绝 NUL/通配符；路径必须为绝对路径、有效 UTF-8、无 NUL，不修剪、不访问文件系统。
- 旧 `GIT_REPOSITORY_PATH` / `GIT_REPOSITORY_TENANT_ID` 非空即拒绝并提示改用 `GIT_REPOSITORIES`，不保留兼容分支。
- `GIT_READ_TIMEOUT` 默认 5s、必须为正；未装配时仍解析校验；启用时保存预算。
- 未装配（未设置、空字符串或 `[]`）保持零值；非空 `null` 非法；进程环境优先，显式空值覆盖 `.env`；错误不回显路径、ID 或原始 JSON。
- `Config.GitRepositories` 使用指针内部集合保持可比较；调用方无法修改内部切片。
- `.env.example` 已替换为多仓库示例、旧键迁移提示与预算说明。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 三仓库两团队（team-a 两仓库） | 加载成功，返回三个绑定副本，`ReadTimeout=5s`。 |
| 副本隔离 | 修改返回切片不影响内部配置。 |
| 重复仓库 ID / 重复清理路径 | 均整份拒绝。 |
| 大写或非法首字符 ID、相对路径、通配符/空白团队、缺失字段、`null`、尾随 JSON、超过 64 项 | 均整份拒绝。 |
| 旧键非空 | 拒绝并包含 `GIT_REPOSITORIES` 迁移提示。 |
| `.env` 绑定与进程显式空值 | 进程空值清空绑定。 |
| 错误脱敏 | 不含路径或仓库 ID。 |
| 非法读取预算 | 加载失败。 |
| `internal/config` 既有测试、构建、格式、差异 | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 外发白名单与仓库绑定的交叉校验留第 3 步；路径物理身份、符号链接与跨团队别名检查留第 6、9 步。
- 正式配置单元测试留第 14 步；当前使用临时探针。
- 已完成 2/14 步，剩余 12 步；下一步仅为团队/仓库/提交三元组外发白名单。停等 Owner 确认。

## 9. 数据库管理仓库绑定修订（2026-12-10）

- Owner 要求按已讨论方向修改方案：仓库绑定是业务数据，放入数据库；超时等运行参数继续通过环境配置提供。多团队、一团队多仓库、一仓库一团队关系不变。
- 本次新增最小仓库表、Store 读写、可信本机登记/启停入口；不增加管理页面、HTTP 管理 API、自动克隆或通用注册框架。外发白名单仍作为独立安全策略保留，未将仓库登记等同于外发许可。
- 仓库按请求从数据库读取，登记和启停无需重启；目录不可用只影响目标查询。白名单更新仍需重启，停用不追溯撤销在途调用或历史 Run 快照。
- 方案从 14 步细分为 18 步。第 1、2 步完成，第 3～18 步未开始；旧第 2 步单仓库及多仓库实现记录均保留为历史，不再代表当前代码。
- 配置适配已完成：仓库集合解析与示例已删除，`GIT_READ_TIMEOUT` 保留；旧键非空时明确提示 `git-repositories-admin` 并拒绝启动。
- 本次仅更新本方案、总体计划和前置决策，不执行开发库迁移，不提交。下一步等待 Owner 确认后新增仓库表迁移。

### 第 2 步适配记录（数据库管理仓库方案，2026-12-10）

- 删除 `GIT_REPOSITORIES`、`GIT_REPOSITORY_PATH`、`GIT_REPOSITORY_TENANT_ID` 的业务解析、类型、字段与 `.env` 示例；不再从环境变量形成仓库绑定。
- 保留 `GIT_READ_TIMEOUT`：默认 5s、必须为正；变更需重启。
- 上述任一旧键在进程环境或 `.env` 中非空时，整份配置拒绝启动，并固定提示改用 `git-repositories-admin`；不静默忽略、不自动导入数据库。
- `Config` 仅保留 `GitReadTimeout`；既有配置测试补充默认预算期望。
- 未新增仓库表、Store、CLI、工具或 Git 读取；未连接或迁移开发库。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 默认配置 | `GitReadTimeout=5s`。 |
| 三个旧键分别非空 | 均拒绝启动，提示 `git-repositories-admin`，不回显旧值。 |
| `.env` 中的旧键 | 同样拒绝。 |
| 非法/零/负超时 | 加载失败。 |
| 自定义超时 | 原值生效。 |
| `internal/config` 既有测试、构建、格式、差异 | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 仓库表、Store 与维护命令留第 3、4 及后续步骤；本步不提供任何仓库登记入口。
- 正式配置单元测试留第 18 步；当前使用临时探针。
- 已完成 2/18 步，剩余 16 步；下一步仅为仓库表迁移与约束。停等 Owner 确认。

### 第 3 步：仓库表迁移

- 新增 `internal/store/migrations/0007_git_repositories.sql`，只建表与约束，不插入仓库、不修改旧迁移。
- 字段：`repository_id`（主键）、`tenant_id`（外键 tenants，不级联）、`name`、`local_path`、`directory_identity`、`enabled`（默认 true）、`created_at`、`updated_at`。
- 约束：仓库 ID 1～64 字节且匹配 `[a-z0-9][a-z0-9_-]{0,63}`；名称非空白且 ≤200 字符；路径非空白且 ≤2048 字节、全局唯一；目录身份 `数字:数字`、≤128 字节、全局唯一；团队不设单列唯一，允许一团队多仓库。
- 未创建默认仓库、未认领旧环境配置、未迁移开发库；未实现 Store/CLI/工具。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 三仓库两团队（同团队两仓库） | 插入成功，`enabled` 默认 true。 |
| 重复路径 / 重复目录身份 / 重复 ID | 均被唯一约束拒绝。 |
| 非法 ID、空/超长名称、超长路径、非法目录身份、团队不存在 | 均被约束拒绝。 |
| 迁移应用 | 0007 正常应用。 |
| 既有迁移计数测试 | `TestEmbeddedMigrationsAreUsable` 失败：期望 6、实际 7；属预期测试适配，按计划第 18 步统一更新，不删除/跳过测试。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 现有 Store 集成测试中的迁移计数同样仍为 6，连接测试库时会失败；第 18 步统一适配。
- 正式迁移/约束测试留第 18 步；当前使用临时探针。
- 已完成 3/18 步，剩余 15 步；下一步仅为 Store 登记、幂等/冲突与启停写操作。停等 Owner 确认。

### 第 4 步：Store 仓库登记与启停

- 新增 `internal/store/git_repositories.go`：
  - `GitRepositoryRegistration`、`GitRepositoryRegisterResult{Created}`；
  - `ValidateGitRepositoryRegistration`；
  - `RegisterGitRepository`、`SetGitRepositoryEnabled`；
  - `ErrGitRepositoryConflict`、`ErrGitRepositoryTenantNotFound`、`ErrGitRepositoryNotFound`。
- 校验与迁移一致：ID 格式/长度、团队非空/UTF-8/无 NUL/通配符、名称非空白/无控制字符/≤200 字符、路径绝对/UTF-8/无控制字符/≤2048 字节、目录身份规范十进制 `device:inode`。
- 登记默认启用；同 ID 且团队、名称、路径、身份完全相同为幂等成功，不更新时间、不改变启用状态；任一不可变字段不同或路径/身份被其他 ID 占用返回冲突。
- 团队不存在通过外键识别为 `ErrGitRepositoryTenantNotFound`；其他数据库故障只返回固定操作名并保留底层错误链。
- 启停按团队+ID 更新，重复设置成功；无匹配记录返回 `ErrGitRepositoryNotFound`，与 SQL 故障区分。
- 未实现读取查询、Git/文件系统访问、CLI、工具或服务装配。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 两团队三仓库（同团队两仓库） | 登记成功。 |
| 停用后完全相同登记 | 成功、`Created=false`、保持停用、`updated_at` 不变。 |
| 名称/路径/身份变化、同 ID 不同团队 | 冲突，原记录不变。 |
| 路径/身份被其他 ID 占用 | 冲突。 |
| 团队不存在 | `ErrGitRepositoryTenantNotFound`。 |
| 非法 ID/相对路径/控制字符/非规范身份/通配符团队 | `ErrInvalidInput`。 |
| 启停重复设置、未知 ID、错误团队 | 幂等成功 / `ErrGitRepositoryNotFound`。 |
| 10 个并发相同登记 | 全部成功，仅一条记录、仅一个 `Created=true`。 |
| 既有迁移计数测试 | 仍因 0007 失败（期望 6、实际 7），第 18 步统一适配。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式 Store 集成测试留第 18 步；当前使用临时探针。
- 目录身份尚未由真实文件系统读取或复查，留第 9 步；登记 CLI 留第 10 步。
- 已完成 4/18 步，剩余 14 步；下一步仅为按团队/ID/启用状态的查询与记录校验。停等 Owner 确认。

### 第 5 步：按团队查询启用仓库

- `internal/store/git_repositories.go` 新增 `GitRepository` 记录、`ErrInvalidGitRepositoryData`、`validateStoredGitRepository`、`GetEnabledGitRepository`。
- 一次参数化 SQL 同时限定 `tenant_id`、`repository_id`、`enabled = true`；不存在/停用/跨团队统一为 `ErrGitRepositoryNotFound`。
- 读出后校验 ID、团队、名称、绝对路径、目录身份、启用状态及时间戳；非法记录返回 `ErrInvalidGitRepositoryData`，不冒充未找到。
- 数据库故障、Context 取消与无记录分开；错误保留底层链但不输出数据库诊断。
- 未缓存仓库绑定、未访问文件系统/执行 Git、未实现 Reader/工具/CLI。

实际验证（隔离 schema，临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 启用仓库 | 返回完整记录。 |
| 停用 / 其他团队 / 未知 ID | 均 `ErrGitRepositoryNotFound`。 |
| 非法 ID 参数 | `ErrInvalidInput`。 |
| 直接写入相对路径的非法记录 | `ErrInvalidGitRepositoryData`。 |
| 表缺失 | 数据库故障，不伪装未找到。 |
| Context 取消 | 保留 `context.Canceled`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式 Store 集成测试留第 18 步；当前使用临时探针。
- 目录身份与路径的运行时文件系统复查留第 9、11 步。
- 已完成 5/18 步，剩余 13 步；下一步仅为团队/仓库/提交三元组外发白名单静态解析。停等 Owner 确认。

### 第 6 步：提交外发白名单

- 新增 `internal/config/git_model_access.go`：`GitModelAccessApproval`、`GitModelAccessAllowlist`、`IsApproved`、`ForRepository`。
- `GIT_MODEL_ACCESS_ALLOWLIST` 严格 JSON 数组：最多 64 KiB / 256 项；未设置/空/`[]` 无批准，`null` 非法。
- 严格拒绝未知/重复字段、非法类型、尾随 JSON、非法 UTF-8、通配符、重复三元组及非 40 位小写 SHA-1；任一条目错误整份拒绝。
- 团队与仓库 ID 只校验不修剪；仓库 ID 与仓库表约束一致；配置加载不查库、不扫描文件系统，也不与内存仓库集合交叉匹配。
- 不可变查询：`IsApproved(租户, 仓库, 提交)` 精确三元组匹配；`ForRepository` 返回副本，批准不会建立或启用仓库。
- `Config` 注入只读白名单；`.env.example` 增加示例、限制与“登记不等于外发许可”的说明。
- 未实现 Reader、工具、CLI、权限或服务装配。

实际验证（临时探针已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 三条批准（两仓库同提交、其他团队） | 仅对应三元组匹配；同团队不同仓库不串用。 |
| 未设置 / 空值 / `[]` | 无批准。 |
| `null`、未知字段、大写/短 SHA-1、非法仓库 ID、通配符团队、重复三元组、尾随 JSON、空对象、257 项 | 均整份拒绝。 |
| `.env` 提供白名单 | 正常加载；进程空值可清空。 |
| 脱敏 | `String`/`GoString` 不含提交 ID。 |
| `internal/config` 既有测试 | 通过。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 运行时“先查启用仓库、再按实际团队/仓库/提交检查”留第 11 步；格式合法的无效引用当前不报错，也不会获得授权。
- 正式配置单元测试留第 18 步；当前使用临时探针。
- 已完成 6/18 步，剩余 12 步；下一步仅为提交查询与预览的角色权限规则。停等 Owner 确认。

### 第 7 步：提交查询与预览权限

- `internal/auth/authorization.go` 新增：
  - `OperationListRecentCommits`：Developer、Maintainer、Admin 允许，Viewer 拒绝；
  - `OperationPreviewRecentCommits`：仅当前团队 Admin 允许。
- 显式 switch 列举允许角色，不引入动态权限或高角色默认放行。
- 注释明确：仓库登记/启停是可信 Owner 的数据库运维入口，不经业务 Token 角色授权，不能被普通团队 Admin 冒用。
- 未修改既有 Issue/文档/会话角色矩阵。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 四角色 × 两操作矩阵（临时探针已删除） | 与契约一致，拒绝返回 `ErrPermissionDenied`。 |
| `internal/auth` 既有测试 | 通过。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式权限用例留第 18 步；当前使用临时探针。
- 工具/预览 CLI 尚未接入权限检查，留第 12、15 步。
- 已完成 7/18 步，剩余 11 步；下一步仅为受限 Git 子进程调用与环境隔离。停等 Owner 确认。

### 第 8 步：受限 Git 子进程

- 新增 `internal/gitrepo/client.go`：`Client`、`NewClient(binary)`、`Run(ctx, dir, args...)`。
- `exec.CommandContext` 直接执行，无 shell 拼接；`cmd.Dir` 由调用方指定；stdin 为空。
- 环境完全替换为最小集合：固定 `PATH`/`LC_ALL`、`HOME`/`XDG_CONFIG_HOME` 指向不存在目录、`GIT_CONFIG_NOSYSTEM`、全局/系统配置指向 `/dev/null`、关闭交互与传输；不继承 `GIT_*`、凭证或代理。
- stdout 上限 64 KiB、stderr 4 KiB；超限立即停止累积并返回 `ErrGitOutputLimit`，不截断。
- `WaitDelay=2s` 限制取消后的管道等待；非零退出/信号返回 `ErrGitProcessFailed`，不输出 stderr。
- ctx 已取消/超时保留原生 `context.Canceled` / `DeadlineExceeded`，不误报为进程失败；本步不新增完整预算。
- 未实现仓库边界、目录身份、`main` 快照或摘要解析。

实际验证（临时 Fake 脚本，已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 真实 `git --version` | 成功返回版本。 |
| 环境隔离 | 不继承父进程 `GIT_DIR`；包含最小固定变量。 |
| stdout 70 KiB / stderr 5 KiB | 均 `ErrGitOutputLimit`。 |
| 非零退出 | `ErrGitProcessFailed`，不泄露 stderr。 |
| 150ms 超时 / 主动取消 | `context.DeadlineExceeded` / `context.Canceled`。 |
| 可执行文件不存在 | `ErrGitUnavailable`。 |
| 无参数 | 参数错误。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式子进程测试留第 18 步；当前使用临时脚本。
- 固定参数、仓库根目录/`.git` 检查和 NUL 分隔解析留第 9 步。
- 已完成 8/18 步，剩余 10 步；下一步仅为目录规范化/身份与仓库边界、`main` 快照解析。停等 Owner 确认。

### 第 9 步：仓库边界与 main 快照

- `internal/gitrepo/repository.go` 包含目录逻辑：`ResolveDirectory`、`RecheckDirectory`、`Directory`、`ErrInvalidDirectory`、`ErrRepositoryIdentityMismatch`；Unix 下读取设备号/文件号生成规范 `device:inode`。
- 新增 `internal/gitrepo/repository.go`：`InspectRepository`、`OpenRegisteredRepository`、`ReadMainCommits`、`Repository`、`Commit` 及固定错误分类。
- 边界校验：拒绝 `.git` 缺失/符号链接/普通文件、bare、父仓库子目录、外置 gitdir、SHA-256 对象格式、浅克隆、部分克隆、`alternates`、`grafts`、`commondir`；Git 目录固定为规范工作树下的 `.git`。
- `main` 快照：先 `rev-parse --verify refs/heads/main^{commit}` 固定完整 SHA-1，再 `git log --first-parent` 读取；固定参数、`--no-replace-objects`、`--no-pager`，NUL 分隔 `%H`、`%s`、`%cI`。
- 解析校验：40 位小写 SHA-1、UTF-8/无控制字符/≤512 字节标题、RFC3339 时间转 UTC；记录数不超过请求上限，空/畸形输出报错。
- `OpenRegisteredRepository` 先复核规范路径与目录身份，再重新校验仓库边界；身份不符返回 `ErrRepositoryIdentityMismatch`。
- 未实现 Store Reader、工具、CLI、服务装配或 HTTP 映射。

实际验证（临时仓库，已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 正常仓库与中文标题 | 边界通过，摘要字段/UTC 正确。 |
| 合并提交 | 只沿第一父链，包含合并提交，不包含被合并分支提交。 |
| 缺少 `main` | `ErrMainNotFound`。 |
| 子目录、bare、链接工作树、SHA-256 | 均拒绝。 |
| 浅克隆、`alternates`、`grafts` | `ErrRepositoryIncomplete`。 |
| 目录身份不符 | `ErrRepositoryIdentityMismatch`；身份一致时重开成功。 |
| 非法 limit | `ErrInvalidLimit`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 探针曾因 `git log` 记录间换行和 macOS `/var` 符号链接路径误判；修正解析与使用规范路径后通过，非产品缺陷。
- 正式 Git 边界/快照测试留第 18 步；当前使用临时仓库。
- 已完成 9/18 步，剩余 9 步；下一步仅为可信 Owner 仓库登记/启停 CLI。停等 Owner 确认。

### 第 10 步：Owner 仓库维护 CLI

- 新增 `cmd/git-repositories-admin`：
  - `register -repository-id -tenant-id -name -path`；
  - `set-status -repository-id -tenant-id -status enabled|disabled`；
  - 帮助不加载配置或数据库；拒绝重复/未知/位置参数。
- 不使用业务 `AGENT_ACCESS_TOKEN`；依赖进程数据库凭证与本机目录访问权，是可信 Owner 运维入口。
- 登记顺序：参数检查 → `InspectRepository`（规范化路径、目录身份、Git 边界）→ `Store.RegisterGitRepository`；文件系统/Git 检查在数据库写入前完成。
- 预算为 `DATABASE_TIMEOUT + GIT_READ_TIMEOUT`（登记），启停仅数据库超时；遵守父级取消。
- 输出固定 `created`、`unchanged` 或 `updated`；不输出名称、路径、参数或数据库诊断。
- 团队不存在、冲突、非法元数据、未找到与数据库故障映射为固定错误；提交后输出失败提示“已提交但输出失败，重试安全”，非零退出，不描述成回滚。
- 不自动迁移、不创建团队、不修改 Git、不写外发策略、不调用模型。

实际验证（隔离 schema + 临时仓库，临时测试已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 首次登记 | `created`，数据库保存规范路径/身份。 |
| 重复登记 | `unchanged`。 |
| 同 ID 改名称 | 冲突，失败。 |
| 停用后再登记 | `unchanged`，保持停用。 |
| 启停 | `updated`，重复设置成功。 |
| 其他团队启停 | `repository not found`。 |
| 帮助 / 缺参数 / 重复参数 / 位置参数 / 未知子命令 | 按契约拒绝或输出用法。 |
| 不存在目录 | 失败，无写入。 |
| 提交后输出失败 | 状态已提交，返回固定“输出失败”错误。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 临时探针曾因夹具用户名 `u` 不满足 3 字符约束而误判“团队不存在”；修正夹具后通过，非产品缺陷。
- 正式 CLI 测试留第 18 步；未执行开发库迁移。
- 已完成 10/18 步，剩余 8 步；下一步仅为 Reader 按请求查库、目录复查、共享预算与整批外发检查。停等 Owner 确认。

### 第 11 步：Reader

- 新增 `internal/gitrepo/reader.go`：`Reader`、`RepositoryStore`、`CommitAccess`、`RecentCommits`、`NewReader`、`ListRecentCommits`。
- 每次调用：
  1. 校验 limit（1～20）；
  2. 用一个 `GIT_READ_TIMEOUT` 预算包裹查库、目录复查、Git 读取与解析；
  3. `GetEnabledGitRepository` 按可信团队+ID+启用状态查询；
  4. 不存在/停用/跨团队统一 `ErrRepositoryUnavailable`，不读文件系统或 Git；
  5. `OpenRegisteredRepository` 复核规范路径、目录身份与仓库边界；
  6. `ReadMainCommits` 读取 main 第一父链；
  7. 逐条检查团队/仓库/提交三元组，任一未批准整次 `ErrModelAccessNotApproved`。
- 不缓存仓库记录，不持有“当前仓库”共享字段；每次调用重新查库。
- 父请求取消/超时保留原生分类；父级仍有效时本地预算耗尽返回 `ErrGitReadTimeout`；其他失败包装为固定操作名并保留底层 `errors.Is/As`。
- `access == nil` 表示无批准；返回结果不含未批准提交。
- 未实现工具参数/输出、服务器装配、HTTP 映射或预览 CLI。

实际验证（临时仓库 + Fake Store/Access，已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 两条提交均批准 | 返回仓库 ID 与两条摘要。 |
| 连续两次调用 | Store 被调用两次，无缓存。 |
| 部分/全部未批准 | `ErrModelAccessNotApproved`，无部分结果。 |
| Store 无记录 | `ErrRepositoryUnavailable`。 |
| 目录身份不符 | 保留 `ErrRepositoryIdentityMismatch`，不伪装不可用。 |
| 本地预算耗尽 | `ErrGitReadTimeout`。 |
| 父级取消 | `context.Canceled`。 |
| 非法 limit / 缺少依赖 | 对应固定错误。 |
| 目录被删除 | 查询失败，不伪装不可用。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式 Reader 测试留第 18 步；当前使用 Fake Store 与临时仓库。
- 工具 JSON 编码、32/64 KiB 限额与 HTTP 分类留第 12～14 步。
- 已完成 11/18 步，剩余 7 步；下一步仅为必填仓库 ID 的工具参数与结果编码。停等 Owner 确认。

### 第 12 步：list_recent_commits 工具

- 新增 `internal/tool/commits.go`：
  - `NameListRecentCommits`、严格参数 `{repository_id, limit}`；
  - 成功输出 `schema_version=1`、`data_source="local_git"`、`repository_id`、`branch="main"` 与三个提交字段；
  - 输出上限 64 KiB；参数沿用 8 KiB/严格 JSON。
- `limit` 省略默认 5，范围 1～20；显式 `null`、浮点、字符串、越界、重复/未知字段、非法仓库 ID 均拒绝，且不回显值。
- 工具目录仅在 `*gitrepo.Reader` 非 nil 时公布；描述要求显式 `repository_id`，目标不明确时请用户补充，不内嵌仓库清单。
- `Executor` 增加 `commits *gitrepo.Reader`；`NewExecutor(searcher, identity, issues, commits)`；nil 时不公布，直接调用为未知工具。
- 错误分类：仓库不可用保留 `ErrRepositoryUnavailable`；未批准保留 `ErrModelAccessNotApproved`；其他查询失败包装为 `ErrCommitLookupFailed` 并保留底层分类；编码/超限为 `ErrToolFailed`。
- `cmd/server`、`agent-smoke` 暂传 nil Reader；工具接入与服务器装配留第 13 步。

实际验证（临时仓库 + Fake Store/Access，已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 目录 | 时间 + `list_recent_commits`；nil Reader 时仅时间工具，调用为未知工具。 |
| 默认/指定 limit | JSON 字段正确，提交数受 limit 限制。 |
| 缺 ID、null ID、非法 ID、null/0/21/浮点/字符串 limit、未知/重复字段、尾随 JSON | 均 `ErrInvalidArguments`。 |
| 仓库不可用 / 未批准 | 保留对应分类。 |
| 数据库故障 | `ErrCommitLookupFailed`，不泄露底层诊断。 |
| Viewer | `ErrPermissionDenied`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 既有工具/Agent 测试 | 因 `NewExecutor` 新增参数尚未适配，按计划第 18 步统一调整。 |
| 开发库 | 未连接、未迁移。 |

限制与停等：

- 正式工具/Executor 测试留第 18 步；当前使用临时探针。
- 服务器装配、HTTP 403/500 映射与 Run 收尾留第 13、14 步。
- 已完成 12/18 步，剩余 6 步；下一步仅为静态工具目录、身份复查与服务端装配。停等 Owner 确认。

### 第 13 步：服务端装配与静态目录

- `cmd/server` 的 `buildAgent` 新增：
  - `gitrepo.NewClient("")`；
  - `gitrepo.NewReader(st, gitClient, cfg.GitModelAccessAllowlist, cfg.GitReadTimeout)`；
  - 注入 `tool.NewExecutor(..., issueReader, commitsReader)`。
- 工具是否公布只取决于 Reader 是否装配，不查询仓库表、不按启动时仓库数量隐藏；空表仍提供静态 `list_recent_commits` 定义。
- 工具描述不嵌入任何团队仓库清单；执行前仍由 Executor 复查身份与角色。
- Git 可执行文件是装配依赖，缺失时启动失败，避免公布无法执行的工具。
- `agent-smoke` 继续传 nil Git Reader，仅保留时间工具演示。
- 适配 `cmd/server` 测试夹具的 `GitReadTimeout`，不连接数据库或读取仓库。
- 未修改 HTTP 错误映射、Run 收尾或文档。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建、`gofmt`、`git diff --check` | 通过、干净。 |
| `cmd/server` 既有测试 | 通过（含构建不探测外部依赖、检索接线）。 |
| 既有工具/Agent 测试 | 仍因 `NewExecutor` 新增参数未适配，按第 18 步统一调整。 |
| 数据库/仓库 | 未连接、未读取；开发库未迁移。 |

限制与停等：

- HTTP 403/500 分类、Run 收尾与回放留第 14 步；正式装配用例留第 18 步。
- 已完成 13/18 步，剩余 5 步；下一步仅为 Agent/HTTP 错误分类与 Run 收尾核对。停等 Owner 确认。

### 第 14 步：HTTP 分类与 Run 收尾

- `internal/httpapi/agent.go` 新增分类，顺序在整请求取消/超时之后、身份与文档错误之前：
  - `gitrepo.ErrRepositoryUnavailable` → 403 `PERMISSION_DENIED`，与角色不足同一固定提示，不暴露仓库是否存在；
  - `gitrepo.ErrModelAccessNotApproved` → 403 `MODEL_ACCESS_NOT_APPROVED`；
  - `gitrepo.ErrGitReadTimeout` / `tool.ErrCommitLookupFailed` → 500 `INTERNAL_ERROR`。
- 保持整请求到期优先 504、客户端取消不写响应；Issue 与文档既有映射不变。
- 失败 Run 继续复用既有 `finishFailedRun` 路径写入状态、阶段/操作与错误码；回放读取快照，不重新查库或执行 Git。
- 停用/重新启用只影响后续查库；在途调用与历史 Run 快照不被改写；批准变更仍需重启。
- 未修改 Run 状态机、Agent 循环或数据库表。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| 生产构建、`gofmt`、`git diff --check` | 通过、干净。 |
| HTTP 端到端 403/500/Run 收尾用例 | 未执行：`internal/httpapi` 测试仍因旧 `NewExecutor` 调用无法编译，按第 18 步统一适配。 |
| 开发库/仓库/模型 | 未连接、未读取、未调用。 |

限制与停等：

- 分类的端到端断言留第 18 步；当前仅完成代码映射与构建检查，不能称为验收通过。
- 已完成 14/18 步，剩余 4 步；下一步仅为预览 CLI 参数、Token、Admin 与按团队查库。停等 Owner 确认。

### 第 15 步：预览 CLI 基础

- 新增 `cmd/git-commits-preview`：
  - 必填 `-repository-id`，可选 `-limit`（默认 5，1～20）；
  - 帮助不加载配置、不连库；
  - 拒绝重复/未知/位置参数，不接受路径、团队、分支、Token 参数。
- Token 只从进程环境 `AGENT_ACCESS_TOKEN` 读取，不从 `.env` 补齐。
- 复用 JWT 验签、当前账号/成员查询与 `OperationPreviewRecentCommits`（仅 Admin）；团队来自可信身份。
- 在任何 Git 读取前完成 Admin 检查，并按可信团队+仓库 ID 调 `GetEnabledGitRepository`；不存在/停用/跨团队统一 `repository not found`。
- 本步不读取 Git、不输出摘要或候选（第 16 步完成）；成功时无输出。
- 不自动迁移、不创建账号/团队、不改 Git、不写批准、不调用模型。

实际验证（隔离 schema，临时测试已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 帮助 / 缺 Token / 缺 repository-id | 分别输出用法或固定错误。 |
| 非法 ID、limit 0/21/非整数、重复参数、位置参数、未知参数 | 均拒绝。 |
| Admin 本团队启用仓库 | 成功（当前无输出）。 |
| Viewer | 拒绝。 |
| 其他团队 Admin | `repository not found`。 |
| 停用仓库 | `repository not found`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库/仓库/模型 | 未连接、未读取、未调用。 |

限制与停等：

- 探针曾因提前关闭 Store 导致停用步骤失败；保持连接后通过，非产品缺陷。
- 摘要与三元组候选输出、取消、短写和断管留第 16 步；正式 CLI 测试留第 18 步。
- 已完成 15/18 步，剩余 3 步；下一步仅为预览摘要与候选输出。停等 Owner 确认。

### 第 16 步：预览摘要与候选输出

- `internal/gitrepo/reader.go` 拆分：
  - `PreviewRecentCommits`：查库、目录复查、main 快照，不检查外发批准；
  - `ListRecentCommits`：复用 Preview，再逐条检查三门批准。
- `cmd/git-commits-preview` 通过 `PreviewRecentCommits` 读取摘要并输出完整 JSON：
  - `schema_version`、`data_source="local_git"`、`branch="main"`、`repository_id`；
  - `commits` 三个字段；
  - `candidates` 每项 `tenant_id`/`repository_id`/`commit_id`。
- 不使用、不修改外发批准；候选不等于批准，不写配置、不调用模型。
- 输出一次性写入；短写返回 `preview completed but output was truncated`，写入错误返回 `preview completed but output failed`；已读取的摘要不描述为回滚。
- 预算为数据库超时 + Git 读取预算；主流程保持 SIGPIPE 忽略、取消与固定诊断。

实际验证（隔离 schema + 临时仓库，临时测试已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 两条提交、未配置批准 | 输出 2 条摘要 + 2 条候选。 |
| 候选字段 | 团队/仓库/提交 ID 与摘要一致。 |
| `-limit 1` | 摘要与候选各 1 条。 |
| 字段边界 | 不含作者、正文、路径或其他团队字段。 |
| 短写 | 返回截断错误，退出失败。 |
| 写错误（EPIPE） | 返回输出失败。 |
| 停用仓库 | `repository not found`。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 开发库/模型 | 未迁移、未调用。 |

限制与停等：

- 取消/断管的正式 CLI 测试留第 18 步；当前用短写与 EPIPE Writer 验证。
- 已完成 16/18 步，剩余 2 步；下一步仅为 README、环境示例与运行顺序更新。停等 Owner 确认。

### 第 17 步：运行说明与配置示例

- `README.md` 更新为第四阶段：
  - 顶部状态改为第 1～16 步生产代码完成、第 17 步文档完成、第 18 步测试未执行；
  - 迁移范围改为 `0001～0007`，说明四个业务 CLI 都不自动迁移；
  - 运行顺序新增仓库登记/启停、Admin 预览、Git 候选批准与重启、`list_recent_commits` 调用方式；
  - 迁移表、工具表、错误表补充 0007、`list_recent_commits`、仓库 403 与 Git 500；
  - 修正 Agent 装配包含 Git Reader 的描述。
- `.env.example` 补充“候选由 `git-commits-preview` 输出、人工批准后重启”的说明；保留 `GIT_READ_TIMEOUT` 与 `GIT_MODEL_ACCESS_ALLOWLIST`，旧仓库环境键不恢复。
- 修正 `cmd/server` 顶部过时注释（不再声称不构造 Agent/检索器）。
- 未修改生产逻辑；未迁移开发库、未登记真实仓库、未写入真实批准。

实际验证：

| 检查 | 实际结果 |
| --- | --- |
| README 关键段落 | 0007、维护/预览命令、Git 白名单、工具与 403/500 均已更新。 |
| `.env.example` | 仅保留读取预算与 Git 外发白名单；旧键仍拒绝。 |
| 构建、`gofmt`、`git diff --check` | 通过、干净。 |
| 全量测试 | 未执行；迁移计数与构造器适配仍待第 18 步。 |
| 开发库/仓库/模型 | 未迁移、未登记、未调用。 |

限制与停等：

- README 历史章节保留旧阶段记录；当前能力以顶部与第四阶段运行顺序为准。
- 已完成 17/18 步，剩余最后一步；下一步统一新增/调整测试、隔离 PostgreSQL 与真实 Git 验收、全量 race/vet/build/格式检查及八维度审查。停等 Owner 确认。

### 第 18 步：统一测试与总体审查

- 已适配既有 Executor 构造器和迁移计数测试；新增配置、Store、Git、工具、HTTP、维护/预览 CLI、真实进程及 Debug 用例。未删除既有测试或用 Skip 掩盖失败。
- 使用新建的独立临时 PostgreSQL 17.12 集群及真实临时 Git 仓库，模型为本机 HTTP Fake；两个 HTTP 入口、两团队三仓库、动态登记/启停、三元组批准、失败 Run、重启回放和脱敏主流程通过。
- 本项目 Git 已单独执行只读查询，返回 5 条摘要；未修改主仓库历史或向模型外发摘要。
- 带/不带数据库的全量普通及 race 均执行，因 5 项生产问题失败；没有检测到 data race，不能将失败的 race 命令记为通过。vet、build、gofmt 和 diff 格式检查通过。
- 必须修复：对象目录外置符号链接漏检、输出超限不主动回收进程、批准校验脱离总预算、维护 CLI 短写误报成功、仓库检查吞掉取消/进程错误分类。失败回归测试保留。
- 完整文件范围、验证证据、环境/夹具纠正、八维度结论及限制见[总体审查报告](../code_review/week4-stage4-list-recent-commits.md)。
- 开发库未迁移/登记，未读取真实 `.env`、修改真实批准或调用真实模型；本次未修复生产问题、未提交。第 18 步测试与审查工作已执行，但阶段验收尚未完成，等待 Owner 安排修复与复审。

### 第 18 步后续：五项问题修复与复审

- Owner 授权“好，都修一下”后，修复对象目录与内部链接漏检、输出超限回收、批准阶段总预算、维护 CLI 短写及仓库检查错误分类。
- 生产修改限定在 `internal/gitrepo/{client,repository,reader}.go` 和 `cmd/git-repositories-admin/main.go`；对应测试保留原失败用例，并新增对象分片/文件/pack/info 链接、正常 pack、stderr 超限和七处命令错误分类覆盖。
- 带/不带独立 PostgreSQL 的全量普通与 race 全部通过，Git/维护 CLI 专项 race 连跑三轮通过；vet、build、格式检查和本项目 Git 只读验证通过。真实进程及 Debug 使用真实临时 Git、隔离 PostgreSQL 和 Fake 模型，不冒充真实模型验收。
- 对象目录分批遍历，每批最多 128 项，检查取消且不读取对象内容；仍沿用受控本机目录边界，不承诺抵御并发替换，也不将此次小规模验收描述为超大仓库性能验收。
- 18 步实现与复审完成，当前没有必须修改的问题，等待 Owner 确认。完整证据与八维度结论见[审查报告第 6 节](../code_review/week4-stage4-list-recent-commits.md#6-修复与复审记录)。未提交、未进入后续阶段。

### Owner 确认

- 2026-12-10，Owner 在复审通过后明确要求“提交吧，另外把本阶段完成的工作说明一下”，确认本阶段交付并授权提交。
- 本次提交包含阶段实现、五项修复、测试、配置示例及文档；不推送远端，不自动展开下一阶段。开发库和真实模型未验证的限制保持不变。

### 提交记录

- 已按 Owner 指令提交 `7f775b8`：`feat: 完成多团队 Git 提交查询、仓库管理与阶段验收`。
- 本记录在第五阶段第 1 步依据实际 Git 历史补充；前文“未提交”“等待确认”等表述保留为对应步骤当时的历史状态，不代表当前状态。
- 后续 Owner 已确认[第五阶段日志工具方案](week4-stage5-search-error-logs.md)，当前只完成该方案落盘，不表示日志工具已实现；第四阶段的开发库、真实模型等未验证限制保持不变。
