# 第五周第三阶段：补齐 MCP 研发工具

拟定日期：2026-12-12。修订日期：2026-12-14。

状态：独立审查发现 2 个 P1、5 个 P2；已整改，待复审，未提交。见[审查与整改记录](../code_review/week5-stage3-research-tools.md)。

## 1. 阶段定位

第五周的唯一目标是让 Agent 可以通过独立 MCP Server 使用研发工具。本阶段的唯一主增量是：在第二阶段已接通 `get_issue` 的基础上，补齐文档、Git 提交和错误日志三个 MCP 工具，使独立 Server 形成四个只读研发工具，并让 Agent 至少通过 MCP 使用文档和 Issue。

本阶段不把所有现有 Agent 工具都迁到 MCP。自动模式和 `documents` 固定问答链中的文档检索，以及自动模式中的 Issue 查询走 MCP；本地时间、Git 提交和错误日志暂保留在 API 进程内的本地工具路径。独立 MCP Server 仍然暴露 Git 提交和错误日志，供受控 MCP 客户端使用，也为本阶段提供四工具协议验收面。

### 1.1 前置条件

| 基线 | 已交付能力 | 第三阶段需要衔接的限制 |
| --- | --- | --- |
| 第一阶段 `4f3663b` | 独立无状态 `/mcp`、专用 JWT 验签、Bearer 认证、`get_issue` 和受控协议响应。 | 验签检查 `exp` 但不返回到期时间；HTTP 读取、执行、写响应共用 30 秒期限。 |
| 第二阶段 `709608a` | API 内部委派、受控 MCP Client、自动模式经 MCP 调用 `get_issue`。 | 委派、两处目录校验和结果转换只适配 Issue；文档链仍用本地 Executor。 |

前两阶段均已提交。按[第二阶段记录](week5-stage2-agent-mcp-integration.md)，独立审查发现的 6 项问题已整改并执行回归，仍待复审；提交不代表复审通过。本次方案核对不替代复审。

第 1 步先核对前序审查结论、Owner 确认情况及相对上述提交的实际差异。前置条件未确认或发现方案外的契约变化时，先报告并停等，不能直接进入生产代码实施。第四周的业务 Reader、角色矩阵、模型外发白名单和数据边界保持不变。

### 1.2 已核实的现有能力

| 工具 | 当前 Reader/执行边界 | 本阶段拟议路径 |
| --- | --- | --- |
| `search_project_docs` | `document.Searcher.SearchForModel`，按团队和文档版本白名单检索，返回完整来源片段。 | MCP Server 暴露；Agent 自动模式和 `documents` 模式改走 MCP。 |
| `get_issue` | `issue.Reader.LookupApprovedIssue`，按团队查询并按 Issue 内容哈希批准。 | 延续第二阶段已接通的 MCP 路径，保持业务契约不变。 |
| `list_recent_commits` | `gitrepo.Reader.ListRecentCommits`，按登记仓库、目录身份、`main` 第一父链和提交白名单检查。 | MCP Server 暴露；Agent 本阶段仍走本地路径。 |
| `search_error_logs` | `errorlog.Reader.Search`，按团队、筛选条件、日志内容哈希和白名单检查。 | MCP Server 暴露；Agent 本阶段仍走本地路径。 |

业务工具已存在于 `internal/tool`，其中 `Executor` 会在每次调用前复查身份并执行角色授权。MCP 适配层只能调用这个边界，不能直接调用 Store、Git 客户端或 Reader 绕过复查。

## 2. 目标与非目标

### 2.1 目标

- 独立 MCP Server 的 `tools/list` 固定公布四个工具：
  - `search_project_docs`
  - `get_issue`
  - `list_recent_commits`
  - `search_error_logs`
- 四个工具都通过现有 `tool.Executor` 执行，复用参数校验、租户隔离、角色权限、数据源限制、外发白名单、超时和输出上限。
- Agent 自动模式通过 MCP 使用 `search_project_docs` 和 `get_issue`，`documents` 模式通过同一 MCP 文档工具检索。
- MCP Client 对远端工具目录采用明确白名单，不因为 Server 返回 Git/日志工具就自动扩大 Agent 的可用工具集合。
- 文档、Issue、Git、日志的业务结果继续使用第四周已经验证的 JSON 契约。
- 各工具的失败分类、敏感信息保护、Run 收尾和重放语义保持不变。
- 增加一个统一但有限的 MCP 工具适配层，避免为每个工具复制一套协议、认证和错误转换代码。

### 2.2 非目标

- 不增加新业务表、迁移、字段、索引或数据源。
- 不修改文档、Issue、Git、日志的业务查询规则、角色矩阵或外发白名单结构。
- 不接入线上文档平台、真实 Issue 平台、线上 Git 托管或线上日志平台。
- 不把 MCP 工具目录做成动态注册中心，不接受任意远端工具描述、URL、路径或资源。
- 不把 `get_current_time` 暴露为 MCP 工具；它继续是 API 内部的本地工具。
- 不要求 Agent 本阶段通过 MCP 调用 Git 提交或错误日志。
- 本阶段不开展版本兼容、断连、重新连接和重启后新请求恢复的专项交付，留到第四阶段；透明重试和在途请求续跑不属于本周承诺。
- 不实现 OAuth、`stdio`、旧版 HTTP+SSE、公网监听或任意内网出站。
- 不改变 `documents` 固定链的结构化回答、引用校验和拒答规则；本阶段只把其检索传输改为 MCP，并补上远端证据进入 Agent 前的验证。

## 3. MCP 工具目录契约

### 3.1 固定目录

Server 的静态目录只有以下四项。协议验收检查名称集合及各项契约，不依赖 SDK 的列举顺序；Agent Prompt 仍使用本地可信定义和既有稳定顺序：

| 名称 | 参数 | 结果 |
| --- | --- | --- |
| `search_project_docs` | `{"query":"Eino"}` | `tool.SearchOutput`，含完整片段来源、距离和 `truncated`。 |
| `get_issue` | `{"issue_id":"ISSUE-001"}` | Issue v1，含 `schema_version/data_source/found/issue`。 |
| `list_recent_commits` | `{"repository_id":"app-api","limit":5}` | 提交摘要 v1，只含仓库、分支和允许外发的提交字段。 |
| `search_error_logs` | 必填时间范围及既有可选筛选 | 日志摘要 v1，只含日志编号、时间、服务、类别、消息和内容哈希。 |

MCP `tools/list` 使用真正的 JSON Schema，不把面向 Prompt 的文字 `ArgumentsSchema` 当机器契约。Schema 必须与本地参数解码规则一致：

- `search_project_docs`：只允许必填字符串 `query`。
- `get_issue`：只允许必填字符串 `issue_id`。
- `list_recent_commits`：必填字符串 `repository_id`，可选整数 `limit`，范围 1～20。
- `search_error_logs`：必填字符串 `start_time`、`end_time`，可选字符串 `service`、`error_type`、`keyword` 和整数 `limit`，limit 范围 1～20。

所有 Schema 都拒绝额外字段；Schema 只描述形状，不替代 Server 执行时的严格参数校验。参数的 UTF-8、NUL、长度、时间精度、limit、重复字段和显式 `null` 规则仍以 `internal/tool` 和 `internal/store` 的实际校验为准。

### 3.2 目录与 Agent 的关系

- Server 必须完整公布四个工具，不能根据当前数据库是否有文档、仓库或日志而动态隐藏工具。
- Client 只执行预期的四个工具名；未识别的远端工具忽略，不加入 Agent Prompt。
- 本阶段 Agent 只把 `search_project_docs`、`get_issue` 交给 MCP Client。
- API 本地 Executor 不再装配文档 Searcher 和 Issue Reader，避免同一个生产请求同时保留本地旁路。
- API 本地 Executor 继续装配本地时间、Git Reader 和 ErrorLog Reader。
- 自动模式最终仍有五个工具：时间/Git/日志走本地，文档/Issue 走 MCP，不出现重复名称。不能为了实现白名单而从 Agent 中删除原有 Git/日志工具。
- `documents` 链和自动模式共用同一个受控 MCP 文档工具；文档模式不保留本地生产旁路，也不把本地和远端结果拼成一次检索。`compileDocumentChain` 已有私有 `toolInvoker` 接口，实施时复用该分发边界，不改固定分析、检索、无候选拒答、回答和引用校验顺序。

## 4. 适配层与调用链

### 4.1 Server 侧

MCP Server 的四个工具都使用同一条受控路径：

```text
Streamable HTTP 请求
  -> MCP Bearer 验证
  -> 当前用户/团队/成员查询
  -> 检查已验证的 ExpiresAt，收紧本次请求期限，写入 CurrentIdentity
  -> SDK tools/call
  -> 固定工具名白名单
  -> tool.Executor.Invoke
  -> Executor 再次 Recheck 当前身份和角色
  -> 对应 Reader 检查团队资源及模型外发批准
  -> tool.Result.Output
  -> 协议响应缓冲、脱敏，交付前复查期限与取消状态
  -> MCP 成功结果或稳定错误结果
```

协议适配层不接受 `tenant_id`、`user_id`、角色、仓库路径、数据库 DSN、白名单、Embedding 配置或日志来源等工具参数。团队只来自 MCP Token 验签后的当前身份，资源边界由对应 Reader 决定。

沿用 `NewHandler`、低层 `AddTool` 和原始 `Arguments`，共享固定工具的执行、结果转换和错误处理，不建立动态注册中心。`Executor.Definitions()` 还包含时间工具，不能直接全量注册。第 6～8 步完成三项适配，第 9 步在生产入口装配真实依赖后统一注册四项；此前只公布已有 Issue，不挂空实现。缺少必需依赖在监听前失败；没有批准数据不等于依赖缺失。

### 4.2 Agent 侧

API 请求进入 Agent 后：

```text
API 登录 Token
  -> API 身份认证与当前成员检查
  -> Agent 分析/决策
  -> search_project_docs 或 get_issue
  -> MCP Client 选择固定工具，建立单次预算并严格验参
  -> 复查当前身份，按所选操作授权，为本次调用签发 MCP Token
  -> Streamable HTTP 到固定 MCP Server
  -> tools/list 原始页及 SDK 解码后两次核验同一工具
  -> tools/call
  -> 按工具严格解析结果，关闭本次 Session，复查期限
  -> 原 Agent 决策/回答
  -> 原 /agent 或 Run 收尾
```

- `internal/agent/chain.go` 的 `NewWithMCP` 从 `newAgent(ctx, client, dispatcher, local)` 改为 `newAgent(ctx, client, dispatcher, dispatcher)`。只改变生产装配，不改变 `New` 的本地组件用法；固定链仍只调用文档工具，不增加模型选工具步骤。
- 将 `mcpIssueDispatcher` 及其构造函数改为 `mcpToolDispatcher` 和 `newMCPToolDispatcher`。构造时拒绝本地残留文档或 Issue 定义。`Definitions` 从本地可信定义合成独立副本，稳定顺序为时间、文档、Issue、Git、日志；不再依赖本地文档定义的位置插入 Issue。
- `Invoke` 只将文档与 Issue 路由到 MCP。时间、Git、错误日志继续由本地 Executor 执行，未知名称仍拒绝，远端失败不切换执行路径。
- Client 为四个固定工具维护各自的操作映射：文档对应 `OperationSearchDocuments`，Issue 对应 `OperationGetIssue`，Git 对应 `OperationListRecentCommits`，日志对应 `OperationSearchErrorLogs`。不能让所有远端工具沿用 Issue 的授权，也不能把角色放进工具参数。
- `search_project_docs` 的输出必须仍能被 `decodeDocumentEvidence` 消费，不能在 MCP 适配中改变来源坐标或裁剪语义。
- `get_issue` 的输出必须保持现有 `issueToolOutput`，未找到继续是 `found=false`，未批准不能变成空结果。
- MCP 远端错误不作为成功工具结果交给模型，不能由 Agent 自动改走本地 Reader。
- Run 只保存现有工具名、参数和业务结果；不保存 MCP Token、端点、协议版本、Session ID 或上游诊断。

### 4.3 Client 目录核验

第二阶段的 `validateCatalog` 和 `validIssueSchema` 固定检查 `get_issue`。本阶段按本次调用选中的工具核验，而不是要求每页都包含 Issue：

- `internal/mcpclient/transport.go` 的 `checkResponse` 在 SDK 过滤前检查原始 `tools/list` 页，防止过滤后掩盖重名或非法 Schema。
- `internal/mcpclient/client.go` 在 `session.ListTools` 返回后、`session.CallTool` 前再次检查。两处复用同一规则，所选工具与实际发送的名称必须一致。选择只保存在本次调用及其 Transport 内，不在共享 Client 上写入当前工具、身份或凭证。

1. 沿用第二阶段上限：`tools/list` 最多 32 项、一个有界页面；非空下一页游标拒绝。
2. 本次要调用的工具必须存在且恰好出现一次，不要求每次调用都依赖其余三个工具的可用性；四工具完整公布由 Server 注册检查和阶段验收保证。
3. 选中工具的输入 Schema 字段、必填项、类型、`limit` 范围和禁止额外字段必须符合第 3.1 节。保留对 `x-mcp-header` 等改变传输方式或参数语义的扩展的拒绝。
4. `list_recent_commits` 和 `search_error_logs` 也有固定契约，受控 Client 可以调用；生产 Agent 对它们仍走本地，不因远端目录自动切换。其远端定义缺失或不兼容不应阻断文档/Issue 的已选调用。
5. 未知远端工具忽略，不进入 Agent Prompt；选中工具缺失、重复或不兼容时才拒绝本次调用，不缓存错误目录。
6. 不把远端 Description、annotations、instructions、resource link 或任意文本追加进模型 Prompt。
7. 保留 `beforeSend` 的发送次数约束：每次调用最多发送一次 `tools/list` 和一次 `tools/call`。仅沿用第二阶段允许的协议协商，不将目录或工具失败当作重新发现、重连或重发的理由。

Client 在发起连接前复用对应 `internal/tool` 参数规则，包括 8 KiB 原始参数上限、重复/未知字段和显式 `null` 检查，不先宽松解码后丢失证据。Server 必须独立再次校验，不能信任客户端。固定参数/结果校验就地放在现有工具文件，SDK 线路转换留在 `internal/mcpclient`。

### 4.4 逐工具委派与预算

第二阶段生产入口是 `InvokeGetIssue`，由它调用 `DelegateGetIssue`；`CallGetIssue` 仅供已取得本次凭证的组件使用。本阶段沿用前者的“先验参、再委派”顺序，非法参数不触发委派查库、签发或出站。后者继续独立验参、校验期限并复用同一套传输和结果检查，不能用它替代生产委派。

扩展 `DelegateGetIssue` 的内部实现，由 Client 固定分支选择以下 `auth.Operation`。委派组件只接受这四项操作，从 Context 取可信身份并重新授权；不接收调用者提供的用户/团队或任意权限字符串。映射放在 MCP 调用侧，不能让 `auth` 反向依赖 `tool`。

| 工具 | 既有操作 | 既有允许角色 |
| --- | --- | --- |
| 文档 | `OperationSearchDocuments` | Developer、Maintainer、Admin |
| Issue | `OperationGetIssue` | Developer、Maintainer、Admin |
| Git | `OperationListRecentCommits` | Developer、Maintainer、Admin |
| 日志 | `OperationSearchErrorLogs` | Maintainer、Admin |

Viewer 全部拒绝；Developer 不得因能查询 Issue 而获得日志权限。Server 仍在每个 HTTP 请求认证，并由 Executor 在执行前复查身份和操作权限。Token 不增加角色或工具字段，最长 5 分钟且不超过原登录 Token 到期时间的规则不变。

| 边界 | 本阶段约定 |
| --- | --- |
| Client 单次调用 | `MCP_CALL_TIMEOUT` 默认从 `30s` 改为 `120s`，仍为 `(0, 5m]`，四工具共用。显式配置优先，包括旧的 `30s`；更新 `.env.example` 并提示人工检查旧配置。 |
| Server HTTP 读取 | `ReadHeaderTimeout` 不变；从 Handler 入口起，请求体读取最多 `30s`，包括未认证请求。保留 256 KiB 请求体上限，不将慢读防护放宽到 5 分钟。 |
| Server 执行及写响应 | 从 Handler 入口开始总计最多 `5m`，包含认证、执行和写响应。认证后只收紧到父请求期限、入口上限、已验签 `exp` 三者中的最早值，不在认证后重新计时。 |
| 业务局部预算 | 保持 `AGENT_REQUEST_TIMEOUT=15m`、文档检索默认 `90s`（已包含 Embedding）、Embedding 默认 `60s` 和现有数据库、Git、日志预算；局部预算不能延长外层期限。 |

具体落实：

1. `MCPTokenManager.Verify` 在现有验证成功后，把同一份已验证的 `exp` 转为 `TokenIdentity.ExpiresAt`。复用 `IdentityService.Authenticate/Recheck` 向 `CurrentIdentity` 的传递，不重新解析原始 JWT，不改变签发规则。`BearerAuth` 在身份查询返回后拒绝缺失或已过期的期限，禁止进入 SDK。
2. 拆开 `withTimeout` 目前共用的读、写和执行期限。认证前即建立有界 Context 和连接读写期限；认证后同步收紧执行 Context、`requestContextKey` 保存的 HTTP 生命周期和连接写期限，读取期限只可缩短。`requestLifetime` 在现有新旧协议路径均继承收紧后的期限和取消信号，不丢失 SDK 值或显式取消。
3. 工具执行前、执行后及 `withSafeProtocolResponse` 写出缓冲结果前检查取消和到期。到期不得交付业务成功结果；连接已取消或写期限已过时不强求再写错误。API 依靠本次凭证的绝对到期时间独立分类，不能依赖 Server 一定能写出 401。
4. Client 从分发入口开始计时，覆盖验参、委派、连接/发现、列工具、调用、结果校验及 Session 关闭。保留 `WithDeadlineCause` 对原登录和委派凭证到期的区分，各次往返不重置预算，交付前再次检查。失败也须释放本次资源，不续期、不重试。

### 4.5 进程装配与批准配置

- MCP Server 新增实际 Embedding 客户端和 Git 可执行文件依赖，复用现有配置/Reader 构造。Git 可执行文件缺失或配置非法时在监听前失败；启动不执行模型推理或扫描仓库，Embedding 离线在调用文档工具时报告。
- 文档和 Issue 的生产模型外发批准以 MCP Server 进程配置为准；API 进程的同名批准配置不能代替远端批准，也不能作为本地回退依据。
- Git/日志在 API 本地路径和 MCP Server 路径分别由各自 Reader 检查批准；两个进程配置一致与否由部署者明确管理，不传输白名单，也不合并权限。
- MCP 进程需要访问同一受控数据库和已登记的本地仓库目录；目录身份校验继续执行。多个团队可各自绑定多个仓库、每仓库只属于一个团队，绑定关系仍来自数据库，不能退回启动时固定单租户/单仓库配置。
- 地址、密钥、超时、Embedding 和外发批准等运行配置继续来自环境变量。MCP 进程不要求 API 登录密钥或对话模型密钥，不新增公开 Token/工具调试接口。
- API 移除生产文档 Searcher，但不能顺手删除 `DocumentSearchTimeout` 的读取：当前 HTTP 持久化预算仍复用它。CLI/组件的本地检索能力保留，只有生产 API Agent 改路由。

## 5. 四个工具的业务边界

### 5.1 文档检索

- 只调用 `Searcher.SearchForModel`，不调用本地非外发 `Search`。
- 参数仍只接受 `query`，经既有 `NormalizeSearchQuery` 校验；生产 Agent 提供模型生成的查询，受控 MCP 验收客户端也必须走同一校验。
- 没有当前团队批准版本时返回文档外发拒绝，不做 Embedding 或 SQL 回退。
- 团队、当前生效版本、Embedding 身份兼容和版本白名单继续在 SQL 排序及 Top-K 之前过滤，不能先取跨范围候选再在 MCP 层丢弃。
- 结果最多三个片段，保留完整正文和来源定位；现有 32 KiB 编码上限继续有效。
- `truncated=true` 只表示按完整 Chunk 尾部裁剪，不能让模型引用被裁掉的片段。
- MCP Client 必须在远端结果进入自动模式或 `decodeDocumentEvidence` 前校验：32 KiB、合法 UTF-8、单个 JSON object，拒绝未知/重复字段、缺失必需字段和错误类型；`documents` 是非 `null` 数组且最多 3 项，`truncated` 是明确的布尔值。复用 `tool.SearchOutput`，不为文档另加 `schema_version`。
- 每项来源符合既有数据契约：文档 ID 格式合法、版本 ID 为 64 位小写十六进制、sequence 为 1～512；正文非空且不超过 4 KiB，字节范围位于 1 MiB 内并与正文 UTF-8 字节数相符；行号从 1 开始且范围有效。标题路径最多 6 层，无标题的既有 `null`/空数组表示均可接受，不能误伤 text 文档。
- `distance` 必须是有限数值，不能添加未经定义的相似度阈值；来源三元组不得重复。保留原顺序和坐标，不重排、不修补、不重新裁剪；`truncated=true` 不可伴随空证据。存在 TextContent 和 StructuredContent 时必须语义一致。
- 这一步只证明传输结果的结构、大小和内部一致性，不重新查库、不重新计算 Embedding，也不凭 Client 推断团队授权、文档版本批准或坐标真实性；这些事实仍由 MCP Server 的 Reader/Store 负责。
- 错误不得包含 query、正文、版本白名单或 Embedding 诊断。

### 5.2 Issue

- 延续作为前置交付的第二阶段 `get_issue` 路径，不复制查询和哈希逻辑。
- `Developer`、`Maintainer`、`Admin` 仍可查询；`Viewer` 拒绝。
- 当前团队内未找到以及只在其他团队存在的同号 Issue，均成功返回 `found=false`；未批准和数据库故障与这种结果严格区分。
- 只有已批准的内容才进入 MCP 成功结果和后续模型。

### 5.3 Git 提交

- 只调用 `Reader.ListRecentCommits`，不暴露预览方法、不允许模型读取源码或 diff。
- `repository_id` 只作为查库键；路径和目录身份来自数据库可信记录，分支固定为 `main`，不接受调用者传路径或分支。
- 固定 `main` 第一父链；默认 5、最多 20。
- 结果只包含完整提交 ID、标题和提交时间，以及仓库 ID 和固定分支标识。
- 当前团队、启用状态、目录身份和逐提交模型外发批准仍由 Reader 检查。
- 未知/停用/跨团队仓库统一不可用，不在 MCP 错误中泄露存在性。

### 5.4 错误日志

- 只调用 `Reader.Search`，不读取应用日志文件或外部日志平台。
- `start_time`、`end_time` 必填，使用既有 RFC3339、半开区间、最多 31 天规则。
- 服务、错误类型、关键词和 limit 继续沿用既有精确筛选与上限。
- 查询结果中的每条日志必须通过团队、日志 ID 和内容哈希批准；任一未批准整批拒绝。
- 结果仍允许包含已批准的合成日志消息，但日志来源、固定数据集和非敏感边界不能被 MCP 描述成线上日志。
- 关键词按字面匹配，不能改为 SQL 通配或正则；不回显完整查询参数到错误。

## 6. 错误和敏感信息契约

### 6.1 MCP 结果

- 成功结果只承载已批准业务 JSON；文本与结构化结果如同时存在必须语义一致。
- `isError=true` 不得被转换为 `tool.Result` 成功输出。
- 工具错误只返回稳定错误码和固定安全消息；不返回 Issue、文档、提交、日志正文，不返回 SQL/Git/Embedding/供应商诊断。
- 未找到只在业务成功 JSON 中表示；权限、批准、数据库、Git、日志和协议故障不能伪装成空结果。
- Server 将现有哨兵映射为固定业务错误码，Client 结合选中工具恢复所需 `errors.Is/As` 分类，HTTP 层沿用第 10 节映射；不试图序列化任意 Go 错误链。局部超时/远端取消不能在 API 父 Context 有效时冒充父请求取消。
- `convertCallResult` 按本次工具选择成功结果的校验器与上限：文档/Issue 各 32 KiB，Git/日志各 64 KiB，不全局放宽。只接受一段 JSON TextContent 及可选一致的 StructuredContent，不拼接多段、不读取 resource link。错误 JSON 保留 8 KiB 上限。Server 脱敏缓冲上限 512 KiB 与 Client 接收上限（body 256 KiB、header 32 KiB）分开，不因业务上限调整而扩大。
- Git/日志输出也须严格解析既有 v1 契约：校验数据源、数组非 `null`、数量不超过请求 limit、字段格式及可观察的请求一致性。Git 返回仓库须与请求一致、分支为 `main`；日志时间/筛选/排序与请求一致，哈希按既有规则核验。不得新增字段、重新查询、截断标题或消息后当成功结果。

### 6.2 工具错误转换

以下是 `isError=true` 时的固定映射。沿用已有错误外形，仅为新增工具补充必要的工具错误码；不是新增公开 HTTP 错误码。Client 的 `remoteError` 必须结合本次工具还原分类，不再一律返回 Issue 的外发错误。HTTP 列表示交给现有 `classifyAgentFailure` 的预期语义，不表示 Agent 已远程调用 Git/日志。

| Server 识别的失败 | MCP 工具错误码 | Client 还原 | API HTTP |
| --- | --- | --- | --- |
| 未认证、成员移除、角色不足 | `UNAUTHENTICATED`、`TENANT_ACCESS_DENIED`、`PERMISSION_DENIED` | 分别为 `auth.ErrUnauthenticated`、`auth.ErrTenantAccessDenied`、`auth.ErrPermissionDenied` | 401、403、403 |
| 执行前复查身份发生内部故障 | `IDENTITY_CHECK_FAILED` | `auth.ErrIdentityOperation` | 500 |
| 当前工具的外发批准不足 | `MODEL_ACCESS_NOT_APPROVED` | 分别取 `document`、`issue`、`gitrepo` 或 `errorlog` 包的 `ErrModelAccessNotApproved` | 403 |
| 文档检索、Embedding 故障或检索局部超时 | `TOOL_FAILED` | 文档工具的 `tool.ErrToolFailed`，不传播底层供应商错误 | 502 |
| Issue 查询失败 | `ISSUE_LOOKUP_FAILED` | `tool.ErrIssueLookupFailed` | 500 |
| 仓库不存在、停用或跨团队 | `REPOSITORY_UNAVAILABLE` | `gitrepo.ErrRepositoryUnavailable` | 403 `PERMISSION_DENIED` |
| Git 读取局部超时、其他查询故障 | `GIT_READ_TIMEOUT`、`COMMIT_LOOKUP_FAILED` | `gitrepo.ErrGitReadTimeout`、`tool.ErrCommitLookupFailed` | 500 |
| 日志读取局部超时、其他查询故障 | `ERROR_LOG_SEARCH_TIMEOUT`、`ERROR_LOG_SEARCH_FAILED` | `errorlog.ErrSearchTimeout`、`tool.ErrErrorLogSearchFailed` | 500 |
| 非法参数、其他工具执行失败 | `INVALID_ARGUMENTS`、`TOOL_FAILED` | `tool.ErrInvalidArguments`、`tool.ErrToolFailed` | 502 |
| MCP 请求自身超时，非凭证到期 | `REQUEST_TIMEOUT`（仍可写出时） | 沿用局部 `context.DeadlineExceeded`，不代表 API 父请求结束 | 502 |

- Server 先看本次请求是否实际取消或到期。请求仍有效时，先匹配身份、批准、仓库、Reader 专属超时及查询错误，再处理底层通用取消/超时。例如日志 Reader 会同时包装 `ErrSearchTimeout` 和 `context.DeadlineExceeded`，不能直接套用原 `getIssueFailure` 的匹配顺序。
- MCP HTTP 入口认证失败继续走原 HTTP 错误响应，不伪装成工具结果。Client 拒绝未知、格式错误或与所选工具不符的专属错误码，返回 `ErrInvalidRemoteResult`，不转发远端文案。API 父请求有效时，局部取消不能以裸 `context.Canceled` 穿透到 HTTP 层。父请求、凭证和传输失败优先级见第 10.1 节。

### 6.3 MCP 日志与 HTTP

禁止日志和错误响应中出现以下内容；正常工具成功响应只能承载已获批准的业务结果：

- MCP/API Token、密钥、Authorization 头、Session ID。
- 文档 query、完整片段、标题、正文、引用内容。
- Issue 编号对应的标题、描述或完整返回结果。
- Git 仓库本地路径、目录身份、提交正文或 diff。
- 日志查询参数、日志消息、白名单原文和内容哈希集合。
- MCP 上游原始 JSON-RPC 错误、请求体或响应体。

日志只允许记录固定工具名、稳定错误分类、请求关联 ID 和耗时等非敏感信息。耗时不能反向包含请求内容，异常包装必须保留 `errors.Is/As` 能力但不将底层诊断直接格式化。

## 7. 预计改动文件

以下是预计范围，不表示提前创建文件：

| 文件/目录 | 责任 |
| --- | --- |
| `internal/auth/mcp_token.go` | 返回验签后的 `ExpiresAt`，复用已有身份传递，不改变 JWT 声明。 |
| `internal/mcpserver/auth.go`、`handler.go`、`response.go` | 拆分读写与执行期限，认证后收紧 HTTP/SDK 生命周期，写出前拦截过期结果。 |
| `internal/mcpserver/get_issue.go`、`handler.go` 及对应工具适配文件 | 扩展四个固定工具，复用低层 Handler、Executor 及安全错误转换。 |
| `cmd/mcp-server/main.go` | 装配文档 Searcher、Issue Reader、Git Reader、ErrorLog Reader 和四工具 Server；不新增数据库迁移。 |
| `internal/mcpclient/client.go`、`transport.go` | 按本次工具同步核验原始目录与 SDK 目录，复用调用生命周期，按工具验证结果并还原错误。 |
| `internal/auth/mcp_delegation.go` | 内部签发入口接收固定操作选择并复查对应权限，不修改 `authorization.go` 的角色矩阵。 |
| `internal/config/mcp.go` | MCP 客户端默认调用预算调整为 120 秒，显式配置优先及上限不变。 |
| `internal/agent/mcp_tools.go`、`chain.go` | 四项 Client 能力中只路由文档/Issue；自动链和文档链共用分发器，维持目录顺序。 |
| `internal/tool/executor.go`、对应工具文件 | 就地复用静态定义、参数规则和输出解码契约，供本地/MCP 两个真实使用方使用，不建通用 Schema 引擎。 |
| `internal/agent/document_answer.go`、`document_chain.go` | 接收经 Client 校验的证据；更新“来源仅本进程”注释，保留引用快照和原链路行为。 |
| `cmd/server/main.go` | 在现有 `buildAgentWithMCP` 移除本地文档 Searcher，继续不装配 Issue Reader；保留时间、Git、日志和 HTTP 持久化预算。 |
| `internal/httpapi/agent.go` | 优先复用 `classifyAgentFailure`，仅在原分类无法覆盖时补充分支，不重复映射或改变公开契约。 |
| `README.md`、`.env.example`、本方案 | 更新真实四工具 Server、Agent 的两项 MCP 路径、两个进程启动顺序和限制。 |
| 对应 `*_test.go`、进程验收测试 | 第 16 步集中新增和迁移，详见第 9 节。 |

不改 Store 迁移、业务表、Reader 数据契约、`internal/auth` 的权限矩阵、`go.mod/go.sum`、对话模型客户端和 RAG 数据结构。实施中若需超出本方案调整 API、依赖、数据结构或既有边界，先报告并等待确认。

## 8. 分步实施

本阶段共 16 步。每完成一步停等 Owner 确认；“继续”只授权下一步，不自动推进剩余步骤，不自动提交。所有新增和调整单测统一留到第 16 步。

| 步骤 | 交付 | 中间检查 |
| --- | --- | --- |
| 1 | 核对 `4f3663b`、`709608a` 与当前代码、前序复审及确认状态，核定第 3～6 节契约。 | 只读检查 diff、构建和已有相关测试；前置条件未满足或有额外差异时停等。 |
| 2 | `MCPTokenManager.Verify` 返回已验证的 `ExpiresAt`，经已有身份链传递；认证查询结束后拒绝失效凭证。 | 运行已有 auth、Bearer 认证测试，记录旧身份断言差异。 |
| 3 | 分离 Server 慢读防护与执行、写响应预算，落实认证后的期限收紧、SDK 取消传播和交付前检查。 | 运行已有 `lifetime`、Handler 和安全响应测试，检查未认证请求仍有界。 |
| 4 | 复用 Issue 机器 Schema，补齐文档、Git、日志 Schema；从现有定义复用文档 Prompt 描述。 | 核对参数字段、必填项、类型和范围，运行已有工具测试。 |
| 5 | 从 `GetIssueAdapter` 整理共享低层 Handler、原始参数传递、结果与错误转换，先保持 Issue 路径。 | 运行已有 Issue 适配和协议测试，确认未绕过 `Executor`。 |
| 6 | 实现文档 Server 适配，经 Executor 调用 `SearchForModel`，保留证据和拒绝语义。 | 运行已有文档及工具包测试，不调用真实模型。 |
| 7 | 实现 Git Server 适配，复用仓库归属、目录身份、第一父链和逐提交批准。 | 运行已有 Git 和工具包测试，不读取开发者仓库。 |
| 8 | 实现日志 Server 适配，复用时间筛选、逐条批准及局部超时分类。 | 运行已有日志和工具包测试，不读取应用日志。 |
| 9 | `cmd/mcp-server` 装配四项实际依赖，`NewHandler` 统一注册四项；保留迁移、监听和优雅退出。 | 构建独立入口，运行已有启动和目录测试，记录单工具夹具差异。 |
| 10 | 扩展内部委派至四项固定操作，保留复查前后期限检查、重新授权和绝对到期签发。 | 运行已有 auth 委派和角色测试，不扩大角色权限。 |
| 11 | Client 按工具复用严格验参，向 Transport 与 SDK 后置检查传递同一选择，保留单页、单次发送限制。 | 运行已有 Client、Transport 和 `TestMCPWireContract`，检查并发调用状态隔离。 |
| 12 | Client 按工具校验成功结果、业务上限及两种表示，复用 Issue 校验器，补齐文档、Git、日志校验。 | 运行既有工具结果和协议测试，不接通未完成错误处理的 Agent 路由。 |
| 13 | 按第 6.2 节还原工具错误，贯通四工具受控调用和单次预算，默认改为 `120s`。 | 运行已有 Client、config、HTTP 分类测试，记录旧默认值断言；不增加重试。 |
| 14 | 将 `NewWithMCP` 两条链接到同一分发器，更新 `buildAgentWithMCP`，移除文档本地生产路径。 | 运行已有 Agent、HTTP、API 装配测试，核对工具顺序和无模型启动路径。 |
| 15 | 更新 README、`.env.example` 和阶段记录，说明进程启动顺序、批准归属、默认超时、工具路由和限制。 | 对照代码核验，不将未验收功能写成已通过。 |
| 16 | 按第 9 节集中迁移已有测试、补齐单测及 Debug 流程，执行第 11 节回归和双进程验收，整理八维审查证据。 | 分列失败、Skip、Fake、真实依赖和未执行项；完成后停等审查。 |

步骤 1～15 不新增或调整测试。每步运行受影响的已有测试和必要的格式、构建、静态检查，记录实际失败及待补测试清单。不得删除、放宽断言或通过无条件 Skip 掩盖变化。第 16 步交付生产代码对应的全部测试；此前不能称为验收通过。

## 9. 测试与验收范围

第 16 步先迁移现有断言和夹具，再补齐下列场景。不能用新增的端到端成功用例取代前序失败路径。

| 现有测试或夹具 | 必须保留和调整的内容 |
| --- | --- |
| `internal/auth/mcp_token_test.go`、`internal/config/mcp_test.go` | 验签结果断言包含精确的绝对到期时间；默认值改为 `120s`，保留显式值、上下限及密钥隔离检查。 |
| `internal/mcpserver`、`internal/mcpclient`、`cmd/mcp-server/main_integration_test.go` | 适配原来只注入 Issue 的完整 Server 夹具；`TestMCPProcessLifecycle` 从只认一个 Issue 改为精确检查四项集合和 Schema。保留单工具目录作为 Client 隔离测试，不能将完整目录断言放宽成“至少一项”。 |
| `cmd/server/main_test.go` | 将本地 Searcher 构造、配置和依赖使用断言移到实际负责检索的 MCP 入口；API 侧验证无本地文档旁路、启动不探测外部服务、无模型时仍可查询历史。 |
| `cmd/server/issue_integration_test.go`、`main_integration_test.go` | 扩展 `startMCPTestProcess` 的隔离环境，显式提供所需批准、Embedding 地址及可信 Git 可执行文件路径。需要远端工具的 `startRestartServer` 用例明确覆盖默认不可达的 `MCP_ADDR` 和必要的测试预算；本地及故障用例不统一启动 MCP。 |
| `cmd/server/document_search_integration_test.go`、`document_answer_integration_test.go`、`document_quality_collect_integration_test.go` | 将生产链上的检索迁至双进程，批准和 Embedding 配给 MCP 进程，保留原命中、拒答、引用、重启、重放及质量断言。适配对应真实模型测试入口，保留原开关与人工授权要求。 |

### 9.1 MCP Server 工具测试

- `tools/list` 精确返回四个工具的集合、机器 Schema 和稳定描述，不以远端列举顺序为判断依据。
- `get_current_time`、未知工具、重复工具注册、额外远端工具均不进入 Server 目录。
- 用确定性时钟、同步信号及缩短的测试期限覆盖身份查询期间到期、执行中到期、结果已缓冲但交付前到期。直接观察 Server 侧工具取消或结果被丢弃，不能只凭 Client 自己先超时判定 Server 生效。
- 复用 `TestMCPRequestCancellationAndDeadlineReachTool` 等现有测试，分别验证未认证慢读、认证耗时计入总预算、读完请求后执行可超过读取窗口、父请求取消和凭证提前到期。核对连接读写期限与新旧协议实际工具 Context，不用真实等待 30 秒或 5 分钟。
- 四个工具都验证 MCP 身份、当前成员、角色和资源范围；每次调用触发身份复查。
- API 与 MCP Token 不互用；初始化/发现、列工具、工具调用均认证。两用户/两团队并发调用不串身份、参数或结果；日志尤其覆盖 Developer 拒绝、Maintainer/Admin 成功。
- 文档：无批准时零 Embedding/查询、命中、无候选、未批准干扰片段不挤占 Top-K、来源坐标、完整 Chunk 裁剪和输出上限。
- Issue：命中、未找到、跨团队、Viewer、内容变化、未批准和数据库故障。
- Git：默认/最大 limit、未知/停用/跨团队仓库、目录身份变化、空 `main`、逐条批准和输出字段。
- 日志：时间精度、半开范围、服务/类别/字面关键词、空结果、上限、内容哈希批准和日志故障。
- 参数：非法 UTF-8、重复/未知字段、显式 `null`、NUL、越界、超大请求体和错误类型。
- Server 错误不泄露 Token、参数、正文、路径、SQL、上游响应或批准配置。

### 9.2 MCP Client 和 Agent 测试

- Client 支持四项，但生产 Agent 只把文档和 Issue 交给远端路径，Git/日志仍在本地可信目录内。
- 通过 `TestMCPWireContract` 等回环测试分别验证原始页与 SDK 返回目录。覆盖重名项之一被 SDK 过滤、`x-mcp-header`、`limit` 约束改变、选中项缺失、超限和非空游标；失败时接收端观察到零次 `tools/call`。仅含合法文档的目录可以检索，不强制依赖 Issue。未选中工具的 Schema 不兼容不影响本次调用，但不能绕过整页安全限制。
- 并发调用不同工具和团队，确认选择、身份、参数和返回结果不串用。非法参数不触发委派查库、签发或网络调用；已取得凭证的 Issue 入口仍单独验证期限和参数。
- 自动模式中模型选择文档和 Issue 时观察到真实 `tools/call`；不发生本地旁路。
- 本地时间、Git、错误日志仍使用本地 Executor；完整目录顺序固定为时间、文档、Issue、Git、日志，名称不重复，修改返回副本不影响后续请求。构造时分别拒绝残留本地文档或 Issue，原角色与白名单行为不变。
- 文档模式的 `decodeDocumentEvidence`、引用校验、无结果拒答和失败收尾保持原行为，并明确记录它通过 MCP；远端证据先经过严格线路校验，不能依赖当前宽松解码器直接放行。
- MCP 结果的 TextContent/StructuredContent 不一致、`isError`、非法 JSON、结果超限和业务错误分别拒绝。
- 文档缺字段、重复/未知字段、坏坐标、正文长度不一致、重复来源、非法距离、超量片段拒绝；text 空标题路径和合法空结果通过。验证失败后无回答模型调用、无部分成功快照。
- 委派分别检查四项操作；30 秒显式配置不被覆盖、120 秒默认值生效、预算不随协议往返重置，原登录期限更短时先到期；使用可控同步和短预算验证，不靠等待 90/120 秒做断言。
- 按第 6.2 节逐项验证 Server 错误码、Client 的 `errors.Is` 与 API 分类，覆盖日志局部超时同时包装 `DeadlineExceeded`、错工具错误码、未知错误码及局部取消。区分 MCP 连接失败、调用预算、凭证到期和父请求超时；无透明重试或恢复。
- Run 首次成功、失败收尾、私有读取、幂等重放、GET 查询；重放零模型、零 MCP 调用。
- 停止 MCP 后，文档/Issue 新调用失败且不本地回退；已有 Run 和本地工具不受影响。

### 9.3 可单步调试流程

保留 `internal/httpapi/mcp_debug_test.go` 中无需数据库的 `TestMCPAgentDebugFlow`，继续覆盖 Issue 委派、回环调用和重放，不新增数据库前置条件。

另增 `TestMCPResearchDebugFlow`，串联登录 -> 创建会话 -> 自动模式 Run -> 文档和 Issue 各一次 MCP 调用 -> 回答 -> 持久化 -> 同键重放；另一个子用例串联 `documents` 模式和精确引用校验。断言实际 `tools/call` 名称/次数、团队隔离、成功快照、引用坐标和重放零新调用，而不只断言 HTTP 200。

该流程使用真实回环 SDK/HTTP、生产 Executor/文档 Searcher，以及隔离 PostgreSQL/pgvector；对话模型和 Embedding 使用确定性 HTTP Fake。当前 Searcher 依赖具体 `*store.Store`，不能声称这是无需数据库的完整纯 Fake 单测；没有 `DATABASE_TEST_URL` 时明确 Skip。无数据库的 Client 测试可以由受控 MCP Server 返回固定业务 JSON，但只证明协议与结果处理，不证明生产检索成功。

### 9.4 真实双进程验收

- 使用随机 schema 的专用 `DATABASE_TEST_URL`，不连接开发库、不迁移真实数据、不读取真实 `.env`。
- 启动真实 `cmd/mcp-server` 和 API `cmd/server`，端口使用临时回环地址；两进程配置独立 API/MCP JWT。
- PostgreSQL/pgvector 使用真实依赖，固定非敏感文档/Issue/日志夹具按团队隔离；Git 使用临时真实仓库和已登记目录身份，不读取开发者业务仓库。
- 对话模型和 Embedding 均使用确定性 HTTP Fake；文档检索真实执行生产向量 SQL，但不把它描述成真实模型推理或召回质量验收。
- 验证两个团队、角色矩阵、文档版本批准、Issue 内容批准、Git 提交批准、日志内容批准和跨团队拒绝。
- 用仅测试的回环 HTTP 代理观察 API 到 MCP 的实际请求，固定转发到本次隔离进程，仅在内存统计请求次数、方法与白名单工具名，不保存凭证、参数、响应或未知名称，不新增生产调试接口。按用例比较计数增量，区分 Agent 与直接 Client 调用。
- 固定自动模式样例应各调用文档、Issue 一次，`documents` 样例仅调用一次文档并验证来源、引用与拒答；Agent 的时间、Git、日志请求零 MCP 调用。另用项目受控 MCP Client 直接调用 Git/日志，分别检查两条路径的批准。
- 分别验证文档与 Issue：仅更新 API 进程的批准并重启 API 不能使远端未批准内容可用；更新 MCP 进程批准并重新启动后，用新请求验证生效。此项只证明配置归属。
- 保留并适配已有文档导入/检索/问答真实验收开关和质量夹具；真实 Ollama 与真实对话模型分别单独授权执行，不因普通测试自动启动或调用。
- 验证 Server 停止时新 MCP 工具失败，API 不回退本地文档/Issue；历史 GET 和同键重放的 MCP 出站请求数均为零，包括发现和列工具。仅看不到成功 `tools/call` 不足以证明没有出站。
- 本阶段不把停止后失败当作第四阶段的重连、版本兼容或重启恢复通过。
- 子进程、监听器、SDK Session、数据库连接和随机 schema 全部清理；清理失败单独报告。

## 10. 失败路径与完成标准

### 10.1 必须保持的失败语义

| 场景 | 处理 |
| --- | --- |
| MCP Token 无效、账号禁用 | 401，禁止工具执行。 |
| 成员移除 | 403 `TENANT_ACCESS_DENIED`，禁止工具执行，不写成 Token 无效。 |
| 角色不足 | 403 `PERMISSION_DENIED`，不能查询资源。 |
| 跨团队资源 | Issue 对其他团队的同号记录继续表现为 `found=false`；Git 对未知、停用或跨团队仓库使用 `repository unavailable` 的既有 403；文档和日志只按当前团队及批准范围查询，不接受资源归属参数，也不泄露其他团队存在性。 |
| 外发未批准 | 403 `MODEL_ACCESS_NOT_APPROVED`，不返回部分结果。 |
| 文档 Embedding/检索故障、文档 Reader 局部超时 | 沿用 502 `AGENT_FAILED`；不变成未批准、成功空结果或父请求 504。 |
| Issue 查询、身份查询内部故障；Git/日志读取故障或局部超时 | 沿用 500 `INTERNAL_ERROR`，保留具体内部分类。 |
| 参数非法或 Schema 不匹配 | Agent 路径沿用 502 `AGENT_FAILED`，不执行查询。 |
| MCP 协议/网络/响应超限、客户端自身调用超时 | 502 `AGENT_FAILED`，不回退本地文档/Issue；与 Reader 局部超时分别分类。 |
| 委派期限/本次凭证到期 | 父 Context 未结束时按未认证 401 处理，不续期重试，不交给下一轮模型。 |
| 父请求超时/取消 | 继续沿用 API 现有 504/取消和 Run 收尾。 |
| Run 持久化结果未知 | 沿用 `RUN_PERSISTENCE_FAILED`，不重新执行 MCP。 |

表中状态码是 API/Agent 对外语义，不能把所有业务失败直接变成 MCP HTTP 4xx/5xx。认证失败仍走前序 HTTP 认证协议；工具业务失败采用 `isError` 和稳定业务码，Client 恢复分类后再由 API 映射。判别先看 API 父 Context，再看凭证期限、受控传输错误与具体工具错误。

### 10.2 阶段完成标准

- 独立 MCP Server 的静态目录只有四个已确认只读研发工具。
- 四个工具均复用现有 Executor/Reader/Store 边界，没有复制查询、权限或外发批准逻辑。
- Agent 自动模式通过 MCP 完成文档和 Issue 调用，`documents` 模式也经 MCP 检索，且均无本地生产旁路。
- Git 和错误日志已经可被受控 MCP 客户端调用，但 Agent 本阶段仍按明确边界使用本地路径。
- 工具目录、参数、结果、错误、超时、日志脱敏和 Run 语义均有实际证据。
- 普通/race、vet、build、格式、回环 SDK、双进程和隔离 PostgreSQL 结果如实记录。
- 真实模型、线上数据源、第四阶段恢复能力不计入本阶段成果。
- 完成实现后标记“已实现待审查”；按 `AGENTS.md` 八维度审查，通过后仍等待 Owner 确认，不自动提交。

## 11. 验证命令

以下命令是第 16 步的验证计划，尚未执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

# 普通回归：显式关闭数据库和真实模型验收开关。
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

操作者另外安全设置专用本机 `DATABASE_TEST_URL` 后，执行隔离数据库/双进程验收。不能在命令、日志或报告中打印 DSN；不得自动读取真实 `.env` 补齐凭证：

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

记录实际用例名称、数据库/pgvector 版本与结果；没有测试数据库时不执行第二组命令，明确标记 PostgreSQL/双进程验收未执行。报告分别列出 Fake、真实回环 MCP、真实双进程、本机 PostgreSQL/pgvector、真实 Git、真实 Embedding 和真实对话模型，Skip 不能计为通过。

## 12. 方案索引与状态

- 第一阶段：[最小 MCP Server](week5-stage1-mcp-server.md)。
- 第二阶段：[Agent 接入 MCP](week5-stage2-agent-mcp-integration.md)。
- 本阶段：[补齐 MCP 研发工具](week5-stage3-research-tools.md)。
- 第四阶段：[MCP 故障与有限恢复](week5-stage4-mcp-recovery.md)，未实施。
- 第五阶段：[整周验收](week5-stage5-acceptance.md)，未实施。后续阶段实施前仍需按前序实际结果复核。

| 步骤 | 状态 |
| --- | --- |
| 1 | 已完成；基线核对通过，发现第二阶段审查报告仍留有未提交状态的文档滞后。 |
| 2 | 已完成；MCP 验签返回 `ExpiresAt`，Bearer 中间件在身份查询后拒绝失效凭证；旧断言待第 16 步适配。 |
| 3 | 已完成；读取 30s、执行/写响应 5m，认证后按 Token exp 收紧，写出前检查取消/到期。 |
| 4 | 已完成；四个工具的机器 Schema 已集中到 `internal/tool/input_schemas.go`，Issue 适配复用。 |
| 5 | 已完成；共享低层工具适配器与 Issue 专属错误映射已整理，Issue 路径行为不变。 |
| 6 | 已完成；文档 Server 适配接入共享低层 Handler，复用 Executor/Searcher 和外发拒绝。 |
| 7 | 已完成；Git 提交 Server 适配复用 Executor，保留仓库归属/目录/分支/逐提交批准和错误分类。 |
| 8 | 已完成；错误日志 Server 适配复用 Executor，保留时间/筛选/逐条批准及专属错误分类。 |
| 9 | 已完成；`cmd/mcp-server` 装配文档/Issue/Git/日志，`NewHandler` 按 Executor 可用依赖注册四工具。 |
| 10 | 已完成；委派接受四个固定只读操作，`DelegateGetIssue` 保留兼容包装。 |
| 11 | 已完成；Client 按工具固定选择/验参，目录和 Transport 绑定同一工具名；结果转换仍待第 12 步。 |
| 12 | 已完成；Client 按工具校验成功结果与上限，文档/Git/日志转换已接入；错误码还原待第 13 步。 |
| 13 | 已完成；Client 按选中工具还原业务错误，默认 `MCP_CALL_TIMEOUT` 改为 120s；旧默认值断言待第 16 步。 |
| 14 | 已完成；两条链共用 MCP 分发器，生产 API 移除本地文档 Searcher；旧本地检索测试待第 16 步迁移。 |
| 15 | 已完成；README 与 `.env.example` 已同步四工具、文档/Issue MCP 路由、120s 默认值和批准归属。 |
| 16 | 首次自检后独立审查未通过；已补充契约、生命周期与双进程测试，整改待复审。 |

2026-12-14：按前两阶段实际提交修订方案，仅更新本文档；未修改生产代码或测试，未执行阶段验收。

### 第 2 步实施记录（2026-12-14）

- `internal/auth/mcp_token.go`：`MCPTokenManager.Verify` 在完整验签成功后把已验证 `exp` 复制到 `TokenIdentity.ExpiresAt`，非法 Token 仍返回零值。
- `internal/mcpserver/auth.go`：身份查询结束后检查 `CurrentIdentity.ExpiresAt`；缺失或已过期返回 401，不进入 SDK。
- 沿用第二阶段 `IdentityService` 的到期时间传递，不重新解析原始 Token，不改变 JWT 声明或签发上限。
- 未改 Server 请求期限拆分（第 3 步）、工具目录或 Agent 路由。
- 未新增/调整测试（按方案留第 16 步）；未提交。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/mcpserver` | 通过。 |
| `go test ./internal/auth` | **失败：旧 `TokenIdentity` 位置比较缺少 `ExpiresAt`**；第 16 步适配。 |
| `go test ./internal/auth` 其余用例 | 除该旧身份断言外未发现失败。 |
| `gofmt` / `git diff --check` | 干净。 |

已知待补：`TestMCPTokenLifecycleAndBounds` 需改为具名字段并断言实际 `exp`；Bearer 新增的“查询结束后已到期”分支需在第 16 步补测试。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-14）

- `internal/mcpserver/handler.go`：
  - 拆分 `mcpReadTimeout=30s` 与 `mcpExecutionTimeout=5m`；
  - 新增 `newHandlerWithLimits` 与 `withLifecycle`：入口同时设置读取 deadline 和执行/写响应的总 deadline；
  - 保留 `newHandler` 短预算测试入口和 `withTimeout` 既有测试工具；
  - 认证成功后 `tightenRequestLifetime` 按 `min(父期限, 当前凭证 exp)` 收紧执行 Context 和写响应 deadline，读取 deadline 不放宽；
  - `requestLifetime` 继续携带收紧后的上下文。
- `internal/mcpserver/auth.go`：认证、身份查询和期限检查完成后执行收紧。
- `internal/mcpserver/response.go`：`withSafeProtocolResponse` 在写出前检查请求 Context；到期/取消不交付成功结果，连接已失效时不强行写错误。
- 未新增/调整测试；已有 `mcpserver` 测试通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpserver` | 通过。 |
| `go vet ./internal/mcpserver` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 第 16 步专项期限/取消测试 | 待补。 |

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-14）

- 新增 `internal/tool/input_schemas.go`：
  - `SearchProjectDocsInputSchema`
  - `GetIssueInputSchema`
  - `ListRecentCommitsInputSchema`
  - `SearchErrorLogsInputSchema`
- 四个 Schema 都是 JSON object，`additionalProperties:false`；只描述字段形状，不替代工具/Store/Reader 的严格参数校验。
- 文档：必填 `query`。
- Issue：必填 `issue_id`，带原有编号 pattern。
- Git：必填 `repository_id`，可选 `limit` 1～20。
- 日志：必填 `start_time`/`end_time`，可选 `service`/`error_type`/`keyword`/`limit` 1～20。
- `mcpserver/get_issue.go` 改用 `tool.GetIssueInputSchema()`，移除重复定义；没有改变 Issue 参数解析或业务契约。
- 未新增/调整测试（按方案留第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| 临时探针解析四个 Schema | 均为 JSON object，`additionalProperties=false`。 |
| `go test ./internal/tool ./internal/mcpserver` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 机器 Schema 与工具实现的逐字段对照测试 | 待第 16 步。 |

未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-14）

- 新增 `internal/mcpserver/tool_adapter.go`：
  - `toolAdapter`：工具名校验、原始 Arguments 传递、成功结果转换；
  - `commonToolFailure`：取消、期限、参数、身份、角色和通用工具故障；
  - `toolError`：单段固定 JSON 错误结果；
  - `issueToolFailure`：在通用分类前处理 Issue 外发/查询专属错误。
- `GetIssueAdapter` 改为共享适配器薄包装，保留 `NewGetIssueAdapter`、`Tool`、`Handler` 的既有 API 和 Issue 业务结果。
- 发现并修复：Issue 的 `issueToolError` 会把查询错误统一标记为 `ErrIssueLookupFailed`，重构后必须先处理取消/期限，否则局部取消被误报为查询故障；已有 `TestGetIssueAdapterInnerCancelReturnsError` 验证通过。
- 未实现文档/Git/日志适配，未改 Handler 注册或 Agent；未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpserver` | 通过。 |
| `go test ./internal/tool` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录（2026-12-14）

- `internal/tool/search.go`：新增 `SearchProjectDocsDefinition()`，本地 Prompt 目录和 MCP 适配共用同一静态描述。
- `internal/tool/executor.go`：改用该定义，未改变工具顺序和描述文本。
- 新增 `internal/mcpserver/search_project_docs.go`：
  - `SearchProjectDocsAdapter` 通过共享 `toolAdapter` 转交 `Executor.Invoke`；
  - 只接受 `search_project_docs`，保留原始 Arguments；
  - `document.ErrModelAccessNotApproved` 映射为 `MODEL_ACCESS_NOT_APPROVED`；
  - 其他错误交给通用取消/身份/工具故障分类。
- `GetIssueAdapter` 同步改用 `tool.GetIssueDefinition()` 的名称和描述，消除与文档适配器的定义来源不一致；接口行为不变。
- 未注册四工具目录（第 9 步）；未接入 Agent/Client；未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/tool ./internal/document ./internal/mcpserver` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 6 步完成后停等 Owner 确认，不自动实施第 7 步。

### 第 7 步实施记录（2026-12-14）

- `internal/tool/commits.go`：新增 `ListRecentCommitsDefinition()`；`Executor` 改用该定义，Prompt 描述未变。
- 新增 `internal/mcpserver/list_recent_commits.go`：
  - `ListRecentCommitsAdapter` 通过共享 `toolAdapter` 调用 `Executor.Invoke`；
  - 只接受 `list_recent_commits`，原始 Arguments 交给既有严格参数解析；
  - `REPOSITORY_UNAVAILABLE`、`MODEL_ACCESS_NOT_APPROVED`、`GIT_READ_TIMEOUT`、`COMMIT_LOOKUP_FAILED` 映射；
  - 取消/期限优先于 `commitToolError` 的统一 `ErrCommitLookupFailed` 标记。
- 将取消/期限预检提取为 `canceledToolFailure`，Issue 和 Git 共用；Issue 行为仍通过已有测试。
- 未注册四工具目录（第 9 步）；未接入 Agent/Client；未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/tool ./internal/gitrepo ./internal/mcpserver` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 7 步完成后停等 Owner 确认，不自动实施第 8 步。

### 第 8 步实施记录（2026-12-14）

- `internal/tool/error_logs.go`：新增 `SearchErrorLogsDefinition()`，本地 Prompt 和 MCP 适配共用。
- 新增 `internal/mcpserver/search_error_logs.go`：
  - `SearchErrorLogsAdapter` 通过共享 `toolAdapter` 调用 Executor；
  - 保留原始 Arguments，时间、筛选、limit、逐条内容哈希批准和局部预算仍由既有 Reader 执行；
  - 错误映射：`MODEL_ACCESS_NOT_APPROVED`、`ERROR_LOG_SEARCH_TIMEOUT`、`ERROR_LOG_SEARCH_FAILED`、通用身份/参数错误；
  - 取消/期限先于 `errorLogToolError` 的统一查询失败标记处理。
- `internal/mcpserver/get_issue.go` 增加日志工具稳定错误码常量。
- 未注册四工具目录（第 9 步）；未接入 Agent/Client；未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/tool ./internal/errorlog ./internal/mcpserver` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 8 步完成后停等 Owner 确认，不自动实施第 9 步。

### 第 9 步实施记录（2026-12-14）

- `cmd/mcp-server/main.go`：
  - 装配文档 Searcher、Issue Reader、Git Client/Reader、ErrorLog Reader；
  - Git 可执行文件或 Embedding/Reader 配置非法时在监听前失败；
  - 四工具仍全部通过 `tool.Executor`，不直接访问 Store/Git/Embedding；
  - 保留数据库迁移、MCP JWT、监听和优雅退出。
- `internal/mcpserver/handler.go`：
  - 新增四适配器注册顺序：文档、Issue、Git、日志；
  - 按 `Executor.Definitions()` 的实际可用名称注册，生产入口四项，旧测试最小 Executor 仍只暴露 Issue；
  - 没有把所有未装配依赖强行公布为可调用工具。
- 未接入 Agent/Client；未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpserver ./cmd/mcp-server`（无数据库） | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 真实 MCP 四工具进程/数据库验收 | 第 16 步；尚未执行。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 9 步完成后停等 Owner 确认，不自动实施第 10 步。

### 第 10 步实施记录（2026-12-14）

- `internal/auth/mcp_delegation.go`：
  - 新增 `DelegateTool(ctx, operation)`，复用原有复查身份、期限检查、`Authorize` 和绝对到期签发；
  - 只接受 `OperationSearchDocuments`、`OperationGetIssue`、`OperationListRecentCommits`、`OperationSearchErrorLogs`，其他操作返回 `ErrMCPDelegation`；
  - `DelegateGetIssue` 保留为 `DelegateTool(ctx, OperationGetIssue)` 的兼容入口；
  - Token 不增加角色或工具声明，角色仍由 Server 每请求复查并由 Executor 授权。
- 未修改 `original authorization.go` 角色矩阵；日志仍只允许 Maintainer/Admin。
- 未接入 Client 工具选择；未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/auth -run TestDelegateGetIssue` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| `go test ./internal/auth` 全量 | 仍有第 2 步旧 `TokenIdentity` 断言失败，第 16 步适配。 |

未提交。第 10 步完成后停等 Owner 确认，不自动实施第 11 步。

### 第 11 步实施记录（2026-12-14）

- `internal/tool`：
  - 抽出 `ParseSearchProjectDocsArguments`、`ParseListRecentCommitsArguments`、`ParseSearchErrorLogsArguments`，本地执行和 Client 共用同一严格规则；
  - 新增 `ValidateToolArguments(name, raw)`，只校验、不访问 Store/Reader/网络；
  - `searchProjectDocs` / `listRecentCommits` / `searchErrorLogs` 改为调用这些解析器，业务行为未变。
- `internal/mcpclient/client.go`：
  - 新增固定 `toolSelection`（工具名 + auth 操作）和 `selectTool`；
  - `invokeSelected` 在委派前按工具严格验参，再 `DelegateTool`；
  - 目录校验要求本次选中工具唯一；`executeSelected` 只用同一工具名调用；
  - Transport 增加 `expectedTool`，在 `tools/call` 发送前核对 name，与 SDK 共用本次选择；
  - 保留 `InvokeGetIssue`/`CallGetIssue` 公共入口，行为不变。
- 发现并修复：Client 的 Issue Schema 白名单未允许新增的 `pattern` 字段，导致真实目录校验失败；已允许且测试通过。
- 非 Issue 结果转换目前返回 `ErrInvalidRemoteResult`，尚未接入公共路径；第 12 步补齐文档/Git/日志结果转换，因此不能把本步描述成四工具调用成功。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/tool ./internal/mcpclient ./internal/agent ./internal/mcpserver` | 通过。 |
| `go vet` 相关包 / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 四工具真实结果调用 | 未执行；第 12 步。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 11 步完成后停等 Owner 确认，不自动实施第 12 步。

### 第 12 步实施记录（2026-12-14）

- 新增 `internal/tool/output_validation.go`：
  - `ValidateSearchProjectDocsToolOutput`：32 KiB、严格 JSON、非 null 文档数组、最多 3 项、来源坐标/版本/正文/距离一致性、重复来源拒绝；
  - `ValidateListRecentCommitsToolOutput`：64 KiB、schema/data_source/repository/branch 一致性、提交数不超过请求 limit、40 位小写提交 ID、时间格式和重复 ID；
  - `ValidateSearchErrorLogsToolOutput`：64 KiB、schema/data_source、条数不超过请求 limit、时间/筛选条件一致性、内容哈希格式和重复 ID。
- `internal/mcpclient/client.go`：
  - `InvokeTool` 公开固定四工具入口，仍先严格验参再委派；
  - `convertSelectedResult` 按本次工具选择使用对应结果校验器和 32/64 KiB 上限；
  - 保留 `convertCallResult` Issue 兼容入口；
  - 目录校验改用按工具 Schema 校验，`pattern` 等已知字段被接受。
- `resultConverter` 现在为四个工具均接入成功结果转换；非成功错误仍使用第 13 步前的 `remoteError` 映射，尚未完成按工具还原。
- 未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/tool ./internal/mcpclient ./internal/agent ./internal/mcpserver` | 通过。 |
| `go vet` 相关包 / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 四工具真实成功结果/故障分类 | 第 16 步双进程与单测；未执行。 |
| `go test ./internal/auth` | 仍被第 2 步旧断言阻塞，第 16 步适配。 |

未提交。第 12 步完成后停等 Owner 确认，不自动实施第 13 步。

### 第 13 步实施记录（2026-12-14）

- `internal/mcpclient/client.go`：
  - `convertSelectedResult` 改用 `remoteErrorFor(selection.name, text)`；
  - 通用错误码：参数、认证、团队/角色、身份复查、请求超时、通用工具失败；
  - `MODEL_ACCESS_NOT_APPROVED` 按文档/Issue/Git/日志还原各自包错误；
  - `ISSUE_LOOKUP_FAILED`、`REPOSITORY_UNAVAILABLE`、`GIT_READ_TIMEOUT`、`COMMIT_LOOKUP_FAILED`、`ERROR_LOG_SEARCH_TIMEOUT`、`ERROR_LOG_SEARCH_FAILED` 只接受对应工具；
  - 工具与错误码不符返回 `ErrInvalidRemoteResult`，不跨工具伪装。
- 保留 `remoteError` 作为 Issue 兼容入口。
- `internal/config/mcp.go`：`defaultMCPCallTimeout` 从 30s 改为 120s，上限 5m 和显式配置优先不变。
- 未改 README/.env.example（第 15 步），未新增测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/mcpclient` | 通过。 |
| `go build ./...` | 通过。 |
| `go test ./internal/config` | **失败：旧测试仍断言默认 30s**；第 16 步适配。 |
| `gofmt` / `git diff --check` | 干净。 |
| HTTP 层四工具错误映射 | 代码已具备，真实链路待第 16 步。 |

未提交。第 13 步完成后停等 Owner 确认，不自动实施第 14 步。

### 第 14 步实施记录（2026-12-14）

- `internal/agent/mcp_tools.go`：
  - `mcpIssueDispatcher` 改为 `mcpToolDispatcher`；
  - 构造时拒绝本地文档或 Issue 定义；
  - `Definitions` 固定顺序：时间、文档、Issue、Git、日志；
  - `Invoke` 只把文档和 Issue 交给 `Client.InvokeTool`，其余交回本地。
- `internal/agent/chain.go`：
  - `NewWithMCP` 改为 `newAgent(ctx, client, dispatcher, dispatcher)`；
  - 自动链和固定文档链共用同一个分发器；`New` 的本地组件用法不变。
- `cmd/server/main.go`：
  - `buildAgentWithMCP` 不再构造文档 Searcher，本地 Executor 为时间/Git/日志；
  - 文档和 Issue 都只能通过 MCP；保留 `DocumentSearchTimeout` 的 HTTP 持久化预算用途。
- 未新增/调整测试（第 16 步）。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/agent ./internal/httpapi` | 通过。 |
| `go test ./cmd/server` | **失败：3 个旧用例仍断言本地 Searcher**（无效检索配置、文档接线）；第 16 步迁移。 |
| `gofmt` / `git diff --check` | 干净。 |
| 文档双进程/真实 MCP 调用 | 第 16 步。 |

未提交。第 14 步完成后停等 Owner 确认，不自动实施第 15 步。

### 第 15 步实施记录（2026-12-14）

- `README.md`：
  - 当前状态改为第三阶段第 1～14 步生产代码完成、第 15 步文档完成、第 16 步测试未执行；
  - MCP Server 说明改为固定四工具，并区分 Server 暴露与 Agent 实际路由；
  - 启动说明补充 Embedding、Git 和文档/Issue/Git/日志批准归属；
  - 协议边界改为读取 30s、执行/写响应 5m，结果上限按 32/64 KiB；
  - Agent 路由表把文档改为 MCP，删除重复的第二阶段旧段落；
  - 未实现边界改为“Agent 的 Git/日志仍本地”，保留 Token 签发 API、重连、stdio/OAuth 等；
  - 验证状态明确第三阶段第 16 步尚未执行，不把第二阶段的 Issue 验收写成四工具验收。
- `.env.example`：`MCP_CALL_TIMEOUT` 从 30s 改为 120s，并说明是整次远端工具调用预算。
- 未改生产代码，未新增/调整测试。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| README/`.env.example` 默认值一致 | 120s。 |
| README 四工具、Agent 路由、批准归属与当前代码一致 | 已核对；旧第二阶段重复段落已删除。 |
| `git diff --check` | 通过。 |
| 构建/测试 | 沿用第 14 步；第 16 步统一重跑。 |

未提交。第 15 步完成后停等 Owner 确认，不自动实施第 16 步。

### 第 16 步实施记录（2026-12-14）

- 修复既有断言：
  - `TokenIdentity` 新增 `ExpiresAt` 后的 `TestMCPTokenLifecycleAndBounds`；
  - `MCP_CALL_TIMEOUT` 默认 120s 后的 `TestLoadMCPClient`；
  - 旧本地 Searcher 断言迁移为“API 不构造本地文档 Searcher”和“文档选择只发 MCP”。
- 迁移真实文档测试：
  - 文档答案、文档搜索、文档质量采集均启动真实 `cmd/mcp-server` 子进程；
  - 通过 `MCP_ADDR` 和同一组 MCP 凭证连接；Embedding、文档批准和局部预算注入 MCP 进程；
  - `cmd/mcp-server` 进程夹具补 `PATH`，并断言四工具目录。
- 新增测试：
  - `internal/tool/output_validation_test.go`：文档/Git/日志成功结果和失败边界；
  - `internal/mcpclient/contract_test.go`：按工具错误码还原和四工具 Schema；
  - `internal/mcpserver/adapters_test.go`：四适配器元数据。
- 加固：输出校验使用精确字段名检查；Schema `required` 类型断言不会 panic。

首次实现自检（整改前的历史记录，不代表独立审查结论）：

| 检查 | 结果 |
| --- | --- |
| `go test ./...`（无数据库） | 通过。 |
| `go test -race ./...`（无数据库） | 通过。 |
| `go test ./...`（隔离 PostgreSQL） | 通过。 |
| `go test -race ./...`（隔离 PostgreSQL） | 通过。 |
| `go vet ./...` / `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 干净。 |
| 真实 API + MCP 双进程：Issue / 文档答案 / 文档搜索 / 质量采集 | 通过。 |
| 真实对话模型 / 真实 Ollama | 未执行；Fake。 |

首次自检缺少 Git/日志的 MCP 业务数据验收。整改新增 `cmd/server` 的 `TestMCPResearchDebugFlow`，在同一隔离环境中分别观察 Agent 路由与受控 Client 直调，覆盖两团队、文档/Issue 配置归属、成功快照、精确引用、非法证据、停服和重放。真实模型测试入口已改为启动 MCP 进程，原授权开关不变。整改验证与限制见[审查与整改记录](../code_review/week5-stage3-research-tools.md)。
