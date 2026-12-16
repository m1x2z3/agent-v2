# 第六周第三阶段：Eino Workflow 编排与审批分流

- 2026-12-15，按代码基线 `main@362370f` 调整。第 3/6 阶段已完成 6 步实施及自检，待正式审查，未提交。
- 依据：[总体计划第 6 周](agent-v2-mainline-first-17-weeks.md)、[第一阶段写入契约](week6-stage1-create-issue.md)、[第二阶段人工审批](week6-stage2-approvals.md)和[协作约定](../../AGENTS.md)。
- [第一阶段复审](../code_review/week6-stage1-create-issue.md)通过并提交 `5a3688e`，已交付提案和幂等写入契约；[第二阶段复审](../code_review/week6-stage2-approvals.md)通过并提交 `362370f`，已交付纯参数解析、申请权限和独立手工审批。当前迁移至 `0011`，只读问答和手工审批已可用，图不接管手工审批。
- 实施前复核上述提交与当前代码；契约如有变化先停下确认。不改 `0011`，不提前实施[第四阶段](week6-stage4-approval-resume.md)的 `0012`、Run 暂停或恢复。

## 1. 目标与非目标

唯一主增量：把现有自动问答和文档问答接入同一张可执行的 Eino 图，增加独立的 Issue 草拟分支。图可以完成只读回答，也可以明确地停在“需要人工审批”，但不能产生批准事实或写入 Issue。

### 第三阶段方案决策

| 决策 | 建议与影响 |
| --- | --- |
| 图的实现 | 使用仓库已锁定的 Eino `v0.9.23`、`compose.NewGraph` 和显式条件分支。复用现有分析、检索、回答节点及有界工具循环；替换两套顶层 Chain 装配，不再保留平行的旧执行入口。 |
| 如何分类 | 入口明确区分自动问答、文档问答、创建 Issue 草拟三类任务。模型只能在已选任务内分析。普通问答不会因关键词、工具结果或模型自称“已批准”自动变成写请求。 |
| 写分支取什么数据 | 本阶段只根据申请人本次明确提供的问题草拟，不自动检索或复制私有会话、日志和工具结果，避免把申请人有权读取的信息自动转给审批人。 |
| 停在哪里 | 输出内部 `approval_required` 和校验后的业务参数。**不创建审批单、不分配操作 ID，不返回 `waiting_approval`。** 等 Run 与审批能一起持久化后再开放正式写请求。 |

不改 `/agent`、`POST /conversations/{id}/runs`、审批 API、HTTP 模式、Run 状态、数据库结构或 MCP 目录。不引入新依赖、配置、通用图框架、Checkpoint、Replay、异步调度、后台等待或自动重试。

## 2. 为什么在这里停下

当前 [HTTP 执行入口](../../internal/httpapi/agent.go)只接受 `auto` 和 `documents`。[持久化 Run](../../internal/httpapi/runs.go) 在 `StartRun` 后只有成功收尾和失败收尾两条路径；[数据库约束](../../internal/store/migrations/0001_core.sql)也没有等待态。第二阶段手工审批单又没有 Run 归属。

如果第三阶段先创建独立审批单，进程可能在关联 Run 之前退出，之后无法证明该单批准了哪个 Run。若把等待当作正常 `Result`，原处理器还会写入助手消息并标记成功。因此本阶段把“需要审批”定义为图的独立结果，不是错误、最终答案或落库状态。

## 3. 图与数据流

```text
START -> classify
          ├─ auto        -> auto_analyze -> auto_research -> auto_answer -> END
          ├─ documents   -> doc_analyze  -> doc_retrieve  -> doc_answer  -> END
          └─ issue_draft -> issue_analyze -> assess_risk
                                              ├─ 信息不足 -> clarify       -> END
                                              └─ 合法提案 -> approval_gate -> END
```

![第六周第三阶段 Eino 无环工作流](../diagrams/week6-stage3-workflow.png)

图 3-1：当前 `compileWorkflow` 的无环拓扑。节点标注输入输出类型；`classify` 与 `assess_risk` 只做条件分流，不转换数据；未选分支不执行，所有可执行路径到达同一 `END`。

### 3.1 装配与分类

1. [Agent 构造](../../internal/agent/chain.go)保持 `New`、`NewWithMCP` 签名不变。包内 `newAgent` 继续接收现有模型客户端及自动、文档两路 `toolInvoker`。用 `compileWorkflow` 构造 `compose.NewGraph[workflowInput, workflowOutcome]`，构造时编译一次，复用 `Runnable`，不在启动时访问模型、MCP 或数据库。
2. `AddLambdaNode` 注册业务节点，`AddEdge` 连接固定前后关系。`classify`、`assess_risk` 后只用 `AddBranch` 和 `compose.NewGraphBranch`，每次只选一个固定目标，不额外挂无条件边。未知类型或动作返回错误。逐一检查注册、连边、分支及 `Compile` 错误，装配失败禁止启动该 Agent。
3. 图自身无环，采用 `compose.WithNodeTriggerMode(compose.AllPredecessor)`。自动检索的有限循环仍由现有运行时负责。四条路径都必须能独立到达 `END`，一次调用只执行一个终点，未选分支不得执行。
4. `Agent.Run` 固定传 `auto`，`Agent.RunDocuments` 固定传 `documents`，保留各自的问题校验、Context 与 `authorizeRun` 行为。新增包内 `prepareIssueDraft` 固定传 `issue_draft`，按第 3.5 节复查。没有 HTTP、CLI、MCP 或模型工具入口。禁止从问题、摘要、模型 JSON 或任意工具名构造节点名称。

Eino `v0.9.23` 的分支条件只选目标，不转换数据。分支条件与所有候选下游必须能接收同一上游输出。用节点适配原函数签名，不用 `any` 或运行时猜测载荷类型：

| 节点 | 输入 → 输出 | 适配与分支约束 |
| --- | --- | --- |
| `START → classify` | `workflowInput → workflowInput` | 只含内部任务类型和规范化问题。条件只读任务类型，不调用模型。 |
| `auto_analyze` | `workflowInput → runState` | 取问题，依次执行 `prepareAnalysis`、`callModel`、`parseAnalysis`。 |
| `auto_research` | `runState → runState` | 复用 `ToolLoopRuntime.run`。 |
| `auto_answer` | `runState → workflowOutcome` | `prepareAnswer`、`callModel` 后包装 `parseAnswer` 的 `Result`。 |
| `doc_analyze` | `workflowInput → documentRunState` | 取问题传给 `analyzeDocumentQuestion`。 |
| `doc_retrieve` | `documentRunState → documentRunState` | 复用 `searchDocumentEvidence`。 |
| `doc_answer` | `documentRunState → workflowOutcome` | 包装 `answerDocumentQuestion` 的 `Result`，保留合法拒答。 |
| `issue_analyze` | `workflowInput → issueDraftState` | 只传递已验证的类型化动作、可选业务参数及用量，不传原始回复。 |
| `assess_risk` | `issueDraftState → issueDraftState` | 固定风险规则，条件只根据已验证动作选择终点。 |
| `clarify`、`approval_gate` | `issueDraftState → workflowOutcome` | 分别构造 `need_input`、`approval_required`，与两个只读终点使用同一输出类型。 |

### 3.2 两条现有只读路径

| 分支 | 复用节点 | 必须保持的行为 |
| --- | --- | --- |
| `auto` | `prepareAnalysis`、`callModel`、`parseAnalysis`；`ToolLoopRuntime.run`；`prepareAnswer`、`callModel`、`parseAnswer` | 不增加分类模型调用。无工具且首次决策直接回答时为 3 次模型调用，最多 6 次工具、8 轮决策、10 次模型调用。保留 `continue`、达到上限后回答、成功工具快照与计量规则。 |
| `documents` | `analyzeDocumentQuestion`、`searchDocumentEvidence`、`answerDocumentQuestion` | 分析成功后固定检索一次。无候选时直接拒答，共 1 次对话调用；有候选时再回答，共 2 次。保持证据不足、引用三元组、裁剪边界与损坏结果分类，不回退自动模式。 |

- 直接把现有函数组合为图节点，复用[自动决策循环](../../internal/agent/tool_loop_runtime.go)和[文档处理函数](../../internal/agent/document_chain.go)，不在节点中再调用 `Agent.Run`、`RunDocuments` 或重跑整条链。
- 生产继续经过[既有分发器](../../internal/agent/mcp_tools.go)：文档和 Issue 查询仅经 MCP，时间、Git、日志仍在本地。保留身份复查、外发许可、远端结果校验、准备阶段有限恢复及进入 `tools/call` 后不重放。不得因图执行失败再次调用同一工具或改走本地。
- 不扩展 `ToolDecision` 或模型可见的只读目录。`auto` 仍先检查工具上限：额度内 `call_tool/create_issue` 按未知工具失败，不生成最终回答；已执行 6 次工具后，第 7 个调用意图无论工具名均忽略，按原规则回答。两者均不得改道草拟。回答中的“已经批准”不是控制指令。`documents` 的 `search_query` 只能用于文档检索。

### 3.3 草拟与审批节点

`issue_analyze` 只调用一次现有 `llm.Client.Chat`。使用独立的固定系统指令，用户问题放在 user 消息中。不得附带身份、审批人、历史审批、工具目录或检索结果。要求模型只提出一项明确创建需求；请求含糊、信息不足、仅询问如何创建或包含多项独立写操作时返回 `need_input`。

合法模型输出二选一：

```json
{"action":"propose_issue","arguments":{"title":"合成示例","description":"合成问题描述","kind":"bug"}}
```

```json
{"action":"need_input"}
```

1. `structuredoutput.DecodeIssueDraft` 参照 [decodeDocumentInto](../../internal/structuredoutput/document.go)：先检查传入的 `llm.Reply.Content` 原文不超过 64 KiB（空白和围栏计入，不是供应商整个 HTTP 响应），再检查 `utf8.ValidString`，最后复用 [decodeInto](../../internal/structuredoutput/decode.go) 的单围栏、单对象、全层重复键和顶层精确字段检查。不改 LLM 客户端和已有解码器。
2. `strictReason` 可能包含未知或重复键名，`StageError.Error()` 又会格式化底层错误。草稿解码失败只返回零值和固定安全文案，按类别仅包装 `ErrInvalidJSON` 或 `ErrInvalidSemantics`；禁止直接返回、拼接或用 `%w` 保留原始解码错误。
3. `structuredoutput` 只解析 `action` 与 `arguments`（非指针 `json.RawMessage`），不依赖 `tool`、`store`、`auth` 或 `agent`。`need_input` 必须省略 `arguments`，显式 `null` 不等于省略；`propose_issue` 必须带单个对象。缺失或未知动作、混合输出及动作与参数不匹配均拒绝。
4. `agent` 仅在 `propose_issue` 时将原始参数对象直接交给第二阶段的 [tool.ParseCreateIssueArguments](../../internal/tool/create_issue.go)，取得 `tool.CreateIssueArguments`。不重编码、不修剪原文、不复制校验规则：最多 8 KiB、有效 UTF-8、仅允许 `title`、`description`、`kind` 三个精确必填字段，标题和描述非空白、无 NUL，分别最多 200 个字符、4096 字节，类型仅 `bug` 或 `requirement`。禁止调用会发号的 `tool.PrepareCreateIssue`、`store.NewCreateIssueRequest`，不注入审批 Store、随机源或 Issue 写入依赖。
5. `assess_risk` 只接受已验证的内部动作。信息不足进入 `clarify`，不制造空草稿。任何合法创建提案由服务端固定为 `create_issue` v1、高风险、必须人工审批。模型不能提供工具版本、风险级别、`approved`、审批人、目标地址、租户、用户、编号或有效期。未知动作、矛盾字段直接失败，不降级为普通回答。
6. `approval_gate` 只构造待申请的类型化数据：工具名、版本、风险、本团队本地 Issue、目标必须不存在、标题、描述、类型、`open` 和未指派。目标编号尚未分配，不能宣称已查验目标空闲。该节点没有批准、拒绝、落库、签发凭证或写工具依赖。到这里立即结束，不再让模型生成“已提交”或“已创建”的答复。

本阶段验证的是服务端对合法提案一律要求审批，不承诺模型能准确理解每个自然语言请求。后续审批人必须看到并核对完整提案；任何“用户已经同意”的文字均不构成批准。

### 3.4 图结果与后续交接

| 内部结果 | 允许携带 | 禁止行为 |
| --- | --- | --- |
| `answered` | 现有完整 `agent.Result`，用量只取 `Result.Usage`。`auto` 的 `DocumentAnswer` 必须为 `nil`，`documents` 必须非 `nil`（含合法拒答）。 | 不带草稿或澄清原因；只读入口只能接收这一类。 |
| `need_input` | 固定原因及本次模型用量（可为 `nil`） | 不带 Issue 参数、审批号、助手消息或写入结果。 |
| `approval_required` | 第 3.3 节完整高风险 v1 草稿及本次模型用量（可为 `nil`） | 不带批准事实、`binding_hash`、操作 ID、Issue ID、审批号、凭证或写入成功的工具记录。 |

`workflowOutcome` 使用包内结果类型和三个互斥的指针载荷，类型与唯一非空载荷必须一致。草拟入口只接受后两类，两者各自在载荷内记录用量，不另设公共计量副本。交付前按入口校验，未知类型、缺失、混合、错误入口或文档元数据不匹配均返回错误及零值。禁止使用 `Result{}` 加 `nil` 表示等待，也不把草稿填入 `Answer`、`Analysis.Summary`、`ToolCalls` 或 HTTP 错误。

后续持久化协调方必须从已认证的申请路径取得指定审批人和 Run 归属，先处理幂等，再一次性确定并保存完整执行参数与审批绑定。不能由图调用本机 `POST /approvals`、复用手工审批单，或自行猜测审批人。这里仅约定交接数据，不提前确定第四阶段 API 或迁移。

### 3.5 草拟入口的两次复查

`prepareIssueDraft` 按调用接收 `tool.IdentityRechecker`，只在调用栈中使用，不存入 Agent、图状态、Prompt 或全局变量。

1. 参照 [Run 问题约束](../../internal/httpapi/runs.go)校验有效 UTF-8、无 NUL、去首尾空白后 1～4000 个字符。检查 Context、`authorizeRun` 和 `auth.OperationRequestCreateIssue`，从可信身份保存原 `UserID`、`Membership.TenantID`。缺失身份或复查依赖、角色不足均在模型调用前拒绝，不回退默认团队。
2. **Invoke 前**执行第一次 `Recheck`，精确核对原用户和团队，用 `auth.WithIdentity` 构造新 Context，按最新角色重新检查上述两项权限。成功后只用新 Context 调图；失败时零模型调用。
3. **交付前**仅在 `Invoke` 成功且载荷合法后执行第二次 `Recheck`，`need_input`、`approval_required` 均须复查。仍与原始两个身份键比较，重新注入身份并检查两项权限，最后检查 Context。任何失败都丢弃结果和用量。图执行或结果校验失败直接返回原错误，不再复查、重试或覆盖错误。

两次复查前后都检查请求取消和超时。沿用 [IdentityService.Recheck](../../internal/auth/identity.go) 的语义：只更新当前账号、成员和角色快照，不重新验签、不延长原凭证期限，不把复查视为后续写入授权。

## 4. 失败路径与运行约束

| 场景 | 行为 |
| --- | --- |
| 问题非法、已取消、未认证或角色不足 | 调用模型前终止，保留原错误分类。禁止向错误文案写入原问题。 |
| 草拟复查失败 | 区分账号禁用或失效、成员移除、角色不足、身份数据不一致与查询故障。跨用户、跨团队视作身份数据异常，不能切换身份。保留 `auth.ErrIdentityOperation` 与父请求取消、超时的区别，不能将内部故障一律报为权限不足。 |
| 现有分析、决策、工具或回答失败 | 保留 `StageError` 的 `Stage/Op`、`errors.Is/As` 及 HTTP 映射，失败不交付部分结果；沿用原 Run 失败收尾。 |
| 草拟模型或计量失败 | `analysis/model`，保留模型、计量或 Context 错误分类，不能继续解码。 |
| 草稿结构、动作或业务参数非法 | 结构错误为 `analysis/decode` + `structuredoutput.ErrInvalidJSON`；动作或参数组合非法为 `analysis/validate` + `structuredoutput.ErrInvalidSemantics`；纯参数解析失败为 `analysis/validate` + `tool.ErrInvalidArguments`。用 `errors.As` 取 `StageError`、`errors.Is` 判安全哨兵。 |
| 伪造审批、未知分支或错误结果组合 | 在对应边界拒绝，不能解释为 `need_input`、改走只读或额外调用模型修复。 |
| 外发未批准、远端证据损坏、MCP 断连 | 保留原权限、协议或依赖错误；不伪装成空结果、拒答或审批申请。 |
| 请求取消、局部超时、图编译或执行异常 | 继承原 Context，在外部调用前后和交付结果前检查。局部超时不冒充整请求到期；装配错误不回退旧链，执行错误不重跑图。 |
| 历史 Run 幂等重放 | `StartRun` 命中后沿用原重放逻辑，不进入图，不增加模型、MCP、审批或 Issue 写入次数。 |

- 仅编译产物和只读依赖可跨请求共享。状态按调用创建，沿用快照深拷贝、原始输出清理及 `addUsage` / `finalUsage`；缺失计量保持 `nil`，负数或溢出拒绝。禁止通过包级可变变量、回调历史或缓存保存图输入、身份、草稿、Token。
- 图输入、结果、草稿解码值及中间草稿状态提供固定脱敏的 `String`、`GoString`。不输出 Eino 原始节点输入、输出或底层错误全文。固定节点名，不将问题、标题、描述、模型字段名、工具参数、审批内容及凭证拼入错误、日志或测试失败提示。测试只记录节点顺序、次数和安全分类。

## 5. 拟改动文件

| 文件 | 职责 |
| --- | --- |
| `internal/agent/chain.go`、`internal/agent/document_chain.go` | 统一编译和调用入口，保留原公开签名、模型计量、阶段错误与文档业务函数。 |
| 新增 `internal/agent/workflow.go` | 输入、结果、互斥校验、图装配、固定路由与只读节点适配。 |
| 新增 `internal/agent/issue_draft.go`、调整 `internal/agent/prompts.go` | 草拟入口、两次复查、专用提示、调用 `tool.ParseCreateIssueArguments`、确定性风险与审批节点；不改原只读提示内容。 |
| 新增 `internal/structuredoutput/issue_draft.go` | 严格解码、动作与原始参数组合校验、固定安全错误及格式化脱敏；不解析业务字段。 |
| `README.md`、本文 | 实施后同步真实图、调试入口、调用次数与尚未开放的能力。 |

测试集中到第 6 步：

- 新增 `internal/agent/workflow_test.go`、`internal/agent/issue_draft_test.go`、`internal/structuredoutput/issue_draft_test.go`。调整 [newDocumentChainAgent](../../internal/agent/document_chain_test.go)，由直接替换 `a.documents` 改成 `newAgent(t.Context(), client, newTestExecutor(nil), invoker)`，保留不同执行器，走同一生产编译函数。
- 补 `internal/httpapi/agent_test.go`、`internal/httpapi/runs_test.go` 的入口隔离和重放用例。在 `cmd/server/mcp_research_integration_test.go` 增加独立只读测试及双表探针，复用原双进程和隔离库助手，不另建进程管理框架。

不改 `go.mod`、`go.sum`、启动参数、HTTP 生产代码、MCP 实现、Store、工具解析器及迁移。若发现现有契约无法满足需求，先报告差异，等待确认。

## 6. 测试与验收

| 分组 | 必须验证 |
| --- | --- |
| 图真实执行 | `TestWorkflowDebugFlow` 通过实际 `Compile` 和 `Invoke` 执行 `auto`、`documents`、`need_input`、`approval_required` 四条路径。观察节点顺序、唯一终点及未选分支零调用；另测未知路由、空载荷、混合载荷、错误入口和 `DocumentAnswer` 不匹配。 |
| 自动问答 | 直接回答、`continue`、单工具、文档加 Issue、工具与决策上限、未知工具、失败后无最终回答。比较调用顺序、模型请求数、用量、返回结构和工具快照。 |
| 文档问答 | 命中、无结果、证据不足、裁剪后非法引用、远端证据非法、外发拒绝；仍只检索一次，不能进入自动决策或草拟。 |
| 解码和脱敏 | `structuredoutput` 的 `TestDecodeIssueDraft` 覆盖含围栏 64 KiB 与多 1 字节、非法 UTF-8、多值、未知键、大小写变体、顶层及嵌套重复键、非法动作、缺失与显式 `null`。用恶意键名与正文标记检查解码错误及解码值；在 `agent` 整图测试中检查 `StageError`、图输入输出和草稿，在 `httpapi` 检查只读请求日志。断言错误分类稳定、日志及 `%v`、`%+v`、`%#v` 不泄露。 |
| 草拟分流 | 整图拿到有效 `bug`、`requirement` 类型化草稿及不带参数的澄清。验证原始参数 8 KiB 与多 1 字节（含对象内空白）、多字节标题与描述临界值、空白、NUL、非法类型、额外字段、伪造批准、用量缺失或非法。断言第 4 节各类错误，无二次模型修复。 |
| 两次授权 | `TestIssueDraftAuthorization` 检查问题边界、缺失身份或复查器、Viewer。两种成功结果均用屏障和计数验证「复查 → 一次模型 → 复查 → 交付」。分别注入跨用户、跨团队、降级、移除、禁用、查库错误、取消和超时；首次失败零模型，末次失败零结果和用量，图失败不做末次复查。 |
| 并发隔离 | `TestWorkflowConcurrentIsolation` 在同一 Agent 上跨两个团队混合并发执行四条路径，检查身份、复查器、结果、用量、草稿和快照不串用。使用确定性同步，不靠休眠碰时序。 |
| HTTP 与持久化 | `TestWorkflowHTTPBoundary` 覆盖两个既有入口拒绝未开放模式和审批参数；分别验证 `auto` 额度内拒绝 `create_issue` 和第 7 次忽略后回答。验证成功、失败、重放、单条日志和 `Stage/Op`。无模型时执行接口仍为 `503`，手工审批仍独立可用。 |
| 真实依赖 | 复跑 API/MCP 双进程、登录、文档与 Issue 联查、重启和中断、Run 查询与重放。新增 `TestWorkflowReadOnlyBoundary` 单独核对两张表的写尝试及快照。 |

### 6.1 零写入的两类证据

1. **包内草拟**：同包测试从 `prepareIssueDraft` 走真实图，合法输出恰好一次模型调用，零检索、零工具执行、零最终回答调用。结合依赖计数、生产装配与调用链检查确认没有发号、审批创建或 Issue 写入路径。不能用“全部拒绝”或 HTTP 只读测试代替草拟正例。
2. **只读进程**：`TestWorkflowReadOnlyBoundary` 使用独立隔离 schema，完成迁移、两团队 `SeedIssues` 和其他夹具后才开始观测。现有 `TestMCPResearchDebugFlow` 的 `both_teams_success` 中还会写入第二批夹具，不能从首批种子后跨该写入窗口累计；`researchResources` 也未覆盖 `approvals`。
3. 参照 [approvalWriteProbe](../../cmd/server/approvals_integration_test.go) 的语句级 `BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE` 触发器，为 `approvals`、`issues` **各设独立序列**，捕获零行写入和回滚写尝试。默认序列用 `CASE WHEN is_called THEN last_value ELSE 0 END` 计数。依次对两表执行零行 `UPDATE` 作阳性对照，验证计数从 `(0,0)` 到 `(1,0)` 再到 `(1,1)`，此时取计数与快照基线。按稳定唯一键排序，采用 `coalesce(jsonb_agg(...), '[]'::jsonb)` 兼容空表，不打印快照内容。
4. 分别执行只读成功、失败、Run 重放，核对模型和工具调用次数、两表各自的写尝试增量为 0 且快照不变。另跑 `TestApprovalDebugFlow`：手工审批应实际写 `approvals`，只要求 `issues` 零写入，不与只读窗口混用。

对话和 Embedding 使用确定性 HTTP Fake，不用 Fake 判断真实模型语义质量。数据库探针仅证明被测进程路径，不代表内部草拟已对外开放或具备审批恢复能力。

## 7. 实施步骤

第 1 至 5 步只做生产改动和已有验证，新增及调整测试统一在第 6 步交付。每步汇报文件、实际验证、失败和待补项，停等 Owner 明确确认。

| 步骤 | 交付 | 检查与待补项 |
| --- | --- | --- |
| 1 | 复核 `362370f` 及现有调用计数，完成专用草稿解码、原始参数保留与安全错误。 | 跑既有基线和结构化输出测试，核对包依赖；记录动作组合、字节边界、恶意键名及脱敏待补。 |
| 2 | 在 Agent 中接入纯解析器，完成草拟模型请求、风险判断、审批分流和互斥结果。 | 构建 Agent 并复跑已有模型与工具测试；核对无发号、无写入依赖，记录计量、错误和载荷待补。 |
| 3 | 按第 3.1 节类型表适配只读节点，装配单张 Eino 图及两个条件分支。 | 检查每条边的类型和装配错误处理，构建并运行已有测试；记录四条路径、唯一终点、并发与调用次数待补。 |
| 4 | 将 `New`、`NewWithMCP`、`Run`、`RunDocuments` 接入同一图，完成包内草拟入口和两次复查，移除旧顶层编译路径。 | 构建生产程序，跑 HTTP、MCP 和 Run 既有回归。旧夹具仍引用 `a.documents`、`compileDocumentChain`，Agent 测试编译失败须如实记录，第 6 步修正，不留生产旁路。 |
| 5 | 复核权限、超时、错误分类、计量、脱敏和装配，更新实际运行说明。 | 复跑可执行的既有进程用例，核对只读与手工审批调用链；记录两次复查、入口隔离、双表探针和日志待补。 |
| 6 | 适配旧夹具，补齐第 6 节的单元、并发、HTTP 和双表探针测试，实际执行第 8 节命令。 | 逐名核对结果，回填实测证据、限制和八维度自检；正式审查另等安排。 |

## 8. 验证命令

以下是实施时的验证要求，不是已执行记录。根目录执行，每次停等后重新设置变量，逐条记录退出码、命中用例及失败原因。第 1 步先确认现有基线；第 6 步执行全部命令。未补齐测试或仍有夹具编译失败时不得验收。

### 8.1 基线与生产调用链

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
FAKE_ENV=(
  GOTOOLCHAIN=local GIT_REPOSITORY_REAL_TEST=0 DOCUMENT_IMPORT_REAL_TEST=0
  DOCUMENT_SEARCH_REAL_TEST=0 AGENT_DOCUMENT_SEARCH_REAL_TEST=0 DOCUMENT_QUALITY_REAL_TEST=0
)
git status --short --branch
git log -2 --oneline
rg -n 'compose\.New(Graph|Chain)|compileDocumentChain|compileWorkflow|prepareIssueDraft|AddBranch' internal cmd -g '*.go' -g '!*_test.go'
rg -n '\b(ParseCreateIssueArguments|PrepareCreateIssue|prepareCreateIssue|NewCreateIssueRequest|CreateApproval|DecideApproval|createIssueTx|commitCreateIssue|reconcileCreateIssue)\b' internal cmd -g '*.go' -g '!*_test.go'
env -u GOROOT GOTOOLCHAIN=local "$GO" list -mod=readonly -f '{{.ImportPath}} {{.Imports}}' ./internal/structuredoutput ./internal/agent
```

核对生产调用链，不以搜索命中数代替审查。现有手工审批仍可发号、建单及决定；新图只允许调用纯参数解析器，不得连接这些操作或 Issue 写入原语。接入后确认两个构造入口共用单图，旧顶层 Chain 不再可达，`structuredoutput` 不反向依赖业务包。

### 8.2 既有无库回归

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./internal/structuredoutput ./internal/agent ./internal/httpapi ./internal/mcpclient ./internal/tool -count=1 -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/agent \
  -run '^Test(Agent(EndToEndToolLoop|UnknownToolFails|IgnoresToolCallAfterToolLimit|DecisionLimitReachedWithContinues|ToolLimitReachedAfterSixCalls|MissingUsageReturnsNil|UsageOverflowFails)|RunDocuments(AndAutoConcurrentIsolation|Cancellation))$' \
  -count=3 -v -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/httpapi \
  -run '^Test(MCPAgentDebugFlow|ApprovalHTTP(Gate|StrictInput)|CreateRunReplay(Succeeded|Running|Failed))$' \
  -count=3 -v -timeout=10m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/structuredoutput ./internal/tool \
  -run '^Test(DecodeRejectsMalformedJSON|PrepareCreateIssue(Bounds|IdentityAndRandomness))$' \
  -count=3 -v -timeout=10m
```

### 8.3 第 6 步新增无库定向测试

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./internal/agent ./internal/structuredoutput ./internal/httpapi \
  -run '^Test(WorkflowDebugFlow|IssueDraftAuthorization|WorkflowConcurrentIsolation|DecodeIssueDraft|WorkflowHTTPBoundary)$' \
  -count=3 -v -timeout=10m
```

### 8.4 无库全量与静态检查

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly ./... -count=1 -timeout=25m
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=0 \
  "$GO" test -mod=readonly -race ./... -count=1 -timeout=30m
env -u GOROOT GOTOOLCHAIN=local "$GO" vet -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" build -mod=readonly ./...
env -u GOROOT GOTOOLCHAIN=local "$GO" mod verify
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
git diff --cached --check
git status --short
```

### 8.5 带库回归与只读边界

沿用[第二阶段验收](week6-stage2-approvals.md)的回环测试库、随机隔离 schema 和 `public.vector 0.8.7` 预检。只用明确导出的专用 `DATABASE_TEST_URL`，不输出 DSN、不读取开发 `.env`、不迁移开发库。预检不通过即停止带库验收。

```bash
: "${DATABASE_TEST_URL:?需要显式设置专用本机测试库}"
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly ./cmd/embedding-smoke \
  -run '^TestPgvector(RoundTripAndRanking|PreservesPublicObjects)$' -count=1 -v -timeout=2m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegrationApprovals$' -count=3 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./internal/store \
  -run '^TestIntegrationCreateIssue$' -count=3 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^(TestApprovalDebugFlow|TestApprovalLongTenantIDs)$' -count=1 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^(TestTeamMembershipManagementDebugFlow|TestIntegrationBusinessAuthorization)$' \
  -count=1 -v -timeout=10m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^(TestMCPResearchDebugFlow|TestMCPRecoveryDebugFlow|TestIntegrationDocumentAnswerAfterRestart)$' \
  -count=1 -v -timeout=15m
```

仅第 6 步新增只读双表探针，单独运行：

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race ./cmd/server \
  -run '^TestWorkflowReadOnlyBoundary$' -count=1 -v -timeout=10m
```

带库全量：

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -p 1 ./... -count=1 -timeout=25m
env -u GOROOT -u DOCUMENT_QUALITY_REVIEW "${FAKE_ENV[@]}" PGVECTOR_TEST=1 \
  "$GO" test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m
```

逐名核对定向用例的 `=== RUN` 与最终 `--- PASS`，包括以下必测项：

- 无库既有 18 个、新增 5 个顶层用例各 3 次，`TestWorkflowDebugFlow` 每轮核对四条实际路径。
- 两项 pgvector 预检各 1 次；两个 Store 入口各 3 次，每轮各 11 组，审批另核对 `unique_conflict/hash_collision` 和 `retired_version`。
- 既有 7 个进程入口和新增只读入口各 1 次，核对长团队 ID 的 8 组、恢复的 `restart` 和 `interrupt`、两表阳性对照及各自的零增量。

定向入口或必测子场景缺失、`no tests to run`、Skip、失败均不能判通过，不能只看退出码或 `-list`。检查格式、未跟踪文件、子进程退出和隔离数据清理。分列 Fake、真实 PostgreSQL、进程、模拟故障、Skip 和未执行项。不得把基线回归、手工审批通过或图内的 `approval_required` 当作可恢复审批的验收。

### 第 1 步实施记录（2026-12-16）

- 复核基线 `362370f`；未修改 `0011`、审批 API、Run、HTTP 模式或 MCP。
- 新增 `internal/structuredoutput/issue_draft.go`：
  - `IssueDraft` / `DecodeIssueDraft`；
  - 复用现有 64 KiB、UTF-8、单围栏、单 object、全层重复键和顶层精确字段检查；
  - 只解析 `action` 与 `arguments`，不解析 title/description/kind；
  - `propose_issue` 必须带对象参数；`need_input` 必须省略参数，显式 null 拒绝；
  - 原始参数字节先复制保留，不重新序列化，交给后续 `tool.ParseCreateIssueArguments`；
  - 解码错误只保留 `ErrInvalidJSON` / `ErrInvalidSemantics` 固定分类，不拼接原始内容。
- 未接入 Agent、图、模型、HTTP、审批或 Issue 写入；没有新增依赖。
- 未新增正式测试（按方案第 6 步）；既有结构化输出、Agent、Tool、HTTP 测试通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go test ./internal/structuredoutput ./internal/agent ./internal/tool ./internal/httpapi`（无库） | 通过。 |
| `go vet ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 动作组合、64 KiB 边界、恶意键名、脱敏正式测试 | 第 6 步补。 |

未提交。第 1 步完成后停等 Owner 确认，不自动实施第 2 步。

### 第 2 步实施记录（2026-12-16）

- 新增 `internal/agent/issue_draft.go`：
  - `draftIssue` 只调用一次现有模型客户端，使用独立固定 system 指令；
  - 复用 `callModel` 的请求执行和计量累计，模型失败保留 `StageError`/Context 分类；
  - `structuredoutput.DecodeIssueDraft` 后只接受两个互斥动作；
  - `need_input` 返回 `IssueDraftClarification` 和用量；
  - `propose_issue` 把原始 `arguments` 直接交给 `tool.ParseCreateIssueArguments`，不重编码、不发号；
  - 合法提案构造 `IssueDraftApproval`，固定 `create_issue` v1、高风险、`local_issue`、目标必须不存在、`open`、未指派；
  - 结果类型 `issueDraftOutcome` 只有 clarification 或 approval 一个非空载荷，格式化脱敏；
  - 没有调用 `PrepareCreateIssue`、`NewCreateIssueRequest`、审批 Store 或 Issue 写原语。
- `prompts.go` 新增草稿专用提示，不携带身份、审批人、历史审批、工具目录或检索结果。
- 未接入 Eino 图、Agent 构造入口、`prepareIssueDraft` 或 HTTP；第 3～4 步实现。
- 未新增正式测试（第 6 步）；既有 Agent/结构化输出/Tool/HTTP 回归通过。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/agent ./internal/structuredoutput ./internal/tool ./internal/httpapi`（无库） | 通过。 |
| `go vet ./...` | 通过。 |
| `gofmt` / `git diff --check` | 干净。 |
| 草稿动作/参数边界、零发号、计量、脱敏正式测试 | 第 6 步补。 |

未提交。第 2 步完成后停等 Owner 确认，不自动实施第 3 步。

### 第 3 步实施记录（2026-12-16）

- 新增 `internal/agent/workflow.go`：
  - `workflowInput`（task + question）与三类互斥 `workflowOutcome`；
  - `classifyWorkflow` 只按内部任务类型分流，不调用模型；
  - `auto_analyze`、`auto_research`、`auto_answer` 复用现有分析、ToolLoopRuntime 和回答函数；
  - `doc_analyze` 增加接收 `workflowInput` 的适配，`doc_retrieve`、`doc_answer` 复用现有函数；
  - `issue_analyze` 复用第 2 步草拟函数，`assess_risk` 只接受单一合法动作，`clarify`/`approval_gate` 输出互斥结果；
  - 使用 `compose.NewGraph`、`AddLambdaNode`、`AddEdge`、`NewGraphBranch`，`classify` 和 `assess_risk` 两个条件分支；
  - `Compile` 固定 `AllPredecessor`，四条路径各有独立 `END`；
  - 节点装配错误全部返回，不静默回退旧链。
- 通过临时编译探针确认图可装配；探针已移除。正式四路径执行、未选分支零调用和类型错误测试留第 6 步。
- 图尚未被 `newAgent` 使用；第 4 步才替换顶层 Chain。
- 未新增 HTTP/Store/迁移/依赖，未发号或写入。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| 临时 `compileWorkflow` 装配探针 | 通过。 |
| `go test ./internal/agent ./internal/structuredoutput ./internal/tool ./internal/httpapi` | 通过。 |
| `go vet` / `gofmt` / `git diff --check` | 通过/干净。 |
| 四条路径真实 Invoke、唯一终点、未选分支零调用、并发测试 | 第 6 步补。 |

未提交。第 3 步完成后停等 Owner 确认，不自动实施第 4 步。

### 第 4 步实施记录（2026-12-16）

- `internal/agent/chain.go`：
  - `Agent` 只持有 `compose.Runnable[workflowInput, workflowOutcome]`；
  - `newAgent` 改为一次 `compileWorkflow`，旧自动 Chain 和文档 Chain 编译路径不再存在；
  - `Run` 固定传 `auto`，只接受 `Answered`；
  - `RunDocuments` 固定传 `documents`，只接受 `Answered`。
- `internal/agent/document_chain.go`：
  - `RunDocuments` 接入图；
  - 删除旧 `compileDocumentChain` 顶层装配函数。
- `internal/agent/issue_draft.go`：
  - 新增包内 `prepareIssueDraft`；
  - 问题去首尾空白后 1～4000 字符、UTF-8、无 NUL；
  - Invoke 前第一次 `Recheck`、精确核对原用户/团队、重新注入身份并检查两项权限；
  - Invoke 后只接受 `need_input` / `approval_required`；
  - 交付前第二次 `Recheck`，失败丢弃结果和用量；图失败不重试、不二次复查；
  - 新增 `ErrInvalidIssueDraftQuestion`、`ErrIssueDraftIdentityChanged`。
- 修复装配后发现的问题：`validWorkflowQuestion` 的 NUL 条件写反，导致合法问题被 `classify` 拒绝；已修正并由 HTTP 回归捕获。
- 未新增 HTTP/Store/迁移/审批调用；未发号、未写 Issue。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/httpapi`（无库） | 通过；自动问答经新图执行。 |
| `go test ./internal/structuredoutput ./internal/tool` | 通过。 |
| `go test ./internal/agent` | 编译失败：旧 `document_chain_test.go` 仍引用 `a.documents` 和已删除的 `compileDocumentChain`，按方案第 6 步适配。 |
| `go vet ./...` | 因同一旧测试夹具编译失败，第 6 步修复后再跑。 |
| `gofmt` / `git diff --check` | 干净。 |
| 草拟两次复查、图四路径、真实进程/双表探针 | 第 6 步补。 |

未提交。第 4 步完成后停等 Owner 确认，不自动实施第 5 步。

### 第 5 步实施记录（2026-12-16）

- 权限复核：`Run` / `RunDocuments` 保留 `authorizeRun`；`prepareIssueDraft` 在模型前后均检查 `OperationRunAgent` 与 `OperationRequestCreateIssue`，并核对原用户/团队。
- 超时与取消：图节点继续继承请求 Context；`prepareIssueDraft` 在模型前后、结果校验后检查取消/期限；第二次复查失败丢弃结果和用量。
- 错误分类：模型、解码、参数校验保留 `StageError` 和 `errors.Is`；图输出入口增加 `workflowOutcome.validate`，拒绝错误入口或混合载荷。
- 计量：`draftIssue` 只使用一次模型调用和 `finalUsage`；缺失 usage 保持 nil，不构造部分总量。
- 脱敏：`workflowInput`、`workflowOutcome`、`IssueDraftApproval`、`IssueDraftClarification` 均提供固定 `String`/`GoString`；提示词不含身份、审批人、历史审批、工具目录或检索结果。
- 装配边界：生产构造器只编译一张图；`Run`/`RunDocuments` 不再引用旧 Chain；`issue_draft` 没有 HTTP/CLI/MCP 入口，不创建审批单、不发号、不写 Issue。
- `README.md` 更新为单图、auto/documents 路径和内部草稿停止点；明确草稿未对外开放。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `go build ./...` | 通过。 |
| `go test ./internal/httpapi ./internal/structuredoutput ./internal/tool` | 通过。 |
| `go test ./internal/agent` | 仍因旧 `document_chain_test.go` 引用已删除的 `a.documents`/`compileDocumentChain` 编译失败；按方案第 6 步适配。 |
| `go vet ./...` | 同一旧测试夹具编译失败，第 6 步修复后执行。 |
| `gofmt` / `git diff --check` | 干净。 |
| 两次复查、四路径、并发、双表探针正式测试 | 第 6 步补。 |

未提交。第 5 步完成后停等 Owner 确认，不自动实施第 6 步。

### 第 6 步实施记录

第 5 步后修正的三处行为已纳入回归：草拟的 NUL 约束不影响原有只读入口；草稿动作语义错误分类为 `analysis/validate`；结果交付检查完整字段、互斥载荷和文档元数据，草拟中间状态格式化脱敏。

本步只改测试和说明。`internal/agent/document_chain_test.go:39` 改为编译前注入独立执行器，保留原文档用例；新增 `workflow_test.go`、`issue_draft_test.go` 和 `internal/structuredoutput/issue_draft_test.go`。`internal/httpapi/agent_test.go:161` 与 `runs_test.go:53` 检查入口和失败重放；`cmd/server/mcp_research_integration_test.go:99` 增加独立隔离库双表探针。README 补充内部问题限制、错误分类与调试命令。生产接口、依赖和迁移未改。

#### 第 8 节实测

| 检查 | 结果与证据 |
| --- | --- |
| 基线与调用链 | `main@362370f`，上一提交 `5a3688e`。`New`、`NewWithMCP` 共用 `newAgent` 和单图编译；旧顶层 Chain 已移除。`structuredoutput` 的项目内依赖仅 `jsonstrict`。包内 `prepareIssueDraft` 没有外部入口，图内只调用 `ParseCreateIssueArguments`，未连接发号、审批或 Issue 写入原语。 |
| 无库 / Fake | 第 8.2 节 5 包、全量普通与全量 `-race` 直接执行退出 0。原夹具引起的 Agent 编译和 `vet` 失败已消除。无库模式下数据库和进程集成的 Skip 不计通过。 |
| 逐名定向 | 第 8.2 节原有 9 + 6 + 3 个入口及第 8.3 节新增 5 个入口均逐名核对，每个 `-race` 运行 3 次、PASS 3 次，无 Skip。`TestWorkflowDebugFlow` 每轮四条路径均执行并按顺序进入唯一终点。未配置模型的两个 HTTP 入口另跑 `-race` 各 1 次，均为 503。 |
| 图与草拟 | `auto` 直接回答 3 次对话；`documents` 空结果 1 次对话、1 次检索；`need_input` 和 `approval_required` 各 1 次对话、0 次工具。两类草拟均覆盖 8 种首次和末次复查失败、合法角色变化与交付顺序。共享 Agent 上两个团队同时走四条路径，合计 12 次对话、2 次文档检索。 |
| HTTP 和 Run | 两入口都拒绝未开放模式和审批参数。额度内写意图 502，`tool/execute`，无最终回答；6 次只读调用后忽略第 7 次写意图并回答，只留 6 条工具记录。失败重放不重复执行。每请求一条结束日志，不含合成敏感标记。 |
| PostgreSQL 17.12、`public.vector` 0.8.7 | 专用回环测试库预检 `TestPgvectorRoundTripAndRanking`、`TestPgvectorPreservesPublicObjects` 各 PASS 1 次。`TestIntegrationApprovals`、`TestIntegrationCreateIssue` 分别 `-race -count=3` 通过；补做逐名统计，两者每轮各 11 组均 PASS，包括 `unique_conflict/hash_collision` 和 `retired_version`。 |
| 真实进程 | 第 8.5 节已有 7 个进程入口和 `TestWorkflowReadOnlyBoundary` 定向 `-race` 均通过，无 Skip。覆盖长团队 ID 的 8 组、成员和业务权限、文档与 Issue 联查、文档答案重启、MCP 的 `restart` 和 `interrupt`。人工审批单独运行，确实创建与决定审批，Issue 写尝试增量为 0。 |
| 只读探针 | 两团队夹具完成后，零行更新对照依次为 `(0,0) → (1,0) → (1,1)`。`auto`、成功查询与重放、另一团队外发拒绝、`documents`、写意图拒绝、失败查询与重放 6 次检查中，`approvals`、`issues` 写尝试增量均为 `(0,0)`，整表快照不变。两次查询与重放均未增加对话或 MCP 调用。 |
| 带库全量 | 直接运行 `go test -mod=readonly -p 1 ./... -count=1 -timeout=25m` 和 `go test -mod=readonly -race -p 1 ./... -count=1 -timeout=30m` 均退出 0，26 个有测试的包均为 `ok`，无竞争报告。另一次普通全量详细输出中顶层 PASS 829（含 `FuzzSplit` 种子）、Skip 7、FAIL 0。 |
| 静态与清理 | `go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、两项 `git diff --check` 均退出 0；另查新增文件无行尾空白。全部命令结束后，目标测试进程、专用库测试 schema、其他数据库连接均为 0，`public.vector` 仍为 0.8.7。 |

**首跑与复测**：首次 HTTP 测试误将 `/agent` 的日志阶段字段也要求在 Run 日志中出现，实际 `finishFailedRun` 将阶段存入失败终态。改为分别验证 `/agent` 日志和 Run 保存、重放的 `tool/execute`。首次双表测试的通用 `restartErrorCode` 未收录 `MODEL_ACCESS_NOT_APPROVED` 文案，改用现有 MCP 用例的完整错误对象及字段数断言。两项均复跑通过，未改产品代码。辅助统计曾因本机 `awk` 正则、包数和 `FuzzSplit` 计数口径报错，不把统计管道退出码当作 Go 测试结果。

**验证边界**：API、MCP、登录和 PostgreSQL 使用真实进程或数据库；对话与 Embedding 使用确定性 HTTP Fake。复查错误、恶意输出、模型异常和提交确认丢失是故障注入，未实际断网。带库详细输出中 `TestRealDocumentImportAcceptance`、`TestRealDocumentSearchAcceptance`、`TestRealDocumentAnswerAcceptance`、`TestRealAgentDocumentSearchAcceptance`、`TestRealDocumentAnswerQuality`、`TestRealProjectGitReadOnly`、`TestDocumentQualityReviewArtifacts` 共 7 项因开关关闭或未提供评分材料 Skip。未验证真实模型语义、Ollama、其他 PostgreSQL 版本或人工评分。

#### 八维度自检（非正式审查）

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过。`gofmt -l cmd internal` 无输出，`vet` 通过。`internal/agent/document_chain_test.go:39` 注明图编译前注入的原因。 | 保留测试夹具与生产装配的边界。 |
| 逻辑正确性 | 通过。`internal/agent/workflow_test.go:46` 实测四条路径，`:106` 拒绝未知入口、空载荷、混合载荷及矛盾文档元数据。 | 保留节点顺序和结果双重校验。 |
| 异常处理 | 通过。`internal/agent/issue_draft_test.go:26` 区分模型、解码、语义及业务参数失败；`internal/httpapi/runs_test.go:53` 复核失败分类与重放。 | 继续分别核对错误链和对外安全分类。 |
| 性能问题 | 通过。`internal/agent/chain.go:188` 只在构造时编译；`cmd/server/mcp_research_integration_test.go:191` 按场景计数，两次重放均未重复调用依赖。 | 保留调用上限和增量断言，未做吞吐压测。 |
| 并发安全 | 通过。`internal/agent/workflow_test.go:160` 用首轮请求屏障强制同图八路并发，三轮 `-race` 核对身份、参数、结果及计量。 | 保留确定性同步，不依赖休眠。 |
| 安全性 | 通过。`internal/agent/issue_draft_test.go:125` 验证两次身份复查，`internal/structuredoutput/issue_draft_test.go:10` 检查错误链脱敏，`internal/httpapi/agent_test.go:161` 检查模式、审批参数和日志。 | 保持草拟仅包内可调用，审批需求不表示已批准。 |
| 可维护性 | 通过。`internal/agent/chain.go:177` 组合现有执行器，`internal/agent/workflow.go:237` 集中装配；未增加公开测试注入 API。 | 继续复用原工具循环和纯参数解析器。 |
| 可测试性 | 通过。`cmd/server/mcp_research_integration_test.go:99` 的双独立序列经阳性对照验证可捕获零行写入，另比对稳定排序的快照。 | 保持内部草拟正例、只读探针和手工审批写入窗口分离。 |

第 3 阶段实施到此结束，等待 Owner 安排正式审查。未提交，不提前实施第 4 阶段审批暂停与恢复、第 5 阶段写操作可靠性与结果核对或第 6 阶段整周验收。
