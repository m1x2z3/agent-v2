# 第五周第二阶段代码审查：Agent 接入 MCP

**当前状态：独立审查未通过，已整改并完成回归，待复审。** 下方第 1～5 节是实施方原自检记录，不是当前验收结论。独立审查复现的问题和最新处置见第 6 节。

- 审查日期：2026-12-14
- 审查范围：`4f3663b..工作区` 的第二阶段改动
- 审查方式：实际 diff、全量普通/race（带/不带隔离 PostgreSQL）、真实 API + MCP 双进程、SDK/HTTP、vet、build、gofmt、`git diff --check`
- 原自检结论（已被独立审查推翻）：未发现阻塞提交的问题。

## 1. 改动范围

| 模块 | 改动 |
| --- | --- |
| `internal/auth/token.go`、`identity.go`、`mcp_token.go` | Token 到期时间传递；按绝对上限签发 MCP Token |
| `internal/auth/mcp_delegation.go` | 从可信 Context 复查身份、角色和期限，签发专用凭证 |
| `internal/config/mcp.go`、`config.go` | `LoadMCPClient`、`MCP_CALL_TIMEOUT`、客户端端口限制 |
| `internal/mcpclient/transport.go` | 固定目标、专用 Bearer、代理/重定向/压缩/大小/终止边界 |
| `internal/mcpclient/client.go` | 按次 SDK 会话、共享预算、目录校验、单次 `tools/call`、结果转换 |
| `internal/tool/issue.go`、`executor.go` | 参数/输出契约复用，静态定义共享 |
| `internal/agent/mcp_tools.go`、`chain.go` | 静态分发和 `NewWithMCP()` |
| `cmd/server/main.go` | MCP 配置启动校验、生产 Agent 装配、移除本地 Issue Reader |
| `internal/httpapi/agent.go` | MCP 错误到 HTTP/Run 的分类 |
| `internal/mcpserver/get_issue.go` | `IDENTITY_CHECK_FAILED` |
| 测试/文档 | MCP 单测、双进程 Issue 生命周期、README、`.env.example`、阶段方案 |

## 2. 八维度审查

### 2.1 代码规范：通过

- `gofmt -l cmd internal` 无输出；`git diff --check` 干净。
- 新包职责清晰：`auth` 负责身份/凭证，`mcpclient` 负责出站协议，`agent` 负责静态路由，`httpapi` 负责错误映射。
- 中文注释覆盖锁顺序之外的关键流程：期限收紧、目标校验、终止状态、单次调用限制、错误脱敏。
- 未删除或放宽旧测试；`New()` 和 `NewWithMCP()` 共用链编译逻辑。

### 2.2 逻辑正确性：通过

- API Token 验签保留 `exp`；`Recheck()` 不续期，身份上下文传递到期时间。
- MCP Token 的 `exp = min(now+5m, 原登录 exp)`；缺失、过期、不足 1 秒均拒绝。
- 生产自动链只把 `get_issue` 路由到 MCP；其他工具本地；文档链仍本地。
- API 本地 Executor 不再装配 Issue Reader；构造分发器时拒绝本地 `get_issue` 残留。
- MCP 目录要求唯一 `get_issue`，无分页，`tools/call` 只允许一次。
- 成功结果经过 JSON、字段、编号、内容哈希校验；错误按稳定 code 映射。
- 已有 Run 的 GET/重放只读快照，不触发 MCP。

### 2.3 异常处理：通过

- MCP 局部取消不再伪装成客户端取消；父 Context 取消/超时仍优先。
- 401/403、远端 500 `INTERNAL_ERROR`、委派/签名配置故障、参数/协议错误分别映射。
- 错误文本不包含 Token、DSN、参数、Issue 正文或 SDK 原始诊断。
- Transport 首次失败后记录终止状态，阻止发现失败后继续 `initialize` 或重试。
- 工具 `isError` 只接受单段已知错误 JSON；不转发远端 message。

### 2.4 性能问题：通过

- 每次工具调用一次 Connect/ListTools/CallTool，符合第二阶段方案；没有预探测。
- 目录最多 32 项，拒绝分页；结果和参数都有界。
- 每次调用结束关闭 SDK session 和 Transport 空闲连接；共享总预算，不在子请求重置。
- 未引入无界缓存、后台任务或连接池。

### 2.5 并发安全：通过

- 每次调用独立 Transport/SDK session，不共享授权状态。
- 单次调用内部通过 middleware 限制 `tools/call` 只发送一次。
- 到期时间、角色和 Token 不缓存；现有 Agent/HTTP 并发模型未改变。
- 全量 `-race`（带/不带数据库）通过。

### 2.6 安全性：通过

- API JWT 与 MCP JWT 使用独立密钥、Issuer、Audience；测试覆盖互拒。
- MCP Transport 固定 loopback 数字目标，拒绝代理、重定向、Cookie 和入站敏感头。
- 用户/团队只来自两端可信身份；模型不能提供身份或目标 URL。
- 未批准内容不进入结果、Run 快照、HTTP 或日志。
- 错误分类不泄露其他团队是否存在或未批准正文。
- 审查未发现越权、注入或敏感信息泄露路径。

### 2.7 可维护性：通过

- `GetIssueDefinition`、参数解析和输出校验集中复用，未复制 Store/Issue 查询。
- MCP 错误转换集中在 `mcpclient`；HTTP 层只做稳定映射。
- 旧 `buildAgent` 仍保留给既有组件测试，生产 `run()` 使用 `buildAgentWithMCP`；该测试辅助路径不对外暴露，但第 12 步后应随测试夹具继续收敛。
- `CloseIdleConnections` 未被无意义保留在 Client 外部；每次调用自行释放。

### 2.8 可测试性：通过

- 新增 `mcp_delegation_test.go`、`mcpclient/transport_test.go`、`mcpclient/client_test.go`。
- 适配 `TokenIdentity`/`CurrentIdentity` 到期字段，auth 测试恢复。
- 新增/适配真实 API + MCP 双进程 Issue 生命周期，覆盖角色、批准、失败 Run、重放、跨团队和重启。
- 全量普通/race、带/不带数据库均通过；真实 MCP 进程使用临时回环端口和隔离 schema。
- 未调用真实对话模型；不把 Fake 模型结果当作真实质量。

## 3. 实际验证

```text
go test ./...                       无数据库        → 通过
go test -race ./...                 无数据库        → 通过
go test ./...                       隔离 PostgreSQL → 通过
go test -race ./...                 隔离 PostgreSQL → 通过
go vet ./...                                        → 通过
go build ./...                                      → 通过
gofmt -l cmd internal / git diff --check            → 干净
TestIntegrationIssueLifecycle（API + MCP 双进程）   → 通过
```

环境：本机 PostgreSQL `17.12`、隔离 schema、Go `1.25.1`；对话模型为确定性 Fake；未调用真实模型，未迁移开发库。

## 4. 已知限制

- 未调用真实对话模型；不验证真实 Agent 回答质量。
- MCP 会话每次重建，尚未做会话复用、断线重连和在途恢复；属于第四阶段。
- 未验证多实例、数据库重启、网络分区或其他 PostgreSQL 版本。
- 旧 `buildAgent` 仅保留给测试；生产入口不装配本地 Issue Reader，但测试辅助路径仍是后续收敛项。
- 开发库未迁移、未创建真实账号；未提交、未推送。

## 5. 原自检结论（已失效）

第二阶段 12/12 步实现与验证完成，八维度审查未发现阻塞问题。等待 Owner 确认提交；第五周整体闭环仍以后续阶段和 Owner 确认为准。

## 6. 独立审查与整改（2026-12-14）

原全量测试通过，但独立回环探针复现以下问题。对应代码和测试已调整，未将整改自检计作复审通过。

| 级别 | 独立审查发现 | 整改验证入口 |
| --- | --- | --- |
| P1 | 不兼容目录仍执行，参数进入请求头，头不匹配后再次列目录 | `TestMCPWireContract`：按实际请求序列断言拒绝与不刷新 |
| P1 | 非法或分块超限发现响应触发降级，未知 401 被当成凭证失效 | `TestMCPWireContract`、`TestReadResponseLimitsAndClosure` |
| P2 | 身份查询未纳入总预算，在途凭证到期误归为局部超时 | `TestMCPBudgetStartsBeforeDelegation`、`TestDelegationExpiryDuringRecheck`、`TestMCPCredentialAndBudgetClassification` |
| P2 | `found` 缺失或 null 被解释为正常未命中 | `TestValidateIssueToolOutput` |
| P2 | 委派对象 JSON 和 Transport 格式化输出含凭证 | `TestDelegateGetIssueUsesTrustedExpiryAndRole`、`TestTransportInjectsTokenAndRejectsTarget` |
| P2 | 生产与测试装配分离，缺少并发、调试、停服和批准边界验收，文档状态矛盾 | `TestConcurrentMCPDelegations`、`TestMCPAgentDebugFlow`、`TestIntegrationIssueLifecycle`、`TestIntegrationQueryAfterRestart` |

实际执行范围、夹具调整及外部依赖边界见[阶段整改记录](../plan/week5-stage2-agent-mcp-integration.md#独立审查整改记录2026-12-14)。本次未提交，后续阶段未开始。
