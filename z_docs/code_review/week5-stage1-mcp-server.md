# 第五周第一阶段代码审查：最小 MCP Server

> 当前状态（2026-12-14）：第 8 节独立审查发现的三项问题已按 Owner 授权修复，**修复自检通过，待独立复审与 Owner 确认**。修复与验证见第 9 节；第 1～8 节保留历史，不再沿用此前“等待提交”的结论。

- 审查日期：2026-12-14
- 审查范围：`3b02f04..工作区` 的第五周第一阶段改动
- 审查对象：MCP 配置、专用 JWT、Bearer 中间件、`get_issue` 适配器、Streamable HTTP Handler、`cmd/mcp-server`、测试与文档
- 审查方式：逐文件 diff、真实 PostgreSQL 17.12 隔离 schema、固定端口真实进程、真实 MCP SDK 客户端、全量普通/race、vet、build、gofmt、`git diff --check`
- 结论：审查发现 1 个协议错误边界、1 个请求超时边界和 1 个文档状态问题；**修复与复审后均已解决**。当前实现与测试符合阶段方案，等待 Owner 确认后提交。

## 1. 改动范围

| 文件/模块 | 改动 |
| --- | --- |
| `internal/auth/config.go`、`internal/config/mcp.go` | MCP 独立配置与凭证隔离 |
| `internal/auth/mcp_token.go` | MCP 专用 JWT 签发/验签，5 分钟上限 |
| `internal/mcpserver/auth.go` | Bearer 中间件，查询当前身份并写入 Context |
| `internal/mcpserver/get_issue.go` | MCP 工具适配器，复用 `tool.Executor` |
| `internal/mcpserver/handler.go` | 无状态 Streamable HTTP、`/mcp`、请求体/超时边界 |
| `cmd/mcp-server/main.go` | 独立启动入口、数据库迁移、监听与优雅退出 |
| `go.mod`、`go.sum`、`.env.example`、`README.md` | SDK 直接依赖与运行说明 |
| 测试 | auth/config/mcpserver 单测、SDK 客户端协议流 |

未接入 Agent、MCP Client 或 Token 签发 API；没有新增业务表。

## 2. 八维度审查

### 2.1 代码规范：有问题（文档）

- 新增 Go 文件通过 `gofmt`，命名和职责划分清晰；`internal/mcpserver` 只包含 HTTP/协议适配，没有复制 Issue 业务逻辑。
- **P3：`.env.example:37` 仍写着“目前仅完成配置加载，独立 Server 与专用验签将在后续步骤接入”**，与当前已实现 Server、Bearer 中间件和真实进程验收矛盾。提交前必须同步。
- `internal/mcpserver/auth.go` 中存在未使用的包级常量 `codeRequestCanceled`（当前取消路径不写响应）；不影响构建，但属于可清理的死代码。
- `.idea/go.imports.xml` 是未跟踪的 IDE 文件，提交前不应纳入。

### 2.2 逻辑正确性：有问题（P1）

**必须修复：工具失败可能返回 `(nil, nil)`。**

位置：[`internal/mcpserver/get_issue.go:74-76`](</Users/mengxiangzhi/GolandProjects/mine/agent-v2/internal/mcpserver/get_issue.go#L74-L76>)

```go
if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
    return nil, ctx.Err()
}
```

当 `err` 包装了 `context.Canceled`，但父请求 Context 尚未取消时：

```text
ctx.Err() == nil
返回 result=nil, err=nil
```

这违反 `mcp.ToolHandler` 的返回约定：调用方既没有工具结果，也没有错误。SDK 可能把该调用当作异常空结果或触发后续协议错误，客户端无法得到稳定分类。临时探针已复现：让 Issue 依赖返回 `context.Canceled`，父 Context 保持有效，Handler 返回 `(nil, nil)`。

修改建议：

```go
if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
    if ctxErr := ctx.Err(); ctxErr != nil {
        return nil, ctxErr
    }
    return nil, context.Canceled
}
```

并补一条“内部取消、父 Context 未取消”的回归测试。

其余逻辑通过：

- MCP Token 有效期、Issuer/Audience、严格 Claims、API/MCP 互拒有测试。
- Developer/Maintainer/Admin 可查询，Viewer、未批准、未找到、非法参数分类正确。
- SDK 客户端 `tools/list` 只返回 `get_issue`，调用成功与错误路径均验证。

### 2.3 异常处理：有问题（同 P1）

- `getIssueFailure` 的取消分支如上，是本次审查唯一必须修改的错误处理缺陷。
- 401/403/500/504 分类、错误脱敏、提交/查询失败不泄露正文均通过。
- 其余 Store/Reader/Executor 错误链通过 `errors.Is` 分类，没有发现吞错或错误归类。
- 还可能存在：`GetIssueAdapter.Handler` 对零值适配器（`a.executor == nil`）会 panic；构造函数已阻止正常路径，暂不列为阻塞项。

### 2.4 性能问题：通过，但请求超时边界不完整（P2）

- 无 N+1、无重复数据库查询；`get_issue` 复用单次 Reader 查询。
- 请求体上限 256 KiB、工具输出 64 KiB。
- **P2：`withTimeout` 只给请求 Context 加 30 秒期限；`cmd/mcp-server` 只设置 `ReadHeaderTimeout`，没有 `ReadTimeout`/`WriteTimeout`。** 慢速客户端可以在认证后逐字节发送请求体，或慢速读取响应，阻塞超过 30 秒；Context 取消不能中断已经阻塞的 socket Read/Write。`handler.go:74-83` 与 `cmd/mcp-server/main.go:83-89` 需要补 socket 级 deadline，或通过 `http.ResponseController` 设置读写 deadline。
- 该问题需要有效 MCP Token，不是未认证公开入口，但违反阶段方案“请求超时”边界，报告为必须修复。

### 2.5 并发安全：通过

- `MCPTokenManager` 构造后只读；`now` 函数可并发调用。
- Handler 使用同一个 `*mcp.Server` 处理无状态请求，SDK 支持并发；真实 SDK 客户端验收通过。
- `IdentityService` 每请求查库，不缓存角色；工具执行前 `Executor` 再复查。
- 全量 `-race` 通过。

### 2.6 安全性：通过

- API JWT 与 MCP JWT 使用独立配置、密钥、Issuer、Audience；测试覆盖互拒。
- 每个 `/mcp` 请求先认证，初始化、`tools/list`、`tools/call` 都需要 Bearer。
- 团队和用户只从 Token 与数据库取得，工具参数只有 `issue_id`。
- 未批准 Issue 不返回正文；错误不输出 Token、DSN、Issue 内容或原始诊断。
- SDK logger 为 nil；应用日志不输出请求参数。
- 保留 SDK 本机 Host 防护，未关闭 DNS rebinding 检查。
- 未发现越权或注入路径。

### 2.7 可维护性：基本通过

- 配置、认证、工具适配、HTTP Handler、启动入口分层清晰。
- `bearerToken` 与 API HTTP 入口重复实现；当前为避免 auth 包依赖 HTTP，属于可接受的最小重复。若后续 MCP 客户端继续扩展，可再抽取。
- `getIssueFailure` 的取消分类需要修复后，错误分类逻辑会更完整。
- `Handler` 嵌入 `http.Handler` 便于启动入口复用；职责没有膨胀。

### 2.8 可测试性：通过，但需补取消边界测试

- 新增 auth/config/mcpserver 测试覆盖 JWT、配置、认证、工具和协议流。
- 真实固定端口进程 + SDK 客户端验收通过。
- **测试缺口：没有覆盖“内部错误为 `context.Canceled`、父 Context 仍有效”的分支**，因此 P1 未被现有测试发现；修复时应新增该用例。
- 没有自动化测试请求慢读/慢写 deadline；修复 P2 时应至少验证 `http.Server` 配置或使用可控阻塞连接验证。
- 当前真实进程验收使用固定端口、隔离 schema、真实登录用户和 Fake 对话模型；未用真实模型，这是正确边界。

## 3. 实际验证结果

```text
go test ./...                       无数据库        → 通过
go test -race ./...                 无数据库        → 通过
go test ./...                       隔离 PostgreSQL → 通过
go vet ./...                                        → 通过
go build ./...                                      → 通过
gofmt -l cmd internal                                → 无输出
git diff --check                                     → 干净
固定端口 127.0.0.1:18091 真实进程 + SDK 客户端       → 通过
```

真实验收结果：

- SDK 初始化成功；
- `tools/list` 只返回 `get_issue`；
- Developer 查询已批准 Issue 成功；
- Viewer 被拒绝；
- API JWT 无法建立 MCP 会话；
- 非 `/mcp` 路径 404；
- 超大请求体 413；
- SIGTERM 优雅退出。

该验收不包含真实对话模型、Agent 接入、Token 签发 API 或断线恢复。

## 4. 必须修改项（按严重度）

1. **P1：修复 `getIssueFailure` 取消分支返回 `(nil, nil)`**（`internal/mcpserver/get_issue.go:74-76`），并补回归测试。
2. **P2：补齐 MCP HTTP socket 读写超时**（`internal/mcpserver/handler.go:74-83`、`cmd/mcp-server/main.go:83-89`），保证 30 秒边界对慢读/慢写生效。
3. **P3：同步 `.env.example:37` 的过时状态说明**，并在提交前移除未跟踪的 `.idea/go.imports.xml`。

## 5. 已知限制

- 未接入 Agent，未实现 MCP Client 或 Token 签发 API。
- 未调用真实模型；不验证真实对话质量。
- 仅本机 PostgreSQL 17.12、单实例；未验证多实例、数据库重启或故障切换。
- 未提交、未迁移开发库。

## 6. 审查结论

阶段的主干设计、权限隔离和真实协议验收成立，但 **P1 协议错误边界必须修复后才能提交**；P2 请求超时边界应在同一轮修复中补齐。当前不宣称第五周第一阶段审查通过。

## 7. 修复与复审记录（2026-12-14）

### P1 已修复

- `getIssueFailure` 不再返回 `(nil, nil)`：
  - 父 Context 已取消 → 返回 `context.Canceled`；
  - 父 Context 已超时 → 返回 `REQUEST_TIMEOUT` 工具错误；
  - 底层错误包装 `context.Canceled` 但父 Context 仍有效 → 返回 `context.Canceled`；
  - nil Context 先归一为 `context.Background()`，避免 panic。
- 新增 `TestGetIssueAdapterInnerCancelReturnsError`，用真实 Issue Reader 返回 `context.Canceled` 复现并断言非空错误。

### P2 已修复

- `withTimeout` 在设置 Context deadline 的同时，通过 `http.ResponseController` 设置连接读写 deadline，覆盖慢速 body 与慢速响应。
- 新增 `TestTimeoutMiddlewareSetsSocketAndContextDeadlines`，断言前进请求同时获得 Context 和 socket deadline。
- 固定端口真实进程重新验收通过；30 秒 deadline 不影响正常 SDK 客户端。

### P3 已修复

- `.env.example` 已删除“尚未接入”的过时状态，改为独立 `cmd/mcp-server` 配置说明。
- `.idea/go.imports.xml` 已加入 `.idea/.gitignore`，不会再作为待提交文件出现。
- 删除未使用的 `codeRequestCanceled` 常量。

### 复审验证

| 检查 | 结果 |
| --- | --- |
| `go test ./...`（无数据库） | 通过。 |
| `go test -race ./...`（无数据库） | 通过。 |
| `go test ./...`（隔离 PostgreSQL） | 通过。 |
| `go vet ./...` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 干净。 |
| 固定端口真实进程 + 真实 SDK 客户端（修复后） | 通过。 |

复审结论：**原 P1/P2/P3 均已修复，未发现新的阻塞问题；等待 Owner 确认提交。** 第五周整体仍未闭环。

## 8. 独立总体审查（2026-12-14）

### 8.1 范围与当前阶段

- 基线为当前 `HEAD b843835`，检查实际工作区修改和未跟踪源码，不采用此前 `3b02f04` 的宽泛基线。
- 当前为第五周第一阶段；本周剩余第二至第五阶段，均不能计为当前成果。
- 本阶段改动：`cmd/mcp-server/main.go`、`internal/mcpserver/` 的生产与测试文件、`internal/auth/config.go`、`internal/auth/mcp_token{,_test}.go`、`internal/config/config.go`、`internal/config/mcp{,_test}.go`、`go.mod`、`go.sum`、`.env.example`、README 和阶段文档。
- `.idea/.gitignore` 以及第二至第五阶段方案同时存在于工作区，但不属于本次 MCP 生产能力验收。
- 行为增量为独立 MCP HTTP 入口、专用 JWT 与 `get_issue` 适配；没有修改 Agent 调用链、业务数据表或公开 Token 签发入口。
- 本次没有修改生产代码、正式测试或计划，没有提交；临时探针通过 Go overlay 运行，不写入仓库源码。

### 8.2 必须修改的问题

#### P1：协议解码错误绕过业务脱敏并回显工具参数

位置：`internal/mcpserver/handler.go:52`、`internal/mcpserver/handler.go:67`。

Handler 将认证后的请求直接交给 SDK。`getIssueFailure` 只处理已经进入工具适配器的错误，覆盖不到 SDK 在解析 MCP 参数阶段产生的协议错误。所固定 SDK 的 `mcp/shared.go` 参数解码包装会携带原始参数，当前没有对该输出做安全转换。

本次临时 HTTP 审查断言失败：协议错误响应中出现了合成的工具参数标记。该结果证明当前违反“错误响应不得泄露工具参数”的约定；不表示发现了跨用户数据库数据泄露。禁用 SDK Logger 只能避免 SDK 日志，并不能消除响应回显。

建议：在 MCP 边界对协议错误做有界、结构化的安全转换，保留必要的 JSON-RPC 错误码和请求关联信息，只返回固定安全文案；覆盖协议解析、参数类型和协议头校验等适配器之外的失败路径。补正式的响应与日志脱敏断言，不只测试业务错误。

#### P2：HTTP 请求取消和期限没有完整传递到工具执行

位置：`internal/mcpserver/handler.go:54`、`internal/mcpserver/handler.go:67`。

`withTimeout` 给 HTTP Context 和 socket 设置期限，但未配置 SDK 的 `PropagateRequestCancellation`。SDK 默认隔离连接根 Context 的取消及 Deadline；工具内部因此不能依赖外层 30 秒预算，客户端放弃请求后也可能继续查询。

本次使用有界、可释放的工具身份复查 Fake 验证正常调用：`2025-11-25` 和 `2026-07-28` 两个版本中，取消 HTTP Context 后，已进入工具复查的 Context 均未随之取消。现有 `TestTimeoutMiddlewareSetsSocketAndContextDeadlines` 只检查直接下游 Handler，不经过 SDK，不能证明工具链收到取消。

此外超时中间件位于认证之后，入口身份查询不计入这个 30 秒预算；错误提前返回的路径也没有进入此中间件。此前“请求超时边界已完整修复”的结论过强。

建议：统一入口预算覆盖认证与协议处理；对新协议开启 SDK 支持的取消传播，并为仍接受的旧协议明确实现同一取消/期限契约，不能只设置新协议选项就宣称所有路径修复。补经过 SDK 的取消及超时测试，验证工具依赖停止，而非只验证 HTTP Writer 被设置 deadline。审查连接级期限是否覆盖认证失败路径。

#### P2：阶段关键授权链路与启动入口缺少正式可重复验收

位置：`internal/mcpserver/handler_test.go:27`、`internal/mcpserver/testhelpers_test.go:67`、`internal/mcpserver/testhelpers_test.go:83`、`cmd/mcp-server/main.go:37`。

当前 SDK 协议流测试的 Executor 使用固定返回 `user/team` 的 Rechecker，Issue Store 忽略收到的团队和编号，批准 Fake 也不检查三元组。因此该测试即使没有把认证身份传到工具执行器，或传错团队，也可能保持绿色；未覆盖方案要求的 MCP 入口跨团队、身份变更后复查链路。

`cmd/mcp-server` 没有测试文件，仓库也未找到可重跑的 MCP 独立进程验收脚本。方案明确列出启动入口测试，文档中的手工成功记录不能替代阶段应交付的测试。既有 `cmd/server` 的进程测试针对原 API，不是 MCP 子进程。

建议：保留小单测，同时补一条使用真实 IdentityService 和严格检查身份参数的 Fake/隔离数据库的 MCP 流程；覆盖角色或成员变化、跨团队查询、批准匹配及关键失败。补条件执行的独立 MCP 进程验收，验证配置/数据库失败不监听、正常发现与查询、SIGTERM 清理，未配置测试数据库时明确 Skip。

### 8.3 本次实际验证

所有 Go 命令使用 `env -u GOROOT GOTOOLCHAIN=local /Users/mengxiangzhi/sdk/go1.25.1/bin/go`。

| 验证 | 本次结果 |
| --- | --- |
| 沙箱内首次 `test -mod=readonly ./... -count=1` | 失败：本机 socket 监听被禁止；Git 夹具输出还受到系统临时目录警告干扰。未计通过，授权重跑后通过。 |
| 授权运行全量普通测试，无 `DATABASE_TEST_URL` | 通过；条件数据库/真实模型用例的 Skip 不计验收通过。 |
| 授权运行全量 `-race`，无 `DATABASE_TEST_URL` | 通过；没有宣称执行数据库 race 验收。 |
| `internal/auth ./internal/config ./internal/mcpserver` 专项测试 | 通过。 |
| `internal/mcpserver -race` | 通过。 |
| `internal/mcpserver -count=20` | 20 轮通过。 |
| `vet -mod=readonly ./...`、`build -mod=readonly ./...` | 通过。 |
| Go SDK `gofmt -l cmd internal`、`git diff --check` | 无输出。 |
| 真实 PostgreSQL 隔离 schema 的全量普通测试 | 通过；专用 `agent_v2_test`，PostgreSQL 17.12、pgvector 0.8.7。未启用真实模型开关。 |
| 临时真实 MCP 子进程验收 | 通过：专用测试库随机隔离 schema、临时回环端口、真实 SDK 连接与工具发现、已批准合成 Issue 查询、SIGTERM 退出。子进程退出及 schema 清理均完成。 |
| 协议错误脱敏审查断言 | 失败，确认 P1；现有测试没有覆盖该边界。 |
| 两个协议版本的 HTTP 取消传播断言 | 均失败，确认 P2。 |

探针自身问题单独记录：新协议取消探针前两次缺少必需标准头、能力元数据，均在协议入口被拒绝，没有执行工具，不能用作取消行为证据。补齐正常协议请求后，确认工具已进入，再取消 HTTP Context，两个版本均未传播取消。没有把前两次探针配置错误归因于产品。

真实进程探针只证明启动、成功调用及正常退出，不证明完整的角色变更/跨团队验收已完成，也不能替代正式回归文件。

### 8.4 八维度审查

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `gofmt -l cmd internal` 无输出；新增配置、Token、HTTP 适配、启动入口职责清楚，关键生产流程有中文注释。 | 保持结构；修复时同步注释与验证状态。 |
| 逻辑正确性 | 有问题 | `handler.go:54`；两个版本取消传播断言失败。专用 JWT 生命周期、Issuer/Audience、API/MCP 互拒已有测试通过。 | 修复请求生命周期契约，补 SDK 贯通断言。 |
| 异常处理 | 有问题 | `handler.go:52`；协议解码失败发生在 `getIssueFailure` 之前，响应回显合成工具参数。此前内部取消返回空错误问题已修复。 | 对协议层失败统一安全转换，保留分类。 |
| 性能问题 | 有问题 | `handler.go:67`；请求取消未结束工具工作，外层预算也不覆盖入口认证；未发现新的 N+1 或无界业务结果分配。 | 贯通取消与期限，避免客户端已离开后继续占用查询资源。 |
| 并发安全 | 通过 | 全量无数据库 race、MCP 专项 race、MCP 连续 20 轮通过；TokenManager 构造后只读。 | 保持无跨请求身份缓存；新增生命周期测试继续运行 race。 |
| 安全性 | 有问题 | P1 参数回显；已通过专用 Token 互拒、禁用身份、Viewer 和未批准内容等现有断言。 | 补协议层脱敏；同时补真实身份传递与团队隔离回归。 |
| 可维护性 | 通过 | `get_issue.go:61` 复用既有 Executor，`main.go:68` 复用 IdentityService 和 Reader；无新增业务表或通用框架。 | 修复留在 MCP 边界，不复制业务查询或扩大阶段范围。 |
| 可测试性 | 有问题 | `testhelpers_test.go:67/83/95` 忽略身份、查询或批准参数；`cmd/mcp-server` 显示 `[no test files]`；审查探针发现现有断言遗漏。 | 补正式授权贯通、协议错误、取消和独立进程测试；不能仅依靠手工验收记录。 |

### 8.5 结论与限制

- **第一阶段暂不通过**：先修复上述问题，再执行针对性复审。
- 未改生产代码与正式测试；未提交、未推进第二阶段。
- 真实数据库验证仅覆盖本机 PostgreSQL 17.12 / pgvector 0.8.7；没有真实模型调用，没有迁移开发库。
- 临时探针不属于已交付测试。正式测试补齐前，不把本次探针结果描述成仓库已有回归保障。
- 后续第二至第五阶段仍待实施前复核；本次不调整这些方案。

## 9. 授权修复与自检（2026-12-14）

### 9.1 范围与行为

当前仍为第五周第一阶段，剩余第二至第五阶段未实施。本次只修复第 8 节三项发现，没有新增业务表、依赖或 Agent 接线。

| 改动文件 | 修复内容 |
| --- | --- |
| `internal/mcpserver/response.go` | 新增 512 KiB 有界响应缓冲，结构化清理协议错误 message/data；成功结果保持不变，超限安全失败。 |
| `internal/mcpserver/handler.go` | 预算移至认证前；SDK 新协议取消选项与接收中间件共同传播 HTTP 取消、Deadline，兼容旧协议。 |
| `internal/mcpserver/get_issue.go`、`get_issue_test.go` | nil 请求/Params 明确拒绝，补直接回归。 |
| `internal/mcpserver/response_test.go` | SDK 参数类型、初始化、未知工具、协议头、Host、JSON 错误及日志脱敏；缓冲上限、成功结果和版本协商。 |
| `internal/mcpserver/lifetime_test.go` | 两个协议版本经过 SDK 的取消/超时；认证共享预算；认证与未认证慢 body 的 socket 期限。 |
| `internal/mcpserver/authorization_test.go` | 真实 IdentityService + 严格 Fake，检查身份复查、团队和批准三元组；覆盖角色变更、移除、禁用和查询故障。 |
| `cmd/mcp-server/main_integration_test.go` | 正式独立子进程、真实 SDK、隔离 PostgreSQL 的启动失败、发现、查询、动态权限和 SIGTERM 验收。 |
| README、本阶段计划与本报告 | 同步真实能力、重跑命令和待复审状态。 |

未动工作区原有 IDE 修改及第二至第五阶段方案，未提交。

### 9.2 实际验证

Go 命令前缀为 `env -u GOROOT GOTOOLCHAIN=local /Users/mengxiangzhi/sdk/go1.25.1/bin/go`，所有测试使用 `-mod=readonly -count=1`（重复测试除外）。

| 验证 | 结果 |
| --- | --- |
| `test ./internal/mcpserver ./cmd/mcp-server -timeout=90s`，无数据库 | 通过；生命周期与迁移数据库用例 Skip，不计通过。 |
| `test ./... -timeout=240s`，设置专用 `DATABASE_TEST_URL` | 通过；本机 PostgreSQL 17.12 / pgvector 0.8.7，随机隔离 schema。未开启真实模型测试。 |
| `test -race ./... -timeout=240s`，移除 `DATABASE_TEST_URL` | 通过；条件数据库与真实模型测试 Skip，不计外部验收通过。 |
| `test -race ./cmd/mcp-server ./internal/mcpserver -v -timeout=90s`，设置测试库 | 通过；日志明确显示启动失败、生命周期、迁移失败三个进程测试 PASS。 |
| `test ./internal/mcpserver -count=20 -timeout=120s` | 连续 20 轮通过。 |
| `vet -mod=readonly ./...`、`build -mod=readonly ./...` | 通过。 |
| `gofmt -l cmd internal`、`git diff --check` | 无输出。 |
| 测试库只读清理核对 | `test_git_%` schema 数量为 0；子进程均 Wait/回收。 |

实际过程中的失败也记录：新增测试最初存在未使用导入和缺失括号；协议用例最初缺新版元数据，且错误码预期与固定 SDK 不符，未到达目标分支；首次数据库命令缺引号，被 zsh 通配符处理拒绝。这些均为测试/命令构造问题，已修正并重新执行，未将失败轮次计为通过。此前沙箱缓存写入失败经授权重跑通过。

### 9.3 八维度修复自检

以下是实现者自检，不替代独立复审。

| 维度 | 结论 | 证据 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `response.go:18`、`handler.go:85` 中文关键流程注释；gofmt、vet 通过。 | 保留现有边界，等待复审核对。 |
| 逻辑正确性 | 通过 | `handler.go:86`、`lifetime_test.go:29`：两个协议版本主动取消与超时均到达 Reader。 | 保留经过 SDK 的回归，升级 SDK 时重跑。 |
| 异常处理 | 通过 | `response.go:45/111`、`response_test.go:19`：协议错误码/ID 保留，原始诊断删除，超限拒绝；空请求回归通过。 | 不透传新的协议 error data。 |
| 性能问题 | 通过 | `response.go:34` 限制响应积累；`handler.go:114` 入口预算覆盖认证；20 轮测试通过。 | 当前未做容量压测，不外推吞吐量。 |
| 并发安全 | 通过 | 全量无数据库 race、带数据库 MCP race；生命周期回调停止并取消派生 Context，子进程退出后读取日志。 | 维持无跨请求身份缓存。 |
| 安全性 | 通过 | `response_test.go:19`、`authorization_test.go:75`、`main_integration_test.go:160`：脱敏、严格身份传递、跨团队正文隔离与批准失效通过。 | 仍限本机可信部署，不视为公网安全验收。 |
| 可维护性 | 通过 | `response.go:89` 只转换 SDK 响应；`get_issue.go:56` 继续复用 Executor，未复制查询或权限系统。 | 未来变更传输模式时重新设计缓冲边界。 |
| 可测试性 | 通过 | 新增协议、生命周期、严格授权和独立进程测试；进程失败、SIGTERM 和清理均有断言。 | 数据库用例必须显式设置测试库，Skip 不计通过。 |

### 9.4 结论与限制

- 第 8 节三项问题已实施修复，相关正式回归和自检通过，等待独立复审；本次没有新增必须修复项。
- 数据库只验证本机版本；未运行全量数据库 race，仅运行带数据库 MCP 专项 race。未调用真实模型，未触碰开发库。
- 响应转换只支持本阶段无状态 JSON 模式，不支持 SSE/Flush；工具输出上限仍为 64 KiB。
- 取消测试通过真实 SDK 把 HTTP Context 取消传至工具，另有真实 TCP 慢 body 测试；未宣称完成网络故障注入或容量压测。
- 未提交、未推进下一阶段；后续 Agent 接入、生产签发、恢复仍属于第二至第五阶段。
