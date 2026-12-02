# 第 2 周第 3 阶段审查：Run 创建、事务与幂等

- 日期：2026-12-02
- 审查对象：当前工作树中第 2 周第 3 阶段全部生产代码、测试、生产接线与文档改动
- 结论：**审查通过，没有发现必须修改的问题。**

## 1. 当前阶段与剩余阶段

当前阶段：第 2 周第 3 阶段，Run 创建、事务与幂等。

剩余阶段：

1. 第 4 阶段：接入真实 Agent 执行与结果落库。
2. 第 5 阶段：查询 API 与重启验收。

本阶段只创建用户消息和 `running` Run，没有提前实现 Agent/LLM/Tool 执行、Assistant 消息、Run 收尾、查询 API、Outbox、Worker、新表或新迁移。

## 2. 改动文件与方案一致性

实际改动均在阶段方案允许范围内：

- 新增 `internal/store/runs.go`、`runs_test.go`、`runs_integration_test.go`。
- 修改 `internal/store/conversations.go`，抽取包内私有 `appendMessageTx`，供两个真实写入方复用。
- 新增 `internal/httpapi/runs.go`、`runs_test.go`。
- 修改 `internal/httpapi/conversations.go`、`handler.go`、`agent.go`，接入固定会话子资源路由和 `HandlerConfig`。
- 调整 `internal/httpapi/conversations_test.go`、`handler_test.go`、`agent_test.go`，扩展确定性 Fake 并适配构造参数。
- 修改 `cmd/server/main.go`，传入真实 Store、两个 Timeout 和服务端 Model。
- 更新 README、阶段方案和总计划状态。

没有修改数据库 Schema、迁移、依赖、ID 生成实现或 `/agent` 请求/响应契约。`agent.go` 的变化仅为从 `HandlerConfig` 读取原有 Agent Timeout，行为不变。

## 3. 行为变化

新增：

```text
POST /conversations/{conversation_id}/runs
Idempotency-Key: <1～128 字节可见 ASCII>

{"question":"..."}
```

- 首次创建返回 201，`created=true`，一个事务写入 user 消息和 running Run。
- 同 tenant、同 key、同会话、同规范化问题重放返回 200，`created=false`，保留原 Run/Message ID、original request ID、Model 和 created_at。
- 当前 HTTP request ID 每次更新，并与 `X-Request-ID` 一致；不会覆盖原 request ID。
- 同 key 换问题或换会话返回 409 `IDEMPOTENCY_CONFLICT`，不留下部分写入。
- 其他唯一约束冲突不会被误判为幂等成功。
- 无 LLM API Key 也能创建 Run；本阶段不执行模型。
- `/agent` 仍不调用 StartRun，无 Key 时仍返回 503。

## 4. 核心实现核对

### 4.1 事务原子性

`internal/store/runs.go:84-172` 在一个事务内完成：锁会话、查询幂等记录、追加用户消息、插入 running Run、提交。任一步失败都会回滚，不会留下孤立消息或只更新会话时间。

`internal/store/conversations.go:176-240` 的 `appendMessageTx` 保持 UPDATE 父行锁、`MAX(sequence)+1` 和 INSERT 的既有顺序，没有开启嵌套事务或向 HTTP 暴露事务。

### 4.2 幂等比较与原值保留

`internal/store/runs.go:108-122` 通过 Run JOIN 原 user message，比较 ConversationID 和规范化 Question；候选 Run/Message/Request ID 与当前 Model 不参与比较。重放直接返回数据库原记录，不调用追加消息 helper。

`internal/httpapi/runs.go:155-172` 只有 Store 成功后才采用其返回的 Run ID；响应区分当前 request ID 和 original request ID，并显式输出 `created` true/false。

### 4.3 唯一约束兜底

`internal/store/runs.go:156-165`、`179-190`、`220-227` 只识别 SQLSTATE 23505 且 constraint 为 `agent_runs_idempotency_unique` 的错误。失败事务先回滚，再使用同一操作 Context 重查一次；重查仍比较会话和问题，没有循环重试。Run 主键、request ID 等其他唯一冲突走安全失败。

## 5. 实际验证结果

### 5.1 普通测试与静态检查

实际执行：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

结果：全部通过；gofmt 无输出，diff 无空白错误。

### 5.2 真实 PostgreSQL 全量 race

实际执行：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 ./...
```

结果：全部包通过，真实集成测试实际执行，没有 Skip。覆盖成功、重放、问题/会话冲突、不同 key、request ID 冲突回滚、重复消息 ID 回滚、双租户隔离、行锁超时、预取消，以及同会话同 key/不同 key 和跨会话同 key 并发。

独立后台审查还重复执行了相关并发测试 30 次，未发现失败；本审查自身也完整执行了上述全量 race，而不是只依赖后台结论。

### 5.3 真实服务与重启验收

使用真实 `cmd/server`、本机 PostgreSQL、空 LLM API Key 启动服务。完整验收结果：

```text
首次创建                  -> 201，created=true
同 key 同问题重放         -> 200，created=false
同 key 换问题             -> 409 IDEMPOTENCY_CONFLICT
同 key 换会话             -> 409 IDEMPOTENCY_CONFLICT
不同 key 同问题           -> 201，新 Run
缺少 Idempotency-Key      -> 400 INVALID_REQUEST
无 Key 的 /agent          -> 503 MODEL_NOT_CONFIGURED
服务重启后再次重放        -> 200，created=false
```

首次与重放的 Run/Message ID、original request ID、Model、created_at 完全一致；当前 request ID 和响应头更新。重启后仍返回同一原 Run，证明幂等来自数据库而非内存 Map。

SQL 核对结果 `2|2|1,2|1|0` 依次表示：

- 目标会话有 2 个 Run（两个不同 key）。
- 目标会话有 2 条用户消息。
- 消息 sequence 为 `1,2`。
- 原 Run 的 original request ID 保持首次值。
- 发生冲突的另一个会话有 0 条消息。

上述 SQL 查询在 `/agent` 请求之后执行，因此 2 个 Run 也确认该请求没有额外落库。两次服务均由 SIGTERM 正常退出。

验收脚本最初两次因脚本自身误读会话响应字段、按大小写敏感方式读取响应头而中止；修正探针后从首次创建开始完整重跑并全部通过，不是产品请求失败。

### 5.4 日志核对

真实日志显示：

- 创建和重放记录的是同一个持久化原 Run ID。
- 409 冲突日志没有 `run_id`，不会把本次候选 ID 记录成真实 Run。
- 日志不包含 Question、Idempotency-Key、数据库 DSN 或原始 PostgreSQL 错误。
- `/agent` 无 Key 日志保持原稳定错误码。

## 6. 八维度审查

### 6.1 代码规范：通过

证据：gofmt、vet、build 和 diff 检查通过；新增文件职责与方案一致，Run Store、HTTP DTO/校验、路由和构造配置分层明确，没有越界修改迁移或依赖。

处置建议：无必须修改项。

### 6.2 逻辑正确性：通过

证据：`internal/store/runs.go:63-172` 的创建/重放分支和事务顺序正确；`internal/httpapi/runs.go:140-172` 正确使用 Store 原返回值。真实 HTTP、SQL 和重启结果均符合 201/200/409、原值保留和零部分写入契约。

处置建议：无必须修改项。

### 6.3 异常处理：通过

证据：`internal/store/runs.go:156-190` 对目标唯一约束有界处理，其他错误安全失败；`internal/httpapi/runs.go:175-199` 分别映射取消、deadline、未找到、幂等冲突、非法输入和内部错误。普通及真实回滚/超时/取消测试通过。

处置建议：无必须修改项。

### 6.4 性能问题：通过

证据：每次 StartRun 只有一次有界事务，已有 Run 按 `(tenant_id,idempotency_key)` 唯一索引查询；冲突最多重查一次，没有 N+1、无界重试、模型调用或额外后台任务。请求体和字段长度均有上限。

处置建议：无必须修改项。

### 6.5 并发安全：通过

证据：同会话先锁父行，跨会话竞争由数据库唯一约束最终兜底；真实 20 路同 key 测试只有一个 created=true 和一条消息，20 路不同 key 得到连续 1～20，跨会话同 key 只有一个成功。全量 race 通过，HTTP Fake 的共享记录由 Mutex 保护。

处置建议：无必须修改项。

### 6.6 安全性：通过

证据：SQL 全部参数化，Store 显式接收 tenant，HTTP 固定 local tenant；Idempotency-Key 和 Question 双层校验有效。成功响应不返回 Question/key，错误不携带原始值，真实日志未泄露敏感输入；跨 tenant Store 测试和冲突无写入验证通过。

处置建议：无必须修改项。

### 6.7 可维护性：通过

证据：`persistenceStore` 仅含三个真实方法；`appendMessageTx` 是两个现有写入方复用的包内私有 helper；`HandlerConfig` 只收敛三个现有运行参数。没有引入通用 Tx、Service 框架、注册中心或提前设计后续能力。

处置建议：无必须修改项。

### 6.8 可测试性：通过

证据：普通 Store/HTTP 测试使用无 pool 和确定性 Fake，覆盖严格 JSON、输入边界、ID 失败、错误映射、deadline、取消、真实 TCP 未消费 body 和日志；真实 PostgreSQL 测试直接检查事务、并发、约束与数据库副作用。测试断言检查具体状态、哨兵、ID、sequence 和行数，能够真实失败；本轮普通及真实测试均实际执行通过。

处置建议：无必须修改项。

## 7. 审查发现

**必须修改问题：无。**

按用户要求，不列出不影响本阶段正确性、安全边界和验收的轻微问题。

## 8. 已知限制

- 真实数据库验证使用本机 PostgreSQL 17.12；本轮没有启动 Compose PostgreSQL 16。
- 本阶段不调用真实模型，这是明确的阶段边界；创建成功的 Run 会保持 running，执行与收尾属于第 4 阶段。
- 真实服务验收在本机 `agent_v2` 数据库写入了验收会话、消息和 Run；自动化集成测试仍使用唯一临时 schema 并清理。
- 当前没有 GET/List API、自动执行或重启恢复 running Run 的能力，本审查未将这些后续能力描述为已完成。

审查完成，停等用户确认；不自动提交或进入第 4 阶段。
