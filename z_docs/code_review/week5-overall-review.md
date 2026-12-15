# 第五周整体审查：MCP 工具服务

- 日期：2026-12-15。当前阶段：第五周第五阶段第 9 步。**复审通过**：初审 3 项 P1、5 项 P2 及提交后整周复查发现的 1 项 P1、2 项 P2 均已关闭。本周没有第六阶段，待 Owner 确认整周验收结果。
- 范围：第 1～5 节记录第五阶段提交 `473b7eb` 前的审查，覆盖 `b843835..6da3669` 和当时的第五阶段工作区。第 6 节记录对 `b843835..473b7eb`（6 个提交、87 个文件）的再次审查及授权修复后的验证。均排除无关 `.idea/.gitignore`。
- 前四阶段已提交：`4f3663b`、`709608a`、`2c2b029` 及修复 `81ff636`、`6da3669`。各阶段当时的审查和确认记录见[阶段索引](../plan/week5-stage5-acceptance.md#11-已实现基线与前置条件)。提交记录不代替整周确认。
- 历史：首次实施自检的带库普通、race、vet、构建和格式检查通过，但[首次自检](../plan/week5-stage5-acceptance.md#第-9-步首次自检2026-12-15历史记录)未证明关键断言有效。独立初审**未通过**：7 个反例未被旧断言拦住，另有观测与记录缺口。问题出在验收证据，未据此认定生产越权。

## 1. 初审问题与整改

以下简写的测试文件均位于 `cmd/server/`。本阶段只修改测试和文档，未改生产逻辑、HTTP 接口、依赖、迁移或权限矩阵。

| 优先级 | 初审问题 | 整改与复验位置 |
| --- | --- | --- |
| P1 | 两团队样本无法区分，单方成功不足以证明隔离。 | `mcp_research_integration_test.go:347`：两团队同编号、不同源文档和工单，分别批准版本及摘要；同一组进程分别跑临时、持久化、GET 和重放，按团队逐项对照。 |
| P1 | 关键词命中不能证明正确证据在正确轮次进入模型。 | `mcp_research_evidence_test.go:29`、`:69`、`:204`：从合成源、切分、版本和种子构造预期；解析 `user` 的有序记录，核对名称、参数、完整结果和角色。20 个正反例覆盖提前、遗漏、重复、交换、其他团队、重复键、混入 `system` 等。 |
| P1 | 直调成功未验正文，成员移除后任意错误都可能通过。 | `mcp_member_direct_test.go:32`、`:86`、`:106`：四角色逐次检查实际出站及完整结果；目标成员降级后沿用原凭证、原 Session 按新角色校验，移除后只接受唯一一次 `403 TENANT_ACCESS_DENIED`，请求后独立验签。11 个正反例拒绝空结果、错码和附带数据。 |
| P2 | 诊断可能输出敏感正文，请求及日志采集缺少上限。 | `mcp_research_evidence_test.go:132` 限制 1 MiB、当轮比较、不留请求历史；`mcp_member_direct_test.go:32` 限制移除响应 4 KiB。`issue_integration_test.go:408`、`mcp_research_integration_test.go:393` 和 `cmd/mcp-server/main_integration_test.go:41` 限制子进程日志 1 MiB，退出后检查，超限报错。 |
| P2 | 第二工具拒绝与非法证据的失败分类、收尾和重放证据不足。 | `mcp_research_integration_test.go:269`、`:303`、`:509`、`:531`：两入口检查状态及安全错误，临时请求不落库，失败 Run 无部分成功数据；GET 校验原失败终态，重放逐字段一致。 |
| P2 | 累计计数不能证明实际顺序和重启后的每次准备。 | `mcp_research_integration_test.go:35`、`mcp_recovery_integration_test.go:185`：有界白名单事件序列，逐操作检查发现、目录、指定工具，单独核对停服、中断、同址恢复、重放。 |
| P2 | 成功轨迹、用量和资源只读缺少独立对照。 | `mcp_research_integration_test.go:442`、`:461`、`:520`：与独立预期比较 HTTP 和 Store 两端，检查完整/缺失计量、六表摘要及临时 Git 的 HEAD 和工作区。 |
| P2 | 自检、正式结论与进度描述矛盾。 | [README](../../README.md#整周验收状态)、[阶段方案](../plan/week5-stage5-acceptance.md)、[总计划](../plan/agent-v2-mainline-first-17-weeks.md#9-当前唯一下一步)与本报告分开记录历史、复审及尚待 Owner 确认的事项。 |

## 2. 运行证据

环境：Go `1.25.1 darwin/arm64`、MCP Go SDK `v1.9.1`、Git `2.39.5 (Apple Git-154)`、本机 PostgreSQL `17.12 (Homebrew)`、`public.vector 0.8.7`。本轮新建仅监听本机回环的临时集群，普通与 race 全量使用不同数据库和登录身份，进程夹具各自创建随机 schema。未用开发库或开发 `.env`。

真实依赖为 SDK/回环 HTTP、API 和 MCP 两个独立进程、Store/pgvector SQL 及临时 Git。`researchDialogue` 仅模拟对话脚本与计量，`documentAgentFake` 使用确定性非零向量。联合夹具 API 请求预算 10s、MCP 操作 5s、模型 2s、数据库 5s；不是生产默认超时。

| 场景及用例 | 本轮核验的事实 |
| --- | --- |
| 启动、目录与身份 | `TestMCPProcessLifecycle`、`TestMCPSelectedWireCatalog`、`TestSelectedCatalogBeforeAndAfterSDK`：生产目录恰好为 `search_project_docs`、`get_issue`、`list_recent_commits`、`search_error_logs`，Client 校验本次所选工具；API JWT 不能替代 MCP JWT。`TestIntegrationBusinessAuthorization` 另验本人私有范围。 |
| 联合成功 | `TestMCPResearchDebugFlow/auto`、`both_teams_success`：每次 5 轮对话，工具证据数分别为 0、0、1、2、2。每次回环出站顺序为发现、列目录、文档，再发现、列目录、Issue；一次查询向量，不含导入。两团队各执行 `/agent` 与 Run。计量完整的 Run 输入 50、输出 15、总计 65；无计量时 Store 为空且 HTTP 省略。 |
| 第二工具拒绝 | `second_tool_rejected`：两入口各 3 轮对话、文档与 Issue 各调用一次、一次向量查询，返回 `403 MODEL_ACCESS_NOT_APPROVED`，没有后续回答。未批准团队在文档调用即拒绝；另测另一团队的工单不存在、仓库不可用、日志无批准。 |
| 文档模式 | `documents` 只有 1 次文档检索、2 轮对话并保存来源；空候选 1 轮、无回答调用。`TestIntegrationDocumentAnswerAfterRestart` 覆盖两入口引用、无结果、证据不足及重启。`invalid_evidence` 是受控回环 SDK 服务，不冒充生产 Server：两个入口各 1 轮分析、1 次非法文档工具结果，均为 `502 AGENT_FAILED`，不进入回答。 |
| 真实成员变更 | 经登录 Admin 的 HTTP 添加、两次降级和移除。每个角色按文档、Issue、Git、日志各直调一次。Admin、Maintainer 均 4 成功；Developer 前 3 成功，日志拒绝；Viewer 4 拒绝。共 16 次，11 成功、5 次工具级 `PERMISSION_DENIED`，移除另验认证层 403。 |
| 本地与直调 | MCP 停服后 Agent 依次调用时间、Git、日志，代理增量 0。另用生产委派 Client 经代理调用 Git、Git、日志、文档、Issue、日志、日志，各 1 次；Developer 日志在委派前拒绝。文档、版本、分块、工单、仓库绑定、错误日志及临时仓库快照不变。 |
| 恢复、重放 | `TestMCPRecoveryDialRefused` 观测 2 次拨号拒绝；联合代理停服后文档、Issue 各仅发现 1 次。`interrupt` 在向量服务入口同步中断，发现、目录、文档各 1 次，失败不重发。同址重启后文档、Issue 各重新发现、列目录、调用 1 次。代理分支历史成功和失败 GET、同键重放对话/向量/MCP 增量均为 0。`restart` 直连只观测对话与向量零增量，不推断 MCP 次数。 |
| 分层故障 | `TestMCPRecoveryBeforeCall`、`TestMCPRecoveryWire`、`TestMCPNoRetryAfterCall`、`TestMCPLegacyDocuments` 区分准备重建、明确拒绝、结果未知、清理及旧协议。`TestCreateRunReplayRunning`、`TestCreateRunFinishFailure` 分别验证 409 和持久化未知不二次收尾，属组件测试。 |

## 3. 验证记录

命令与环境开关见[第五阶段方案第 8 节](../plan/week5-stage5-acceptance.md#8-验证命令与真实验收)。以最终代码复跑为准，不把早期自检、单纯列名或 Skip 计入通过。

- 调试阶段保留两次失败：`TestMCPResearchEvidence/valid` 的正例缺少固定摘要限定语；Admin 直调文档的断言误拒绝 SDK 自动附加的服务标识。分别核对 `internal/agent/prompts.go` 与锁定 SDK 的 `annotateServerInfo` 后，修正测试样例及合法元数据范围。额外业务数据仍须拒绝。没有修改生产逻辑。
- 最终源码：两库 pgvector 预检各 2 项通过；不带库全量普通及 race 退出码均为 0，数据库及双进程条件用例不计通过。`go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal` 通过。
- `-list` 命中 5 个定向入口。`cmd/server` 四个入口合跑 `-race -count=3`，12 次顶层执行、每轮 7 个进程子场景全部通过，无 Skip，耗时 73.596s。`cmd/mcp-server` 的 `TestMCPProcessLogLimit` 单跑三轮 race 通过。
- 精确匹配单跑 `TestMCPResearchEvidence` 的 20 个子用例和 `TestMCPMemberResult` 的 11 个子用例，31 项均通过；`auto`、`documents`、`invalid_evidence`、`second_tool_rejected`、`both_teams_success`、`restart`、`interrupt` 也分别独立启动并通过，均无 Skip。
- 带库全量普通和 `-race` 均按包串行、禁用结果缓存。两轮各 26 个测试包通过，顶层测试各 802 通过、7 跳过、0 失败，退出码均为 0；子用例不重复计数。未报告数据竞争。
- 两轮带库跳过项相同，不计通过：`TestRealDocumentImportAcceptance`、`TestRealDocumentSearchAcceptance`、`TestRealDocumentAnswerQuality`、`TestDocumentQualityReviewArtifacts`、`TestRealDocumentAnswerAcceptance`、`TestRealAgentDocumentSearchAcceptance`、`TestRealProjectGitReadOnly`。
- `git diff --check` 分别检查前四阶段提交范围、暂存区与工作区；另查 4 个未跟踪文件的行尾空白、末尾换行与冲突标记，均无异常。普通与 race 临时库清理后分别查得残留测试 schema 数和其他连接数均为 0，临时集群已停止，专用目录已清理。

## 4. 八维度复审

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `gofmt -l cmd internal` 无输出，`go vet` 通过。`mcp_research_evidence_test.go:69`、`mcp_research_integration_test.go:393` 分别注释证据解析和进程清理顺序。 | 保持进程编排与纯断言分文件维护。 |
| 逻辑正确性 | 通过 | `internal/agent/mcp_tools.go:49` 按工具分发；`both_teams_success`、`documents` 和 `mcp_research_integration_test.go:461` 核对团队、顺序、引用、计量和持久化快照。 | 保留同编号不同内容的双成功对照。 |
| 异常处理 | 通过 | `second_tool_rejected` 与 `invalid_evidence` 分别断言 403 和 502；`TestMCPCredentialAndBudgetClassification`、`TestMCPRecoveryWire`、`TestCreateRunFinishFailure` 覆盖预算、在途故障与收尾结果未知。 | 保留按失败阶段分类及不重复收尾的断言。 |
| 性能问题 | 通过 | `internal/mcpclient/client.go:219`、`:257` 最多两次准备、一次调用；`internal/mcpclient/transport.go:294` 限制响应。代理分支验证重放不增加调用。 | 按次发现和列目录仍有成本，不能据此推断负载性能。 |
| 并发安全 | 通过 | `internal/mcpclient/transport.go:246` 锁内标记发送状态，`mcp_research_integration_test.go:57` 锁内读写观测快照；`TestMCPConcurrentRecovery`、带库和无库全量 race 均通过。 | 保留并发恢复与按操作隔离的回归。 |
| 安全性 | 通过 | `internal/mcpserver/auth.go:39` 复查身份；`mcp_member_direct_test.go:106` 验证降级和移除；`TestIntegrationBusinessAuthorization`、`TestMCPProcessLogLimit` 及退出检查验证私有归属和日志边界。 | 保留原凭证复验，诊断只输出固定字段与计数。 |
| 可维护性 | 通过 | `internal/agent/mcp_tools.go:22` 复用本地执行器；`mcp_recovery_integration_test.go:185` 复用联合流程的观测断言。没有新增生产测试开关或恢复框架。 | 继续共用现有进程夹具和有界观测方法。 |
| 可测试性 | 通过 | `mcp_research_evidence_test.go:204`、`mcp_member_direct_test.go:173` 的 31 个子用例与 7 个进程分支均可单跑；故障通过向量服务入口同步触发。 | 保留精确单跑与反例，独立报告外部依赖和跳过项。 |

## 5. 结论与限制

第五阶段 9 步已完成，6 个测试文件和 4 份文档的改动见第 1 节。复审未发现必须继续修改的问题。结论限于本机真实回环 SDK/HTTP、双进程、隔离 PostgreSQL/pgvector、临时 Git 及 Fake 对话和 Embedding。未运行真实 Ollama、真实对话模型、项目业务仓库或人工质量评分；不据此推断其他数据库版本、跨机部署、数据库故障切换或旧 Run 透明续跑。

待 Owner 核对本地与 MCP 工具分界、两套 JWT、当前权限复查、重启只恢复新请求以及 Fake 的验证范围。尚未确认整周闭环，未推送、未进入第六周。

## 6. 提交后整周复查与修复（2026-12-15）

`473b7eb` 的既有测试通过，但额外探针发现以下三项问题，故当时暂不通过。经授权修复并复查，未发现剩余必改项。生产行为仅调整 MCP 客户端的响应校验和失败分类，不改公开 API、依赖、权限或重试次数。

| 优先级 | 问题与修复 | 复验证据 |
| --- | --- | --- |
| P1 | `internal/mcpclient/transport.go:375`、`:392` 在 SDK 解码前校验 `isError`，允许缺省或布尔值，拒绝 `null`、字符串和大小写变体。 | `internal/httpapi/mcp_debug_test.go:170`：只把真实回环成功结果的状态替换为 `null`，两个入口均返回 `502 AGENT_FAILED`，模型仅调用 2 次，工具只调用 1 次。临时请求不写 Run；Fake Store 仅失败收尾 1 次，阶段为 `tool`，无成功快照。 |
| P2 | `internal/mcpclient/transport.go:349` 保留旧协议初始化通知的入口错误，DELETE 清理仍不参与主错误分类。 | `internal/mcpclient/recovery_wire_test.go:116`：已知 401/403/500 保留分类，协议 403 和截断响应不误报认证错误；通知拒绝后无列目录、工具调用或重建。另用临时回环探针在初始化、通知、目录、调用四处分别注入四类错误，16 项均通过。 |
| P2 | `README.md:72`、`:624`、`:1063`、`:1228` 和 `.env.example` 统一批准、撤销与重启说明；`internal/config/mcp.go:64` 修正默认预算注释。 | 对照 `cmd/server/main.go:66`、`cmd/mcp-server/main.go:75` 及双进程测试 `cmd/server/mcp_research_integration_test.go:127`：只给 API 配置文档和 Issue 批准仍被拒绝。配置值未改。 |

**验证**：沿用第 2 节环境及第 5 节限制，重新创建本机隔离集群。旧版对照通过 Go overlay 仅换回 `473b7eb` 的 `transport.go`，14 个新增子用例中 8 个按预期失败（客户端 6 个、HTTP 入口 2 个）。修复版 14 项及 3 个既有 HTTP 对照逐个单跑通过，分组 `-race -count=3` 通过。故障注入使用真实回环 SDK、Fake 身份存储、业务存储和模型，不能视作真实数据库的非法结果写入实验。

- 不带库普通、race 全量各 639 个顶层测试通过、170 跳过。带库普通、race 全量各 26 个测试包、802 个顶层测试通过、7 跳过（同第 3 节）、0 失败。新增用例是子用例，不重复计入顶层数量。
- 三个测试库的 pgvector 预检各 2 项通过。四组定向 race 三轮共 12 次顶层执行、21 次双进程分支通过，无跳过；进程日志上限另跑三轮通过。各库残留测试 schema 和其他连接均为 0，集群已停止并清理。
- `go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal` 与 `git diff --check` 通过。没有执行真实对话模型、Ollama、人工质量评分或业务仓库验收。

**八维度复查**：

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过。格式与静态检查通过，`transport.go:390` 说明解码前检查的原因。 | 保留关键约束注释。 |
| 逻辑正确性 | 通过。`TestMCPAgentDebugFlow/null-agent`、`null-run` 均在工具阶段停止。 | 保留两个入口的独立断言。 |
| 异常处理 | 通过。`TestMCPRecoveryWire` 和 16 项注入验证状态与错误码配对。 | 保留协议 403 与认证拒绝的区分。 |
| 性能问题 | 通过。增加一次有界结果解析，`transport.go:294` 仍限 256 KiB，未增加网络请求。 | 保留响应上限，不据此推断负载性能。 |
| 并发安全 | 通过。解析状态局限于调用内，`transport.go:334` 在锁内记录首次失败；两轮全量 race 无报告。 | 继续按调用隔离。 |
| 安全性 | 通过。非法结果未进入后续回答或成功快照，`mcp_debug_test.go:204` 检查敏感日志。 | 保持拒绝非法响应且不回显正文。 |
| 可维护性 | 通过。沿用既有错误分类、回环夹具及进程装配，无新增依赖。 | 调整工具路由时同步维护批准与重启说明。 |
| 可测试性 | 通过。旧版对照能复现失败，修复后独立与整组复跑均通过。 | 保留反例、合法元数据与清理失败对照。 |
