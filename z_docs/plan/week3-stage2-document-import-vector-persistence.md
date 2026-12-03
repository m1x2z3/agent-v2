# 第三周第二阶段：文档导入与向量持久化

- 状态：六个实施步骤已完成，本机真实联合验收及全量验证通过；总体审查通过，Owner 已确认并授权提交。
- 前置基线：第三周第一阶段已审查通过、经 Owner 确认并提交，提交号 `7f182b3`。
- 推进方式：共 6 个实施步骤，每次只实施一步，完成并汇报后停下等待 Owner 明确确认。
- 协作、注释、安全、审查与提交要求遵循 [AGENTS.md](../../AGENTS.md)。

## 1. 目标与边界

完成一条真实链路：

```text
本地文件
  -> 校验与切分
  -> Embedding
  -> 保存完整版本
  -> 原子切换生效版本
```

已确认采用：

- 本地 CLI。
- 显式文档 ID。
- 成熟 Markdown 解析库。
- 统一数据库迁移。
- 历史版本复用并重新生效。
- 超长代码块明确拒绝导入。

本阶段不做 HTTP 上传、Agent 接线、向量检索、引用校验、拒答、异步任务、重试、缓存和向量索引。文档内容、链接、代码块只作为数据，不执行、不访问外部资源。

## 2. 核心契约

### 2.1 入口与输入

- 新增 `docs-import -id <稳定文档ID> -file <文件路径>`，每次导入一个普通文件；按扩展名识别 `.md`、`.markdown`、`.txt`，不支持目录扫描、标准输入或远程地址。
- CLI 固定使用租户 `local`；内部方法必须显式传入租户，测试覆盖两个租户。文档身份为 `(tenant_id, document_id)`，与文件路径和内容哈希无关。
- 文档 ID 使用 1～128 字节的字母、数字、点、下划线、短横线；文件最大 1 MiB，要求有效 UTF-8、无 NUL、非纯空白。读取使用上限加一字节，不能只相信文件大小。
- 原文不做换行或空白归一化；保存原文及 SHA-256。来源位置采用文档 ID、版本 ID、原文半开字节区间和从 1 开始的行号，不保存本机绝对路径。

### 2.2 切分与向量

- 固定新增依赖 `github.com/yuin/goldmark v1.8.7`，使用默认 CommonMark 解析，不渲染 HTML、不启用插件体系。
- 按源码顺序处理顶层块；顶层标题更新标题路径并形成切分边界，代码块内的标题符号不作为标题。列表、引用等容器保留源码顺序。
- Chunk 上限 4 KiB，同一标题路径下相邻块顺序合并，不跨标题、不重叠；普通超长块优先按行拆分，超长单行按 UTF-8 字符边界拆分。
- 代码块保持完整；包含代码块的不可拆容器也保持完整，超过 4 KiB 明确拒绝整篇导入。最多 512 个 Chunk；不丢失非空白源码，Chunk 内容必须与记录的源码区间一致。
- 向量输入仅使用 Chunk 原文，标题路径单独保存；每批最多 16 条且不超过 64 KiB，顺序串行调用现有客户端。
- 本阶段固定使用已验收的 `bge-m3:latest`、完整摘要 `7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab` 及 1024 维；不兼容配置在调用前拒绝。
- 切分策略标识固定为 `markdown-text-v1`，影响结果的策略变化必须修改标识。

### 2.3 三张表

| 表 | 当前需要的数据 |
| --- | --- |
| `documents` | 租户、文档 ID、当前版本 ID、递增 `revision`、创建及更新时间。 |
| `document_versions` | 租户、文档 ID、版本 ID、格式、原文、文件哈希、切分策略、模型名/摘要/维度、Chunk 数量及创建时间；版本内容不可变。 |
| `chunks` | 租户、文档 ID、版本 ID、从 1 开始的序号、标题路径、源码字节/行区间、内容、`public.vector(1024)`。 |

- 版本 ID 为固定字段结构编码后的 SHA-256，输入包含文件哈希、格式、切分策略和模型身份；不同租户或文档不共享版本记录。
- 使用包含租户的复合主键与外键；当前版本外键使用延迟检查，保证提交时属于同一文档。设置非空、范围、序号唯一和维度约束，不增加级联删除或向量索引。
- 新增 `internal/store/migrations/0002_documents.sql`，不修改已应用的 `0001_core.sql`；沿用启动迁移。
- 要求预先安装 `public.vector 0.8.7`，缺失时明确失败，不自动安装或删除扩展；更新原有迁移数量断言。

## 3. 调用链与失败语义

1. 入口先完成文件校验，再加载配置、打开 Store、执行迁移、构造导入器；所有业务逻辑放在 `internal/document`，命令只负责参数、文件读取和资源生命周期。
2. 导入器读取目标文档的 `revision`、当前版本及候选版本是否存在，使用单次查询取得一致状态。
3. 当前版本完全相同：直接返回 `unchanged`，不调用模型、不写库；历史版本已存在：复用其 Chunk 和向量，进入原子切换。
4. 新版本：在数据库事务外完成全部切分和向量化，逐批核对模型身份、数量、顺序和维度；全部成功后才进入写事务。
5. 写事务处理首次创建竞争、锁定文档行并重新检查状态；目标已生效则幂等返回，否则必须匹配读取时的 `revision`。不匹配返回冲突，不覆盖、不自动重试；匹配后保存完整版本与 Chunk、切换指针并递增修订号。
6. Store 提供两个当前需要的方法：读取导入状态、发布完整版本；发布参数携带预期修订号及候选版本数据。结果区分 `created`、`updated`、`reactivated`、`unchanged`，返回版本 ID 与 Chunk 数量，不建立通用 Repository 框架。
7. 校验、切分、Embedding 失败不写业务数据；事务内失败整体回滚。提交时断线或超时导致结果无法确认，返回独立的“提交结果未知”，禁止宣称一定回滚或自动重试；再次显式导入通过数据库状态核对。
8. 新增环境变量 `DOCUMENT_IMPORT_TIMEOUT=5m`，覆盖整次导入；数据库操作继续受 `DATABASE_TIMEOUT` 约束，单批 Embedding 使用现有预算。清理使用独立、有界 Context。
9. 错误保留操作上下文与可判断的分类，但输出不包含路径原值、原文、标题、向量、DSN 或供应商响应。CLI 成功只输出受控状态、版本 ID 和数量，失败非零退出且不输出成功摘要。

## 4. 六个实施步骤

### 第 1 步：表结构与迁移

- 状态：已实现，Owner 已授权进入第 2 步；验证发现一个既有 Run 并发用例不稳定，详见下述记录，未擅自修改该逻辑。
- 改动：在 `internal/store` 新增迁移及数据库测试；更新既有迁移断言和启动前提说明。
- 本步不实现切分器、文档读写业务方法或导入入口。
- 验证：首次、重复、并发迁移；复合外键；租户边界；迁移失败回滚；旧表数据保留。
- 完成后汇报并停下，等待 Owner 确认后才能进入第 2 步。

#### 实际交付与约束边界

- 新增 `internal/store/migrations/0002_documents.sql`；`0001_core.sql` 和 Go 依赖均未修改。
- `documents` 使用 `(tenant_id, id)` 主键，`current_version_id` 非空，`revision` 默认 1 且为正数。
- `document_versions` 使用 `(tenant_id, document_id, id)` 主键，版本和摘要为 64 位小写十六进制；格式保存为 `markdown` 或 `text`。
- `chunks` 使用 `(tenant_id, document_id, version_id, sequence)` 主键；`heading_path` 为最多 6 层、无 null 元素的一维 `text[]`；向量为 `public.vector(1024)`。
- 当前版本复合外键 `DEFERRABLE INITIALLY DEFERRED`，另外两个归属外键立即检查；三个外键均不级联删除。版本与 Chunk 保留大小、区间、序号及维度等行级约束，不创建向量索引或触发器。
- 行级约束不等于完整发布契约：版本不可变、总 Chunk 数量和顺序、原文区间内容匹配、非零向量、修订号递增和原子发布仍由第 3 步写入流程保证，本步未实现这些业务方法。
- `internal/store/migrate.go` 仅对该迁移的已知扩展前提错误返回固定诊断，不回显其他 PostgreSQL 错误正文。
- 新增 `internal/store/document_migrations_integration_test.go`；更新既有迁移数量和版本断言，并将文档三表纳入服务重启测试的只读快照。
- 更新 `.env.example`、`README.md` 和服务启动注释，说明扩展必须预先准备、当前 Compose 镜像不能直接满足文档迁移前提。本步没有修改 Compose。

#### 2026-12-03 验证记录

- 本机 PostgreSQL 17.12、pgvector 0.8.7/public；测试仅在独立 schema 中建表并清理，没有主动向开发库或测试库 public 应用新业务迁移。
- 迁移专项通过：首次、重复、并发、v1 升级、三表 DDL 中途失败回滚及旧核心表整行数据/迁移记录保留。
- 新文档测试重复 3 次通过：合法默认值、1024 维往返、延迟外键、提交悬空版本失败、跨租户/跨文档引用拒绝、主键唯一、无级联删除、尺寸/摘要/区间/序号/维度约束及边界值。
- 扩展缺失、错误版本和错误 schema 的验证通过内存迁移副本的条件替换注入失败；未删除、修改全局扩展，不把该注入验证描述为实际卸载扩展后的验收。
- 全量普通测试首次失败：`TestIntegrationStartRunDifferentConversationsSameKey` 返回 `store: start run failed`；当前工作区单用例重复 30 次通过，不能据此忽略首次失败。
- 将已提交基线 `7f182b3` 导出到临时目录，不修改当前工作区；同一用例重复 100 次出现 3 次相同失败，证实失败在本次改动前已存在。具体根因及修复仍待另行处理，没有擅自调整 Run 实现或测试。
- 全量普通测试再次运行通过；全量 race、vet、build、gofmt 检查通过。vet/build 首次因沙箱不能访问 Go 缓存失败，获准在沙箱外重跑后通过，属于环境限制。
- 验收后只读核对：测试 schema 残留 0，测试库 public 文档三表数量 0，扩展仍为 0.8.7/public。
- 本步不调用真实 Ollama，也不声称完成真实文档导入；尚余 5 步。整体回归存在上述已知不稳定性，不宣称已消除。
- 后续按 Owner 指令启动了本地服务，开发库 `agent_v2` 已应用 `0002_documents.sql`；当次只读核对三张文档表均为 0 行，健康检查返回 200。此记录与前述独立测试 schema 验证分开，不代表已导入文档。

### 第 2 步：确定性切分器

- 状态：已实现并完成下述验证，Owner 已授权进入第 3 步；尚未进行阶段总体审查。
- 改动：新增 `internal/document` 的切分实现及测试，更新 `go.mod`、`go.sum`；本步不调用模型、不写库。
- 验证：中文、CRLF、ATX/Setext 标题、代码围栏、嵌套容器、长行、超限、源码定位及确定性。
- 完成后汇报并停下，等待 Owner 确认后才能进入第 3 步。

#### 实际交付与切分细则

- 新增 `internal/document/chunk.go` 和 `chunk_test.go`；`go.mod`、`go.sum` 仅新增已确认的 `github.com/yuin/goldmark v1.8.7`，未升级其他依赖。
- 入口为 `document.Split(source, format string) ([]Chunk, error)`；格式为 `markdown` 或 `text`。只接收内存原文，不读取文件、不加载环境变量、不调用模型或数据库。
- `Chunk` 包含从 1 开始的 `Sequence`、`HeadingPath`、半开字节区间 `StartByte/EndByte`、闭合行号 `StartLine/EndLine` 以及原文切片 `Content`。行号以 LF 分隔，CRLF 不归一化，也不从中间切断。
- 切分前拒绝超过 1 MiB、无效 UTF-8、NUL、纯空白和未知格式；大小与数量上限分别为 4 KiB、512 段。失败统一返回 nil 结果，不交付已切好的部分数据。
- Markdown 使用默认 CommonMark AST 的顶层节点位置，按源码行边界保留语法标记；不渲染 HTML、不访问链接、不执行代码。普通文本不解释标题或代码语法。
- 顶层 ATX/Setext 标题形成新边界，同名标题也不合并；跳级标题不填充不存在的层级。路径保存解析器标题行的源码文字（保留行内 Markdown 标记），不包含 ATX 前后标记或 Setext 下划线，空标题保留空字符串；嵌套标题不改变顶层路径。
- 相邻同路径块在不超限时合并，包含中间原始空白；超长普通块优先按行、再按 UTF-8 字符边界拆分。允许跳过纯空白区间，但不丢失任何非空白源码；Content 必须等于记录的原文区间。
- 围栏代码、缩进代码及含代码的顶层容器整体不可拆。块末尾独立空白行可不纳入 Chunk，但未闭合围栏中的末尾空白仍是代码正文，必须保留并计入大小限制。
- 错误使用可通过 `errors.Is` 判断的固定分类，不携带原文、标题、路径或向量；源码位置异常单独报错，不通过重建正文或返回部分结果掩盖问题。
- 每次调用独立解析，不维护共享可变状态；各 Chunk 的标题路径分别复制，调用方修改一个结果不会影响其他 Chunk。

#### 第 2 步验证记录

- 确定性测试覆盖中文/四字节字符、LF/CRLF、ATX/Setext/空标题/六级标题、同名标题边界、嵌套列表/引用、围栏和缩进代码、未闭合围栏、HTML/引用定义原文保留、长行、恰好上限及超限、纯空白间隙、源码位置和错误脱敏。
- 初次单测发现两个测试预期问题：围栏边界夹具实际为 4097 字节；模糊测试误把超过 512 个标题导致的合法数量拒绝判成失败。已修正夹具和断言，未调整生产上限来绕过测试。
- 补查时完善未闭合围栏末尾空白的保留和计数，增加成功与超限回归用例。
- 最终文档包普通测试重复 3 次通过，语句覆盖率 92.6%；专项 race 重复 3 次通过，包含并发切分确定性及结果隔离测试。
- 第一轮模糊测试 30 秒通过；补充代码正文边界后再运行 45 秒通过，后一轮报告执行 215859 次。模糊测试不等于全部 Markdown 输入已穷尽验证。
- 全量普通测试、全量 race、vet、build、gofmt 和 diff 空白检查通过。首次依赖整理和包测试因沙箱不能访问 Go 缓存失败，经授权重跑通过。
- 全量回归显式取消 `DATABASE_TEST_URL`、`PGVECTOR_TEST`；真实 PostgreSQL/pgvector/进程重启集成测试按条件 Skip，不记为外部验收通过。本步没有真实 Ollama 调用，也没有文档写库。
- 第 1 步记录的既有 Run 并发测试不稳定问题本轮未复验或修复，不能将本轮非外部回归通过解释为该问题已消除。

本步验证命令（Go 使用绝对路径）：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document -count=3 -cover
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document -race -count=3
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document -run '^$' -fuzz '^FuzzSplit$' -fuzztime=45s -parallel=2
env -u GOROOT -u DATABASE_TEST_URL -u PGVECTOR_TEST /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1
env -u GOROOT -u DATABASE_TEST_URL -u PGVECTOR_TEST /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

### 第 3 步：版本持久化

- 状态：已实现并完成下述验证，Owner 已授权进入第 4 步。
- 改动：在 `internal/store` 增加文档类型、状态查询、版本发布及对应测试。
- 验证：使用确定性向量验证首次导入、重复、历史重用、并发同内容/不同内容、修订号冲突、写入失败回滚和跨租户隔离。
- 完成后汇报并停下，等待 Owner 确认后才能进入第 4 步。

本步接口细化（不新增迁移或依赖）：

- `GetDocumentImportState` 显式接收租户、文档 ID、候选版本 ID，单条 SQL 返回修订号、当前版本/数量及候选版本是否存在/数量；文档不存在时修订号为 0。
- `PublishDocumentVersion` 接收同一归属、候选版本 ID、预期修订号及可选的新版本完整数据。新版本不存在时必须提供原文、版本元数据及全部 Chunk/向量；已有历史版本允许不提供数据，直接复用。
- Store 的版本键负责固定身份编码：域标记 `document-version-v1` 加 NUL，依次编码文件哈希、格式、切分策略、模型名、模型摘要（每项先写 8 字节大端字节长度，再写原字节），最后写 8 字节大端维度，再计算 SHA-256。不包含租户或文档 ID，归属由复合键隔离。
- Store 校验与表结构及发布完整性相关的边界；第 4 步导入器负责检查当前阶段固定模型/摘要/策略，不在持久化层创建供应商客户端。
- 发布使用 READ COMMITTED、首次创建 `ON CONFLICT DO NOTHING` 和文档行锁；先判断同目标已生效，再检查预期修订号，避免覆盖并发更新或 ABA。
- 所有新数据校验在事务前完成，事务内批量写入版本和 Chunk，再更新生效指针。取消后的清理使用独立有界 Context，失败不能掩盖原错误；提交结果未知不重试。

#### 实际交付

- 新增 `internal/store/documents.go`：文档数据类型、版本 ID 编码、参数校验、状态查询及安全错误/提交分类。
- 新增 `internal/store/document_publication.go`：首次创建竞争、锁行校验、批量写入、历史重用与原子切换。不改已有迁移、依赖、HTTP 或模型调用。
- 新增 `internal/store/documents_test.go`、`documents_integration_test.go`；同步 README 当前能力与本计划记录，未提交。
- `PublishDocumentParams` 携带 `TenantID`、`DocumentID`、`VersionID`、`ExpectedRevision` 和可选 `Version`；版本数据包含 `Key`、原文及全部 `DocumentChunk`，结果包含状态、版本 ID、Chunk 数量、修订号。
- 写入前检查版本 ID 与元数据一致、文件 SHA-256 与原文一致、内容/数量上限、连续序号、有序不重叠的 UTF-8 原文区间、行号、标题路径和有限非零 1024 维向量。片段间及尾部只能遗漏纯空白。Store 不重跑 Markdown 解析；标题语义与固定策略由切分器/导入器保证。
- 通过 pgx Batch 参数化写入全部 Chunk，向量用 `real[]::public.vector`，无新向量 SDK。旧版本及 Chunk 不执行 UPDATE，历史重用只更新文档行；修订号溢出明确拒绝。
- 完整服务器 ERROR（排除连接类及结果未知分类）和明确 ROLLBACK 作为已确认失败；提交期间断线、超时或未确认响应返回 `ErrDocumentCommitUnknown`。错误保留原始原因供 `errors.Is/As` 判断，但常规格式化不输出数据库正文；不得单独记录解包后的原始错误。
- 所有发布失败返回空结果；事务清理使用独立 5 秒 Context，清理失败追加到原错误，禁止静默吞掉。对于提交结果未知，不能将后续清理视为证明已回滚。

#### 第 3 步验证记录

- 环境：本机 PostgreSQL 17.12 (Homebrew)、pgvector 0.8.7；全部真实写入发生在 `agent_v2_test` 的独立 schema。向量为确定性夹具，无真实 Ollama 调用。
- 单测：版本键固定编码夹具/字段变化/长度前缀消歧；租户/文档 ID/版本元数据/原文摘要；数量、范围、源码覆盖、UTF-8、CRLF、同一行拆分、标题与向量约束；1 MiB/512 段上限；取消、未配置连接池；错误脱敏、提交分类和有界清理。
- 真实数据库：首次创建、当前版本零写重放、版本更新、历史重用且原版本/Chunk 整行快照不变、重新建立连接池后持久化读取、跨租户/文档隔离、最大 512 段批量发布。
- 并发：首次创建及已有文档的同目标/不同目标竞争，历史版本并发重新启用，修订号冲突和 A -> B -> A 防覆盖，连续切换期间状态查询的同快照一致性。
- 失败路径：第二段写入故障与提交时延迟约束故障，均核对完整行快照无变化；行锁等待超时、取消与恢复；缺失版本数据、修订号溢出、连接池关闭。
- 真实提交响应丢失：仅为测试连接包装网络读写，确认收到服务器 `COMMIT` 成功响应后丢弃响应并返回 EOF；验证 Store 返回结果未知、另一连接可见完整提交，显式重试返回 unchanged 且无重复写入。此测试没有修改 PostgreSQL 全局配置，不声称覆盖所有网络故障。提交超时分类另有确定性单测，未单独构造真实提交期间超时。
- 文档专项（包括已有文档迁移测试）最终重复三轮 race 通过；新增两个生产文件语句覆盖率为 194/199，即 97.5%。同一专项覆盖报告的 Store 整包为 34.2%，不能把未运行的其他 Store 逻辑算作本专项覆盖。
- 开启真实 PostgreSQL/pgvector 的全量普通测试与全量 race 均通过。此前已知 Run 并发不稳定用例本轮全量运行未失败，但并未修复或证明不再发生。
- vet 首次发现测试中 Context 取消函数缺少显式兜底调用，补充 defer 后重跑通过；build、gofmt、diff 空白检查通过。首次单测及覆盖率读取因 Go 缓存沙箱权限失败，经授权重跑通过。
- 收尾只读核对：测试 schema 残留 0；开发库 `documents`、`document_versions`、`chunks` 均为 0 行。本步没有执行真实文档导入，尚余第 4～6 步，仍需总体审查。

本步专项命令：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/store -run '^TestDocument' -count=1
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/store -run '^Test(Document|IntegrationDocument)' -race -count=3
```

全量验证使用本文第 5 节命令；不以专项通过替代全量或后续联合验收。

### 第 4 步：导入业务流程

- 状态：已实现并完成下述验证，Owner 已授权进入第 5 步。
- 改动：在 `internal/document` 增加导入器及测试；在 `internal/config` 增加总超时并同步 `.env.example`。
- 验证：真实测试库配合 HTTP Fake，覆盖多批顺序、后批失败零发布、摘要不匹配、取消、超时、无数据库长事务及历史版本零模型调用。
- 完成后汇报并停下，等待 Owner 确认后才能进入第 5 步。

本步接口细化（实施前落盘，不新增依赖或迁移）：

- `NewImporter(st *store.Store, cfg embedding.Config, timeout time.Duration)` 校验非空 Store、正总超时及固定模型身份，再构造现有 Embedding 客户端；构造不联网。不增加 Repository、供应商接口或注册中心。
- `Import(ctx, tenantID, documentID, source, format)` 接收内存原文，返回既有 `store.DocumentPublishResult`；不读文件、不加载配置、不迁移数据库、不关闭调用方的 Store。
- 原文基本校验复用切分器内部校验函数；先计算版本键并读取状态。当前版本相同直接返回，历史存在则携带原始修订号发布且不附带新版本数据。
- 新版本切分后每批最多 16 段、64 KiB，使用 Chunk 原文；逐批按原位置映射向量，核对模型身份、数量和维度。有限非零校验继续由客户端和 Store 保证，不重复实现供应商协议。
- 总 Context 覆盖校验、查询、切分、所有批次和发布；同步切分前后检查取消，单批与数据库操作保持各自上限。发布成功后不再用迟到的取消覆盖已确认的提交结果。
- 失败返回空结果，固定操作上下文不包含原文或供应商响应；保留 `errors.Is/As`，尤其不覆盖 `ErrDocumentConflict` 和 `ErrDocumentCommitUnknown`，不重试。
- 测试新增 `import_test.go`、`import_integration_test.go`；使用真实客户端 + 本地 HTTP Fake 和独立数据库 schema，不为测试引入生产接口。通过阻塞 Fake 并检查本导入连接的事务状态、另行切换版本，验证无长事务及旧快照冲突保护。
- `DocumentImportTimeout` 默认 5 分钟，沿用统一配置来源优先级和正数校验；所有调用 `config.Load` 的入口都会校验该数值，但服务启动不构造导入器。

#### 实际交付

- 新增 `internal/document/import.go`、`import_test.go`、`import_integration_test.go`。`chunk.go` 仅提取既有输入校验供导入前复用，不改变切分规则。
- 修改 `internal/config/config.go`、`config_test.go`、`.env.example`，增加总超时及配置来源/非法值测试；同步 README 和本计划。未改动数据库结构、Store 发布逻辑、HTTP、Agent、入口或依赖。
- 新版本使用固定身份计算版本键，先读取一次修订号，再切分和逐批向量化，最后调用 Store。失败返回空结果并保留底层分类；错误格式化只输出固定操作名。关键流程已补充中文注释。
- 当前版本重放零模型请求、零业务写入；历史复用零模型请求，仅切换指针。不同租户或文档即使版本 ID 相同，也不能复用对方的数据。

#### 第 4 步验证记录

- 使用本机 PostgreSQL 测试库的独立 schema 和确定性 HTTP Fake；HTTP 请求仍经过真实 Embedding 客户端。未调用真实 Ollama，未向开发库导入文档。
- 批次测试覆盖 1、16、17、33 段，其中完整批次恰好 64 KiB；逐条核对 Chunk 原文输入、标题路径、位置、顺序及确定性向量，数据库测试直接读取持久化结果。
- 失败测试覆盖后批上游错误、后批摘要变化、响应模型/数量/维度异常、全零向量、切分超限、关闭连接池；集成测试核对已有文档和首次导入失败时三表完整快照不变。
- 取消、父 Context 超时、单批超时、跨批共享总预算、查询锁等待及发布行锁等待超时通过；发布超时后解除锁可再次导入。固定延迟仅用于总预算实验，断言留出调度余量，不作为性能基准。
- 模型第二批阻塞时，通过限定本测试 `application_name` 的 `pg_stat_activity` 检查连接存在且无活动事务；另一导入可正常发布。原请求对不同目标和 A -> B -> A 返回冲突，对同目标返回 unchanged，不重试、不覆盖获胜方。
- 同一导入器并发创建相同内容，仅产生一个文档、一个版本和一组 Chunk。当前重放整行不变，历史恢复不改已有版本/Chunk，并验证跨租户和跨文档隔离。
- 仅在测试 schema 注入第二段写入失败，验证完整回滚、错误脱敏及 PostgreSQL 分类保留。提交结果未知在本步验证包装后的 `errors.Is` 保留；真实 COMMIT 响应丢失实验沿用第 3 步记录，没有将其重复描述成本步的新实验。
- 相关包初轮普通测试通过；专项三轮 race 通过，新增发布超时/跨批预算测试后相关包再连续三轮普通测试通过，全量 race 通过。文档包语句覆盖率 92.1%，其中新增 `import.go` 为 61/67（91.0%），配置包 100.0%；未为覆盖率添加生产接口或绕过真实客户端校验。
- 开启真实 PostgreSQL/pgvector 的全量普通测试通过；vet、build、gofmt 和 diff 空白检查通过。初次运行因沙箱 Go 缓存权限失败，授权后通过；首条数据库命令因 zsh 将未加引号的 `?` 作为通配符拒绝执行，补充引号后通过，属于命令问题而非产品测试失败。
- 第 1 步记录的既有 Run 并发不稳定用例本轮全量测试未失败，未作修复，不能宣称其已消除。
- 最终文件状态再次全量普通测试、vet、build 通过；收尾只读核对 PostgreSQL 17.12 (Homebrew)、pgvector 0.8.7/public，测试 schema 残留 0，开发库 `documents`、`document_versions`、`chunks` 均为 0 行。

本步专项命令：

```bash
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document ./internal/config -race -count=3
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/document ./internal/config -count=3
```

本步尚未提供文件读取/CLI，未完成真实模型与数据库的文档导入联合验收；同步 Markdown 解析只能在前后检查取消，独立事务清理预算仍由 Store 控制。剩余第 5、6 步，完成后仍需总体审查；本次不自动继续或提交。

### 第 5 步：CLI 接线

- 状态：已实现并完成下述验证，Owner 已授权进入第 6 步。
- 改动：新增 `cmd/docs-import` 入口及测试，连接上述实际流程。
- 验证：参数、文件类型/大小、输入失败不联网、成功摘要、失败退出、信号取消、输出脱敏；不调用对话模型。
- 完成后汇报并停下，等待 Owner 确认后才能进入第 6 步。

本步入口细化（实施前落盘）：

- 新增 `cmd/docs-import/main.go`、入口单测和独立 schema 集成测试；不改变 Importer/Store API、迁移或依赖。
- 命令只接受 `-id`、`-file`（以及标准帮助），拒绝未知选项、位置参数和非法 ID；扩展名按大小写不敏感识别 `.md`、`.markdown`、`.txt`。固定租户 `local`，不增加租户参数。
- 先读取并校验文件，再加载配置与联网。打开后核实为普通文件，按 1 MiB + 1 字节有界读取，不依赖 stat 大小判断；原文保持不变，拒绝无效 UTF-8、NUL、空白及超限。
- 当前 Unix 环境以非阻塞方式打开并核实文件类型，避免 FIFO 等特殊文件阻塞入口；符号链接只在最终目标为普通文件时接受，不扫描目录或请求远程 URL。普通文件同步读取在前后检查取消，不宣称可强制中断文件系统调用。
- 按既有顺序加载配置、打开 Store、迁移、构造导入器，关闭自己创建的文件和 Store。配置加载后即启动总预算，覆盖数据库准备和内部导入；SIGINT/SIGTERM 传递至该链路，底层事务清理仍使用独立预算。
- 成功 stdout 固定为 `status=<created|updated|reactivated|unchanged> version_id=<64位摘要> chunks=<数量>` 一行；不输出租户、文档 ID、文件路径、原文、向量或配置。失败 stderr 仅固定操作名与受控分类，退出码 1；成功和帮助退出码 0。
- “提交结果未知”分类优先于同时存在的取消/超时；不自动重试。发布已返回成功但 stdout 写入失败时也非零退出，明确说明发布已成功、摘要写入失败，不能描述为导入回滚；部分写入无法撤回已输出字节。
- 测试直接运行真实入口/Importer/Store，不增加生产依赖注入框架；无外部测试验证输入边界、输出及错误映射，真实测试库 + HTTP Fake 验证迁移、四种状态、失败退出、信号取消、日志脱敏、不调用对话模型。缺少测试库时明确 Skip，不调用真实 Ollama。

#### 实际交付与验证记录

- 新增 `cmd/docs-import/main.go`、`main_test.go`、`main_integration_test.go`；同步 `.env.example`、README 和本计划。未修改 Importer/Store API、数据库结构、依赖或 HTTP/Agent 主流程。
- 入口连接文件读取、配置、Store 迁移和导入器，固定租户 `local`，支持四种发布状态。总预算从配置加载后开始，SIGINT/SIGTERM 传递给数据库和模型调用。
- 参数与文件测试覆盖缺失/重复/未知参数、位置参数、非法 ID、大小写扩展名、恰好 1 MiB/超限、有界读取、UTF-8/NUL/纯空白、CRLF 原样保留、目录/FIFO/Socket 拒绝、普通文件和 FIFO 的符号链接。监听器核对输入错误时数据库和模型均零连接，并验证不会提前加载配置。
- 真实 PostgreSQL 独立 schema + HTTP Fake 验证首次迁移、首次导入、重复、更新、历史恢复、原文与租户、四张对话表不受影响。配置/连接/迁移失败、摘要不符、后批失败、总超时均无成功摘要；已有数据整行快照保持不变。
- 迁移锁等待实验验证 CLI 总预算覆盖数据库准备阶段；真实编译子进程验证退出码、跨进程重复导入及 SIGINT/SIGTERM 取消。模型仍为 HTTP Fake，不算真实 Ollama 验收。
- 输出失败覆盖返回错误、短写和真实关闭 stdout 管道；返回退出码 1，并明确提示发布已成功但摘要输出失败，数据库可见已发布文档。提交未知优先于取消/超时的映射用确定性错误用例验证，未重复构造真实提交响应丢失实验。
- 无外部测试通过，数据库用例按条件 Skip，不记作外部通过；随后启用真实测试库的入口测试通过，专项三轮 race 通过，入口包语句覆盖率 92.5%。真实子进程验证另行运行，不将其算入父进程覆盖率。
- 开启 PostgreSQL/pgvector 的全量普通测试、vet、build、gofmt 和 diff 空白检查通过。初次普通测试受 Go 缓存沙箱权限限制，授权后重跑通过，没有将其记为产品测试失败。
- 应用退出前启动的全量 race 未取得可恢复结果，不宣称该次通过；恢复后重新运行完整 `go test ./... -race -count=1` 并取得全部包通过结果。收尾只读核对测试 schema 残留 0，开发库三张文档表均为 0 行。
- 既有 Run 并发不稳定用例本轮全量测试未失败，未修复或宣称已消除。普通文件同步读取和 Markdown 解析仍只能在前后检查取消；当前特殊文件处理仅验证本机 Unix 环境。

专项复验命令：

```bash
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-import -race -count=3 -timeout=120s
```

第 5 步完成时尚余第 6 步真实 Ollama + PostgreSQL 联合验收与文档收尾；Owner 后续已授权推进，结果见下节，整体仍未提交。

### 第 6 步：联合验收与文档

- 状态：已实现并完成下述验证；后续总体审查通过，Owner 已授权提交。
- 改动：更新 `README.md` 和总体计划进度，运行完整验收。
- 验证：真实 Ollama 与 PostgreSQL 验证导入、重复、更新、历史恢复和进程重启后的持久化。
- 完成后汇报并停下，等待总体审查，不自动提交。

本步验收细化（执行前落盘）：

- 新增显式开启的 `cmd/docs-import/real_acceptance_test.go`，复用既有真实 CLI 编译、进程环境白名单及独立数据库 schema 测试辅助函数，不改生产 API、依赖、迁移或服务配置。
- `DOCUMENT_IMPORT_REAL_TEST=1` 才运行；开启但没有 `DATABASE_TEST_URL`、本机 Ollama 或匹配模型时必须失败，不能 Skip。未开启时明确 Skip，普通 Fake 测试不依赖真实模型。
- 固定连接本机 `127.0.0.1:11434`，核对版本和完整模型摘要；使用非敏感 Markdown 样例，分别含 17 和 18 个标题段，触发多批真实向量化。
- 每次启动新的 race 编译 CLI 进程：首次导入、重复、更新、历史恢复、恢复后的重复。另建数据库观察连接核对当前指针、revision、版本/Chunk 数量、原文和位置、1024 维有限非零向量及完整快照。
- 重复和历史恢复时使用仅计数并拒绝请求的本地 HTTP 探针，验证零模型请求；探针不生成任何向量，不冒充真实 Ollama。新内容外部请求被拒绝、切分超限等失败核对旧数据不变。
- 所有写入发生在测试库唯一 schema，验收后只清理本次对象；不重启 PostgreSQL 或 Ollama，不删除全局扩展或修改模型标签。“重启”仅指 CLI 进程退出后重新启动，不声称数据库服务重启或断电恢复。
- 最终运行全量普通测试、race、vet、build、gofmt 和 diff 检查，同步 README、总体计划及本计划；将“已实现待总体审查”和后续检索/引用/拒答未实现明确区分。

#### 实际交付与验证记录

- 新增 `cmd/docs-import/real_acceptance_test.go`，更新 README、本计划和总体计划进度。未修改生产代码、API、依赖或数据结构，不接入检索或 Agent。
- 真实环境：本机 Ollama `0.40.19`、`bge-m3:latest`，摘要 `7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab`、1024 维；PostgreSQL `17.12 (Homebrew)`、`public.vector 0.8.7`。
- 真实向量化：首次 17 段得到 `created`，更新为 18 段得到 `updated`，触发多批模型请求；逐段核对来源位置、内容及有限非零的 1024 维持久化向量。更新后保留 2 个版本、35 个 Chunk。
- 每次运行新的 race 编译 CLI 进程；重复得到 `unchanged`，恢复原文得到 `reactivated`，恢复后重复仍为 `unchanged`。修订号随创建、更新、恢复依次为 1、2、3；重复不改库，恢复不改变已有版本/Chunk 整行快照。
- 重复和历史恢复使用仅返回 503 的计数探针，核实零模型请求，不以 Fake 向量替代真实生成。新内容遇到该探针得到 `EMBEDDING_UPSTREAM`，恰好一次请求且无重试；超限代码块在切分时失败，不再请求模型，两种失败均无成功摘要、旧数据库快照不变。
- 显式开关验证：未启用时用例 Skip，不算真实外部通过；启用但缺少 `DATABASE_TEST_URL` 时按预期 FAIL，是验收开关的负向探针结果，不是产品失败。真实 Ollama 连通检查首次受沙箱限制，授权重跑成功。
- 真实联合验收专项通过；随后开启真实数据库与 pgvector 的全量普通测试通过（未开启真实模型用例，该用例 Skip）。开启真实模型、数据库和 pgvector 的全量 `-race -count=1 -timeout=5m` 也通过，包含最新验收代码的成功与失败路径。
- `go vet ./...`、`go build ./...`、`gofmt -l cmd internal`、`git diff --check` 通过。首次全量普通测试命令因连接串未加引号被 zsh 通配规则拦截，测试未启动；修正引用后执行成功，未记作产品失败。
- 收尾只读核对：测试 schema 残留 0；开发库 `documents`、`document_versions`、`chunks` 均为 0 行。所有验收写入位于测试库隔离 schema，已清理。
- 已知限制：未重启 PostgreSQL/Ollama，未验证断电恢复、其他环境、真实对话模型或检索质量；既有 Run 并发不稳定用例本轮未失败，不代表已修复。第 3 周检索、引用、拒答等后续能力尚未实现。

本阶段剩余实施步骤为 0；六步已实现并验证，总体审查通过，Owner 已确认并授权提交，不自动推进下一阶段。

总体审查复验：全量普通测试、开启真实模型/数据库/pgvector 的全量 race、独立真实导入验收、vet、build、gofmt、diff 检查均通过。切分器 fuzz 执行 939,195 次通过。八个审查维度均通过，未发现本阶段必须修改的问题；既有 Run 并发不稳定问题未修复。测试 schema 残留 0，开发库三张文档表仍为空。

每步同时交付实现和测试，关键流程使用中文注释；汇报实际改动、验证结果、限制和剩余步骤。“继续”仅执行下一步；任何超出本方案的 API、依赖或结构变化先报告并等待确认。

## 5. 验证与验收标准

- 数据库测试使用独立测试 schema，仅清理自身对象；不得删除全局扩展或真实文档。普通测试用确定性 Fake；真实模型验证使用非敏感夹具并单独记录。
- 必须覆盖：失败时旧版本保持完整、并发切换不覆盖新结果、旧版本复用不新增数据、租户隔离、源码定位准确、输出无敏感信息；提交未知不能归为确定失败。
- 每步运行相关包测试；最终开启真实数据库测试并执行全量验证。
- 未开启外部测试必须标注 Skip；开启后缺环境必须失败。真实验收只承诺本机已验证组合，不宣称检索、RAG 质量或其他数据库版本通过。
- 完成六步后仍需总体审查和 Owner 明确确认，才能进入后续阶段。

最终验证命令：

```bash
env -u GOROOT -u DOCUMENT_IMPORT_REAL_TEST PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1

env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1 -timeout=5m

# 单独重复真实联合验收；未开启开关时会明确 Skip。
env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-import \
  -run '^TestRealDocumentImportAcceptance$' -race -v -count=1 -timeout=5m

env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```
