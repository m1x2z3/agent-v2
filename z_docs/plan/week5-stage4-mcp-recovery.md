# 第五周第四阶段：MCP 故障与有限恢复

拟定日期：2026-12-12。修订日期：2026-12-15。代码基线：`main@81ff636`。

状态：初审四项发现已整改，第四阶段复审通过，等待 Owner 确认；未提交。最终验证和复审结论见[第四阶段审查](../code_review/week5-stage4-mcp-recovery.md)。

## 1. 阶段定位

第五周的唯一目标是让 Agent 可以通过独立 MCP Server 使用研发工具。本阶段的唯一主增量是：在前序 MCP Server、MCP Client 和研发工具链已经接通的基础上，为只读 MCP 调用增加**有界的故障识别与恢复边界**。

本阶段不承诺在途请求透明续跑，也不把“工具是只读的”当成可以无条件重放的依据。恢复只覆盖工具调用尚未发出时的连接、能力发现和 Session 建立问题；如果 `tools/call` 已经发出但结果不确定，当前调用失败，Run 沿用既有失败收尾，不能自动重新执行该工具。

### 1.1 已实现基线

| 阶段与提交 | 已实现，本阶段直接复用 |
| --- | --- |
| 第一阶段 `4f3663b` | 独立 `cmd/mcp-server`、固定 `/mcp`、无状态 Streamable HTTP/JSON、独立 Bearer 认证及 `get_issue`。 |
| 第二阶段 `709608a` | API 内部短期委派、受限 MCP Client、按次创建 Session、Agent 经 MCP 查询 Issue。 |
| 第三阶段 `2c2b029` | Server 公布文档、Issue、Git 提交和错误日志四个只读工具。Agent 自动链和文档链共用分发器，只有文档和 Issue 走 MCP。已有总预算、凭证期限、按所选工具双层校验目录、结果校验和防重复发送保护。 |
| 第三阶段修复 `81ff636` | 身份复查局部超时与外层超时已分开，双进程测试支持独立执行子用例。两项均已[复审通过](../code_review/week5-stage3-research-tools.md)。 |

基线中每次调用只准备一次。`internal/mcpclient/transport.go` 的 `fixedTransportError` 会抹去连接故障差异；`internal/mcpclient/client.go` 的 `executeSelected` 把列目录与执行放在一起。直接重试整个函数可能重复调用业务工具。本阶段只为**准备阶段**增加安全的故障分类和一次恢复机会，并验证重启边界。

### 1.2 行为增量

仅对准备阶段白名单内的连接故障，释放本次资源后固定等待 100 毫秒，最多重新准备一次。两次准备共用原 Token 和原截止时间，`CallTool` 只在循环外调用。另需补上协商后的 `tools` 能力检查，并按第 6.1 节区分远端清理失败与操作过期。

不新增重试配置、公开 API、持久化字段或 SDK 依赖。不扩展有状态 Server、SSE 或恢复会话；下文的 SDK Session 是一次客户端调用的生命周期对象，不等于服务端保存了授权会话。

### 1.3 本阶段与第五阶段的边界

本阶段只处理 MCP 的故障和恢复语义。第五阶段才负责整周联合演示、权限隔离回归、故障回归的整体收尾和阶段审查。本阶段的恢复证据不能提前当作第五周验收通过。

## 2. 目标与非目标

### 2.1 目标

- 复用已有协议协商和目录校验，补齐 `tools` 能力检查与新旧协议兼容验收。
- 在连接、发现、初始化或列目录时发生可识别的传输中断，且**尚未进入工具执行**时，允许一次重新准备。旧协议 Session 失效仅按第 4.4 节作兼容防御。
- MCP Server 重启后，后续新的 MCP 操作能够重新建立连接、重新认证、重新发现并重新校验工具目录。
- 连接断开、Server 未启动、协议不兼容、认证失败、工具调用失败和父请求取消分别归类。
- 一个外层 MCP 操作只使用一个共享截止时间；重连不延长请求、凭证或 Run 的预算。
- 保持既有 Agent、HTTP、Run、幂等重放和 GET 查询语义。
- 通过确定性 Fake、真实回环 MCP/HTTP 和必要的双进程验收证明边界。

### 2.2 非目标

- 不实现透明续跑、通用重试框架、连接池、长期 Session 缓存或跨请求事件存储。
- 不重放已经发出的 `tools/call`，即使目标工具是只读工具。
- 不在 MCP 失败时回退到 API 进程内的文档或 Issue Reader。
- 不改变工具业务查询、租户隔离、角色矩阵、外发白名单或工具参数/结果契约。
- 不增加数据库表、迁移、Run 字段、事件表、恢复队列或注册中心。
- 不实现 Token 刷新、OAuth、撤销协议、人工重试接口或后台补偿任务。
- 不因 MCP Server 重启而自动重跑已经失败、已完成或结果未知的 Run。
- 不宣称数据库重启、API 进程重启、断电恢复或任意部署拓扑已经得到验证。
- 不接入第二个 MCP 服务商、第二个协议 SDK 或任意远端地址。

## 3. 核心恢复契约

### 3.1 一次 MCP 操作的边界

恢复单位是**一次选定工具的调用**，不是整个 Agent 请求、Run 或 HTTP 往返。以 `InvokeTool` / `InvokeGetIssue` 为例：

```text
invokeSelected
  -> 从入口建立预算，选择固定工具、读取可信身份、收紧到登录期限
  -> 严格验参并绑定本次结果校验器，复查身份与权限，委派一次
  -> callSelected：以 MCP Token 到期时间进一步收紧预算
       准备循环（最多两次）
         -> 新建本次尝试独占的 Transport、SDK Client，Connect 协商
         -> 检查版本与 tools 能力，ListTools，校验原始目录和 SDK 目录
         -> 成功：移交本次 Session/Transport，退出循环
         -> 失败：释放本次资源；仅首次且符合白名单和预算时等待 100ms 再准备
                  否则直接返回失败，不进入执行阶段
       循环外
         -> 检查剩余期限，进入不可重试区，调用一次 CallTool
         -> 严格校验结果，关闭 Session、释放连接，复查期限，返回
```

已有 `CallGetIssue` 接受本次可信调用方提供的凭证和到期时间，不重新委派。它继续在验参前建立预算，和上面两个入口共用 `callSelected` 的唯一恢复边界。不要分别在入口、SDK、Agent 或 HTTP 层添加重试。

### 3.2 共享预算

一次操作只建立一次总预算。沿着现有 Context 链逐步收紧，尚未取得或不适用的期限不参与计算：

```text
min(
  父请求 Context 的截止时间,
  操作开始时间 + MCP_CALL_TIMEOUT,
  原登录凭证的到期时间（委派路径）,
  本次 MCP Token 的到期时间,
)
```

- 沿用 `invokeSelected` 在**选工具和验参之前**建立的 `budget`，以及登录期限 `login` 和委派后 `opCtx`。验参、身份复查、签发、两次准备、等待、执行、结果校验及关闭都计入同一预算。非法参数不查库、不委派、不出站。
- `callSelected` 在循环外建立 `opCtx`，每次准备只消耗剩余预算。沿用 `WithDeadlineCause` 和 `operationError` 区分凭证到期与预算耗尽。
- 父请求已经取消或到期时，不再创建 Session、不再签发新凭证、不再重连。
- 一次外层操作最多委派一次，两个准备尝试使用同一份凭证。当前操作中的 MCP Token 到期时不刷新、不续期、不重放工具调用。
- 如果原登录 Token 仍然有效，新的独立 MCP 操作可以重新签发新的短期 MCP Token；这不属于当前操作的恢复，也不改变原登录 Token 的到期时间。

`internal/config/mcp.go` 已将 `MCP_CALL_TIMEOUT` 默认值设为 `120s`，范围 `(0, 5m]`。显式配置（包括旧的 `30s`）保持有效。`internal/auth/identity.go` 的 5 秒身份查询期限是局部上限，不是重连触发器。

### 3.3 工具调用发出点

用控制流区分两个阶段，不新增持久化状态或共享标记：

- `pre_call`：仍在创建连接、协议协商、能力发现或工具目录校验，尚未发送目标 `tools/call`。
- `call_sent`：退出准备循环、通过最后一次期限检查，即将进入 SDK `CallTool`。即使 SDK 在实际出站前失败也不退回 `pre_call`。这个边界不证明服务端已经收到或执行。

把 `executeSelected` 中的 `ListTools` 和 `validateCatalogFor` 移到准备阶段。`CallTool` 和 `convertSelectedResult` 留在循环外，不能让重试函数包住整个 `executeSelected`。保留 `Transport.beforeSend` 的 `listSent`、`callSent`、`expectedTool` 和终止错误保护；它们只约束单次尝试，不能替代外层结构对跨尝试重复执行的限制。

只有 `pre_call` 阶段允许按本方案有限重建 Session。进入 `call_sent` 后，即使错误看起来像 Session 失效，也不能重新执行同一工具。没有收到完整可信响应时，只能确认调用失败、不能确认服务端执行结果；明确的业务拒绝、协议错误、完整但非法的结果仍各自分类，不能全部混为“结果未知”。

实现不能用“HTTP 返回 404 所以肯定没有执行”作为重放依据。仅凭普通 HTTP 状态或断连，不能推断服务端执行结果。

即使能够证明尚未发送，本阶段也不在 `CallTool` 后重新调用：整个外层操作的 `CallTool` 次数始终不超过 1。这个边界不承诺网络或服务端层面的 exactly-once。

## 4. 故障分类与处理

### 4.1 分类表

| 发生位置与证据 | 允许重新准备？ | 处理 |
| --- | --- | --- |
| `pre_call`：拨号明确被拒绝，或连接被重置、异常中断 | 仅首次 | 新建 Transport 与 Session，重新协商、列目录。 |
| `pre_call`：尚未收到响应头即传输断开，或读取正常响应体时底层明确报告意外中断 | 仅首次 | 区分传输层 EOF 与完整读完后 JSON 不合法；无可靠证据不重建。 |
| 旧协议 `tools/list` 的 Session 失效 | 仅满足第 4.4 节时 | 属于可选兼容路径，与其他故障共用一次机会。 |
| 普通 404、401/403、429、5xx（包括代理 502） | 否 | 原有可信错误按原分类返回，其他按上游失败。合法协议协商见第 4.3 节。 |
| 工具/参数、身份复查、委派或凭证配置失败 | 否 | 保留原分类；即使错误链含 `DeadlineExceeded` 也不据此重连。 |
| 地址/路径不符、重定向、压缩、SSE、超限、完整但非法的 JSON 或协议、能力、所选工具契约不符 | 否 | 立即失败，不绕过校验或回退本地。 |
| 父请求结束、凭证到期、预算耗尽、拨号超时、未知错误 | 否 | 依第 5.2 节分类；不刷新凭证或延长预算。 |
| `call_sent` 之后发生任何错误 | 否 | 断连且未取得可信结果时不能推断是否执行；明确业务拒绝、协议错误、非法结果仍分别处理。 |
| 仅关闭 Session 或释放资源失败 | 否 | 依第 6.1 节处理，不能重发工具或重新准备。 |

**先分类，再脱敏，最后决定是否重建。**

1. 在 `Transport.RoundTrip` 调用底层 `RoundTrip` 和 `readResponse` 读取响应体的错误出口，先以 `errors.Is/As` 结合发生位置识别连接拒绝、重置、中断及传输读取错误，再由 `fixedTransportError` 等现有出口转换为包内固定分类。不要将 `net.Error`、任意 EOF、超时或 `ErrRemoteCall` 整类标为可恢复。不得把含地址、正文、凭证的原始错误透传或挂到可解包的对外错误链上。
2. 已有拒绝状态或协议违规证据优先于后续读错误。例如收到 401、429 或 5xx 后正文中断，也不能因读到 `io.ErrUnexpectedEOF` 而重建。完整读完后空正文、JSON 解码失败、响应超限均不是网络中断。
3. 复用每个 Transport 的 `terminalFailure` 保留首个终止原因。SDK 回退被拦截、后续清理失败不能改写它。操作仍有效时，准备层在 `classifyClientError` 将故障统一映射为外部错误之前读取安全分类；不要从最终 HTTP 502 或 SDK 文本反推可重试性。

“一次有界的重新建立尝试”指首次准备加一次重建，总计最多 2 次。连接、发现和列工具共用这个计数，不能每个环节各重试一次；一个准备尝试内可包含 SDK 协商必需的多个 HTTP 往返，不将其误记为一次 HTTP 请求。

- 重建前释放旧 Session 和本次失败响应，使用支持 Context 取消的固定 100 毫秒等待，不忙等，不新增指数退避框架。
- 清理后若剩余预算不超过 100 毫秒且尚未到期，不等待也不重建，保留本次故障。等待中监听 `opCtx.Done()`；等待结束、出站前、交付前复查实际期限。第二次准备失败按第二次的具体原因返回，例如第一次断连、第二次成员被移除应为 403。
- 响应 JSON 的语法/契约校验失败、压缩/SSE 等非预期响应、TLS/目标限制错误不能借重连绕过；`MCP_ADDR` 仍是数字回环 IP，不增加 DNS 或备用地址恢复。
- 认证/授权、业务拒绝、协议/Schema 不兼容、429/5xx、操作预算或凭证到期均不在重建白名单内；不遵从远端 `Retry-After` 延长预算。
- 不新增环境变量或允许模型/调用方传重试次数。每次重建均重新发现、检查 `tools` 能力及目标工具契约，不沿用上一次目录或权限结论。

### 4.2 能力发现失败

现有 `Transport.checkDiscovery` 检查发现响应并控制旧协议回退，但仅有 `capabilities` 对象不代表支持工具。每次准备执行同一套检查：

1. 让 SDK 完成正式协商。`Connect` 成功后，在 `ListTools` 之前检查 `session.InitializeResult()`、协商版本和 `Capabilities.Tools`；新旧协议均须声明 `tools`。缺失时零 `tools/list`、零 `tools/call`，不重建。
2. 保留 `Transport.checkResponse` 对 SDK 过滤前原始目录的检查，以及 `ListTools` 返回后的 `validateCatalogFor`。上限 32 项、不分页；所选工具必须唯一且 Schema 兼容，未选中工具不进入模型目录，不把第四阶段变成要求远端恰好列出四项。
3. 第二次准备不能沿用第一次的能力、目录或权限结论。只要第二次缺少所选工具、变更其 Schema 或不再具备 `tools` 能力，就停止，不进入执行阶段。

### 4.3 基本版本兼容与隐式重试

本地锁定的 `github.com/modelcontextprotocol/go-sdk v1.9.1` 源码列出 `2026-07-28`、`2025-11-25`、`2025-06-18`、`2025-03-26`、`2024-11-05`。这是 SDK 的能力集合，不等于本项目已经验证了所有版本和传输组合。

本阶段冻结以下最小验收矩阵，不新增协议版本环境变量，也不宣称支持旧 HTTP+SSE：

| 场景 | 预期 |
| --- | --- |
| 同版本 SDK 默认 Server/Client | 验证 `2026-07-28` 的发现路径和四个只读工具。 |
| 受控 Server 仅公布 `2025-11-25` | 验证 SDK 的旧代际 initialize 协商和 JSON 工具调用；文档/Issue 必测，业务契约不降级。 |
| 无共同版本或非法协商结果 | 失败关闭，目标 `tools/call` 为 0；不自动换 SDK、工具契约或本地路径。 |
| 版本合法但不具备 tools 能力，或选中工具 Schema 不兼容 | 协议/目录失败，不重建，不调用。 |

其他 SDK 支持版本沿用 SDK 判定，不额外承诺项目级兼容，报告逐项列实际结果。MCP 协议版本、Server 实现版本与业务结果版本分别处理：不按 Server 的 `Implementation.Version` 字符串猜测兼容，Issue/Git/日志继续验证既有 v1，文档继续验证现有 `SearchOutput`，不新增工具版本注册表。

SDK 装配明确保留：`DisableStandaloneSSE=true`、`MaxRetries=-1`、`MultiRoundTrip.Disabled=true`；不设置 OAuth 自动授权、KeepAlive、订阅、sampling、elicitation 或 roots 回调。`MaxRetries=0` 并不表示禁用，不让其 SSE 重连机制代替本阶段的应用层准备重建。

使用 SDK 正式协商路径，不手写 JSON-RPC；但须防止发现阶段的错误在协商回退中丢失。锁定 SDK 的 `Connect` 可能在 discovery 失败后进入 initialize：

- 合法的旧协议探测拒绝允许 SDK 按协议回退；这不是工具重试，也不消耗新的应用层尝试次数。
- 本次 Transport 已观察到 401/403、超限、不受信目标等终止错误时，用本次调用私有的错误状态阻断后续出站并保留原分类，不能在 SDK 回退后“转为成功”。
- 准备阶段的网络中断终止本次准备，交给唯一的重建边界决定是否再试；不能在 SDK、HTTP Transport 和外层各套一层重试。
- 保留 `Transport.beforeSend` 对重复 `tools/list` 和 `tools/call` 的拦截。锁定 SDK 的 `CallTool` 遇到 `CodeHeaderMismatch` 可能尝试刷新目录并重发，单靠 `MaxRetries=-1` 不能替代这层保护。复用 `TestMCPWireContract/refresh` 验证实际出站序列。
- 不给 MCP POST 附加 `Idempotency-Key`/`X-Idempotency-Key`，不增加通用 HTTP 重试装饰器；用实际 `tools/call` 到达计数验证没有隐式重复。

### 4.4 Session 失效与 404

- **生产必交付是无状态调用的有限重连，不是有状态 Session 恢复。** 保留旧协议协商、普通 404 不重建和调用后不重放的必测项；不为获得 `ErrSessionMissing` 增加状态存储或放宽响应检查。
- 锁定 SDK 在存在已建立的 Session ID 时才可能将 404 识别为 `ErrSessionMissing`，且可解析的 JSON-RPC 错误可能优先返回。当前 Transport 还会先拒绝非 JSON 或非法信封，故不能假定该哨兵一定能到达 Client。
- 可选兼容分支须同时满足：旧协议初始化已取得非空 Session ID、处于 `tools/list` 准备阶段、原有校验通过且 SDK 错误链可用 `errors.Is(err, mcp.ErrSessionMissing)` 可靠识别。若在现有保护下不可达，记录验证结果并直接失败，不写不可达兜底，不把该分支列为已验证能力。
- 普通 404、路由不存在、新协议未知方法的 404 都不是 Session 失效。旧协议 discovery 探测回退按 4.3 处理，普通失败不触发重建。
- 满足上述条件且仍有重建机会时，关闭旧 Session，用原 MCP Bearer 重新准备，不沿用旧 Session ID。
- 不把旧 Session ID 写入 Run、日志或错误响应。
- `tools/call` 后收到 404/Session missing 仍不重放；保留可识别的 Session/HTTP 分类，不能将旧 Session 换成新 Session 后自动再次调用业务工具。
- 重建失败后返回最终失败，不进入无限循环。

### 4.5 Server 重启

Server 重启验收分为两个事实：

1. **在途操作**：若在准备阶段中断，可以按上述规则尝试一次重建，失败则终止；若已进入 `call_sent`，当前操作明确失败且不重放。两者都不能称为在途工具透明续跑。
2. **后续新操作**：Server 恢复监听后，新的 API/Agent 请求创建新 Session，完成新的认证、发现、目录校验和工具调用，能够成功。

旧 Run 的 GET、终态读取和幂等重放仍只读数据库快照，不重新访问 MCP。重启恢复只适用于后续新操作，不改变历史 Run 的结果。

## 5. Agent、HTTP 与 Run 行为

### 5.1 Agent

- 自动模式及 `documents` 模式的文档检索、自动模式的 Issue 查询继续使用固定 MCP Client。Client 对四个已确认只读工具采用同一恢复规则，但生产 Agent 路由仍只有文档/Issue 走远端。
- Git、错误日志和本地时间继续沿用第三阶段明确的本地路径，不因恢复阶段把所有工具统一迁移。
- MCP Client 最终只能返回已严格校验的业务结果或稳定错误；恢复过程中的 Session、Token、协议元数据不进入模型 Prompt。
- 失败不会触发本地 Reader 旁路，也不会追加一次模型调用来“解释”远端失败。

### 5.2 HTTP

沿用现有稳定错误映射，不新增公开恢复接口：

- MCP 连接、发现、协议、响应和调用结果不确定统一属于 Agent 的上游失败类别，映射为既有 `502 AGENT_FAILED`。
- 先检查 API 父 Context：父请求超时仍为 `504 REQUEST_TIMEOUT`，父请求取消沿用取消路径。父 Context 有效时，本次凭证到期为 `401 UNAUTHENTICATED`，MCP 自身预算耗尽为 `502 AGENT_FAILED`；不能只看下层 `context.Canceled/DeadlineExceeded` 就将其误归为父请求结束。
- 父请求取消不写虚构 HTTP 响应，沿用当前取消语义。
- MCP 认证失败、当前身份失效和权限拒绝保留既有分类；已知且经验证的认证错误不能为了重连被变成 502，未知 HTTP 错误正文也不能擅自当作可信业务码。
- 工具明确返回的业务错误仍沿用第三阶段分类：外发未批准为 403，Issue/身份/Git/日志内部故障为 500，文档检索故障为 502；这些错误不进入恢复循环。特别保留 `81ff636` 的回归：委派或执行前身份复查自身超时是 `auth.ErrIdentityOperation`，执行前经 MCP `IDENTITY_CHECK_FAILED` 还原，两者均为 `500 INTERNAL_ERROR`，不执行实际业务查询。
- 不把工具调用结果未知写成工具成功、未找到或本地数据库故障。

### 5.3 Run

- 新 Run 的首次执行如果在 MCP 过程中失败，仍按已有 `FailRun`/`canceled` 逻辑收尾。
- `FinishRun` 结果未知时，不因 MCP 恢复阶段再次执行 Agent 或 MCP；保持 `RUN_PERSISTENCE_FAILED` 边界。
- `running` 的幂等重放仍返回 `RUN_IN_PROGRESS`，不尝试接管旧执行。
- 终态 Run 的 GET 和同键同请求重放只读取持久化快照，MCP Server 是否在线都不影响读取。首次 MCP 上游失败可返回 502；同键重放按 `serveRunReplay` 返回 HTTP 200、`created=false` 和原有失败终态，不重复首次的 HTTP 502。
- 不为恢复新增 Run 状态、重试次数、Session ID、Token 或协议版本字段。

## 6. 资源、日志和敏感信息

### 6.1 资源释放

每次准备都使用独占的 Transport 和 SDK Client，不复用前一次的 `terminal`、`listSent`、`callSent` 或授权状态。失败时，在等待前关闭已取得的 Session、响应体、空闲连接并结束本次任务；`Connect` 没有返回 Session 时仍释放自己持有的资源。成功时由循环外的调用方负责关闭。不在循环内累积 `defer`，不引入跨调用连接池或后台恢复任务。

当前 `callSelected` 在 `session.Close()` 单独报错时会丢弃已校验结果并返回 `ErrRemoteCall`。本阶段明确调整为以下顺序：

1. 关闭和取消通知仍受 `opCtx` 限制；操作结束后禁止出站 DELETE、重连或通过无界后台 Context 延长调用。完成本地清理后再做最终期限检查；操作或凭证已过期时不交付结果。
2. 操作仍有效且已有准备、执行或校验错误时，保留主错误。重建判断只依据准备阶段主错误，不依据清理错误。
3. 操作仍有效、业务结果已完整校验且本地资源已释放时，仅远端清理失败不丢弃结果，不重试。用已有安全诊断渠道记录固定分类，不输出 SDK 原始错误，不为此新增公开字段。确有资源未释放须作为实现缺陷报告。

### 6.2 日志

日志最多记录：

- 固定工具名或固定操作名。
- 稳定故障分类，例如 `mcp_discovery_failed`、`mcp_session_recreated`、`mcp_call_result_unknown`。
- 请求关联 ID、Run ID（如当前既有日志允许）和耗时。
- 重建是否发生及固定次数。

日志和错误响应不得包含：

- API/MCP Token、Authorization、密钥、Session ID。
- Question、Query、Issue 正文、文档正文、提交内容、日志查询条件或工具参数。
- MCP 原始 JSON-RPC 请求/响应、协议错误详情、Schema 全文、上游响应体。
- 本地仓库路径、数据库 DSN、白名单内容或 Embedding 诊断。

恢复阶段、尝试次数和“结果未知”细分类只保留在本次调用的内部类型或安全日志里。Run 继续保存既有稳定 `ErrorCode/ErrorStage/ErrorOp`，不将新恢复状态塞入字段或保存上游内容。判别错误保留必要的 `errors.Is/As` 能力，不能直接格式化可能包含 Session ID/响应体的 SDK 错误。

## 7. 预计改动文件

生产改动优先限定在 `internal/mcpclient` 的两个现有文件，按实际需要拆分私有函数，不预建新包。测试文件仅在第 10 步调整。

| 文件/目录 | 责任 |
| --- | --- |
| `internal/mcpclient/transport.go` | 在脱敏前辨别传输故障；保留首个安全分类、目标与响应限制、协议回退和重复发送保护。 |
| `internal/mcpclient/client.go` | 在 `callSelected` 拆分准备与执行；增加协商后能力检查、共用预算的一次重建、循环外调用及关闭错误处理。 |
| `internal/mcpclient/transport_test.go`、`protocol_test.go`、`client_test.go` | 复用真实回环 SDK 的协议夹具，验证传输分类、实际请求序列和跨尝试限制；必要时将恢复专项用例放在同包 `recovery_test.go`。 |
| `cmd/server/issue_integration_test.go`、`mcp_research_integration_test.go` | 复用进程管理、代理计数和脚本化模型；测试侧支持同址启动、就绪检查和受控中断。恢复流程可单列在 `cmd/server/mcp_recovery_integration_test.go`。 |
| `internal/httpapi/mcp_debug_test.go` 及既有 Run 测试 | 先复跑已有分类、取消和重放断言，仅在覆盖不足时补测。 |
| `README.md`、本方案 | 第 9 步记录已实现的使用边界，第 10 步据实填写验证结果，不回写前序历史结论。 |

预计不改：

- `internal/agent/mcp_tools.go`、`internal/httpapi/agent.go`、`internal/httpapi/runs.go`、`internal/auth/`、`internal/config/`、`internal/mcpserver/` 和两个服务启动入口。先以现有行为做回归，若确需调整生产边界，先报告差异并等 Owner 确认。
- Store 迁移、业务表、Run 表结构和 SQL。
- MCP 工具业务参数、Reader、权限矩阵、外发批准和结果 JSON。
- API 路由、公开 Token 兑换接口和用户请求契约。
- `go.mod/go.sum`，除非前序实际代码证明固定 SDK 版本缺少本阶段必须的能力；如需变更先报告确认。

## 8. 分步实施

本阶段拟拆 10 步。每完成一步停等 Owner 确认；“继续”只授权下一步，不自动推进剩余步骤，不自动提交。所有新增和调整单元测试统一留到最后一步。

| 步骤 | 本步交付 | 中间检查 |
| --- | --- | --- |
| 1 | 只读核对 `81ff636` 之后的实际差异、三个 Client 入口、SDK v1.9.1 和错误链，冻结第 3～6 节契约。 | 运行既有 MCP/config/auth 测试和构建；发现计划缺口或边界变化先报告。 |
| 2 | 在 Transport 脱敏前区分允许重建的传输故障与不可重试失败，保留首个终止原因。本步仍不重连。 | 复跑 `TestReadResponseLimitsAndClosure`、`TestMCPWireContract`，核对状态码、脱敏和 SDK 回退限制。 |
| 3 | 拆分准备与执行：新建 Transport、Connect、ListTools、目录检查归准备，`CallTool` 与结果校验在外。明确每次尝试的释放责任，暂保持一次准备。 | 复跑 `TestMCPSelectedWireCatalog`、`TestClientCallGetIssue`、`TestConcurrentMCPDelegations`，正常调用序列不变。 |
| 4 | 补齐新旧协议协商后的版本和 `tools` 能力检查，保持所选工具双层目录校验、旧协议回退及普通 404 拒绝。 | 复跑 `TestMCPWireContract`、`TestSelectedCatalogBeforeAndAfterSDK`，记录第 4.4 节条件是否可达。 |
| 5 | 在 `callSelected` 引入唯一的准备循环：最多两次、固定可取消等待 100 毫秒、共享原凭证和预算。 | 复跑 `TestMCPBudgetStartsBeforeDelegation`、`TestMCPParentCancellation`、`TestMCPDelegationIdentityDeadline`；禁止重新委派。 |
| 6 | 完善 `call_sent` 后结果未知、明确拒绝及非法响应的区别；保留 SDK 刷新目录和重复发送拦截。 | 复跑 `TestMCPWireContract/refresh`、`TestRemoteErrorForUsesSelectedTool`，检查所有执行出口均不能回到准备循环。 |
| 7 | 核对取消传播、失败尝试即时释放、最终期限与远端关闭错误优先级，按第 6.1 节处理。 | 复跑 `TestMCPCredentialLifetime`、`TestMCPRequestCancellationAndDeadlineReachTool` 和响应体关闭测试。 |
| 8 | 以回归为主，核对 Agent、HTTP、Run 的稳定分类、失败收尾、同键重放和本地工具路由。 | 复跑 `TestMCPAgentDebugFlow`、`TestMCPExecutorIdentityDeadline`、现有 Run 测试；无需为本步强制改生产代码。 |
| 9 | 更新 README 与本方案实施记录，写清已落地的恢复范围、触发条件及在途不重放。 | 未验收的场景仍标待验证，不把恢复描述成长期 Session 或透明续跑。 |
| 10 | 集中补齐第 9 节单测、回环故障探针、同址双进程重启及 Debug 流程，执行第 11 节验证。 | 记录实际次数、失败、Skip、外部依赖与八维度审查材料，标记已实现待审查，停等。 |

步骤 1～9 不新增或调整测试，逐步登记待补用例，运行受影响的已有测试及必要的编译、格式和静态检查；不得删除、放宽断言或无条件 Skip。第 10 步生产代码和测试一起收尾，未完成第 10 步只能称为实现中。

## 9. 测试与验收范围

### 9.1 确定性测试与回环故障矩阵

对单次选定工具的操作分别计准备次数、实际收到的协议方法和业务执行次数。以下默认预算充足、使用新协议；旧协议的合法协商往返另计，不增加应用层准备次数。

| 故障注入 | 准备次数 | `tools/call` 到达次数 | 必须断言 |
| --- | ---: | ---: | --- |
| 首次拨号被拒绝或发现中断，第二次正常 | 2 | 1 | 仅委派一次，恢复后只执行一次业务查询。 |
| 第一次 `tools/list` 响应传输中断，第二次正常 | 2 | 1 | 重新发现、重新列目录，各两次；第二次目录独立校验。 |
| 连续两次连接被拒绝，或第一次发现中断、第二次列目录中断 | 2 | 0 | 最终失败，不出现第三次准备。连接拒绝用拨号侧证据，不能靠服务端计数推断。 |
| 首次传输中断，第二次所选工具缺失、Schema 改变或缺少 `tools` 能力 | 2 | 0 | 不用旧目录；缺能力时第二次连 `tools/list` 也不发。 |
| 首次为普通 404、401/403、429、5xx、完整但非法的 JSON、超限或协议不兼容 | 1 | 0 | 不重建，已知认证错误保留分类；补充错误状态后正文断开的反例。 |
| 等待前剩余预算不足，或等待期间父请求取消、凭证到期 | 1 | 0 | 没有第二次出站，不续期；用虚拟时间或同步信号验证等待和截止时间。 |
| 服务端已收到调用后断开、返回 404/5xx、业务拒绝、非法结果或 `CodeHeaderMismatch` | 1 | 1 | 不重新列目录、不重发；另测第二次准备成功后调用断开，仍只有一次调用。 |
| 结果已校验，仅远端关闭失败 | 1 | 1 | 有效期内保留结果；关闭期间若已到期则拒绝交付，均不重试。 |

- 使用真实回环连接验证拒绝、重置和读取中断。另用确定性测试区分底层传输 EOF 与完整读取后解码 EOF；断言 `ErrRemoteCall` 本身不构成重建依据。
- 覆盖 `InvokeTool` 四工具、`InvokeGetIssue` 和持有凭证的 `CallGetIssue`，证明三个入口走同一恢复边界。只在测试内比较同次凭证是否一致，不输出 Token；同时核对委派侧复查次数，避免仅凭相同 JWT 推断没有再次签发。
- 协议不兼容、工具缺失/重复、Schema 变化和目录超限不触发重建。
- `tools/call` 已发出后，连接断开、404、5xx、非法 JSON、结果超限和 Text/Structured 不一致均不再次调用工具。
- Server 返回明确业务错误不重试。
- 父 Context 取消/到期不重连，不签发第二个 Token，不再建立 Session。
- 当前 MCP Token 到期不刷新；新外层操作可在原登录 Token 有效时获得新的委派 Token。
- 两个用户、两个团队、并发调用之间不共享 Session、Token、结果或重连次数。
- SDK 自动重连、多轮输入和默认重试不会隐藏业务调用次数。
- discovery 的 401/403、超限与非预期响应不会经 SDK initialize 回退被覆盖或继续出站；合法旧协议协商拒绝仍可回退，确认两类情况没有混淆。
- 默认新协议和受控旧协议矩阵分别验证；旧协议有状态 Session 失效只按第 4.4 节记录可达证据，不能以模拟哨兵冒充真实 SDK 验收。
- 两次准备之间移除成员或降级角色，Server 用同一 Token 重新查当前身份。移除成员应在认证时拒绝；角色不足可在工具执行前拒绝。均须证明拒绝后业务查询为零，不把 `tools/call` 到达误算作已执行查询。
- 所有成功/失败/取消分支都释放 Session、Body 和任务；一个调用的清理不干扰另一用户，超时后的清理不超出原预算。
- 所有错误不包含 Token、Session ID、参数、正文、原始 JSON-RPC 或内部路径。

### 9.2 Agent/Run 回归

- 文档模式和自动模式选中 MCP 工具时，连接失败返回既有 Agent 失败语义，不回退本地 Reader。
- 新 Run 的 MCP 失败会按现有状态写入 failed/canceled；`FinishRun` 结果未知不触发第二次 Agent。
- `running` 重放返回 `RUN_IN_PROGRESS`，终态 GET/重放零模型、零 MCP 调用。
- Server 停止时新的 MCP 调用失败，但历史终态查询和本地工具不受影响。
- 工具调用结果未知不会进入成功回答、引用快照或 `ToolCalls` 成功记录。

### 9.3 真实回环与双进程验收

使用确定性 HTTP Fake 对话模型/Embedding、专用本机 PostgreSQL/pgvector 和非敏感夹具。分开保留三类证据：

| 场景 | 测试方式 | 能证明什么 |
| --- | --- | --- |
| 代理返回 502 | 保留第三阶段 `TestMCPResearchDebugFlow`。`observeResearchMCP` 的 `ErrorHandler` 在上游停止时主动写出 502。 | 两次独立 Agent 请求仍只增加两次代理请求，原 `previous.requests+2` 断言不变。证明遇到 HTTP 502 不重建，不能证明拨号被拒绝。 |
| 直接连接拒绝与同址重启 | API 直连固定的临时数字回环地址，中间不放会改写错误的 HTTP 代理。 | 无监听时真实连接失败，恢复监听后原 API 和 Client 能再次调用。两次准备的精确次数另由第 9.1 节的拨号侧测试证明。 |
| 实际协议序列和在途中断 | 独立使用回环观察器或受控 SDK Server 计数；旧协议从 SDK 解码的方法名计数，不假定存在 `Mcp-Method` 头。 | 验证重新发现、列目录、工具到达和业务执行次数。历史 GET/重放前后连发现请求也不增加。 |

同址重启与在途故障流程：

1. 复用随机 schema 和现有进程管理。`startMCPTestProcess` 目前每次选取新端口，测试侧抽出按指定地址启动的部分，保留原随机地址入口。启动一次 API 和 MCP，先建立有效测试身份，以认证发现请求确认 MCP 就绪；TCP 监听或 API `/health` 不作为完整就绪证据。就绪探测与业务计数分开。
2. 先完成文档和 Issue 查询并保存成功 Run。正常停止 MCP，确认旧进程退出后，在没有监听的窗口创建新 Run，验证本次失败、无文档/Issue 本地回退、无追加回答。不要用固定 100 毫秒内启动完整进程作为成功条件。
3. 在**相同地址和端口**重新启动 MCP，API 进程、地址配置和 Client 实例保持不变。就绪后使用新幂等键创建新 Run 并成功调用；相同请求使用旧键只能重放原终态。重启后成功是新操作，不是原失败操作续跑。
4. 另设受控中断用例：在导入完成后只阻塞本次检索的 Embedding Fake，确认业务工具已进入执行后中断测试子进程并等待退出。区分正常 `SIGTERM` 优雅停机与预期的异常中断；仅该用例接受预定退出原因，不能吞掉意外崩溃、超时或 race 报告。验证当前 Run 失败、无重复执行或回答。另在回环层模拟执行完成但响应未交付即断开，断言不重放。
5. 分别在停服期间及重启后查询并重放成功、失败 Run，断言原终态不变。用可观察的独立计数场景验证对话模型、Embedding、发现、列目录和工具调用均零增量；不能以已停止的子进程没有日志推断 API 没有出站。
6. 记录实际用例、服务版本或构建提交、PostgreSQL/pgvector 版本、Fake 类型及各项结果；不得据此宣称真实模型质量。

同步采用 channel/可控屏障和有限就绪轮询，不用长时间 Sleep 猜测“工具已经收到”。探针只记录固定方法名、计数及受控同步信号，不记录认证头、参数和正文。清理并等待子进程退出、关闭监听器和 Session、删除随机 schema；清理失败单列，不触碰开发库或读取真实 `.env`。

没有 `DATABASE_TEST_URL` 时，数据库/双进程验收明确 Skip 或未执行；不能把确定性 Client 测试当成生产文档检索通过。真实 Ollama、真实对话模型和真实线上数据源仍单独标注，不纳入本阶段默认验收。

### 9.4 可单步调试流程

第 10 步在 `cmd/server` 前序进程测试旁新增 `TestMCPRecoveryDebugFlow`，复用真实双进程和隔离数据库夹具，模型/Embedding 为 HTTP Fake；没有测试数据库时明确 Skip，不声称无需数据库的纯单测。串联：

```text
登录
  -> 创建会话/Run
  -> 首次 MCP 请求成功
  -> 停止 MCP Server
  -> 新请求失败且无本地回退
  -> 重启 MCP Server
  -> 新请求成功
  -> 查询终态/幂等重放零新 MCP 调用
```

同址重启和中断子用例须能分别单跑，不依赖其他子用例遗留的进程、数据和计数。按公共步骤和实际执行分支分别断言，不能写死完整测试的总调用次数。

`internal/mcpclient` 的 `TestMCPRecoveryBeforeCall` 和 `TestMCPNoRetryAfterCall` 无数据库时也可单步运行。使用真实回环 SDK/HTTP 加受控工具 Fake，分别演示准备阶段有限恢复和发出工具后失败不重放；只证明 Client 边界。

## 10. 阶段完成标准

- 能力发现、协议版本、工具目录、连接、认证、调用、结果校验和父请求取消均有明确分类。旧协议兼容及普通 404 反例必测，有状态 Session 恢复不作为生产交付。
- 每次操作最多一次委派、两次准备、一次 `CallTool`；仅首次准备遇到白名单故障才允许等待 100 毫秒重建，原 Token 和预算不变。调用后任何错误都不重放。
- MCP Server 重启后，后续新的 MCP 操作可以重新认证、发现并调用；在途操作失败边界保持明确。
- Agent 不因 MCP 故障回退到本地文档或 Issue Reader。
- Run 的失败收尾、持久化未知、幂等重放和 GET 语义未改变。
- 没有新增业务表、Run 字段、公开接口、任意出站地址或通用恢复框架。
- 普通测试、race、vet、build、格式检查、回环 MCP/HTTP 和必要的双进程结果真实记录；Fake、Skip、未执行和真实依赖分开报告。
- 完成实现后只能标记“已实现待审查”；按 `AGENTS.md` 八维度审查，通过后仍等待 Owner 确认，不自动提交。

## 11. 验证命令与记录

以下命令属于第 10 步实际验证计划：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0 \
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=20m

env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0 \
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=25m

env -u GOROOT GOTOOLCHAIN=local \
  "$GO" vet -mod=readonly ./...

env -u GOROOT GOTOOLCHAIN=local \
  "$GO" build -mod=readonly ./...

env -u GOROOT GOTOOLCHAIN=local \
  "$GO" mod verify

/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

操作者另行安全设置专用本机 `DATABASE_TEST_URL` 后，执行真实双进程/隔离数据库验收；不得把 DSN 写入命令、日志或报告，也不从开发 `.env` 自动补齐：

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=1 DOCUMENT_IMPORT_REAL_TEST=0 \
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0 \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1 -timeout=20m

env -u GOROOT -u DOCUMENT_QUALITY_REVIEW \
  GOTOOLCHAIN=local PGVECTOR_TEST=1 DOCUMENT_IMPORT_REAL_TEST=0 \
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0 \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race ./... -count=1 -timeout=25m
```

第 10 步新增测试落盘后，再分别定向执行。先核对 `-list` 输出与实际名称；以 `-v` 中的 `RUN` 和结果确认目标及子用例确实执行，零匹配或 Skip 不计通过。以下后两条双进程命令要求已安全设置隔离库：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
env -u GOROOT GOTOOLCHAIN=local "$GO" test -mod=readonly \
  ./internal/mcpclient ./cmd/server -list '^TestMCP(RecoveryBeforeCall|NoRetryAfterCall|RecoveryDebugFlow|ResearchDebugFlow)$'

env -u GOROOT -u DATABASE_TEST_URL GOTOOLCHAIN=local "$GO" test -mod=readonly -race \
  ./internal/mcpclient ./internal/mcpserver ./internal/httpapi \
  -run '^TestMCP(Recovery.*|InvokeToolRecovery|ConcurrentRecovery|LegacyDocuments|NoRetryAfterCall|WireContract|SelectedWireCatalog|BudgetStartsBeforeDelegation|DelegationIdentityDeadline|ExecutorIdentityDeadline)$' \
  -count=1 -v -timeout=3m

env -u GOROOT -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local PGVECTOR_TEST=1 \
  DOCUMENT_IMPORT_REAL_TEST=0 DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^TestMCP(ResearchDebugFlow|RecoveryDebugFlow)$' -count=1 -v -timeout=5m

# 单独执行 restart，再将子用例名称替换为 interrupt。
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW GOTOOLCHAIN=local PGVECTOR_TEST=1 \
  DOCUMENT_IMPORT_REAL_TEST=0 DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^TestMCPRecoveryDebugFlow$/^restart$' -count=1 -v -timeout=3m
```

报告必须分开列出：

- 确定性 Fake。
- 真实回环 MCP SDK/HTTP。
- API + MCP Server 双进程。
- 本机 PostgreSQL/pgvector。
- 真实 Git。
- 真实 Embedding。
- 真实对话模型。

未执行或 Skip 单列，探针自身失败与产品失败根据证据区分。

阶段审查另按 `AGENTS.md` 逐项覆盖代码规范、逻辑正确性、异常处理、性能、并发、安全、可维护性和可测试性；每项写结论、证据和处置，不以本方案代替实际 diff 审查。报告同时列当前/剩余阶段、实际文件与行为变化、验证结果、必须修改的问题和已知限制，审查后停等。

## 12. 方案索引与状态

- 第一阶段：[最小 MCP Server](week5-stage1-mcp-server.md)。
- 第二阶段：[Agent 接入 MCP](week5-stage2-agent-mcp-integration.md)。
- 第三阶段：[补齐 MCP 研发工具](week5-stage3-research-tools.md)。
- 本阶段：[MCP 故障与有限恢复](week5-stage4-mcp-recovery.md)。
- 第五阶段：[整周验收](week5-stage5-acceptance.md)，方案已落盘，待 Owner 确认、未实施。

| 步骤 | 状态 |
| --- | --- |
| 1 | 已完成；基线核对通过，三入口与恢复缺口已确认。 |
| 2 | 已完成；Transport 在脱敏前保留有限可重建故障，拒绝标记优先。 |
| 3 | 已完成；准备阶段（Transport/Connect/ListTools/目录校验）与 CallTool 执行阶段已拆分，仍只准备一次。 |
| 4 | 已完成；Connect 后、ListTools 前校验协商版本和 `tools` 能力，缺失时零目录/零调用。 |
| 5 | 已完成；唯一准备循环最多两次、100ms 可取消等待，共用 Token/预算，CallTool 仍在循环外。 |
| 6 | 已完成；`call_sent` 后结果未知、明确拒绝、非法响应分离，SDK 刷新/重发拦截保持不可重试。 |
| 7 | 已完成；准备失败即时释放，最终期限优先，远端关闭失败不丢弃已校验结果。 |
| 8 | 已完成；Agent/HTTP/Run 稳定分类、失败收尾、重放和本地路由回归通过，无需生产改动。 |
| 9 | 已完成；README 已写明准备阶段有限重建、在途不重放、Server 重启和预算边界。 |
| 10 | 初审退回后补齐故障矩阵、API + MCP 同址重启与在途中断；本机隔离库下两个分支合跑和单跑均通过。 |

修订依据：`81ff636` 下的 `internal/mcpclient/{client,transport}.go`、`internal/config/mcp.go`、`internal/auth/identity.go`、`internal/agent/mcp_tools.go`、`internal/httpapi/{agent,runs}.go`、`cmd/server` 现有双进程测试，以及本地锁定 SDK v1.9.1 的 `mcp/client.go`、`mcp/streamable.go`。前序定向测试只说明已有能力，不作为第四阶段恢复验收证据。

### 第 2 步实施记录（2026-12-15）

- `internal/mcpclient/transport.go`：
  - 新增包级 `ErrTransientTransport`；
  - `classifyTransportError` 只将连接拒绝、连接重置、管道关闭、意外 EOF 等明确中断归为可重建，不把超时、DNS、TLS、协议或目标错误误归；
  - `readResponse` 的读错误先经过该分类，再脱敏；
  - 401/403/429/5xx 等终止状态优先于后续读错误，不因正文中断变成可重建故障；
  - 重定向、压缩、超限等非预期响应仍保留原固定分类；
  - `recordTerminalStatus` 统一保留首个终止状态，`fail` 继续保留首个终止原因。
- 未新增准备循环；第 3～5 步才拆分准备/执行和重建。
- 新增 `TestTransientTransportClassification`。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 终止状态优先/读中断组合 | 代码路径已实现；第 10 步补故障探针。 |

未提交。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-15）

- `internal/mcpclient/client.go`：
  - 新增 `preparedCall`，独占本次尝试的 SDK Session 和 Transport；
  - `prepareSelected` 只做 Transport 创建、SDK Connect、`ListTools` 和目录校验，不发送目标 `tools/call`；
  - 准备失败时立即关闭 Session 并释放 Transport；
  - `callSelected` 在准备成功后只调用一次 `CallTool`，结果转换和关闭都在准备阶段之外；
  - 关闭错误、Context 到期、调用错误和结果校验错误的优先级保持原语义；
  - 本步仍没有准备循环，总准备次数仍为 1。
- 未加入 capabilities 检查或重试；第 4～5 步处理。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 已有调用序列/错误分类测试 | 通过；第 10 步补重建与出站计数故障探针。 |

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-15）

- `internal/mcpclient/client.go`：
  - `prepareSelected` 在 `Connect` 成功后、`ListTools` 前调用 `validateNegotiatedSession`；
  - 要求 `InitializeResult` 非空、`Capabilities.Tools` 非空、协议版本非空且属于 SDK 支持集合；
  - 缺少 `tools` 能力返回 `ErrToolCatalog`，版本缺失/不支持返回 `ErrInvalidRemoteResult`；
  - 失败时关闭 Session/Transport，不发送 `tools/list` 或 `tools/call`；
  - 保留后续双层目录校验和旧协议回退的既有 Transport 保护。
- 未加入准备循环；第 5～7 步处理。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过（真实 MCP Handler 默认协商路径）。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 无共同版本/无 tools 能力的故障探针 | 第 10 步补。 |

未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-15）

- `internal/mcpclient/client.go`：
  - 新增 `prepareError` 保留内部“是否允许重建”分类；
  - 新增 `prepareWithRecovery`：最多 2 次准备，首次仅对 `ErrTransientTransport` 且父 Context 有效、剩余预算超过 100ms 时等待后重试；
  - 使用 `time.NewTimer` + `opCtx.Done()`，不使用忙等或指数退避；
  - 两个准备尝试共用原 MCP Token 和 `opCtx`，不重新委派、不刷新凭证；
  - `CallTool`、结果校验和关闭继续在准备循环外，调用次数最多 1；
  - 第二次失败返回第二次的具体稳定错误，不返回第一次错误。
- `prepareSelected` 的 Connect/ListTools 失败包装为 `prepareError`；目录/能力/协议失败保持不可重建。
- 未新增测试（第 10 步补首次断连、两次失败、等待取消、CallTool 不重放）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 重建与 `tools/call` 计数 | 第 10 步故障探针。 |

未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录（2026-12-15）

- `internal/mcpclient/client.go`：
  - 新增 `ErrCallOutcomeUnknown`；`CallTool` 已进入发送阶段但无可信响应时使用该分类；
  - 新增 `classifyAfterCallError`：保留认证/权限/状态/协议/非法结果分类，传输中断和 Session missing 归为结果未知；
  - 明确的 HTTP 终止状态不会因正文不完整变成结果未知；
  - `CallTool` 后没有重新进入 `prepareWithRecovery`，也没有第二次 `CallTool`。
- `internal/mcpclient/transport.go`：
  - 重复 `tools/list`/`tools/call` 被拦截时记录 `ErrCallAlreadySent` 为首个终止原因；
  - SDK 刷新目录或重发被拦截仍返回 `ErrRemoteCall`，不报告成功或结果未知。
- 已有 `TestMCPWireContract/refresh` 通过；确认实际出站仍为 `discover,list,call`，没有第二次工具调用。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 执行后断连/结果未知的专项探针 | 第 10 步补。 |

未提交。第 6 步完成后停等 Owner 确认，不自动实施第 7 步。

### 第 7 步实施记录（2026-12-15）

- `internal/mcpclient/client.go`：
  - `preparedCall.close` 负责 Session 关闭和 Transport 空闲连接释放；准备阶段失败路径已逐个关闭；
  - `prepareWithRecovery` 的 100ms 等待监听 `opCtx.Done()`，取消/到期不继续第二次出站；
  - `callSelected` 在 CallTool、结果转换和关闭后再次检查 `operationError`，期限优先于业务结果；
  - 调整关闭错误优先级：如果操作仍有效、`CallTool` 和结果校验均成功，仅远端 `session.Close()` 失败不再丢弃已校验结果；不重试、不重放，也不输出 SDK 原始关闭错误；
  - 主错误（准备/执行/结果校验）仍优先于清理错误。
- 未新增/调整测试；第 10 步补清理失败和取消专项探针。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 远端关闭失败/到期组合 | 代码路径已调整；第 10 步专项验证。 |

未提交。第 7 步完成后停等 Owner 确认，不自动实施第 8 步。

### 第 8 步实施记录（2026-12-15）

本步仅回归，无生产代码改动。

实际执行：

| 用例 | 结果 |
| --- | --- |
| `TestMCPAgentDebugFlow`（team-a/team-b/recheck-failure） | 通过。 |
| `TestMCPDelegationIdentityDeadline` | 通过。 |
| `TestClassifyAgentFailurePreservesStageOnCancel` | 通过。 |
| Run 路由、重放成功/运行中/失败/持久化错误 | 通过。 |
| 幂等键校验、重放读取取消/期限 | 通过。 |
| `go test ./internal/agent` | 通过。 |
| `go test ./cmd/server`（无数据库） | 通过。 |

未发现恢复准备循环改变 Agent 阶段、HTTP 稳定错误、Run 收尾或本地工具路由；不需要在本步修改生产代码。

未提交。第 8 步完成后停等 Owner 确认，不自动实施第 9 步。

### 第 9 步实施记录（2026-12-15）

- `README.md`：
  - 当前状态补充第四阶段第 1～8 步生产代码完成、第 9 步文档完成、第 10 步专项测试未执行；
  - 新增“故障与有限恢复（第四阶段进行中）”：
    - 恢复只覆盖准备阶段；
    - 首次明确传输中断后最多等待 100ms 重建一次；
    - 共用 Token 和截止时间；
    - `tools/call` 后不重放；
    - 列出不恢复的状态/协议/权限/预算失败；
    - 说明同址 Server 重启只恢复后续新请求，历史 Run 仍只读快照；
  - 更新验证状态，明确第 10 步恢复探针/重启/Debug 流程尚未验收。
- 未改生产代码，未新增/调整测试。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| README 与当前第 1～8 步代码边界一致 | 是。 |
| 未把恢复写成透明续跑/长期 Session | 是。 |
| `git diff --check` | 通过。 |
| 构建/测试 | 沿用第 8 步；第 10 步统一重跑。 |

未提交。第 9 步完成后停等 Owner 确认，不自动实施第 10 步。

### 第 10 步首次自检记录（2026-12-15，初审未通过）

- 新增 `internal/mcpclient/recovery_test.go`：
  - `TestMCPRecoveryBeforeCall`：首次准备断连后，第二次准备成功并只执行一次业务查询；
  - `TestMCPNoRetryAfterCall`：`tools/call` 到达一次后断连，返回 `ErrCallOutcomeUnknown`，工具到达次数保持 1。
- `cmd/mcp-server/main_integration_test.go` 新增 `TestMCPProcessRestartAtSameAddress`：真实 MCP Server 同址停止、重启后新 Session 完成认证和四工具发现。
- 修复/验证全量并行时的进程就绪偶发超时：单测和串行全量通过；最终采用 `-p 1` 串行验收，记录并区分测试资源竞争与产品失败。
- 未新增完整 API+MCP `TestMCPRecoveryDebugFlow`，也未构造无 `tools` 能力/无共同版本的受控 Server 反例；列为已知验证缺口。
- 未调用真实对话模型或真实 Ollama；未提交。

首次自检记录（不作为复审结论）：

| 检查 | 结果 |
| --- | --- |
| `go test -p 1 ./...`（无数据库） | 通过。 |
| `go test -race -p 1 ./...`（无数据库） | 通过。 |
| `go test -p 1 ./...`（隔离 PostgreSQL） | 通过。 |
| `go test -race -p 1 ./...`（隔离 PostgreSQL） | 通过。 |
| `go vet ./...` / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| `TestMCPRecoveryBeforeCall` / `TestMCPNoRetryAfterCall` | 通过。 |
| `TestMCPProcessRestartAtSameAddress` | 通过。 |

### 第 10 步整改（2026-12-15）

- 初审独立回环探针 16 项中 7 项失败，另发现第 9 节关键验收缺失。整改沿用原方案第 3、4、6、9 节，不扩展生产接口和依赖。
- `preparedCall.discover` 仅准备一次；`prepareWithRecovery` 在清理前固定主故障、清理后复查期限。DELETE 不污染主错误。`classifyAfterCallError` 区分传输中断、协议拒绝和非法结果。
- `recovery_test.go` 和 `recovery_wire_test.go` 覆盖三个入口、四工具、重建前后权限变化、跨团队并发、版本、能力、目录、计数、等待、期限、远端关闭和执行后丢失响应。
- `cmd/server/mcp_recovery_integration_test.go` 复用进程夹具。直连分支验证同址重启前后的文档和 Issue Run；中断分支在 Embedding 屏障处终止 MCP 并核实退出信号。观察代理只用于后者，不能作为直连拒绝证据。
- 详细验证结果及限制见[复审记录](../code_review/week5-stage4-mcp-recovery.md)。未提交，不进入第五阶段。
