# 第五周第五阶段：MCP 工具服务整周验收

拟定日期：2026-12-12。修订日期：2026-12-15。代码基线：`main@6da3669`。

状态：前四阶段已提交；第五阶段第 1～9 步已完成，初审问题已修复，[整周复审](../code_review/week5-overall-review.md)在约定的本机与 Fake 范围内通过，已获提交授权，待 Owner 确认整周验收结果。

## 1. 阶段定位

第五周的唯一目标是让 Agent 可以通过独立 MCP Server 使用研发工具。本阶段的唯一主增量是：把前四阶段交付的 MCP Server、MCP Client、Agent 路由和有限恢复能力串成一套**可重复的整周验收证据**。

本阶段不新增业务能力，不创建新的工具、数据表、公开 API、恢复框架或演示专用旁路。若前四阶段实际实现与方案不一致，先记录差异并按 `AGENTS.md` 停下确认；不能在整周验收阶段静默补做前序功能。

### 1.1 已实现基线与前置条件

| 阶段与提交 | 本阶段复用的能力 | 前序记录 |
| --- | --- | --- |
| 第一阶段 `4f3663b` | 独立 `cmd/mcp-server`、固定 `/mcp`、专用 Bearer 认证和 `get_issue`。 | [第一阶段审查](../code_review/week5-stage1-mcp-server.md) |
| 第二阶段 `709608a` | API 短期委派、受限 MCP Client、Agent 通过 MCP 查询 Issue。 | [第二阶段审查](../code_review/week5-stage2-agent-mcp-integration.md) |
| 第三阶段 `2c2b029`、修复 `81ff636` | 四工具 Server、文档和 Issue 远端路由、身份复查超时分类、可独立运行的双进程子用例。 | [第三阶段复审](../code_review/week5-stage3-research-tools.md) |
| 第四阶段 `6da3669` | 协议及能力校验、准备阶段有限重建、在途不重放、同址重启后新请求恢复。 | [第四阶段复审](../code_review/week5-stage4-mcp-recovery.md) |

整周审查从第五周开始前的 `b843835` 起算。修订时前四阶段范围为 `b843835..6da3669`（82 个文件，含第三阶段修复）。第 1 步复核 Owner 确认情况、实际 HEAD、配置、启动命令和第 5.3 节用例；最终审查另纳入第五阶段的提交及工作区改动。历史记录中的“未提交”描述当时状态，不改写历史验证结果。

## 2. 目标与非目标

### 2.1 目标

- 在隔离本机环境中独立启动 API/Agent 服务、MCP Server 和 PostgreSQL/pgvector。
- 证明 MCP Server 的静态工具目录只包含四个确认过的只读工具：
  `search_project_docs`、`get_issue`、`list_recent_commits`、`search_error_logs`。
- 证明自动模式可以通过 MCP 联合查询文档和 Issue，并保留原 Agent 回答、工具轨迹和 Run 收尾。
- 证明 `documents` 模式通过 MCP 检索文档，引用校验、证据不足拒答、无结果拒答和结果持久化保持原契约。
- 证明两个团队、Viewer/Developer/Maintainer/Admin 角色、资源归属和外发白名单在 MCP Server 重新校验后仍然隔离。
- 证明 MCP Server 停止、重启、能力发现失败和工具调用中断符合第四阶段边界。
- 证明成功 Run、失败 Run、GET 查询和幂等重放不因 MCP 重启而产生重复模型调用或重复 MCP 调用。
- 形成可复查的验证记录，分开标注 Fake、真实回环 HTTP/SDK、本机 PostgreSQL/pgvector、真实 Git、真实 Embedding 和真实对话模型。

### 2.2 非目标

- 不实现或补做前四阶段尚未完成的生产功能。
- 允许在专用隔离库中通过已有 Store、CLI 和 Importer 建立已标注的测试夹具；不改开发库，不篡改实际结果，不关闭权限检查，也不把直接调用内部函数当作生产 HTTP/MCP 链路通过。
- 不把固定夹具、Fake 模型或本机 PostgreSQL 结果描述成线上数据、真实供应商或所有数据库版本均已验证。
- 不要求真实对话模型参与默认验收；真实模型单独标注、单独授权、单独记录。
- 不验证数据库故障切换、跨机部署、负载能力、OAuth、复杂能力签名、撤销协议或透明续跑。
- 不新增测试专用生产路由、绕过验签的 Token、任意目标 URL 或“验收成功即跳过权限”的开关。测试凭证使用已有 Manager 与仅供测试的临时密钥正常签发。
- 不把“Server 重启后新的请求成功”描述成“在途请求恢复”。

## 3. 冻结的整周验收契约

### 3.1 进程与配置拓扑

生产服务拓扑保持同机两个服务进程，数据库和测试模型服务另计：

```text
测试程序读取 DATABASE_TEST_URL
  -> 创建隔离 schema
  -> 分别向 API 和 MCP 进程注入隔离 DATABASE_URL

API/Agent 进程 --MCP 专用凭证/固定回环地址--> 独立 MCP Server
  |                                               |
  +-> HTTP Fake 对话模型                           +-> HTTP Fake Embedding
  |                                               |
  +-------------> 同一隔离 PostgreSQL/pgvector <-----+
```

- API 登录 JWT 与 MCP JWT 的密钥、Issuer 和 Audience 各自独立；API 的 MCP 签发端与 MCP Server 验签端共享同一套 MCP 配置。MCP Server 不持有 API 登录密钥或对话模型密钥。
- 两端使用同一 `MCP_ADDR` 和 `MCP_JWT_*`。有模型的 API 读取 `MCP_CALL_TIMEOUT`（默认 `120s`，上限 `5m`），这是单次工具操作的预算，不是整次 Run 的预算。文档检索、Embedding、文档和 Issue 批准由 MCP Server 配置；Git/日志批准分别在执行该工具的进程生效。
- MCP 地址由服务端批准配置生成，只允许数字回环地址；测试使用临时端口或系统分配端口，不假设 `18080`、`18081` 永远空闲。
- 两个进程连接同一个隔离数据库，但不读取开发库、不读取真实 `.env` 自动补凭证、不使用项目实际业务仓库。
- 真实验收夹具使用随机 schema 或等价隔离方式，测试结束清理；清理失败单独记录。
- API 停止、MCP 停止、数据库清理和 Fake 服务关闭都必须等待明确退出，不用杀掉 `go run` 包装进程代替真实服务退出。
- 子进程使用白名单环境和无 `.env` 的临时工作目录，显式清除会影响数据库/代理/真实模型的继承配置。真实 PostgreSQL/pgvector、Git 可执行文件由操作者事先提供，本阶段不自动安装或升级依赖。
- 恢复用例的 MCP 地址在启动后固定：旧进程完全退出，再绑定同一端口；不能每次重启都改 Client 地址。`/health` 只证明 API 存活，不代表 MCP、数据库或模型全部可用；MCP 就绪用已有认证发现请求判断，不新增健康接口。

### 3.2 工具路径矩阵

| 工具 | MCP Server | Agent 自动模式 | `documents` 模式 |
| --- | --- | --- | --- |
| `search_project_docs` | 必须暴露并校验 | 走 MCP | 走 MCP |
| `get_issue` | 必须暴露并校验 | 走 MCP | 不调用 |
| `list_recent_commits` | 必须暴露并校验 | 保持本地路径 | 不调用 |
| `search_error_logs` | 必须暴露并校验 | 保持本地路径 | 不调用 |
| `get_current_time` | 不暴露 | 保持本地路径 | 不调用 |

分开验收两个契约：

- **生产 Server**：`tools/list` 恰好为上述四个只读工具，每个名称唯一、输入 Schema 与本地契约一致。无批准数据不改变静态目录。
- **Client**：原始响应和 SDK 解码后的目录均须校验，最多 32 项且不分页。仅要求本次所选工具唯一且 Schema 兼容；受控单工具目录可用，未选中工具的 Schema 差异不应阻断合法调用。远端额外工具不得进入 Agent 目录或改变本地路由。

### 3.3 数据与权限契约

- 文档、Issue、Git 仓库和错误日志均按当前团队过滤，工具参数不能提供 `tenant_id`、`user_id`、角色、仓库路径、数据库地址或白名单。
- MCP Server 每个 HTTP 请求都验签、查询当前身份和成员关系，并由 `tool.Executor`/Reader 再次检查角色、资源归属和模型外发批准。
- 文档和 Issue 只允许已批准内容进入对话模型；Git 提交和错误日志只返回已批准的摘要字段。
- 同一个文档/Issue/日志编号在两个团队存在时，结果只能包含当前团队批准的内容，错误不能暴露另一个团队的内容或存在性。不额外承诺恒定时间响应；Git 仓库身份和目录唯一归属仍按第四周契约建立夹具。
- Viewer、跨团队资源、停用资源、未批准内容、过期/错误 MCP Token 和失效成员都必须被拒绝或返回既有安全空结果。

夹具复用前序阶段：两个团队、覆盖四角色的账号、同团队另一用户的私有会话、同编号但不同内容的文档/Issue/日志、已登记临时 Git 仓库。只增加缺失的成功、空结果和拒绝样例，不扩大题集或复制既有 50 条 Issue/500 条日志种子；Git 多团队多仓库与唯一目录归属沿用第四周测试。

文档夹具使用生产 Importer/Split/持久化链路和确定性非零向量；不要直接填一条假的 Chunk 就宣称导入/向量 SQL 验证成功。预期结果独立来自合成源文件和元数据；真实模型默认关闭，授权真实调用之前还须明确可外发的数据范围和费用。

### 3.4 Run 与重放契约

- 新 Run 成功返回 201，按顺序保存回答和成功工具的名称、参数、输出。只有 `documents` 模式保存结构化引用/拒答元数据；合法拒答也属成功。临时 `/agent` 不持久化。
- 仅当所有成功对话调用均提供 `usage` 时汇总 `token_usage`；任一次缺失则存储为空、HTTP 省略该字段，不补零、不保存部分计量。Embedding 和 MCP 协议往返均不计入。GET 与重放保持原快照。
- MCP 操作最终失败按既有规则收尾为 `failed` 或 `canceled`；即使前一个工具已成功，也不保存部分工具轨迹、回答、引用或敏感错误正文。准备阶段重建成功不算最终失败。
- 已授权的 `GET /runs/{id}`、会话查询和同键同请求终态重放只读快照。成功或失败终态重放均返回 `200`、`created=false` 和原终态，不重复首次失败的 HTTP 状态。对话、Embedding 和 MCP 请求均为零增量。
- `running` 重放返回 `409 RUN_IN_PROGRESS`，不接管旧执行；`FinishRun` 结果未知返回 `500 RUN_PERSISTENCE_FAILED`，不追加 `FailRun`，不重跑 Agent。
- 读取和重放仍检查当前身份与私有归属。降为 Viewer 后本人 GET 仍允许，POST 重放拒绝；成员移除返回 403，账号禁用返回 401。无模型时已授权的 GET 可用，创建入口（含重放）仍返回 `503 MODEL_NOT_CONFIGURED`。

## 4. 验收场景

### 4.1 启动与能力发现

1. 使用隔离数据库启动 API 和 MCP Server。
2. 使用受控 MCP Client 完成认证、协议协商和 `tools/list`。
3. 对生产 Server 检查完整四项；对受控 Server 分别验证单工具、未选中工具差异、所选项缺失/重复/Schema 不符、分页与超限，按第 3.2 节判定。
4. 发现、列目录、调用及旧协议初始化等实际发出的请求均须带 MCP 凭证，API JWT 不能替代 MCP JWT。默认协议不要求额外出现 `initialize`。
5. 验证错误响应和日志不包含 Token、Session ID、请求参数、数据库 DSN、工具正文或上游原始 JSON。

### 4.2 自动模式文档与 Issue 联合查询

使用确定性 HTTP Fake 对话模型，驱动生产 Agent 按固定顺序：

```text
分析问题
  -> 决策选择 MCP search_project_docs
  -> 决策选择 MCP get_issue
  -> 决策结束工具调用
  -> 回答模型收到两个已批准工具结果
```

验收断言：

- `/agent` 和创建 Run 分别运行同一成功脚本。每次恰好 5 次对话请求、2 次 `tools/call`，实际出站顺序为 `search_project_docs`、`get_issue`。每个工具独立准备，发现与列目录另计；导入向量请求不混入查询计数。
- 本地文档 Searcher 和本地 Issue Reader 没有被生产 Agent 旁路调用。
- 文档来源、Issue 成功结构、回答和工具快照均不超出既有契约。
- 文档完全无批准项、或找到的 Issue 内容未批准时请求失败；文档中混入的未批准候选应在查询排序前被排除，不能把它误写成整批失败。明确的外发拒绝不能伪装为空结果继续回答。
- 两团队使用相同问题和资源编号、不同合成内容，分别批准。独立从合成文档、版本/切分元数据和 Issue 夹具构造预期；不能从实际响应、模型请求或落库快照反推预期。
- 文档成功后若第二个工具被明确拒绝，必须停止决策，不调用回答模型，Run 按第 3.4 节失败收尾。成功、失败终态都验证 GET 和同键重放零外部调用。

第 9 步补强 `researchDialogue`：有界解析 HTTP Fake **实际收到**的消息，在返回脚本响应前逐轮核对。只看回答文字、工具名、调用总数或 Store 快照都不足以证明模型收到证据。

| 对话请求 | `user` 消息中的工具结果 |
| --- | --- |
| 分析、第一次决策 | 无工具结果。 |
| 第二次决策（选择 Issue） | 仅一条当前团队的文档结果，核对版本、片段和来源。 |
| 第三次决策（结束）、最终回答 | 各有两条结果，文档在前、Issue 在后；核对工具名、参数及解析后的结果与独立预期一致。 |

任一轮出现遗漏、重复、乱序、其他团队或未批准的内容，或者工具正文进入 `system` 消息，测试必须失败。用缺一项、交换顺序或跨团队标记的反例验证断言有效；失败只报告轮次、固定字段和计数。成功 Run 再独立核对持久化轨迹及用量。

Fake 只证明模型决策和调用顺序可控，以及两类已批准证据确实进入后续请求；不证明真实对话模型能够自主选择工具或综合回答正确，也不给自动模式补上 `documents` 模式的引用保证。

### 4.3 `documents` 模式引用与拒答

分别验证：

- 有批准文档证据：MCP 返回文档片段，固定链完成回答，引用中的文档/版本/Chunk/坐标与返回证据一致。
- 无候选：配置中存在本团队批准项，但没有匹配的已发布可检索版本/片段，搜索正常返回空数组；恰好一次分析模型、一次 MCP 检索、零回答模型，返回 `no_results`。完全没有版本批准属于外发拒绝；不能只用一个不相关问题就假定向量 Top-K 必然返回空。
- 证据不足：Fake 返回合法 `insufficient_evidence`，验证既有结构化解析、拒答正文、空引用及持久化。此项证明拒答分支的执行，不证明程序自动理解并判定了所有语义上的证据不足。
- 远端结果非法：缺字段、重复/未知字段、坏坐标、超限、Text/Structured 不一致时拒绝，不能保存部分成功快照。
- 服务失败：错误按既有 HTTP/Run 分类处理，不回退本地检索。

该场景要分别验收临时 `/agent` 和持久化 Run；持久化 Run 还要验证重放返回原引用/拒答快照，不重新查询 MCP。

### 4.4 四工具权限和数据隔离

用两个团队及最小非敏感夹具验证：

| 身份/场景 | 文档 | Issue | Git | 错误日志 |
| --- | --- | --- | --- | --- |
| Viewer | 拒绝 | 拒绝 | 拒绝 | 拒绝 |
| Developer | 按批准范围成功 | 按批准范围成功 | 按批准范围成功 | 拒绝 |
| Maintainer | 按批准范围成功 | 按批准范围成功 | 按批准范围成功 | 按批准范围成功 |
| Admin | 按批准范围成功 | 按批准范围成功 | 按批准范围成功 | 按批准范围成功 |
| 资源只在另一团队存在 | 只搜当前团队已批准当前版本；有批准而无命中为正常空结果 | 当前团队无该编号时正常 `found=false` | 未知/停用/跨团队仓库统一不可用 | 只查当前团队；无匹配日志为正常空结果 |
| 外发未批准 | 无批准版本时拒绝；未批准候选在排序前排除 | 找到但内容未批准则拒绝 | 任一返回提交未批准则整批拒绝 | 任一返回日志未批准则整批拒绝 |

表中角色不足、外发未批准分别检查 MCP `isError` 中的 `PERMISSION_DENIED`、`MODEL_ACCESS_NOT_APPROVED`；仓库不可用为 `REPOSITORY_UNAVAILABLE`。这些工具业务拒绝不要求 MCP HTTP 返回 403。API 层按各自实际路由验证 403，不能将本地 Git/日志拒绝计作远端拒绝。

第 9 步补齐真实 API 成员管理到独立 MCP Server 的验证。两个进程共用隔离库，操作人为另一名已登录的 Admin，目标成员与操作人分开：

1. 目标成员初始为 Maintainer。用已有 `MCPTokenManager` 和测试密钥正常签发一次短期 MCP Token，经带凭证的 SDK 直连 Server，先验证四工具均可读到本团队已批准夹具。
2. Admin 经 `POST /team/members/set-role` 将目标降为 Developer。复用原 MCP Token，文档、Issue、Git 仍成功，日志被拒绝。再降为 Viewer，四工具均被拒绝；工具目录可见不代表可执行。
3. Admin 经 `POST /team/members/remove` 移除目标成员。原 MCP Token 再请求发现或列目录，须在认证层返回 `403 TENANT_ACCESS_DENIED`；检查原凭证仍在有效期内，过期导致的 401 不计通过。
4. 全程不重启 Server、不重签目标凭证；直连请求必须实际到达 Server，拒绝不得返回业务内容。直接改表、Fake 身份变化或 API 委派前拒绝只作为分层证据，不能替代这条链路。Admin 的四工具成功另用其本人的 MCP 凭证验证。

资源批准与 Token 权限分别验收：隔离库中变更 Issue/日志内容会使旧批准哈希失效，文档发布新版本后旧版本不参与新的检索；Token 本身不携带外发批准，也不自动更新白名单。人工批准配置更新需按既有规则重启对应进程，不能把登记或导入当作自动批准。

再验证同团队不同用户的私有会话/Run 隔离：即使是本团队 Admin，也不能凭团队身份读取他人的私有快照。并发用例使用各自独立的 Fake 脚本状态，不能靠共享决策游标串错用户再误判为产品问题。

### 4.5 断连、重启与在途请求

以[第四阶段复审](../code_review/week5-stage4-mcp-recovery.md)为准。恢复单位是**一次选定工具操作**，不是整个 Run。每次最多一次委派、两次准备、一次 `CallTool`；持有凭证的 `CallGetIssue` 不再委派。全程不回退本地文档或 Issue。

| 场景 | 必须观察到的结果 |
| --- | --- |
| 默认 `2026-07-28`、受控 `2025-11-25` | 锁定 SDK `v1.9.1`，默认发现路径验证四工具；旧协议初始化和 JSON 调用验证文档、Issue。无共同版本或无 `tools` 能力时零列目录、零调用。不承诺其他版本、有状态 `ErrSessionMissing` 恢复或 SSE。 |
| 首次准备遇到明确传输中断 | 仅拨号拒绝、连接重置/关闭、管道关闭、正常响应意外中断等第四阶段白名单故障可重建。先释放本次资源；父请求有效且剩余预算**大于** 100ms 才固定等待 100ms，可取消。等待前不足或等于 100ms、等待中取消或到期均不再出站。 |
| 第二次准备 | 原 Token、原截止时间，新 Transport/Session，重新认证、协商、检查能力和所选工具目录。不刷新凭证，不复用权限结论。失败返回第二次具体错误，零工具调用，无第三次准备。 |
| 禁止重建 | 普通 404、401/403、429、5xx、超时、协议/目录/Schema 错误、重定向、压缩、超限、完整但非法的 JSON 均不重建。拒绝状态后的正文断连不能改判为可重建。旧协议正常协商不算重试。 |
| 已进入 `CallTool` | 不再准备、列目录或重发工具，包括 `CodeHeaderMismatch`。明确传输中断为 `ErrCallOutcomeUnknown`，明确协议拒绝为 `ErrRemoteCall`，完整但非法结果为 `ErrInvalidRemoteResult`，可信业务拒绝保留业务分类。分别检查工具已到达但未查询、已查询但丢响应，不能从断连推断业务执行次数。 |
| 关闭与交付 | `DELETE` 失败不能触发重建、覆盖主错误或丢弃已校验的有效结果；清理期间取消或到期，优先按取消/期限处理。保留旧协议拒绝叠加清理断连、关闭期间到期的组合反例。 |

API 父请求超时为 `504 REQUEST_TIMEOUT`，取消不写虚构响应。父请求有效时，凭证过期为 `401 UNAUTHENTICATED`；MCP 局部预算耗尽、传输/协议失败、结果未知或文档检索故障为 `502 AGENT_FAILED`。委派或工具执行前的身份复查自身超时、Issue/Git/日志内部故障为 `500 INTERNAL_ERROR`；可信授权拒绝与模型错误保留各自分类。`FinishRun` 结果未知用现有 Store 故障测试验证。

**分开记录以下观测，不能相互替代：**

| 用例 | 能证明的事实与限制 |
| --- | --- |
| `TestMCPRecoveryDialRefused` | 通过拨号回调确认两次连接被拒绝；请求未到达 HTTP 层，不能用 Server 计数代替。 |
| `TestMCPResearchDebugFlow` 停服段 | 计数代理返回 502，文档、Issue 两个独立请求共增加两次代理请求，无重建、无本地回退；不代表直连拨号拒绝。 |
| `TestMCPRecoveryDebugFlow/restart` | API 直连，停服后新文档和 Issue Run 首次 502；保持 API、登录和地址不变，同址重启后新键成功。检查历史快照及对话、Embedding 计数；此分支无 MCP 代理，不能填“实测 MCP 零请求”。 |
| `TestMCPRecoveryDebugFlow/interrupt` | 在 Embedding 已进入执行的同步点中断 MCP，代理观察发现、目录、文档调用各一次，失败无成功快照。停服和重启后分别核对成功/失败 Run 的 GET 与重放，代理总请求、对话、Embedding 均零增量。 |

重启后的就绪探测与 Agent 请求分开计数；有代理的分支按新工具操作核对重新发现、列目录及调用。超限、畸形响应、调用前后断连用既有受控回环夹具，不新增生产故障接口，不用长时间 Sleep 猜测进度。

### 4.6 本地工具边界

自动模式仍需验证 `get_current_time`、Git 和错误日志的本地路径没有被 MCP 目录替换：

- `get_current_time` 不出现在 MCP `tools/list`。
- Git/日志 Agent 调用不产生 MCP `tools/call`，仍执行本地 Reader/Executor 的角色和批准边界。
- 受控 MCP Client 直接调用 Server 的 Git/日志工具时，另行验证四工具 Server 的权限和数据输出；不能把这次直接调用记作 Agent 已通过 MCP 使用 Git/日志。
- 分别快照文档/版本/Chunks、Issue、仓库绑定、错误日志和临时 Git HEAD/工作区，验证查询工具没有修改这些资源。Run 成功/失败收尾写表是既有行为，应与工具只读断言分开；不得用全库“零写入”误判创建 Run。

### 4.7 出站、结果及敏感信息回归

复跑前序固定目标、禁代理/重定向、请求与响应上限、严格 JSON、目录白名单和资源链接拒绝测试，确认拒绝的目标收到零带凭证请求；不扩建公网 SSRF 测试平台。

生产配置中不装配 API 本地文档/Issue Reader，并以 MCP 停止后无回退、工具轨迹、测试侧方法计数共同证明路由。不能仅凭回答文本正确或“HTTP 200”推断已经通过 MCP。

复用 `observeResearchMCP` 固定转发到隔离进程。现有累计计数不能证明先后顺序，第 9 步仅补有界、并发安全的白名单方法/工具顺序记录；按场景比较增量，区分 Agent、受控 Client 直调和就绪探测。不得输出 Header 或正文。模型输入仅在测试内存中短暂比较，失败只报告固定字段和计数。

## 5. 证据与报告契约

### 5.1 必须保存的证据

- 实际提交/工作树范围、当前阶段、前四阶段确认状态和剩余阶段。
- API/MCP 的实际代码基线、PostgreSQL/pgvector/Git/Go/SDK 实测版本、Fake 夹具标识及超时摘要；Fake 不冒充供应商版本，报告不保存密钥和 DSN。
- 工具目录集合、每个主要场景的工具调用名称/次数/顺序。
- 两团队和四角色的成功/拒绝结果摘要。
- Server 停止、重启、在途中断和新请求恢复的结果。
- GET/幂等重放的模型和 MCP 计数对照。
- 普通测试、race、vet、build、格式检查、真实回环、真实双进程和本机数据库结果。

审查/验收报告只保存固定工具名、稳定错误码、数量、耗时、用例名称、仓库内文件位置和非敏感版本信息；不保存 Question、Answer、Title、Content、Issue 详情、完整工具参数/结果、Prompt、Token、Session ID、Idempotency-Key、真实仓库绝对路径或 DSN。这不改变业务 Run 成功快照保存已批准参数/输出的既有行为。

调用观察、模型输入、数据库快照的比对在隔离测试内完成。错误输出及日志使用独立敏感标记断言脱敏，日志采集本身也有上限；超限或无法完成清理必须报告，不能丢弃证据后默认通过。

### 5.2 结果分类

报告必须单独列出：

- 确定性 Fake：证明逻辑、调用次序和错误注入。
- 真实回环 MCP SDK/HTTP：证明协议、认证、目录和结果线路。
- 真实 API + MCP Server 双进程：证明装配、进程边界、重启和退出。
- 本机 PostgreSQL/pgvector：证明当前版本数据库与真实 Store/检索 SQL。
- 真实 Git 临时仓库：证明目录身份、`main` 第一父链和提交批准。
- 真实 Embedding：如果执行，单独说明 Ollama/模型/维度；不与 Fake 混记。
- 真实对话模型：默认不执行；执行时单独记录，不把一次质量结果当整周通过。

Skip、未执行、探针自身失败和产品失败必须分别说明。没有 `DATABASE_TEST_URL` 时，数据库/双进程验收不是通过；没有真实模型时，Fake 结果不是真实模型通过。

### 5.3 已有用例与第 9 步待补项

以下是 `6da3669` 的用例索引，不是本阶段执行结果。第 1 步核对实际用例和子用例；执行时逐项记录“场景 -> 用例 -> 验证层级 -> 结果/限制”。同一证据可复用，不能把不同用例拼成一次实际发生的跨进程请求。

| 场景 | 已有用例与验证层级 | 证据边界或待补项 |
| --- | --- | --- |
| 启动和目录 | `cmd/mcp-server` 的 `TestMCPProcessStartupFailures`、`TestMCPProcessMigrationFailure`、`TestMCPProcessLifecycle`、`TestMCPProcessRestartAtSameAddress` | 复跑子进程及隔离库验收；独立 Server 重启不代表 API 恢复。 |
| 所选工具与路由 | `TestMCPSelectedWireCatalog`、`TestSelectedCatalogBeforeAndAfterSDK`、`TestMCPDispatcherCatalog` | 分别验证回环线路、目录两层检查和 Agent 固定路由，不替代生产四项目录。 |
| 成员和私有归属 | `TestTeamMembershipManagementDebugFlow`、`TestIntegrationBusinessAuthorization`、`TestMCPProcessLifecycle` | 前两项验证 API；最后一项用 SQL 改成员。**待补**第 4.4 节 HTTP 变更后原 MCP Token 直连及四角色矩阵缺项。 |
| 自动联合查询 | `TestMCPResearchDebugFlow/auto`：双进程、隔离库、Fake 模型、成功 Run | 当前 `researchDialogue` 按脚本回复，代理只累计计数。**待补**两团队、两入口、实际顺序、逐轮模型输入、反例、第二个工具拒绝及失败重放。 |
| 文档引用与拒答 | `TestIntegrationDocumentAnswerAfterRestart`、`TestMCPResearchDebugFlow/documents`、`TestMCPResearchDebugFlow/invalid_evidence`、`TestDocumentWireEvidence` | 区分双进程成功/拒答、受控非法响应与字段单测。**待补**第 4.3 节两个入口尚无对应证据的失败断言。 |
| Run 和用量 | `TestAgentAggregatesUsageWithToolCalls`、`TestAgentMissingUsageReturnsNil`、`TestCreateRunWithoutUsageKeepsTokensNull`、`TestCreateRunReplayRunning`、`TestCreateRunFinishFailure` | 复用组件及 Fake Store 测试；**待补**联合 Run 的用量快照与重放一致性，不把缺失 `usage` 记作已验证非空计量。 |
| 有限重建和在途失败 | `TestMCPRecoveryWait`、`TestMCPRecoveryBeforeCall`、`TestMCPNoRetryAfterCall`、`TestMCPRecoveryWire`、`TestMCPWireContract`、`TestMCPLegacyDocuments`、`TestMCPInvokeToolRecovery`、`TestMCPConcurrentRecovery` | 复跑虚拟时间、回环 SDK 与并发用例，保留授权变化、执行后丢响应和清理组合反例。 |
| 重启与重放 | 第 4.5 节的真实拨号、停服代理、`TestMCPRecoveryDebugFlow/restart` 与 `TestMCPRecoveryDebugFlow/interrupt` | **待补**在已有代理分支核对重启后新请求的发现、列目录、调用增量；保留直连分支。 |
| 本地与远端只读 | `TestMCPResearchDebugFlow`、`TestIntegrationGitCommitsLifecycle`、`TestIntegrationErrorLogsProcesses`、`TestIntegrationIssueLifecycle` | 分开核对临时 Git、隔离库资源快照和两个进程的批准配置；按第 4.6 节补缺失的只读断言。 |

### 5.4 总体审查

审查 `b843835` 至验收时实际 HEAD 的 diff，并核对暂存、未暂存及未跟踪文件，排除无关工作区变更。第 5.3 节的整周补测统一留到第 9 步；若发现生产能力或前序承诺的关键测试缺失，立即报告并停等。

总体审查必须覆盖以下八项，每项填写通过/有问题（确实不适用时写原因）、文件与行号或测试证据、处置建议：

| 维度 | 本周重点 |
| --- | --- |
| 代码规范 | 中文关键流程注释、gofmt、MCP/业务/启动入口的文件职责。 |
| 逻辑正确性 | 四工具目录、两种 Agent 模式、引用/拒答、准备/调用边界、Run 状态和重放。 |
| 异常处理 | 身份、权限、业务、协议、局部超时、父请求取消及持久化未知不混类。 |
| 性能问题 | 有界目录/响应/尝试次数，无隐式工具重放或无效重复查询；按次发现的成本如实说明，不承诺负载性能。 |
| 并发安全 | 两用户/两团队的 Token、Session、结果、计数器和清理互不干扰，race 实测。 |
| 安全性 | Server 当前身份复查、私有归属、外发批准、固定目标与敏感日志保护。 |
| 可维护性 | 复用 Reader/Executor/既有测试，不建通用恢复框架或生产测试旁路。 |
| 可测试性 | 正反路径、断言独立性、计数可观察、故障同步、Fake/真实依赖与 Skip 分开。 |

报告同时包含当前/剩余阶段、实际改动文件、行为变化、全部验证结果、按严重程度排序的必须修改问题和已知限制。实现方自检与后续独立审查分开标注；只有被授权的审查方可填写正式审查结论。有问题等待修复授权，复审通过后仍等 Owner 确认，不自动提交或进入第六周。

## 6. 预计改动文件

本阶段原则上不改生产代码。预计文件范围：

| 文件/目录 | 责任 |
| --- | --- |
| `z_docs/plan/week5-stage5-acceptance.md` | 记录本阶段方案、实施步骤、实际证据和限制。 |
| 前四阶段已有方案文档 | 按实际实现结果同步状态和链接，不重写历史证据。 |
| `README.md` | 只在启动命令、真实能力边界或验收结果需要更新时维护。 |
| `.env.example`、`z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 仅校对与本周直接相关的实际配置说明、第五周进度和“当前唯一下一步”；没有行为变化不重写无关章节，未获确认不标整周闭环。 |
| `cmd/server/mcp_research_integration_test.go` | 第 9 步补强联合查询、模型输入、顺序、失败收尾和重放，复用 `researchDialogue`、`observeResearchMCP` 及进程夹具。 |
| `cmd/server/mcp_research_evidence_test.go`、`cmd/server/mcp_member_direct_test.go` | 联合证据预期、逐轮 Fake 校验及反例；成员变更后原凭证直调和四角色断言。 |
| `cmd/server/team_members_integration_test.go`、`cmd/server/issue_integration_test.go` | 复用成员管理、登录及 MCP 进程夹具；第 9 步按需补原凭证跨进程权限验证。 |
| `cmd/mcp-server/main_integration_test.go`、`cmd/server/issue_integration_test.go` | 限制 MCP 测试子进程的日志采集，退出后检查超限和敏感数据。 |
| `cmd/server/mcp_recovery_integration_test.go` 及相关已有测试 | 第 9 步补代理分支的重启后观测和矩阵缺失断言，保留可单跑的原子用例。 |
| `z_docs/code_review/week5-overall-review.md` | 最后一步按八维度记录总体审查；不提前创建空审查报告。 |

预计不改：

- Store 迁移、业务表、业务 Reader、权限矩阵和 MCP 工具契约。
- 生产恢复逻辑、公开 HTTP API、Token 委派接口和 SDK 依赖。
- 数据库开发环境、真实 `.env`、项目实际仓库和线上日志。

如果验收发现阻塞性产品问题，先报告并等待修复授权；不在验收阶段顺手重构或扩大范围。

## 7. 分步实施

本阶段拟拆 **9 步**。每完成一步停等 Owner 确认；“继续”只授权下一步，不自动推进剩余步骤，不自动提交。所有新增和调整的单元测试、Debug 流程和验收脚本统一留到第 9 步。

| 步骤 | 本步交付 | 中间检查 |
| --- | --- | --- |
| 1 | 核对第 1.1 节实际 diff、配置、启动命令、路由和第 5.3 节用例，冻结验收矩阵。 | 对照 README、`.env.example` 和 `go test -list`；列出前序缺口与整周待补项，不把列名当作已执行。 |
| 2 | 核验专用本机 PostgreSQL、`public.vector 0.8.7`、Git、双进程夹具和测试身份。 | 运行已有环境预检；清理进程和 schema，不读取开发 `.env`。 |
| 3 | 核验 API/MCP 启动、认证发现、迁移、优雅退出、Server 完整目录与 Client 所选工具规则。 | 分开记录生产进程与受控目录结果，失败区分配置、脚本和产品问题。 |
| 4 | 复跑登录、成员管理、私有归属、两团队四角色及四工具外发批准测试。 | 分列 API、委派和 Server 证据；第 4.4 节旧凭证跨进程链路留待第 9 步补齐。 |
| 5 | 复跑自动联合查询、Run 持久化、失败收尾和幂等重放。 | 记录实际代理计数、快照和无回退负例；未核对的模型输入和调用顺序不得标为通过。 |
| 6 | 验收 `documents` 模式的引用、无结果拒答、证据不足拒答、非法远端证据和 MCP 失败收尾。 | 对照第三周已有引用/拒答契约；真实 Embedding 与 Fake 分开。 |
| 7 | 复跑 Git/日志路由、第四阶段版本及故障矩阵、同址重启和在途中断。 | 按第 4.5 节区分拨号、代理、直连和实际业务执行，分列停服与恢复后的重放计数。 |
| 8 | 汇总证据、更新 README/阶段文档状态和限制，核对所有敏感信息已脱敏；列出缺失证据和未执行项。 | 文档只记录真实能力，不把 Fake/Skip/计划写成通过。 |
| 9 | 补齐第 5.3 节和前八步记录的缺口；固定源码后执行第 8 节全量和三轮定向回归，逐项回填证据及八维度自检。 | 新增和调整的子用例分别单跑、整组复跑。正式审查按 Owner 安排执行；有问题停等修复，无问题停等确认，不自动提交。 |

步骤 1～8 只运行已有测试、探针、构建或配置检查，不新增或调整单元测试；不得删除、放宽断言或无条件 Skip。第 9 步完成前只能称“整周验收进行中”。

缺少前序承诺的能力或关键测试时，第 1 步即报告并停等；仅缺整周聚合断言时列为第 9 步待补，不将中间步骤标为完整通过。每一步结束释放本步子进程和临时数据；下一步复用夹具代码重建，不依赖上一步残留状态。

## 8. 验证命令与真实验收

在仓库根目录执行。每次停等后重新设置以下变量，只运行获授权步骤对应的命令。默认使用合成资料、HTTP Fake 对话和 Embedding、临时 Git 仓库；显式关闭读取项目仓库的 `GIT_REPOSITORY_REAL_TEST`。各条命令独立记录退出码和失败项，不用最后一条成功覆盖前面的失败。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
FLOWS='^TestMCP(ResearchDebugFlow|RecoveryDebugFlow|ResearchEvidence|MemberResult)$'
```

### 8.1 基线与无数据库回归

第 1 步核对提交、工作区及顶层用例。`-list` 不列子用例，后续用 `-v` 核实实际执行的分支；`no tests to run`、缺项和 Skip 都不是通过。

```bash
git log --oneline b843835..HEAD
git diff --stat b843835..HEAD
git status --short --branch
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./cmd/server ./cmd/mcp-server ./internal/mcpclient \
  ./internal/mcpserver ./internal/agent ./internal/httpapi ./internal/tool -list '^Test'
```

第 9 步执行无库全量普通与 race 测试及静态检查。无库运行中的数据库用例仅记 Skip。`gofmt -l` 要求无输出；另核对未跟踪文件，`git diff --check` 不覆盖它们。

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m

env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m

env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check b843835..HEAD
git diff --cached --check
git diff --check
```

### 8.2 隔离 PostgreSQL/pgvector 与双进程

操作者显式导出专用本机 `DATABASE_TEST_URL`，不得从开发 `.env` 自动补齐或在报告中输出 DSN。沿用 `validateRestartDSN`，只用回环主机，查询参数限 `sslmode`、`connect_timeout`。前序临时环境已清理，不能假设仍可连接。测试库需预装 `public.vector 0.8.7`，第 2 步先预检；缺库或预检失败时停止带库验收。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
```

第 3～7 步按第 5.3 节选择已有用例，保留对应环境门禁。第 9 步在固定源码上跑带库全量和三轮定向回归。全量带库按包串行，避免多个进程夹具同时构建；包内并发测试和 race 仍保留。

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m

env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m

env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/server -list "$FLOWS"

env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server -run "$FLOWS" -count=3 -v -timeout=15m

env -u GOROOT -u DATABASE_TEST_URL GOTOOLCHAIN=local \
  "$GO" test -mod=readonly -race ./cmd/mcp-server -run '^TestMCPProcessLogLimit$' -count=3 -v
```

确认 `-list` 命中两个流程和两组断言测试。逐轮确认 `auto`、`documents`、`invalid_evidence`、`second_tool_rejected`、`both_teams_success`、`restart`、`interrupt` 实际运行，记录隔离环境重建、版本、进程退出及残留 schema 检查。单跑某一分支时使用精确的 `-run`，例如 `'^TestMCPRecoveryDebugFlow$/^interrupt$'`。三轮不是可靠性统计；失败保留首轮证据，查明后单列重跑结果。

### 8.3 可单步调试流程

按以下顺序分别调试已有入口，每个入口独立重建夹具，不依赖上一次运行的数据。不默认新增 `TestWeek5MCPAcceptanceDebugFlow` 或另一套进程管理。

1. [联合查询](../../cmd/server/mcp_research_integration_test.go)：`TestMCPResearchDebugFlow`，登录、文档与 Issue、快照、直调与本地路由。
2. [文档问答](../../cmd/server/document_answer_integration_test.go)：`TestIntegrationDocumentAnswerAfterRestart`，引用、两种拒答、历史快照。
3. [故障恢复](../../cmd/server/mcp_recovery_integration_test.go)：`TestMCPRecoveryDebugFlow` 的 `restart`、`interrupt` 分别验证同址恢复与在途不重放。

以上流程使用真实回环 SDK/HTTP、API/MCP 双进程和隔离 PostgreSQL；对话与 Embedding 使用确定性 Fake。未授权不运行真实模型、不读取真实 Key，也不新增真实模型开关。没有数据库时明确 Skip。

真实模型联合演示若另获授权，事先确认合成输入、外发批准、调用/费用上限及成功条件，复用相同生产入口；若没有实际选择文档和 Issue 两项工具，就如实记未完成，不能用手工补两次查询冒充自动选择。默认结论只包含 Fake 驱动的协议/业务链路验收。

## 9. 阶段完成标准

- 生产 Server 四项目录、Client 所选工具校验、Agent 两条 MCP 路径和本地工具边界分别有证据。
- 自动模式两个入口均验证文档与 Issue 的实际调用顺序和逐轮模型输入，反例能触发失败；`documents` 模式完成引用、无结果拒答和证据不足拒答。
- 两团队、四角色、资源归属、外发白名单通过真实请求验证；管理员经 HTTP 降级、移除成员后，原有效 MCP Token 在 Server 上按当前权限处理。
- 第 4.5 节协议、准备重建、在途断连、清理、停服和同址重启分别有对应层级的证据；未观测的次数不填零。
- Run 首次成功/失败、可选用量、GET、幂等重放和 `FinishRun` 结果未知边界未改变；第 5.3 节待补项已逐项补齐并复跑。
- 普通/race、vet、build、格式、真实回环 SDK/HTTP、双进程和隔离 PostgreSQL 结果逐项记录；Fake、Skip、未执行、真实 Embedding 和真实对话模型分别标注。
- 上述必验项必须实际执行且通过；若缺本机数据库/pgvector 或关键双进程证据，状态为“验收未完成”，不是“有记录即通过”。真实模型不属于本次默认门槛，未执行必须作为结论范围明确列出。
- README、阶段方案和审查报告只记录当前真实能力与限制。
- 测试补齐并验证后标记“实现/验收材料齐备，待总体审查”；正式八维度审查通过后等待 Owner 确认，确认后才在总体计划记录“第五周在约定本机/Fake 边界内闭环”。本周没有第六阶段，但不能据此自动提交、推送或开始第六周。

Owner 理解核对：能说明本地 Tool 与 MCP Tool 分界、两套 JWT 的用途、为什么 Server 必须复查当前权限、为什么重启后新请求成功不等于旧 Run 续跑，以及哪些结果来自 Fake。未完成该核对时如实记录，不代替 Owner 宣称理解通过。

## 10. 方案索引与状态

- 第一阶段：[最小 MCP Server](week5-stage1-mcp-server.md)。
- 第二阶段：[Agent 接入 MCP](week5-stage2-agent-mcp-integration.md)。
- 第三阶段：[补齐 MCP 研发工具](week5-stage3-research-tools.md)。
- 第四阶段：[MCP 故障与有限恢复](week5-stage4-mcp-recovery.md)。
- 本阶段：[整周验收](week5-stage5-acceptance.md)。

| 步骤 | 状态 |
| --- | --- |
| 1 | 已完成；基线、配置、启动拓扑、路由和用例索引核对通过。 |
| 2 | 已完成环境预检；本机 PostgreSQL/pgvector/Git/Go/SDK 可用，当前 shell 未设置 `DATABASE_TEST_URL`。 |
| 3 | 已完成；本机 PostgreSQL 上核验 MCP/API 启动、认证发现、迁移、优雅退出、四工具目录与 Client 选择规则。 |
| 4 | 已完成；登录、成员管理、私有归属、两团队四角色及四工具批准/隔离回归通过。 |
| 5 | 已完成；自动联合查询、Run 持久化/用量、失败收尾和成功/失败/运行中重放通过。 |
| 6 | 已完成；documents 引用、无结果/证据不足拒答、非法证据和 MCP 失败收尾通过。 |
| 7 | 已完成；Git/日志本地路由、恢复/旧协议/并发矩阵、同址重启和在途中断通过。 |
| 8 | 已完成；汇总当时证据并列出第 9 步补测项。 |
| 9 | 已完成；初审 3 项 P1 和 5 项 P2 均已关闭，八维度复审通过，待 Owner 确认。 |

以下按实施顺序保留各步当时的环境和结果；当前结论以文首状态和末尾复查记录为准。

### 第 2 步实施记录（2026-12-15）

已执行只读/环境预检：

| 项目 | 实际 |
| --- | --- |
| 本机 PostgreSQL | `17.12 (Homebrew)`。 |
| 测试库 | `agent_v2_test` 可连接；未读取或输出 DSN。 |
| pgvector | `0.8.7/public`。 |
| Git | `2.39.5 (Apple Git-154)`。 |
| Go | `1.25.1 darwin/arm64`。 |
| MCP SDK | `github.com/modelcontextprotocol/go-sdk v1.9.1`。 |
| 遗留服务进程 | 未发现 `cmd/server`/`mcp-server` 服务子进程。 |
| 环境变量 | 当前 shell 的 `DATABASE_TEST_URL` 为空。 |

双进程测试夹具在代码中动态创建随机隔离 schema、临时登录身份和 MCP Token；没有发现静态生产账号或开发库依赖。未读取开发 `.env`，未修改数据库。

当前缺口：实际执行第 3 步起的数据库/双进程验收命令前，需要在受保护 shell 中设置 `DATABASE_TEST_URL`，指向本机专用测试库；不得使用开发库或把 DSN 写入命令记录/报告。

未提交。第 2 步完成后停等 Owner 确认；确认后可继续第 3 步，但需先提供测试库环境变量。

### 第 3 步实施记录（2026-12-15）

使用本机已安装 PostgreSQL 17.12 / pgvector 0.8.7，不读取开发 `.env`，不输出 DSN。

实际执行：

| 用例 | 结果 |
| --- | --- |
| `TestMCPProcessStartupFailures` | 通过；缺密钥、数据库不可达在监听前失败。 |
| `TestMCPProcessLifecycle` | 通过；真实 MCP 子进程、SDK、隔离 schema、认证和四工具目录。 |
| `TestMCPProcessMigrationFailure` | 通过。 |
| `TestMCPProcessRestartAtSameAddress` | 通过；同址停止/重启后新 Session 完成四工具发现。 |
| `TestMCPResearchDebugFlow` auto/documents/invalid_evidence | 通过；真实 API+MCP 双进程。 |
| `TestMCPRecoveryDebugFlow` restart/interrupt | 通过；停服、同址重启和在途中断。 |
| `TestIntegrationAuthenticationLifecycle` | 通过。 |
| `TestIntegrationIssueLifecycle` | 通过。 |
| `TestIntegrationQueryAfterRestart` | 通过；Fake 上游、真实 race 服务、隔离 PostgreSQL。 |
| `go test ./internal/mcpserver ./internal/mcpclient` | 通过；认证、目录、所选工具和恢复单测。 |

确认：

- MCP Server 启动前校验配置/数据库，失败不监听；
- SIGTERM 优雅退出；
- 四工具目录名称唯一；
- API JWT/MCP JWT 分离；
- Client 只按所选工具校验目录和 Schema；
- 文档/Issue 走 MCP，时间/Git/日志仍本地；
- 未发现需要修改生产代码的问题。

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-15）

实际执行（本机隔离 PostgreSQL）：

| 用例 | 结果 |
| --- | --- |
| `TestIntegrationAuthenticationLifecycle`（第 3 步） | 通过。 |
| `TestTeamMembershipManagementDebugFlow` | 通过；成员角色变更、移除、私有资源隔离。 |
| `TestIntegrationAuthorizationGate` | 通过；无模型/有模型权限门。 |
| `TestIntegrationBusinessAuthorization` | 通过。 |
| `TestIntegrationGitCommitsLifecycle` | 通过；真实临时 Git、仓库绑定和提交批准。 |
| `TestIntegrationErrorLogsProcesses` | 通过；日志团队/角色/内容哈希批准和重启回放。 |
| `TestIntegrationIssueLifecycle`（第 3 步） | 通过；Issue 范围、角色和内容哈希批准。 |
| `TestMCPIdentityRecheckAndTenantIsolation` | 通过；Viewer/Developer/Maintainer/Admin、跨团队、移除、禁用、未批准。 |
| `TestConcurrentMCPDelegations` | 通过；并发用户/团队不串身份。 |
| `TestMCPSelectedWireCatalog` | 通过；所选工具目录、缺失/重复/头映射/分页/超限。 |

确认：

- API 登录与成员管理权限未被 MCP 改变；
- 团队/角色/资源归属仍在 Server/Reader 侧复查；
- 文档、Issue、Git、日志外发批准分别生效；
- 未批准内容不进入成功结果；
- Git/日志 Agent 本地路径与 MCP 直调证据分开记录。

未发现需要修改生产代码的问题。未提交。第 4 步完成后停等 Owner 确认。

### 第 5 步实施记录（2026-12-15）

实际执行：

| 用例 | 结果 |
| --- | --- |
| `TestMCPResearchDebugFlow/auto` | 通过；双进程、隔离库、Fake 模型，自动链文档+Issue。 |
| `TestIntegrationQueryAfterRestart` | 通过；真实 Race 服务、PostgreSQL、Fake 上游、重启查询。 |
| `TestMCPAgentDebugFlow` team-a/team-b/recheck-failure | 通过。 |
| `TestCreateRunReplaySucceeded` | 通过；成功终态同键重放原快照。 |
| `TestCreateRunReplayRunning` | 通过；running 返回 409。 |
| `TestCreateRunReplayFailed` | 通过；失败终态重放 200 原状态。 |
| `TestCreateRunReplayPersistenceError` | 通过。 |
| `TestCreateRunFinishFailure` | 通过；Finish 失败不二次 FailRun。 |
| `TestCreateRunWithoutUsageKeepsTokensNull` | 通过。 |
| `TestCreateRunReplayReadCancelWritesNoResponse` / `ReadDeadline` | 通过。 |
| `TestAgentAggregatesUsageWithToolCalls` / `TestAgentMissingUsageReturnsNil` | 通过。 |

确认：

- 联合查询工具顺序、Run 成功快照和回答路径未因 MCP 改变；
- 失败 Run 不保存部分工具轨迹或成功回答；
- 成功/失败/运行中重放语义保持；
- 缺失 usage 不补零，GET/重放不触发新的模型或 MCP 调用；
- `FinishRun` 结果未知不追加 `FailRun`。

未发现需要修改生产代码的问题。未提交。第 5 步完成后停等 Owner 确认。

### 第 6 步实施记录（2026-12-15）

实际执行：

| 用例 | 结果 |
| --- | --- |
| `TestMCPResearchDebugFlow/documents` | 通过；真实 API+MCP，文档回答和引用快照。 |
| `TestMCPResearchDebugFlow/invalid_evidence` | 通过；非法远端证据拒绝，Run 失败，无部分成功快照。 |
| `TestIntegrationDocumentAnswerAfterRestart` | 通过；引用、拒答、错误、重放和重启，Fake 对话/Embedding。 |
| `TestIntegrationAgentDocumentSearch` | 通过；真实服务/PostgreSQL，Fake 对话/Embedding，空结果和工具失败。 |
| `TestDocumentWireEvidence` | 通过；远端文档结果字段、坐标、上限和 Text/Structured 一致性。 |
| `TestMCPLegacyDocuments` | 通过；旧协议文档调用。 |

确认：

- 有证据时引用坐标与返回文档一致；
- 无候选返回 `no_results` 拒答，不调用回答模型；
- 合法 `insufficient_evidence` 拒答保持；
- 缺字段/重复/未知字段/坏坐标/超限/表示不一致均拒绝；
- MCP 文档失败不回退本地 Searcher，不保存部分成功快照；
- 历史 Run 查询/重放不重新检索。

未调用真实 Ollama 或真实对话模型。未发现需要修改生产代码的问题。未提交。第 6 步完成后停等 Owner 确认。

### 第 7 步实施记录（2026-12-15）

实际执行：

| 用例 | 结果 |
| --- | --- |
| `internal/mcpclient` 全包（含 recovery/legacy/concurrent/wire/catalog/budget） | 通过。 |
| `TestMCPRecoveryBeforeCall` recover/removed/downgraded/lost_result | 通过。 |
| `TestMCPNoRetryAfterCall` | 通过。 |
| `TestMCPInvokeToolRecovery` 四工具 | 通过。 |
| `TestMCPLegacyDocuments` | 通过。 |
| `TestMCPConcurrentRecovery` | 通过。 |
| `TestMCPProcessRestartAtSameAddress` | 通过。 |
| `TestMCPRecoveryDebugFlow/restart` | 通过；API 直连停服/同址重启。 |
| `TestMCPRecoveryDebugFlow/interrupt` | 通过；Embedding 执行中中断，无重复执行/成功快照。 |
| `TestIntegrationGitCommitsLifecycle` | 通过；Agent Git 本地路径。 |
| `TestIntegrationErrorLogsProcesses` | 通过；Agent 日志本地路径。 |
| `TestMCPResearchDebugFlow` | 通过；本地时间/Git/日志未被 MCP 目录替换。 |

确认：

- 恢复只发生在准备阶段，`tools/call` 后不重放；
- 同址重启后新请求成功，历史终态不变；
- 在途中断的 Run 失败且无成功快照；
- Git/日志 Agent 路径仍为本地，受控 MCP 直调另有证据；
- 旧协议、目录/能力/版本和并发恢复边界未回归。

未调用真实模型/Ollama。未发现需要修改生产代码的问题。未提交。第 7 步完成后停等 Owner 确认。

### 第 8 步实施记录（2026-12-15）

- `README.md`：
  - 补充第五阶段第 1～8 步状态，明确第 9 步和总体审查尚未完成；
  - 新增“整周验收状态（第五阶段进行中）”，汇总已通过的启动、目录、权限、联合查询、Run、documents、本地工具、恢复和重启证据；
  - 明确本机 PostgreSQL/pgvector、Git、Fake 对话/Embedding、未执行真实 Ollama/模型的边界；
  - 明确未宣称数据库故障切换、跨机部署、透明续跑或真实供应商质量。
- 本阶段方案记录第 1～7 步的实际结果和第 8 步文档状态；没有新增/修改生产代码。
- 敏感信息核对：README、阶段记录和验收命令未写入实际 DSN、Token、Session ID、请求参数、工具正文、仓库绝对路径或开发 `.env`；本机测试连接只在受保护 shell 中临时设置。

当前未执行/未完成：

- 第 5.3 节跨进程成员变更原凭证、自动联合查询逐轮模型输入、两入口失败断言、联合用量/重放、代理重启增量、只读断言等缺口；
- 第 9 步集中补测、全量与定向回归、八维度总体审查。

未提交。第 8 步完成后停等 Owner 确认，不自动实施第 9 步。

### 第 9 步首次自检（2026-12-15，历史记录）

补测：

- `cmd/server/mcp_member_direct_test.go`：真实 HTTP 成员添加/降级/移除 + 同一 MCP Token 直连四工具。
- `mcp_research_integration_test.go`：
  - 逐轮模型输入断言；
  - `/agent` 与 Run 的第二个工具拒绝、无部分轨迹、停服后同键重放；
  - team-b 跨团队拒绝和 team-b 成功 auto；
  - documents 临时入口非法证据；
  - Fake 无 usage 时联合 Run 不保存计量。
- `mcp_recovery_integration_test.go`：proxy 分支同址重启后工具调用增量。
- `mcp_research_integration_test.go`：Git HEAD/工作区只读断言。

实施方当时的自检结果（不等于审查通过）：

| 检查 | 结果 |
| --- | --- |
| `go test -p 1 ./...`（隔离 PostgreSQL） | 通过。 |
| `go test -race -p 1 ./...`（隔离 PostgreSQL） | 通过。 |
| `go vet ./...` / `go build ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |

首次自检没有新增文档/Issue/日志全表只读快照。独立审查发现 3 项 P1、5 项 P2，原自检结论不足以支持整周通过。

### 第 9 步整改与复查（2026-12-15）

补齐不同内容的双团队双入口、单次签发的原凭证与四角色矩阵、逐轮证据反例、工具拒绝与非法证据失败重放、用量和轨迹、代理顺序及六表和临时 Git 的只读对照。两套 MCP 子进程夹具均限制日志为 1 MiB，超限报错；双进程流程在退出后检查敏感标记。未改生产代码、数据库结构和依赖。

调试中有两次测试自身的失败：正例少了回答阶段的固定摘要限定语；直调断言误拒绝锁定 SDK 自动添加的服务标识。核对生产模板和 SDK 后修正，保留额外内容拒绝反例。复查结果与验证边界见[整周审查记录](../code_review/week5-overall-review.md)。

最终复跑：无库普通与 race 全量命令均成功，条件跳过项不计通过。隔离 PostgreSQL `17.12`、pgvector `0.8.7` 带库普通和 race 全量各 802 个顶层测试通过、7 个外部验收用例跳过、0 失败。三轮定向 race、31 个断言子用例及 7 个进程分支独立单跑、vet、构建、模块验证和格式检查均通过。两库均无残留测试 schema 或其他连接，临时集群已清理。

复审通过，尚待 Owner 核对第 9 节的理解事项并确认第五周验收结果。本周没有后续阶段，不自动提交或进入第六周。
