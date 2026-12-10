# 第四周第四阶段：第 18 步测试与总体审查

日期：2026-12-10。

当前结论：**5 项问题已按 Owner 指令修复，复审通过，Owner 已确认并授权提交。** 带/不带隔离数据库的全量普通及 race、静态检查、真实 Git 和 Fake 模型主流程均通过；当前证据与八维度结论见第 6 节。

审查依据：[阶段方案](../plan/week4-stage4-list-recent-commits.md)、`AGENTS.md`，以及相对 `d2c5ce0` 的实际工作区改动（包括新增但未跟踪的文件），不是仅审查方案。本阶段实现与复审已完成并经 Owner 确认，后续 `search_error_logs` 和第四周整体验收未实施。

第 1～5 节保留首次审查时的失败证据、当时行号及停等状态，不代表修复后的结论；不要将历史失败记录删除或改写为当时通过。

## 1. 必须修改的问题

### P1：对象目录符号链接绕过独立仓库检查

- 位置：[repository.go:172](../../internal/gitrepo/repository.go#L172)。
- 检查拒绝 `.git` 符号链接和 alternates 等标记，但没有检查 `.git/objects` 本身是否指向仓库之外。保持 `.git` 为普通目录，将 objects 移至外部后放回符号链接，`InspectRepository` 仍成功，违反本阶段不接受外置/共享对象目录的明确边界。
- 证据：`TestRepositoryRejectsUnsafeLayouts/objects-symlink` 在普通及 race 中失败，报告“不安全仓库布局被接受”；其他受测非法布局拒绝通过。
- 建议：在登记和每次读取的公共检查中验证对象目录及实际对象路径的符号链接/规范路径边界，拒绝外置或共享对象。不要只补另一个标记文件检查。本项不要求防御已排除的本机写权限 TOCTOU 攻击。

### P2：输出超限没有立即终止子进程

- 位置：[client.go:73](../../internal/gitrepo/client.go#L73)、[client.go:123](../../internal/gitrepo/client.go#L123)。
- `limitedBuffer.Write` 返回错误只停止管道复制；`cmd.Run` 仍等待进程退出。子进程超限后不再写输出而继续等待时，直到父期限耗尽才被回收，`WaitDelay` 不能替代超限主动终止。
- 证据：`TestClientOutputLimitStopsProcess` 使用当前测试二进制输出超过 64 KiB 后等待，3 秒父期限耗尽才返回。普通及 race 均失败。
- 建议：超限时主动取消子进程上下文或终止进程并回收，保留 `ErrGitOutputLimit`；不要把内部主动终止误报为客户端取消。

### P2：外发批准检查脱离总预算

- 位置：[reader.go:59](../../internal/gitrepo/reader.go#L59)、[reader.go:87](../../internal/gitrepo/reader.go#L87)。
- `ListRecentCommits` 调用 `PreviewRecentCommits`，后者返回时已经取消局部预算；之后的批准循环既不共享该预算，也不在返回前检查取消。批准阶段取消父 Context 或超过预算时，Reader 仍返回成功。
- 证据：`TestReaderApprovalHonorsCancellationAndBudget` 的 `cancel`、`budget` 子用例都失败。测试确认实际进入批准回调，避免 Git 阶段提前超时造成假通过。
- 建议：由完整查询持有同一个预算，将查库、Git、解析和批准置于预算内，并在返回结果前检查状态。当前 Executor 仍有父请求检查，因此不把这个 Reader 缺陷夸大为已证明 HTTP 会将取消后的内容送入模型。

### P2：维护 CLI 将短写当成成功

- 位置：[main.go:241](../../cmd/git-repositories-admin/main.go#L241)。
- `writeText` 丢弃 `io.WriteString` 的字节数。Writer 返回不足长度且无 error 时，维护命令成功退出，操作者可能得到不完整结果且无法辨别数据库已经提交。
- 证据：`TestRepositoryAdminShortWrite` 和真实 PostgreSQL 的 `TestIntegrationRepositoryAdminLifecycle` 失败；后者确认状态变更已提交但输出短写未报告错误。实际 EPIPE 路径能够报告错误，不能与短写问题混为一谈。
- 建议：检查写入字节数并返回 `io.ErrShortWrite`，继续使用现有“数据库已提交、输出失败”的诊断，不能声称事务回滚。

### P2：仓库检查吞掉取消与子进程错误分类

- 位置：[repository.go:139](../../internal/gitrepo/repository.go#L139)。
- 多处将 `gitText` 的错误与内容不匹配合并，直接返回 `ErrInvalidRepository` 或 `ErrRepositoryIncomplete`，导致取消/进程故障被描述为仓库非法，安全错误链也丢失。
- 证据：`TestInspectRepositoryPreservesProcessFailure` 对合法临时仓库传入已取消 Context，得到 `ErrInvalidRepository`，而非可由 `errors.Is` 识别的 `context.Canceled`。
- 建议：分别处理执行失败和输出不匹配，用固定安全文本包装执行原因，不拼接路径或 stderr。Reader 另有 Context 复查，本项主要证明直接检查和维护命令的错误分类缺陷，不宣称所有 HTTP 取消路径均失败。

## 2. 改动与行为

第 1～17 步生产改动：

- `internal/config/{config,gitrepo,git_model_access}.go`、`.env.example`：运行预算、旧绑定键拒绝、三元组外发白名单。
- `internal/store/git_repositories.go`、`migrations/0007_git_repositories.sql`：仓库归属、唯一约束、登记幂等、启停与按团队查询。
- `internal/gitrepo/{client,repository,reader}.go`：受限子进程、真实 Git 第一父链、目录身份与整批批准。
- `internal/auth/authorization.go`、`internal/tool/{executor,commits}.go`、`internal/httpapi/agent.go`：角色复查、工具输入输出、403/500 分类。
- `cmd/server/main.go`、`cmd/agent-smoke/main.go`、`cmd/git-repositories-admin/main.go`、`cmd/git-commits-preview/main.go`：主流程装配及受控 CLI。
- README、阶段计划、总体计划与前置边界记录：运行顺序和当前状态。

本次第 18 步新增/适配：

- 新增 config、gitrepo、Store、tool、HTTP、两个 CLI 的测试，另有 `cmd/server/commits_integration_test.go` 和 `internal/httpapi/commits_debug_test.go`。
- `internal/testutil/{git,database}.go` 供多个测试包复用真实临时 Git 与显式隔离数据库夹具；生产链路不调用它们。
- 适配 agent/httpapi/tool 原有测试的第四个 Executor 参数；适配 Store 迁移总数为 7，保留“升级前只有 6 个迁移”的测试前提。
- `cmd/server/main_integration_test.go` 为原有进程夹具补充 Git 所需显式 PATH；未移除原测试或降低原断言。
- 新增本报告，同步当前计划状态；未修改生产实现来消除上述失败。

真实行为：同服务多团队、团队多仓库、单仓库唯一团队；每次查询按可信身份查库，批准按团队/仓库/完整提交 ID 区分；两个 HTTP 入口可执行 Git 工具，Run 保存快照并支持不重新查库/Git/模型的回放。没有新增仓库管理 HTTP API、远程 Git、源码读取或日志工具。

## 3. 实际验证

Go：`go1.25.1 darwin/arm64`，所有 Go 命令使用 `/Users/mengxiangzhi/sdk/go1.25.1/bin/go`，`env -u GOROOT GOTOOLCHAIN=local`、`-mod=readonly`。

数据库是本次新建的独立临时 PostgreSQL 17.12 集群，监听 `127.0.0.1:55438`；安装已有本机 `vector` 扩展 0.8.7，每个测试使用隔离 schema。不是开发库。真实模型门控全部关闭，模型为本机 HTTP Fake；未读取真实 `.env`、修改实际批准或向主仓库制造提交。

收尾只读检查测试 schema 残留为 0，随后 `pg_ctl -m fast -w stop` 成功停止该临时集群；已有开发数据库未停止，临时集群日志保留供排查。

| 检查 | 真实结果 |
| --- | --- |
| 无 `DATABASE_TEST_URL`，`go test ./... -count=1` | 失败；gitrepo 与维护 CLI 复现上述问题。数据库用例 Skip，不计通过。 |
| 无数据库，`go test -race ./... -count=1` | 失败；同类断言失败，未报告 data race，不称为 race 全通过。 |
| 隔离 PostgreSQL，`go test ./... -count=1` | 失败；gitrepo 与维护 CLI 失败，其余包通过。维护 CLI 真实库用例另复现已提交短写。 |
| 隔离 PostgreSQL，`go test -race ./... -count=1` | 失败；同五项问题，未报告 data race，其余包通过。 |
| `go vet -mod=readonly ./...` | 通过。 |
| `go build -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过，无输出。 |
| `TestIntegrationGitCommitsLifecycle` | 通过，真实服务及维护/预览 CLI 子进程、临时 Git、隔离 PostgreSQL、Fake 模型。 |
| `TestGitCommitsAgentDebugFlow` | 通过，真实数据库和临时 Git，Fake 模型；登录至工具、Run 保存和停用后的回放。 |
| `GIT_REPOSITORY_REAL_TEST=1` + `TestRealProjectGitReadOnly` | 通过，只读查询本项目真实 Git，得到 5 条摘要；未调用模型。 |
| 真实对话模型、开发库迁移/登记、多个真实团队业务仓库 | 未执行，不计验收成果。 |

真实进程用例覆盖：空表启动后登记无需重启、两团队三仓库、同哈希不同仓库批准隔离、Admin 预览、两个 Agent 入口、启停/重新启用、服务重启、失败 Run、回放、跨团队拒绝、数据库故障、断管及日志脱敏。Store 用例覆盖迁移升级、重复迁移、约束、并发登记、幂等和查询故障。

全量最终失败用例为：

1. `TestRepositoryRejectsUnsafeLayouts/objects-symlink`
2. `TestClientOutputLimitStopsProcess`
3. `TestReaderApprovalHonorsCancellationAndBudget/{cancel,budget}`
4. `TestRepositoryAdminShortWrite`、`TestIntegrationRepositoryAdminLifecycle`（后者仅数据库模式）
5. `TestInspectRepositoryPreservesProcessFailure`

验证中曾遇到并已解决的环境/测试问题，不算产品发现：

- 初次受沙箱限制无法监听 TCP、写入 Go 缓存或初始化 PostgreSQL 共享内存；获准重跑后消除。
- 初始既有构造器与迁移计数测试不匹配；按本步职责适配后消除。
- 一次未引用含 `?` 的测试连接参数触发 zsh glob 错误；引用后重跑。
- 新子进程夹具参数缺少 `--` 被 Go 测试入口拒绝；修正后重跑。
- 新工具测试误要求“未找到”映射仍保留 Store 原错误；按既有权限映射契约修正，真实数据库故障仍要求保留错误链。最终 tool 包普通/race 通过。

## 4. 八维度审查

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | gofmt、vet、build 通过；入口在 cmd，业务在 internal；新增复杂测试含中文约束注释。 | 保持现有布局，修复时同步维护关键注释。 |
| 逻辑正确性 | 有问题 | `reader.go:59` 批准阶段预算外执行；`main.go:241` 短写当成功，相应回归失败。 | 修复总预算生命周期与完整输出判断。 |
| 异常处理 | 有问题 | `repository.go:139` 取消原因丢失；`TestInspectRepositoryPreservesProcessFailure` 失败。 | 分开检查执行错误和业务结果，保留安全错误链。 |
| 性能问题 | 有问题 | `client.go:84` 超限仍等待子进程，`TestClientOutputLimitStopsProcess` 等至父期限。 | 超限主动终止并回收，继续限制缓冲内存。 |
| 并发安全 | 通过（受测范围） | 带/不带数据库 race 未报告数据竞争；并发登记、白名单只读、跨仓库 Reader 用例通过。 | 保留并发回归；断言失败使全量 race 命令仍失败，不宣称完全证明并发安全。 |
| 安全性 | 有问题 | `repository.go:172` 漏检外部对象符号链接；角色/跨团队/外发隔离和日志脱敏测试通过。 | 修复对象存储边界，不放宽既有身份与外发校验。 |
| 可维护性 | 有问题 | `ListRecentCommits` 复用已经结束预算的 `PreviewRecentCommits`，职责边界使调用者遗漏全程约束。 | 用局部共享读取流程复用代码，由外层完整操作管理预算；不新增通用框架。 |
| 可测试性 | 通过（本次覆盖） | 新回归真实触发五项生产缺陷；真实 Git/数据库、Fake 模型和真实模型边界分别门控；批准测试检查回调已到达。 | 保留失败测试待修复，不删除/Skip；进程期限测试在极慢环境失败时应检查夹具，不能直接归因产品。 |

## 5. 调试与限制

推荐 Debug：[TestGitCommitsAgentDebugFlow](../../internal/httpapi/commits_debug_test.go#L23)。先显式提供专用回环 `DATABASE_TEST_URL`，再在 IDE 运行；不提供时 Skip。该用例会创建并清理独立 schema，使用真实临时 Git，模型不发往外部。

本阶段完整验收仍被上述 5 项阻塞。只验证本机 PostgreSQL 17.12、当前 Git 和 darwin/arm64，不代表其他版本/平台验证通过；临时仓库不代表多个真实业务仓库接入。读取预算测试以可控批准回调模拟时间消耗，实际静态白名单当前为内存查询；这不免除方案规定的总预算和取消契约。

测试代码与报告已交付，不将“执行完验证”写作“18/18 验收通过”。等待 Owner 明确授权修复或安排其他模型修复，再复审；不自动提交或进入下一阶段。

## 6. 修复与复审记录

Owner 授权“好，都修一下”后实施，日期仍为 2026-12-10。五项均修复，未发现本轮范围内其他必须修改的问题；未改变接口、依赖、表结构、角色权限或外发白名单契约。

### 6.1 修改文件和行为

| 问题 | 修复位置 | 行为与回归证据 |
| --- | --- | --- |
| P1 对象目录链接 | `internal/gitrepo/repository.go:147`、`:225` | 登记和查询都在 Git 执行前检查对象目录；不跟随任何内部符号链接，拒绝非普通对象文件。`TestRepositoryRejectsUnsafeLayouts`、`TestRepositoryRejectsLinkedObjectEntries` 覆盖 objects、分片目录、松散对象、pack 目录/文件、info 目录链接；正常 pack 与真实项目读取通过。 |
| P2 超限进程回收 | `internal/gitrepo/client.go:73`、`:129` | 超限回调取消专用子进程 Context，`cmd.Run` 完成回收后才返回；仍报告 `ErrGitOutputLimit`，不取消父请求。`TestClientOutputLimitStopsProcess` 覆盖 stdout/stderr 超限后等待的进程。 |
| P2 批准预算 | `internal/gitrepo/reader.go:71`、`:108` | 预览和外发共用私有读取流程，唯一预算持续到批准结束；批准前后检查取消/超时。四个批准回归覆盖允许和拒绝回调下的取消与局部预算。 |
| P2 维护 CLI 短写 | `cmd/git-repositories-admin/main.go:241` | 检查字节数并返回 `io.ErrShortWrite`；数据库已经提交时仍输出原有明确诊断。短写/断管错误类别与真实 PostgreSQL 生命周期用例通过。 |
| P2 错误分类丢失 | `internal/gitrepo/repository.go:153`、`:281`，`client.go:96` | 分开处理执行失败和内容不匹配，安全包装保留 `errors.Is/As` 原因与退出状态；main 解析不再将所有执行错误当成缺少分支。`TestRepositoryGitFailureClassification` 覆盖七个命令失败位置，验证原退出码可识别且路径/诊断不出现在错误文本。 |

测试变更位于 `internal/gitrepo/{client,reader,repository}_test.go` 和 `cmd/git-repositories-admin/main_test.go`。原失败测试均保留并通过，只增加覆盖和更强的错误分类断言；未用 Skip 或删除断言消除失败。计划、README、前置边界及本报告同步当前状态。

### 6.2 实际复验

沿用第 3 节 Go SDK、外部验证关闭规则和独立临时 PostgreSQL 17.12 集群（vector 0.8.7）。所有 Go 命令均 `env -u GOROOT GOTOOLCHAIN=local`、`-mod=readonly`。

| 检查 | 本轮结果 |
| --- | --- |
| `go test ./internal/gitrepo ./cmd/git-repositories-admin -count=1` | 通过，原五项失败不再复现。 |
| 上述两包 `-race -count=3 -timeout=5m` | 三轮通过，包含新增内部对象链接、打包对象和错误链回归。 |
| 无 `DATABASE_TEST_URL`，`go test ./... -count=1 -timeout=15m` | 通过；数据库门控用例 Skip，不算数据库验收。 |
| 无数据库，`go test -race ./... -count=1 -timeout=20m` | 通过，无 race 报告。 |
| 隔离 PostgreSQL，`go test ./... -count=1 -timeout=20m` | 全部包通过；server 包 83.829 秒，包含真实服务与 CLI 生命周期。 |
| 隔离 PostgreSQL，`go test -race ./... -count=1 -timeout=20m` | 全部包通过，无 race 报告；server 包 92.092 秒。 |
| `go vet ./...`、`go build ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 通过，无输出。 |
| 显式 `GIT_REPOSITORY_REAL_TEST=1` 的本项目只读验收 | 通过，5 条摘要，未向模型外发。 |
| 真实模型、开发库、多个真实业务仓库 | 未执行；模型为本机确定性 Fake。 |

本轮环境问题如实记录：首次专项测试被 Go 缓存沙箱权限拒绝，获准重跑后通过；临时数据库首次重启漏带独立端口参数，因默认 5432 已占用而启动失败，未连接或停止原服务；显式补回 `127.0.0.1:55438` 和专用 socket 参数后启动成功。这两项是运行环境/启动命令问题，不是产品测试失败。

本轮结束只读检查测试 schema 残留为 0，专用临时 PostgreSQL 已成功停止，日志保留；未停止已有开发数据库。

### 6.3 八维度复审

| 维度 | 结论 | 当前证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | gofmt/vet/build 通过；修改保持原文件职责并补充中文流程注释。 | 无需额外修改。 |
| 逻辑正确性 | 通过 | `reader.go:108` 批准前后检查；`main.go:241` 短写拒绝；原回归及真实库流程通过。 | 保留相关回归。 |
| 异常处理 | 通过 | `client.go:96` 安全错误链，`repository.go:153` 起逐命令分类；七个故障注入分支通过。 | 不将底层 stderr 或错误链全文直接用于诊断日志。 |
| 性能问题 | 通过（当前范围） | 输出超限主动回收；`repository.go:253` 每批最多 128 项，不读对象内容，扫描检查总预算；真实仓库查询通过。 | 对象检查为目录项线性遍历，大量松散对象的仓库仍须实测预算，不宣称大仓库性能已验收。 |
| 并发安全 | 通过（受测范围） | 四种全量模式通过，专项 race 三轮通过；stdout/stderr 独立缓冲，取消句柄可并发调用，读取结果在 Wait 完成后检查。 | 保留 race 与跨仓库并发回归。 |
| 安全性 | 通过（约定威胁边界内） | 对象内外链接均拒绝；错误文本脱敏回归通过；角色、跨团队、批准隔离和真实进程日志测试通过。 | 仍要求 Owner 可信管理本机目录，不承诺防御本机写权限者并发替换。 |
| 可维护性 | 通过 | `reader.go:71` 局部复用完整读取流程；没有通用框架、新接口或重复表。 | 后续修改仍由完整操作统一持有预算。 |
| 可测试性 | 通过 | 原失败测试不删减；新增内部链接、普通 pack、stdout/stderr、七处错误链及批准拒绝时超时覆盖；临时库和 Fake 门控明确。 | 保留 Debug 入口，外部验证单独标注。 |

已知限制：同步内存批准函数没有可强制中断的接口，本次检查其调用前后预算并拒绝过期结果，不用 goroutine 包装制造泄漏；当前生产实现只是内存白名单查询。文件系统调用本身也不是可强制中断的网络请求，当前支持受控本机目录，不扩展到挂起的网络文件系统。其他版本、平台、真实模型和超大对象库未验收。

本阶段实现与复审完成，等待 Owner 确认；未自动提交、推送或展开下一阶段。

2026-12-10，Owner 随后明确要求提交，已确认上述交付与复审结果；本报告随阶段代码一并归档，不自动推送或进入下一阶段。
