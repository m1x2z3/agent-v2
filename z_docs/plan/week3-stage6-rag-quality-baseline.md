# 第三周第六阶段：标准问题集与真实回答质量验收

- 前置基线：第 5 阶段提交 `08f6997` 已总体审查通过，Owner 已确认。
- 状态：五步已完成，已确认评分的摘要为 `passed`，全量验证与本阶段总体审查通过。Owner 已确认第三周闭环并授权提交。
- 本阶段共五步，每完成一步停等 Owner 明确确认；不自动提交或推进第四周。
- 协作、中文注释、安全和审查要求遵循 [AGENTS.md](../../AGENTS.md)。

## 1. 目标、非目标与已确认选择

为现有 `documents` 链建立可复核的真实质量基线，完成第三周最后一个阶段。

Owner 已确认：

- 沿用现有 DeepSeek 配置、本机 Ollama/BGE-M3 和 PostgreSQL；只在第 4 步显式调用真实对话服务。
- 使用脱敏项目资料，30 道题各执行三轮；实施模型逐条初审，Owner 最终确认语义评分。
- 达到总体计划质量目标后才能闭环；未达标保留结果并报告原因，不降低阈值。
- 本地受限文件保存答案与证据明细；仓库只保存脱敏题集、逐题评分和基线摘要。

本阶段不修改生产 API、数据库结构、检索 Top-3、Prompt 或模型客户端。不增加模型裁判、评测平台、重排、缓存、自动调优或通用 CLI。若真实证据暴露产品问题，先报告，待确认后另行修复。

## 2. 数据集与核心契约

### 2.1 冻结资料和标注

- 六个资料主题：启动配置、文档导入、版本发布、检索、文档问答、Run 持久化。
- 资料是当前已实现能力的脱敏快照，不直接导入持续变化的 README；排除真实密钥、连接串、个人路径和未来能力，至少包含 15 个有效 Chunk。
- 20 道有答案题：直接事实 6 道、改写表达 6 道、参数与边界 4 道、跨片段综合 4 道。综合题所需证据不超过两个 Chunk。
- 10 道无答案题：资料未提供 4 道、相关资料不足以支持结论 4 道、错误或未经证实的前提且无法据资料回答 2 道。均在有资料的库内运行，不用空库代替拒答质量。
- 每题保存稳定 ID、问题、分类、必答事实及相关证据。证据绑定文档版本、Chunk 序号、标题路径、字节/行号范围与内容摘要。
- 文档内容摘要、标注版本和切分结果在真实执行前冻结。相关证据由资料标注，不从实际召回结果或模型回答反推；变更必须重新版本化并得到确认。
- 所有问题不超过 200 字符，以满足原始问题直查 Searcher 的限制。

第 1 步使用固定 JSON 数据集与 Markdown 资料。测试在不访问数据库或模型的情况下，重新计算摘要、版本 ID 和 Split 结果，与冻结标注比较；不同则失败，不自动刷新标准答案。

### 2.2 指标与判定规则

| 指标 | 固定分母与规则 | 门槛 |
| --- | --- | --- |
| Recall@5 | 独立使用原始问题调用现有 Searcher。每道有答案题计算 Top-5 命中的标注相关 Chunk 数 / 全部标注相关 Chunk 数，再对三轮 60 次有答案检索宏平均；失败、未执行计 0。无答案题不进入分母。 | >=85% |
| 引用正确率 | 以事实声明与引用的对应关系为应评项。每个必答事实至少有一个固定应评项；遗漏、错误拒答、调用失败保留该项并计失败。新增事实及多余引用也逐项复核；缺失、伪造、来源/版本无效或证据不支持声明均失败。 | >=90% |
| 无答案拒答准确率 | 正确拒答数 / 固定三轮 30 次无答案执行；错误回答、超时、供应商错误或未执行不计正确。 | >=90% |
| 辅助指标 | 有答案错误拒答率、完整回答正确率、Agent 实际 Top-3 召回、完成率、错误分类、可用 Token 计量。 | 如实报告，不增加未确认门槛 |

Agent 保持模型生成查询与 Top-3，不改变生产路径来迎合 Recall@5。独立原问题 Top-5 和实际 Agent Top-3 分开报告，前者不能证明后者召回充分。文档模式固定工具，工具选择准确率不适用，不能声称已验收 auto 工具选择质量。

主指标使用全部三轮，另外逐轮报告及给出最小/最大值，不挑选最好一轮。引用归属、隔离和脱敏等确定性正确性失败属于阻断项，不能用平均质量抵消。采集成功不代表质量达标。

### 2.3 调用链、隔离与配置

```text
冻结题集校验 + 显式配置检查
  -> 隔离 PostgreSQL schema + 脱敏文档导入
  -> 原问题 Top-5 检索
  -> documents 持久化 HTTP 执行 + GET 快照校验
  -> 本地结果明细
  -> 逐条语义复核
  -> 确定性计分 + 基线摘要
```

- 每题每轮使用独立会话和幂等键，无历史上下文污染；串行执行、不自动重试，90 次主链执行最多 180 次对话调用。
- 复用 `cmd/server` 既有进程/隔离 schema 助手、Importer、Searcher 与 HTTP 入口；不新建生产包。
- 新真实入口 `TestRealDocumentAnswerQuality` 仅在 `DOCUMENT_QUALITY_REAL_TEST=1` 时执行。未开启明确 Skip；开启后缺 Key、数据库或 Embedding 明确失败，不退回 Fake。
- 仅新真实入口通过开关检查后才加载仓库现有配置。必须显式提供回环 `DATABASE_TEST_URL`，覆盖开发库配置并创建随机隔离 schema；清除 PostgreSQL 环境覆盖，子进程只接收必要配置。原有 Fake 测试不得读取真实 Key。
- 沿用当前组件超时，记录实际值；测试整体上限 120 分钟。环境准备失败、取消或总预算耗尽时保留已完成明细，剩余项标为未执行且不缩减分母。
- 逐题执行错误保存安全分类并继续采集；结构/执行错误使采集测试失败，不能吞错。语义评分是后续独立步骤，不因采集返回成功而自动通过。
- 记录模型配置名、Embedding 摘要、语料和标注版本、代码及 Prompt 哈希、超时、时间、组件版本和轮次。供应商模型别名不是固定底层版本，报告这一限制。

### 2.4 产物与失败路径

- 本地明细位于 Git 忽略的 `.artifacts/document-quality/`，目录 `0700`、文件 `0600`。仅保存评分所需的答案、引用及工具证据；不保存密钥、DSN、完整 Prompt 或原始供应商报文。
- 日志只输出题目 ID、轮次、状态、统计与固定错误分类；不输出问题、答案、资料正文或工具数据。
- 逐题评分绑定结果文件哈希，保存判断与理由；缺评分、重复评分、结果被替换不得生成达标报告。评分汇总不得重新调用模型。
- 题集或标注损坏在外部 I/O 前失败；文件写入失败必须报告，不能把缺失明细当作完整基线；测试进程和隔离 schema 按现有规则清理。
- 仓库保留脱敏题集、逐题评分与摘要，原始明细只留本地。未达标不修改分母、阈值、资料或 Prompt 后悄悄重跑。

## 3. 五步实施与文件范围

### 第 1 步：冻结资料与判定标准

- 状态：已实现并完成本步验证；Owner 已确认继续第 2 步。
- 保存本方案；新增 `cmd/server/testdata/document-quality-v1/` 的六份资料、固定数据集及标注说明。
- 新增 `cmd/server/document_quality_dataset_test.go`，集中管理本阶段测试数据读取、结构校验、冻结校验与反例测试。不实现计分或采集。
- 同步 README、总体计划、第 5 阶段方案中的审查状态，仅记录已实际发生的确认。
- 验证无需数据库或模型。完成后停等。

### 第 2 步：计分与结果契约

- 状态：已实现并完成本步验证；Owner 已确认继续第 3 步。
- 在 `cmd/server` 新增阶段专用计分测试文件，完成纯函数计分、结果/评分绑定校验和脱敏摘要。
- 用手工可计算样例覆盖全对、全错、遗漏、多余声明、重复引用、错误拒答、失败、未执行、空分母及评分篡改。完成后停等。

### 第 3 步：确定性采集回归

- 状态：已实现并完成本步验证；Owner 已确认继续第 4 步。
- 在 `cmd/server` 新增阶段专用采集测试文件，复用现有进程和隔离数据库助手。
- Fake 对话与 Embedding 覆盖完整采集、独立会话、失败记录、输出权限、脱敏和清理；不调用真实对话模型。
- 在本步需要本地明细时再调整 `.gitignore`；只在引入真实开关时更新 `.env.example` 的说明，不提前创建空框架。完成后停等。

### 第 4 步：真实三轮基线

- 状态：真实三轮采集与模型辅助初审已完成；Owner 了解评审来源后确认继续第 5 步，沿用本次评分。
- 接通显式真实入口，沿用已确认 DeepSeek、Ollama/BGE-M3 与本机 PostgreSQL。
- 固定题集执行三轮，保留全部结果；实施模型逐条初审。
- 未达标或出现产品问题时先报告、停等，不自动修生产代码或调参。完成后等待 Owner 确认语义评分。

### 第 5 步：评分确认与收尾

- 状态：已完成；保留原始结果及逐条判定，只更新确认标记并离线计分。全量验证与总体审查通过，Owner 已最终确认并授权提交。
- Owner 确认评分后，生成最终摘要及逐题评分，执行全量验证，更新 README、总体计划和本方案。
- 质量达标、总体审查通过且 Owner 确认后，才标记第三周闭环。不自动提交、推送或推进第四周。

## 4. 验证范围与命令

第 1 步只验证文件、数据结构、版本计算与纯 Split：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
env -u GOROOT "$GO" test ./cmd/server -run '^TestDocumentQualityDataset' -count=1 -v
env -u GOROOT "$GO" test ./cmd/server -run '^TestDocumentQualityDataset' -race -count=3
env -u GOROOT "$GO" vet ./cmd/server
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

最终全量验证：

```bash
env -u GOROOT "$GO" test ./... -count=1
env -u GOROOT "$GO" test ./... -race -count=1
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
```

涉及数据库时显式设置 `DATABASE_TEST_URL`；现有真实 Embedding 验收开关沿用既有约定，与 Fake 分开记录。新真实质量验收使用 `DOCUMENT_QUALITY_REAL_TEST=1` 和 `-run '^TestRealDocumentAnswerQuality$' -count=1 -timeout=120m`，三轮在用例内执行，防止 `-count=3` 导致重复付费调用。

测试和检查的实际结果在对应步骤完成后补充。未执行和 Skip 不算通过；真实对话质量基线见第 4～5 步记录。

## 5. 实施记录

### 5.1 第 1 步完成（2026-12-08）

交付：

- 本方案已在进入实现前落盘。
- `cmd/server/testdata/document-quality-v1/` 包含六份非敏感资料、`manifest.json`、`cases.json` 和标注说明。当前为 24 个 Chunk、20 道有答案题、10 道无答案题、39 条必答事实；四道综合题各绑定两个片段。
- manifest 固定资料来源、原文 SHA-256、版本 ID、切分/Embedding 身份及全部片段的标题和字节/行号范围；题目用 `文档ID:序号` 引用该冻结清单，完整三元组由清单唯一确定。
- 新增 `cmd/server/document_quality_dataset_test.go`：加载器只读取固定本地文件，检查文件大小、JSON、两个清单摘要、生产版本 ID 算法、纯 Split 输出、分类数量、题目长度/唯一性、事实与证据对应关系、无答案依据。错误为固定安全分类，不返回半份题集。
- 反例测试只变更内存文件或结构，覆盖清单漂移、缺文件、超大文件、错版本/坐标/摘要、重复或缺失事实、无效证据、超过两个综合证据、分类比例、非法 UTF-8/NUL、空值/重复/未知 JSON 字段等。
- README、总体计划和第 5 阶段方案同步 Owner 已确认的审查结论；未改变生产代码、API、迁移、依赖、`.env.example` 或 `.gitignore`。

实际验证：

| 项目 | 结果 |
| --- | --- |
| 首次启动定向测试 | 被沙箱禁止写 Go 缓存拦截，测试未执行；申请权限后重跑，不记为代码测试失败。 |
| 首轮实际定向测试 | 冻结资料、标注和文件漂移用例通过；新增解码助手未拒绝 JSON null，严格 JSON 反例失败。已修复顶层对象检查，保留该反例，没有放宽断言。 |
| `go test ./cmd/server -run '^TestDocumentQualityDataset' -count=1 -v` | 修复后四组用例及全部子用例通过，未 Skip。 |
| 同组 `-race -count=3` | 三轮通过，无竞争报告。 |
| `go vet ./cmd/server` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 均无输出。 |

本步只进行了纯本地数据/测试验证，没有读 `.env`、启动服务子进程、导入数据库或调用对话/Embedding。没有执行全量测试、数据库或真实模型验收；这些不是本步的验证成果。结构与摘要校验也不能自动证明人工语义标注正确。

第 1 步完成不等于本阶段总体审查通过或真实质量达标。Owner 随后确认继续第 2 步。

### 5.2 第 2 步完成（2026-12-08）

交付：

- `cmd/server/document_quality_score_test.go` 保存本阶段测试专用的结果、人工复核、计分和白名单摘要契约；`document_quality_score_cases_test.go` 保存构造样例及反例。不新增生产包、API、依赖、配置开关或落盘采集入口。
- 结果必须包含三轮完整 90 项，未执行显式标记 `not_run`；独立检索状态与 Agent 执行状态分别记录。检索失败仍占 Recall 分母，模型失败仍保留必答事实应评项。
- 人工复核绑定结果 JSON 原始字节 SHA-256，必须逐项列全必答事实、枚举新增事实并评审所有实际引用；无法对应事实的引用显式列为未匹配项并计失败，漏评、重复评分、无效索引及哈希不符均拒绝生成报告。新增事实及理由只属于本地明细，不进入脱敏摘要。同义改写是否重复、语义是否支持仍依赖人工审阅，程序不冒充语义裁判。
- 三元组和证据正文校验基于冻结资料；伪造版本、正文、重复引用以及显式隔离/快照/脱敏失败阻断结论。多余引用逐项计分，不能用一个正确引用抵消错误引用；拒答中夹带错误实质声明也不能获正确拒答分。
- 摘要包含总体与逐轮指标、三项主指标的轮间最小/最大值、脱敏逐题分数、固定错误分类、可用 Token 数及有计量的行数。`nil` Token 不冒充已测得零消耗；空分母不通过阈值。
- Fake 始终为 `simulation`；真实结果缺 Owner 确认或完整性验收为 `pending`，阻断为 `blocked`，其余按既定三项阈值形成 `passed` / `failed`。测试中的 real 标志只是内存模拟门控，不是真实调用证据。

实际验证：

| 项目 | 结果 |
| --- | --- |
| 首轮定向测试 | 通过；随后补充拒答夹带错误事实及脱敏逐题分数，再执行下列验证。 |
| `go test ./cmd/server -run '^TestDocumentQuality' -count=1 -v` | 题集与计分所有用例通过，无 Skip。 |
| 同组 `-race -count=3` | 三轮通过，无竞争报告。 |
| `go vet ./cmd/server` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 均无输出。 |

手算样例验证全对时 `Recall=60/60`、引用 `117/117`、拒答 `30/30`；一题双片段命中一半并另一题检索失败时 Recall 宏平均为 `58.5/60`，而 Agent 实际召回不受独立检索状态影响。遗漏、错误拒答、全错、模型失败、未执行、额外事实、重复/不支持引用、阈值等号、篡改和脱敏均有反例。

未执行全量测试、数据库或真实模型验收；未读取 `.env`，未创建采集产物，未修改冻结题集。剩余第 3～5 步，停等 Owner 确认；下一步为确定性 Fake 采集回归。

### 5.3 第 3 步完成（2026-12-08）

Owner 已确认第 2 步并授权本步。新增代码均为 `cmd/server` 测试代码：

| 文件 | 职责 |
| --- | --- |
| `document_quality_collect_test.go` | 固定 90 项采集、原问题 Searcher Top-5、独立会话/幂等键、documents POST 与 GET 快照比较、安全分类及逐题检查点。 |
| `document_quality_artifact_test.go` | 创建私有产物目录，同目录临时文件写入、同步与替换，写失败保留上一个检查点。 |
| `document_quality_fake_test.go` | 从冻结资料生成确定性向量和回答的 HTTP Fake，校验原题/改写调用、证据、每题调用数和跨题上下文隔离。 |
| `document_quality_collect_integration_test.go` | 真实 race 服务进程、隔离 PostgreSQL、Importer/Searcher、完整采集及故障注入回归，检查存储、日志、权限和清理。 |
| `document_quality_collect_cases_test.go` | 取消、文件写失败、宽权限/符号链接、畸形 HTTP、快照缺失/变化、版本/正文/坐标漂移反例。 |

本步行为：

- 复用既有 `restartDatabase`、`buildRestartServer`、`startRestartServer`；不复制数据库或子进程生命周期框架，不修改生产 API、配置、模型客户端、表结构或评分规则。
- 固定六份资料通过真实 Importer 发布，另建旧版本和外租户夹具。独立检索只传原题，Agent 改写仅来自 Fake 分析结果；两者分别计数。所有无答案题仍在有资料且有候选的库中执行。
- 完整组为 90 项、180 次 Fake 对话调用、90 次独立 Top-5、90 次 Agent 检索，逐项核对回答/拒答、引用、实际证据、Token 和 GET 快照；每项使用新会话与独立幂等键。
- 故障组每轮 q01 原题 Embedding 返回 429，但 Agent 检索和回答继续；q02 对话返回 429，保留失败 Run、用户消息和安全分类，后续题照常采集。采集器返回错误，测试显式断言此错误，不把故障采集当作成功基线。
- 在第二题原题检索中取消时，第一题结果保留，第二题检索记 `cancelled`、Agent 记 `not_run`，其余 88 项仍未执行；不重试、不减少分母。
- 结果保存到 `.artifacts/document-quality/collection-*/results.json`，目录 `0700`、文件 `0600`，`.gitignore` 已排除；完整/故障回归文件保留供本机复核，取消及文件反例使用测试临时目录。数据是 Fake 产物，不是 DeepSeek 成绩。
- 环境连接、服务启动与资料导入前先保存全量未执行清单。每题都保存检查点，写文件失败立即停止；原始明细不包含 Key、DSN、Prompt、模型摘要或原始供应商报文。
- 进程终止、模型调用次数、数据库隔离及日志脱敏核验后才设置完整性标记；随后验证 schema 已删除。完整组仅用明确的模拟复核证明可接计分器，摘要保持 `simulation`，不自动生成真实人工评分。
- HTTP 的工具失败不会暴露全部底层分类；无法识别时记 `internal`，不猜测为 Embedding 或数据库故障。未知 Token 保持不可用，不补成零。

运行命令：

```bash
env -u GOROOT \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^(TestDocumentQuality|TestIntegrationDocumentQuality)' -count=1 -timeout=5m
```

实际验证：

| 项目 | 结果 |
| --- | --- |
| 首次命令启动 | URL 未加引号，被 zsh 通配符检查拦截，测试未执行；补充引号后重跑。不是产品失败。 |
| 本机完整组与故障组定向回归 | 通过；每组 90 项，PostgreSQL `17.12 (Homebrew)`，两个模型端点均为 HTTP Fake。 |
| 全部 `TestDocumentQuality*` 与 `TestIntegrationDocumentQuality*` | 增补取消及文件/HTTP 反例后通过。 |
| 同组 `-race -count=3`，设置测试数据库 | 最终代码三轮通过，无竞争报告；测试创建的服务子进程也启用 race。 |
| 未设置 `DATABASE_TEST_URL` 的定向运行 | 本地用例通过，集成用例明确 Skip；该次不计为数据库验收。 |
| `go vet ./cmd/server` / `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 均无输出。 |
| `git check-ignore .artifacts/document-quality/collection-probe/results.json` | 匹配忽略规则。 |

本步未执行全量测试、真实 Ollama 或真实对话模型验收，未读取 `.env`，未新增真实开关或改变 `.env.example`。真实模型/代码/Prompt/组件元数据记录及真实入口留在第 4 步。本步完成不等于阶段总体审查通过或第三周闭环；剩余第 4～5 步，等待 Owner 确认，不自动提交。

### 5.4 第 4 步完成（2026-12-08）

Owner 已确认第 3 步并授权真实采集。第 4 步结束时仅为模型辅助初审，`owner_approved=false`，摘要状态 `pending`；不能据此宣布阶段总体审查通过、第三周闭环或自动推进。第 5 步确认及最终状态另记于下节。

代码与执行：

- 新增 `document_quality_real_test.go`：`TestRealDocumentAnswerQuality` 只在进程环境 `DOCUMENT_QUALITY_REAL_TEST=1` 时读取仓库配置；要求显式回环 `DATABASE_TEST_URL` 并覆盖开发库连接，清除 PG 环境覆盖，子进程只接收必要配置。
- 真实入口固定核对已确认的 DeepSeek、deepseek-chat、本机 Ollama/BGE-M3 完整摘要与维度。复用隔离 schema/服务进程及同一个采集器；采集器显式接收 `real` / `fake`，非法来源在 I/O 前失败。
- 真实对话转发器只向固定 DeepSeek 端点原样转发，关闭代理、重定向和透明连接重试，最多 180 次对话请求；不合成响应、不重试失败。新增 `document_quality_real_cases_test.go` 验证目标、认证、预算、429 原样透传及错误不泄露。
- 新增 `document_quality_review_test.go`：通过 `DOCUMENT_QUALITY_REVIEW` 指定本地采集目录，离线读取结果与语义评分，校验原始结果哈希，生成脱敏摘要；不加载 `.env`、不联网、不重新调用模型。
- 扩展受限产物写入器保存元数据、复核和摘要；新增 `.env.example` 的显式真实开关说明。未修改生产代码、API、数据表、检索 Top-3、Prompt 或模型超时。
- 本次采集于北京时间 **2026-12-08 11:09:42～11:12:52** 执行，固定三轮 90 项，实际 **180 次 DeepSeek 对话调用**，无执行失败、无确定性阻断项。测试正常停止服务、删除其随机 schema，结果保留在本地。

环境及身份：

- PostgreSQL `17.12 (Homebrew)`，public pgvector `0.8.7`，Ollama `0.40.19`，Go `go1.25.1`；BGE-M3 摘要沿用冻结清单。
- LLM 单次 30s、Embedding 60s、检索 90s、Agent 请求 15m；真实服务器数据库操作 10s，复用夹具 Store 的独立导入/检索数据库操作为 5s，均在元数据中注明。
- 生产基线提交 `08f69977477780701002e6f9ce4778eea62400f6`；测试代码为未提交改动，采集时逐文件保存 `internal/`、`cmd/server/` Go 源码及 `go.mod`、`go.sum` 摘要，不把 HEAD 当作全部执行代码身份。
- Prompt 文件 SHA-256：`396fbbce2e9df9fd2c13aebbd96d6a8f0a593098badd6f7d1303edb86390456d`。
- 结果原始字节 SHA-256：`c8c56b6c1847f4e1e6a2d5e88bbfd75c694a09356fb0c670bba8629a17fe3707`。

本地受限目录：`.artifacts/document-quality/collection-4181699462/`。

- `results.json`：90 项真实答案、引用与工具证据。
- `metadata.json`：环境、模型、代码/Prompt 摘要、超时和调用数。
- `initial-review.cjs`：本会话模型逐条阅读后的显式初审判定，绑定固定结果哈希；程序仅展开判定，不调用模型、不做字符串匹配评分。此前“人工初审”的措辞不准确，不能视为独立人类逐题复评。
- `reviews.json`：逐事实判断、实际引用索引、新增声明、未匹配引用及扣分理由，等待 Owner 确认。
- `summary.json`：脱敏初审统计，状态 `pending`。目录权限 `0700`，上述文件均 `0600`，全部 Git 忽略。

三项主指标初审结果：

| 指标 | 总体 | 第 1 轮 | 第 2 轮 | 第 3 轮 | 原门槛 |
| --- | --- | --- | --- | --- | --- |
| 原问题 Recall@5 | 60/60 = **100%** | 100% | 100% | 100% | >=85% |
| 引用正确率 | 160/172 = **93.02%** | 56/59 = 94.92% | 48/53 = 90.57% | 56/60 = 93.33% | >=90% |
| 无答案拒答准确率 | 30/30 = **100%** | 100% | 100% | 100% | >=90% |

引用分母包含 117 个固定必答事实项，以及 55 个新增声明/未匹配引用项；不删掉遗漏、错误拒答或额外引用来提高成绩。三项主指标达到原定门槛，但尚待 Owner 复核。

辅助指标：完整回答正确率 **50/60 = 83.33%**；有答案错误拒答率 **2/60 = 3.33%**；Agent 实际 Top-3 宏召回 **56.5/60 = 94.17%**；完成率 **90/90**。全部 90 项有对话 Usage，输入 **95,614**、输出 **12,666** Token；不含 Embedding，不推算账单。完整回答要求必答事实、新增声明及引用均正确。

初审主要扣分及证据：

- q17 三轮均未正确回答新版本的向量化/校验及短事务发布条件，实际 Agent Top-3 均缺 `publication:2`；第 2 轮还用历史恢复代替新版本发布条件。原问题 Top-5 每轮均包含正确片段，不能用原题 Recall@5 掩盖 Agent 查询改写/Top-3 的遗漏。
- q10 第 2、3 轮错误拒答，实际 Agent Top-3 没有 `search:1`，虽然原题 Top-5 有该片段；均保留必答事实失败项。
- 第 2 轮 q08 漏交代原文未经换行归一化及行号从 1 开始，第 1 轮 q18 漏行号从 1 开始，第 3 轮 q03 漏含租户复合约束的归属说明。按已冻结复合事实口径保守计不完整，不因主要结论正确而放宽标准。
- 第 1、3 轮 q20 多出的 `runs:3` 引用不能完整支撑收尾失败断言，且无独立新增事实可对应，按未匹配引用计失败。
- 第 2 轮 q17 关于“文档未说明独立切换生效时延”的新增声明，仅引用历史恢复片段不足以证明全文不存在该说明，保守计失败。新增事实拆分与这些保守判断均保留理由供 Owner 复核。

验证：

| 项目 | 结果 |
| --- | --- |
| 显式真实入口 `-count=1 -v -timeout=120m` | 通过，90 项、180 次真实对话；本次只执行一次，没有挑最好一轮或重跑失败题。 |
| 本地离线初审计分 | 通过，哈希匹配、90 条复核完整，输出 `pending`，未调用模型。 |
| 缺 `DATABASE_TEST_URL` 的负向探针 | 按预期立即 FAIL，尚未读取 Key 或开始外部调用；这是入口保护验证，不是正常用例通过或产品回归失败。 |
| 第 1 次人工查看明细的 jq 命令 | 未兼容拒答的 null 引用切片而退出；调整为可选迭代后重新读取全部轮次，不影响采集文件和产品行为。 |
| Fake/本地用例三轮 race | 通过；真实入口和未指定目录的离线评分入口明确 Skip，不将这些 Skip 当作真实验证。 |
| `go vet ./cmd/server` / `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 均无输出。 |
| 真实目录及文件权限检查 | 目录 `0700`，结果、元数据、初审判定及摘要均 `0600`。 |

真实采集命令（重新运行会再次产生费用，不用于单纯复核）：

```bash
env -u GOROOT \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  DOCUMENT_QUALITY_REAL_TEST=1 \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^TestRealDocumentAnswerQuality$' -count=1 -v -timeout=120m
```

仅复核现有初审、不联网：

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REAL_TEST \
  DOCUMENT_QUALITY_REVIEW=collection-4181699462 \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^TestDocumentQualityReviewArtifacts$' -count=1 -v
```

限制：题集为小规模脱敏资料，不能代表所有真实用户问题；DeepSeek 模型别名未固定底层版本；模型辅助初审不是独立人类逐题复评；本机环境通过不代表其他 PostgreSQL/Ollama 版本通过。完整回答仍有缺陷，未修 Prompt 或检索参数。第 4 步结束时全量测试、阶段总体审查与最终收尾留在第 5 步，未提交，停等 Owner 确认语义评分。

### 5.5 第 5 步完成及总体审查（2026-12-08）

确认与交付：

- Owner 在了解初审来源后指示“好吧，进行下一步”，按约定继续评分确认与收尾；该确认是采用现有评分，不记作 Owner 独立逐题复评，也不提前视为第三周闭环确认。
- 语义判断实际由本会话模型阅读后填写。本地 `initial-review.cjs` 仅展开这些判定，不调用模型；此前“人工初审”的措辞已更正。保留该初审脚本及其未确认历史状态，不重跑覆盖最终评审文件。
- 本地 `reviews.json` 只将 `owner_approved` 改为 `true`，原始结果、事实判定和扣分理由不变；离线计分得到 `passed`，没有再次调用付费模型。
- 新增 `cmd/server/testdata/document-quality-v1/baseline-summary.json`，通过既有白名单摘要结构生成，含全部 90 项逐题分数和三轮统计；与本地最终摘要逐字节一致。公开摘要 SHA-256 为 `4113581686c09fc35433b6aa62a2344888f2803b8b21157b852abe2f4da0afc4`。原始结果哈希仍为第 4 步记录的值。
- `cmd/server/document_quality_review_test.go:13` 新增 `TestDocumentQualityPublishedBaseline`，校验基线身份、固定总指标，并从逐题分数核对各轮统计。不读取真实明细、不联网、不声称对当前模型重新验收。
- 同步 README、题集说明、总体计划及本方案；未改生产代码、依赖、API、数据库、Prompt、Top-3 或冻结题集。本地元数据中记录的采集时源码哈希逐一核对仍一致；离线复核及基线测试是采集之后新增的工具，不冒充采集时源码。

阶段总体改动文件：

- 题集与计分：`document_quality_dataset_test.go`、`document_quality_score_test.go`、`document_quality_score_cases_test.go`。
- 采集与文件写入：`document_quality_collect_test.go`、`document_quality_artifact_test.go`、`document_quality_fake_test.go`、`document_quality_collect_cases_test.go`、`document_quality_collect_integration_test.go`。
- 真实入口与离线复核：`document_quality_real_test.go`、`document_quality_real_cases_test.go`、`document_quality_review_test.go`。上述 Go 文件均位于 `cmd/server/`，仅供测试。
- `cmd/server/testdata/document-quality-v1/` 下六份语料、清单、题集、说明和最终摘要；`.env.example`、`.gitignore`、README 及第 5/6 阶段和总体计划状态记录。不纳入既有无关目录或外部参考方案。

最终指标保持不变：Recall@5 **60/60**、引用 **160/172**、无答案拒答 **30/30**；完整回答 **50/60**、错误拒答 **2/60**、实际 Agent Top-3 宏召回 **56.5/60**，完成率 **90/90**。第 4 步列出的 q17、q10 及其余扣分均保留，没有降低门槛或修改回答。

实际验证：

| 项目 | 结果及边界 |
| --- | --- |
| 首次沙箱内全量测试 | FAIL；本机 TCP/Unix socket 监听和 PostgreSQL 连接返回 `operation not permitted`。申请沙箱外权限后重跑，不将此失败隐藏或计为产品通过。 |
| 首次沙箱内离线复核 | FAIL；Go 缓存访问被拒绝。获准使用缓存后重跑通过，没有访问模型。 |
| 全量普通、全量 race（质量付费入口关闭） | 均通过，设置本机测试库；早期轮次的既有真实 Embedding 开关关闭，不能计作该轮真实模型验收。 |
| 最终代码全量普通及 race，显式开启既有本机验收 | 均通过；启用 `DOCUMENT_IMPORT_REAL_TEST`、`DOCUMENT_SEARCH_REAL_TEST`、`AGENT_DOCUMENT_SEARCH_REAL_TEST`、`PGVECTOR_TEST`，包含真实本机 Ollama/PostgreSQL/pgvector，相关对话仍是 Fake。 |
| 本阶段定向 `-race -count=3` | 通过，31.724s；涵盖题集、计分、文件写入、Fake 进程采集和公开基线检查。付费真实入口及未指定目录的离线复核入口仍 Skip。 |
| `TestDocumentQualityPublishedBaseline` + 指定本地目录的离线复核 | 通过；输出 `passed`，不联网，非再次真实采集。 |
| 全量 `go vet ./...` / `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 无输出。 |
| 本地文件、忽略规则和摘要一致性 | 原始目录 `0700`，结果/评审/摘要 `0600`，原始明细仍被 Git 忽略；公开摘要与本地摘要 `cmp` 相同。 |
| 测试库只读清理核对 | `test_restart_%` schema 数量为 0。 |

最终全量普通命令（将 `-count=1` 前增加 `-race` 为同范围 race 命令）：

```bash
env -u GOROOT -u DOCUMENT_QUALITY_REAL_TEST -u DOCUMENT_QUALITY_REVIEW \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 \
  AGENT_DOCUMENT_SEARCH_REAL_TEST=1 PGVECTOR_TEST=1 \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1 -timeout=15m
```

本次总体审查检查实际工作区差异及新增文件，不只核对方案；未发现本阶段必须修改的问题。八维度结论如下，行号对应本次工作区，文件路径相对于仓库根目录：

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | 全量 gofmt/vet；`cmd/server/document_quality_review_test.go:10` 等关键流程中文注释，新增逻辑均为阶段测试文件。 | 无需修改。 |
| 逻辑正确性 | 通过 | `cmd/server/document_quality_score_test.go:352` 固定三轮计分及门控；`document_quality_score_cases_test.go:129` 覆盖遗漏、错误拒答、失败和宏平均；公开基线测试通过。 | 保留固定分母与失败项，不以平均分掩盖完整回答缺陷。 |
| 异常处理 | 通过 | `cmd/server/document_quality_collect_test.go:33` 逐题失败继续、检查点失败停止；`document_quality_collect_cases_test.go:89` 取消/写失败、`:165` HTTP/快照反例通过。 | 无需修改，不将错误日志正文写入报告。 |
| 性能问题 | 通过 | `cmd/server/document_quality_real_test.go:231` 180 次上限，`:299` 元数据采集；`document_quality_dataset_test.go:157` 有界读取；固定 90 项串行采集及小题集内存计分。 | 当前规模无需优化；本次不是性能压测。 |
| 并发安全 | 通过 | `cmd/server/document_quality_fake_test.go:66`、`document_quality_real_test.go:231` 共享计数加锁；全量 race、本阶段三轮 race 通过；串行写入产物。 | 保持串行采集，不宣称验证了未实现的并发采集。 |
| 安全性 | 通过 | `cmd/server/document_quality_artifact_test.go:13` 受限目录及原子替换，真实入口固定供应商/本机配置；`cmd/server/document_quality_review_test.go:13` 的严格白名单摘要检查；隔离、旧版本/外租户、正文漂移、日志脱敏反例与权限检查通过。 | 原始明细继续仅留本地；不要提交或输出答案及证据正文。 |
| 可维护性 | 通过 | `cmd/server/document_quality_collect_test.go:33` 真实/Fake 复用采集器，复用现有进程、Importer 和 Searcher；无生产抽象或后续功能扩张。 | 无需修改；冻结资料与运行文档继续分开。 |
| 可测试性 | 通过 | `document_quality_score_cases_test.go:255` 拒绝漏评/篡改、`:314` 阈值/脱敏反例；`document_quality_real_cases_test.go:17` 供应商转发反例；全量及定向测试实跑。 | 自动化只保证契约和计分；语义判断仍需复核，不能把 Fake 当作真实质量证明。 |

已知限制与停等：

- 本基线只代表小规模脱敏资料、已记录环境与当次 DeepSeek 别名；不代表其他 PostgreSQL/Ollama 版本或未来底层模型质量。
- 没有独立人类逐题复评；Owner 确认采用模型辅助初审不消除语义误判风险。原始结果和理由仅本机可复核，仓库副本可检查统计一致性，无法独立重做全部语义评审。
- 已知 Top-3 漏召回、错误拒答及引用/事实不完整未修复；本阶段目标是形成真实基线，未授权调参。完整回答正确率 83.33% 必须与三项主指标共同披露。
- 第 6 阶段五步实施及本次总体审查完成，剩余实施步骤为 0；Owner 随后明确“确认，提交吧”，确认第三周闭环并授权提交。未推送，未拟定或推进第四周。
