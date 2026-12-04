# 第三周第三阶段：文档向量检索

- 前置基线：第 3 周第 2 阶段已审查通过、经 Owner 确认并提交 `7dee659`。
- 状态：四步已实现，总体审查发现的 CLI 满管道写入不能响应退出信号的 P2 问题已修复；2026-12-04 复审通过，Owner 已授权无问题时提交。
- 推进方式：共 4 步，每完成一步都汇报并停下，等待 Owner 明确确认。不得一次实施全部步骤，不自动提交。
- 协作、中文注释、安全与审查要求遵循 [AGENTS.md](../../AGENTS.md)。

## 1. 目标与边界

完成只读链路：问题 -> Embedding -> 当前生效文档的 Top-K Chunk -> 原文片段及来源。

已确认增加独立 `docs-search` CLI，使用 `-query` 输入问题，stdout 返回完整结果 JSON；先做 Top-K，不设置相关性阈值。

本阶段不接 Agent，不修改现有内存关键词工具 `search_project_docs`、HTTP API、回答格式或引用契约；不做拒答、重排、缓存、向量索引和数据库迁移，不增加第三方依赖。现有工具的 2 秒预算和 4 KiB 输出限制留待后续接线方案处理。

空结果只表示没有符合租户、版本及模型过滤条件的候选；非空结果不表示证据足以回答。真实检索验收不等于 RAG 质量达标。

## 2. 核心契约

### 2.1 Store 查询

- 新增 `internal/store/document_search.go`、`document_search_test.go`、`document_search_integration_test.go`。
- 方法为 `SearchDocumentChunks(ctx context.Context, params SearchDocumentChunksParams) ([]DocumentSearchHit, error)`。
- `SearchDocumentChunksParams` 包含 `TenantID`、`Embedding []float32`、`EmbeddingModel`、`EmbeddingDigest`、`EmbeddingDimensions`、`Limit`。输入在调用期间保持只读。
- `DocumentSearchHit` 包含 `DocumentID`、`VersionID`、`Sequence`、`HeadingPath`、`StartByte`、`EndByte`、`StartLine`、`EndLine`、`Content`、`Distance float64`。不返回向量，不截断原文，允许同文档多个 Chunk。
- 校验租户和模型名为非空合法文本，不隐式修剪身份字段；摘要为 64 位小写十六进制，维度为 1024，向量长度匹配且全部有限、非全零，Limit 为 1～20。非法参数及 nil Context 在访问连接池前拒绝。
- 单条参数化 SELECT 关联 `documents`、`document_versions`、`chunks`，联接包含租户与文档归属，只读取 `current_version_id` 指向的版本，并匹配模型名、摘要、维度；先过滤再排序取前 K 条。
- 使用 `embedding OPERATOR(public.<=>) $n::real[]::public.vector` 计算余弦距离，升序排序；同距依次按文档 ID 的 `C` 排序规则、版本 ID 的 `C` 排序规则、Chunk 序号升序。不按相似度阈值筛选。
- 不开启写事务或执行迁移；查询使用 Store 现有数据库超时。结果代表该 SQL 语句快照，不承诺返回后版本不再变化。
- 没有匹配行返回非 nil 空切片；数据库、扫描、非有限距离或取消错误均返回 nil 结果，不能把失败伪装为空候选或部分成功。数据库原因保留 `errors.Is/As` 能力，格式化错误不含原文、标题、向量、租户原值、DSN 或供应商响应。

### 2.2 内部检索器与配置

- 在现有 `internal/document` 增加 `search.go` 及对应单测、集成测试，提供 `NewSearcher(st, embeddingConfig, timeout)`、`Search(ctx, tenantID, query, limit)`。
- 固定复用已验收的 `bge-m3:latest`、摘要 `7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab` 和 1024 维配置。导入器与检索器成为两个真实使用方后，只抽取模型身份常量和共同校验，不建立供应商或 Repository 框架。
- 问题有效 UTF-8、无 NUL，原始输入不超过 8 KiB；修剪首尾空白后为 1～200 个字符。CLI 与检索器复用校验，非法输入不联网。
- 调用顺序：校验 -> 单条问题 Embed -> 校验批次身份/数量/维度 -> Store 查询；不重试、不在模型计算期间持有事务。
- 新增 `DOCUMENT_SEARCH_TIMEOUT`，默认 90 秒、必须为正；总预算覆盖整次检索，单批模型调用和数据库查询仍受各自超时约束。更新配置及其测试、`.env.example`。
- 失败保留操作名和可判断的分类，不泄露问题、正文、标题、向量或配置；不把外部故障转换为成功空结果。

### 2.3 CLI

- 新增 `cmd/docs-search` 入口、单测、集成测试和显式真实验收。
- 接受 `-query <问题> [-limit <数量>]`，Limit 默认 5、允许 1～20，固定租户 `local`；拒绝未知、重复和位置参数，帮助不联网。
- 加载配置后启动总预算，打开 Store 并检索；不执行迁移，目标库未准备好时明确失败，不自动建表或导入。
- stdout 返回 `{"hits":[...]}`，字段采用 Store 结果字段的 snake_case 命名；无候选为 `{"hits":[]}`，不输出问题、向量或配置。
- 完整结果是明确请求的业务输出，不复制到日志或 stderr。README 提醒 `-query` 可能留在 shell 历史和进程参数，仅建议非敏感问题使用。
- 查询和 JSON 编码全部成功后才写 stdout。成功与帮助退出 0，失败退出 1；覆盖短写、断管、SIGINT/SIGTERM，输出失败不重试，已输出字节无法撤回。

## 3. 四步实施

### 第 1 步：Store 检索

- 状态：已实现并完成本步验证，Owner 已确认继续第 2 步；不等于总体审查通过。
- 交付：查询参数、结果、校验、单条 SQL、错误处理及对应单测/真实数据库测试；同步当前能力说明和本计划。
- 验证：距离与排序、同距稳定性、Limit 边界、租户和模型过滤、旧版本排除、历史恢复、并发快照、只读性及失败路径。
- 不实现检索器、CLI、配置或真实模型检索。

### 第 2 步：检索器与配置

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已确认继续第 3 步。
- 交付：真实 Embedding 客户端与 Store 接线、共用模型身份整理、总预算配置、单测与 HTTP Fake + PostgreSQL 集成测试。
- 改动文件：新增 `internal/document/search.go`、`search_test.go`、`search_integration_test.go`、`embedding.go`；导入器及原测试同步引用共用模型身份，更新 `internal/config/config.go`、`config_test.go`、`.env.example` 与当前能力文档。
- 具体接口：`Search` 返回 `[]store.DocumentSearchHit`；`NormalizeSearchQuery` 返回修剪后的合法问题，`ValidateSearchLimit` 校验 1～20，供检索器及后续 CLI 共用。租户原值不修剪，空白、非法 UTF-8 或 NUL 在联网前拒绝。非法问题、Limit、租户及配置采用固定错误分类；外部错误保留 `errors.Is/As`，失败返回 nil 结果。
- 共用校验仅包含固定模型配置身份与返回批次的身份、数量、维度；元素有限性与非全零校验仍由真实 Embedding 客户端执行。沿用现有 HTTP Fake 和隔离测试库，不增加接口替身或供应商框架。
- 验证：问题校验、单条向量生成与映射、模型身份、空候选、故障分类、总预算和并发复用。
- 完成后停等确认。

### 第 3 步：CLI 接线

- 状态：已实现并完成本步验证，记录见第 5 节；Owner 已确认继续第 4 步。
- 交付：参数、配置、只读调用、JSON 输出、错误分类和真实子进程测试，维护运行说明。
- 改动文件：新增 `cmd/docs-search/main.go`、`main_test.go`、`main_integration_test.go`；更新 README、`.env.example`、总体计划与本方案，不修改 Store 或检索器契约。
- 实施细节：沿用导入 CLI 的标准库参数解析、信号取消和脱敏错误方式；入口内用 JSON DTO 映射完整来源字段，不为 CLI 修改 Store 类型。真实子进程测试使用独立 schema、确定性 HTTP Fake 和显式的夹具迁移；搜索入口本身不迁移。
- 验证：输入错误零连接、帮助、完整 JSON、缺表不迁移、跨进程读取、信号取消、输出失败和诊断脱敏。
- 完成后停等确认。

### 第 4 步：真实验收与文档

- 状态：已实现并完成本机真实联合验收；停等总体审查和 Owner 确认，不自动提交或拟下一阶段方案。
- 改动文件：新增 `cmd/docs-search/real_acceptance_test.go`，复用既有隔离 schema、快照、CLI 构建和子进程环境辅助函数；更新 README、总体计划和本方案，不改变生产契约。
- 验收数据流：真实 Importer + 本机 Ollama -> 测试库持久化 -> 关闭写入连接 -> 新 CLI 进程向量化问题并检索；分别验证空库、首次发布、更新、恢复和故障后的再次读取。完整核对各命中的来源字段；自检索使用无首尾空白的末段原文，余弦距离允许 `1e-4` 浮点误差，不把它当作语义召回阈值。
- `DOCUMENT_SEARCH_REAL_TEST=1` 才启用真实验收；未开启明确 Skip，开启后缺数据库、Ollama 或匹配模型必须失败。
- 仅在测试库隔离 schema 用真实 Ollama 导入非敏感夹具，再通过真实 CLI 检索，验证更新和历史恢复；所有临时对象结束清理，不向开发库写入、不重启服务。
- 以固定文档片段自检索和来源正确性作为硬断言，另用只拒绝请求的探针验证故障分类；不将探针冒充真实模型，不宣称 Recall@5、拒答或完整 RAG 质量通过。
- 全量验证后同步 README、总体计划和本计划；完成后停等总体审查，不自动提交。

## 4. 测试与验证

- Store 使用确定性向量及真实 PostgreSQL；复用现有独立 schema 辅助函数，不调用模型。核对完整结果元数据和三表来源，而非只检查数量。
- 距离覆盖同向、正交、反向及非单位向量；同距验证文档 ID 的 C 顺序和 Chunk 顺序，Limit 覆盖 1、20 与非法值。
- 隔离覆盖同 ID 不同租户、相同内容不同模型/摘要、当前版本与历史版本；用距离更近的不合格候选验证过滤确实早于 Top-K。
- 在真实发布与恢复期间验证结果来自完整单语句快照；比较检索前后全部业务表及迁移记录快照，证明无写入。失败时不返回部分结果。
- 无数据库配置时集成测试明确 Skip；设置后连接/迁移/查询失败必须报告，不能记作通过。缺环境不修改开发库以迁就测试。
- 后续检索器/CLI 用确定性 HTTP Fake 优先验证错误、超时和取消，真实 Ollama 另外显式验证；不把 Fake、Skip 或未执行混记为真实通过。
- 既有 `TestIntegrationStartRunDifferentConversationsSameKey` 不稳定问题未在本阶段授权修复，若再失败须单独如实报告。

第 1 步相关验证：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/store -run DocumentSearch -count=1 -v

env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/store -run DocumentSearch -race -count=3 -timeout=120s
```

全量常规验证（显式关闭真实模型验收；第 4 步另按下方命令启用）：

```bash
env -u GOROOT -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1

env -u GOROOT -u DOCUMENT_IMPORT_REAL_TEST -u DOCUMENT_SEARCH_REAL_TEST PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1 -timeout=5m

env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

第 4 步显式设置 `DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1` 运行全量测试、race 及真实验收，实际命令见第 5 节；前 3 步不得将未运行的真实模型验收记为通过。

## 5. 实施记录

### 审查修复范围

- 只修复 `docs-search` 输出阻塞时无法取消的问题，不改变 Store、Searcher、HTTP、依赖或持久化契约。
- `writeOnce` / `writeResults` 传递 Context；管道输出使用可轮询的临时描述符，取消时打断阻塞写入，返回取消分类，不重试短写或真实输出故障。退出前等待取消回调完成，恢复原描述符非阻塞标志并关闭临时描述符，避免泄漏或影响调用方后续使用。
- 普通文件和内存 Writer 仍同步写入；不声称能中断内核中阻塞的普通磁盘 I/O。stdout 的取消路径之外，错误诊断使用独立的短输出预算，避免 stderr 管道也满时再次无限阻塞。
- 在原 CLI 测试中补充真实子进程的满管道 + SIGINT/SIGTERM、总预算超时、帮助输出取消，以及管道恢复、短写/断管和回调清理验证；复跑原审查 overlay 探针和全量含真实验收的 test/race、vet、build、格式检查。完成后停等复审，不自动提交。

### 审查修复记录（2026-12-04）

- 修改 `cmd/docs-search/main.go`：输出传递 Context，管道使用临时非阻塞描述符进入 Go poller；取消回调设置写 deadline，中断等待。会合回调后恢复原文件状态标志并关闭临时描述符，不关闭调用方的 stdout/stderr。取消和超时返回受控诊断、退出码 1，不重试搜索；stderr 管道采用独立 1 秒预算。
- 更新 `main_test.go` 的调用签名；新增同包 `output_test.go`，覆盖原管道阻塞/非阻塞模式恢复、重复取消/超时后的成功复用、真实帮助进程信号取消、满 stderr，以及真实数据库 + HTTP Fake + CLI 的满 stdout 信号取消/总超时和只读性。子进程以共享描述符进入非阻塞模式作为输出屏障，不靠固定 sleep 猜测所处阶段；读端直到进程退出都不消费，并断言错误阶段和退出码。
- README 与 `.env.example` 同步说明结果管道受总预算约束、诊断可能因满管道无法送达，以及普通磁盘 I/O 的取消边界。

实际验证：

| 检查 | 结果 |
| --- | --- |
| 原审查 `TestReviewBlockedStdoutSignals` overlay 探针 | SIGINT/SIGTERM 均通过，读端未恢复时子进程退出 1。 |
| 新增输出回归 `go test ./cmd/docs-search -run 'Test(PipeOutput\|CLIBlocked\|IntegrationCLIBlocked)' -race -count=3 -timeout=120s -v` | 连续三轮通过；模型为确定性 HTTP Fake，数据库为真实本机 PostgreSQL 隔离 schema。 |
| 全量 `go test ./... -count=1 -timeout=5m` | 通过；显式启用 `DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 PGVECTOR_TEST=1` 和本机 `DATABASE_TEST_URL`，包含真实 Ollama 导入与检索验收。 |
| 同环境全量 `go test ./... -race -count=1 -timeout=5m` | 通过。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check`、新增测试文件空白检查 | 无格式或空白问题。 |
| 测试库 `test_search_cli_%` schema 只读核对 | 残留 0。 |

Go 命令均使用 `env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go`。首次重跑 overlay 的命令因 DSN 未加引号被 zsh 通配展开拒绝，测试未启动；修正命令引号后通过，不属于产品测试失败。其余本轮验证无失败。

本轮真实环境仍限于本机 Ollama/BGE-M3、PostgreSQL `17.12` 和 pgvector `0.8.7`，不代表跨平台/版本验收。普通磁盘 I/O 和任意自定义阻塞 Writer 只在写入前后检查取消，不保证中途打断；已写字节无法撤回。修复完成不等于复审通过，停等复审与 Owner 确认，不提交、不进入下一阶段。

### 复审记录（2026-12-04）

- 授权：Owner 要求“复审，如果没有问题就提交”；复审实际工作区相对 `7dee659` 的阶段改动，重点复核满管道取消修复。未修改生产代码，无新增必须修改项，原 P2 闭环，结论通过。
- 阶段：第 3 周第 3 阶段，四步均完成；本阶段无剩余实现步骤。周目标仍剩 Agent 接线、引用校验、拒答与标准问题集验收，不提前宣称周闭环，不在本轮展开后续方案。
- 改动范围：`cmd/docs-search/` 五个生产/测试文件，Store 检索三个文件，document 检索及共享模型校验四个文件，原导入器及两份测试，配置及测试，`.env.example`、README、总体计划与本方案，共 21 个文件。父目录其他项目和 `plan_from_dsh` 参考文件不纳入提交。
- 行为：提供问题向量化到当前版本 Top-K 的只读 CLI；无迁移、HTTP/Agent 接线或依赖变化。修复后管道输出响应信号/总超时，stderr 管道有独立一秒预算，取消后恢复原标志并回收临时句柄。
- 本轮重新执行全量普通测试与全量 race，均显式启用 `DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 PGVECTOR_TEST=1` 和本机测试库，通过；真实 Ollama 验收没有用 Fake 替代。满管道专项 race 连续三轮通过；vet、build、gofmt 与空白检查通过。本轮无测试失败。测试 schema 残留 0，开发库文档三表均 0 行。

| 维度 | 结论与证据 | 处置建议 |
| --- | --- | --- |
| 代码规范 | 通过；`cmd/docs-search/main.go:204` 中文注释解释管道模式、回调会合及资源归属，gofmt/vet 无问题。 | 无需修改。 |
| 逻辑正确性 | 通过；`internal/store/document_search.go:38` 过滤后排序，`output_test.go:215` 断言输出阶段取消/超时及退出码。 | 无需修改。 |
| 异常处理 | 通过；`main.go:190` 保留取消/底层原因，`:265` 分类脱敏；短写、断管及满 stderr 测试通过。 | 无需修改。 |
| 性能问题 | 通过；单条 SQL，无 N+1，结果上限 20；`main.go:234` 关闭临时描述符，`:247` 等待已启动回调。 | 维持当前精确扫描，不提前增加索引。 |
| 并发安全 | 通过；Searcher 12 路复用与 Store 并发快照用例、全量 race 通过，输出回调会合后才恢复模式。 | 保持 CLI 单写者边界，不将内部输出函数宣称为任意并发 Writer。 |
| 安全性 | 通过；参数化 SQL 带完整租户联接，`main_test.go:140` 非法输入零连接、`:284` 错误脱敏测试通过。 | 保持 `-query` 仅建议非敏感输入的说明。 |
| 可维护性 | 通过；`internal/document/embedding.go:19` 仅抽取两个真实调用方共用的身份与批次校验，未扩展框架。 | 无需修改。 |
| 可测试性 | 通过；`output_test.go:135` 用描述符模式确认进入输出阶段，保持管道满直到退出；三轮专项和真实验收通过。 | 保留 Fake、真实库与真实模型的独立验收标记。 |

已知限制沿用前述记录：未验证其他系统/数据库版本、召回质量、引用或拒答；普通磁盘 I/O 不保证中断，满 stderr 不保证诊断送达。既有 Run 并发不稳定问题本轮未复现，不宣称修复。仅按授权提交本阶段，不推送或自动推进。

### 第 1 步（2026-12-04）

- 新增 `internal/store/document_search.go`、`document_search_test.go`、`document_search_integration_test.go`；更新 README、总体计划和本方案的实际进度。无依赖、表结构、HTTP、导入链路或配置变更。
- 查询已具备参数校验、当前租户/版本/模型过滤、稳定 Top-K、完整来源及原文、非 nil 空结果和脱敏错误；失败返回 nil 结果，不返回部分成功。
- 单测覆盖非法身份、摘要、维度、向量、Limit、nil Context、取消、过期与未打开的 Store。真实库测试覆盖距离 0/1/2、非单位向量、C 排序、20 条截断、完整来源、相同 ID 跨租户隔离、模型身份过滤早于 Limit、历史恢复与不兼容当前版不回退、并发发布快照、全表只读快照、缺表不迁移、连接池关闭、非有限距离、第二行扫描失败、数据库错误原因保留与脱敏、取消/双层超时及连接池恢复。
- 本机测试环境：PostgreSQL `17.12`、`public.vector 0.8.7`；向量全部来自确定性夹具，不调用 Ollama。故障 DDL 只作用于独立测试 schema，未修改生产迁移。

实际验证：

| 检查 | 结果 |
| --- | --- |
| 未配置 `DATABASE_TEST_URL` 的检索测试 | 单测通过，所有需要数据库的叶子用例明确 Skip，不计为真实库通过。 |
| 配置真实测试库，检索测试 `-race -count=3 -timeout=120s` | 通过，三轮全部通过。 |
| 全量 `go test ./... -count=1`，真实测试库及 `PGVECTOR_TEST=1` | 通过；真实 Ollama 导入验收开关未启用，该用例 Skip。 |
| 全量 `go test ./... -race -count=1 -timeout=5m` | 通过；同样启用真实测试库及 pgvector，未启用真实 Ollama 验收。 |
| `go vet ./...`、`go build ./...`、`gofmt -l cmd internal` | 通过，格式检查无输出。 |
| `git diff --check` 与新文件 `--no-index --check` | 无空白错误；新文件单独检查，避免未跟踪文件漏检。 |
| 测试 schema 清理及开发库复核 | 测试 schema 前后均为 0；开发库 `documents`、`document_versions`、`chunks` 前后均为 0 行。 |

执行过程中的失败如实保留：首次单测因沙箱无法访问 Go 缓存未执行，授权后通过；一次数据库测试命令因连接串未加引号被 zsh 通配展开拒绝，修正命令后执行。首轮真实库三轮测试均在扫描故障夹具的“第一行应可读”前置断言失败，原因是将序号改成 text 后，正常值也无法按原类型扫描；改成仅第二行 Content 为 NULL 的隔离夹具后，第一行成功、第二行触发真实扫描失败，三轮重新验证通过。此处修正的是测试夹具，不把未达预期的探针当作产品验证通过。

本步骤已实现但不宣称总体审查通过；未验证真实问题向量化、CLI、真实模型检索或召回质量，不代表跨 PostgreSQL/pgvector 版本兼容。既有 Run 并发测试不稳定问题本轮未复现，不据此宣称已修复。第 2～4 步尚未开始，等待 Owner 确认。

### 第 2 步（2026-12-04）

- Owner 已明确要求继续下一步，本轮仅交付检索器与配置。
- 新增 `internal/document/search.go`、`search_test.go`、`search_integration_test.go`、`embedding.go`；修改导入器及原测试以复用固定模型身份与批次校验，更新配置及其测试、`.env.example`、README 和计划进度。
- `NewSearcher` 不联网；`Search` 先校验输入，再用真实客户端将一个修剪后的问题转换为一个向量，核对批次身份、数量和维度后调用 Store。不拼接额外文本、不截断、不重试、不持有模型期间的数据库事务。
- 新增 `DOCUMENT_SEARCH_TIMEOUT=90s`，所有配置加载入口校验其正数约束；总预算同时约束向量化与查询，Embedding 与数据库的单次超时仍生效。当前 server 不构造检索器，CLI 未实现。
- 单测覆盖问题字节/字符边界、空白处理、NUL/UTF-8、Limit、租户、构造配置、批次身份、模型故障及取消/超时分类、错误脱敏和非法输入零 HTTP 请求。
- 集成测试使用真实 Embedding 客户端、现有确定性 HTTP Fake 与 PostgreSQL `17.12` / pgvector `0.8.7`：核对单条模型输入、距离及完整来源、Top-K、租户隔离、空结果、模型身份过滤、全表只读、模型期间无事务、12 路并发复用、数据库失败与恢复、取消/父级/数据库/共享总预算。

本步定向验证命令：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document ./internal/config -run Search -count=1 -v

env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document ./internal/config -run Search -race -count=3 -timeout=120s
```

| 检查 | 实际结果 |
| --- | --- |
| 文档与配置单测（无数据库环境） | 通过；真实数据库用例跳过，不计为真实库通过。 |
| 检索器与配置定向测试，真实测试库，`-race -count=3` | 通过。 |
| 全量测试，真实测试库及 `PGVECTOR_TEST=1` | 通过；真实模型导入验收未启用，明确 Skip。 |
| 全量 race，真实测试库及 `PGVECTOR_TEST=1` | 通过；真实模型导入验收开关未启用，该用例 Skip。 |
| `go vet ./...`、`go build ./...`、`gofmt -l cmd internal` | 通过。 |
| diff 空白检查（含新文件单独检查） | 无空白错误。 |
| 测试 schema 与开发库复核 | 测试 schema 前后均为 0；开发库文档三表前后均为 0 行。 |

首轮定向三轮测试均在数据库超时探针的“应观察到锁等待”前置检查失败。排查发现 `pgx.ConnConfig.ConnString()` 返回原始连接串，不包含随后设置的隔离 `RuntimeParams`；探针新开的短超时池遗漏测试 schema，未进入目标表的锁等待。仅修正测试夹具，显式携带原隔离 schema 和 application_name 后，三轮验证通过。没有借机修改生产连接逻辑、迁移或开发库数据。

第 2 步实现和验证不等于总体审查通过；本轮没有调用真实 Ollama，不宣称真实问题检索或召回质量验收通过。既有 Run 并发不稳定问题本轮未复现，不据此认定已修复。不接 CLI、HTTP 或 Agent，不提交。剩余第 3～4 步，等待 Owner 确认。

### 第 3 步（2026-12-04）

- Owner 已确认继续，本轮仅交付 `docs-search` CLI，不开展第 4 步真实模型验收。
- 新增 `cmd/docs-search/main.go`、`main_test.go`、`main_integration_test.go`；更新 README、`.env.example`、总体计划与本方案。未改变内部检索器/Store 契约，无依赖或迁移变更。
- CLI 固定 `local` 租户，复用问题与 Limit 校验；Limit 默认 5，拒绝未知、重复、位置参数。帮助、非法输入和预先取消在配置加载及联网前结束。
- 总预算从打开数据库前开始，串联真实 Embedding 客户端与只读检索器；不执行迁移。缺表使用固定“数据库尚未准备好”诊断，模型、取消、超时等保留分类，未知错误不回显底层正文。
- 完整结果先编码为 snake_case JSON 后一次写入 stdout；空命中为 `[]`，保留完整正文与来源，不返回问题或向量。编码失败不输出部分结果，短写/断管不重试，SIGINT/SIGTERM 取消在途模型请求。
- README 补充实际命令、输出字段、配置、只读边界以及 shell 历史/进程参数可能包含问题的风险说明。

本步实际验证：

```bash
env -u GOROOT -u DATABASE_TEST_URL \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-search -count=1 -v

env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-search -race -count=3 -timeout=180s
```

| 检查 | 实际结果 |
| --- | --- |
| CLI 单测，无测试库环境 | 通过；两个数据库/子进程集成测试明确 Skip，不计为真实库通过。 |
| CLI 定向 `-race -count=3`，真实测试库 | 最终代码三轮通过；HTTP Fake，不调用 Ollama。 |
| 参数与输出边界 | 空值、字节/字符上限、NUL/UTF-8、Limit、重复/未知/位置参数、帮助与非法输入零连接、取消先于配置加载均通过。JSON 全字段、完整正文和转义、空数组、编码失败无部分输出、短写/输出失败不重试、诊断脱敏及 Is/As 均通过。 |
| 总预算与外部故障 | 数据库握手阻塞在总预算内失败且不调用模型；配置/连接失败、缺表不迁移、模型摘要不符、429、模型阻塞超时均符合预期。 |
| 真实 CLI 子进程 | 新进程从持久化数据读取完整来源与正文，默认 5 条、Limit 1/20、空结果、租户/模型过滤、缺表退出 1、SIGINT/SIGTERM、断管退出 1 均通过。 |
| 只读性与环境清理 | 比较八张表含迁移记录的完整快照，无写入；测试 schema 前后均为 0，开发库文档三表前后均为 0 行。 |
| 全量 `go test ./... -count=1` | 启用真实测试库和 `PGVECTOR_TEST=1` 后通过；真实模型导入开关关闭，不计为真实 Ollama 验证。 |
| 全量 `go test ./... -race -count=1 -timeout=5m` | 同样环境通过，未启用真实 Ollama 验收。 |
| `go vet ./...`、`go build ./...`、`gofmt -l cmd internal` | 通过，格式检查无输出。 |
| diff 空白检查 | 已跟踪变更和本步新文件单独检查，无空白错误。 |

首轮单测编译失败，原因是新增测试夹具误用了 `store.Config.URL`，实际字段为 `DSN`；修正测试代码后重新执行单测、定向三轮 race、全量测试及全量 race 均通过。该失败发生在测试构建阶段，不冒充已执行的产品验收。没有修改既有 Store 配置接口。

本机验证范围为 PostgreSQL `17.12` / pgvector `0.8.7`，模型响应来自确定性 HTTP Fake；不证明真实语义检索、跨数据库版本兼容性、数据库重启恢复或 RAG 质量。既有 Run 并发不稳定问题本轮未复现，不据此宣称已修复。第 3 步已实现但未进行总体审查或提交；仅剩第 4 步真实验收与文档收尾，等待 Owner 确认。

### 第 4 步（2026-12-04）

- Owner 已确认继续。本轮新增 `cmd/docs-search/real_acceptance_test.go`，更新 README、总体计划和本方案；未改变生产代码、依赖、API、表结构或配置契约。
- `DOCUMENT_SEARCH_REAL_TEST=1` 显式启用真实联合验收；未设置或为 `0` 时 Skip，其他值失败。启用后缺测试库、Ollama、固定模型或要求的 pgvector 环境明确失败，不降级 Fake。
- 新用例复用隔离 schema 与 CLI 子进程设施，由真实 Importer 调用本机 Ollama 生成向量并发布；每次导入关闭 Store 后，再启动独立搜索 CLI 进程。仅向测试 schema 写入非敏感夹具。
- 真实验收核对：空库查询、自检索首位与距离、完整来源字段、租户隔离、更新后的新版本与旧版本排除、历史恢复及不重写版本/向量、所有查询前后八表快照不变。自检索使用原文末段，允许 `1e-4` 浮点误差，不作为相关性阈值。
- 仅返回 503 的独立探针核对故障退出 1、stdout 为空、分类为 `EMBEDDING_UPSTREAM`、无重试、无写入；恢复使用真实 Ollama 后再次检索成功。恢复历史版本时也用该探针确认零模型调用。探针不提供向量，不把这部分记作真实模型推理。
- 实测环境：Ollama `0.40.19`，`bge-m3:latest`，摘要 `7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab`，1024 维；PostgreSQL `17.12 (Homebrew)`，pgvector `0.8.7/public`。

实际执行命令：

```bash
# 未启用时验证明确 Skip，普通单测仍运行。
env -u GOROOT -u DOCUMENT_SEARCH_REAL_TEST -u DATABASE_TEST_URL \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-search -count=1 -v

# 真实检索定向验收。
env -u GOROOT DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-search \
  -run '^TestRealDocumentSearchAcceptance$' -race -count=1 -timeout=5m -v

# 同时开启真实导入、真实检索与 pgvector 验证。
env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1 -timeout=5m

env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 DOCUMENT_SEARCH_REAL_TEST=1 PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1 -timeout=5m
```

| 检查 | 实际结果 |
| --- | --- |
| 普通 CLI 单测，不设置数据库和真实验收开关 | 单测通过；两个数据库集成用例及真实验收明确 Skip，不计为外部验证通过。 |
| 真实检索定向 race 验收 | 通过，用例耗时约 9.59 秒，逐项完成真实数据流与独立故障探针断言。 |
| 显式开启但缺测试库的负向探针 | 按预期退出失败：`real search acceptance requires DATABASE_TEST_URL`，不是 Skip。 |
| 非法开关值负向探针 | `DOCUMENT_SEARCH_REAL_TEST=invalid` 按预期失败：开关必须为 0 或 1。 |
| 全量测试，三个验收开关启用 | 通过，真实导入、真实检索和 pgvector 用例实际执行。 |
| 全量 race，三个验收开关启用 | 通过，未将真实验收关闭或跳过。 |
| `go vet ./...`、`go build ./...`、`gofmt -l cmd internal` | 通过，格式检查无输出。 |
| 已跟踪 diff 与本步新文件单独空白检查 | 无空白错误。 |
| 测试环境清理和开发库复核 | 测试 schema 前后均为 0；开发库 `documents`、`document_versions`、`chunks` 前后均为 0 行。 |

本轮两个故意配置错误的测试命令确实返回失败，已单独列出，属于预期负向探针，不是产品回归或正常验收通过；其余测试未出现失败。既有 Run 并发不稳定问题本轮未复现，未修改其实现。

四个实施步骤现已完成，但尚未进行总体代码审查或提交。真实自检索不等于自然语言召回质量达标，不宣称 Recall@5、引用、拒答或完整 RAG 能力已验收；未重启数据库/Ollama，不证明断电恢复或其他模型、数据库版本兼容性。当前停等总体审查和 Owner 确认，不自动开始下一阶段。
