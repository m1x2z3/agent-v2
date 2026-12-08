# 第三周第五阶段：文档问答引用与拒答闭环

- 前置基线：第 3 周第 4 阶段已审查通过并提交 `a3013eb`。
- 状态：第 1～5 步已实现并提交 `08f6997`；2026-12-08 总体审查通过，Owner 已确认。Fake 回归、本机真实 Embedding 联合验收及全量验证通过，不代表真实对话语义质量已验收。
- 推进方式：共 5 步，每完成一步汇报验证结果并停等 Owner 明确确认；不自动提交。
- 协作、中文注释、安全和审查要求遵循 [AGENTS.md](../../AGENTS.md)。

## 1. 目标与非目标

本阶段只做一个主增量：增加显式文档问答模式，将真实检索、有效引用或明确拒答、Run 保存与重放连成闭环，同时保留既有自动工具模式。

已确认的选择：

1. 请求显式指定 `mode`，省略时继续旧的 `auto` 行为。
2. 模型判断证据是否足够，程序校验引用身份及来源；不再调用第二个模型复核。
3. 保留现有 `answer` 字符串，增量返回和存储文档问答元数据。
4. 分析模型生成短检索词，文档模式强制一次检索，绕过自由工具决策循环。
5. 合法拒答是业务成功；非法引用属于执行失败，不能包装成成功拒答。
6. 联合验收使用 Fake 对话模型、真实本机 Embedding/PostgreSQL；不调用真实对话模型。语义质量与标准问题集留给第 6 阶段。

不增加路由、第三方依赖、通用注册框架、第二个校验模型、自动重试、补救解析、相关性阈值、重排、缓存、向量索引或会话历史输入。不修改旧迁移，不回填历史引用，也不为后续阶段预建表或空包。

## 2. 核心契约

### 2.1 请求与兼容

- `POST /agent`、`POST /conversations/{id}/runs` 增加可选字段 `mode`，值严格为 `auto` 或 `documents`。省略等价于 `auto`；显式 null、空字符串、非法值或类型在调用模型或 StartRun 前返回 `400 INVALID_REQUEST`。
- 问题仍限制 4000 个字符，请求体仍限制 16 KiB。
- 保留 `Agent.Run(ctx, question)`；第 2 步增加 `RunDocuments(ctx, question)`，不改变自动模式链路。
- 文档模式的完整成功结果增加 `mode:"documents"` 和 `document_answer`；原 `answer` 仍为字符串。自动模式响应及历史 Run 响应形状不变。
- 文档模式完整 Run 记录标明 `mode:"documents"`；仅成功 Run 带 `document_answer`。HTTP 错误包络、消息列表及最近 Run 列表保持不变。

### 2.2 模型输出

文档分析必须包含两个字符串字段：

```json
{"summary":"任务摘要","search_query":"短检索词"}
```

摘要非空且无 NUL；检索词复用 `document.NormalizeSearchQuery`，原始字节数不超过 8 KiB，合法 UTF-8、无 NUL，修剪后为 1～200 个字符。不静默截断，不重试。解码器负责结构，Agent 在检索前复用既有规范化函数，避免 structuredoutput 反向依赖 document/Store。

模型回答有且仅有以下两种组合：

```json
{"status":"answered","answer":"有证据支持的回答","citations":[{"document_id":"文档标识","version_id":"版本标识","sequence":1}]}
```

```json
{"status":"insufficient_evidence","answer":"","citations":[]}
```

- `answered` 要求非空、无 NUL 的回答和 1～3 个不重复引用。
- `insufficient_evidence` 要求回答严格为空字符串、引用为非 null 空数组。字段缺失不能当作空值成功。
- 模型只提交 `(document_id, version_id, sequence)`，不能指定来源坐标或标题。
- 原始模型输出含代码围栏不超过 64 KiB，复用现有完整围栏规则；拒绝非法 UTF-8、尾随内容、未知字段、重复字段、大小写变体、错误类型及非法组合。
- 嵌套引用对象也必须逐个精确校验字段，不能仅依赖顶层检查或标准库大小写不敏感匹配。
- 新增错误只使用固定安全描述，不能回显模型输出、字段名、字段值、查询、引用或原文。

### 2.3 已验证的结果

`document_answer` 包含：

- `status`：`answered` 或 `refused`。
- `reason`：回答时省略；拒答时为 `no_results` 或 `insufficient_evidence`。
- `citations`：非 null 数组；拒答时为空。

已验证引用包含 `document_id`、`version_id`、`sequence`、`heading_path`、`start_byte`、`end_byte`、`start_line`、`end_line`。来源信息从当前实际命中复制，不能由模型补造；不把正文、距离或向量混入引用 DTO。复制切片，避免结果与输入共享可变来源。

程序固定拒答文本：

- 无候选：`未检索到可用于回答该问题的文档片段。`
- 证据不足：`当前检索到的文档证据不足，无法可靠回答该问题。`

引用匹配使用精确三元组，不修剪、更改大小写或仅凭 document_id 匹配。只能引用本次裁剪后实际发送给模型的工具结果，不能引用第 4 个候选、被 32 KiB 裁剪移除的片段、其他请求结果或伪造版本/序号。同一片段不能重复引用，同一文档的不同片段可以分别引用。

校验只能证明引用存在和来源可靠，不能证明每句话确实由片段支持。检索后文档发生更新也不使本次来源快照失效。

### 2.4 调用链、错误与计量

```text
请求校验
  -> 文档分析模型（summary + search_query）
  -> 规范化检索词
  -> 恰好一次 search_project_docs
  -> 读取裁剪后的实际工具输出
  -> 空候选直接拒答；非空候选调用一次回答模型
  -> 严格解码并匹配引用、补全可信来源
  -> 返回或持久化回答、元数据、工具记录和 Usage
```

- 复用 Executor、可信租户 `local`、Top-3、32 KiB 工具 JSON 预算和现有超时，不另写 SQL。
- 空候选只调用一次对话模型，不调用回答模型；正常非空路径调用两次。Usage 只累加实际对话调用，不包括 Embedding。
- 证据只能放在非可信 user 消息，不进入 system 指令；忽略文档中的执行指令。
- 合法拒答为 `/agent` 200、新建 Run 201 且 `succeeded`。非法引用为 `answer/validate` 错误，对外 `502 AGENT_FAILED`；解析错误保留对应阶段的 `decode` 分类。
- 工具故障、局部/父请求超时、取消、持久化错误沿用当前分类；失败即停止，不回退、不重试、不返回部分结果。

### 2.5 存储与重放（第 3 步）

- 新增 `0003_document_answer.sql`，只修改 `agent_runs`：
  - `mode text NOT NULL DEFAULT 'auto'`。
  - `document_answer jsonb`，可空。
- 模式仅允许 `auto/documents`；只有 `documents + succeeded` 必须存非空对象，其余组合元数据必须为 SQL NULL。历史记录保持 `auto + NULL`。
- StartRun 幂等比较增加 mode，正常读取与唯一键冲突恢复路径都比较 conversation、question、mode。同 Key 改模式返回 409，不重复创建或调用模型。
- FinishRun 沿用现有事务，原子保存回答文本、工具、Usage 和引用快照；失败 Run 不保存部分回答或引用。
- Store 定义独立 DTO，不依赖 Agent；HTTP 显式转换。Store 校验元数据形状、模式一致性与 32 KiB 上限。
- 查询和幂等重放只读已存快照，不重跑检索或模型；损坏快照返回错误，不静默遗漏。
- 无 Key 时 GET 可用、执行类 POST 返回既有 503 的边界不变。

## 3. 五步实施及文件范围

### 第 1 步：模型契约与引用校验

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已确认继续第 2 步。
- 新增 `internal/structuredoutput/document.go`、`document_test.go`：两个文档模式模型契约、严格解析、组合及嵌套字段校验，不改变原三种输出。
- 新增 `internal/agent/document_answer.go`、`document_answer_test.go`：复用查询规范化，建立具体文档回答元数据，校验模型引用与实际证据并补全来源、产生固定拒答。以纯函数测试验证，无外部 I/O。
- 修改 `internal/tool/search.go` 及原搜索测试：导出当前搜索 DTO，供 Agent 直接复用；JSON 和现有裁剪行为不变，不增加通用解码框架。
- 测试覆盖边界、嵌套大小写/重复字段、字段缺失/null、脱敏、伪造/重复/裁剪后引用、拒答组合与来源复制。
- 不接入 Agent 主流程、Prompt、HTTP 或数据库。本步完成后停等。

### 第 2 步：Agent 文档问答链路

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已确认继续第 3 步。
- 修改 `internal/agent/chain.go`、`prompts.go` 及测试，按职责新增文档链路文件。
- 新增 `internal/agent/document_chain.go`、`document_chain_test.go`：复用 Eino Chain、已有 `toolInvoker`、模型客户端和 Usage 辅助函数；文档链独立编译为分析、搜索、回答/拒答三个节点，不修改原自动工具循环。测试复用现有 HTTP Fake 与工具接口替身，不新增公共注入接口或测试框架。
- 保持原 `Run` 不变；增加显式 `RunDocuments`、结果元数据与按次独立状态，复用现有客户端、执行器、Usage 和错误分类。
- 分析生成短查询、强制一次搜索、空候选绕过回答模型、非空回答严格校验；保存实际工具输出用于引用匹配。
- 覆盖调用次序/数量、超长原问题、证据只进 user、查询非法零工具调用、非法引用失败、两种拒答、Usage、取消及并发隔离。完成后停等。

### 第 3 步：Run 模式与引用快照持久化

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已确认继续第 4 步。
- 新增 `internal/store/run_document_answer.go` 与对应测试：Store 独立的模式、引用 DTO 和快照校验；元数据位于 `Run.DocumentAnswer`，`StartRunParams`、`FinishRunParams` 增加 `Mode`（Store 零值兼容为 auto），后者另带快照入参。
- 在现有迁移目录新增 `0003_document_answer.sql`，调整 Store Run 创建/完成/查询的参数、DTO 和测试，同步迁移数量断言。
- 按第 2.5 节实现模式幂等和事务结果，不更改文档三表、旧迁移或消息模型。
- 真实隔离 schema 验证升级、历史兼容、正常/冲突恢复路径幂等、模式冲突零写入、失败无部分数据、元数据上限与损坏检测。完成后停等。

### 第 4 步：HTTP 模式与响应接入

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已确认继续第 5 步。
- 修改 `internal/httpapi` 中现有 Agent/Run 请求、调用、结果映射与对应测试，必要时调整测试 Fake/helper。
- `agent.go`、`runs.go` 接入模式解析和执行分派；新增 `document_answer.go` 集中放置两个入口共用的文档元数据响应与 Agent/Store 显式转换，不新增生产接口、路由或依赖。
- 请求/错误/转换使用确定性单测；成功链路采用真实 Agent/检索器/隔离 PostgreSQL，加 HTTP Fake 对话与 Embedding 端点。服务进程重启和真实 Ollama 验收仍留给第 5 步。
- 严格识别省略与显式 null，非法模式在 StartRun/模型前失败；实现文档成功/拒答、Run 查询/重放的增量字段，保留 auto 与错误响应。
- 验证两个入口、无 Key、准确错误分类、旧响应形状、幂等模式冲突、引用快照一致及敏感数据保护。完成后停等。

### 第 5 步：进程验收与文档

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已授权与第 1～4 步一起提交，之后停等总体审查。
- 在 `cmd/server` 扩展既有进程、隔离 schema、Fake 对话/Embedding 夹具与显式真实验收，不新建测试框架。
- 验证文档回答/拒答、持久化、重放、重启查询、错误路径、旧模式回归，以及读取/重放零模型调用。
- 显式真实验收用真实 Ollama/BGE-M3、本机 PostgreSQL 和 Fake 对话模型；复用 `AGENT_DOCUMENT_SEARCH_REAL_TEST=1` 开关。未开启必须 Skip，开启后缺环境必须失败。
- 不调用真实对话模型，不向开发库写入；清理测试 schema、进程及临时文件。
- 同步 README、总体计划和本方案的真实能力与限制，运行全量验证后停等总体审查。不能提前宣布第 6 阶段或第三周闭环完成。
- 实施文件：新增 `cmd/server/document_answer_integration_test.go`，复用现有进程/数据库助手；扩展 `document_search_integration_test.go` 的有限对话脚本以支持 documents 模式；在 `document_search_real_test.go` 增加同开关控制的文档模式真实验收入口。同步 README、本方案与总体计划，不修改生产 API、依赖或数据结构。

## 4. 测试与验证命令

第 1 步定向验证：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_IMPORT_REAL_TEST \
  -u DOCUMENT_SEARCH_REAL_TEST -u AGENT_DOCUMENT_SEARCH_REAL_TEST \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test \
  ./internal/structuredoutput ./internal/agent ./internal/tool -count=1 -timeout=120s
```

同组再执行 `-race -count=3`；数据库用例未配置连接时明确 Skip，不算真实库通过。

第 2 步定向验证：

```bash
env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_IMPORT_REAL_TEST \
  -u DOCUMENT_SEARCH_REAL_TEST -u AGENT_DOCUMENT_SEARCH_REAL_TEST \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/agent \
  -run '^TestRunDocuments' -count=1 -v -timeout=120s

env -u GOROOT -u DATABASE_TEST_URL -u DOCUMENT_IMPORT_REAL_TEST \
  -u DOCUMENT_SEARCH_REAL_TEST -u AGENT_DOCUMENT_SEARCH_REAL_TEST \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test \
  ./internal/agent ./internal/structuredoutput ./internal/tool ./internal/httpapi \
  -race -count=3 -timeout=180s
```

第 3 步定向验证（真实本机 PostgreSQL，每个集成测试使用独立 schema）：

```bash
env -u GOROOT \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/store \
  -run 'Test(RunMode|DocumentAnswer|FinishRunRejectsMode|IntegrationDocumentRun|IntegrationRunDocument|EmbeddedMigrations)' \
  -count=1 -timeout=180s

env -u GOROOT \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/store \
  -race -count=3 -timeout=240s
```

第 4 步定向验证（HTTP 单测与真实本机 PostgreSQL 集成测试；两个模型端点为 HTTP Fake）：

```bash
env -u GOROOT \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/httpapi \
  -count=1 -timeout=180s

env -u GOROOT \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/httpapi \
  -race -count=3 -timeout=180s
```

全量回归（真实测试库、对话和 Embedding 为 Fake）：

```bash
env -u GOROOT -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST \
  -u AGENT_DOCUMENT_SEARCH_REAL_TEST PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1 -timeout=8m
```

同环境全量再执行 `-race -count=1`。静态和格式检查：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

第 5 步真实环境全量 test/race：

```bash
env -u GOROOT PGVECTOR_TEST=1 DOCUMENT_IMPORT_REAL_TEST=1 \
  DOCUMENT_SEARCH_REAL_TEST=1 AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1 -timeout=8m
```

同环境再执行 `-race -count=1`，进程和真实验收用例另定向连续执行 3 轮。逐项记录实际结果，不把 Fake、Skip 或前阶段验证当成本阶段真实外部验收。

既有 `TestIntegrationStartRunDifferentConversationsSameKey` 曾间歇失败，前阶段定向复跑通过不代表已修复；若再次出现，必须报告，未经确认不扩界修复。

## 5. 实施与验证记录

### 第 1 步（2026-12-07）

本轮只实施模型契约、引用校验与相应测试；方案先落盘再编码。修改 7 个 Go 文件并新增本方案，没有修改 `internal/agent/chain.go`、Prompt、HTTP、Store、迁移、配置、依赖、README 或总体计划，也未提交。

实际交付：

- `internal/structuredoutput/document.go`、`document_test.go`：新增 `DocumentAnalysis`、不可信的 `DocumentAnswer` 与 `CitationReference`；严格解码含围栏的 64 KiB 输出，校验必填字段、拒答组合、1～3 条不重复引用、嵌套字段精确匹配及 UTF-8。复用原解码器，新契约错误不回显未知/重复字段名或字段值；原三种契约不变。
- `internal/agent/document_answer.go`、`document_answer_test.go`：解析分析并复用查询规范化；读取实际工具 JSON；提供空候选固定拒答；解析模型回答、按本次片段身份精确匹配并复制来源。结构错误标记 `answer/decode`，语义组合或引用错误标记 `answer/validate`；失败不返回部分结果。
- `internal/tool/search.go`、`search_test.go`、`search_integration_test.go`：只导出原 DTO 为 `DocumentHit`、`SearchOutput` 并更新测试引用，保留 JSON 字段、Top-3、32 KiB 裁剪算法和工具执行行为。
- 测试覆盖四个不同引用超限、重复身份、伪造文档/版本/序号、不可通过修剪或大小写转换匹配、其他调用证据隔离、裁剪后快照、固定拒答、非 null 数组、来源切片双向隔离以及 16 路并发调用。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 三包定向普通测试 | 首次因沙箱无法访问 Go 编译缓存而 setup failed，测试未能执行；授权后重跑通过。未配置数据库，工具真实库用例 Skip，不算外部验收通过。 |
| 三包定向 `-race -count=3` | 三轮通过；确定性单测及既有 HTTP Fake，未调用真实模型。 |
| 全量普通测试，`PGVECTOR_TEST=1`、本机测试库 | 通过，含真实 PostgreSQL 与既有服务进程回归；对话及 Embedding 均为 Fake。 |
| 全量 `-race -count=1`，相同数据库环境 | 通过；包含最后补充的四个不同引用上限、拒答带引用和版本字段大小写断言。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、diff 空白检查 | 无格式或空白问题；新增未跟踪文件另用 `git diff --no-index --check /dev/null <文件>` 检查，避免普通 diff 漏检。 |
| 三个真实 Ollama 验收开关关闭的定向检查 | 导入、搜索、Agent 联合真实验收均明确 Skip，不算本步真实模型验证。 |

本轮全量测试没有复现既有 `TestIntegrationStartRunDifferentConversationsSameKey` 不稳定问题，不代表该问题已修复。

当前能力边界：

- 本步新增的是纯解析/校验能力与测试，不是已经可调用的 HTTP 文档模式；尚无 `RunDocuments`、强制一次搜索、空候选减少模型调用、模式幂等或引用持久化。
- 裁剪引用测试使用确定性的裁剪后工具 JSON 快照；实际字节裁剪由原工具测试单独验证。两者在真实 Agent 链路上的接线留给后续步骤。
- 校验只证明引用属于所给证据和坐标来自该快照，不证明回答语义正确或模型确实判断了证据充分性。
- 本步未运行真实 Ollama 或真实对话模型验收；本机数据库回归不代表其他 PostgreSQL/pgvector 版本已经验证。

第 1 步完成不等于总体审查通过。剩余第 2～5 步，等待 Owner 确认后再接入 Agent 文档链路。

### 第 2 步（2026-12-07）

Owner 已确认“继续下一步”，本轮只实现 Agent 文档问答链路。修改 `internal/agent/chain.go`、`prompts.go`，新增 `document_chain.go`、`document_chain_test.go`，同步本方案；保留第 1 步已有改动，未修改 HTTP、Store、迁移、配置、依赖、README 或总体计划，未提交。

实际交付：

- `Agent.New` 复用同一模型客户端和执行器，独立编译文档 Eino Chain，不执行网络探测；原 `Run` 方法、自动链节点和工具决策循环不变。`Result` 增加可选 `DocumentAnswer`，自动模式保持 nil。
- `RunDocuments` 使用分析、搜索、回答/拒答三个节点：分析模型输出短查询，复用查询规范化后固定调用一次 `search_project_docs`；不让模型选择工具、租户或检索数量，不增加决策轮次或重试。
- 将 Executor 实际输出复制为本次工具快照，再从同一 JSON 解析证据。回答 Prompt 使用该快照，引用校验使用其解析结果，不重新查询数据库或使用裁剪前候选。
- 空候选直接返回 `no_results`，仅有一次对话调用；非空候选再调用一次回答模型，返回有效引用或 `insufficient_evidence` 固定拒答。所有失败返回零值 Result，不暴露部分工具记录、Usage 或答案。
- 新增文档 Prompt，明确证据不足时拒答、精确引用身份、禁止额外坐标和额外操作；问题、摘要及工具证据只进入 user 消息，system 不包含这些数据。
- 复用原 `callModel`、`addUsage`、`finalUsage`，只计量实际对话调用；任一调用缺计量则返回 nil，零计量保持有效，溢出失败。
- 所有节点继承父 Context，在 I/O 边界及结果返回前检查取消，不重置请求预算。每次 Run 的查询、证据、引用及 Usage 独立，不存放在 Agent 共享可变状态。

新增测试入口：

- `TestRunDocumentsAnswered`：完整文档回答流程、4000 字符原问题、带引号/换行短查询、恰好两次对话和一次搜索、来源补全、父预算、证据角色及工具快照复制。
- `TestRunDocumentsRefusals`、`TestRunDocumentsEmptyEvidenceMissingUsage`：两种成功拒答、固定文本、非 null 空数组、空候选绕过回答模型、准确 Usage。
- `TestRunDocumentsInvalidAnalysisStopsBeforeSearch`、`TestRunDocumentsRejectsEmptyOrCanceledInput`：非法/过长查询、错误模型格式、空问题及已取消输入不产生后续 I/O。
- `TestRunDocumentsToolFailuresStopAnswer`、`TestRunDocumentsUsesInjectedExecutor`、`TestRunDocumentsWithoutSearchDoesNotFallback`：工具故障/超时、损坏输出、真实执行器装配到新入口、Embedding 429 分类、无搜索依赖时失败而非回退。
- `TestRunDocumentsAnswerValidation`、`TestRunDocumentsRejectsClippedCitation`：缺失/重复/伪造引用、非法拒答、嵌套字段错误、尾随数据及被裁剪片段不能作为成功答案。
- `TestRunDocumentsModelFailures`、`TestRunDocumentsUsage`：分析/回答模型失败即停止，计量缺失/零值/累计溢出规则。
- `TestRunDocumentsCancellation`、`TestRunDocumentsDeadlineDuringSearch`：分析/搜索/回答期间取消、工具返回成功时父请求已取消、空候选取消不能成功、父超时停止后续回答。
- `TestRunDocumentsAndAutoConcurrentIsolation`：同一个 Agent 同时处理 8 个文档请求和 8 个自动请求，检查两种链调用次数、问题、证据、结果和 Usage 隔离，旧模式无文档元数据。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 新增 `TestRunDocuments*` 首轮定向普通测试 | 通过；对话为 HTTP Fake，成功搜索为工具接口替身。随后新增的父超时、无搜索依赖和空候选缺计量用例包含在以下全部回归中。 |
| Agent/structuredoutput/tool/HTTP `-race -count=3` | 三轮通过；未设置数据库，数据库用例 Skip，不算真实数据库验证。 |
| 全量普通测试，真实本机测试库及 `PGVECTOR_TEST=1` | 通过，包含原自动模式、工具真实库、HTTP、Run 与服务进程回归；对话和 Embedding 均为 Fake。 |
| 同环境全量 `-race -count=1` | 通过；本轮没有复现既有 Run 并发测试不稳定问题，不认定已修复。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、diff 空白检查 | 无格式或空白问题；新增 Go 文件单独检查。 |
| 关闭开关的三个真实模型验收用例定向检查 | 导入、搜索及 Agent 真实验收明确 Skip，不算本轮真实模型验证。 |

当前边界：

- 可在 Go 代码中调用 `RunDocuments`，但 HTTP 仍调用原 `Run`，尚不能通过请求 `mode` 选择文档链；文档元数据尚不持久化，模式幂等也未实施。
- 新链成功检索使用工具边界替身，验证编排、引用和快照；生产 `New` 的执行器注入另用真实 Searcher/Executor 加 HTTP Embedding 故障 Fake 验证，没有访问数据库。既有真实工具数据库测试不等于新文档链完整真实外部验收。
- 没有验证真实对话模型的证据充分性判断或回答质量，也未运行真实 Ollama 验收；Prompt 约束不等于已证明能抵御所有文档提示注入。
- 本步完成不代表总体审查通过。还剩第 3～5 步，停等 Owner 确认；下一步是 Run 模式与引用快照持久化。

### 第 3 步（2026-12-07）

Owner 已确认“继续下一步”。本轮只修改 Store、迁移、相应测试与本方案；保留第 1～2 步已有改动，未修改 HTTP、Agent、配置、依赖、README 或总体计划，也未提交。

实际交付：

- 新增 `internal/store/migrations/0003_document_answer.sql`：只给 `agent_runs` 增加 `mode`、`document_answer` 及模式/状态组合约束。历史 Run 默认 `auto + SQL NULL`；文档成功结果必须为 JSON 对象，其他组合必须为 SQL NULL，拒绝 JSON null、数组及标量。未修改旧迁移。
- 新增 `internal/store/run_document_answer.go`：独立的 `RunMode`、`DocumentAnswer`、`DocumentCitation`；检查回答/拒答组合、1～3 条唯一引用、身份与来源范围、非 null 数组、UTF-8/NUL 和规范序列化后 32 KiB 上限。读取时额外拒绝必填字段缺失/null、未知或大小写变体字段、空对象、重复字段及 null 标题元素；错误不包含原始字段名或内容。
- 修改 `internal/store/runs.go`：StartRun 省略模式兼容为 auto，两条幂等路径都比较会话、问题和模式；GetRunResult 从持久化列读取并检查快照，不调用模型、不查询文档。元数据放在 `Run.DocumentAnswer`，最近 Run 列表投影及消息模型不变。
- 修改 `internal/store/run_completion.go`：FinishRun 校验快照、复制引用及标题切片，锁定 Run 后核对模式，再在原事务内保存 assistant、工具、Usage 和快照。失败整体回滚；FailRun 返回实际模式但没有文档成功元数据。
- 新增 `run_document_answer_test.go`、`run_document_answer_integration_test.go`、`run_document_migrations_integration_test.go`。同步 `store_test.go`、`postgres_integration_test.go` 的三条迁移断言；`document_migrations_integration_test.go` 的历史升级用例固定加载 v1/v2，保留原整行历史快照断言，不将其误改成 v3 验证。

关键测试：

- `TestDocumentAnswerValidation`、`TestDocumentAnswerSizeAndCopy`、`TestDocumentAnswerCitationBoundaries`、`TestDocumentAnswerDecodeRejectsCorruption`：形状、边界、精确 32 KiB 往返、超限、深复制与损坏拒绝；配合模式及入参组合测试覆盖访问数据库前的失败。
- `TestIntegrationRunDocumentMigrationUpgradeAndRollback`：在 v2 schema 中准备四种状态的历史 Run、消息、工具与文档数据；故障注入证明新增列和版本记录回滚，正常升级和重复迁移不改变旧字段、文档数据或历史迁移记录，旧 Run 可以查询和按默认模式重放。
- `TestIntegrationRunDocumentMigrationConstraints`：真实 SQL 验证模式、四种 Run 状态与 SQL NULL/JSON null/对象/数组/标量的组合，失败必须是 SQLSTATE `23514`，不把其他 SQL 错误当成约束通过。
- `TestIntegrationDocumentRunIdempotency`：正常入口和唯一冲突后的重查入口分别验证相同请求重放、模式/会话/问题冲突，并比较全部 Run 相关表的整行快照，确认没有隐藏写入。冲突恢复入口为直接调用验证，不声称每次测试都实际制造唯一键竞争。
- `TestIntegrationDocumentRunRoundTrip`：回答、两种拒答与精确大小上限持久化；使用新连接池查询/重放，检查答案、引用、工具和 Usage 一致；移除测试 schema 的文档三表后仍能读原快照，证明查询没有文档依赖。该验证是连接池重开，不等于第 5 步服务进程重启验收。
- `TestIntegrationDocumentRunRollbackAndFailure`：模式不匹配、非法/超限元数据、第二条工具冲突、最后 UPDATE 故障注入、已取消 Context 均不留部分数据；失败/取消 Run 没有答案、引用、工具或 Usage，终态不可覆盖。
- `TestIntegrationDocumentRunCorruptSnapshot`、`TestIntegrationDocumentRunTenantIsolation`：直接注入结构损坏或超限对象必须安全失败；相同 ID/Key 的不同租户独立，错误租户不能完成 Run，查询结果之间没有共享可变引用切片。
- `TestIntegrationDocumentRunConcurrentModes`、`TestIntegrationDocumentRunConcurrentCompletion`：不同模式同 Key 只有一个创建者；同时成功收尾及成功/失败竞争都只有一个终态，数据与胜出的状态一致。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 新增 Store 定向测试 | 首次因沙箱不能访问 Go 编译缓存而 setup failed，未执行测试；授权后重跑通过，数据库用例使用真实本机隔离 schema。 |
| Store 全包 `-race -count=3` | 三轮通过。随后补充的租户隔离和引用边界测试包含在以下最终全量普通及 race 回归中。 |
| 全量普通测试，真实本机测试库及 `PGVECTOR_TEST=1` | 通过，包含原自动模式、HTTP、Run、文档和服务进程回归；对话与 Embedding 使用 Fake。 |
| 同环境全量 `-race -count=1` | 通过；本轮未复现既有 `TestIntegrationStartRunDifferentConversationsSameKey` 不稳定问题，不认定已修复。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、diff 空白检查 | 无格式或空白问题；本步新增 Go/SQL 文件另做未跟踪文件检查。 |
| 关闭开关的三个真实模型验收用例 | 导入、搜索、Agent 联合真实验收均明确 Skip，不算本步真实模型验证。 |

当前边界：

- 本步只验证和实现 Store 能力，HTTP 仍调用旧自动模式，尚未将 Agent 文档结果转换为 Store DTO；下一步才接入两个 HTTP 入口的模式选择及响应字段。
- Store 只校验快照形状和模式，不证明引用属于本次证据或回答语义可靠；证据匹配属于第 1～2 步的 Agent 边界。
- 迁移仅在隔离测试 schema 执行，未启动开发服务或迁移开发库。只验证本机 PostgreSQL/pgvector，不代表其他版本通过；没有调用真实 Ollama 或真实对话模型。
- 本步完成不代表总体审查通过。剩余第 4 步 HTTP 接入、第 5 步进程验收与文档；停等 Owner 明确确认，不自动继续或提交。

### 第 4 步（2026-12-07）

Owner 已确认“继续下一步”。本轮只修改 `internal/httpapi` 与本方案，保留第 1～3 步的改动，没有修改 Agent、Store、迁移、启动入口、配置、依赖、README 或总体计划，也未提交。

实际交付：

- 修改 `agent.go`：`POST /agent` 通过 RawMessage 区分 mode 省略与 null；两个入口共用严格模式解析和执行分派。省略/auto 走原 `Run`，documents 走 `RunDocuments`。文档成功响应增加 mode 和 document_answer；原 answer/tool_calls 保留，临时请求不写 Run。
- 修改 `runs.go`：创建 Run 前校验 mode，将模式传给 StartRun、FinishRun；Agent 引用显式转换成 Store DTO。首次 201 从 FinishRun 返回的快照映射元数据，GET/重放从 GetRunResult 映射。documents 的所有状态都标识 mode，仅 succeeded 返回 document_answer；auto 和历史 Run 不增加字段。
- 新增 `document_answer.go`：集中定义 HTTP 文档响应 DTO 和 Agent→HTTP、Agent→Store、Store→HTTP 三条具体转换；逐字段映射并复制标题路径和引用切片，保留 nil/空数组的区别，不添加通用转换框架。
- 修改 `test_helpers_test.go`：原 Fake Store 的创建/完成返回值携带模式和快照，维持现有测试边界；没有新增生产注入接口。
- 新增 `document_answer_test.go`、`document_answer_integration_test.go`：前者覆盖 HTTP 校验、分派、转换、错误和查询响应；后者运行真实 Handler、Agent、Searcher、Store 与隔离 PostgreSQL，对话及 Embedding 为 HTTP Fake。

关键验证：

- `TestDocumentModeRequestValidation`：两个入口均拒绝 null、空/空白、大小写/非法值、错误类型、NUL、重复或大小写变体字段；有/无模型配置时均在 ID、StartRun、模型调用前返回 400，错误包络和单条脱敏日志不变。
- `TestDocumentModeAutoCompatibility`、`TestDocumentModeWithoutConfiguredModel`、`TestDocumentModeRequestBounds`：省略/显式 auto 保持原三次对话调用和响应形状；无模型 documents POST 为 503；4000 字符上限和 16 KiB body 上限不变。
- `TestDocumentModeEarlyAgentFailures`、`TestDocumentModeCancellationAndDeadline`：非法分析/查询、缺检索依赖、模型 429/408、父请求超时与主动取消保持原错误分类，失败不继续执行，持久化请求使用脱离请求取消的 Context 收尾。
- `TestDocumentAnswerConversions`、`TestDocumentRunQueryAndReplaySnapshots`：精确引用字段、双层切片复制、空数组、四种 Run 状态和无模型 GET；查询和重放不执行模型或再次收尾。
- `TestIntegrationHTTPDocumentResults`：真实库验证有效引用、无候选拒答、证据不足拒答，瞬时请求零写入，持久化回答/引用/工具/Usage 一致；更新当前文档后，GET 与重放仍返回旧快照，同 Key 切换模式 409 且零写入、零模型调用。消息列表及最近 Run 列表维持原形状；nil Agent 装配时 GET 可用、执行 POST 仍 503。
- `TestIntegrationHTTPDocumentFailures`：伪造引用映射 answer/validate，非法回答 JSON 映射 answer/decode，对话 429/408 保留分类，Embedding 429 映射 tool/execute 和 502。失败 Run 没有部分答案、引用、工具或 Usage，失败重放不重新执行。
- `TestIntegrationHTTPDocumentPersistenceFailure`：在最后的终态 UPDATE 注入约束错误，HTTP 返回 RUN_PERSISTENCE_FAILED；收尾事务回滚，Run 保持 running，只留下创建阶段的用户消息，不自动二次 FailRun。
- 真实库直接注入 `{}` 损坏快照：GET 返回 500 INTERNAL_ERROR，重放返回 500 RUN_PERSISTENCE_FAILED，不静默遗漏引用或重跑模型；对应 Fake 错误用例单独检查敏感错误文本不外泄。
- `TestIntegrationHTTPDocumentConcurrentModes`：同一 Handler 并发处理 4 个 auto 与 4 个 documents，请求 ID、检索词、模式、答案和日志隔离；空库文档模式只分析一次，auto 仍分析/决策/回答三次。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 首次 HTTP 测试启动 | 因沙箱不能访问 Go 编译缓存而 setup failed，未执行测试；授权后继续运行。 |
| 首轮真实库 HTTP 测试 | 两个快照一致性断言失败：测试直接比较包含 RawMessage 的结构体，误将 PostgreSQL JSONB 的排版空格视为结果变化。只修正测试为逐字段比较解析后的 JSON 值，未修改生产逻辑规避失败；重跑 HTTP 全包通过。 |
| 最终 HTTP 全包 `-race -count=3` | 三轮通过，包含后续补充的取消/超时、损坏快照、列表兼容及混合模式并发测试。 |
| 全量普通测试，真实本机测试库及 `PGVECTOR_TEST=1` | 通过，包含现有 Agent、Store、HTTP、文档与服务进程回归；模型端点为 Fake。 |
| 同环境全量 `-race -count=1` | 通过；未复现既有跨会话同 Key 测试的不稳定问题，不认定该问题已修复。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、diff 空白检查 | 无格式或空白问题；本步新增未跟踪 Go 文件单独检查。 |
| 关闭开关的三个真实模型验收用例 | 导入、搜索、Agent 真实验收均明确 Skip；不算真实 Ollama 或对话模型验证通过。 |
| 可选 Postman 状态检查 | 本机 CLI 不支持 `status` 命令；本步使用仓库已有 Go/HTTP Fake 测试，没有初始化、安装或发布 Postman 资源，此项不算验证通过。 |

当前边界：

- 两个 HTTP 执行入口已接入文档链，持久化入口已串起 Agent→Store→查询/重放；完成的是第 4 步，不代表本阶段总体审查通过。
- 本步新验收运行的是进程内 Handler 和真实客户端/数据库，模型为 HTTP Fake；全量测试中的服务进程用例仍是既有能力回归，不等于第 5 步新增文档模式重启验收。
- 没有验证真实对话模型的语义质量或证据充分性判断；没有调用真实 Ollama。只验证本机 PostgreSQL/pgvector，不推断其他版本已通过。
- 没有启动开发服务、迁移开发库或写开发文档数据；隔离测试 schema 和 HTTP Fake 随测试清理。
- 只剩第 5 步进程验收与文档。停等 Owner 明确确认，不自动继续、审查或提交。

### 补充：可直接 Debug 的流程单测（2026-12-07）

Owner 要求新增无需外部环境的流程单测。本次仅补充测试，不推进第 5 步。

- 改动：新增 `internal/agent/document_flow_test.go`，在 `chain_test.go` 的既有 Fake 构造函数中抽取可指定超时的测试助手；原测试保持 30 秒，本用例使用 30 分钟方便断点停留。
- 单一入口 `TestDocumentAnswerFlow`，依次执行正常回答、无候选拒答、证据不足拒答和伪造引用失败；使用真实 `RunDocuments`、链节点及结构化校验，模型 HTTP 和工具检索使用确定性 Fake。
- 数据流：问题 → 分析 JSON → 查询规范化 → 一次工具检索 → 证据 JSON → 回答解码与引用匹配/拒答 → Result；断言来源坐标、工具快照、调用次数和 Usage，非法引用必须返回 `answer/validate` 且无部分结果。
- 不新增生产 API、依赖或数据结构，不连接 PostgreSQL/Ollama，不覆盖 HTTP 接入、SQL 持久化或进程重启。
- 实施：补测试与中文流程注释，运行定向普通/race 测试、Agent 回归、vet 和格式检查，汇报后停等。
- 验证入口：`go test ./internal/agent -run '^TestDocumentAnswerFlow$' -count=1 -v`；SDK 使用 `AGENTS.md` 第 6 节中的绝对路径，调试需要更长暂停时可设置 `-timeout=30m`。

实际结果：首次启动因沙箱无法访问 Go 编译缓存而 setup failed，未执行用例；授权后定向测试通过。最终 Agent 全包普通测试、全包 `-race -count=1`、`go vet ./internal/agent` 均通过；两个改动 Go 文件的 gofmt 检查和 diff 空白检查通过，新增文件单独检查。未执行真实模型、真实数据库或新进程验收，没有修改生产代码或提交。

### 第 5 步（2026-12-07）

Owner 明确要求撤回中间提交 `3b9f215`，完成本步后重新提交。已通过 soft reset 回到 `a3013eb`，保留第 1～4 步和 Debug 单测的全部改动；不改写更早历史，不包含其他目录或 `plan_from_dsh` 的无关文件。

实际交付：

- 新增 `cmd/server/document_answer_integration_test.go`：`TestIntegrationDocumentAnswerAfterRestart` 使用带 race 的真实服务子进程、真实 PostgreSQL 隔离 schema、HTTP Fake 对话及 Embedding；复用已有构建、启动、终止、快照和日志助手，没有新增生产测试注入接口。
- 在 `document_search_real_test.go` 增加 `TestRealDocumentAnswerAcceptance`，复用 `AGENT_DOCUMENT_SEARCH_REAL_TEST=1` 开关和固定回环转发器，真实调用 Ollama/BGE-M3。与普通进程回归共用业务断言，只替换向量端点和自检索距离容差；不会回退 Fake。
- 扩展既有 `documentAgentFake` 的有限脚本，支持文档模式的分析/可选回答；校验查询、完整证据、消息角色和调用次数，旧自动模式脚本保持原行为。`main_integration_test.go` 只补充模式幂等冲突的固定错误文本断言。
- 两个入口均验证正常回答、无候选拒答、证据不足拒答、伪造引用和非法回答 JSON；Fake 用例另验证 Embedding 429。持久化失败路径只保留 user 消息和 failed Run，无答案、引用、工具或 Usage；临时请求全表快照不变。
- 通过独立导入夹具生成预期引用，验证当前版本和租户边界、完整来源坐标、工具快照和对话 Usage。更新当前文档后，再 GET/重放及有/无 Key 重启读取，仍返回原版本引用、拒答与失败快照；无 Key 执行 POST 为 503。
- 读取/重放阶段对真实转发器禁止转发；所有查询和重放零额外对话/Embedding 调用、零表写入。验证模式冲突 409、auto 原行为、日志脱敏、进程退出和 schema 清理。
- README 补充模式选择、请求示例、引用/拒答响应、错误与幂等规则、迁移和调试/验收命令；总体计划和本方案同步真实进度，不把第 6 阶段质量验收写成已完成。

实际验证：

| 检查 | 结果与边界 |
| --- | --- |
| 首次定向命令 | URL 未加引号，被 zsh 的 `?` 通配规则拦截；测试未启动。修正命令引号后执行，不是产品失败。 |
| 两个新增验收首轮 | 均通过；普通用例 Embedding 为 Fake，真实用例为 Ollama `0.40.19` / `bge-m3:latest` 固定摘要 / 1024 维，数据库为 PostgreSQL `17.12` / pgvector `0.8.7/public`。 |
| 显式开启所有真实开关的全量 `go test ./... -count=1 -timeout=8m` | 通过，包含真实导入、搜索、自动 Agent 和文档问答验收；对话模型均为 Fake。 |
| 同环境全量 `-race -count=1` | 通过。既有跨会话同 Key 并发问题本轮未复现，不认定已修复。 |
| 五个服务进程用例 `-race -count=3` | 三轮全部通过：QueryAfterRestart、AgentDocumentSearch、DocumentAnswerAfterRestart、RealAgentDocumentSearchAcceptance、RealDocumentAnswerAcceptance。 |
| `go vet ./...`、`go build ./...`、gofmt、diff 空白检查 | 通过，新增未跟踪测试文件单独检查。 |
| 移除数据库和真实开关 | 两个新增用例明确 Skip；不计作真实验收通过。 |
| 真实开关开启但缺数据库 | `TestRealDocumentAnswerAcceptance` 明确 FAIL，退出码 1；这是预期负向探针，证明不会静默 Skip 或降级。 |
| 清理检查 | 所有测试子进程正常终止，连接释放；只读 SQL 检查 `test_restart_%` schema 数量为 0。未启动开发服务或写开发库。 |

三轮进程验收命令：

```bash
env -u GOROOT AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^(TestIntegration(QueryAfterRestart|AgentDocumentSearch|DocumentAnswerAfterRestart)|TestReal(AgentDocumentSearchAcceptance|DocumentAnswerAcceptance))$' \
  -race -count=3 -v -timeout=8m
```

当前边界：五步已实施并提交 `08f6997`，2026-12-08 总体审查通过且 Owner 已确认。真实验收只证明本机版本下的接线、来源校验和快照一致性；不证明真实对话模型语义质量、证据充分性判断、所有提示注入防护、其他版本兼容、数据库重启或运行恢复。第 3 周未闭环；第 6 阶段另按 Owner 已确认的[质量验收方案](week3-stage6-rag-quality-baseline.md)分步推进。

### 5.7 总体审查与确认（2026-12-08）

- 审查实际提交差异 `a3013eb..08f6997`，覆盖约定八个维度，未发现本阶段必须修改的问题，Owner 已确认通过。
- 重新执行全量普通/race、vet、build、格式和差异检查，均通过；显式启用原有真实数据库及 Embedding 开关，对话模型仍为 Fake。
- 新旧五个进程验收用例连续三轮 race 通过；确认缺配置为 Skip、真实开关开启但缺数据库时按预期 FAIL，不计作业务成功。
- 清理后 `test_restart_%` schema 残留为 0。审查未修改代码或提交，真实对话质量仍待第 6 阶段验收。
