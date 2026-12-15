# 第五周第四阶段代码审查：MCP 故障与有限恢复

- 审查日期：2026-12-15
- 审查范围：`81ff636..工作区` 的第四阶段改动
- 审查方式：实际 diff、确定性回环故障测试、真实 MCP 子进程同址重启、全量串行普通/race（带/不带隔离 PostgreSQL）、vet、build、gofmt、`git diff --check`
- 初审：**未通过**。原自检未覆盖清理与主错误组合，独立探针 16 项中 7 项失败；四项发现见下表。
- 复审：**通过**。四项发现已关闭，未发现新的必须修改项，等待 Owner 确认。
- 复审范围：第五周第四阶段；剩余为第五阶段整周验收，未实施。未提交，未调用真实对话模型或真实 Ollama。

## 初审发现及复验

| 优先级 | 原问题 | 整改和复验 |
| --- | --- | --- |
| P1 | `tools/list` 明确拒绝后，DELETE 断连错误触发重建，甚至执行工具。 | `internal/mcpclient/client.go:273` 在清理前固定原因；`transport.go:169` 隔离 SDK 自行清理。旧协议 404、JSON-RPC 拒绝加 DELETE 断连均只列目录一次，工具调用为零。 |
| P2 | 明确协议拒绝、非法响应误报结果未知。 | `client.go:434` 依据安全分类区分。独立探针中 `-32602`、带协议错误的 404 返回 `ErrRemoteCall`，完整但非法的 JSON 返回 `ErrInvalidRemoteResult`，断连返回 `ErrCallOutcomeUnknown`，均只发送一次。 |
| P2 | 清理期间凭证到期仍交付目录错误。 | `client.go:227`、`:241`、`:280` 复查期限。`legacy-no-tools-expire`、`legacy-close-expire` 分别验证准备失败和执行成功后清理超期均不交付原结果。 |
| P2 | 第 10 步缺关键回环和双进程验收。 | 补齐协议矩阵、真实拨号、虚拟时钟、身份变化、执行后丢响应、直连同址重启和在途中断。两分支合跑与分别单跑均通过。 |

## 1. 交付范围

| 模块 | 改动 |
| --- | --- |
| `internal/mcpclient/transport.go` | 脱敏前区分有限可重建传输故障；终止状态优先；保留首个终止原因；重命名出站解码函数 |
| `internal/mcpclient/client.go` | 准备/执行拆分、协商版本与 `tools` 能力检查、唯一准备循环、100ms 可取消等待、`call_sent` 结果未知分类、关闭错误优先级 |
| `internal/mcpclient/transport_test.go` | 传输故障分类测试 |
| `internal/mcpclient/recovery_test.go`、`recovery_wire_test.go` | 身份和业务计数、并发、三个入口、四工具、协议/清理故障矩阵、等待和实际拨号 |
| `cmd/mcp-server/main_integration_test.go` | 同址 MCP Server 重启后新 Session 发现 |
| `cmd/server/issue_integration_test.go`、`mcp_recovery_integration_test.go` | 复用同址子进程、认证发现、API 保持运行、文档和 Issue Run、快照读取、受控终止 |
| `README.md`、阶段记录 | 有限恢复范围、触发条件和不重放边界 |

未改 Agent 工具路由、HTTP 映射、Run 契约、数据库结构、依赖和服务启动逻辑。工作区的 `.idea/.gitignore` 和第五阶段方案不计入本阶段。

## 2. 八维度审查

### 2.1 代码规范：通过

- `gofmt -l cmd internal` 无输出；`git diff --check` 干净。
- 恢复逻辑集中在 `internal/mcpclient/client.go:257`、`:303`，没有分散到 Agent/HTTP/SDK。保留当前分工。
- `decodeOutgoingRPC` 命名与“解析出站 JSON-RPC 请求”的行为一致。
- 注释覆盖恢复条件、预算、终止状态、关闭错误优先级和结果未知语义。

### 2.2 逻辑正确性：通过

- `client.go:231` 的 `CallTool` 在循环外；只对准备阶段可识别的传输故障重建。保留出站计数断言。
- 首次明确传输中断且父 Context 有效、剩余预算超过 100ms 时最多重建一次。
- 两次准备共用原 MCP Token 和同一 `opCtx`，没有重新委派或刷新凭证。
- 第二次成功后可执行一次工具；第二次失败返回第二次具体错误。
- `tools` 能力缺失/版本不受支持时零目录、零调用。
- 普通 404、401/403、429、5xx、协议/目录/Schema 错误不重建。
- 结果未知、明确业务拒绝和非法结果分别分类；`CallTool` 最多一次。

### 2.3 异常处理：通过

- `client.go:191`、`:288` 的取消与期限优先于交付；等待监听 `ctx.Done()`。保留清理失败与到期组合回归。
- 准备失败逐个释放 Session/Transport；不累积 defer 或跨尝试连接池。
- 终止 HTTP 状态优先于后续读错误，401/429/5xx 不会因正文中断变成可重建。
- 已完整校验的业务结果仅在关闭失败时保留，不暴露 SDK 原始错误；主错误仍优先。
- 错误和日志不含 Token、Session ID、参数、正文或原始诊断。

### 2.4 性能问题：通过

- `client.go:251` 的上限为两次准备、一次 `CallTool`；`TestMCPRecoveryDialRefused` 实测两次拒绝。保留限额，不引入后台恢复。
- 100ms 等待可取消，不忙等。
- 每次准备独立 Transport/Session，不缓存目录或权限结论。

### 2.5 并发安全：通过

- 每次操作/尝试独占 Transport 和 SDK Session。
- `transport.go:246` 的发送保护按尝试加锁，重建计数为局部变量。`TestMCPConcurrentRecovery` 两用户、两团队隔离，单独连续三轮 race 通过。保留并发回归。

### 2.6 安全性：通过

- `transport.go:72`、`:154` 仅固定回环地址，拒绝代理、重定向、压缩、参数头映射，移除两类幂等键。保留固定出站限制。
- `recovery_test.go:114` 同一操作复查委派一次、Bearer 不变。移除成员后零列目录、零查询；降级后工具到达一次、业务查询零次。
- 目录、能力、Schema 每次重新校验，不沿用第一次结论。
- 不因恢复绕过认证、租户、角色、外发批准或结果校验。
- 失败不回退本地 Reader，不自动重跑 Run。

### 2.7 可维护性：通过

- `client.go:209`、`:257` 统一资源释放和重建判断，避免失败分支遗漏检查。保留单一恢复入口。
- 恢复逻辑只改 `internal/mcpclient`，没有扩散到 Agent/HTTP/Run/Store。
- README 明确“准备阶段重建”和“在途不重放”的边界。

### 2.8 可测试性：通过

- `recovery_wire_test.go:24`、`:50`、`:80` 用虚拟时间验证 100ms 等待、预算不足和取消；用 `httptrace` 统计真实拒绝；26 个协议用例断言方法序列、结果和错误。
- `recovery_test.go:114`、`:185` 分开验证请求到达与业务完成后断连。`:216`、`:261`、`:309` 验证四工具、旧协议文档和并发。保留独立子用例和精确计数。
- `cmd/server/mcp_recovery_integration_test.go:57` 的子用例各用隔离 schema；`:252` 仅接受预定的 SIGKILL，检查子进程退出状态和 race 诊断。

## 3. 实际验证

- 环境：Go 1.25.1 darwin/arm64，SDK v1.9.1，`81ff636` 加本阶段工作区改动。临时 PostgreSQL 17.12、public.vector 0.8.7；不使用开发库。测试命令见[阶段方案第 11 节](../plan/week5-stage4-mcp-recovery.md#11-验证命令与记录)。
- 原独立 overlay 回环探针：整改前 9/16，整改后 16/16 通过。`TestMCPRecoveryWire`、`TestMCPWireContract/refresh`、三个入口、身份复查超时及 Agent Debug 专项 race 通过。
- `TestMCPProcessRestartAtSameAddress`、`TestMCPResearchDebugFlow`、`TestMCPRecoveryDebugFlow` 带库 race 通过。`restart` 和 `interrupt` 分支分别单跑也通过。真实 Git 项目只读测试单独通过，未将结果发给模型。
- `restart` 保留原 API，直连 MCP。停服后新文档及 Issue Run 首次返回 502，重启后新键成功。`interrupt` 通过计数代理，在检索进入 Embedding 后中断 MCP，发现、目录、工具各一次，无回答或成功工具快照。停服与重启后 GET、同键重放均返回原终态，代理计数、对话和 Embedding 零增量。代理 502 不作为拨号拒绝证据。
- 不带库：普通和 race 全量 `-p 1` 通过，默认并行 race 也通过；数据库用例在这些运行中跳过。`go vet`、`go build`、`go mod verify`、`gofmt -l cmd internal`、`git diff --check` 通过。
- 带库：`PGVECTOR_TEST=1`，普通全量 `-p 1` 重跑通过，race 全量 `-p 1` 各测试包均通过。两个独立测试库清理后均无残留测试 schema；已停止并移除临时实例。
- 失败记录：初审并行 race 的 `TestMCPProcessStartupFailures/missing-secret` 超时，独立三次及本轮并行、串行均通过，原因未定位。复审首次带库普通全量启动后继续添加测试导入，`internal/mcpclient` 编译报 `bytes`、`io` 导入路径为空；该轮不计通过。首次批处理继续运行 race 后仍保留普通测试失败的退出码 1，普通全量在固定源码后单独重跑退出码为 0。环境首次限制回环绑定、共享内存或编译缓存的命令经授权重跑。

## 4. 已知限制

- 真实回环 SDK/HTTP 和双进程测试使用合成资料、Fake 对话及 Embedding；真实对话模型、真实 Ollama 和人工质量评分未执行。未验证其他 PostgreSQL 版本、网络分区或多实例。
- 覆盖默认 `2026-07-28` 和受控 `2025-11-25` 文档/Issue 兼容。旧会话可解析的 404 由 SDK 优先返回协议错误，不可解析的响应由 Transport 拦截；没有宣称验证有状态 `ErrSessionMissing` 恢复。
- 未提交，未迁移开发库。

## 5. 结论

初审发现的三个逻辑问题已通过原探针复验，缺失的关键测试已补齐。第五周整体闭环仍以第五阶段和 Owner 确认为准。
