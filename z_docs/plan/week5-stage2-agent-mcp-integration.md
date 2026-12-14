# 第五周第二阶段：Agent 接入 MCP

拟定日期：2026-12-12。修订日期：2026-12-14。

状态：以第一阶段提交 `4f3663b` 为基线，第二阶段已实施，独立审查发现的 6 项问题已整改并执行回归，待复审。前文保留实施前的基线和约定，最新结果见文末。

## 1. 阶段定位与前置条件

第五周唯一目标是让 Agent 通过独立 MCP Server 使用研发工具。本阶段的唯一主增量是：把现有自动模式中的 `get_issue` 从进程内执行切换到 MCP 调用，同时保留身份、授权、外发批准和 Run 持久化语义。

本周仍按五个阶段推进：独立 Server、Agent 接入、补齐四个工具、故障恢复、整周验收。本文件只覆盖第二阶段；第三阶段已有单独方案草稿，实施前仍须按前序实际代码复核，不把方案当作已实现能力。

### 1.1 已核实的当前代码

| 位置 | 当前真实行为 | 本阶段拟议变化 |
| --- | --- | --- |
| `internal/config/mcp.go` | 已有 `LoadMCP()`、数字回环地址和独立 MCP JWT 配置；服务端默认允许端口 `0` 供测试使用。 | 增加 API 客户端超时配置；客户端拒绝端口 `0`，仍固定构造 `http://<MCP_ADDR>/mcp`。 |
| `internal/auth/mcp_token.go` | `MCPTokenManager.Sign()` 接收相对有效期，最长 5 分钟；`Verify()` 校验 MCP 专用密钥、Issuer、Audience 和时间。 | 保留 `Sign()`；增加供 API 内部委派使用的绝对到期上限，避免突破原 API Token 的 `exp`。 |
| `internal/auth/token.go` | API `Verify()` 只返回用户、团队，丢弃已验证的到期时间。 | 在可信返回值中保留已验证的到期时间，不改变 API Token 的一小时有效期。 |
| `internal/auth/identity.go` | `Authenticate()` 查询当前身份；`Recheck()` 不保存原 Token、不重新验签。 | 保留可信凭证到期时间，供 MCP 委派使用；数据库复查只能改变当前权限，不能续期。 |
| `internal/mcpserver/get_issue.go` | 工具业务错误使用 `HTTP 200 + result.isError=true` 和固定 JSON 文本；工具内身份复查故障可能归入 `TOOL_FAILED`。 | 区分 HTTP、协议和工具错误；仅为工具内身份故障补 `IDENTITY_CHECK_FAILED`，不改变公开 API。 |
| `internal/agent/chain.go` | `New()` 接收具体的 `*tool.Executor`，自动链和文档链都使用它。 | 保留原入口；增加带静态分发器的 MCP 装配入口，文档链继续使用本地 Executor。 |
| `internal/agent/tool_loop_runtime.go` | 已有 `Definitions()`、`Invoke()` 两方法接口。 | 复用该接口，不建设通用工具注册中心。 |
| `cmd/server/main.go` | API 同时装配本地 Issue Reader 和其余工具。 | 生产 API 不再装配本地 Issue Reader；Issue 由 MCP Server 查询，其余工具保持本地。 |
| `internal/httpapi/runs.go` | 新 Run 执行 Agent；重放和 GET 只读快照。 | 维持该行为，不因 MCP 增加重放时的外部调用。 |

第一阶段已经完成并提交：独立 MCP Server、MCP JWT Manager、Bearer 认证、`get_issue`、响应脱敏、请求取消传播、独立进程测试和真实 PostgreSQL 隔离验收均已交付。第一阶段尚未接入 Agent，也没有公开 MCP Token 签发接口；第二阶段只补 API 内部委派和 `get_issue` 路由。

### 1.2 本次复核结论

- 复用 [第一阶段](week5-stage1-mcp-server.md) 的无状态 `/mcp`、专用验签器、Bearer 中间件和 `get_issue`。`TestMCPProcessLifecycle` 是独立 Server 的集成测试，不是生产 Client；不能直接搬用测试中的固定密钥、简化 Transport 或超时。
- 本方案对第一阶段代码的两处定向调整为：第 4 步扩展内部签发逻辑，第 7 步补工具执行期间的身份故障码。其余 HTTP 状态、工具输入和成功结果不变。超出这两处的前序契约变更先报告、等确认。
- 已按锁定的 SDK `v1.9.1` 核对版本协商和隐式重试，限制见 3.6。第 1 步只检查相对 `4f3663b` 是否出现影响契约的新变化，不重复建设 Server。

## 2. 目标与非目标

### 2.1 目标

- 继续使用 `POST /agent` 和 `POST /conversations/{id}/runs`，不新增调用入口。
- 自动模式选择 `get_issue` 时，必须通过真实 Streamable HTTP 到独立 MCP Server 执行。
- API 内部按当前可信用户和团队签发 MCP 专用 Token，不向客户端提供兑换接口。
- MCP Token 的到期时间不得晚于原登录 Token；每次 MCP HTTP 请求都携带专用凭证。
- Server 继续独立验签、查询当前身份、检查角色和 Issue 外发批准。
- 保留既有工具输出、成功轨迹、失败收尾和幂等重放语义。
- 有界处理协议、网络、超时、输出和错误；失败不回退本地 Issue。

### 2.2 非目标

- 不把文档、Git、错误日志迁到 MCP；它们属于后续工具扩展阶段。
- 不改变 `documents` 固定问答链、引用与拒答逻辑；本阶段文档检索仍走本地 Executor，切换到 MCP 属于第三阶段。
- 不增加登录接口、公开 MCP Token 接口、刷新 Token 或后台服务账号。
- 不增加数据库表、迁移、Run 状态或工具存储字段。
- 不做动态工具注册、任意 MCP Server、多供应商网关或通用连接池。
- 不实现自动重连、断线续跑、透明重试、长期会话恢复。
- 不实现 OAuth、`stdio`、旧版 HTTP+SSE、远程主机或公网部署。
- 不将合成 Issue 样例描述为真实外部工单系统。

## 3. 核心契约

### 3.1 工具路由

| 工具 | 第二阶段生产路径 |
| --- | --- |
| `get_current_time` | 现有本地 Executor。 |
| `search_project_docs` | 现有本地 Executor。 |
| `get_issue` | MCP Client -> 独立 MCP Server -> 原 Executor/Issue Reader。 |
| `list_recent_commits` | 现有本地 Executor。 |
| `search_error_logs` | 现有本地 Executor。 |

路由由代码中的精确工具名决定，不能由模型、请求参数或远端目录改变。

- API 的本地 Executor 不再装配 Issue Reader，避免保留可误调用的生产旁路。
- 本地 `tool.Executor` 的 Issue 实现保留，供 MCP Server 和既有组件测试使用；这不是生产降级路径。
- 工具目录中的 `get_issue` 只出现一次，名称、说明与参数含义保持一致。
- 远端公布额外工具时，本阶段不自动启用，不把远端描述、instructions 或资源内容直接加入 Prompt。
- MCP 不可用时，仅实际选中 Issue 的执行失败；健康检查、登录、查询、纯回答和其他本地工具不预先探测 MCP。

### 3.2 可信身份与到期时间

拟给 `auth.TokenIdentity` 和 `auth.CurrentIdentity` 增加 `ExpiresAt time.Time`，使用 `json:"-"`，保持整体格式化脱敏：

1. `TokenManager.Verify()` 只有完整验签、Issuer/Audience 和时间验证成功后，才从 Claims 复制 `exp`。
2. `IdentityService.Authenticate()` 将该到期时间与当前数据库身份一起返回。
3. `WithIdentity()` 按值传递该字段；不存原始登录 Token，不从请求正文读取到期时间。
4. `Recheck()` 仍只按可信用户、团队查库，返回新角色，同时保留输入 Context 的原凭证到期时间，禁止重置为“当前时间加一小时”。
5. 原有本地组件可继续使用不含到期时间的测试身份；但这种身份不能签发 MCP Token，不能默认补一个期限。
6. `/auth/me` 仍显式构造现有响应，不增加到期字段或凭证。

原 API Token 的格式、一小时有效期、登录响应和既有本地操作的期限语义不因此整体改变。本阶段只要求：缺失或过期的委派依据不能发起新的 MCP 调用。

### 3.3 内部 MCP 凭证委派

在 `internal/auth/` 中增加面向当前调用的委派组件，依赖当前身份复查服务及第一阶段的 MCP Token Manager。对调用者只暴露按 Context 签发的能力，不接收普通用户/团队参数。

每次实际调用远端 Issue 时：

1. 在本次调用预算内检查取消，取得可信身份及原登录 Token 的绝对到期时间；缺失或已过期则不出站。
2. 调用 `IdentityService.Recheck()` 重新查询账号、团队成员和角色。核对用户、团队未切换，用新身份执行 `auth.Authorize(..., auth.OperationGetIssue)`，不沿用旧角色。
3. 复查后再次检查取消。保留 `MCPTokenManager.Sign(userID, tenantID, lifetime)` 的原签名与相对时长校验；委派改用包内方法传入原登录 `exp`，两者复用同一份 Claims 构造和签名逻辑。
4. 签发时只取一次 `now`；按整数秒设置 `iat = nbf = now.Unix()`、`exp = min(iat + 300, 原登录 exp)`。若距该绝对上限不足完整 1 秒则拒绝，不能向上取整，也不能在外层先算剩余时长再交给重新读时钟的 `Sign()`。
5. 向本次 Client 调用返回专用凭证和**实际签入的绝对到期时间**，用于收紧调用期限。失败不返回部分凭证；不从未验签的原始 Token 重新解析 `exp`。MCP Server 只验签，不承担再次委派。

MCP Token 不含角色、问题、工具参数、Issue 正文或外发批准；用户与团队来自可信身份，不能由模型指定。Run ID 不作授权事实，本阶段也不为它新增 Token 字段。

一个工具调用内的发现、列工具和执行使用同一份短期凭证；后续独立工具调用可重新签发，但仍受原登录到期时间约束。这不是登录续期，也不因认证失败自动重签并重放已发出的工具请求。

### 3.4 配置与启动

复用 `MCP_ADDR` 和 `MCP_JWT_*`，不新增任意 URL 配置：

- Client 目标固定由已校验地址构造为 `http://<MCP_ADDR>/mcp`。
- `MCP_ADDR` 默认 `127.0.0.1:18081`。复用数字回环 IP 解析，支持带方括号的 IPv6；不接受主机名、通配地址、zone、路径、查询参数或用户信息。Server 监听可用端口 `0`，Client 连接只接受 `1～65535`，不改共用监听规则。
- 新增 `MCP_CALL_TIMEOUT`，默认 `30s`，要求大于 0 且不超过 5 分钟；覆盖一次完整远端操作，而不是每个 HTTP 子请求各重置一次。
- 新增独立 `config.LoadMCPClient()`，复用现有地址和 JWT 解析；超时只由客户端入口加载，不使独立 Server 多出无用的客户端要求。
- 通用 `Load()`、文档和维护 CLI 不强制依赖 MCP 配置。
- `cmd/server` 配置了对话模型时，在连接数据库/迁移之前校验 MCP 客户端与密钥配置；缺失或冲突时启动失败，不自动恢复本地 Issue。
- 未配置对话模型时，保持现有认证和查询模式，不要求 MCP 密钥或探测 MCP。
- 配置合法但 MCP 进程未启动时，API 可以启动；实际调用远端工具才报告故障。

| 配置 | API Server（已配置模型） | MCP Server |
| --- | --- | --- |
| `AUTH_JWT_*` | 登录签发与验签 | 不需要，不用于 MCP 验签 |
| `MCP_JWT_*` | 内部委派签发 | 使用与 API 委派端一致的密钥、Issuer、Audience 验签；三项分别与登录配置隔离 |
| `MCP_ADDR` / `MCP_CALL_TIMEOUT` | 固定目标 / 完整操作预算 | 监听地址 / 不读取客户端超时 |
| `ISSUE_MODEL_ACCESS_ALLOWLIST` | 不装配 Issue Reader，不执行批准 | 启动时加载，按团队、编号、内容哈希批准 |
| `DATABASE_URL` / 对话模型 | 查身份、保存 Run 等 / 执行 Agent | 同一业务库查身份和 Issue / 不需要模型 |

通用 `config.Load()` 仍可能解析显式传入的白名单。批准职责以 Reader 装配位置为准，不为此拆分通用配置。批准变更后重新加载配置的进程是 MCP Server，仅重启 API 不会生效。

### 3.5 受限 HTTP 传输

独立客户端封装在 `internal/mcpclient/`，业务 HTTP 层不操作 SDK：

- 使用专用 `http.Client`/Transport，不使用带有共享默认凭证的全局客户端。
- 禁用环境代理、自动重定向和 Cookie；每次 RoundTrip 核对目标 scheme、host、port、path 与批准端点完全一致。
- 所有请求只注入本次调用的 MCP Bearer；不转发 API Authorization、Cookie、Idempotency-Key 或其他入站头。
- Token 和身份不能写到共享 Client 的可变字段；共享底层连接只能复用连接，不能复用授权状态。
- 分层限制如下，Client 可以比 Server 更严格，不因 Server 缓冲较大而放宽业务输出。

| 层次 | 上限 | 适用对象 |
| --- | --- | --- |
| 工具 | 参数 8 KiB，结果 32 KiB | 原始 `get_issue` 参数与解出的业务 JSON |
| Server | 请求体 256 KiB，响应缓冲 512 KiB | 单个 HTTP 请求与 SDK 序列化后的协议响应 |
| Client | 响应头 32 KiB，响应体 256 KiB | 每个 HTTP 响应，含发现、目录、工具调用及错误响应 |

- 在交给 SDK 解析前有界读取 JSON 响应并检查实际大小；不能只信任 Content-Length，不能把超限截断成合法成功结果。
- 禁用自动压缩并拒绝非约定的压缩响应；拒绝本阶段非预期的流式内容，不能无界读取 SSE。
- 空响应通知按 SDK 协议规则处理；有体 JSON 响应先通过既有严格 JSON 检查，防止重复字段被 SDK 解码覆盖。
- Response.Body、会话及后台任务在全部成功/失败/取消路径释放；服务关闭时释放本客户端拥有的空闲连接。

Token 和请求体不得进入 SDK 调试日志、HTTP dump 或错误文本；应用只记录固定操作名、稳定分类及已有请求关联字段。

### 3.6 SDK 调用生命周期

本阶段选择“每次远端工具调用创建并关闭一个 SDK 会话”，不保留跨用户或跨 Run 的 MCP 会话：

```text
校验工具名与参数
  -> 当前身份复查、专用 Token 签发
  -> 创建本次调用的 SDK Client/Transport
  -> SDK Connect 完成所选协议代际的初始化/发现
  -> tools/list 核验 get_issue 契约
  -> tools/call 执行一次 get_issue
  -> 校验并转换工具结果
  -> 关闭会话并返回
```

- 复用第一阶段固定的 SDK，不升级依赖，也不自行实现 JSON-RPC。
- `DisableStandaloneSSE=true`；`MaxRetries=-1`，注意该 SDK 中 `0` 不是关闭重连。
- 关闭 SDK 自动 MultiRoundTrip 处理；不提供 sampling、elicitation、roots、远端日志或变更订阅回调。收到需额外输入的结果直接拒绝，不让 SDK 自动再次执行工具。
- `Connect` 默认先尝试 `2026-07-28` 的 `server/discover`，可协商版本或回退到 `2025-11-25` 的 `initialize`。只允许 SDK 正常版本协商和明确不支持发现方法的旧协议回退；不手写两套握手，不将任意失败当成版本不兼容。
- 每次 `tools/list` 最多接受 32 项、一个有界页面；非空下一页游标本阶段视为不支持的目录契约，不实现自动分页。
- `get_issue` 必须存在且只出现一次，输入为 `type: object`，仅有必填字符串 `issue_id`，`additionalProperties: false`。拒绝额外参数、`x-mcp-header` 等参数头映射；工具参数不得写入 HTTP 头。
- 校验参数契约时比较字段与类型等语义，不按 JSON 文本顺序比较；不新增通用 Schema 兼容引擎。
- 返回其他工具仅可忽略，不自动导入 Agent 目录。
- 不缓存远端工具结果、身份、角色或批准结论。

**按实际出站请求限制重试。** `MaxRetries=-1` 和关闭 MultiRoundTrip 并不能覆盖 SDK 的以下两条路径：

1. `Connect` 在发现失败后可能继续 `initialize`。本次调用的 Transport 在 SDK 消费响应前识别 HTTP 状态和受限错误体，保留第一个终止原因。遇到 401/403、429、5xx、非法目标、超限、非法响应或传输故障时阻止后续出站，不允许回退覆盖原错误。合法版本协商按上面的规则处理。
2. `ClientSession.CallTool` 遇到 `CodeHeaderMismatch` 可能刷新工具目录，若参数头映射变化还会再发一次调用。首次 `tools/call` 交给底层 Transport 前就标记已发送；此后禁止刷新目录、分页或再次发送 `tools/call`，即使响应丢失也不重置。保留正常取消和资源清理，不把清理失败覆盖到原业务错误上。

上述状态仅限单次工具调用，并发访问须安全；不是跨请求计数器。每次 Agent 工具决策最多出站一次 `tools/call`，后续独立决策重新建立自己的调用状态。第四阶段再处理有限重连。

**共享截止时间。** 从进入远端工具分支起建立 `min(父请求期限, 开始时刻 + MCP_CALL_TIMEOUT)`，取得可信身份后纳入登录 `exp`，签发后再用实际 MCP `exp` 收紧。参数校验、身份复查、签发、Connect、ListTools、CallTool、读取与结果校验共用剩余时间；每次出站前及交付结果前检查取消与到期。第一阶段 Server 的 30 秒是**单个 HTTP 请求**从认证前开始的上限，不是 Client 整次操作的预算；两者独立生效。

这种按次连接会增加协议往返，是本阶段接受的实现成本；不因此提前建设长期会话和恢复框架。

### 3.7 参数、结果与错误线路契约

`get_issue` 参数仍只有：

```json
{"issue_id":"ISSUE-001"}
```

客户端在发送前复用 `internal/tool/issue.go` 的严格参数规则：8 KiB 上限、合法 UTF-8、单对象、拒绝重复/未知字段、精确编号格式。不先转成宽松 map 后再校验，避免抹掉重复字段。MCP Server 必须再次独立校验，不能信任 Client。

成功业务 JSON 保持原样：

```json
{"schema_version":1,"data_source":"seed","found":false,"issue":null}
```

按第一阶段的 `internal/mcpserver/get_issue.go`、`auth.go` 和 `response.go` 区分三层结果：

| 层次 | 识别方式 | Client 处理 |
| --- | --- | --- |
| HTTP 入口 | 非 2xx；认证中间件返回 `{"error":{"code":"…","message":"…"}}` | 在 Transport 有界解析并保留状态与已知码的组合，不依赖 SDK 拼接的错误文本。Host 拒绝等协议层 403 不是团队拒绝。 |
| JSON-RPC 协议 | SDK 返回协议错误，可能同时带非 2xx；第一阶段只保留安全的协议诊断 | 按协议错误码处理，版本协商仅限 3.6；不得把协议 `error` 当成工具返回的业务 JSON。 |
| MCP 工具 | HTTP 200 的 `result`，`isError` 缺省或 false 为成功候选，true 为工具失败 | 检查内容类型、数量、大小和内部 JSON，再按第 5 节转换；HTTP 200 本身不能判定工具成功。 |

- 第一阶段成功结果仅有一段 `TextContent`，文本为既有业务 JSON；如同时提供 `structuredContent`，两种表示必须语义一致。
- 业务 JSON 上限 32 KiB。严格校验字段存在性、类型、重复键、未知字段、`schema_version=1`、`data_source=seed`；未命中必须显式 `found=false, issue=null`，不能把缺字段当作未命中。
- 命中时要求编号与请求相同，用可信团队和返回的业务字段复用 `store.IssueContentHash` 校验内容及摘要，不接受远端指定团队。摘要不包含团队，不能替代 Server 的租户隔离和外发批准。
- 不接受多段拼接正文、图片、资源链接或额外可执行内容，不发起二次资源下载。
- `isError=true` 时只接受一段错误 JSON 文本，例如 `{"error":{"code":"MODEL_ACCESS_NOT_APPROVED","message":"issue model access not approved"}}`。只用已知 `code` 分类，不匹配、转发或保存远端 `message`，不生成成功工具轨迹。
- 第 7 步在 `getIssueFailure` 的通用 `TOOL_FAILED` 分支之前显式处理 `auth.ErrIdentityOperation`、`auth.ErrIdentityService`、`auth.ErrIdentityContext` 等身份内部故障，返回 `IDENTITY_CHECK_FAILED`。保留现有取消、超时、未认证、团队和角色拒绝的优先级；入口 HTTP 500 的 `INTERNAL_ERROR` 不变。

业务 JSON 的参数解析、输出验证和静态说明就地放在 `internal/tool/issue.go`，在本地执行和远端适配两个真实使用方之间复用；不复制 Store 查询，不新建通用协议契约框架。SDK 结果到 `tool.Result` 的转换及远端错误到本地分类的映射放在 `internal/mcpclient/`。

### 3.8 Agent 和 HTTP 语义

- 保留 `agent.New()` 的本地具体指针入口，供现有 CLI 与组件使用。
- 增加 `agent.NewWithMCP()` 装配入口，明确接收本地 Executor 和 MCP Client，验证 nil/typed nil，不增加可变全局默认依赖。
- 两个入口共用链编译逻辑。生产自动链的 `newToolLoopRuntime` 注入私有静态分发器；`compileDocumentChain` 仍直接接收本地 Executor。不修改决策循环、文档检索或固定问答逻辑。
- 分发器实现现有 `toolInvoker`：`Definitions()` 在本地目录副本中按原顺序合入唯一的可信 `get_issue` 定义，不访问网络；`Invoke()` 仅精确匹配 `tool.NameGetIssue` 时转给 MCP Client，其余交还本地 Executor，未知名称仍拒绝。生产装配若仍带本地 Issue 定义则构造失败。
- 继续保持最多 6 次工具调用、8 次决策和原 token 计量，MCP 协议调用不计作模型用量。
- 成功远端结果仍是 `tool.Result{ToolName: "get_issue", Output: ...}`，进入原 `ToolCalls`、回答和持久化路径。
- 任何远端错误立即终止当前链，不把错误正文作为工具成功结果喂给模型，也不追加部分成功快照。
- `/agent` 仍不持久化；创建 Run 才保存既有工具快照，凭证、SDK 元数据和端点不落库。
- 重放和 GET 零模型、零 MCP 调用；MCP 停止时原结果仍可查询。

## 4. 调用链与数据流

```text
API 登录 Token
  -> API Authenticate：验签 + 当前账号/成员检查 + 保留可信 exp
  -> WithIdentity：可信用户、团队、角色快照、exp
  -> POST /agent 或新建 Run（重放不进入以下链路）
  -> Agent 分析/决策：选择 get_issue
  -> 静态分发器：只把 get_issue 交给 MCP Client
  -> 建立共享预算、参数校验、身份复查、按绝对上限签发 MCP Token
  -> 受限 HTTP（Connect -> ListTools -> 最多一次 tools/call）-> 独立 MCP Server
  -> MCP 每个请求验签并查当前身份
  -> tools/call -> Executor 再复查角色
  -> Issue Reader -> 当前团队查询 -> 内容哈希外发批准
  -> MCP 结果 -> Client 严格校验 -> tool.Result
  -> Agent 后续决策/回答
  -> /agent 直接返回；新建 Run 走原 FinishRun / FailRun
```

用户与团队只来自两端各自验证的身份链；Issue 参数不携带身份。批准配置只在 MCP Server 的 Issue Reader 中生效，API 不通过本地批准表兜底。

## 5. 失败路径

两个执行入口共用 `internal/httpapi/agent.go` 的 `classifyAgentFailure`。下表右列是 **API 对调用方** 的结果，不是 MCP Server 返回的 HTTP 状态。Client 先将已知错误还原为现有 `auth`、`issue`、`tool` 错误或受控的客户端错误，不向 HTTP 层暴露 SDK 类型。

| 情况 | 处理与外部结果 |
| --- | --- |
| 无可信身份、登录凭证缺失期限、过期或剩余不足 1 秒无法委派 | 401 `UNAUTHENTICATED`；不签发、不出站。签发组件或身份依赖故障另按 500 处理。 |
| 账号禁用、入口 HTTP 401 `UNAUTHENTICATED` 或工具同码 | 401 `UNAUTHENTICATED`。 |
| 成员移除、入口 HTTP 403 `TENANT_ACCESS_DENIED` 或工具同码 | 403 `TENANT_ACCESS_DENIED`。 |
| 角色不足或工具 `PERMISSION_DENIED` | 403 `PERMISSION_DENIED`。 |
| API/MCP 密钥等配置冲突 | 启动校验失败，无自动降级。 |
| 参数非法、未知工具、工具 `INVALID_ARGUMENTS` 或 `TOOL_FAILED` | 内部保留各自分类，外部 502 `AGENT_FAILED`；不伪装成用户问题字段 400。 |
| Issue 不存在或在其他团队 | 正常 `found=false`，不透露其他团队是否存在该编号。 |
| 工具 `MODEL_ACCESS_NOT_APPROVED` | 403 `MODEL_ACCESS_NOT_APPROVED`，不返回正文或部分工具结果。 |
| 工具 `ISSUE_LOOKUP_FAILED`、`IDENTITY_CHECK_FAILED` 或已知 HTTP 500 `INTERNAL_ERROR` | 500 `INTERNAL_ERROR`；分别保留查询、工具身份复查、上游内部故障分类，不靠文案推断 500 的具体来源。 |
| 连接拒绝、断连、局部取消、Client 预算耗尽、MCP HTTP 504 或工具 `REQUEST_TIMEOUT` | 父请求仍有效时为 502 `AGENT_FAILED`；区分传输、局部超时和取消，不重试、不回退本地 Issue。 |
| 发现失败、协议错误、未知状态与错误码组合、超大或非法结果 | 502 `AGENT_FAILED`；不误报 401/403 或 `found=false`，不继续回答。 |
| 签发组件内部故障 | 500 `INTERNAL_ERROR`，不错误归为用户凭证失效。 |
| 父请求总预算耗尽 | 504 `REQUEST_TIMEOUT`；与 MCP 自身预算耗尽分开。 |
| 父请求取消 | 沿用取消路径，不写虚构响应；持久化 Run 尽力收尾为 canceled。 |
| 收尾持久化失败或结果未知 | 沿用 `RUN_PERSISTENCE_FAILED`，不再次调用 MCP，不补做第二次收尾。 |

分类先看 API 父 Context，再看实际到期原因和已记录的传输/业务错误。调用期间凭证到期则丢弃结果，返回 401，不重新签发或重放；仅 MCP 操作预算耗尽返回 502。父请求仍有效时，MCP 局部取消不得以裸露或可解包的 `context.Canceled` 命中现有客户端取消分支，失败 Run 应为 `failed` 而非 `canceled`。不改变其他工具的取消语义。

## 6. 改动文件

以下清单以 `4f3663b` 为基线，不因清单提前创建空包。

| 文件 | 职责 |
| --- | --- |
| `internal/auth/token.go`、`identity.go`、`context.go` | 保留与传递经过验证的到期时间，维护中文注释。 |
| `internal/auth/mcp_delegation.go`（新增） | 从可信 Context 复查身份并签发有原凭证期限上限的 MCP Token。 |
| `internal/auth/mcp_token.go` | 保留 `Sign()`，新增包内绝对到期上限与实际签发期限返回，复用签名代码。 |
| `internal/config/mcp.go`、`.env.example` | 独立客户端配置入口、超时与运行说明。 |
| `internal/mcpclient/client.go`（新增） | SDK 发现、列工具、调用及会话生命周期。 |
| `internal/mcpclient/transport.go`（新增） | 固定目标、凭证注入、响应限制、取消与连接资源释放。 |
| `internal/mcpclient/issue.go`（新增） | Issue 目录/结果验证及错误转换，不做业务查库。 |
| `internal/tool/issue.go`、`executor.go` | 复用 Issue 参数/输出契约和静态定义，不改业务查询与权限矩阵。 |
| `internal/agent/mcp_tools.go`（新增）、`chain.go` | 静态分发和 MCP 装配入口，共用原调用链。 |
| `internal/agent/tool_loop_runtime.go` | 仅在必要时更新现有接口说明，不改循环策略。 |
| `cmd/server/main.go` | 凭证依赖、Client、Agent 及退出资源装配，移除 API 本地 Issue Reader。 |
| `internal/httpapi/agent.go` | 补齐必要的内部错误分类，保证两个执行入口一致。 |
| `internal/mcpserver/get_issue.go` | 仅为工具内身份复查故障补 `IDENTITY_CHECK_FAILED`，不改变入口认证错误或成功契约。 |
| 上述包的 `*_test.go`、`cmd/server/main_integration_test.go`、`cmd/server/issue_integration_test.go` | 第 12 步统一调整身份夹具、共用启动配置和真实双进程用例，保留第一阶段独立进程回归。 |
| `README.md`、本方案 | 实现后更新真实调用路径、启动要求与实施证据。 |

预计不改 `go.mod/go.sum`、Store/迁移、对话模型客户端和现有业务数据。确需超出清单或改变已确认契约时先停下报告。

## 7. 十二个实施步骤

每完成一步都停等 Owner 确认；“继续”只授权已约定的下一步，不自动推进全部步骤。不自动提交。

| 步骤 | 本步交付 | 中间检查 |
| --- | --- | --- |
| 1 | 核对相对 `4f3663b` 的变化，增加 `LoadMCPClient()`、非零目标端口和 `MCP_CALL_TIMEOUT` 校验。 | 运行已有 config/auth 测试、构建；记录待补配置测试。 |
| 2 | API 验签结果保留可信 `ExpiresAt`，失败仍返回零值。 | 构建并运行已有 auth 测试，按下方说明记录位置初始化引起的编译影响。 |
| 3 | 当前身份与 Context 传递到期时间，Recheck 不延长期限。 | 运行已有 auth/httpapi 测试，核对登录和 `/auth/me` 响应未改变。 |
| 4 | 实现内部委派：复查身份、校验角色、单次取时按绝对上限签发，返回实际 `exp`。 | 构建、vet 及已有鉴权测试；记录跨秒和临界期限用例。 |
| 5 | 实现受限 Transport：固定目标、按调用注入凭证、分层上限、终止原因记录、取消和资源释放。 | 构建、格式检查；不启动真实 MCP 或调用模型。 |
| 6 | 实现按次连接的 SDK Client，共享总预算，限制发现回退、目录页数、参数头扩展与隐式重复发送。 | 构建、vet；核对 SDK 选项及实际出站前的单次调用限制。 |
| 7 | 复用 Issue 参数和结果契约，补 Server 身份复查故障码，按 HTTP、协议和工具三层转换结果。 | 运行已有 tool/issue/mcpserver 测试，核对本地输出与拒绝语义。 |
| 8 | 以 `toolInvoker` 实现静态分发和 `NewWithMCP()`；保留 `New()`，文档链直连本地 Executor。 | 运行已有 agent 测试，核对目录顺序、工具次数和计量不变。 |
| 9 | `cmd/server` 在连库前按模型配置校验 Client；移除 API 本地 Issue Reader，管理 Client 生命周期。 | 构建和已有启动测试；记录需要补 MCP 配置的进程夹具。 |
| 10 | 对齐 HTTP 错误分类及既有 Run 收尾、重放语义，不增加存储字段。 | 运行已有 httpapi/Run 回归，核对取消与局部超时区别。 |
| 11 | 更新 README 和 `.env.example`，说明两个进程、专用凭证、调用入口及仍留在本地的工具。 | 检查说明与实际代码一致，不提前宣称测试或阶段验收通过。 |
| 12 | 集中适配已有测试，补单测、Debug 流程、出站计数、双进程与数据库验收。 | 消除并重跑所有中间失败项；普通/race、vet、构建、格式、真实环境结果逐项记录，完成后等待审查安排。 |

第 1～11 步不新增或调整单测，但仍执行已有相关测试；不能删除、放宽断言或隐藏失败。第 12 步补齐测试并修复实际发现的问题，生产代码和测试必须同阶段交付。没有专项验证前只能报告“实现中/待验收”。

**已知中间影响**：第 2 步增加字段后，`internal/auth/token_test.go:31,129` 和 `identity_test.go:158,211` 的 `TokenIdentity{...}` 位置初始化预计会导致测试包编译失败，相关 vet 也可能受阻。仍须执行并记录失败，单独验证生产构建及未受影响的包。第 12 步改为具名字段并断言真实 `exp`；保留非法凭证返回零值的断言。第 9 步后，带模型的旧进程夹具也需在第 12 步适配。这些预期影响不解释其他失败，不能计为通过。

## 8. 测试范围

### 8.1 确定性单测与 HTTP 组件测试

- 配置默认值、优先级、空密钥、API/MCP 独立性、非法地址、超时上下限、无模型及 CLI 不依赖 MCP。相同回环地址的端口 `0` 在 Server 可监听、Client 必须拒绝；有模型时配置错误须在连库前失败。
- 验签输出的到期时间确实来自签名 Claims；伪造、过期及非法 Token 不返回部分身份。
- 委派使用可控时钟：剩余 1 小时、2 分钟、恰好 1 秒、不足 1 秒、到期、缺失期限，以及复查期间跨秒或到期。核对实际签入的 `exp` 和 Client 使用的截止时间，不只断言传入的时长。
- 身份复查时禁用、移除、升降级及返回错误用户/团队；签发失败零出站。
- 两用户/两团队并发执行，Token、参数和结果不串用；同时覆盖同团队不同用户。
- 拒绝非批准目标、所有重定向、代理环境、非法 URL；拒绝时目标探针收到零带凭证请求。
- 覆盖有/无 Content-Length、分块超限、压缩响应、重复 JSON 字段、慢响应、取消和 Body 关闭。分别验证 32 KiB 业务 JSON、32 KiB 响应头、256 KiB 响应体的边界；Server 允许缓冲的响应不代表 Client 必须接受。
- 使用实际 SDK Server/Client 与回环 HTTP，验证发现、`tools/list`、`tools/call`；业务 Store 和模型可用 Fake，但不 Fake 掉整个 MCP Client 后宣称协议通过。
- 初始化/发现、列工具、调用等每个实际 HTTP 请求都验证专用 Bearer，API Token 不能替代。
- 缺失/重复工具、输入契约变化、超限目录、下一页游标、未知远端工具与恶意描述不扩大执行白名单。
- Issue 命中、未找到、未批准、查询故障、角色变化；重复/未知参数和全部现有业务结果约束。
- `isError`、协议错误、非法成功输出、结构化/文本结果不一致、内容类型不符分别拒绝。
- MCP 失败不调用本地 Issue；不调用后续回答模型，不保存错误正文或半成品工具快照。
- 在回环 HTTP 接收端按方法计数，不用 `CallTool()` 的 Go 调用次数代替网络证据。合法旧协议协商可继续；发现阶段返回 401/403、超限或非法响应后不得再发 `initialize`、`tools/list` 或 `tools/call`。
- 构造 `CodeHeaderMismatch` 后若重新列目录就改变参数头映射的服务，断言没有第二次列目录且 `tools/call` 只到达一次。首次目录含参数头扩展时 `tools/call` 为零；收到额外输入要求、断连或业务失败后不得再次调用。
- 第 5 节逐项断言，尤其区分入口 HTTP 403 和协议 403、工具内身份查询故障和一般工具失败。让首次身份读取成功、执行前复查失败，验证 `IDENTITY_CHECK_FAILED` 最终为 500，Run 无成功快照。
- 父请求取消、父请求超时、MCP 自身超时、凭证到期分别断言。用可控同步验证身份复查和协议往返共同消耗预算，局部取消不误记为 `canceled`，不靠长时间 Sleep。
- 每条错误路径的日志、格式化、JSON、API 错误和 Run 错误字段不含 Token、密钥、参数、正文及上游原始诊断。

### 8.2 可单步调试用例

新增建议命名为 `TestMCPAgentDebugFlow`，使用同一进程内的真实登录/JWT、API Handler、Agent、MCP Client/Server 和回环 HTTP；身份/Issue/持久化 Store、对话模型使用确定性 Fake。

串联：登录 -> 创建会话 -> 创建自动模式 Run -> 模型选择 Issue -> 专用 Token -> MCP 查询 -> 回答 -> 快照 -> 同键重放。

关键断言不是只看返回 200/201：必须观察远端 `tools/call` 次数、专用凭证的用户/团队/到期时间、业务结果、快照；重放时模型和 MCP 计数不变。两团队可以使用相同 Issue 编号但不同内容，明确断言不串数据。该用例适合 Debug，不代替真实数据库或独立进程验收。

### 8.3 本机真实依赖验收

- 使用 `DATABASE_TEST_URL` 指向专用测试数据库，以随机 schema 隔离并清理，不迁移开发库或使用实际账号。
- 构建并启动真实 `cmd/server` 与 `cmd/mcp-server` 两个子进程；测试使用临时回环端口，不依赖 18080/18081 未占用。
- 两进程连接同一隔离业务数据；按 3.4 注入凭证，MCP 进程不持有 API 密钥。测试环境不继承开发 `.env`、真实模型凭证或开发库连接。
- 使用固定非敏感 Issue 夹具和内容哈希批准；对话模型使用确定性 HTTP Fake，禁止真实付费模型调用。
- 验证两个执行入口确实走 MCP、跨团队隔离、当前角色和批准校验、Run 持久化与错误收尾。
- 停止 MCP 后，Issue 新请求失败且不本地回退；已有 Run 的 GET/重放仍成功，其他本地工具及认证路径仍可用。
- 本阶段的停止服务验证只证明故障隔离，不冒称已覆盖第四阶段的重连、版本矩阵、重启恢复或在途故障验收。
- 调整 `cmd/server/main_integration_test.go` 的 `startRestartServer`：已有模型的夹具提供独立 MCP 测试配置；无需 Issue 的场景不启动 MCP，验证无预先探测。无模型场景保留不配置 MCP 的覆盖。
- `cmd/server/issue_integration_test.go` 的 `TestIntegrationIssueLifecycle` 改走独立 MCP，保留原 API 重启、重放及查询故障回归。将 `issueProcessApproval` 结果传给 MCP 子进程；内容变化后旧批准应拒绝，仅重启 API 仍拒绝，更新批准并重启 MCP 后用新请求验证成功。不引入本地旁路或在线热加载。
- 保留 `cmd/mcp-server` 的 `TestMCPProcessLifecycle` 等 Server 自身测试，不用它们替代 API 到 MCP 的双进程验收。
- 关闭并回收所有子进程、监听器、会话及数据库 schema，检查无残留。

## 9. 验证命令与记录

第 12 步及整改回归使用以下命令。Go SDK 使用绝对路径，不依赖 PATH 上的 Go。

```bash
env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race ./... -count=1

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go mod verify

/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal

git diff --check
```

本机 PostgreSQL 验收：由操作者安全设置 `DATABASE_TEST_URL` 后，再运行相应进程用例及全量普通/race 回归，记录具体测试名、数据库/pgvector 版本、执行或 Skip 情况。不得把连接字符串写入命令示例、报告或失败日志。

正式报告分开列出：确定性 Fake、真实回环 HTTP/SDK、真实双进程、本机 PostgreSQL、真实对话模型。未执行和 Skip 单列；脚本自身失败与产品失败根据证据区分，不能选择性汇报。

## 10. 完成标准与后续衔接

- 第一阶段前置能力已完成并确认，本阶段 12 步交付。
- 两个 API 执行入口中的 `get_issue` 都走独立 MCP，工具输出与 Run 契约保持一致。
- 专用 Token 绑定可信用户/团队，不超过 5 分钟或原登录期限；两端权限复查可观察验证。
- MCP 故障不会触发本地 Issue 回退、泄露敏感信息或使历史查询依赖 MCP。
- 文档、Git、日志、本地时间工具及原文档问答行为完成回归。
- 新增测试、已有测试、race、静态检查及真实环境验收结果完整记录。
- 完成实现只标“已实现待审查”；总体审查按 `AGENTS.md` 八维度执行，通过后仍等待 Owner 确认，不自动提交。

第三阶段方案：[补齐 MCP 研发工具](week5-stage3-research-tools.md)。按该方案，文档检索和 Issue 通过 MCP，Git 与日志先保留本地 Agent 路径；实施前仍须以第一、第二阶段实际代码和 Owner 确认结果为准。第四阶段再系统验证故障恢复。它们不计入本阶段成果。

### 方案复核记录

2026-12-14：已对照第一阶段提交 `4f3663b`、现有 Agent/HTTP/Run 链路和本地 `github.com/modelcontextprotocol/go-sdk@v1.9.1`。SDK 核对点为 `mcp/client.go` 的 `Connect`、`CallTool`、`refreshTool` 以及 `mcp/streamable.go` 的 `checkResponse`；这是锁定版本的实现行为，不推定其他版本相同。

本轮只修改计划文档，没有升级 SDK、启动服务、修改业务代码、执行迁移或调用模型；没有运行代码测试，不把文档检查当成功能验收。

| 步骤 | 当前状态 |
| --- | --- |
| 1 | 已完成；`LoadMCPClient()`、客户端端口非零、`MCP_CALL_TIMEOUT` 默认/上限已实现，专项测试留第 12 步。 |
| 2 | 已完成；`TokenIdentity.ExpiresAt` 来自已验证 Claims，预期位置初始化测试待第 12 步适配。 |
| 3 | 已完成；`CurrentIdentity`/Context 保留到期时间，`Recheck()` 不续期。 |
| 4 | 已完成；委派组件按原登录绝对期限签发并返回实际 `exp`。 |
| 5 | 已完成；受限 Transport 固定目标、专用 Bearer、代理/重定向/压缩/大小边界与终止状态已实现。 |
| 6 | 已完成；按次 SDK 会话、共享预算、目录边界和单次 `tools/call` 保护已实现。 |
| 7 | 已完成；Issue 参数/结果契约复用、Server 身份故障码和三层结果转换已实现。 |
| 8 | 已完成；静态分发器、`NewWithMCP()` 与本地 Issue 旁路拒绝已实现。 |
| 9 | 已完成；`cmd/server` 连库前校验 MCP Client、生产 Agent 走 MCP、无本地 Issue Reader。 |
| 10 | 已完成；MCP 局部取消、凭证到期、远端内部故障与工具错误的 HTTP/Run 分类已对齐。 |
| 11 | 已完成；README 与 `.env.example` 已说明双进程、凭证、客户端超时及本地工具边界。 |
| 12 | 已完成；测试适配、MCP 单测、双进程/数据库验收、全量普通/race、vet/build、八维度审查通过。 |

### 第 1 步实施记录（2026-12-14）

- 新增 `config.LoadMCPClient()` 与 `MCPClientConfig`：
  - 复用 `MCP_ADDR`、`MCP_JWT_*` 与 API 凭证隔离；
  - Client 目标地址只接受回环数字 IP + 端口 `1～65535`，拒绝端口 `0`；
  - 新增 `MCP_CALL_TIMEOUT`，默认 `30s`，必须大于 0 且不超过 `5m`；
  - 不影响 `LoadMCP()`：独立 Server 仍允许监听端口 `0`，也不读取客户端超时。
- `.env.example` 增加 `MCP_CALL_TIMEOUT=30s` 及 Server/Client 边界说明。
- 未改 Agent、HTTP、Store、迁移或 `cmd/server`；未新增/调整单测（按方案留第 12 步）；未启动服务、未调用模型。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| Client 默认地址/超时 | `127.0.0.1:18081` / `30s`。 |
| Client `MCP_ADDR=127.0.0.1:0` | 拒绝。 |
| Server `MCP_ADDR=127.0.0.1:0` | 仍允许。 |
| `MCP_CALL_TIMEOUT=5m` | 接受。 |
| `MCP_CALL_TIMEOUT=5m1s` | 拒绝。 |
| `MCP_CALL_TIMEOUT=0s` | 拒绝。 |
| `go test ./internal/config ./internal/auth` | 通过。 |
| `go vet ./...` / `go build ./...` / `gofmt` / `git diff --check` | 通过、干净。 |

第 1 步完成后停等 Owner 确认，不自动实施第 2 步，不提交。

### 第 2 步实施记录（2026-12-14）

- `internal/auth/token.go`：
  - `TokenIdentity` 增加 `ExpiresAt time.Time`，`json:"-"`；
  - `TokenManager.Verify()` 只在完整验签成功后从已验证的 `exp` 复制 `time.Unix(exp, 0).UTC()`；
  - 非法、过期、字段缺失 Token 仍返回零值。
- 未修改 API Token 格式、1 小时有效期、登录响应或本地操作期限语义。
- 未改 `MCPTokenManager`；MCP 专用验签的到期字段留到后续需要时再处理。
- 未新增/调整测试（按方案留第 12 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| 临时探针：签发后验签 | 用户/团队正确，`ExpiresAt` 约为当前时间 + 1 小时。 |
| `go build ./...` | 通过。 |
| `go test ./internal/auth` | **失败：4 处 `TokenIdentity` 位置初始化缺少字段**。 |
| 其余包测试 | 受 auth 测试编译失败影响，本步未全量运行。 |

预期编译失败位置（第 12 步统一改为具名字段并断言真实 `exp`）：

- `internal/auth/identity_test.go:158`
- `internal/auth/identity_test.go:211`
- `internal/auth/token_test.go:31`
- `internal/auth/token_test.go:129`

这是字段扩展的已知适配项，不是产品构建失败；生产 `go build` 通过。未提交。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-14）

- `internal/auth/identity.go`：
  - `CurrentIdentity` 增加 `ExpiresAt time.Time`，`json:"-"`；
  - `Authenticate()` 把验签得到的 `TokenIdentity.ExpiresAt` 带入结果；
  - `readCurrentIdentity` 接收到期时间，仅在成功构造身份时复制；
  - `Recheck()` 使用 Context 中已验证的原到期时间，不重新验签、不延长、不补默认 1 小时。
- 零值到期时间仍被既有本地测试身份接受，但不能用于 MCP 委派；委派组件将在第 4 步拒绝缺失期限。
- 未改 `/auth/me` 响应、登录响应、Token 格式或角色判定。
- 未新增/调整测试（按方案留第 12 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| 临时探针：Authenticate | 返回原 `ExpiresAt`。 |
| 临时探针：WithIdentity + Recheck | 角色重新查询，`ExpiresAt` 保持原值。 |
| 无 Context 身份 Recheck | 返回零值与未认证错误。 |
| `go build ./...` | 通过。 |
| `go test ./internal/httpapi` | 通过。 |
| `go test ./internal/auth` | 仍因第 2 步已知的 4 处 `TokenIdentity` 位置初始化而编译失败。 |
| `go vet ./...` | 同样被 `internal/auth/identity_test.go:158` 阻塞。 |

未新增其他失败；第 12 步统一适配测试。未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-14）

- `internal/auth/mcp_token.go`：
  - 抽出唯一签名入口 `signAt`；
  - `Sign()` 保持原有相对时长 API；
  - 新增包内 `signUntil(userID, tenantID, now, limit)`，按 `min(now+5m, limit)` 签发并返回实际绝对 `exp`。
- 新增 `internal/auth/mcp_delegation.go`：
  - `MCPDelegation`、`NewMCPDelegation`、`MCPDelegatedToken`、`ErrMCPDelegation`；
  - `DelegateGetIssue(ctx)`：复查当前身份 → 检查原凭证 `ExpiresAt` → 用新身份 `Authorize(OperationGetIssue)` → 同一 `now` 签发 → 返回 Token 与实际到期时间；
  - 缺失/过期/不足 1 秒期限返回 `ErrUnauthenticated`，不签发、不出站；
  - 复查、授权、取消或签发失败不返回部分凭证。
- 未修改 HTTP、Agent、Client、Server 或存储；未新增测试（按方案留第 12 步）。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| Developer 委派 | 成功；MCP Token 可验签，用户/团队正确。 |
| 原登录期限 2 分钟 | 签发 `exp` 不超过原期限。 |
| 缺失/已过期期限 | `ErrUnauthenticated`，零 Token。 |
| Viewer | `ErrPermissionDenied`，零 Token。 |
| `go build ./...` | 通过。 |
| `go test ./internal/auth` | 仍被第 2 步已知的 `TokenIdentity` 位置初始化测试编译失败阻塞。 |

未新增其他失败；第 12 步统一适配测试。未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-14）

新增 `internal/mcpclient/transport.go`：

- `Transport`、`NewTransport(endpoint, accessToken)`、`HTTPClient()`、`RoundTrip()`、`CloseIdleConnections()`；
- 端点只接受 `http://<数字回环 IP>:<端口>/mcp`，不接受主机名、userinfo、query、fragment、转义路径或端口 0；
- 每次请求核对 scheme/host/port/path，完全匹配批准端点；
- 每次调用注入本次专用 Bearer，删除入站 `Authorization`、`Cookie`、`Idempotency-Key`、`Accept-Encoding`；
- 使用独立 `http.Transport`，`Proxy=nil`、`DisableCompression=true`；
- 拒绝 3xx、非 identity 的 `Content-Encoding`、超过 32 KiB 的响应头和超过 256 KiB 的响应体；
- 响应体超限返回错误而非截断成功；所有失败路径关闭 Body；
- 首次失败记录为该 Transport 的终止原因，后续请求不再出站；
- 零长度读取有保护；连接空闲资源可显式释放。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| 有效目标 + 注入 Bearer | 成功；入站 API Authorization/Cookie 未转发。 |
| 目标路径不匹配 | `ErrUnexpectedTarget`，不出站。 |
| 终止后再次请求 | 不再出站，返回首个终止原因。 |
| 3xx | `ErrRedirect`。 |
| gzip 响应 | `ErrCompressedResponse`。 |
| 响应体超过 256 KiB | `ErrResponseTooLarge`。 |
| 响应头超过 32 KiB | `ErrResponseTooLarge`。 |
| `go build ./...` / `gofmt` / `git diff --check` | 通过、干净。 |

未新增单测（按方案留第 12 步）；`go test ./internal/auth` 仍被第 2 步已知测试初始化失败阻塞。未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录（2026-12-14）

新增 `internal/mcpclient/client.go`：

- `Client`、`NewClient(endpoint, callTimeout)`、`CallGetIssue(ctx, token, expiresAt, arguments)`；
- 每次调用创建独立 `Transport`、SDK Client 和 ClientSession，结束后关闭；
- 共享总预算取 `min(父 Context, now+MCP_CALL_TIMEOUT, 委派 exp)`；
- `DisableStandaloneSSE=true`、`MaxRetries=-1`；
- `MultiRoundTrip.Disabled=true`，不声明 roots/sampling/elicitation 能力；
- `tools/list` 最多 32 项、拒绝非空下一页，要求 `get_issue` 只出现一次；
- 发送中间件把 `tools/call` 限制为一次，SDK 内部刷新目录或重试不能再次发送；
- Transport 遇到 401/403/429/5xx 记录终止状态，阻止发现失败后继续 initialize；
- 产物为原始 `mcp.CallToolResult`，业务 JSON 校验与错误转换留第 7 步。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| 真实 HTTP MCP Handler + SDK Client | 初始化、目录、`get_issue` 调用成功。 |
| 过期委派期限 | `ErrExpiredCredential`，不建立连接。 |
| `go build ./...` | 通过。 |
| `go vet ./internal/mcpclient` | 通过。 |
| `internal/mcpclient` 单元测试 | 尚无测试文件，按方案留第 12 步。 |
| `go vet ./...` / `go test ./internal/auth` | 仍被第 2 步已知测试初始化失败阻塞。 |

未提交。第 6 步完成后停等 Owner 确认，不自动实施第 7 步。

### 第 7 步实施记录（2026-12-14）

- `internal/tool/issue.go`：
  - 新增 `ParseIssueArguments(raw)`，复用原有 8 KiB、UTF-8、单对象、未知/重复字段和编号规则；
  - 新增 `ValidateIssueToolOutput(raw, tenantID, expectedIssueID)`，严格校验 `schema_version`、`data_source`、`found`/`issue`、字段约束和 `store.IssueContentHash`；
  - 新增 `ErrInvalidIssueOutput`；本地 `getIssue` 复用参数解析。
- `internal/mcpserver/get_issue.go`：
  - 新增 `IDENTITY_CHECK_FAILED`；
  - 在通用 `TOOL_FAILED` 前显式处理 `auth.ErrIdentityOperation`、`ErrIdentityService`、`ErrIdentityContext`，保留取消/超时/未认证/团队/角色拒绝优先级。
- `internal/mcpclient/client.go`：
  - `CallGetIssue` 改为 `(tenantID, accessToken, expiresAt, arguments) (tool.Result, error)`；
  - 发送前严格解析 Issue 参数；
  - 成功结果要求单段 TextContent，拒绝额外内容、超限、结构化/文本不一致；
  - 用可信团队和请求编号校验业务 JSON 及内容哈希；
  - 工具 `isError` 只接受单段已知错误 JSON，映射为既有 `auth`/`issue`/`tool` 分类，不转发远端 message；
  - HTTP 终止状态记录到 Transport，401/403 可映射为未认证/团队/权限拒绝。
- 未接入 Agent 或 `cmd/server`；未新增/调整测试（按方案留第 12 步）。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| 成功 `found=true` | 转为 `tool.Result`，输出可再次校验。 |
| 非法参数 | 发送前 `tool.ErrInvalidArguments`，不连接。 |
| 未批准 | `issue.ErrModelAccessNotApproved`。 |
| Viewer 角色 | `auth.ErrPermissionDenied`。 |
| Server 身份内部故障 | 返回 `IDENTITY_CHECK_FAILED`，Client 映射为内部身份错误。 |
| `go test ./internal/tool ./internal/mcpserver` | 通过。 |
| `go vet` 上述包 / `go build ./...` / `gofmt` / `git diff --check` | 通过、干净。 |
| `internal/mcpclient` 单元测试 | 尚无测试文件，留第 12 步。 |
| `go test ./internal/auth` / 全量 vet | 仍被第 2 步已知测试初始化失败阻塞。 |

未提交。第 7 步完成后停等 Owner 确认，不自动实施第 8 步。

### 第 8 步实施记录（2026-12-14）

- `internal/tool/issue.go` 新增导出的 `GetIssueDefinition()`，本地目录和 MCP 适配共用同一静态定义。
- 新增 `internal/agent/mcp_tools.go`：
  - `mcpIssueDispatcher` 实现 `toolInvoker`；
  - `Definitions()` 复制本地目录，在固定位置合入唯一 `get_issue`；
  - `Invoke()` 只精确匹配 `get_issue` 时走 MCP，其余工具交回本地 Executor；
  - 构造时拒绝本地目录残留 `get_issue`，防止生产旁路；
  - MCP 路径先 `DelegateGetIssue` 取得专用凭证，再调用 MCP Client；不做本地回退。
- `internal/agent/chain.go`：
  - 保留 `New()` 的本地具体指针入口和 typed-nil 校验；
  - 新增 `NewWithMCP(ctx, client, local, mcp, delegation)`；
  - 自动链使用 MCP 分发器，文档链继续使用本地 Executor；
  - 两个入口共用链编译逻辑，决策循环和文档逻辑未改。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/agent` | 通过（含既有 typed-nil 指令回归）。 |
| `go test ./internal/tool` | 通过。 |
| `go vet` 相关包 / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| MCP 分发端到端 | 未执行；第 12 步补测试。 |
| `go test ./internal/auth` / 全量 vet | 仍被第 2 步已知测试初始化失败阻塞。 |

未提交。第 8 步完成后停等 Owner 确认，不自动实施第 9 步。

### 第 9 步实施记录（2026-12-14）

- `cmd/server/main.go`：
  - 配置模型时，`run()` 在连接数据库前调用 `config.LoadMCPClient()`；缺失/非法配置直接失败；
  - 未配置模型时不加载 MCP 配置，也不探测 MCP；
  - 新增 `buildAgentWithMCP`：会话模型、文档检索、Git、日志工具保持本地，本地 Executor **不再装配 Issue Reader**；
  - `auth.NewMCPTokenManager` + `auth.NewMCPDelegation` + `mcpclient.NewClient`；
  - `agent.NewWithMCP` 自动链接入 MCP，文档链仍用本地 Executor；
  - MCP Client 由 Agent 内部持有；每次工具调用自行创建并关闭 Transport，没有需要外部管理的连接池，因此不返回未使用的 Client 句柄。
- 保留旧 `buildAgent` 仅供既有组件测试；生产 `run()` 不调用本地 Issue 路径。第 12 步适配进程测试夹具和 MCP 双进程环境。
- 未新增/调整测试（按方案留第 12 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./cmd/server`（无数据库） | 通过；真实进程用例按门禁 Skip。 |
| `gofmt` / `git diff --check` | 干净。 |
| 真实双进程/模型/MCP 验收 | 未执行；第 12 步补夹具与测试。 |
| `go test ./internal/auth` / 全量 vet | 仍被第 2 步已知测试初始化失败阻塞。 |

未提交。第 9 步完成后停等 Owner 确认，不自动实施第 10 步。

### 第 10 步实施记录（2026-12-14）

- `internal/mcpclient/client.go`：
  - 父 Context 仍有效时，底层 `context.Canceled` 归类为 `ErrRemoteCall`，不再伪装成客户端取消；
  - 新增 `ErrRemoteInternal`；HTTP 500 + `INTERNAL_ERROR` 映射为内部错误；
  - 401 映射未认证，403 按受限错误码映射团队/权限拒绝；
  - 凭证到期由 Client/委派返回未认证类别。
- `internal/httpapi/agent.go`：
  - 在通用取消/身份分支前补充 MCP 分类：
    - `ErrExpiredCredential` → 401 `UNAUTHENTICATED`；
    - `ErrRemoteInternal`、`ErrInvalidClientConfig`、`ErrMCPDelegation`、`ErrMCPTokenLifetime`、TokenManager/Signing/Identity 配置故障 → 500 `INTERNAL_ERROR`；
    - MCP 局部传输/协议/工具错误保持默认 `AGENT_FAILED`（502）；`ErrInvalidArguments`、`ErrToolFailed`、`ErrIssueLookupFailed` 的既有映射顺序未变；
    - 父 Context 取消/超时仍优先，Run 分别走 canceled/failed，不改持久化字段和重放读取。
- 未接入真实双进程；未新增/调整测试（按方案留第 12 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/httpapi` | 通过。 |
| `go test ./internal/agent` | 通过。 |
| `go test ./cmd/server`（无数据库） | 通过。 |
| `go vet` 相关包 / `go build ./...` / `gofmt` / `git diff --check` | 通过、干净。 |
| 临时探针：MCP 错误分类 | `ErrRemoteCall`→502、到期→401、远端内部→500、委派初始化→500、非法参数→502。 |
| 真实双进程 / 真实模型 / 全量 auth 测试 | 未执行或仍被第 2 步测试初始化失败阻塞；第 12 步处理。 |

未提交。第 10 步完成后停等 Owner 确认，不自动实施第 11 步。

### 第 11 步实施记录（2026-12-14）

- `README.md`：
  - 当前状态改为第一阶段已提交、第二阶段第 1～10 步生产代码完成、第 12 步测试未执行；
  - “MCP 配置”补充 `MCP_CALL_TIMEOUT`、Server/Client 使用方及端口 0 差异；
  - 标题改为“独立 MCP Server 与 Agent 接入”，增加 API 进程启动示例；
  - 新增“Agent 接入（第二阶段）”工具路由、Token 期限、失败不回退、Run 重放语义；
  - “未实现”移除 Agent/MCP Client，保留文档/Git/日志、Token 签发 API、会话复用、恢复、stdio/OAuth 等边界；
  - 验证状态明确只覆盖第一阶段独立 Server，不宣称第二阶段或整周验收。
- `.env.example`：
  - MCP 配置注释改为 Server 与 API Client 分别读取；
  - `MCP_CALL_TIMEOUT` 说明仍明确仅 Client 读取、Server 不读取。
- 未改生产代码，未新增/调整测试。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| README MCP 配置/双进程/工具路由 | 已覆盖；未提前宣称第 12 步通过。 |
| `.env.example` 与 README 超时说明一致 | 是。 |
| `git diff --check` | 通过。 |
| 构建/测试 | 文档步沿用第 10 步结果；第 12 步统一重跑。 |

未提交。第 11 步完成后停等 Owner 确认，不自动实施第 12 步。

### 第 12 步实施记录（2026-12-14）

- 修复 `TokenIdentity`/`CurrentIdentity` 到期字段引起的既有测试初始化适配；auth 测试恢复。
- 新增/补齐：
  - `internal/auth/mcp_delegation_test.go`：委派期限、复查角色、缺失/过期期限；
  - `internal/mcpclient/transport_test.go`：目标、凭证头、代理/重定向/压缩/大小边界；
  - `internal/mcpclient/client_test.go`：真实 HTTP MCP Handler + SDK Client 成功、过期和非法参数；
  - `cmd/server/issue_integration_test.go`：真实 API + 真实 `cmd/mcp-server` 子进程、隔离 schema、双进程 Issue 生命周期。
- `cmd/server` 进程夹具增加独立 MCP 凭证/目标；非 Issue 用例不启动 MCP，Issue 用例启动真实 MCP 子进程。
- 修正 `buildAgentWithMCP` 的端点拼接：Config 的 `MCP_ADDR` 是 host:port，Client 需要 `http://<addr>/mcp`；该问题由双进程验收发现并修复。

最终验证：

| 检查 | 结果 |
| --- | --- |
| `go test ./...`（无数据库） | 通过。 |
| `go test -race ./...`（无数据库） | 通过。 |
| `go test ./...`（隔离 PostgreSQL） | 通过。 |
| `go test -race ./...`（隔离 PostgreSQL） | 通过。 |
| `TestIntegrationIssueLifecycle`（API + MCP 双进程） | 通过。 |
| `go vet ./...` / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 真实对话模型 | 未调用；Fake 模型。 |

八维度审查报告：

[week5-stage2-agent-mcp-integration.md](../code_review/week5-stage2-agent-mcp-integration.md)

限制：未提交、未迁移开发库；MCP 会话复用/重连/恢复属于后续阶段。第 12 步完成后停等 Owner 确认，不自动提交。

### 独立审查整改记录（2026-12-14）

独立审查未通过，原自检未覆盖全部边界。此次仅修复第二阶段的 2 项 P1 和 4 项 P2：

- `internal/mcpclient`：目录在 SDK 过滤前及调用前检查，拒绝额外参数、参数头映射和分页；每次工具决策在 HTTP 出站前限制列目录和工具调用次数。响应有界读取后严格校验，非法发现不能降级，合法旧协议协商保留。
- `internal/agent`、`internal/auth`、`internal/mcpclient`：静态分发调用 `InvokeGetIssue`，参数校验、身份复查、签发及 SDK 往返共用预算，区分凭证到期与局部超时。委派值和传输对象脱敏。
- `internal/tool`：显式校验 `found` 和命中时的嵌套字段；缺失、null、大小写别名均不可补成成功结果。
- `cmd/server`：删除旧本地 Issue 装配，启动、组件测试和日志 Debug 共用 `buildAgentWithMCP`。无模型重启不再注入 MCP 配置。
- 回归新增 `TestMCPWireContract`、`TestConcurrentMCPDelegations`、`TestMCPBudgetStartsBeforeDelegation`、`TestValidateIssueToolOutput`、`TestLoadMCPClient` 等。可直接 Debug `internal/httpapi/mcp_debug_test.go` 的 `TestMCPAgentDebugFlow`，使用真实登录/JWT、SDK/回环 HTTP，模型和数据库为 Fake。

中间验证：移除旧装配后 `cmd/server` 测试编译失败；两个 Transport 夹具使用空请求或非协议正文，提前被拒绝。已将测试改为生产装配、有效 SDK 报文及交给 SDK 之前的超限失败断言，复跑通过。

整改验证：带/不带隔离 PostgreSQL 的全量普通和 race、`go vet`、`go build`、`go mod verify`、`gofmt`、`git diff --check` 通过。最后补充响应边界、Body 关闭和父取消测试后，客户端普通及连续 5 轮 race、全量 vet 和格式检查通过。无库时跳过的外部用例不计通过。

真实依赖：本机 PostgreSQL 17.12 / pgvector 0.8.7。`TestMCPProcessLifecycle`、`TestIntegrationIssueLifecycle`、`TestIntegrationQueryAfterRestart` 单独执行通过。验证仅重启 API 不改变批准，停 MCP 时新 Issue 请求失败、历史 GET/重放及本地时间工具可用，更新批准并启动 MCP 后恢复查询。进程测试 schema 残留数为 0。未调用真实对话模型，未迁移开发库，未提交；本记录不代替复审或第五周整体验收。
