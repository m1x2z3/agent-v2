# 第五周第三阶段代码审查：MCP 四工具与文档接入

- 审查日期：2026-12-14
- 审查范围：`709608a..工作区` 的第三阶段改动
- 审查方式：实际 diff、全量普通/race（带/不带隔离 PostgreSQL）、真实 API + MCP 双进程、真实文档/Issue 流程、vet、build、gofmt、`git diff --check`
- 结论：**第五周第三阶段复审通过。** 首次审查的 2 个 P1、5 个 P2 已整改。`2c2b029` 提交时遗留的 2 个 P2 已修复并通过再次复审，见第 6 节。第四阶段故障恢复和第五阶段整周验收均未实施。

## 1. 交付范围

| 模块 | 改动 |
| --- | --- |
| `internal/auth/mcp_token.go` | 验签返回 `ExpiresAt` |
| `internal/mcpserver/auth.go`、`handler.go`、`response.go` | 认证后期限收紧、读取/执行/写响应拆分 |
| `internal/tool/input_schemas.go`、`output_validation.go`、`arguments.go` | 四工具 Schema、严格参数和结果校验 |
| `internal/mcpserver/*_adapter` | 文档、Issue、Git、日志四工具适配 |
| `cmd/mcp-server/main.go` | 四工具真实依赖装配 |
| `internal/auth/mcp_delegation.go` | 四固定操作委派 |
| `internal/mcpclient/*` | 按工具选择、验参、目录/Transport 绑定、结果和错误转换、120s 默认预算 |
| `internal/agent/mcp_tools.go`、`chain.go` | 自动链和文档链共用 MCP 分发器 |
| `cmd/server/main.go` | 移除生产本地文档 Searcher/Issue Reader |
| 测试/文档 | 迁移旧断言、补双进程/结果/错误测试、README、`.env.example`、阶段记录 |

## 2. 首次实现自检与审查差异

下列「通过」仅表示首次实现者自检结论。独立审查发现的问题及本轮整改证据列于第 5 节。

### 2.1 代码规范：通过

- `gofmt -l cmd internal` 无输出；`git diff --check` 干净。
- 四工具适配器共享 `toolAdapter`，没有为每个工具复制协议/认证/结果转换。
- 定义集中在 `tool.XxxDefinition()` 与 `tool.XxxInputSchema()`，本地 Prompt 与 MCP 共用。
- 中文注释覆盖期限、认证、目录、单次发送、工具错误和敏感边界。

### 2.2 逻辑正确性：有问题，整改待复审

- MCP 验签成功后复制 `exp`；身份查询后拒绝已过期凭证。
- 读取 30s、执行/写响应 5m；认证后收紧到 `min(父期限, Token exp)`。
- Server 固定四工具，按 Executor 实际依赖注册；生产入口四项，最小测试仍只暴露 Issue。
- Agent 自动链和文档链都通过同一分发器；文档和 Issue 走 MCP，时间/Git/日志本地。
- Client 先按工具严格验参，再委派、连接、列目录、单次调用、结果校验。
- 结果上限：文档/Issue 32 KiB，Git/日志 64 KiB。

### 2.3 异常处理：有问题，整改待复审

- 首次实现把 Reader 包装的局部期限错误误判为请求超时。整改后优先判断请求本身，再按工具分类。
- 401/403、`MODEL_ACCESS_NOT_APPROVED`、`ISSUE_LOOKUP_FAILED`、`REPOSITORY_UNAVAILABLE`、`GIT_READ_TIMEOUT`、日志超时/查询失败分别还原。
- 工具与错误码不匹配返回 `ErrInvalidRemoteResult`，不跨工具伪装。
- 到期或取消后的安全响应不交付成功结果；连接写期限已过不强求写错误。

### 2.4 性能问题：通过

- 每次调用一次 Connect/ListTools/CallTool；无目录缓存、无重试、无额外出站。
- 本地 Agent 不再构造文档 Searcher，避免 API 进程重复 Embedding/SQL 资源。
- 输出和输入都有界；文档最多 3 项，Git/日志按请求 limit。

### 2.5 并发安全：通过

- 每次调用独立 Transport/SDK session，不共享授权状态或目录。
- 单次发送限制保留；不同用户/团队不共享凭证。
- 全量 `-race`（带/不带数据库）通过。

### 2.6 安全性：有问题，整改待复审

- API/MCP JWT 独立；MCP Token 不写入 Run、日志或数据库。
- 固定回环目标、拒绝代理/重定向/压缩、剥离入站敏感头；Transport 与 SDK 绑定同一工具名。
- 团队、角色、外发批准和资源范围仍由既有 Executor/Reader 检查。
- 错误和日志不含 Token、query、文档正文、Issue 内容、仓库路径、日志消息或原始诊断。

### 2.7 可维护性：通过

- 四工具共享低层适配器和参数/结果校验，新增工具不需要复制协议代码。
- Issue/文档/Git/日志的业务查询和批准逻辑仍留在原 Reader/Executor。
- `mcpToolDispatcher` 取代只服务 Issue 的旧分发器；文档/Git/日志定义来源统一。
- `buildAgent` 本地测试辅助路径已按实际生产装配收敛，生产入口不保留本地文档/Issue 旁路。

### 2.8 可测试性：有问题，整改待复审

新增/迁移覆盖：

- Token 到期、认证后过期拒绝；
- 四工具 Schema、参数、成功结果、错误码匹配；
- 文档/Issue 真实 API + MCP 双进程；
- 文档答案、文档搜索、质量采集测试改为真实 MCP 子进程；
- MCP 进程四工具目录与 Issue 调用；
- 旧本地检索断言迁移为“API 不构造本地 Searcher / 文档检索只发 MCP”。

## 3. 首次实现自检（整改前）

```text
go test ./...                       无数据库        → 通过
go test -race ./...                 无数据库        → 通过
go test ./...                       隔离 PostgreSQL → 通过
go test -race ./...                 隔离 PostgreSQL → 通过
go vet ./...                                        → 通过
go build ./...                                      → 通过
gofmt -l cmd internal / git diff --check            → 干净
```

真实进程/数据库：

- `cmd/mcp-server`：四工具目录、真实 MCP SDK、Issue 查询、隔离 schema。
- `cmd/server`：Issue 生命周期；文档答案、文档搜索、文档质量采集均通过真实 MCP 子进程。
- 环境：本机 PostgreSQL 17.12、pgvector 0.8.7、Go 1.25.1。
- 未调用真实对话模型或真实 Ollama；Fake 对话/Embedding 通过不等于真实模型质量。

## 4. 已知限制

- Git 和日志由 Server 公布并完成适配/错误映射，但 Agent 本阶段仍走本地路径；四工具的 Agent 路由不是全量迁移。
- 受控 Client 直调 Git/日志与 Agent 本地调用是两条路径。仅在本机临时仓库和合成日志上验证，不代表生产数据批准。
- 未验证真实 Ollama、真实对话模型、其他 PostgreSQL 版本、多实例、网络分区或第四阶段的会话复用/重连。
- 未迁移开发库、未创建真实账号。

## 5. 独立审查与整改（2026-12-14）

| 级别 | 首次审查发现 | 整改及回归证据 |
| --- | --- | --- |
| P1 | 文档校验误拒合法 ID、标题，并接受缺字段、错误坐标和重复来源。 | `internal/tool/output_validation.go` 按实际字段、三元组和 UTF-8 字节/行坐标校验。`TestDocumentWireEvidence`、`TestMCPResearchDebugFlow/invalid_evidence` 验证错误结果不进入回答和成功快照。 |
| P1 | 原始目录与 SDK 目录没有一致地核对所选工具及约束。 | `internal/mcpclient/transport.go` 与 `client.go` 共用同一所选工具检查。`TestSelectedCatalogBeforeAndAfterSDK`、`TestMCPSelectedWireCatalog` 验证单文档目录可用、选中项异常零调用、未选中项不阻断。 |
| P2 | Reader 局部超时覆盖了专属错误分类。 | `internal/mcpserver/tool_adapter.go` 只优先处理请求自身取消/到期。`TestMCPReaderDeadlineClassification` 通过 SDK 实测日志超时和 Issue 查询失败。 |
| P2 | Git 摘要、日志内容哈希与排序校验不完整。 | `TestValidateMCPToolOutputs` 覆盖摘要超限、控制字符、正文变化、时间和同秒 ID 倒序。团队由 Server 的批准键绑定，不混入日志内容哈希。 |
| P2 | 无效日志过滤条件可能先触发委派，参数校验未完整计入预算。 | `TestMCPBudgetStartsBeforeDelegation` 检查超长区间、NUL、非法服务名均零身份读取和零出站；Client 在预算内解析一次并绑定返回校验。 |
| P2 | 真实文档验收入口未正确连接 MCP 或沿用过短预算。 | 检索、文档问答、质量采集均配置独立 MCP，检索配置交给 MCP，对话密钥仅交给 API。真实入口仅编译，未授权运行。 |
| P2 | 缺少凭证生命周期、真实四工具链路及重放出站证据。 | `TestMCPCredentialLifetime`、`TestConcurrentMCPDelegations`、`TestMCPProcessLifecycle`、`TestMCPResearchDebugFlow` 补齐到期、并发、目录、两团队、批准归属、Git/日志直调、停服与重放；`TestMCPDispatcherCatalog` 检查目录顺序、副本和本地旁路。 |

整改期间两次定向测试失败均已定位为新增测试夹具问题：误把团队当作日志内容哈希字段，以及未初始化响应记录器的正文缓冲区。前者改为验证真实跨团队批准拒绝，后者初始化记录器后再断言零交付；修正后定向重跑通过。

`TestMCPResearchDebugFlow` 使用独立 API/MCP 二进制、回环代理、真实 Git 临时仓库、本机 PostgreSQL 17.12 和 pgvector 0.8.7 随机 schema。首次整改后整组通过，但原记录中「三个子用例单独执行均通过」不准确，复审结果见第 6 节。对话模型与 Embedding 为 HTTP Fake，真实 Ollama、真实对话模型及人工质量评审未执行；未配置数据库时跳过的外部用例不计通过。

首次整改后按[阶段计划第 11 节](../plan/week5-stage3-research-tools.md)重新执行：无数据库和隔离 PostgreSQL/pgvector 两种环境下的 `go test`、`go test -race` 四组全量回归均通过（`-mod=readonly -count=1`）。`go vet`、`go build`、`go mod verify` 通过，`gofmt -l cmd internal`、`git diff --check` 无输出。

## 6. 复审发现与修复（2026-12-14）

- **P2：身份复查自身超时误报 502。** 委派和工具执行前复查都曾丢失身份错误分类。现在父 Context 结束时保留父错误；仅查询自身超时时用 `identityOperationError` 保留内部故障分类及超时原因，拒绝迟到的成功结果。`TestMCPDelegationIdentityDeadline` 验证身份查询超时为 500、MCP 预算先耗尽仍为 502；`TestMCPExecutorIdentityDeadline` 验证执行前复查超时返回 `IDENTITY_CHECK_FAILED`，不查询工单。两项定向 `-race` 均通过。
- **P2：双进程测试单跑失败。** 原父测试固定要求 4 次 Embedding 调用，单跑 `auto` 或 `documents` 时实际各为 3 次，单跑 `invalid_evidence` 时为 2 次且未进入目标用例。现分别断言公共步骤的 2 次、每个实际运行的检索模式新增的 1 次，以及重放和停服后无额外调用。使用本机隔离 PostgreSQL，三个子用例分别单跑及整组运行 `-race -count=1 -v` 均通过。

再次复审使用原故障探针重现两处 5 秒超时：父请求仍有效，均分类为 500 `INTERNAL_ERROR`，工单查询次数均为零。无数据库和本机隔离 PostgreSQL 两种环境的全量普通测试、`-race` 均通过；`go vet`、`go build`、`go mod verify`、格式和差异检查通过。未调用真实 Embedding 或对话模型。
