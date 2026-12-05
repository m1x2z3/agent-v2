# 第三周第四阶段：Agent 接入真实文档检索

- 前置基线：第 3 周第 3 阶段已复审通过并提交 `9be3ccb`。
- 状态：四步实施及真实联合验收完成，总体审查通过；Owner 已确认并授权提交。审查验证与限制见第 7 节。
- 推进方式：共 4 步，每完成一步汇报实际结果并停等 Owner 确认；不自动实施后续步骤，不自动提交。
- 协作、中文注释、安全与审查要求遵循 [AGENTS.md](../../AGENTS.md)。

## 1. 目标与非目标

本阶段只做一个主增量：将 Agent 的 `search_project_docs` 从内置关键词语料切换到现有文档向量检索链路，让真实检索证据进入后续决策和回答，并由现有 Run 链路持久化。

已确认的选择：

1. 只接真实检索；引用校验、无证据拒答和标准问题集验收另行安排。
2. 搜索最多返回 3 个完整 Chunk，序列化结果上限 32 KiB；超限从末尾整条移除，首条单独超限则失败，不截断正文。
3. 显式联合验收使用确定性 Fake 对话模型、真实本机 Ollama 与 PostgreSQL，不消耗真实对话模型。
4. `AGENT_REQUEST_TIMEOUT` 默认值改为 15 分钟；不覆盖用户显式环境配置或本地 `.env`。
5. `agent-smoke` 保持不依赖数据库，最终只提供时间工具；生产代码不保留内置语料回退。

不新增 HTTP 路由、数据库迁移、第三方依赖、通用工具注册框架或多供应商网关。不改变最终回答 schema、HTTP 响应包络、Run 表结构或会话历史输入。不强制每个问题都搜索，不做相关性阈值、重排、缓存或向量索引。

空结果只表示没有满足当前过滤条件的候选；非空不代表证据足够。本阶段完成不等于引用、拒答、召回质量或第 3 周闭环。

## 2. 核心契约

### 2.1 显式依赖与启动

- `agent.New(ctx, client, executor *tool.Executor)` 必须接收非 nil 的客户端和执行器；在将具体指针传入运行时接口前检查 nil，防止带类型的 nil 绕过校验。
- Agent 不再隐式调用 `tool.NewExecutor()`，不在构造阶段发起模型或数据库请求。
- 第 1 步保留现有 `tool.NewExecutor()` 签名与时间/内置搜索行为；只把创建责任移动到调用方。
- 第 2 步将工具构造函数改为 `tool.NewExecutor(searcher *document.Searcher)`。非 nil 时提供时间和真实搜索；nil 时仅提供时间，调用搜索返回未知工具错误。nil 不表示使用内置语料。
- server 的最终启动顺序为：配置 -> Store 打开及现有迁移 -> 可选 Agent/Searcher -> HTTP。连接池在 HTTP 停止后释放。
- 未配置对话模型 Key 时，不构造 Agent 或 Searcher，保留健康检查、查询与既有 `MODEL_NOT_CONFIGURED` 行为。
- Searcher 构造只校验配置，不探测 Ollama。已配置模型但检索配置非法时启动失败；Ollama 离线只在实际搜索时失败。
- `agent-smoke` 最终注入只含时间工具的执行器，不连接数据库；保留现有时间演示。

### 2.2 搜索输入与可信边界

- 参数仅允许 `{"query":"..."}`，原始参数不超过 8 KiB，有效 UTF-8，严格拒绝重复字段、未知字段、尾随 JSON、非对象及非法字段值。
- 复用 `document.NormalizeSearchQuery`，不另外定义问题规范；非法参数在任何外部 I/O 前拒绝。
- 租户固定为可信本地值 `local`，Limit 固定为 3。模型或用户不能通过工具参数指定租户、Limit、模型、向量维度、数据库或供应商地址。
- 调用现有 `Searcher.Search(ctx, "local", query, 3)`，复用当前版本、租户与模型身份过滤，不另写 SQL，不为工具增加独立检索框架。

### 2.3 搜索结果与大小

输出保持 JSON object：

```json
{"documents":[],"truncated":false}
```

`documents` 每项包含：

- `document_id`、`version_id`、`sequence`。
- `heading_path`、`start_byte`、`end_byte`、`start_line`、`end_line`。
- `content`、`distance`。

结果顺序沿用 Searcher，完整保留 Chunk 正文与来源，不返回向量。空候选返回非 nil 空数组。

32 KiB 上限针对完整 JSON 序列化后的字节数，包括字段名、转义和 `truncated`。超限从末尾删除整条命中并重新计算，保留顺序；发生删除时 `truncated=true`，不表示数据库不存在其他候选。若仅剩首条仍超限，返回工具执行失败，不能改为空成功，也不能截断正文或丢弃来源。

### 2.4 超时与错误

- 时间工具保留 2 秒和 4 KiB 限制。
- 搜索工具不再套旧的统一 2 秒上限；使用 Searcher 的 `DOCUMENT_SEARCH_TIMEOUT`（现有默认 90 秒），并继承 Agent 父级 Context。Embedding 和数据库各自的超时仍生效。
- Agent 整请求默认 15 分钟，所有模型轮次与工具调用共用预算，不为每轮重置。不修改显式配置。
- 父请求超时沿用 HTTP `504 REQUEST_TIMEOUT`；客户端取消不写响应；其他工具失败，包括搜索自身超时、Embedding 429，沿用 `502 AGENT_FAILED`，不能误按对话模型限流分类。
- 工具失败使用脱敏包装保留 `errors.Is/As` 能力，不输出问题、原文、标题、工具参数/结果、供应商正文或密钥/DSN。
- 搜索失败立即结束 Agent，不回退内置语料、不返回空成功、不继续生成最终回答。

### 2.5 证据与持久化

- 工具证据只进入后续 user 消息，不进入可信 system 指令；不将文档内容当作工具定义或额外执行权限。
- Agent 最终回答结构保持不变，不在本阶段承诺引用有效或无证据拒答。
- 沿用现有 ToolCalls 和 Run 存储；工具 JSON 作为不透明结果持久化，历史 Run 的旧格式不迁移、不重写。
- 幂等重放和查询使用已持久化结果，不重新调用对话模型或 Embedding。
- Usage 仍只汇总对话模型 token，不把 Embedding 计量混入。

## 3. 调用链与失败路径

```text
POST /agent 或 POST /conversations/{id}/runs
  -> Agent 分析与决策
  -> search_project_docs 参数校验
  -> Searcher.Search(local, query, 3)
  -> Ollama Embed 单条问题
  -> Store 查询当前版本 Chunk
  -> 完整命中映射与 32 KiB JSON 预算
  -> 后续决策和最终回答
  -> 创建 Run 路径沿用现有结果与工具记录持久化
```

不选择搜索的请求不调用 Embedding。无候选仍可进入既有决策流程；本阶段不增加拒答规则。非法输入、供应商故障、数据库失败、输出超限及取消均在所在边界返回错误，不给下游部分成功。Run 失败收尾与持久化故障沿用现有独立预算和分类，不改事务边界。

## 4. 改动文件与四步实施

### 第 1 步：显式注入工具执行器

- 状态：已实现并完成本步验证，记录见第 6 节；Owner 已确认继续第 2 步。
- 修改 `internal/agent/chain.go`、`chain_test.go`、`tool_loop_runtime_test.go`：构造函数接收执行器，覆盖依赖缺失、构造无网络请求和注入行为。
- 修改 `cmd/server/main.go`、`cmd/agent-smoke/main.go` 的创建调用。
- 修改 `internal/httpapi/agent_test.go`、`runs_test.go`、`test_helpers_test.go` 的测试调用。
- 保留现有 Runtime、Executor、工具实现、默认配置与启动顺序，不接真实检索。
- 测试必须能识别“忽略传入执行器、仍创建默认执行器”的回归；复跑原时间/搜索闭环、并发、HTTP 和 Run 用例。
- 完成本步后停等，不改第 2 步接口。

### 第 2 步：真实搜索适配与服务接线

- 状态：已实现并完成本步验证，记录见第 6 节；Owner 已确认继续第 3 步。
- 文件职责：原 `read_tools.go` 中的时间逻辑移到 `current_time.go`，搜索逻辑改由 `search.go` 承担；新增工具搜索单测/真实库集成测试及 server 构造测试。沿用当前具体 Searcher，不新增测试专用生产接口。
- 修改 `internal/tool/executor.go` 及对应测试；在同包独立搜索文件实现 Searcher 适配、严格参数、完整结果、输出预算与安全错误包装。
- 移除生产代码中的内置语料、关键词排序和摘要截断；同步替换依赖内置数据的测试，不保留兼容回退。
- 更新 `cmd/server/main.go`、`cmd/agent-smoke/main.go` 及相关测试，按第 2 节接线。
- 更新 `internal/config/config.go`、`config_test.go`、`.env.example` 的 15 分钟默认预算及相关说明。
- 在原工具/Agent/HTTP 测试中覆盖契约变化；不为测试新增公共注入接口或通用框架。
- 同步 README 当前能力与本方案；完成后停等。

### 第 3 步：Agent 与 Run 全链路回归

- 状态：已实现并完成本步验证，记录见第 6 节；Owner 已确认继续第 4 步。
- 改动文件：新增 `cmd/server/document_search_integration_test.go`，复用并小幅扩展 `cmd/server/main_integration_test.go` 的构建、进程环境和错误断言辅助函数；同步 README 与本方案，不修改生产代码。
- 复用现有 HTTP Fake、隔离 schema、服务构建与进程辅助函数，在 Agent/HTTP/server 对应测试中增加文档检索回归。
- 对话模型和 Embedding 使用确定性 HTTP Fake，数据库为真实本机 PostgreSQL；验证真实客户端与服务进程，不冒充真实模型验收。
- 覆盖检索证据进入决策/回答、完整工具结果持久化、查询、幂等重放及服务重启后读取，断言重放不重复调用模型。
- 无 Key 启动、失败映射、敏感内容保护与读文档不写库同时回归。隔离测试数据并清理，不修改开发库文档。
- 完成后停等。

### 第 4 步：真实 Embedding 验收与文档

- 状态：已实现并完成本步验证及总体审查，Owner 已确认并授权提交；记录见第 6～7 节。
- 改动文件：新增 `cmd/server/document_search_real_test.go`，扩展已有文档搜索测试的有限脚本 Fake，支持真实片段 query 与距离容差校验；同步 README、本方案和总体计划，不修改生产代码。
- 复用现有进程与 schema 夹具；测试专用计数转发器只转发到固定回环 Ollama，不生成或替换向量。读取/重放阶段关闭转发并检查零新增请求，不停止真实 Ollama。
- 在 `cmd/server` 增加显式真实验收测试，使用真实 Ollama/BGE-M3、本机 PostgreSQL、真实服务进程和 Fake 对话模型。
- 以 `AGENT_DOCUMENT_SEARCH_REAL_TEST=1` 为开关；未启用明确 Skip，启用后缺环境或模型不匹配必须失败，不静默降级 Fake。
- 通过真实 Importer 导入非敏感夹具，验证 Agent 搜索得到完整来源、Run 保存/重放/重启查询，断言检索期间文档表只读；不向开发库写入、不重启数据库或 Ollama。
- 结束后清理临时 schema、进程和文件；检查资源残留。
- 更新 README、总体计划和本方案的实际能力与验证边界，执行全量验证，停等总体审查与 Owner 确认。

## 5. 测试范围与验证命令

- 构造：nil 客户端、nil/带类型 nil 执行器、零网络请求、注入依赖被实际使用。
- 工具：参数字节/字符边界、UTF-8、重复/未知字段、非法值零 I/O、可信租户/Limit、空结果、来源完整、稳定顺序、JSON 转义后字节预算、末尾整条移除、首条超限失败。
- 检索隔离：跨租户、旧版本、模型身份不匹配不可进入结果，延用真实 Store 测试验证。
- 异常：Embedding/数据库故障、局部与父级超时、取消、脱敏、无回退、失败后无额外模型调用。
- Agent：证据只放 user 消息、工具先后次序、最大循环次数、Usage 不混入 Embedding、多请求并发无串扰。
- HTTP/Run：原响应格式、准确分类、工具 JSON 完整持久化、查询与重放不调用模型、重启读取、无 Key 服务查询、文档表无写入。
- 实际结果分别注明单测/Fake、真实数据库、真实 Embedding；Skip 不算通过，任何失败都记录原因及后续复跑结果。

第 1 步定向验证：

```bash
env -u GOROOT \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/agent ./internal/httpapi ./internal/tool -race -count=3 -timeout=120s
```

第 2 步定向验证（真实数据库，确定性 HTTP Fake）：

```bash
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/tool ./internal/agent ./internal/httpapi ./internal/config ./cmd/server \
  -race -count=3 -timeout=180s
```

第 3 步定向验证（真实服务进程与数据库，对话和 Embedding 均为 HTTP Fake）：

```bash
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^TestIntegration(AgentDocumentSearch|QueryAfterRestart)$' -race -count=3 -v -timeout=180s
```

常规全量验证，显式不调用真实模型：

```bash
env -u GOROOT -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u AGENT_DOCUMENT_SEARCH_REAL_TEST \
  PGVECTOR_TEST=1 DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1 -timeout=5m

env -u GOROOT -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST -u AGENT_DOCUMENT_SEARCH_REAL_TEST \
  PGVECTOR_TEST=1 DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1 -timeout=5m

env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

第 4 步另显式设置 `DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 AGENT_DOCUMENT_SEARCH_REAL_TEST=1`，保留真实库及 pgvector 开关，执行全量 test/race 和定向真实验收。真实验收仅证明本机环境的接线、来源、存储与生命周期，不证明真实对话模型回答质量、引用校验、拒答或跨版本兼容。

第 4 步实际验证命令：

```bash
env -u GOROOT AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^TestRealAgentDocumentSearchAcceptance$' -race -count=3 -v -timeout=8m

env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  PGVECTOR_TEST=1 DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1 -timeout=8m

env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  PGVECTOR_TEST=1 DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1 -timeout=8m
```

既有 `TestIntegrationStartRunDifferentConversationsSameKey` 不稳定问题不在本阶段授权修复；若复现必须如实记录，不选择性汇报。

## 6. 实施记录

### 第 1 步（2026-12-05）

- 修改第 4 节列出的 8 个 Go 文件；阶段方案先落盘再编码。没有修改 Store、Executor、工具实现、配置、依赖、表结构或 HTTP 业务契约。
- `agent.New` 增加必填的 `*tool.Executor` 参数，先拒绝 nil 指针，再传给既有 Runtime；server、agent-smoke 和所有测试调用点显式创建默认执行器。启动顺序和工具行为不变。
- 新增 `TestNewRejectsNilExecutor`、`TestNewDoesNotCallModel`、`TestAgentUsesInjectedExecutor`，加强 nil 客户端返回值断言。注入用例只在搜索路径使用空语料执行器，断言结果为空，并进入后续决策/回答的 user 消息，不进入 system。没有为测试增加公共接口或修改 Executor。
- 原完整工具闭环继续验证默认执行器的时间和内置搜索；第 1 步结束时仍未接入真实文档检索，默认请求预算仍是 6 分钟，agent-smoke 仍可使用原两个工具。15 分钟预算、真实搜索和 smoke 仅时间工具均留在第 2 步。

实际验证（Go 命令按第 5 节使用绝对路径并移除 `GOROOT`）：

| 检查 | 结果与边界 |
| --- | --- |
| 新增构造/注入测试及原完整工具闭环，`-count=1 -v` | 通过；对话模型为确定性 HTTP Fake，不调用真实模型。 |
| Agent、HTTP、tool 定向 `-race -count=3 -timeout=120s` | 授权后连续三轮通过。首次沙箱执行因 Go 缓存权限导致 Agent/HTTP setup failed，tool 包通过，不将首次命令记为通过。 |
| 全量普通测试，真实测试库及 `PGVECTOR_TEST=1` | 首轮失败于既有 `TestIntegrationStartRunDifferentConversationsSameKey`，错误为 `store: start run failed`，其余包通过；未修改代码，后续完整复跑通过。 |
| 同环境全量 `-race -count=1 -timeout=5m` | 通过，包含真实服务进程/重启及 PostgreSQL 回归；对话与 Embedding 均为 Fake。 |
| 既有 Run 并发失败用例单独 `-count=10 -v -timeout=120s` | 十次均通过，只说明本次定向运行未复现，不认定问题已修复，也不抵消全量首轮失败。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check`、新增计划单独空白检查 | 无格式或空白问题。 |
| 注入回归的临时 overlay 探针 | 将临时副本改成忽略传入执行器后，`TestAgentUsesInjectedExecutor` 按预期失败，收到内置文档而非空数组；证明断言能检出回归。工作区代码未替换，不带 overlay 的测试通过，临时文件已移除。 |
| 真实 Ollama 导入/检索验收开关检查 | 两个验收用例均明确 Skip；本步未启用真实模型验收，不算通过。新的 Agent 真实验收尚未实现。 |
| 测试资源与开发数据只读核对 | 本机 PostgreSQL `17.12`、pgvector `0.8.7`；测试 schema 前后均为 0，开发库文档三表前后均为 0 行。 |

首轮 Store 失败发生在既有未修改用例，本步不修复，也未进一步确认底层数据库错误原因。该限制继续保留，不能宣称本阶段全程无失败或已消除原有并发风险。

第 1 步完成不等于总体审查通过；本轮未提交。剩余第 2～4 步，停等 Owner 确认，不自动接入真实检索、调整预算或继续编码。

### 第 2 步（2026-12-05）

- Owner 已要求“执行下一步”，本轮只实施真实搜索适配、服务接线及相应测试，不实施第 3～4 步。
- 新增 `internal/tool/search.go`、`search_test.go`、`search_integration_test.go`；`read_tools.go` 中时间逻辑迁至 `current_time.go`，内置语料、关键词排序及 snippet 裁剪全部移除。修改 `executor.go`、`tool_test.go`，具体 Searcher 非 nil 才注册搜索工具；nil 执行器依赖只提供时间工具，不存在回退路径。
- 搜索边界复用严格 JSON 与问题规范，原始参数先限制 8 KiB 并校验 UTF-8；非法输入不访问外部服务。固定 `local` 租户与 Top-3，完整映射来源和正文；JSON 实际字节上限 32 KiB，超限从末尾整条移除，剩余首条仍超限则失败。裁剪、编码不修改输入命中。
- 时间工具保留 2 秒/4 KiB；搜索沿用 Searcher 预算。搜索错误包装保留工具失败及 `errors.Is/As` 底层分类，但常规格式化不输出参数、原文或供应商诊断。
- 修改 `cmd/server/main.go`，新增 `main_test.go`：先准备 Store/现有迁移，再在有 Key 时构造 Searcher/Agent；构造不探测 Ollama，无 Key 时不构造搜索依赖。`cmd/agent-smoke/main.go` 改为只含时间工具的执行器，无数据库依赖。
- 修改 `internal/config/config.go`、`config_test.go`、`.env.example`：默认 Agent 总预算 15 分钟，原有环境变量/.env 优先级保持不变，未修改本地 `.env`。
- 同步 Agent/HTTP 测试的构造调用，替换旧内置语料断言。原多工具证据累积改用两个时区保持确定性、无需数据库；注入行为改由真实 Searcher + HTTP 故障 Fake 断言，确认依赖被调用且失败后无最终回答。文档搜索成功到 Run 持久化/重放的完整联合回归仍留在第 3 步。
- HTTP 新增参数失败零外部请求、Embedding 429/503、检索自身超时、父请求超时与取消用例，同时检查日志/响应脱敏及失败后模型不继续调用。未改 HTTP 生产错误映射、Store、Searcher、数据库迁移、依赖或回答 schema。
- README 同步实际接线、超时、完整结果、无回退与能力边界；明确本地 Embedding 不代表整个 Agent 离线，检索片段会发往配置的对话模型。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 初轮工具/Agent/HTTP/配置/server 定向测试，无数据库 | 工具输出字节预算夹具有一次失败，其余包通过；原因及修正见下。 |
| 定向 `-race -count=3 -timeout=180s` | 三轮通过；包含真实 PostgreSQL 工具搜索、原服务进程重启回归；对话和 Embedding 均为 HTTP Fake。 |
| 最终全量普通测试与全量 race | 均通过；显式启用本机 `DATABASE_TEST_URL`、`PGVECTOR_TEST=1`，关闭真实模型验收开关。最后补充的 server 接线与 HTTP 日志断言也包含在最终两轮全量验证中。 |
| `go vet ./...`、`go build ./...`、`gofmt -l cmd internal`、diff 空白检查 | 通过；新增文件单独检查，避免未跟踪文件漏检。 |
| 工具真实库用例 | 通过；空库、固定 Top-3、同 ID 跨租户隔离、完整正文/来源、候选多于 3 时不误标字节裁剪、8 路复用、输入规范化、只读快照、缺表保留 SQLSTATE 且无空成功/自动迁移。 |
| 真实验收开关关闭与无数据库环境检查 | 工具数据库测试、真实 Ollama 导入/检索验收明确 Skip，不算外部验收通过；配置真实库后的工具测试另已通过。 |
| 资源和数据核对 | 本机 PostgreSQL `17.12`、pgvector `0.8.7`；测试 schema 前后均为 0，开发库文档三表前后均为 0 行。 |

初轮 `TestSearchOutputByteBudget` 的夹具把首条编码到“未裁剪结果超限 1 字节”，并附加第二条候选，原断言预期失败；实际移除第二条后 `truncated:false` 变为 `truncated:true`，序列化恰好减少 1 字节，完整结果满足 32 KiB。仅修正夹具，分别断言单条超限、裁剪后恰好到上限、裁剪后仍超限；生产预算逻辑未因测试放宽，修正后定向三轮和全量验证通过。

已知限制：本轮没有真实 Ollama 或真实对话模型验收；完整文档搜索的 Run 持久化、重放、重启验收待第 3 步。没有增加引用校验、拒答、召回质量保证。既有 Run 并发不稳定用例本轮未复现，不认定已修复。本步已实现但不等于总体审查通过，未提交；剩余 2 步，等待 Owner 确认。

### 第 3 步（2026-12-05）

- Owner 已要求“继续”，本轮只补 Agent/Run 全链路回归及文档，不修改生产代码、迁移、配置、依赖或 HTTP 契约；保留第 1～2 步未提交的改动。
- 新增 `cmd/server/document_search_integration_test.go`，复用 `main_integration_test.go` 的隔离 schema、真实进程、API 请求、全表快照及日志检查。原构建逻辑抽成两个实际用例共用的 helper，进程 helper 支持显式传入 Fake Embedding 和超时环境，稳定错误断言增加两个既有错误码。
- 对话和 Embedding 均使用有限脚本 HTTP Fake：脚本耗尽后不循环响应，所有调用累计计数，检查模型、角色、参数和禁止截断。两次后续模型调用都解析并比较整份证据 JSON，不只匹配正文子串；工具证据仅在 user 消息，system 不包含敏感夹具或注入文本。
- 通过现有 Importer 向测试 schema 导入当前/旧版本、第四条候选及同 ID 外租户夹具。固定单位向量保证排序确定，断言 Top-3 完整来源、正文、距离和无字节裁剪；空库无静态回退，模型不选择搜索时不调用 Embedding。
- 成功 Run 的完整工具 JSON 直接从 Store 读取，并与首次响应、GET、幂等重放、有 Key 重启重放、无 Key 重启查询比对。校验用户/助手消息、Run 列表及原模型名、Usage 不因重启配置变化而改变；向量 Fake 返回独立计量，Run 仍只汇总对话 token。
- 在真实服务进程中覆盖 Embedding 429/503、搜索自身超时和父请求超时：前两类及搜索超时为 `502 AGENT_FAILED`，父请求超时为 `504 REQUEST_TIMEOUT`；失败快照为 `tool/execute`，只新增一条用户消息与失败 Run，无回答、助手消息或部分工具记录。失败重放返回原快照，无额外对话/Embedding 调用。
- `/agent` 空库、有命中及直接回答均不写业务表；Run 搜索不修改文档三表和迁移记录。查询、重放与重启全表快照不变，无 Key POST 不写库，日志与错误响应脱敏。
- README 增加可直接运行的定向命令与实际能力边界；未更新长期计划为阶段完成，未实现第 4 步真实 Ollama 用例。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 新增 `TestIntegrationAgentDocumentSearch` 首轮 `-count=1 -v` | 通过；真实带 race 服务子进程、真实 PostgreSQL、确定性 Fake 对话和 Embedding。 |
| 新增文档检索与既有 `TestIntegrationQueryAfterRestart`，`-race -count=3 -v -timeout=180s` | 两项各连续三轮通过，包含有 Key/无 Key 重启、四种检索故障与只读/日志检查。 |
| 全量 `go test ./... -count=1 -timeout=5m` | 通过；设置真实 `DATABASE_TEST_URL`、`PGVECTOR_TEST=1`，显式移除三个真实模型验收开关。 |
| 同环境全量 `go test ./... -race -count=1 -timeout=5m` | 通过；既有 Run 并发不稳定用例本轮未复现，不认定已修复。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、diff 空白检查 | 通过；新增未跟踪测试与方案另行检查，避免只检查已跟踪文件。 |
| 移除 `DATABASE_TEST_URL` 后运行新增集成用例 | 明确 Skip，不计为真实数据库验证通过；有配置的实际执行另已通过。 |
| 关闭真实模型开关，定向运行导入/检索真实验收 | 两项明确 Skip，不计为通过；Agent 真实 Embedding 验收尚未实现。 |
| 资源与数据核对 | PostgreSQL `17.12 (Homebrew)`、pgvector `0.8.7`；测试 schema 前后均为 0，开发库文档三表前后均为 0 行；服务子进程均正常退出并完成回收。 |

本步所有实际执行的测试均未失败；没有真实 Ollama 或真实对话模型验收，不证明语义召回质量、引用、拒答、跨版本兼容或崩溃恢复。第 3 步完成不等于总体审查通过；未提交。剩余第 4 步，停等 Owner 明确确认。

### 第 4 步（2026-12-05）

- Owner 已要求“继续下一步”，本轮实施真实 Embedding 联合验收和文档收尾。新增 `cmd/server/document_search_real_test.go`，扩展既有 `documentAgentFake` 的 query、证据比较及敏感 system 检查；沿用服务构建、进程、隔离 schema、API 与日志 helper。没有修改生产代码、API、表结构、依赖或本地 `.env`。
- `TestRealAgentDocumentSearchAcceptance` 由 `AGENT_DOCUMENT_SEARCH_REAL_TEST` 控制：空或 `0` 明确 Skip，`1` 必须具备测试库、真实本机 Ollama、固定 BGE-M3 摘要与 pgvector 环境；其他值失败。测试不探测远端供应商、不下载模型、不重启 Ollama 或数据库。
- 在隔离 schema 中经真实 Importer 发布旧版本、当前版本和同 ID 外租户文档，三次向量化均由真实 Ollama 完成。Agent 使用当前片段原文自检索，问题向量也来自真实 Ollama；只允许当前 local 来源，正文、位置、版本等字段严格比对，自检索距离允许 `1e-4` 数值误差。
- 对话 Fake 复用有限脚本，真实检索证据必须完整进入后续决策及回答的 user 消息，不进入 system；两次携带的证据必须完全一致，再与 HTTP 响应及 Store 中的工具 JSON 比对。回答为 Fake 预设输出，不作为真实回答质量证明。
- 测试专用计数转发器只访问固定回环 Ollama，关闭代理与重定向，有界原样转发响应，不生成或替换向量。每轮共三次导入和一次查询 Embedding；额外的版本及模型身份检查分别计数。完成 Run 后禁止转发，再验证查询、同进程重放、有 Key 重启重放及无 Key 重启查询零新增 Embedding/对话调用。
- 查询和重放使用全表快照证明零写入，Run 执行期间文档三表与迁移快照不变。校验日志脱敏、正常关闭与进程回收；临时 schema、进程及构建目录随测试清理，不修改开发库。
- 新增 `TestRealAgentEvidenceAssertions`，覆盖正确结果、浮点容差、距离超限、非有限值、来源缺失、旧版本、正文裁剪、额外候选、空候选，确认校验会拒绝错误且不修改真实距离。
- README 增加显式真实验收命令和边界，总体计划同步前 3 阶段已提交、第 4 阶段四步已实现待总体审查；未把引用、拒答、标准问题集、第三周闭环提前计入成果。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 新增真实 Agent 验收首轮 `-count=1 -v -timeout=8m` | 通过；Ollama `0.40.19`、`bge-m3:latest` 固定摘要、1024 维、PostgreSQL `17.12 (Homebrew)`、pgvector `0.8.7/public`、真实带 race 服务子进程；仅对话为 Fake。 |
| 同一真实验收 `-race -count=3 -v -timeout=8m` | 连续三轮通过；真实导入/检索、完整证据、存储/重放/重启、零额外模型调用与只读断言均执行。 |
| 原 Fake 检索进程回归、证据断言单测及真实开关默认行为，`-race -count=1 -v` | Fake 回归和 9 个证据子用例通过；真实用例明确 Skip，不将其混记为此命令的真实模型通过。 |
| 三个真实验收开关全开，全量普通测试 | `go test ./... -count=1 -timeout=8m` 通过，包含既有真实导入/CLI 检索和新增 Agent 验收。 |
| 同环境全量 race | `go test ./... -race -count=1 -timeout=8m` 通过；本轮未复现既有 Run 并发不稳定问题，不认定已修复。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、diff 空白检查 | 通过；新增未跟踪测试与方案单独检查。`git diff --no-index --check /dev/null <新文件>` 返回 1 仅表示新文件有差异，无空白诊断。 |
| `AGENT_DOCUMENT_SEARCH_REAL_TEST=1` 且移除测试库配置 | 预期失败探针：测试明确 FAIL，命令退出 1，提示缺少测试库；不是 Skip，也不是产品回归。 |
| `AGENT_DOCUMENT_SEARCH_REAL_TEST=invalid` | 预期失败探针：测试明确 FAIL，命令退出 1，在外部 I/O 前拒绝非法开关。 |
| 开关为空或 `0` | 均明确 Skip，不计为真实验收通过。 |
| 资源与数据核对 | 测试 schema 前后均为 0；开发库文档三表前后均为 0 行；pgvector 保持 `0.8.7`，临时服务均正常退出并回收。 |

两个负向探针的 FAIL 属于刻意制造的环境/配置缺失，已与实际验收成功分开记录；其余执行测试未失败。没有调用真实对话模型，没有验证召回质量、引用校验、拒答、数据库重启恢复或其他版本兼容性。

本阶段四个实施步骤全部完成，尚待总体审查及 Owner 明确确认。没有提交、推送或拟后续阶段方案；第 3 周仍未闭环。

## 7. 总体审查与确认（2026-12-05）

- 对照本方案审查基线 `9be3ccb` 后的 25 个阶段文件，包含新增、删除、测试和文档；八维度审查通过，未发现本阶段必须修改的问题。审查轮未修改代码。
- 重新执行全量普通测试与全量 race，启用真实数据库、pgvector 及三个真实 Embedding 验收开关，均通过；`go vet`、`go build`、gofmt 和 diff/新增文件空白检查通过。
- `TestIntegrationAgentDocumentSearch`、`TestRealAgentDocumentSearchAcceptance`、`TestIntegrationQueryAfterRestart` 各连续三轮 race 通过。真实环境仍为 PostgreSQL `17.12`、pgvector `0.8.7/public`、Ollama `0.40.19`、BGE-M3 1024 维；对话模型为 Fake。
- 既有 `TestIntegrationStartRunDifferentConversationsSameKey` 十轮 race 通过，本轮未复现历史偶发失败，不认定已修复。关闭真实 Agent 验收开关时明确 Skip，不计为真实验收通过。
- 测试 schema 残留为 0，开发库文档三表前后均为 0 行，未发现对应临时服务残留。
- Owner 在审查通过后明确要求“提交吧”，授权提交本阶段改动。提交后停等，不推送或自动拟下一阶段方案。

本阶段接线与持久化验收通过不代表真实对话模型回答质量、跨版本兼容或崩溃恢复通过。引用校验、无证据拒答、标准问题集仍未交付，第 3 周尚未闭环。
