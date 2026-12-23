# agent-v2

面向研发团队的多租户协作 Agent，采用 Go + Eino 构建。

## 当前状态

第六周第五阶段 [Issue 创建结果核对](#核对-issue-创建结果)已通过[阶段复审](z_docs/code_review/week6-stage5-write-reliability.md#独立复审)，整周验收尚未开始。当前异步 API 已接通提交、查询、取消、Worker profile 校验和既有审批衔接；投递恢复与多 Worker 接管仍留给后续阶段。升级前请先阅读 [0013 升级顺序](#0013-升级顺序)、[0014 异步 Run 升级边界](#0014-异步-run-升级边界)、[0015 异步投递事实边界](#0015-异步投递事实边界)和 [0017 异步 API 取消边界](#0017-异步-api-取消边界)。

**第四周第六阶段“团队成员管理授权”8/8 步及复审整改已完成，修复回归通过。** 普通团队 Admin 可通过 `GET/POST /team/members`、`POST /team/members/set-role`、`POST /team/members/remove` 管理当前团队成员；只能添加已有启用账号，不能自降级或自移除，也不能读取其他成员私有会话/Run。写接口拒绝查询参数，团队与操作者只来自认证身份；生产处理器缺少成员 Store 时构造失败。所有业务 CLI 都不自动迁移。可信 Owner 的本机 `auth-admin` 命令保留维护与恢复权限。

第六阶段当前验证：总体审查发现的写接口查询串未拒绝、并发测试随机失败、关键测试缺口和文档状态矛盾已整改。原并发用例连续 50 次、新增契约/锁用例连续 10 轮通过；带/不带隔离 PostgreSQL 的全量普通与 race、vet、构建及格式检查通过。真实进程验收使用 PostgreSQL 17.12 和 Fake 模型，覆盖重启持久化、权限变化及私有资源隔离。开发库未迁移，未创建真实账号，未调用真实模型；第四周整体验收仍待 Owner 确认。

第五周第一阶段 `4f3663b`、第二阶段 `709608a`、第三阶段 `2c2b029` 及修复 `81ff636`、第四阶段 `6da3669` 已提交。独立 MCP Server 暴露文档、Issue、Git 提交和错误日志四个只读工具；Agent 通过 MCP 检索文档、查询 Issue，时间、Git 和日志仍在本地执行。第四阶段增加准备阶段一次有限重建，进入 `tools/call` 后不重放。第五阶段见[整周验收状态](#整周验收状态)。另见[第四阶段审查](z_docs/code_review/week5-stage4-mcp-recovery.md)、[第三阶段审查记录](z_docs/code_review/week5-stage3-research-tools.md)和[独立 MCP Server 与 Agent 接入](#独立-mcp-server-与-agent-接入)。

本机导入、检索和 smoke CLI 从进程环境读取 `AGENT_ACCESS_TOKEN`，验签并检查当前团队及角色，仍只面向可信本机操作者。原七项业务进程验收已恢复条件执行：普通进程用例需要 `DATABASE_TEST_URL`，真实模型用例还需对应显式开关；未启用的 Skip 不计通过。

日志完整流程可在 IDE 中 Debug `cmd/server/error_logs_integration_test.go` 的 `TestErrorLogsAgentDebugFlow`。先将 `DATABASE_TEST_URL` 设置为专用测试 PostgreSQL 地址（需要 public.vector 0.8.7，不使用开发库）；测试创建并清理隔离 schema，串联真实登录、种子、批准配置、工具、Fake 模型、Run 保存与快照回放。未设置该变量时明确 Skip。

```bash
env -u GOROOT GOTOOLCHAIN=local /Users/mengxiangzhi/sdk/go1.25.1/bin/go test \
  -mod=readonly ./cmd/server -run '^TestErrorLogsAgentDebugFlow$' -count=1 -v -timeout=3m
```

**第 2、3 周均已获 Owner 确认闭环。** 第 3 周第 1～5 阶段对应提交为 `7f182b3`、`7dee659`、`9be3ccb`、`a3013eb`、`08f6997`。第 5 阶段贯通显式文档问答、引用归属校验、两种拒答与 Run 快照，当时对话模型仍为 Fake。第 6 阶段已完成真实三轮采集和总体审查；历史结果不等于当前生产入口仍然开放，记录见[第六阶段方案](z_docs/plan/week3-stage6-rag-quality-baseline.md)。

第 6 阶段已完成[固定题集与标注规则](cmd/server/testdata/document-quality-v1/README.md)、纯函数计分及确定性 Fake 采集回归：六份脱敏资料、24 个 Chunk、30 道题和 39 条必答事实。`go test ./cmd/server -run '^TestDocumentQuality' -count=1 -v` 可运行题集、计分和本地采集反例，不连接数据库或真实模型。`TestIntegrationDocumentQualityCollection` 提供 `DATABASE_TEST_URL` 后执行隔离数据库、真实服务器及 Fake 模型采集，使用真实登录和夹具版本白名单。

2026-12-08 在关闭业务入口之前已另行显式执行 `TestRealDocumentAnswerQuality`：DeepSeek + 本机 Ollama/PostgreSQL，90 项、180 次对话调用。已确认评分为 Recall@5 100%、引用正确率 93.02%、无答案拒答准确率 100%；完整回答正确率 83.33%，仍有遗漏和错误拒答。[脱敏基线摘要](cmd/server/testdata/document-quality-v1/baseline-summary.json)包含全部 90 项逐题分数，状态为 `passed`；这只表示冻结题集按约定门槛通过，不代表所有回答都正确。原始结果与评审理由保存在 Git 忽略的 `.artifacts/document-quality/collection-4181699462/`。语义判断由本会话模型阅读后填写，Owner 确认采用，不是独立人类逐题复评，也不是 Go 或脚本自动判语义。该真实入口现在显式暂停；仅离线复核命令见[阶段实施记录](z_docs/plan/week3-stage6-rag-quality-baseline.md)。

下文业务成功响应需先完成登录、角色检查和私有归属校验；开发库的迁移与历史认领由 Owner 显式安排。历史验收与本次结果分别记录，不据此宣称真实模型质量或公网部署就绪。

完整计划见：[`z_docs/plan/agent-v2-mainline-first-17-weeks.md`](z_docs/plan/agent-v2-mainline-first-17-weeks.md)。

- 计划周期：2026-12-01 至 2027-03-29，共 17 周。
- 旧项目 `../agent` 已暂停，只作为参考，不整包复制代码。
- 本项目从零开始，先贯通核心主线，再补可靠性、安全、性能与平台治理。

## 运行

需要 Go 1.25.1 和已在 `public` 安装 pgvector **0.8.7** 的 PostgreSQL。本阶段验证环境为本机 PostgreSQL 17.12；现有 Compose 的普通 PostgreSQL 镜像未包含本阶段所需扩展，不能只执行 `docker compose up` 就启动当前服务，本步骤不修改 Compose 或切换数据库。使用项目 `.env` 时从项目根目录启动；全部配置由环境变量注入时不依赖该目录。

### 第四周第二至六阶段运行顺序

1. **数据库结构**：启动 `cmd/server` 或 `cmd/mcp-server` 会按版本应用 `0001`～`0019` 迁移。`cmd/docs-import`、`cmd/issues-seed`、`cmd/git-repositories-admin`、`cmd/git-commits-preview`、`cmd/error-logs-seed`、`cmd/config-admin` 都不自动迁移；不要再依赖维护 CLI 补表。
2. **历史归属认领**：仅当库中存在旧会话/Run 且 `created_by` 为 `NULL` 时执行；目标用户只从 `tenants(id='local').created_by` 推导，没有目标用户参数，也不会覆盖已有归属：
   ```bash
   env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/auth-admin claim-local-conversations
   ```
3. **Issue 演示种子**：以当前团队 Admin 身份运行，Token 只从进程环境读取，命令不迁移数据库：
   ```bash
   AGENT_ACCESS_TOKEN='...' env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/issues-seed
   ```
   成功输出 `dataset_version=issue-demo-v1`、新增/跳过数量及 50 项候选；重复执行相同内容不会更新时间戳。
4. **Git 仓库登记**：可信 Owner 用本机命令登记和启停；命令不使用业务 Token，目标数据库须已迁移：
   ```bash
   go run ./cmd/git-repositories-admin register \
     -repository-id app-api -tenant-id team-a -name 'API' -path /absolute/path/app-api
   go run ./cmd/git-repositories-admin set-status \
     -repository-id app-api -tenant-id team-a -status disabled
   ```
   登记会校验绝对路径、符号链接、目录身份、bare/浅克隆/部分克隆等边界；`created`、`unchanged`、`updated` 是固定输出。登记和启停对后续查询生效，不需要重启。
5. **配置版本维护**：可信本机操作者使用 `config-admin` 创建、查询和列出不可变配置版本。命令不自动迁移数据库，不激活或回滚配置：
   ```bash
   GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
   env -u GOROOT "$GO" run ./cmd/config-admin create -manifest-file /absolute/path/config-manifest.json
   env -u GOROOT "$GO" run ./cmd/config-admin get -version-id cfg_<32位小写十六进制>
   env -u GOROOT "$GO" run ./cmd/config-admin list -limit 20
   ```
   Manifest 只保存 Prompt、Schema、模型、工具和策略的安全引用及 SHA-256 摘要，不保存正文、密钥、问题、答案或模型输出。当前作用域固定为 `global`；数据库必须先由 `cmd/server` 或 `cmd/mcp-server` 应用迁移。
6. **Git 预览与候选**：当前团队 Admin 用业务 Token 只读预览，不需要已有外发批准：
   ```bash
   AGENT_ACCESS_TOKEN='...' go run ./cmd/git-commits-preview \
     -repository-id app-api -limit 5
   ```
   输出 `commits` 与 `candidates`；候选不等于批准，不会写配置或调用模型。
7. **错误日志种子**：当前团队 Admin 用业务 Token 导入固定 500 条样例：
   ```bash
   AGENT_ACCESS_TOKEN='...' go run ./cmd/error-logs-seed
   ```
   输出 `dataset_version=error-log-demo-v1`、固定半开范围、新增/跳过数量及 500 项候选；重复执行按业务字段幂等。
8. **模型外发白名单**：`DOCUMENT_MODEL_ACCESS_ALLOWLIST` 只控制文档检索；`ISSUE_MODEL_ACCESS_ALLOWLIST` 只控制 Issue 外发；`GIT_MODEL_ACCESS_ALLOWLIST` 只控制提交摘要外发；`ERROR_LOG_MODEL_ACCESS_ALLOWLIST` 只控制日志外发，`[]` 表示不批准。本地 `docs-search` 与预览不受影响。格式见 `.env.example`。
9. **人工批准并重启**：核对 `docs-import` 输出的文档版本或 `issues-seed`、`git-commits-preview`、`error-logs-seed` 输出的候选后，填入对应白名单。新增、更新或撤销批准都要重启执行工具的进程：文档和 Issue 需重启 MCP Server，仅重启 API 无效；Git 和日志的 Agent 本地路径需重启 API，MCP 路径需重启 MCP Server。仓库登记和启停无需重启。
10. **CLI Token**：`docs-import`、`docs-search`、`agent-smoke`、`issues-seed`、`git-commits-preview`、`error-logs-seed` 只从进程环境读取 `AGENT_ACCESS_TOKEN`；不接受命令行 Token，也不从 `.env` 补齐。
11. **业务 HTTP**：所有业务路径需要 `Authorization: Bearer <token>`；无模型 Key 时认证、查询、审批恢复和 [Issue 创建结果核对](#核对-issue-创建结果)可用，`POST /agent` 和 Run 创建或重放返回 `503 MODEL_NOT_CONFIGURED`。`get_issue`、`list_recent_commits` 与 `search_error_logs` 只通过 `POST /agent` 或 Run 的 `auto` 模式调用。
12. **人工审批**：Developer、Maintainer 或 Admin 可用 `POST /approvals` 申请创建 Issue，提供一个 `Idempotency-Key`、同团队另一位 Maintainer 或 Admin 的 `approver_user_id` 和 `arguments`（`title`、`description`、`kind`）。申请人或指定审批人可在仍有相应权限时用 `GET /approvals/{id}` 查看详情。指定人须在 24 小时内向 `POST /approvals/{id}/approve` 或 `POST /approvals/{id}/reject` 提交 `{"binding_hash":"<详情中的 approval.binding_hash>"}`。首次同意会复查申请资格和目标是否空闲。手工单只记录决定，不创建 Issue；[由 Run 发起的 Workflow 单](#创建-issue-申请等待审批)首次同意会尝试创建本地 Issue。手工单创建结果未知时用原键、原内容核对，决定结果未知时查详情。

本机数据库准备（已经安装、启动或创建的项目不要重复执行）：

```bash
brew install postgresql@17
brew services start postgresql@17
createdb agent_v2
# 然后在 .env 里设置：
# DATABASE_URL=postgres://localhost:5432/agent_v2?sslmode=disable
```

然后按下方「本机 pgvector 环境」准备匹配 PG17 的扩展文件，并在目标数据库启用 `public.vector 0.8.7`。应用不会自动安装或升级扩展；扩展缺失、版本或 schema 不符时，首次文档迁移明确失败，服务不会监听端口。

启动 API（自动执行尚未应用的建表迁移，不搬运旧文档数据）。配置了对话模型时须先准备 [MCP 配置](#mcp-配置)。文档检索、文档问答和 Issue 查询还需要[启动独立 MCP Server](#独立-mcp-server-与-agent-接入)：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" run ./cmd/server
```

默认只监听 `127.0.0.1:18080`。健康检查：

```bash
curl -i http://127.0.0.1:18080/health
```

```text
HTTP/1.1 200 OK
Content-Type: application/json

{"status":"ok"}
```

`/health` 只表示 HTTP 进程可以响应，不代表模型、数据库或其他依赖健康。

## 配置

优先级：**进程环境变量 > 项目根目录 `.env` > 代码默认值**。未设置或值为空时使用默认值；进程环境变量一旦存在就优先生效，空值不会回退到 `.env`。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HTTP_ADDR` | `127.0.0.1:18080` | 仅允许数字回环 IP 与端口，例如 `127.0.0.1:18080` 或 `[::1]:18080`；端口 0～65535，0 表示系统分配临时端口；不接受主机名、通配/非回环 IP 或 zone |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | 读取请求头超时，必须大于 0 |
| `HTTP_SHUTDOWN_TIMEOUT` | `10s` | 收到退出信号后等待在途请求结束的上限，必须大于 0 |
| `AGENT_REQUEST_TIMEOUT` | `15m` | Agent/创建 Run 的整请求上限，覆盖认证、正文读取和业务执行，必须大于 0 |

数据库配置（服务器、需要数据库的文档/种子 CLI、`agent-smoke` 身份复查及 `embedding-smoke -check-db` 使用）：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://agent_v2:agent_v2_local@127.0.0.1:5432/agent_v2?sslmode=disable` | 连接串；连接或迁移失败会导致服务在监听端口前退出。真实 DSN 只放本地 `.env`，不提交 |
| `DATABASE_TIMEOUT` | `10s` | 数据库操作与迁移上限；核对事务从取连接到提交共用一次预算，不能超过整请求剩余时间；必须大于 0 |
| `DATABASE_MAX_CONNS` | `10` | 连接池最大连接数，必须为正整数 |
| `ASYNC_RECOVERY_PENDING_IDLE` | `1m` | `async-recovery scan` 识别 `running + Pending` 的最小空闲时间 |
| `ASYNC_RECOVERY_PENDING_LIMIT` | `1000` | `async-recovery` 单次读取 Pending 摘要的上限，范围 1～1000 |

连接串不会出现在错误信息或日志里（`String`/`GoString` 只显示是否设置）。

模型配置（供 smoke 与正式业务入口使用；`cmd/server` 在有模型 Key 时构造客户端和 Agent）：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LLM_BASE_URL` | `https://api.deepseek.com/v1` | OpenAI 兼容接口根路径，客户端在其后拼接 `/chat/completions`；明文 `http://` 只允许回环地址（`localhost`/`127.0.0.1`/`::1`）；路径中不允许出现查询或片段（含 `%3F`/`%23` 编码形式） |
| `LLM_API_KEY` | 空 | 空表示未配置模型，登录及授权查询可用；执行 Agent/Run 返回 503；真实 Key 只放本地 `.env` |
| `LLM_MODEL` | `deepseek-chat` | 模型名 |
| `LLM_TIMEOUT` | `30s` | 单次调用超时，必须大于 0 |

`.env` 为可选文件：不存在时从进程环境和默认值加载，但服务器仍要求提供合法 `AUTH_JWT_SECRET`；文件存在但无法解析时启动失败。`.env` 已被 `.gitignore` 忽略，不要提交。需要本地覆盖时复制模板（模板密钥为空，不能直接启动认证服务器）：

```bash
cp .env.example .env
```

自定义端口启动：

```bash
HTTP_ADDR=127.0.0.1:18081 env -u GOROOT "$GO" run ./cmd/server
```

已有 `.env` 中的 `HTTP_ADDR=:8080` 等旧通配地址现在会在连接数据库之前报错；请改为数字回环地址，或用上面的进程环境变量覆盖。程序不会自动改写已有 `.env`，也不会将非法地址悄悄替换为默认值。该校验属于共用的配置加载流程，读取同一配置的本机 CLI 也需要有效的 `HTTP_ADDR`。

Duration 解析失败或不大于 0 时，进程输出错误并以非零状态退出；错误只指出环境变量名，不回显配置值。

### 异步故障恢复维护命令

`cmd/async-recovery` 是可信本机维护入口，不接受业务 Token，不自动执行数据库迁移，也不提供未知结果重试、`running` 接管、强制成功或强制失败。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
env -u GOROOT "$GO" run ./cmd/async-recovery scan
env -u GOROOT "$GO" run ./cmd/async-recovery reconcile -tenant-id <tenant-id> -run-id <run-id>
env -u GOROOT "$GO" run ./cmd/async-recovery inspect -tenant-id <tenant-id> -run-id <run-id>
env -u GOROOT "$GO" run ./cmd/async-recovery publish-unattempted -tenant-id <tenant-id> -run-id <run-id>
env -u GOROOT "$GO" run ./cmd/async-recovery ack-terminal -tenant-id <tenant-id> -run-id <run-id>
```

`scan` 只读取 Pending 和 Stream 证据并记录固定故障分类；`reconcile` 只在完整 Redis 正向证据下补写 `published`；`publish-unattempted` 仅允许未写入 `attempted_at` 的 `queued + pending` Run 投递一次；`ack-terminal` 仅在数据库终态和消息绑定完整时补 ACK。命令输出不包含问题正文、模型输出、工具数据、凭证、DSN 或 Redis 原始诊断。

### 配置版本维护命令

`cmd/config-admin` 是可信本机配置维护入口，不接受业务 Token，不自动执行数据库迁移，只操作当前全局作用域的不可变配置版本。目标数据库须先完成迁移。

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
env -u GOROOT "$GO" run ./cmd/config-admin create -manifest-file /absolute/path/config-manifest.json
env -u GOROOT "$GO" run ./cmd/config-admin get -version-id cfg_<32位小写十六进制>
env -u GOROOT "$GO" run ./cmd/config-admin list [-limit 20]
```

`create` 会严格拒绝未知字段、重复 JSON 键、尾部 JSON、重复引用和非法摘要，并按固定顺序生成规范 Manifest 与 `manifest_hash`。`get` 返回安全引用和版本元数据；`list` 只返回版本元数据，不读取 Manifest 正文。当前阶段只建立版本记录，不提供激活、回滚或 Run 快照。

### JWT 配置

`config.LoadJWT()` 返回 `auth.JWTConfig`，由 `cmd/server` 在连接数据库前强制调用；缺失或无效时拒绝启动，不降级为无认证模式。它不由通用 `config.Load()` 自动调用，文档/维护 CLI 仍不要求 JWT 配置。专项启动测试待最后一步补齐。

| 环境变量 | 默认值 | 约束 |
| --- | --- | --- |
| `AUTH_JWT_SECRET` | 无 | 标准带填充 Base64，解码后恰为 32 字节；不接受缺失、空值、非规范编码 |
| `AUTH_JWT_ISSUER` | `agent-v2` | 非空有效 UTF-8，不含控制字符 |
| `AUTH_JWT_AUDIENCE` | `agent-v2-api` | 非空有效 UTF-8，不含控制字符 |

沿用进程环境优先于 `.env`、修剪首尾空白的规则；进程空值不回退 `.env`。Issuer/Audience 空值取默认值，Secret 空值报错，不提供默认密钥或关闭认证的开关。配置整体的普通/Go 格式化及 JSON 不输出原值，但禁止直接记录 `Secret` 字段。

准备实际认证环境时，可手动运行 `openssl rand -base64 32` 生成密钥，仅保存到受保护的进程环境或被 Git 忽略的本地 `.env`；不要粘贴到聊天、提交或日志。该命令会显示密钥，请在可信终端执行。本步没有代为生成密钥；格式检查不能证明随机熵，不能使用示例常量代替安全随机生成。

`internal/auth/token.go` 已提供 `NewTokenManager`、`Sign` 和 `Verify`：固定 HS256，签发有效期 1 小时，凭证上限 4 KiB，无额外时钟宽限。签发由登录 HTTP 使用，验签及数据库身份检查已接入 `/auth/me`。第 20 步已验证字段、编码、签名、时间边界及并发；第 19 步已验证同密钥重启与换密钥拒绝。

`internal/auth/login_guard.go` 已接入登录 HTTP：滚动 60 秒全局最多 60 次、每个规范化账号最多 5 次，最多同时放行 2 个验证流程，不排队。`Acquire` 成功后调用方立即 `defer release()`，同步完成密码计算后才归还名额；取消不会自动提前释放。限流响应提供重试秒数，重启清空额度。可控时钟、并发释放、取消和 race 测试已通过；这不是容量压测或分布式限流。

`internal/auth/login.go` 通过 HTTP 串联输入校验、共享登录保护、Store 账号读取、真实密码验证、团队选择和 Token 签发。账号不存在时执行占位哈希；账号不存在、禁用或密码错误统一拒绝。密码通过后才读取本人团队，单团队自动选择，多团队未选择时返回选项且不签发，选择未加入的团队则拒绝。每次业务入口和工具执行前重新查验身份，不把登录时快照当成持续有效的权限。

`internal/auth/identity.go` 的 `IdentityService.Authenticate` 先验签，再用签名中的用户/团队 ID 查询当前身份。账号不存在或禁用时拒绝认证，成员关系缺失时拒绝团队访问；成功返回数据库当前用户名、团队及角色，不缓存、不刷新 Token。恢复账号或成员关系后，未过期旧凭证可按当前状态恢复使用。该服务已接入 `/auth/me`，仅返回本次查询快照，不中断在途业务；生命周期单测、race 和真实进程验收已通过。


### MCP 配置

MCP Server 与 API 的 MCP Client 分别显式读取以下配置；不会把 API JWT 配置当作 MCP 凭证，也不要求 MCP 进程持有 `AUTH_JWT_SECRET`。

| 变量 | 默认值 | 使用方 | 说明 |
| --- | --- | --- | --- |
| `MCP_ADDR` | `127.0.0.1:18081` | Server / Client | Server 监听可为端口 `0`；Client 目标必须是端口 `1～65535`。不使用 `HTTP_ADDR` 回退。 |
| `MCP_CALL_TIMEOUT` | `120s` | Client | 整次远端工具调用预算，必须大于 0 且不超过 `5m`；Server 不读取。 |
| `MCP_JWT_SECRET` | 无 | Server / Client | 32 字节标准 Base64；空值启动失败，不能用空密钥关闭鉴权。 |
| `MCP_JWT_ISSUER` | `agent-v2-mcp` | Server / Client | MCP 专用 Issuer。 |
| `MCP_JWT_AUDIENCE` | `agent-v2-mcp` | Server / Client | MCP 专用 Audience。 |

同一配置来源中的 MCP/API 密钥、Issuer、Audience 必须分别不同。MCP Token 最大有效期 5 分钟；API JWT 与 MCP JWT 不能互相接受。API 配置了模型时，`cmd/server` 会在连接数据库前校验 MCP Client 配置；未配置模型时不要求 MCP 配置。生成密钥示例：

```bash
openssl rand -base64 32   # 只写入本机环境或 .env，不提交
```

### 登录接口

`POST /auth/login`，`Content-Type: application/json`，请求体为 `{"username":"账号","password":"密码","tenant_id":"可选团队ID"}`。只接受这三个精确字段；拒绝重复、未知字段、null 和非字符串，用户名与密码必填。未提供或空 `tenant_id` 表示未选择。整请求预算 5 秒，请求体上限 16 KiB。

- 200：返回 `request_id/access_token/token_type/expires_in/user/tenant/role`；`user` 包含 `id/username`，`tenant` 包含 `id/name`，`token_type=Bearer`，`expires_in=3600`。
- 409 `TENANT_SELECTION_REQUIRED`：统一错误信封顶层增加 `tenants: [{id,name}]`，不返回 Token；携带原账号密码和选定团队重新登录。
- 400 输入非法，401 `INVALID_CREDENTIALS`，403 `TENANT_ACCESS_DENIED`，429 `LOGIN_RATE_LIMITED` 附 `Retry-After`，内部故障 500，超时 504；方法/媒体类型/体积错误分别 405/415/413。
- 全部登录响应设置 `Cache-Control: no-store`，不记录凭据、请求体或团队选项。Token 是敏感数据，不要粘贴到聊天或日志。登录成功后仍受当前角色、团队、私有归属及文档模型访问许可约束。

实际使用前需在受保护本机环境配置密钥，并用维护命令创建账号及成员关系；本轮没有代为创建。验证结果与未执行项见第四周阶段方案。

### 当前身份接口

`GET /auth/me`，只接受一个 `Authorization: Bearer <Token>` 请求头，不读取 Cookie 或查询参数中的凭证，不接受请求体。Bearer scheme 大小写不敏感，凭证前后不允许额外空白；重复认证头或合并多个凭证会被拒绝。

200 返回 `request_id/user{id,username}/tenant{id,name}/role`，没有 Token、密码或哈希。`/auth/me` 直接使用认证返回值构造响应，不绕经 Context；业务跨层调用才使用身份 Context。普通参数或身份请求头不能切换用户/团队。无效凭证、账号不存在或禁用返回 401 `UNAUTHENTICATED`，附 `WWW-Authenticate: Bearer`；成员缺失返回 403 `TENANT_ACCESS_DENIED`，内部错误 500，超时 504。预算固定 5 秒，所有响应 no-store。

完整 Debug 入口为 `internal/httpapi/authentication_flow_test.go` 的 `TestAuthenticationDebugFlow`，可直接在 IDE Debug，或运行：

```bash
env -u GOROOT GOTOOLCHAIN=local /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test ./internal/httpapi -run '^TestAuthenticationDebugFlow$' -count=1 -v
```

此用例使用真实 HTTP 处理器、Argon2id 和 JWT，只有身份 Store 是 Fake；不需要 PostgreSQL 或模型。精确到期边界见 `internal/auth/identity_test.go` 的 `TestIdentityLifecycleWithControlledClock`。真实数据库/进程验收另见下文，不能用 Debug 用例代替。

## 数据库与迁移

迁移文件在 `internal/store/migrations/`，通过 `//go:embed` 打进二进制，运行时不依赖工作目录。`cmd/server` 启动顺序：

```text
config.Load -> config.LoadJWT -> auth.NewTokenManager -> signal.NotifyContext
  -> store.Open（Ping）
  -> store.Migrate（首次建表，重复启动幂等）
  -> auth.NewLoginService（共享 LoginGuard，读取身份 Store）
  -> auth.NewIdentityService（复用同一 Store/TokenManager，每次重新检查身份）
  -> buildAgentWithMCP（无模型 Key 时返回 nil）-> agent.NewApprovalDecisionRunner
  -> httpapi.NewAuthenticationHandler（复用同一 Store，核对不依赖 Agent）
  -> ListenAndServe
```

行为约定：

- 每个迁移文件在独立事务里执行；DDL 与版本记录要么全部提交，要么全部回滚。
- 迁移事务使用固定 `pg_advisory_xact_lock`，两个进程同时启动时串行执行。
- `schema_migrations` 记录 `version`、`name`、`sha256 checksum`；历史迁移被修改会直接报错，不会静默接受。
- 数据库不可达、认证失败或迁移失败时，服务在监听端口前以非零状态退出；连接池在 HTTP 优雅退出之后才释放。
- 没有 down migration；回滚靠新迁移。

当前迁移包括：

| 迁移 | 内容 |
| --- | --- |
| `0001_core.sql` | 会话、消息、Run、工具调用四张核心表；原文件保持不变。 |
| `0006_issues.sql` | 合成 Issue 只读表；`(tenant_id, issue_id)` 主键、团队外键、编号/长度/枚举约束，迁移不插数据。 |
| `0007_git_repositories.sql` | 本地 Git 仓库登记表；团队外键、仓库 ID/名称/路径/目录身份约束、路径与目录身份全局唯一，迁移不插数据。 |
| `0008_error_logs.sql` | 合成错误日志表；团队外键、复合主键、字段/时间约束与查询索引，迁移不插数据。 |
| `0009_memberships_tenant_index.sql` | 团队成员分页索引 `(tenant_id, user_id COLLATE "C")`；不新增表、不改历史成员数据。 |
| `0010_issue_creation.sql` | 给 `issues` 增加来源、创建者、操作 ID 和工具版本；存量标记 `seed`，`created` 要求标准新编号、版本 1、`open`、未指派及完整创建证据，团队内操作 ID 唯一。 |
| `0011_approvals.sql` | 创建人工审批表；固定 `create_issue` v1、24 小时有效期。同团队内按申请人和幂等键去重，操作 ID 唯一。绑定字段不可变，只允许从待审转为同意或拒绝一次，不创建 Issue。 |
| `0012_run_approvals.sql` | 为持久化 Run 增加 Workflow 审批关联：Run 候选/期限/执行版本字段、`waiting_approval`/`pending_verification` 状态、审批来源互斥、同一 Run 最多一单及不可变保护。手工审批摘要和键空间保持不变。 |
| `0013_run_reconciliation.sql` | 更新审批与 Run 的延迟约束，允许已批准的 Run 在原审批到期后以 `failed/ISSUE_WRITE_NOT_COMMITTED` 结束。检查旧数据冲突，不改写业务行。 |
| `0014_async_runs.sql` | 为异步 Run 增加 `queued` 受理状态、执行期限、配置/输入摘要和 `pending` 投递事实；只允许完整快照原子落库。 |
| `0015_async_dispatch.sql` | 为异步 Run 增加 Stream ID、一次性投递尝试时间和 `published/unknown` 事实；只允许从 `pending` 记录投递事实。 |
| `0016_async_worker.sql` | 为异步 Worker 增加 `queued/running` 领取、过期和既有审批生命周期约束；不提供自动恢复、重试或多 Worker 接管。 |
| `0017_async_api_cancel.sql` | 允许异步 `queued -> canceled`，保留异步快照和投递事实；迟到消息由 Worker 核对后只 ACK，不执行 Agent。 |
| `0019_config_versions.sql` | 创建全局不可变配置版本表，保存安全 Manifest、SHA-256 摘要、revision 和创建信息；不创建激活指针，不改变 Run 状态。 |
| `0002_documents.sql` | 首次创建 `documents`、`document_versions`、`chunks` 三张文档表，要求预先安装 `public.vector 0.8.7`。 |
| `0003_document_answer.sql` | 仅给 `agent_runs` 增加 `mode`、`document_answer` 和模式/状态约束；历史 Run 为 `auto`、引用快照为 SQL NULL。 |
| `0004_identity.sql` | 创建 `users`、`tenants`、`memberships` 三张身份表；不创建账号或团队，不向旧业务表追加外键。 |

应用 `0010` 前须确认旧 Issue 均为合成种子，来源不明时先停下核实。`0011` 的手工审批只记录决定。`0012` 增加持久化 Run 发起的 Workflow 审批，首次同意会尝试创建本地 Issue。`cmd/server` 和 `cmd/mcp-server` 都会迁移，首笔业务写入前须确保所有读写进程已升级。`issues-seed` 仅核对本批同号种子，与新建记录撞号则整批回滚，其他编号不受影响。

### 0013 升级顺序

1. 从 `0012` 升级时，先暂停写入并停止旧版 API、MCP 等读写进程。由 Owner 在目标库执行下方只读检查。若返回 `true`，停止升级并核查历史数据，不要修改原记录或跳过迁移。
   ```sql
   SELECT EXISTS (
     SELECT 1 FROM agent_runs
     WHERE mode = 'create_issue' AND error_code = 'ISSUE_WRITE_NOT_COMMITTED'
   ) AS conflicting_history;
   ```
2. 启动新版 API 或 MCP 执行迁移。`0013` 持有 `agent_runs` 共享表锁时会阻塞写入，并再次检查冲突。若失败，先排查原因，不开放核对。
3. 确认 `schema_migrations` 已登记 `version=13`、`name='0013_run_reconciliation.sql'`，再启动其余新版进程并恢复业务。旧版不能解释新的失败终态，不可混用。

### 0014 异步 Run 升级边界

`0014_async_runs.sql` 只增加异步 Run 的持久化契约，不开放新的 HTTP 提交接口。升级前停止所有旧版读写进程，确认迁移已登记 `version=14`、`name='0014_async_runs.sql'`，再启动统一版本的服务。旧版进程不能解释 `queued` 和异步快照字段，不可与新版混用。

当前 `queued` 只表示“用户消息与异步 Run 已在数据库事务中提交，尚未领取或确认投递”，不表示 Redis 已收到消息，也不表示 Worker 已执行。`async_dispatch_status=pending` 同样不是投递成功证明。异步 Run 的执行期限、模型配置摘要和输入摘要在受理时固定；同一幂等请求重放只读取原记录，不追加消息、不刷新期限、不重新排队。

异步 API 已提供 `execution=async` 的受理、Run 详情/列表查询和 `POST /runs/{id}/cancel`。API 只在数据库明确受理且本次新建时调用 Publisher；重复请求不重复投递。Worker 读取已发布消息后复用数据库领取、身份复查、profile 校验和既有 Agent/审批收尾。`queued` 仍不能通过同步入口创建，也不能被同步收尾路径直接处理。

### 0017 异步 API 取消边界

`0017_async_api_cancel.sql` 只开放仍为 `queued` 的异步 Run 取消。`POST /runs/{id}/cancel` 不接受正文或查询参数，仅允许 Run 创建者在当前团队内调用；Store 事务会再次核对成员、所有者、异步快照和状态。取消写入固定 `ASYNC_RUN_CANCELED` 终态，不删除 Redis Stream entry，也不改写 Stream ID、投递尝试时间或 `published/unknown` 事实。

`running`、审批等待、结果核对中和其他终态不可取消。Worker 迟到消费已取消 Run 时仍需完成消息绑定核对，然后只 ACK，不调用模型、工具或审批恢复。异步 `create_issue` 继续复用现有审批 API、批准后恢复和结果核对，不因异步入口放宽审批权限。

### 0015 异步投递事实边界

`0015_async_dispatch.sql` 为异步 Run 增加 `async_stream_id`、`async_dispatch_attempted_at` 和 `async_published_at`。数据库只允许记录一次投递尝试，并允许从 `pending` 进入 `published` 或 `unknown`；`published` 不代表 Worker 已领取，`unknown` 不允许自动重试。

当前 Publisher 是内部显式调用能力：它从 PostgreSQL 读取并核对固定投递快照，先用数据库条件更新抢占一次尝试，再通过固定 Redis Lua 脚本执行发布标记查重和 `XADD`，最后回写投递事实。Publisher 不接收调用方提供的 Stream、Redis Key 或消息正文，也未接入 HTTP、server 启动流程或 Worker。

Redis Stream 只承载投递信封，PostgreSQL 仍是 Run 状态、租户绑定、输入摘要和业务事实的权威来源。Redis 标记只能降低重复投递概率，不能宣称 exactly-once；后续 Worker、ACK、Pending、核对和恢复由独立阶段实现。

### 身份与团队

身份表的基本关系为：用户可加入多个团队，角色属于成员关系；每个团队记录创建者用户 ID。`users` 保存唯一的小写 ASCII 用户名、密码哈希文本和禁用状态；身份读取、初始化、维护、密码模块及账号命令已通过对应单测与隔离数据库验收，未创建实际账号。数据库只检查哈希非空，密码格式及参数验证由认证模块承担。

`internal/auth/password.go` 提供用户名规范化、密码输入校验、Argon2id 哈希生成/验证及不存在账号时的占位校验。用户名修剪首尾空白后限定 3～64 个可见 ASCII 字符并转小写；密码保留原文，限定有效 UTF-8、15～128 个码点且不超过 512 字节。哈希固定为 19 MiB、2 次迭代、并行度 1、随机盐 16 字节及输出 32 字节；验证只接受固定版本、参数和规范编码。密码不匹配与损坏哈希分别返回不同结果，错误不包含凭据。登录已使用同参数占位计算，不授予不存在账号访问权限；计算同步执行并受共享 LoginGuard 保护。

身份读取集中在 `internal/store/identity_queries.go`，不写库、不做认证或授权：

- `GetUserByUsername` 精确匹配已规范化用户名，返回凭据与禁用状态；账号不存在返回 `ErrUserNotFound`。凭据整体格式化和 JSON 脱敏，但仍禁止直接记录密码哈希字段。
- `ListUserMemberships` 返回按团队 ID 排序的成员列表；账号存在但无团队返回非 nil 空切片，账号不存在返回 `ErrUserNotFound`。
- `GetUserIdentity` 用一条 SQL 读取账号状态与指定团队成员关系，不读取密码哈希；非成员时 `Membership=nil`，仍保留禁用状态，交由后续认证层判断。
- 三个读取遵守数据库超时和取消约定；非法角色或不完整成员数据明确失败，不返回部分结果，不缓存角色。

成员主键 `(user_id, tenant_id)` 支撑用户的团队列表和指定身份查询，用户名唯一约束支持登录账号定位；不额外创建后续业务索引或 Token 表。外键不级联删除；账号禁用、成员角色变化或成员移除不会自动改写团队创建者。创建者不变由后续 Store 的写入契约保证，不用触发器阻止持有数据库权限者直接 SQL 修改。

`Store.BootstrapOwner` 接收已生成哈希，在事务内创建 Owner、固定 `local` 团队及 Admin 成员关系；通过团队表锁串行初始化，已有 `local` 明确拒绝，不覆盖初始 Owner。提交结果未知单独报错，不自动重试。真实数据库已验证并发初始化只有一个成功、约束失败完整回滚；提交响应丢失分类使用事务 Fake，不代表实际断网实验。启动服务不会自动调用它。

身份维护 Store 已提供并验证 `CreateUser`、`CreateTenant`、`SetMembership`、`RemoveMembership`、`SetUserDisabled`。每次写入均在事务内检查初始化标记，只锁必要的父记录，不使用初始化的整表排他锁。创建团队不自动赋权，成员设置与移除单独进行；重复设置相同角色或禁用状态保留原 `updated_at`。不存在的用户、团队、成员关系分别报错，维护不会改变初始 Owner、密码或旧业务记录。上述操作均已接入可信本机维护命令，未接入 HTTP，不能当作普通团队 Admin 授权接口使用。

### 本机账号命令

`cmd/auth-admin` 当前支持初始化、创建账号、创建团队、设置/移除成员及账号启停，尚待专项测试及真实数据库验收。仅供有数据库访问权限的可信本机操作者使用；不会自动迁移，必须先通过现有迁移入口准备目标库。复用 `.env`/环境中的数据库配置及共用配置校验，不需要模型 Key，也不连接模型。

先运行帮助（不读取密码、不联网）：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/auth-admin -help
```

手动初始化示例（zsh；**会写入所配置数据库**，本步骤尚未代为执行）：

```zsh
read -rs 'AUTH_ADMIN_PASSWORD?输入至少 15 个字符的密码：'
printf '\n'
export AUTH_ADMIN_PASSWORD
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/auth-admin \
  bootstrap -username owner -tenant-name '本地团队'
unset AUTH_ADMIN_PASSWORD
```

创建其他账号时重新输入并 export 新密码，把子命令改为 `create-user -username new-user`，执行后同样 unset。密码仅取进程环境，不从 `.env` 读取，不接受密码/哈希命令参数；环境变量仍须由可信本机操作者保护。用户名会规范化，密码不修剪。

成功输出 `{"status":"created","user_id":"生成的ID"}`，不回显用户名、团队名称、密码或哈希。`bootstrap` 同时创建 `local` 团队及 Admin 关系，重复初始化拒绝；`create-user` 要求先初始化，只建账号，不分配成员。命令退出码为 0（成功/帮助）或 1（失败）；提交结果未知或提交后输出失败时，先核对数据库状态，不直接重试。stdout/stderr 沿用同步输出，阻塞输出的强制超时尚未实现。

其他维护命令不读取 `AUTH_ADMIN_PASSWORD`，不计算哈希，参数如下（放在 `go run ./cmd/auth-admin` 后；执行会写库）：

```text
create-tenant -tenant-id <团队ID> -tenant-name <团队名称> -created-by <已有用户ID>
set-membership -user-id <用户ID> -tenant-id <团队ID> -role <viewer|developer|maintainer|admin>
remove-membership -user-id <用户ID> -tenant-id <团队ID>
set-user-status -user-id <用户ID> -status <enabled|disabled>
```

ID 精确匹配，不会自动修剪或把用户名当作用户 ID；用户 ID 可取自账号创建输出。创建团队只记录创建者，角色通过 `set-membership` 显式分配。禁用不删除成员，重新启用不改变成员角色；不增加最后一个 Admin 保护。创建团队成功输出 `{"status":"created"}`，设置角色/状态输出 `{"status":"updated"}`（包括相同值的无变化成功），移除输出 `{"status":"removed"}`；不回显目标 ID、名称或角色。缺失用户、团队、成员及重复团队分别报错。

第 4 步仅在随机隔离测试 schema 中验证，未启动开发服务或升级开发库。手动启动 `cmd/server` 时会自动应用上表中尚未执行的迁移；`cmd/docs-import`、`cmd/issues-seed`、`cmd/git-repositories-admin`、`cmd/git-commits-preview`、`cmd/error-logs-seed` 都不自动迁移。不会自动创建 Owner、`local` 团队或迁移旧数据归属。

文档、版本和 Chunk 通过包含 `tenant_id` 的复合主外键关联；当前版本外键延迟到事务提交时检查。三表包含内容大小、摘要格式、来源区间、序号及 1024 维向量等基本约束，不增加级联删除或向量索引。

Store 已提供 `GetDocumentImportState` 与 `PublishDocumentVersion`：单次查询读取一致状态，发布前校验原文/摘要及 Chunk 完整性，在短事务内原子保存版本与向量并切换指针，支持重复请求和历史重用、修订号冲突检查；提交确认丢失单独返回结果未知，不自动重试。已有版本和 Chunk 不经 Store 更新，但不禁止持有数据库写权限者直接 SQL 修改。当前有本地导入及检索 CLI，Agent 已接入检索，没有文档读写 HTTP API。

`Store.SearchDocumentChunks` 已支持接收 1024 维有限、非全零向量及模型身份，以单条只读 SQL 查询指定租户的当前版本 Chunk。模型名、摘要、维度先过滤，再按余弦距离升序取 1～20 条；同距按文档 ID、版本 ID 的 C 顺序及 Chunk 序号排序。返回完整原文、标题路径、字节/行号来源和距离，不返回向量、不设置相关性阈值；空候选返回非 nil 空切片，查询、扫描、非有限距离或取消失败返回错误和 nil 结果，不返回部分成功。查询不迁移、不写库，结果仅代表该语句快照。步骤与验证记录见[第三阶段计划](z_docs/plan/week3-stage3-document-vector-search.md)。

`document.NewSearcher(st, embeddingConfig, timeout)` 构造内部检索器，`Search(ctx, tenantID, query, limit)` 串联单条问题向量化与 Store 查询。问题必须为有效 UTF-8、无 NUL，原始输入最多 8 KiB，修剪首尾空白后为 1～200 个字符；Limit 为 1～20，非法输入在联网前拒绝。租户按原值匹配，问题不拼接提示词、不拆批或截断。导入器和检索器共用固定模型身份及批次校验；模型故障不会变成成功空结果，不重试、不在推理期间持有数据库事务。

`DOCUMENT_SEARCH_TIMEOUT` 默认 `90s`，覆盖整次问题向量化与数据库查询；`docs-search` 从配置加载后、打开数据库前开始计时，并覆盖结果管道写入。模型和数据库的单次超时仍独立生效，进入数据库阶段不重置总预算。生产启动在有 Key 时调用 `buildAgentWithMCP`；API 本地只构造 Git Reader、ErrorLog Reader 和时间工具，文档与 Issue 通过 MCP。模型选择 `search_project_docs` 或 `get_issue` 时调用 MCP，选择 `list_recent_commits` 或 `search_error_logs` 时仍走本地。无 Key 时返回 nil Agent，认证与查询不受影响，执行请求返回 `503 MODEL_NOT_CONFIGURED`。客户端配置校验与组件测试保留，共用配置加载的基本校验仍执行。确定性检索测试使用真实客户端 + HTTP Fake + PostgreSQL/pgvector 隔离 schema；真实 Ollama CLI 验收仍需另行显式开启，不能等同于已暂停的 Agent 进程验收。

本地检索已导入的当前文档：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/docs-search \
  -query '项目如何导入文档？' -limit 5
```

- 复用现有数据库与固定 Embedding 配置，租户来自 Token 对应的当前可信身份；`-limit` 默认 5、允许 1～20。
- `-query` 可能出现在 shell 历史和进程参数中，只建议使用非敏感问题。拒绝未知、重复、位置参数及非法输入，帮助和输入错误不联网。
- 搜索不执行迁移或导入，缺表明确失败。先通过既有迁移/导入流程准备数据库；当前开发库未导入文档时，正常结果为空。
- stdout 仅输出一个 JSON：`{"hits":[...]}`。每条包含 `document_id`、`version_id`、`sequence`、`heading_path`、`start_byte`、`end_byte`、`start_line`、`end_line`、`content`、`distance`；来源和正文不截断，不返回向量或问题，无候选为 `{"hits":[]}`。
- 不设相关性阈值；命中不代表证据足够回答。完整正文是显式请求的业务输出，不写入 stderr 或日志，请自行保护输出文件与管道。
- 帮助/成功退出 0，失败退出 1；stderr 仅包含脱敏诊断。结果全部编码成功后才写 stdout，短写或断管不重试，已写字节无法撤回；SIGINT/SIGTERM 可取消在途查询及阻塞的 stdout 管道写入（含帮助输出）。失败诊断有独立的 1 秒管道输出预算，stderr 满时也退出 1，但不保证诊断送达。普通文件写入仅在前后检查取消，不保证中断内核中阻塞的磁盘 I/O。

CLI 定向验证（真实测试库隔离 schema + HTTP Fake + 真实子进程，不调用 Ollama）：

```bash
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-search -race -count=3 -timeout=180s
```

未设置 `DATABASE_TEST_URL` 时普通数据库与子进程集成用例明确 Skip，不计为真实数据库验证。

显式运行真实检索验收：

```bash
env -u GOROOT DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-search \
  -run '^TestRealDocumentSearchAcceptance$' -race -count=1 -timeout=5m -v
```

该用例固定访问本机 `http://127.0.0.1:11434` 的已核验 BGE-M3，不继承 `.env` 中的模型地址或密钥。真实 Importer 在隔离 schema 导入非敏感夹具后关闭写入连接，再启动新的搜索 CLI 进程，核对空库、原文片段自检索、完整来源、租户隔离、更新排除旧版、历史恢复及全表只读性。仅返回 503 的故障探针单独验证失败分类与不重试，不提供模型结果。

`DOCUMENT_SEARCH_REAL_TEST` 未设置或为 `0` 时明确 Skip；设为 `1` 后缺测试库、Ollama、匹配模型或所需 pgvector 环境必须失败，其他值也失败，不自动降级为 Fake。

2026-12-04 已在 Ollama `0.40.19`、`bge-m3:latest`（固定摘要、1024 维）、PostgreSQL `17.12`、pgvector `0.8.7/public` 上通过真实检索验收。自检索使用与导入相同的片段原文，允许 `1e-4` 距离浮点误差；这不是相关性过滤阈值或 Recall@5 质量标准。不证明其他版本兼容、数据库重启恢复、自然语言召回质量、引用或拒答能力；未重启服务、未向开发库导入文档。实施与验证记录见[第 3 周第 3 阶段方案](z_docs/plan/week3-stage3-document-vector-search.md)。

第 1、3 步的数据库测试在独立 schema 中执行并清理；经 Owner 授权启动服务后，开发库已应用文档迁移。第 3 步收尾核对开发库三表仍为空，没有向开发库导入文档。

`internal/document.Split` 已支持内存中的 Markdown/纯文本确定性切分，保留标题路径与原文字节/行号位置，单段最多 4 KiB、最多 512 段；代码块及含代码的顶层容器超限时明确拒绝。本函数不读取文件、不调用 Embedding、不写库，尚未接入服务入口。实施细则和验证记录见 [`z_docs/plan/week3-stage2-document-import-vector-persistence.md`](z_docs/plan/week3-stage2-document-import-vector-persistence.md)。

`document.NewImporter(st, embeddingConfig, timeout)` 构造内部导入器，`Import(ctx, tenantID, documentID, source, format)` 接收内存原文并返回发布结果。当前版本相同直接返回 `unchanged`；历史版本复用已有向量；新版本按原文切分，每批最多 16 段、64 KiB 串行生成向量，全部成功后才原子发布。模型计算期间不持有数据库事务；修订号冲突或提交结果未知不自动重试。

`DOCUMENT_IMPORT_TIMEOUT` 默认 `5m`，覆盖整次内存导入，数据库操作和单批模型调用仍受各自超时约束。配置加载会校验该值，但 `cmd/server` 不构造导入器。当前只接受固定 BGE-M3 模型、摘要和 1024 维；常规集成测试使用真实 PostgreSQL 独立 schema + HTTP Fake，真实 Ollama 文档导入另行显式验收，两者不混记。

### 本地文件导入

准备本机 PostgreSQL/pgvector 和上述 Ollama 模型，通过 `.env` 或环境变量配置 `DATABASE_URL`、`EMBEDDING_*`。在项目根目录执行以下命令，文件路径替换成实际文件；这会向配置的数据库写入文档：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/docs-import \
  -id handbook -file /absolute/path/to/handbook.md
```

租户来自 Token 对应的当前可信身份，只接受一个 `.md`、`.markdown` 或 `.txt` 普通文件（扩展名不区分大小写），最多 1 MiB；ID 为 1～128 字节 ASCII 字母、数字、点、下划线或短横线。更新内容仍使用同一 ID，不以文件路径标识文档；不接受租户参数、目录扫描、标准输入或远程 URL。当前 Unix 入口允许指向普通文件的符号链接，拒绝目录、FIFO、Socket 等特殊文件。

入口先校验文件，再加载配置、连接数据库并认证授权；不执行迁移，数据库结构须预先准备。总超时从配置加载后覆盖数据库准备及导入。SIGINT/SIGTERM 取消在途调用；常规文件读取与 Markdown 同步解析只能在前后检查取消。

成功仅输出一行 `status=created|updated|reactivated|unchanged version_id=<64位摘要> chunks=<数量>`。失败不输出成功摘要，stderr 只含受控诊断，进程退出码为 1；帮助 `-h`/`--help` 返回 0，不联网。提交结果未知时先核对数据库状态，不自动重试；发布成功但 stdout 不可写时也返回 1，并明确提示摘要输出失败，不能据此判断数据未落库。输出已部分写入的字节无法撤回。

常规测试使用真实命令进程、PostgreSQL 隔离 schema 与 HTTP Fake。真实联合验收使用本机 Ollama `0.40.19`、`bge-m3:latest` 固定摘要、1024 维向量、PostgreSQL `17.12` 和 `public.vector 0.8.7`，已验证：

- 首次导入 17 个 Chunk，更新为 18 个 Chunk，跨多个批次生成真实向量；最终保留 2 个版本、35 个 Chunk。
- 每次启动独立 CLI 进程；重复导入不改库，历史恢复只切换指针（修订号依次为 1、2、3），版本与 Chunk 整行快照保持不变。
- 重复及恢复改用仅拒绝请求的探针并确认零请求；新内容遇到模型不可用或切分失败时，旧数据完整保留。

可重复运行验收（先准备测试库扩展和本机模型；仅在隔离 schema 写入，结束清理）：

```bash
env -u GOROOT DOCUMENT_IMPORT_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/docs-import \
  -run '^TestRealDocumentImportAcceptance$' -race -v -count=1 -timeout=5m
```

未开启开关时本用例明确 Skip；开启后缺测试库、Ollama 或匹配模型则失败，不自动跳过。此验收没有重启数据库或 Ollama，不证明断电恢复、其他环境兼容性或检索质量，也未向开发库导入文档。

### 迁移状态

查看迁移状态：

```bash
psql agent_v2 -c 'select version, name, length(checksum) from schema_migrations;'
psql agent_v2 -c '\dt'
```

### 会话与消息写入

以下为组件契约的历史记录；当前生产入口在认证与角色检查通过后执行这些路径并写库，不能再按“固定拒绝”理解。

| 接口 | 说明 |
| --- | --- |
| `POST /conversations` | 建会话；`title` 可选（≤200 runes），返回 `conv_` ID |
| `POST /conversations/{id}/messages` | 追加一条 `role=user` 消息；`content` 必填（≤4000 runes），序号由服务端分配 |

- 团队和用户来自认证身份，客户端不能在正文中指定 `tenant_id`、ID、`sequence` 或 `role`。
- 追加消息在一个事务里完成：锁会话行 → 分配 `sequence` → 插入消息 → 更新 `updated_at`；并发追加不会重号。
- 两个写接口都**不是幂等操作**：客户端重试会创建第二个会话或第二条消息；创建 Run 已支持独立的幂等键协议。
- 生产会话/消息写请求与 Run 核对使用 `DOCUMENT_SEARCH_TIMEOUT`（默认 90s）作为整请求上限，与 `/agent` 的 15m 默认预算独立。
- 会话与消息可通过下方 GET 查询；历史消息目前只持久化，不会自动进入后续 Run 的 Prompt。

### 创建 Run（同步执行 + 幂等）

以下接口要求合法 Token、Developer 及以上角色和本人会话；通过校验后执行或重放 Run。
下列业务示例假定已将登录响应中的 Token 放入当前进程环境 `AGENT_ACCESS_TOKEN`，不要写入仓库或开启 shell 命令跟踪。

```bash
BASE=${BASE:-http://127.0.0.1:18080}
CONVERSATION_ID=conv_替换为已创建的会话ID
curl -i -X POST "$BASE/conversations/$CONVERSATION_ID/runs" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: review-run-1' \
  --data '{"question":"现在几点"}'
```

首次成功返回 `201`，同一幂等键重放返回 `200`：

```json
{
  "request_id": "req_current",
  "original_request_id": "req_original",
  "run_id": "run_original",
  "conversation_id": "conv_...",
  "user_message_id": "msg_user",
  "assistant_message_id": "msg_answer",
  "status": "succeeded",
  "model": "deepseek-chat",
  "created": true,
  "answer": "最终答案",
  "analysis_summary": "任务摘要",
  "tool_calls": [
    {"tool_name": "get_current_time", "arguments": {}, "output": {"timezone": "UTC", "current_time": "..."}}
  ],
  "token_usage": {"prompt_tokens": 30, "completion_tokens": 15, "total_tokens": 45},
  "created_at": "...",
  "finished_at": "..."
}
```

规则：

- 第一个事务写入 user 消息与 running Run；成功执行后第二个事务写入 assistant 消息、`tool_calls`、`analysis_summary`、token、文档模式的引用快照与终态。每个事务内部原子提交，但两次事务之间的模型执行不在数据库事务中；收尾失败仍可能留下 running Run。
- `Idempotency-Key` **必填**：1~128 字节可见 ASCII。同租户同键、同会话、同问题、同模式视为重试：已结束的 Run 直接返回存储结果（不调用模型），仍 `running` 的返回 `409 RUN_IN_PROGRESS`。
- 同键但换会话、问题或模式 → `409 IDEMPOTENCY_CONFLICT`；不同键复用 request ID → 安全失败（500），事务回滚。
- 无 LLM Key 时在创建之前返回 `503 MODEL_NOT_CONFIGURED`，不写任何记录。
- 模型失败/超时会先把 Run 收尾为 `failed` 再返回：限流 `429`、超时 `504`、其他 Agent 失败 `502`；客户端取消时 Run 落为 `canceled`，不写响应。
- 收尾持久化失败返回 `500 RUN_PERSISTENCE_FAILED`，Run 可能停留在 `running`（已知限制，不会自动重试或补偿）。
- 新接口使用 `AGENT_REQUEST_TIMEOUT` 作为整请求上限，数据库操作仍使用 `DATABASE_TIMEOUT`。

### 异步 Run 持久化边界

异步 Run 的 Store 契约由后续异步 API 调用可信服务端提供的执行期限、模型配置摘要和凭证到期时间，事务内写入一条用户消息与一条 `queued` Run。数据库只保存不含凭证的归属和执行快照，不保存 JWT、Prompt、完整模型输出、工具参数或工具结果。

查询和重放会校验异步字段是否完整、状态是否仍为 `queued`、用户消息是否仍为 `user`，并根据原消息重算输入摘要；发现快照缺失、被篡改或出现助手消息、工具、审批、错误、用量等执行证据时返回安全错误。`queued` 不会按查询时间自动派生为失败，后续领取、超时、取消和投递确认必须由后续阶段单独实现。

### 创建 Issue 申请（等待审批）

持久化 Run 新增显式模式 `create_issue`，用于把一次草拟结果停在人工审批前。该模式只允许本人在自己的会话中发起，必须有另一名同团队 Maintainer/Admin 作为审批人：

```bash
curl -i -X POST "$BASE/conversations/$CONVERSATION_ID/runs" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: issue-draft-1' \
  --data '{
    "mode":"create_issue",
    "approver_user_id":"demo-maintainer",
    "question":"请创建一个缺陷：合成样例中，提交空表单后未显示必填提示。"
  }'
```

结果只有两种：

- 信息不足：`201`，Run 终态为 `need_input`，无审批单、助手消息或工具记录；补充信息必须使用新幂等键。
- 成功草拟：`202`，Run 为 `waiting_approval`，响应含 `approval.approval_id`、状态 `pending` 和 24 小时期限；此时没有 Issue、没有助手消息、没有工具记录。

规则：

- 审批人必须是同团队启用的 Maintainer 或 Admin，且不能是申请人；候选不可用统一 `404 APPROVER_NOT_AVAILABLE`，自审 `403 SELF_APPROVAL_FORBIDDEN`。
- 草拟问题仍为去空白后 1～4000 字符；新模式不接受查询串、额外字段、客户端草稿、审批结论、操作 ID 或 Issue 编号。
- 同团队同申请人用原键重放时，会话、规范化问题、模式和审批人必须一致，否则返回 `409 IDEMPOTENCY_CONFLICT`。无模型时，申请和 POST 重放都返回 `503 MODEL_NOT_CONFIGURED`。
- 草拟中断且到期未收尾时，查询显示 `failed/ISSUE_DRAFT_TIMEOUT`；未决定的单到期后显示 `failed/APPROVAL_EXPIRED`。两者均按数据库时间只读派生，已批准的待核对项不会自动过期。
- 审批人通过 `POST /approvals/{id}/approve|reject` 决定；只有首次同意 Workflow 单才会尝试执行一次本地写入，结果写回原申请人的 Run。拒绝只会把 Run 置为 `canceled/APPROVAL_REJECTED`。
- 审批人不能读取申请人的 Run 内容；完整提案仍只通过审批详情查看。Workflow 单详情包含 `source=workflow`、`execution_version=1` 和 `risk_notice`。重复相同决定返回 `200 changed=false`，相反决定返回 `409`，均不再执行。
- `RUN_COMMIT_UNKNOWN` 时先查原会话的 Run 列表或已知 Run 的详情，不自动重发申请。`APPROVAL_COMMIT_UNKNOWN` 时查原审批详情。申请人从成功 Run 的 `issue_id` 确认创建结果，审批接口的 `200` 只代表决定已记录。
- 执行未确认返回 `500 APPROVAL_EXECUTION_UNCONFIRMED`，不会自动重试。申请人先查原 Run；若仍为 `pending_verification`，按下文显式核对。

双账号复演：申请人保存 `run_id`，把 `approval.approval_id` 交给指定审批人。收到 `202` 后可停止 API，以同一数据库重启，无需配置模型或 MCP。审批人用自己的账号登录，先 `GET /approvals/{id}` 核对来源、完整提案和风险，再按上文提交决定。申请人用自己的账号 `GET /runs/{run_id}` 核对结果。自动化复演入口为 `cmd/server` 的 `TestApprovalResumeDebugFlow`，使用隔离 PostgreSQL 和 HTTP Fake 模型。

#### 本机人工复演

仅使用已通过向量预检的本机专用 `DATABASE_TEST_URL`，不要指向开发库。通过受保护的环境变量提供两个不同的临时密码 `WEEK6_APPLICANT_PASSWORD`、`WEEK6_REVIEWER_PASSWORD`（各 15～128 字符），不要把密码或 Token 写进命令历史。按上面的合成问题操作，夹具只准备一次固定草稿，不会替你登录或决定。

```bash
env -u GOROOT GOTOOLCHAIN=local WEEK6_MANUAL=1 \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./cmd/server \
  -run '^TestApprovalManualRehearsal$' -count=1 -v -timeout=14m
```

重启前后请分别使用夹具输出的本机转发地址。夹具按登录身份、原单、决定方向、`changed` 和原 Run 结果核对步骤；错人、错单或缺少重放都不能完成复演。

1. 在输出的首个回环地址，以 `demo-applicant` 登录 `local`，创建会话并按上例发起申请，指定 `demo-maintainer`。收到 `202` 后保留原 Run 和审批编号。
2. 夹具自动重启 API，关闭模型并更换签名密钥。使用新地址，在两个独立会话中分别重新登录。`demo-maintainer` 查原审批详情，核对完整提案、目标与风险，自行选择 `approve` 或 `reject`，仅提交本单 `binding_hash`。
3. 申请人查原 Run，指定人重复同一决定（`changed=false`），申请人再查原 Run。批准成功应两次取回同一 `issue_id`；拒绝应为 `canceled`，批准演示需另起新申请。等待上限 10 分钟，正常结束后自动清理临时服务及本轮 schema。超时、中断或跳过不算完成。

真实 PostgreSQL 集成测试（默认跳过，避免普通测试依赖数据库）：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT $GO test -race -count=1 -v ./internal/store
```

集成测试只接受回环地址，每个测试使用唯一 schema，结束后只删除该 schema。

### 核对 Issue 创建结果

**已批准不代表已创建。** 审批响应丢失、执行未确认或服务重启后，审批人查原审批决定，申请人先 `GET /runs/{run_id}`。若已 `succeeded`，从详情的 `issue_id` 取回原编号；若仍为 `pending_verification`，再用申请人自己的 Token 核对：

```bash
# RUN_ID 使用原申请返回的 run_id。先查详情，只有需要核对时才单独执行第二条。
curl -i -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" "$BASE/runs/$RUN_ID"

curl -i -X POST "$BASE/runs/$RUN_ID/reconcile" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{}'
```

核对仅限原团队中仍有申请资格的本人（Developer、Maintainer、Admin）。审批人和其他 Admin 不能代办，Viewer 只能查本人历史。请求只接受一个 JSON 空对象、一个 `Content-Type`，不带查询串（包括裸 `?`）或 `Idempotency-Key`。不需要模型或 MCP，也不会再次执行创建。

`200` 表示核对得到结果。响应带 `request_id`、`run_id`、`status`、`changed`，仅失败时带 `error_code`。`changed` 表示本次是否把待核对的 Run 更新为失败，不表示是否创建了 Issue。

| 核对结果 | 下一步 |
| --- | --- |
| `succeeded`，`changed=false` | 已创建，查原 Run 详情取编号。不要重新申请。 |
| `pending_verification`，`changed=false` | 原执行仍可能到达。等到原单的 `approval.expires_at` 后再显式核对。期限从审批单创建起算 24 小时，不从批准时重算，也不会自动收尾。 |
| `failed/ISSUE_WRITE_NOT_COMMITTED` | 到期后在锁内确认原操作未提交，首次收尾 `changed=true`，再次核对为 `false`。原审批仍为 `approved`。如仍需创建，使用新键重新申请并重新审批。 |
| `failed`，其他原失败码，`changed=false` | 保留已批准后执行时的失败原因，例如 `APPROVAL_EXPIRED` 或 `ISSUE_EXECUTION_PRECONDITION_FAILED`，不覆盖为未提交。 |

GET、列表、原申请同键重放和重复同意都不会触发核对或重新创建。详情和重放保留原失败码、阶段、操作、完成时间和已有用量；列表仅返回摘要。无模型时 GET 和核对仍可用，原申请 POST 重放仍需模型配置。

- `409 RUN_NOT_RECONCILABLE`：本人的 Run 不适用，例如普通 Run、未获批准或未决定就已到期。先查原单，不强制执行。其他人、跨团队或不存在的 Run 返回 `404 RUN_NOT_FOUND`。
- 核对响应丢失、`500 RUN_COMMIT_UNKNOWN` 或 `504 REQUEST_TIMEOUT`：先查原 Run，仍待核对才再次核对。不能据此推断创建失败。
- `500 INTERNAL_ERROR` 可能是数据库故障、局部超时或证据冲突。停止重试并将请求 ID 和已知的本人 Run ID 交给 Owner 核查；不要补写结果、修改审批或重发原操作。

### 查询与无 Key 重启

以下查询要求合法 Token、Viewer 及以上角色，并仅返回当前团队内本人的资源；无需配置模型 Key。`TestIntegrationQueryAfterRestart` 使用真实登录覆盖重启后的读取。

| 接口 | 返回内容 |
| --- | --- |
| `GET /conversations/{id}` | 会话 ID、标题及创建/更新时间 |
| `GET /conversations/{id}/messages` | sequence 升序消息页、`has_more`、`next_after_sequence` |
| `GET /conversations/{id}/runs` | 按 created_at、ID 倒序的最近 Run 摘要 |
| `GET /runs/{id}` | 已存状态、原模型与 request ID、回答、摘要、工具记录、完整用量或安全错误分类 |

四个查询都不需要模型 Key、问题、幂等键或请求体，并设置 `Cache-Control: no-store`。每次响应的 `request_id` 都重新生成；Run 的 `original_request_id` 始终来自原执行。成功详情查询日志可以关联本次 request ID 与原 run ID，不记录业务内容。

```bash
BASE=${BASE:-http://127.0.0.1:18080}
CONVERSATION_ID=conv_替换为已创建的会话ID

curl -fsS -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" "$BASE/conversations/$CONVERSATION_ID"
curl -fsS -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" "$BASE/conversations/$CONVERSATION_ID/messages?limit=1&after_sequence=0"
curl -fsS -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" "$BASE/conversations/$CONVERSATION_ID/runs?limit=20"

# 从上一条最近 Run 列表中选择 run_id，不必保存或重放原 POST 响应。
RUN_ID=run_替换为列表返回的ID
curl -fsS -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" "$BASE/runs/$RUN_ID"
```

- 消息分页的 `after_sequence` 默认 0；下一页使用响应的 `next_after_sequence`，直到 `has_more=false`。`limit` 默认 20，范围 1～100。
- 最近 Run 列表也支持 `limit=1..100`、默认 20，但**没有游标，不支持遍历完整历史**。
- 两种详情不接受查询参数；列表不接受未知、重复或空参数。不存在的会话/Run 返回 404，输入非法返回 400。整请求超时返回 504；父请求仍有效时，Run 快照读取或 Workflow 审批的数据库局部超时返回 500。
- `GET running` 返回 200 快照，不恢复执行；配置模型时同 key `POST running` 返回 409。failed/canceled 的 GET 也返回 200 快照，不重试上游。
- 团队和用户来自当前认证身份，客户端不能通过查询参数或额外 Header 切换归属。

手动演示使用编译后的真实服务，便于给准确的服务 PID 发送信号。以下在项目根目录、同一个终端执行；选一个未占用的回环端口，数据库配置保持不变：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go
BIN_DIR=$(mktemp -d)
env -u GOROOT "$GO" build -o "$BIN_DIR/server" ./cmd/server
HTTP_ADDR=127.0.0.1:18080 "$BIN_DIR/server" &
SERVER_PID=$!
```

确认启动成功后，设置 `BASE=http://127.0.0.1:18080`，用上面的 POST 创建会话和 Run，再通过四个 GET 查询。此手动写入需要自己的模型配置；下面的自动化测试使用 Fake，不需要真实 Key。

```bash
# 对真实服务进程发 SIGTERM，并确认退出，不能只终止 go run 包装进程。
kill -TERM "$SERVER_PID"
wait "$SERVER_PID"

# 必须显式置空；仅 unset 会重新读取 .env 中的 Key。
HTTP_ADDR=127.0.0.1:18080 LLM_API_KEY='' LLM_MODEL=restart-demo-other \
  "$BIN_DIR/server" &
SERVER_PID=$!
```

第二次启动成功后，重新执行四个 GET：旧结果、原模型名与时间保持不变，只有本次 request ID 改变；创建 Run 和 `/agent` 返回 503，GET 不产生模型调用或业务写入。演示结束后仍用 `kill -TERM "$SERVER_PID"` 和 `wait "$SERVER_PID"` 退出。

真实进程验收命令（需要测试数据库）：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./cmd/server \
  -run '^TestIntegrationQueryAfterRestart$'
```

该测试构建带 `-race` 的真实服务，使用 PostgreSQL、独占随机 schema、无 `.env` 的临时工作目录、真实登录及确定性 Fake 上游。断言覆盖重启、分页、幂等重放、429 失败快照、租户与用户归属、`/agent` 不落库、GET 零写入/零模型调用、日志关联和敏感信息保护。running 来自 `Store.StartRun` 夹具，**不代表验证了崩溃恢复**。缺少测试数据库时 Skip；测试 URL 只允许回环主机与 `sslmode`、`connect_timeout` 参数。

2026-12-02 实测：本机 PostgreSQL 17.12（Homebrew）下，重启验收连续三次 race 通过，全量普通/race、Store 专项、vet、build、格式与 diff 检查通过，测试 schema 残留为 0。显式移除数据库配置时，集成验收按预期 Skip，不计为通过。此轮未验证真实模型或 Compose PostgreSQL 16；此前的真实模型调用记录不能代替本阶段验收。详细命令与边界见[阶段进度记录](z_docs/plan/week2-stage5-query-api-restart-verification.md)。

### Agent 文档检索链路回归

本节两个旧业务进程测试当前均显式暂停；命令和覆盖范围保留作恢复参考，不是当前通过记录。

```bash
env -u GOROOT DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^TestIntegration(AgentDocumentSearch|QueryAfterRestart)$' -race -count=3 -v -timeout=180s
```

`TestIntegrationAgentDocumentSearch` 使用真实服务进程和 PostgreSQL/pgvector 隔离 schema，对话模型及 Embedding 均为确定性 HTTP Fake，不读取项目 `.env`，不向开发库写入文档。通过现有 Importer 导入夹具，覆盖：

- 当前版本、固定 local 租户与 Top-3；空库不回退内置语料，不选择搜索时零 Embedding 请求。
- 完整正文及来源进入后续决策、回答的 user 消息，不进入 system；不验证模型是否真正理解或遵守文档内容。
- 工具 JSON、回答、对话 Usage 保存至 Run，Embedding 计量不混入；`/agent` 不写业务表。
- GET、幂等重放、有 Key 重启重放及无 Key 重启查询保持原结果，零额外模型请求、零数据库写入。
- Embedding 429/503 与搜索自身超时返回 `502 AGENT_FAILED`，整请求超时返回 `504 REQUEST_TIMEOUT`；失败 Run 保存 `tool/execute`，不生成回答或部分工具记录。
- 文档三表及迁移记录在检索期间不变，错误响应和进程日志不泄露敏感夹具，测试结束清理 schema 与进程。

2026-12-05，上述两项进程回归在 PostgreSQL `17.12`、pgvector `0.8.7` 上连续三轮 race 通过。未配置 `DATABASE_TEST_URL` 时新增用例明确 Skip，不计为通过。上述第 3 步回归未调用真实 Ollama 或真实对话模型，不代表召回质量、引用、拒答或其他环境兼容性验收。

### Agent 真实 Embedding 验收

此入口已恢复条件执行；本轮修复未启用真实模型开关，下文历史验收不算作本轮结果。

```bash
env -u GOROOT AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^TestRealAgentDocumentSearchAcceptance$' -race -count=1 -v -timeout=8m
```

此用例明确使用真实本机 `http://127.0.0.1:11434` 的 Ollama/BGE-M3、真实 PostgreSQL/pgvector 与真实服务进程，**仅对话模型为确定性 Fake**。开关为空或 `0` 时 Skip；`1` 时缺少测试库、Ollama、匹配模型或 pgvector 环境必须失败；其他开关值也失败。测试不读取项目 `.env`，不下载模型，不向开发库导入数据，不重启数据库或 Ollama。

通过 Importer 导入非敏感的当前/历史/外租户文档，用原始片段自检索，核对正文、完整来源和 `1e-4` 距离容差。证据必须进入后续决策与回答的 user 消息，并与 Run 保存的工具 JSON 一致。随后验证查询、幂等重放、有 Key 重启重放及无 Key 重启查询，文档表保持只读，所有读取/重放保持全表快照不变。

测试专用的回环计数转发器不生成或替换向量，只转发真实 Ollama 响应；读取/重放前禁止转发，再断言没有新增请求。每轮共 3 次真实导入向量化、1 次真实问题向量化，对话 Fake 共 4 次调用。真实模型接口的元数据检查单独计数；服务启动不探测 Ollama。

2026-12-05，在 Ollama `0.40.19`、`bge-m3:latest`（固定摘要、1024 维）、PostgreSQL `17.12`、pgvector `0.8.7/public` 上通过首轮和连续三轮 race 验收。自检索容差不是相关性阈值，也不证明自然语言召回质量、真实对话模型回答质量、引用校验、拒答、崩溃恢复或其他版本兼容。此后总体审查重新执行全量及定向验证并通过，Owner 已确认并授权提交；详见[本阶段验证记录](z_docs/plan/week3-stage4-agent-document-search-integration.md)。

### 文档问答模式：引用与拒答

两种 mode 均经过业务认证与授权；`documents` 检索仅使用已批准的当前版本。两个进程验收已恢复条件执行。

省略 `mode` 或传 `"auto"` 保持原自动工具决策链和响应形状。传 `"documents"` 才执行：

```text
分析问题、生成短检索词 -> 固定检索一次 -> 无候选直接拒答
                                    -> 有候选调用回答模型 -> 严格解码及引用匹配
```

临时调用不落库，无需幂等键：

```bash
curl -i http://127.0.0.1:18080/agent \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"question":"文档发布前需要完成什么？","mode":"documents"}'
```

保存结果时，先通过 `POST /conversations` 获取会话 ID，再调用：

```bash
CONVERSATION_ID='替换为实际会话ID'
curl -i "http://127.0.0.1:18080/conversations/$CONVERSATION_ID/runs" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: document-answer-001' \
  -d '{"question":"文档发布前需要完成什么？","mode":"documents"}'
```

API 需要对话模型，MCP Server 需要 Embedding，两者连接同一业务数据库。要得到有引用的回答，先以 Maintainer 及以上身份用 `cmd/docs-import` 导入文档，再由 Owner 把相应团队、文档、版本加入 MCP Server 的 `DOCUMENT_MODEL_ACCESS_ALLOWLIST` 并重启 MCP Server。首次保存成功返回 201，临时请求和终态重放返回 200；拒答也属于成功。

- 成功响应保留 `answer`，另加 `mode:"documents"`、`document_answer`。后者包括 `status` 和非 null 的 `citations` 数组。
- 有证据回答：`status:"answered"`，引用 1～3 个本次实际检索命中。引用包含 `document_id`、`version_id`、`sequence`、`heading_path`、字节/行号范围；标题与坐标来自工具证据，不接受模型编造。引用存在不等于已证明每句话由证据支持。
- 无候选：`status:"refused"`、`reason:"no_results"`、`citations:[]`，固定回答“未检索到可用于回答该问题的文档片段。”，不调用回答模型。
- 证据不足：`status:"refused"`、`reason:"insufficient_evidence"`、`citations:[]`，固定回答“当前检索到的文档证据不足，无法可靠回答该问题。”。
- 非法引用为 `502 AGENT_FAILED`，Run 记录 `answer/validate`；回答 JSON 非法为 `answer/decode`。Embedding 故障为 `tool/execute`，不包装成成功拒答。失败 Run 没有答案、工具记录或文档成功元数据。
- 显式 null、空串、错误类型或非法 mode 为 400；问题仍最多 4000 字符，body 仍最多 16 KiB。
- `GET /runs/{run_id}` 和幂等重放读取保存的引用快照，不依赖文档当前版本，不调用模型。无 Key 时 GET 可用，执行 POST（含重放）仍返回 503。消息列表与最近 Run 列表字段不变。
- 查询遇到损坏引用快照返回 500，不静默丢弃元数据，也不重新检索。服务启动会自动应用 `0003_document_answer.sql`，不会给历史 auto Run 回填引用。

流程调试入口：`internal/agent/document_flow_test.go` 的 `TestDocumentAnswerFlow`，无需环境变量或外部数据库，模型/工具为 Fake，覆盖正常回答、两种拒答及伪造引用。它不代替 HTTP、真实检索或持久化验收。

进程验收及真实 Embedding 验收命令（真实开关未启用时 Skip）：

```bash
env -u GOROOT AGENT_DOCUMENT_SEARCH_REAL_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/server \
  -run '^(TestIntegrationDocumentAnswerAfterRestart|TestRealDocumentAnswerAcceptance)$' \
  -race -count=3 -v -timeout=8m
```

前者使用 Fake Embedding；后者使用真实本机 Ollama/BGE-M3，两者均为真实服务进程、隔离 PostgreSQL、Fake 对话模型。真实开关未启用时明确 Skip；启用后缺少环境则失败。共同验证回答/两种拒答、伪造引用/解码失败、持久化、文档更新后旧引用不变、有 Key 重启重放、无 Key 重启查询、零额外模型调用、日志脱敏及 auto 回归；Fake 用例另注入 Embedding 429。测试不读取项目 `.env`，不写开发库，不重启数据库或 Ollama；不验证真实对话质量、标准问题集或崩溃恢复。

2026-12-07，在本机 PostgreSQL `17.12`、pgvector `0.8.7/public`、Ollama `0.40.19` 和固定摘要的 `bge-m3:latest`（1024 维）上完成首轮及连续三轮 race 验收；原有自动模式进程用例一并三轮通过。2026-12-08 总体审查重新执行全量普通/race、三轮进程验收、vet、build 和格式检查，均通过；Owner 已确认。进程测试 schema 残留为 0。缺配置时的 Skip 不计通过；开关开启但缺数据库的负向探针按预期失败。该结论不包含真实对话模型的语义质量。

已知限制：

- 迁移只校验**文件**的 checksum，不检测库里已有表的结构漂移。表结构变更要新增迁移文件，不要手工改历史表或历史迁移。
- 没有 down migration；回滚靠新迁移。

## HTTP 接口

当前生产行为如下。已注册业务路径固定按「方法检查 → 认证 → 角色检查 → 内容校验 → 业务处理」执行；不存在由 Header、mode 或配置放行的方式。

| 请求 | 状态码 | 说明 |
| --- | --- | --- |
| `GET /health` | `200` | `{"status":"ok"}` |
| 其他方法请求 `/health` | `405` | 带 `Allow: GET` |
| 未注册路径 | `404` | `NOT_FOUND` |
| 业务路径缺少/非法 Bearer | `401` | `UNAUTHENTICATED`，带 `WWW-Authenticate: Bearer` |
| 角色不足 / 团队被拒 / 文档外发未批准 | `403` | 分别为 `PERMISSION_DENIED` / `TENANT_ACCESS_DENIED` / `MODEL_ACCESS_NOT_APPROVED` |
| 当前身份查询内部故障 | `500` | `INTERNAL_ERROR`，工具复查故障同样分类，已创建 Run 以失败收尾 |
| 已认证业务请求 | `200/201/404/409` 等 | 按资源与幂等状态返回 |
| 方法不符 | `405` | 带 `Allow` |
| JSON POST 的 Content-Type 不符 | `415` | `UNSUPPORTED_MEDIA_TYPE` |
| 无模型时执行请求 | `503` | `MODEL_NOT_CONFIGURED`；认证与查询不受影响 |

所有响应都是 `Content-Type: application/json`，并设置 `Cache-Control: no-store`。每个请求只生成一个 `X-Request-ID`、只写一条结束日志；认证查询在父级剩余预算内最多 5 秒，不重置整请求时间。有未读 body 时关闭连接，避免自动 drain 阻塞响应；无 body 时可复用连接。


### 团队成员管理

仅当前团队 **Admin** 可调用；团队与操作者只来自 Bearer Token，不接受 `tenant_id` 或操作者 ID 参数。所有响应只包含 `user_id`、`username`、`role`、`disabled`。

```bash
# 列表：limit 默认 20、1～100；after_user_id 为上一页返回的游标
curl -s "$BASE/team/members?limit=20" -H "Authorization: Bearer $AGENT_ACCESS_TOKEN"

# 添加已有启用账号
curl -i -X POST "$BASE/team/members" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"user_id":"替换为已有账号 ID","role":"developer"}'

# 修改角色
curl -i -X POST "$BASE/team/members/set-role" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"user_id":"替换为成员 ID","role":"maintainer"}'

# 移除成员
curl -i -X POST "$BASE/team/members/remove" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"user_id":"替换为成员 ID"}'
```

账号 ID 来源：

- 新账号由可信 Owner 用 `cmd/auth-admin create-user` 创建并返回 ID；
- 已有账号可从 `GET /auth/me` 获取自身 ID；
- 不提供全平台账号搜索、注册或邀请接口。

规则：

- `role` 只能是 `viewer`、`developer`、`maintainer`、`admin`；
- 相同角色重复设置成功且不刷新更新时间；
- Admin 不能自降级或自移除；给自己重复设置 Admin 成功；
- 添加接口只添加已有启用账号，已是成员返回 409，不改角色；
- 角色变更在后续请求和工具执行前重新查到的身份中生效，不强制中断已开始的请求；
- 移除成员只删除成员关系，不删除账号、会话、Run 或其他历史数据；其私有资源仍只对其本人可见；
- Owner 的 `auth-admin` 维护/恢复权限不受这些 HTTP 限制；普通 HTTP 操作不会移除最后一个有效 Admin。

### 旧业务组件契约

下面的成功响应和业务错误来自组件回归，当前生产入口在认证与角色检查通过后复用同一套 Handler；不能绕过认证门禁直接调用旧构造路径。

### POST /conversations 与 POST /conversations/{id}/messages

```bash
BASE=${BASE:-http://127.0.0.1:18080}
curl -i -X POST "$BASE/conversations" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"title":"项目排查"}'
# 201 {"request_id":"req_...","id":"conv_...","title":"项目排查","created_at":"...","updated_at":"..."}

CONVERSATION_ID=conv_替换为上一步返回的ID
curl -i -X POST "$BASE/conversations/$CONVERSATION_ID/messages" \
  -H "Authorization: Bearer $AGENT_ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"content":"帮我排查最近的构建失败"}'
# 201 {"request_id":"req_...","id":"msg_...","conversation_id":"conv_...","sequence":1,"role":"user","content":"...","created_at":"..."}
```

错误码：405 `METHOD_NOT_ALLOWED`、415 `UNSUPPORTED_MEDIA_TYPE`、413 `REQUEST_TOO_LARGE`、400 `INVALID_REQUEST`、404 `CONVERSATION_NOT_FOUND`、504 `REQUEST_TIMEOUT`、500 `INTERNAL_ERROR`。客户端取消不写响应，结束日志 `status=0`。

### POST /agent

同步执行一次 Agent 请求，内部是一张 Eino 无环图；`auto` 路径执行分析 → 有界决策 / 只读工具 → 回答。

请求：

```http
POST /agent
Content-Type: application/json

{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}
```

- 请求体上限 **16 KiB**；`question` 去空白后非空、最多 **4000** 字符。
- 只允许精确的 `question` 字段：未知字段、重复 key、`Question` 等大小写变体都会被拒。
- 不接受客户端传入的 request ID；两个 ID 都由服务端用 `crypto/rand` 生成（UUID v4）。

成功响应（200，同时带 `X-Request-ID` 响应头）：

```json
{
  "request_id": "req_82c04a00-8c3f-4bc7-9826-ec1710a2d3e2",
  "run_id": "run_51bbe58d-1376-4d9b-934c-713dbf9a2028",
  "answer": "Asia/Shanghai 当前时间是 2026 年 12 月 1 日 14:16:52（UTC+8）。",
  "tool_calls": [
    {
      "tool_name": "get_current_time",
      "arguments": {"timezone":"Asia/Shanghai"},
      "output": {"timezone":"Asia/Shanghai","current_time":"2026-12-01T14:16:52+08:00"}
    }
  ]
}
```

- `tool_calls` 没有工具时是 `[]`，不是 `null`。
- 不返回 summary、模型名、Token 或耗时。

错误响应（带 `request_id`；进入 Agent 的失败还会带 `run_id`）：

```json
{"request_id":"req_...","run_id":"run_...","error":{"code":"AGENT_FAILED","message":"agent request failed"}}
```

| 场景 | 状态码 | code |
| --- | --- | --- |
| 方法不是 POST | 405 | `METHOD_NOT_ALLOWED` |
| Content-Type 不是 JSON | 415 | `UNSUPPORTED_MEDIA_TYPE` |
| 请求体超过 16 KiB | 413 | `REQUEST_TOO_LARGE` |
| 非法 JSON / 未知或重复字段 / 空或超长 question | 400 | `INVALID_REQUEST` |
| 未配置模型（`LLM_API_KEY` 为空） | 503 | `MODEL_NOT_CONFIGURED` |
| ID 随机源失败 | 500 | `INTERNAL_ERROR` |
| 上游限流 | 429 | `LLM_RATE_LIMITED` |
| Issue 存在但未获外发批准 | 403 | `MODEL_ACCESS_NOT_APPROVED` |
| Issue 查询或存量数据故障 | 500 | `INTERNAL_ERROR` |
| 仓库不存在 / 停用 / 跨团队 | 403 | `PERMISSION_DENIED` |
| 提交未获团队/仓库批准 | 403 | `MODEL_ACCESS_NOT_APPROVED` |
| 仓库查询、目录复查或 Git 读取故障 | 500 | `INTERNAL_ERROR` |
| 日志未获团队/内容哈希批准 | 403 | `MODEL_ACCESS_NOT_APPROVED` |
| 日志查询、行校验或局部预算故障 | 500 | `INTERNAL_ERROR` |
| 团队管理自降级 / 自移除 | 403 | `SELF_MEMBERSHIP_CHANGE_FORBIDDEN` |
| 添加不存在/禁用账号 | 404 | `USER_NOT_AVAILABLE` |
| 目标已是成员 | 409 | `MEMBERSHIP_EXISTS` |
| 目标不是当前团队成员 | 404 | `MEMBERSHIP_NOT_FOUND` |
| 成员写入提交结果不确定 | 500 | `MEMBERSHIP_COMMIT_UNKNOWN` |
| 整请求超时或单次模型超时（含上游 408） | 504 | `REQUEST_TIMEOUT` |
| 其他模型、结构化输出或工具错误 | 502 | `AGENT_FAILED` |

客户端断开时不写响应，只记录一条 `status=0`、`code=REQUEST_CANCELED` 的结束日志。

每个 `/agent` 请求恰好一条结构化结束日志，包含 `request_id`、`run_id`、`status`、`duration_ms`、`tool_call_count`（成功时）与安全分类（`stage`/`op`/`llm_code`/`tool_error`）；不记录问题、答案、Prompt、工具参数或工具结果。

### 真实端到端记录

2026-12-01，配置真实模型后 `curl` 一次（服务端日志与响应 ID 一致）：

```text
$ curl -i http://127.0.0.1:18081/agent -H 'Content-Type: application/json' \
    --data '{"question":"请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。"}'

HTTP/1.1 200 OK
{"request_id":"req_82c04a00-8c3f-4bc7-9826-ec1710a2d3e2","run_id":"run_51bbe58d-1376-4d9b-934c-713dbf9a2028",
 "answer":"Asia/Shanghai 当前时间是 2026 年 12 月 1 日 14:16:52（UTC+8）。",
 "tool_calls":[{"tool_name":"get_current_time","arguments":{"timezone":"Asia/Shanghai"},
                "output":{"timezone":"Asia/Shanghai","current_time":"2026-12-01T14:16:52+08:00"}}]}

# 服务端结束日志
{"level":"INFO","msg":"agent request","status":200,"duration_ms":2836,
 "request_id":"req_82c04a00-...","run_id":"run_51bbe58d-...","tool_call_count":1}
```

上述历史版本未配置 `LLM_API_KEY` 时，`POST /agent` 返回 `503 MODEL_NOT_CONFIGURED`。当前行为是：先要求 Bearer 身份与角色；通过后若模型未配置，执行请求仍返回 `503 MODEL_NOT_CONFIGURED`，查询不受影响。

### HTTP 入口的已知限制

- **handler panic 时日志信息有限**：结束日志写在 `defer` 里，panic 时仍会写出**一条** `status=0`、没有 `code` 的记录，但 panic 原因本身不会进入日志；net/http 负责恢复 panic 并关闭连接。
- **业务长请求退出限制仍未解决**：`HTTP_SHUTDOWN_TIMEOUT` 默认 `10s`，Agent 请求预算默认 15m；仍需注意优雅退出超时，不代表已有执行恢复能力。
- **尚无业务执行并发上限**：登录、角色授权与私有会话隔离已接入；回环监听仍是部署边界，不能把本机验证等同于公网部署或容量验收。

### 请求超时

生产业务请求在认证前建立整请求预算，认证、body 读取和业务共享剩余时间；请求头另受 `HTTP_READ_HEADER_TIMEOUT` 约束。

`AGENT_REQUEST_TIMEOUT` 是单个 `POST /agent` 或创建 Run 的整请求上限，默认 `15m`：覆盖默认配置下 10 次模型调用 × 30s 加 6 次检索 × 90s，并留出余量。所有轮次共享预算，不在每轮重置；显式环境配置和本地 `.env` 的原值仍优先生效。超过后返回 504 并取消在途的模型/工具工作。该上限同时约束**请求体读取**（连接级读超时），慢速上传的 body 不会无限期占住请求。单次模型调用仍受 `LLM_TIMEOUT` 独立约束。普通 Run 收尾使用脱离请求取消、受 `DATABASE_TIMEOUT` 约束的数据库操作。搜索自身超时或 Embedding 429 属于工具失败，返回 `502 AGENT_FAILED`，不是对话模型限流。

会话、消息和 Run 查询及 `POST /runs/{run_id}/reconcile` 不执行 Agent。生产入口用 `DOCUMENT_SEARCH_TIMEOUT` 作为这些请求的整请求上限。核对事务受请求剩余时间和 `DATABASE_TIMEOUT` 两者中更短的期限限制。核对时仅数据库局部超时返回 `500 INTERNAL_ERROR`，提交前整请求到期返回 `504 REQUEST_TIMEOUT`；已尝试提交但结果未知时优先返回 `500 RUN_COMMIT_UNKNOWN`。


## 独立 MCP Server 与 Agent 接入

独立进程提供 MCP 协议入口，固定暴露四个只读研发工具：文档检索、Issue 查询、Git 提交和错误日志。Agent 图中的 `auto` 与 `documents` 路径把文档与 Issue 交给 MCP；Git 和日志虽在 MCP Server 上可用，Agent 本阶段仍走本地。

### 启动

两个进程必须连接同一业务数据库，并使用相同的 `MCP_ADDR` 和 `MCP_JWT_*`。按上方配置生成一次独立 MCP 密钥，在两个终端分别通过受保护的环境变量注入同一份值。不要在每次启动时重新生成。`AUTH_JWT_*` 和模型凭证仅供 API 使用。文档与 Issue 的外发批准由 MCP Server 配置决定；Git/日志的本地 Agent 路径仍由 API 自身配置检查，MCP 路径由 MCP Server 配置检查。MCP Server 还需要可访问同一批已登记仓库的 Git 可执行文件和 Embedding 配置。

终端一（已配置 `DATABASE_URL`、`MCP_JWT_SECRET`、Embedding 和所需工具的批准列表）：

```bash
MCP_ADDR=127.0.0.1:18081 \
env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go run -mod=readonly ./cmd/mcp-server
```

终端二（已配置相同的 `DATABASE_URL`、`MCP_JWT_SECRET`，另配登录和模型凭证）：

```bash
MCP_ADDR=127.0.0.1:18081 \
MCP_CALL_TIMEOUT=120s \
env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go run -mod=readonly ./cmd/server
```

API 配置了模型但 MCP 配置缺失或冲突时，启动在连接数据库前失败；未配置模型时不要求 MCP 配置。

启动顺序：

```text
MCP 配置校验
→ MCP 专用验签器
→ PostgreSQL 连接
→ 0001～0019 迁移
→ IdentityService
→ 文档 Searcher / Issue Reader / Git Reader / ErrorLog Reader
→ 四工具 Executor
→ 监听 MCP_ADDR
```

数据库连接或迁移失败时不会开始监听；SIGINT/SIGTERM 会优雅退出并释放连接池。日志不输出 DSN、密钥或 Token。

### 协议边界

- 端点只有 `POST /mcp`；其它路径返回 404。
- Streamable HTTP，无状态、JSON 响应；不建立 SSE 会话。
- 服务端请求体上限 256 KiB；读取请求体最多 30 秒，认证、协议处理、工具执行和写出响应最多 5 分钟，认证后按 Token 到期继续收紧。参数上限 8 KiB，文档/Issue 结果上限 32 KiB，Git/日志结果上限 64 KiB。
- 客户端限制响应头 32 KiB、响应体 256 KiB，拒绝流式、压缩和重复字段响应。发现响应非法或超限时停止调用；只有明确不支持发现方法或合法的版本协商才允许旧协议初始化。
- 旧协议初始化通知收到已知认证、团队或内部错误时，保留对应的 401、403 或 500 分类。`tools/call` 结果的 `isError` 可省略，提供时必须是布尔值；`null` 等非法值返回 `502 AGENT_FAILED`，不继续回答或保存成功快照。
- SDK 响应经过 512 KiB 有界缓冲：成功结果不变，协议错误仅返回关联 ID、错误码与固定安全文案，不回显参数或原始诊断。
- 已接受的新旧协议均将 HTTP 取消及期限传到工具依赖；断连后不继续无期限执行查询。
- `tools/list` 固定返回 `search_project_docs`、`get_issue`、`list_recent_commits`、`search_error_logs` 四项，参数 Schema 拒绝额外字段。
- 文档只接受 `query`；Issue 只接受 `issue_id`；Git 接受 `repository_id` 和可选 `limit`；日志接受必填时间范围和既有可选筛选。
- Issue 未找到返回 `found=false`；文档/Issue/Git/日志的外发未批准、角色不足和查询故障分别返回稳定错误，不返回正文。

### 鉴权

每个 `/mcp` 请求都必须带：

```http
Authorization: Bearer <MCP JWT>
```

服务端会重新验签并查询当前用户、团队和成员关系；角色不使用登录时快照。API JWT、过期 Token、禁用账号和已移除成员均被拒绝。有效的其他团队 Token 只查询其所属团队，不能读取当前团队资源。

当前阶段**没有**公开 Token 签发接口或 CLI；测试 Token 只能由阶段测试使用 `auth.NewMCPTokenManager(...).Sign(...)` 生成，不能把 MCP 密钥提交到仓库。

四个工具仍要求：

1. 当前团队内资源存在且属于当前团队；Git 仓库还必须已登记、启用并通过目录身份检查；
2. 角色满足：文档/Issue/Git 为 Developer、Maintainer 或 Admin，日志为 Maintainer 或 Admin；
3. 文档、Issue、Git 提交和日志内容已按各自配置批准外发；
4. 查询、内容哈希和外发检查成功；任一 Git 提交或日志行未批准时整批拒绝。

未配置批准列表时 `tools/list` 仍公布静态工具，实际调用未批准内容会失败。MCP 进程不要求 API 登录密钥或对话模型密钥。

### Agent 接入

自动模式工具路由：

| 工具 | 路径 |
| --- | --- |
| `get_current_time` | 本地 |
| `search_project_docs` | MCP Server |
| `get_issue` | MCP Server |
| `list_recent_commits` | 本地 |
| `search_error_logs` | 本地 |

`POST /agent` 和创建 Run 的 `auto` 路径在模型选择文档或 Issue 时连接 MCP；`documents` 路径的固定检索节点也使用同一 MCP 分发器。API 本地 Executor 不再装配文档 Searcher 或 Issue Reader。API 内部签发的 MCP Token 最长有效 5 分钟，且不晚于登录凭证到期。Token 不写入 Run、数据库或日志。

参数校验、身份复查、签发、发现、列目录、工具调用和结果校验共用 `MCP_CALL_TIMEOUT`，默认 `120s`。已有环境或 `.env` 显式设置的 `30s` 不会自动延长，启用文档检索前请检查。父请求仍有效时，凭证到期返回 401，MCP 调用预算耗尽返回 502；父请求超时返回 504。Reader 局部超时按工具分类，不等于父请求超时。

原始目录和 SDK 返回的目录都必须包含唯一且符合本地 Schema 的所选工具，禁止参数头映射。同一次工具决策不刷新目录、不重发工具请求。

MCP 失败不会回退本地文档或 Issue，也不会把远端错误正文作为成功工具结果。新建 Run 走原有 `FinishRun`/`FailRun`，已保存 Run 的 GET 和重放仍只读快照，不调用 MCP。当前没有公开 MCP Token 兑换接口或 Agent MCP Client 配置面板。

### 故障与有限恢复

每次 MCP 工具操作仍创建独立 Transport 和 SDK Session，不复用授权状态或连接池。恢复范围只限**工具调用尚未发出之前**的准备阶段：

```text
连接
→ 协议协商
→ tools 能力检查
→ tools/list
→ 目录校验
```

首次准备遇到明确的拨号拒绝、连接重置、管道关闭或正常响应体意外中断时，释放本次 Session/Transport。仅当剩余预算超过 100 毫秒时，等待 100 毫秒后使用同一 MCP Token 和同一截止时间重新准备一次。等待可取消；重新发现时再次检查身份、能力及所选工具契约。

不恢复：

- 已经进入 `tools/call` 的任何失败
- 普通 404、401/403、429、5xx
- 重定向、压缩、SSE、响应超限
- 协议版本、能力、目录或 Schema 不兼容
- 父请求取消/超时、凭证到期、拨号超时
- 工具业务拒绝、非法结果和 Session 关闭失败

进入 `tools/call` 后，即使只读工具也不自动重放。传输中断且结果未知、明确协议拒绝和非法响应分别分类。SDK 因 `CodeHeaderMismatch` 尝试刷新目录或重发工具时，Transport 仍会拦截第二次 `tools/list`/`tools/call`。

旧会话关闭失败不触发重建，也不覆盖主错误或已校验的结果。关闭期间若凭证或预算到期，仍以到期为准。MCP Server 中断在途工具调用时，当前调用失败；Server 恢复后，后续**新**请求可以重新连接、认证、发现和调用。历史 Run 的 GET 和同键重放只读数据库快照，不访问 MCP。

### 整周验收状态

第五阶段 9 步已完成，[整周复审](z_docs/code_review/week5-overall-review.md)通过，待 Owner 确认。双进程验收覆盖四工具目录、双团队隔离、成员降级与移除、联合查询逐轮证据、文档引用与拒答、Run 收尾与重放、本地工具路由、同址重启和在途中断。

本轮使用真实回环 SDK/HTTP、本机 PostgreSQL `17.12`、pgvector `0.8.7` 和临时 Git 仓库。对话与 Embedding 使用 Fake，未运行真实 Ollama 或对话模型；结论不涵盖真实模型质量、跨机部署、数据库故障切换或旧 Run 透明续跑。

### 未实现

- Agent 的 Git 提交、错误日志路径迁移到 MCP（仍为本地）
- 公开 Token 签发 API、MCP 会话复用、在途工具续跑和事件恢复
- `stdio`、旧版 HTTP+SSE 或任意出站地址
- OAuth、Token 撤销、完整 SSRF 攻防

### 调试与复跑

可从 `cmd/server/mcp_research_integration_test.go` 的 `TestMCPResearchDebugFlow` 调试双进程链路。`auto` 依次检索文档、查询 Issue；`both_teams_success` 对照同编号不同内容的双团队请求；`second_tool_rejected` 验证文档成功后 Issue 被拒绝；`documents` 和 `invalid_evidence` 分别校验引用和非法证据。成员降级与移除、直调 Git 和日志、MCP 停服后的本地工具与历史重放使用同一组进程夹具。无需数据库的 Issue 流程见 `internal/httpapi` 的 `TestMCPAgentDebugFlow`。

正式进程回归使用临时回环端口、合成 Issue 和随机隔离 schema，覆盖缺密钥/数据库不可达/迁移失败、工具发现与查询、团队隔离、角色降级、批准失效、成员移除、API JWT 拒绝及 SIGTERM 退出。可重跑：

```bash
# 先在当前终端安全设置 DATABASE_TEST_URL，指向本机专用测试库。
env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race \
  ./cmd/mcp-server ./internal/mcpserver ./internal/mcpclient ./cmd/server \
  -run 'TestMCP|TestIntegrationIssueLifecycle' -count=1 -v -timeout=3m
```

`cmd/server` 的 `TestMCPRecoveryDebugFlow` 支持独立调试两个分支。`restart` 保持 API 直连并同址重启 MCP；`interrupt` 在文档检索进入 Embedding Fake 后中断 MCP，通过观察代理核对没有重放。两者都验证停服和恢复后历史 Run 的查询与幂等重放，只有代理分支实测 MCP 方法增量。未配置 `DATABASE_TEST_URL` 时数据库用例 Skip，不计通过。无需数据库的回环故障矩阵见 `internal/mcpclient` 的 `TestMCPRecoveryWire` 和 `TestMCPRecoveryBeforeCall`。完整复跑命令见[第五阶段方案](z_docs/plan/week5-stage5-acceptance.md)第 8 节。

## 退出

收到 `SIGINT` 或 `SIGTERM` 后停止接收新请求，最多等待 `HTTP_SHUTDOWN_TIMEOUT` 让在途请求结束，然后退出。

- 正常退出：退出码 `0`。
- 配置加载失败、监听失败（如端口占用）或优雅退出超时：输出错误并以退出码 `1` 退出。

开发时用 `$GO run ./cmd/server` 启动，终端里的 `Ctrl-C`（SIGINT）会正常触发优雅退出。若在脚本里用 `kill -TERM` 终止进程，请对编译后的二进制或 `go run` 的服务子进程发信号：`go run` 的包装进程只处理 SIGINT/SIGQUIT，不转发 SIGTERM，直接杀掉包装进程会留下仍在监听的服务子进程。

## 本地 Embedding 环境

2026-12-03，第 3 周第 1 阶段在本机 ARM64、16 GiB 内存环境安装并实测 Ollama + BGE-M3，并完成下述 PostgreSQL 17 的 pgvector 环境准备。该阶段没有文档业务表；第 2 阶段新增上述三表迁移，第 4 阶段已接入 Agent 并通过总体审查。环境准备与接线验收不代表第三周 RAG 已完成。

| 项目 | 本机实测值 |
| --- | --- |
| Ollama | `0.40.19`，Homebrew formula `0.40.19_1` |
| 模型 | `bge-m3:latest`，566.70M，F16 |
| 模型摘要 | `7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab` |
| 向量维度 | 1024 |
| 服务地址 | `http://127.0.0.1:11434`，实测只监听 IPv4 回环地址 |
| 已验证接口 | `POST /api/embed`、OpenAI 兼容的 `POST /v1/embeddings`，本机调用无需 Key |
| 服务启动方式 | `brew services run ollama`，已启动，但未注册登录自启动 |

启停和检查：

```bash
/opt/homebrew/bin/brew services run ollama
/opt/homebrew/bin/ollama list
/opt/homebrew/bin/ollama ps

# 不使用时停止服务；再次使用时执行上面的 run。
/opt/homebrew/bin/brew services stop ollama
```

服务运行时验证向量输出，仅打印模型名、向量数量及维度：

```bash
curl --noproxy '*' -fsS --max-time 180 http://127.0.0.1:11434/api/embed \
  -H 'Content-Type: application/json' \
  --data '{"model":"bge-m3:latest","input":["如何保证数据库事务原子性？"],"truncate":false}' \
  | /opt/homebrew/bin/python3 -c 'import json,sys; r=json.load(sys.stdin); print(r["model"], len(r["embeddings"]), len(r["embeddings"][0]))'
```

本轮真实验证：3 段非敏感中文文档与 3 个对应问题批量生成 6 条向量，均为 1024 维、数值有限且非零，L2 范数约为 1；三个问题分别将对应文档排在第一位。单条与批量结果余弦相似度为 1，兼容接口也返回相同维度及一致向量。首次批量含模型加载约 2.284 秒，预热后单条约 0.023 秒，仅为一次短样例观测，不是性能基准或 RAG 质量评测。

`ollama ps` 报告本次加载使用 100% GPU、模型 SIZE 约 689 MB；这不是整个进程的实测内存占用。模型元数据最大上下文为 8192，但本次 runner 显示 4096，未验证长输入边界，不能直接把 8192 当作已验收的单段限制。下面的客户端采用字节预算并禁止静默截断，不把字节预算视为 token 上限。`latest` 标签可能变化，客户端每次调用前核对上述摘要，避免不知情地混用模型。

上述环境安装没有修改应用对话模型配置或使用云端 Embedding。对话模型仍是独立配置：Agent 搜索的完整片段会交给配置的对话模型；若使用云端对话模型，这些片段会离开本机，整个 Agent 不能宣称离线。只导入允许发送给该供应商的资料。安装过程中 Homebrew 自动安装/更新了运行依赖，应用的 Go 依赖未改变。

### Embedding 客户端与 smoke

`internal/embedding` 独立封装 Ollama：先通过 `/api/tags` 核对模型名和完整摘要，再调用 `/api/embed`。每批 1～16 条文本、每条最多 8 KiB、整批最多 64 KiB；保留原文，显式设置 `truncate:false`。返回数量、维度、有限数值和非零向量必须全部通过校验，不返回部分批次、不归一化、不重试；禁用代理和重定向，每个成功响应最多读取 2 MiB。

配置优先级沿用“进程环境变量 > 当前目录 `.env` > 默认值”，空环境变量使用默认值，不回退到 `.env`。默认配置为：

| 环境变量 | 默认值 |
| --- | --- |
| `EMBEDDING_BASE_URL` | `http://127.0.0.1:11434`，只允许 HTTP 回环根地址 |
| `EMBEDDING_MODEL` | `bge-m3:latest` |
| `EMBEDDING_MODEL_DIGEST` | 上表中的完整模型摘要 |
| `EMBEDDING_DIMENSIONS` | `1024`，预期返回维度，不请求裁剪 |
| `EMBEDDING_TIMEOUT` | `60s`，两次请求共用的超时预算 |

模型检查和向量生成不是原子操作，调用期间不得修改模型标签的指向。配置加载不联网，非法数值配置仍会使加载失败。MCP Server 启动时通过 Searcher 构造 Embedding 客户端，模型身份、维度或地址不符合检索契约会阻止启动；启动不探测 Ollama，离线只在实际搜索时失败。API 不构造 Searcher，也不直接访问 Ollama。

在项目根目录运行：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/embedding-smoke
```

入口固定使用两段非敏感文本，默认不连接数据库，始终不调用云端对话模型；默认成功只输出 `embedding_ok vectors=2 dimensions=1024`。失败只输出安全错误并非零退出，不打印原文、向量或配置。

2026-12-03，第 3 步实测：在无 `.env` 的临时目录、空进程环境下运行编译后的入口，真实 Ollama 返回两条 1024 维向量并通过客户端校验；故意使用错误摘要时返回 `EMBEDDING_MODEL_MISMATCH`、退出码为 1，属于预期失败验收。自动化测试使用本地 HTTP Fake，覆盖配置优先级和校验、成功统计、摘要不匹配、429、取消、非法参数与输出失败；Fake 不代替此次真实模型验证。

### 真实向量与数据库联合验收

显式添加 `-check-db` 才连接数据库。地址必须为回环 PostgreSQL URL，查询参数只允许单个 `sslmode`、`connect_timeout`；不允许 `PGSERVICE` 覆盖连接，忽略继承的会话参数。目标库须已在 `public` 启用 pgvector `0.8.7`，命令不会安装扩展或执行业务迁移。

```bash
env -u GOROOT DATABASE_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/embedding-smoke -check-db
```

探针使用一条连接、一个事务和一张临时表，通过 `real[]` 参数写入真实向量，再验证数量、维度、逐元素往返、自距离和到首条向量的余弦距离排序。数据库部分共用 `DATABASE_TIMEOUT`；成功和失败均回滚，清理使用独立的 5 秒超时，明确核对临时表已删除后才报告成功。业务表及全局扩展不会被删除或修改。

成功输出：

```text
embedding_ok vectors=2 dimensions=1024
pgvector_ok temporary_table_cleaned=true
```

自动化外部测试需显式开启：

```bash
env -u GOROOT PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./cmd/embedding-smoke -v -count=1
```

未设置 `PGVECTOR_TEST=1` 时这些数据库用例明确 Skip；开启后缺少地址、连接失败或扩展不可用均失败。数据库测试使用确定性 1024 维向量校验距离 0/1/2 及顺序、维度错误、全零向量、取消与截止时间后的清理，并验证 public 对象和扩展保留；入口接线测试使用真实 PostgreSQL + HTTP Fake，不冒充真实模型验证。

2026-12-03，第 4 步真实联合 smoke 已在无 `.env` 的临时目录运行通过：本机 Ollama + BGE-M3 生成两条 1024 维向量，本机 PostgreSQL 17.12 + pgvector 0.8.7 完成临时表验证和清理。显式启用但缺少 `DATABASE_TEST_URL` 的负向探针按预期失败，不是产品回归；未启用的 Skip 不计为数据库验证通过。本阶段仅实现独立验证链路，尚无正式文档表、导入、检索、引用或拒答能力。

第 4 步完整验证：设置上述 `PGVECTOR_TEST=1` 和 `DATABASE_TEST_URL` 后，全量 `go test ./... -count=1`、`go test ./... -race -count=1` 通过；`go vet ./...`、`go build ./...`、`gofmt -l cmd internal` 和 `git diff --check` 通过。验收结束只读核对临时表残留为 0，`public.vector` 仍为 0.8.7。此后四个实施步骤已完成总体审查、经 Owner 确认并提交 `7f182b3`；归档见[第 3 周第 1 阶段](z_docs/plan/week3-stage1-embedding-pgvector-verification.md)。

### 本机 pgvector 环境

第三周第一阶段的第 1 步已完成环境安装与临时表验证：PostgreSQL `17.12 (Homebrew)`，pgvector `0.8.7`；本机 `agent_v2` 和 `agent_v2_test` 均已在 `public` schema 启用扩展。未升级或重启 PostgreSQL，未修改业务表、启动迁移、Compose 或 Go 依赖。

安装使用官方 `v0.8.7` 源码包，SHA-256 为 `cac0b10c360f05b2d521200105ba3697e773d4cd3731f5a915a7e37ebe0bea85`。解压后执行：

```bash
make PG_CONFIG=/opt/homebrew/opt/postgresql@17/bin/pg_config -j2
make PG_CONFIG=/opt/homebrew/opt/postgresql@17/bin/pg_config install
```

动态库安装到 `/opt/homebrew/lib/postgresql@17/vector.dylib`，扩展定义安装到 `/opt/homebrew/share/postgresql@17/extension/`。这是针对 PG17 的源码安装，不由 `brew install pgvector` 管理；Homebrew 升级 PostgreSQL 后需要重新检查扩展文件和加载情况。两个库分别执行过 `CREATE EXTENSION vector WITH SCHEMA public VERSION '0.8.7'`，应用启动和测试不会自动安装扩展。

只读核对示例（测试库将数据库名替换为 `agent_v2_test`）：

```bash
/opt/homebrew/bin/psql 'postgres://localhost:5432/agent_v2?sslmode=disable' \
  -X -v ON_ERROR_STOP=1 \
  -c "SELECT extversion, extnamespace::regnamespace FROM pg_extension WHERE extname='vector';"
```

两个库均通过真实 PostgreSQL 临时表探针：1024 维确定性向量写入与读取一致，余弦距离为预期的 0、1、2 且排序正确，错误维度触发 `22000` 并被拒绝；事务回滚后临时表不存在，全局扩展仍保留。探针断言失败会非零退出，不以打印结果代替断言。

安装后回归：设置本机 `agent_v2_test` 的 `DATABASE_TEST_URL`，执行 `env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1` 通过，包含既有数据库集成及服务重启测试；`git diff --check` 通过。本步骤未修改 Go 代码，未额外执行全量 race、vet 或 build，这些仍属于后续客户端交付的完整验收。

第 1 步的数据库探针使用人工构造向量，只证明本机数据库能力；第 4 步已另行完成上述真实模型与数据库联合验证。未验证 Compose PostgreSQL 16 或其他数据库、模型版本。

## 模型客户端

`internal/llm` 是一个独立的 OpenAI 兼容 Chat Completions 客户端：单次非流式调用、不重试、不跟随重定向、不自行执行工具，也不依赖供应商 SDK。`cmd/llm-smoke` 直接使用它；`cmd/agent-smoke` 和已配置 Key 的 `cmd/server` 通过 Agent 链调用它，工具执行由受控 Runtime 负责。

上游失败被映射为稳定错误码（`llm.Error.Code`），错误文本不含 API Key、请求头和上游响应正文：

| 错误码 | 触发条件 |
| --- | --- |
| `LLM_INVALID_REQUEST` | 本地消息不合法，请求未发出 |
| `LLM_CANCELED` | 调用方取消 Context |
| `LLM_TIMEOUT` | 客户端超时、调用方 Deadline 或上游 408 |
| `LLM_TRANSPORT` | DNS、连接、TLS 或响应体读取中断；错误文本附带去掉 URL 的短原因，例如 `transport failure: connection refused` |
| `LLM_AUTH` | 上游 401、403 |
| `LLM_RATE_LIMITED` | 上游 429 |
| `LLM_UPSTREAM` | 其它非 200 状态（含 3xx、400、404、5xx） |
| `LLM_INVALID_RESPONSE` | 200 但响应超过 1 MiB、JSON 非法、无 choices 或 content 为空 |

手动验证一次真实调用（stdout 只有模型文本，诊断信息走 stderr）：

```bash
$GO run ./cmd/llm-smoke
$GO run ./cmd/llm-smoke -prompt "只回复两个字：成功"
```

未配置 `LLM_API_KEY` 时它在发起网络请求之前就失败，退出码 `1`。

### 真实调用记录

| 日期 | 端点 | 上游返回模型 | 结果 | 端到端耗时 | stdout |
| --- | --- | --- | --- | --- | --- |
| 2026-11-30 | DeepSeek 兼容端点（默认 `LLM_BASE_URL`） | `deepseek-flash` | 成功，退出码 `0` | 0.99s、1.01s（两次实测） | `模型调用成功` |

耗时用 `/usr/bin/time -p` 测量编译后二进制的端到端调用（不含构建）。记录中不含 API Key、Authorization Header 或完整 `.env`。

## 结构化调用链与受控工具循环

`internal/agent` 用一张 Eino `compose.NewGraph` 装配 `auto`、`documents` 和内部 `issue_draft` 三条分支；`auto` 在分析与回答之间插入一个有界决策循环：

```text
Run(question)
  -> prepareAnalysis -> Chat -> parseAnalysis            => TaskAnalysis
  -> ToolLoopRuntime.run                                  <= 有界决策循环
       decision -> Chat -> DecodeToolDecision
         answer   -> 退出循环
         continue -> 不执行工具，下一轮决策
         call_tool-> tool.Executor.Invoke -> 记录 -> 下一轮
  -> prepareAnswer -> Chat -> parseAnswer                 => FinalAnswer
  -> Result{Analysis, Answer, ToolCalls}
```

**调用次数**：无工具成功路径恰好调用模型 **3 次**（分析 + 一次 answer 决策 + 回答）；每次工具调用后多一轮决策。上限是 **6 次工具、8 次决策、10 次模型调用**，达到后强制进入回答，不返回错误。

**只读工具（`internal/tool`）**：

| 工具 | 参数 | 输出 |
| --- | --- | --- |
| `get_current_time` | `{"timezone":"Asia/Shanghai"}`（可省略，默认 UTC；显式空值与非 IANA 的 `Local` 都判非法） | `{"timezone","current_time"}`，RFC3339 |
| `search_project_docs` | `{"query":"Eino"}`（必填，修剪后 1～200 字符） | 当前版本的向量 Top-3，完整正文与来源；团队来自可信身份，不接受模型指定租户/Limit |
| `get_issue` | `{"issue_id":"ISSUE-001"}`（必填，1～64 字节 ASCII） | `{"schema_version":1,"data_source":"seed","found":true/false,"issue":...}`；Issue 含六个业务字段与 `content_hash`，不含租户/时间戳 |
| `list_recent_commits` | `{"repository_id":"app-api","limit":5}`（仓库 ID 必填，limit 默认 5、1～20） | `{"schema_version":1,"data_source":"local_git","repository_id":"...","branch":"main","commits":[{"commit_id","subject","committed_at"}]}`；只含完整 SHA-1、单行标题和 UTC 时间 |
| `search_error_logs` | `{"start_time":"2026-12-01T00:00:00Z","end_time":"2026-12-02T00:00:00Z","service":"auth-api","error_type":"timeout","keyword":"timed out","limit":10}`（时间必填，半开区间≤31 天；limit 默认 10、最多 20） | `{"schema_version":1,"data_source":"seed","logs":[{"log_id","occurred_at","service","error_type","message","content_hash"}]}`；无匹配为 `logs: []` |

可信执行边界：

- 模型只能给出 `ToolDecision`（不可信意图），**执行权在 `Executor`**：名称精确匹配静态白名单，未知名称一律拒绝。
- 工具参数**不假设**经过结构化解码，`Executor` 自己再做一次有界（≤8 KiB）、单 object、无重复 key、无未知字段的严格解码。
- 时间工具保留 2 秒墙钟超时和 4 KiB 输出限制；搜索使用 `DOCUMENT_SEARCH_TIMEOUT`（默认 90s），两者都受整请求预算约束。
- 搜索通过本机 Ollama 和 PostgreSQL 只读查询，返回 `{"documents":[...],"truncated":false}`。每项包含 `document_id`、`version_id`、`sequence`、`heading_path`、`start_byte`、`end_byte`、`start_line`、`end_line`、`content`、`distance`，不返回向量。
- 搜索完整 JSON 上限 32 KiB，超限从末尾删除整条 Chunk 并设置 `truncated=true`；首条仍超限则失败，不截断正文或来源。该标志仅表示字节预算裁剪，不代表数据库是否还有候选。无候选返回空数组，不把错误转换为空结果。
- 搜索参数要求有效 UTF-8，不允许 NUL；仅接受 `query`。失败立即终止 Agent，不回退静态语料。工具 JSON 沿用现有 Run 存储方式，历史结果不迁移；Usage 仍只汇总对话模型 token。
- `get_issue` 参数只接受 `issue_id`；不存在返回 `found:false`，不要求为不存在的编号配置白名单。只有 `seed` 可以按团队、编号和内容哈希匹配白名单；`created` 在查询白名单前直接拒绝，即使有匹配项也不能外发。未批准返回 403 `MODEL_ACCESS_NOT_APPROVED`；数据库或存量数据故障返回 500，不伪装成未找到。未批准正文不进入工具结果、后续模型请求或 Run 快照。
- `list_recent_commits` 的 `repository_id` 必填，不能由模型指定路径或团队；仓库不存在、停用、跨团队统一 403。读取固定 `main` 第一父链，任一提交未获团队/仓库批准则整次 403，不返回部分结果；查库/目录/Git 故障返回 500。工具描述不含任何团队仓库清单。
- `search_error_logs` 只查询当前团队固定样例；时间必填且为半开区间，服务/类别精确过滤，关键词区分大小写字面包含。任一选中日志未获团队/编号/内容哈希批准则整次 403；查库、行校验、哈希或局部预算故障返回 500。工具描述不嵌入团队日志或候选。
- 工具结果作为**不可信数据**进入后续 Prompt，最终回答之后没有任何工具执行路径。

**结构化输出**由 `internal/structuredoutput` 严格解码：64 KiB 上限、只接受单个 JSON object、拒绝未知字段与重复 key、仅做有限的代码围栏规范化（语言标记与内容之间允许没有换行，围栏外不得有其它文字）。

**失败分类**：`ErrInvalidJSON` / `ErrInvalidSemantics` 区分 JSON 与语义问题；外层 `agent.StageError` 标注 `stage`（`analysis`/`tool_decision`/`tool`/`answer`）与 `op`（`model`/`decode`/`execute`，文档问答和草拟另有 `validate`），`errors.Is`/`errors.As` 可穿透到 `llm.Error`、`tool.ErrUnknownTool`/`ErrInvalidArguments`/`ErrToolFailed` 与 Context 错误。

| 类型 | 字段 | 规则 |
| --- | --- | --- |
| `TaskAnalysis` | `summary` | 必填、去空白后非空 |
| `FinalAnswer` | `answer` | 必填、去空白后非空 |
| `ToolDecision` | `action`、`tool_name`、`arguments` | `call_tool` 要求工具名非空且参数为 JSON object；`answer` 与 `continue` 要求无工具名、参数为 null 或省略 |
| `DocumentAnalysis` | `summary`、`search_query` | 文档路径摘要及短查询；Agent 复用 Searcher 的查询规范化，不允许模型选择工具或租户 |
| `DocumentAnswer` | `status`、`answer`、`citations` | 模型只可输出 answered 或 insufficient_evidence；引用三元组由 Agent 匹配本次实际证据，来源坐标由程序补全 |
| `IssueDraft`（仅包内） | `action`、`arguments` | `need_input` 必须省略参数；`propose_issue` 必须带原始对象，按 `create_issue` 规则校验，最多 8 KiB |

结构化解码的已知边界：

- **重复 JSON 键一律拒绝**（`internal/jsonstrict`），包括嵌套的 `arguments`，不会出现 last-wins 静默覆盖。
- **未知字段一律拒绝**：模型多写一个字段就会整条失败。这是「严格契约」的代价，靠提示词约束。
- 只读 Agent 内部不额外限制问题长度；HTTP 入口限制为最多 4000 个字符、请求体最多 16 KiB。包内草拟独立要求有效 UTF-8、无 NUL，去首尾空白后 1～4000 个字符。
- 调试提示：时间工具超时是 **2 秒墙钟时间**，搜索有独立预算；在调试器里停在断点上也会消耗预算，用 Run 模式验证超时行为。

`cmd/server` 使用 `agent.NewWithMCP` 编译一张共享图。时间、Git 和日志使用本地执行器，文档与 Issue 通过 MCP 调用。`/agent` 或创建 Run 时，auto 是否搜索由模型决策；documents 固定搜索一次，不进入工具决策循环，也不在失败后回退 auto。内部 `issue_draft` 分支只产出 `need_input` 或 `approval_required`，不创建审批单、不发号、不写 Issue；只有持久化 Run 的显式 `create_issue` 模式会调用它并进入人工等待。

草拟在调用模型前和交付结果前各复查一次原用户、团队与权限。首次复查失败不调用模型；成功路径只调用一次模型，不检索、不执行工具；末次复查失败丢弃结果和用量。以下用例通过 HTTP Fake 验证真实图的四条路径、授权和并发隔离，不需要模型凭证或数据库：

```bash
$GO test -race ./internal/agent -run '^Test(WorkflowDebugFlow|IssueDraftAuthorization|WorkflowConcurrentIsolation)$' -count=1 -v
```

`agent-smoke` 使用 `agent.New`，只提供本地时间工具。登录身份验证与工具前权限复查仍需数据库；请求搜索或 Issue 会返回未知工具错误，没有内置语料回退。

手动验证（`agent-smoke` 会调用配置的真实对话模型）：

```bash
# 默认问题就会演示工具路径：输出第一行是 tool_calls[0]
$GO run ./cmd/agent-smoke

# 换成不需要工具的问题时，会看到 tool_calls: (none)
$GO run ./cmd/agent-smoke -question "用一句话说明为什么结构化输出便于程序校验"
```

### Issue 测试与 Debug

`internal/httpapi/issue_debug_test.go` 的 `TestIssueAgentDebugFlow` 在同一测试进程中串联真实登录/JWT、Agent、工具身份复查、Issue 查询与批准、Run 保存及幂等重放，适合直接单步调试。需要本机专用测试库，使用随机 schema 并自动清理；对话模型为 Fake，不读取实际 `.env`、不调用真实模型、不改开发库。断点停留仍计入真实 Context 超时，调试长时间暂停后返回超时是预期行为。

```bash
env -u GOROOT GOTOOLCHAIN=local \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/httpapi \
  -run '^TestIssueAgentDebugFlow$' -count=1 -v
```

`cmd/server/issue_integration_test.go` 的 `TestIntegrationIssueLifecycle` 另覆盖真实种子 CLI、两团队四角色、批准失效及重新批准、服务重启、只读/幂等重放、失败 Run、输出断管与日志脱敏。未设置 `DATABASE_TEST_URL` 时这两个用例明确 Skip，不计为数据库验收通过；完整记录见[第四周第三阶段方案](z_docs/plan/week4-stage3-get-issue.md)。

### 真实工具路径记录

2026-12-01，真实模型的一次调用（退出码 `0`，端到端 2.62s，4 次模型调用）：

```text
# question 是人工补记的输入：程序本身只打印 tool_calls、summary、answer 和 configured_model
question: 请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。
tool_calls[0]: name=get_current_time arguments={"timezone":"Asia/Shanghai"} output={"timezone":"Asia/Shanghai","current_time":"2026-12-01T10:10:39+08:00"}
summary: 查询 Asia/Shanghai 当前时间并用一句话告知
answer: Asia/Shanghai 当前时间是 2026-12-01 10:10:39（UTC+08:00）。
configured_model=deepseek-chat          # 配置值，不是上游返回值
```

工具确实执行了一次：参数由模型给出，时间来自工具而不是模型编造。记录中不含 API Key、Authorization Header 或完整 Prompt。

## 验证

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check

# 包含 Store/CLI、认证、业务授权和重启进程验收；真实模型仍需单独显式开关。
# 未设置 DATABASE_TEST_URL 时，其余数据库用例也会 SKIP，不能记为通过。
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 ./...

# 真实认证生命周期及门禁进程验收；只使用测试专用密钥与隔离 schema。
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test ./cmd/server -run '^TestIntegration(AuthenticationLifecycle|AuthorizationGate)$' \
  -race -count=1 -v -timeout=5m
```

`TestIntegrationAuthenticationLifecycle` 使用真实 `auth-admin` 和 `server` 子进程验证两团队、四角色、禁用/移除/恢复、角色变化、同密钥重启与换密钥拒绝；`TestIntegrationAuthorizationGate` 已更新 JWT 夹具及认证路由断言，保留旧业务零写入、模型零调用和日志安全断言。第 19～20 步在本机 PostgreSQL 17.12、pgvector 0.8.7 上通过，不证明其他版本或公网部署。数据库未设置时明确 Skip，不将 Skip 算作通过。

真实服务冒烟（手动启动后）：

```bash
curl -i http://127.0.0.1:18080/health
# 预期 200 {"status":"ok"}
curl -i -X POST http://127.0.0.1:18080/conversations \
  -H 'Content-Type: application/json' -d '{"title":"冒烟"}'
# 预期 401 UNAUTHENTICATED，不创建会话；携带 Developer 以上 Bearer 才会写入。
curl -i http://127.0.0.1:18080/auth/me
# 预期 401 UNAUTHENTICATED；没有提供 Bearer 凭证。
```

## 推进顺序

```text
第 1～8 周：Agent、持久化、RAG、租户、MCP、审批、Worker、配置与部署主线
第 9～14 周：可靠执行、Replay、模型治理、安全、评测、性能与恢复补强
第 15 周：项目冻结、证据、简历与演示
第 16～17 周：岗位投递、模拟面试与反馈补强
```

## 每周验收

每周只有一个主增量，必须同时满足：

1. 能独立运行本周演示。
2. 能解释新增调用链、数据流和失败路径。
3. 能独立完成一个小修改并运行测试。
4. 能在一次集中审查中读完本周 diff。

未达到条件时不进入下一周的新主题。

## 协作约定

具体分工遵循 [`AGENTS.md`](AGENTS.md)：按项目 Owner 当次指令拟方案、实施或审查。一次只推进已授权阶段或步骤；审查不擅自修复，实施不自动提交、推送或进入下一阶段。

## 下一步

第四周第一阶段已完成并提交；第二阶段业务身份、角色授权与私有会话隔离已实现，审查问题已修复并完成回归，等待 Owner 确认，未提交。实际结果、八维度证据与未执行项见[第二阶段方案](z_docs/plan/week4-stage2-business-authorization.md)末尾。研发只读工具及整周验收仍待后续阶段，开发库迁移与历史认领也未自动执行。

串联调试入口是 `internal/httpapi/business_debug_test.go` 中的 `TestBusinessAuthorizationDebugFlow`，可直接在 GoLand Debug。该测试使用真实密码/JWT/登录与 Agent 流程，Store 和对话模型使用确定性 Fake，不证明真实外部服务可用：

```bash
env -u GOROOT GOTOOLCHAIN=local /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/httpapi -run '^TestBusinessAuthorizationDebugFlow$' -count=1 -v
```
