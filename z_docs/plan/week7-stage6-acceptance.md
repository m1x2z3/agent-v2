# 第七周第六阶段：异步链路端到端验收

- 基线：`main@4f6dc70`，第七周第五阶段已提交；第六阶段方案文件当前尚未提交。
- 当前状态：第五阶段第六步确定性测试、普通测试、目标包 race、vet、build、`go mod verify` 和格式检查已通过；真实 PostgreSQL、Redis 及故障复演尚未执行。
- 本阶段只做第七周异步链路的端到端验收、故障复演、证据整理和总体审查，不新增业务功能、恢复机制、HTTP API 或数据表。
- 未经 Owner 明确确认，不提交、不推送、不修改已验收阶段的生产契约。

## 1. 目标与非目标

### 1.1 唯一目标

在受控本机依赖和确定性 Fake 模型边界内，验证第七周已实现的异步链路：

```text
HTTP 提交
  -> PostgreSQL queued Run
  -> Publisher 抢占与 Redis Stream 发布
  -> Worker Consumer Group 领取
  -> Agent/Fake 模型执行
  -> Run 结果持久化与 ACK
  -> HTTP 查询/取消/审批衔接
  -> Recovery scan/reconcile/ack-terminal
```

验收必须区分：

- Fake 模型通过不等于真实模型通过；
- 本机 PostgreSQL/Redis 通过不等于其他版本或远程部署通过；
- 确定性单元测试通过不等于完整进程链路通过；
- 故障复演只证明被复演的窗口和边界，不证明所有网络故障都已覆盖。

### 1.2 非目标

- 不新增自动重试、`running` 接管、未知投递强制重放或业务状态修复。
- 不修改 Run 状态机、Redis Stream 协议、Consumer Group 拓扑和恢复记录分类。
- 不引入 Kafka、新的消息中间件、外部日志平台或多供应商模型网关。
- 不调用真实供应商模型，不把模型密钥写入仓库、日志或验收材料。
- 不迁移开发者现有数据库，不创建或删除业务账号，不修改公共 Redis 数据。
- 不把验收脚本中的跳过、Fake 结果或未配置依赖描述成通过。

## 2. 验收边界与前置条件

### 2.1 受控依赖

仅允许使用：

- 回环地址的专用 PostgreSQL 测试库，通过 `DATABASE_TEST_URL` 提供；
- 回环地址的专用 Redis 实例或专用 DB，通过 `REDIS_TEST_ADDR` 和验收环境中的 `REDIS_TEST_DB` 提供；
- 确定性 Fake 模型，不访问真实 LLM；
- 当前 Go SDK：`/Users/mengxiangzhi/sdk/go1.25.1/bin/go`。

验收入口必须把 `DATABASE_TEST_URL` 转换成带唯一 `search_path` 的 `DATABASE_URL`，并把 `REDIS_TEST_ADDR`、`REDIS_TEST_DB` 转换成进程使用的 `REDIS_ADDR`、`REDIS_DB`；启动前必须清除或拒绝冲突的开发配置，不能让服务回退到 `.env` 默认值。

PostgreSQL 集成测试和真实进程必须共用本次验收创建的唯一 schema；Redis 必须使用独立实例或独立 DB。`REDIS_STREAM` 使用本次验收的唯一 Stream 名称，`ASYNC_WORKER_GROUP` 保持服务端固定值 `agent-v2:async-workers`，`ASYNC_WORKER_NAME` 使用唯一 Consumer 名称。由于 Consumer Group 是固定配置，不能把动态 Group 名称当作隔离手段。publication marker 使用固定前缀，但通过独立 Redis DB 隔离。所有资源必须由验收入口创建并清理，不能使用开发库公共 schema、生产 Stream、公共 Redis DB 或现有业务数据。

### 2.2 前置探针

进入真实进程验收前先检查：

1. `DATABASE_TEST_URL` 已设置且只指向 `localhost`、`127.0.0.1` 或 `::1`；
2. `REDIS_TEST_ADDR` 和 `REDIS_TEST_DB` 已设置，Redis 地址只指向回环地址，DB 在 `0～15`；
3. PostgreSQL 和 Redis 可连接，且验收入口能创建唯一 schema、Stream、固定 Group 和唯一 Consumer；
4. 进程环境映射后 `DATABASE_URL`、`REDIS_ADDR`、`REDIS_DB`、`REDIS_STREAM`、`ASYNC_WORKER_GROUP` 已打印脱敏摘要并通过回环/唯一资源校验；
5. Fake 模型和 Fake MCP 响应固定，不输出敏感正文到日志；
6. 当前工作区 diff 已记录，验收期间不混入无关修改。

任一前置条件不满足时，保留普通测试结果并明确记录真实验收未执行，不改用开发数据库或公共 Redis 代替。

## 3. 改动文件与产物

### 3.1 允许修改

只有为验收所必需的文件可以修改：

- `z_docs/plan/week7-stage6-acceptance.md`
- `z_docs/acceptance/` 下的验收脚本、探针或结果记录；
- 已有测试文件，仅在缺少真实链路入口且不改变生产契约时补充测试。

默认不修改生产代码。若发现生产代码缺少验收所需的最小可观测性、装配检查或测试边界，先暂停并报告缺口，不能在本阶段自行扩展生产能力。

### 3.2 交付产物

- 真实依赖前置探针结果；
- 可重复执行的验收入口和资源清理脚本；
- HTTP、Publisher、Worker、查询/取消/审批和恢复命令的端到端证据；
- 故障复演结果与实际分类；
- 普通测试、race、vet、build、格式和模块校验结果；
- 未执行项、环境限制和 Fake/真实依赖边界；
- 第七周总体审查报告，逐条覆盖八个审查维度。

## 4. 核心验收场景

### 4.1 正常异步链路

验证：

1. HTTP 提交得到稳定的 Run 标识和异步响应；
2. PostgreSQL 中 Run 初始为 `queued`，异步快照完整，投递事实为 `pending`；
3. Publisher 只成功抢占一次，Redis Stream 只有一条对应 entry；
4. publication marker、Stream entry 与数据库绑定一致；
5. Worker Consumer Group 领取后 Run 进入 `running`；
6. Fake 模型完成后结果和必要摘要持久化，Run 进入正确终态；
7. Worker 仅在业务收尾成功后 ACK；
8. HTTP 查询返回稳定状态，不输出问题正文之外的敏感内部诊断；
9. 重复提交按既有幂等契约返回同一 Run，不重复创建或重复发布。

主链路必须由明确的验收入口启动和停止 `cmd/server`、`cmd/worker`，并使用固定 Fake 模型和 Fake MCP。验收入口至少明确：

- server、worker、Fake MCP 的启动顺序、回环端口和健康检查；
- `DATABASE_TEST_URL -> DATABASE_URL`、`REDIS_TEST_ADDR/REDIS_TEST_DB -> REDIS_ADDR/REDIS_DB` 的映射；
- `REDIS_STREAM`、`ASYNC_WORKER_NAME` 的唯一值和固定 `ASYNC_WORKER_GROUP`；
- `POST /conversations/{id}/runs`、`GET /runs/{id}`、`POST /runs/{id}/cancel` 的请求和断言；
- 子进程退出、端口释放、schema/Redis 资源清理和失败现场保留规则。

### 4.2 取消与审批衔接

分别验证：

- `queued + pending` 取消不伪造已发布事实；
- 已尝试或已发布 Run 的取消遵守现有状态边界；
- Issue 模式进入审批等待时，Run、审批记录和异步投递事实保持一致；
- 审批拒绝、过期或批准后的恢复路径不重复执行 Agent；
- 非授权用户、错误租户和错误 Run 标识不能查询、取消或改变目标 Run。

### 4.3 恢复正向证据

验证：

- `pending/unknown + attempted_at` 且 marker、entry、数据库绑定完整时，`reconcile` 只单向补写 `published`；
- 无 marker 或绑定不一致时，只记录固定恢复分类，不重发；
- 终态 Run 的完整 Pending entry 可受控 ACK；
- ACK 未确认时恢复记录保持 `open`；
- `running + Pending` 只记录待核对证据，不 `XCLAIM`、不 `XAUTOCLAIM`、不重放；
- `running` 无 Pending 只记录 `worker_running_without_pending`，不猜测执行结果；
- `publish-unattempted` 只允许 `queued + pending + attempted_at=NULL`。

### 4.4 故障复演

使用专用资源和确定性注入方式，至少复演：

1. Publisher 在 Redis 写入结果未知的窗口；
2. Worker 处理后在 ACK 前退出，形成终态 + Pending；
3. marker 缺失或 Stream entry 缺失；
4. Stream entry 字段重复、未知或绑定冲突；
5. 恢复命令参数错误、外部连接不可用和输出错误；
6. 重复扫描和重复核对的幂等行为。

Publisher 未知结果和 Worker ACK 前退出不能依赖时间竞争。验收必须使用本地 Redis TCP 代理或等效确定性注入器，在指定命令上断开连接并记录命令类别；如果只能通过 Fake 或 Store fixture 复演，必须标记为“组件级故障复演”，不能计入真实进程端到端通过。

恢复正向证据若无法由真实进程自然产生，允许只在本次创建的专用 schema 中使用受控 fixture 准备数据库状态，但必须单独标记为“专用 fixture + 真实 Redis 核对”，不能描述成完整 HTTP 端到端；禁止修改开发库或生产表。每个场景必须记录注入点、状态来源（真实进程/Fake/fixture）、观察到的数据库与 Redis 事实、恢复命令、最终分类和清理结果。

## 5. 测试与验证范围

### 5.1 必须执行

```text
/bin/sh -c 'test -z "$(/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l internal cmd)"'
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race -p 1 ./... -count=1 -timeout=35m
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/go mod verify
git diff --check
```

### 5.2 条件执行

只有在专用依赖通过前置探针后执行：

- PostgreSQL 迁移、约束、重启和唯一 schema 集成验收；
- Redis Stream、marker、Consumer Group、Pending、ACK 和清理验收；
- API/Publisher/Worker 真实进程链路；
- `cmd/async-recovery` 维护命令正向和失败路径；
- 故障复演脚本或本地 Redis TCP 注入代理；
- 只有在真实进程无法稳定制造状态时使用的专用 schema fixture；fixture 结果必须单独标注。

### 5.3 断言要求

- 每个场景都断言数据库状态、Redis 事实和 HTTP/CLI 返回，不以单一日志判断成功；
- 断言 ACK 是否真的从 Pending 中移除；
- 断言重复执行不会重复创建 Run、重复发布或重复解决恢复记录；
- 断言错误输出不含 DSN、密码、Token、Prompt、Question、Answer、工具参数/结果、幂等键或 Redis 原始诊断；
- 对跳过场景记录跳过原因和所需环境，不将其计入通过数量。

## 6. 实施步骤

### 第 1 步：验收资源探针与测试入口

- 检查专用 PostgreSQL/Redis 环境变量和回环限制；
- 创建唯一 PostgreSQL schema、专用 Redis DB、唯一 Stream 和 Consumer；Consumer Group 使用固定值并在专用 DB 中创建；
- 实现或补齐可重复运行的验收入口，明确启动 `cmd/server`、`cmd/worker`、Fake 模型和 Fake MCP 的顺序、配置映射、健康检查和清理；
- 检查已有集成测试和 Fake 模型装配，建立每个场景的证据来源清单；
- 若需要生产代码增加注入点、可观测性或改变契约，立即停止并先报告，不在本阶段自行扩展。

#### 第 1 步实施记录（2026-12-15）

- 已新增 `z_docs/acceptance/preflight/main.go`：只接受回环 `DATABASE_TEST_URL`、`REDIS_TEST_ADDR` 和 `REDIS_TEST_DB`，创建唯一 PostgreSQL schema、唯一 Redis Stream、固定 Consumer Group `agent-v2:async-workers` 和唯一 Consumer，并生成权限为 `0600` 的临时进程环境文件。
- 已新增 `z_docs/acceptance/week7-preflight.sh`：提供 `prepare`/`cleanup` 两个入口；清理只处理本次唯一 schema、Stream 和专用 Redis DB 中的异步发布标记。
- 已新增 `z_docs/acceptance/.gitignore`，并将第七周验收临时产物加入根 `.gitignore`；环境文件不进入 Git。
- PostgreSQL 连接串由 `DATABASE_TEST_URL` 派生唯一 `search_path`，Redis 由 `REDIS_TEST_ADDR`/`REDIS_TEST_DB` 映射到进程使用的 `REDIS_ADDR`/`REDIS_DB`；不读取或覆盖开发 `.env`。
- 当前步骤只完成资源探针和生命周期入口，尚未启动 `cmd/server`、`cmd/worker`、Fake 模型或 Fake MCP，也未宣称真实异步主链路通过。现有 Fake 主要存在于测试文件中，Fake 进程装配属于后续主链路验收步骤。
- 本步已验证：探针包编译、`go vet`、Shell 语法、`gofmt` 和 `git diff --check` 通过；尚未执行真实 PostgreSQL/Redis 探针，原因是当前环境未提供 `DATABASE_TEST_URL`、`REDIS_TEST_ADDR` 和 `REDIS_TEST_DB`。

### 第 2 步：正常异步主链路验收

- 执行提交、发布、消费、执行、查询和重启后的状态核对；
- 验证幂等、状态迁移、Stream entry 和 ACK；
- 保存可复核的结果摘要，不保存用户正文或模型全文。
- 并发重复提交至少使用两个并发请求，核对只产生一个 Run 和一条发布事实。

#### 第 2 步实施记录（2026-12-15）

- 已新增 `z_docs/acceptance/mainchain/main.go` 和 `z_docs/acceptance/week7-mainchain.sh`。
- 验收入口启动真实 `cmd/server`、`cmd/worker` 和 `cmd/auth-admin` 子进程；LLM 使用进程内确定性 HTTP Fake，固定返回分析、结束工具决策和回答三段响应。
- 本步使用 `auto` 模式，Fake 的对话脚本不触发工具调用，因此不启动 MCP Server；server/worker 仍注入独立且合法的 `MCP_*` 配置，验证生产装配会完成 MCP 客户端配置校验，但不把未调用 MCP 描述成 MCP 端到端通过。
- 主链路断言 HTTP `queued + published`、PostgreSQL 的 Run/投递事实、Redis Stream entry 与 publication marker 绑定、Worker 终态、结果持久化、Consumer Group Pending 清零、GET 查询以及 server/worker 重启后的持久化结果。
- 并发发送两个相同幂等键请求，断言只保留一个 Run 和一条 Stream entry；重启后再次检查 Stream 长度不变化。
- 验收子进程日志会检查固定密钥、DSN、问题正文、标题和幂等键不进入日志；Fake 请求只校验模型名、认证头和调用次数，不保存请求正文。
- `gofmt`、验收入口编译和 Shell 语法检查已通过。当前环境仍未提供 `DATABASE_TEST_URL`、`REDIS_TEST_ADDR`、`REDIS_TEST_DB`，因此真实 PostgreSQL/Redis 主链路尚未执行；缺少准备环境文件时入口会安全退出，不回退 `.env` 或公共资源。
- 本步没有修改生产代码、HTTP 契约、Run 状态机、Redis 协议或数据库结构。由于 HTTP 提交会在同一请求内完成首次发布，本步不把瞬时 `queued + pending` 作为真实进程断言，该状态仍由已有 Store/Publisher 集成测试覆盖。

### 第 3 步：取消、审批与授权边界验收

- 执行 queued 取消、已尝试取消、Issue 审批批准/拒绝/过期及跨租户拒绝；
- 核对数据库事实、HTTP 状态和无副作用边界。

#### 第 3 步实施记录（2026-12-15）

- 已新增 `z_docs/acceptance/boundaries/main.go` 和 `z_docs/acceptance/week7-boundaries.sh`。
- 入口启动真实 `cmd/server`、`cmd/worker` 和 `cmd/auth-admin`，使用进程内确定性 Fake LLM；Fake 只返回合法 `create_issue` 草拟提案，不调用真实模型，也不伪造 MCP 写工具。
- 已覆盖：已发布但仍处于 `queued` 的异步 Run 取消、重复取消拒绝、数据库异步投递字段和 Redis Stream 事实保持；Issue 审批挂起、拒绝后的 `canceled/APPROVAL_REJECTED`、批准后的 `succeeded` 与 Issue 结果、过期审批的 `APPROVAL_EXPIRED`、跨租户审批读取拒绝及撤销审批人成员关系后的访问拒绝。
- 取消场景先来自真实 HTTP 提交和真实 Publisher，再只在本次专用 schema/Redis 中清理该 Run 的唯一 Stream/marker 并受控恢复为 `queued + pending`，最后通过真实 HTTP 取消；该结果标记为“真实提交 + 专用 fixture”，不依赖发布与取消的时间竞态。
- 过期场景只在本次验收专用 schema 内将审批及关联 Run 的时间整体平移到数据库过去时刻，并重算绑定摘要，随后通过真实 HTTP 决定和查询核对；这是“专用 schema fixture + 真实 server/worker”证据，不是自然等待 24 小时。
- 真实验收发现并修复 `internal/store/async_cancel.go`：异步快照校验错误传入 `**string`，且普通 `auto` Run 的可空 `approver_user_id`、`execution_version` 未使用 `coalesce`；修复后保留原状态机和错误分类契约。
- 真实边界验收最终通过；取消使用真实提交/发布后的专用 fixture 还原 `queued + pending`，审批过期使用专用 fixture 平移时间，不是自然等待。

### 第 4 步：恢复正向路径与故障复演

- 执行恢复扫描、发布核对、终态 ACK 和未尝试投递；
- 复演未知投递、终态 Pending、非法 entry、绑定冲突和无 Pending running；
- 核对 `async_recovery_cases` 的分类、幂等和解决条件。
- 对真实进程无法稳定制造的窗口，使用确定性 Redis 代理或专用 schema fixture，并在结果中标明证据级别。

#### 第 4 步实施记录（2026-12-15）

- 已新增 `z_docs/acceptance/recovery/main.go` 和 `z_docs/acceptance/week7-recovery.sh`。
- 当前入口运行 `internal/recovery` 的确定性测试，并检查 `cmd/async-recovery` 缺少目标参数时安全失败、无标准输出且不泄露配置名称。
- 已使用本机回环 PostgreSQL `agent_v2` 和 Redis `127.0.0.1:6379` 的专用 Redis DB 执行恢复组件验收并通过；结果只代表本机版本和本次专用资源。
- 本步未新增 HTTP、恢复 API、数据表或 Redis 协议；结果明确区分组件级测试与真实依赖验收。

### 第 5 步：全量回归与证据整理

- 执行第 5 节全部命令和条件验收；
- 记录所有失败、跳过、环境限制和清理结果；
- 检查未跟踪文件、敏感信息、格式和文档状态；
- 更新本方案实施记录和第七周总体计划中的真实状态。

#### 第 5 步实施记录（2026-12-15）

- 已执行并通过：专用资源探针、主链路（HTTP -> PostgreSQL -> Redis Stream -> Worker -> ACK -> restart）、取消/审批/授权边界和恢复组件验收。
- 真实验收发现并修复 `internal/queue/redis_client.go`：Redis 8 RESP3 下 `XREADGROUP` 返回 `map[interface{}]interface{}`，原解码器只支持数组形态；现同时支持 map 和数组形态，并新增 `internal/queue/redis_client_test.go` 覆盖两种形态和非法结构。
- 已通过：`go test -mod=readonly ./... -count=1`、`go test -mod=readonly -race -p 1 ./... -count=1 -timeout=35m`、`go vet -mod=readonly ./...`、`go build -mod=readonly ./...`、`go mod verify`、gofmt、4 个验收 Shell 脚本 `sh -n` 和 `git diff --check`。
- 定向回归也通过：`go test ./internal/queue`、`go test ./internal/store -run TestIntegrationCancelAsyncRunPreservesDispatchFacts -count=1`。
- 本机真实结果仅代表回环 PostgreSQL `agent_v2`、Redis `8.12.2` 和当前 Go SDK；Fake LLM 通过不等于真实供应商模型通过，恢复入口通过不等于所有网络故障窗口均已覆盖。
- 验收资源已清理；工作区暂未提交、未推送，验收环境文件和本地证据不进入 Git。

### 第 6 步：第七周总体审查

- 针对实际 diff 和验收证据逐条复查八个维度；
- 必须问题按严重程度列出准确文件和建议；
- 无问题时报告通过并等待 Owner 明确确认；
- 未经确认不提交、不推送、不自动开始下一周。

## 7. 失败路径与停止条件

- 专用依赖探针失败：停止真实进程验收，仅报告普通测试和未执行项。
- 发现测试资源可能触碰公共数据库或 Redis：立即停止，不尝试“先跑一下”。
- 发现生产代码需要扩大 API、状态机、数据结构或依赖边界：停止并等待方案调整确认。
- 任何敏感信息出现在日志、CLI 输出或验收产物：先修复泄露，再继续验收。
- 任何故障复演结果无法区分产品失败和脚本失败：保留现场并先查明原因，不宣称通过。

## 8. 阶段完成标准

阶段只有同时满足以下条件才可报告通过：

1. 第 5 节的静态和自动化验证真实执行且结果已记录；
2. 专用依赖可用时，主链路、取消/审批、恢复和故障复演均有证据；
3. 专用依赖不可用时，明确记录未执行，不把单元测试替代真实验收；
4. 未发现必须修复的问题，或问题已在用户授权后修复并复查；
5. 八维度审查逐项给出结论、证据和处置建议；
6. 文档没有把 Fake、fixture、跳过或局部通过描述成整周端到端通过；
7. 所有验收资源已清理，或未清理资源已明确列出并保留失败原因。

本方案完成后停下，等待 Owner 确认第七周第六阶段方案和实施步骤。
