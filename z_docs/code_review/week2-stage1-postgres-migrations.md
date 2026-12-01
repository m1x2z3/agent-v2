# 第 2 周第 1 阶段代码审查：PostgreSQL 接入与核心表迁移

- 日期：2026-12-01
- 审查对象：当前工作树中的第 2 周第 1 阶段实际改动
- 结论：**需要补齐关键测试后复审。生产代码未发现必须修改的问题；有 1 组必须补齐的测试契约缺口。**

## 1. 阶段与范围

当前阶段：第 2 周第 1 阶段，PostgreSQL 连接池、嵌入迁移、四组核心表和真实服务启动/退出接线。

后续阶段：会话与消息持久化；Run 创建、事务与幂等；真实 Agent 执行与结果落库；查询 API 与重启验收。本阶段没有提前实现这些能力。

改动文件：

- `.env.example`、`compose.yaml`、`README.md`
- `cmd/server/main.go`
- `go.mod`、`go.sum`
- `internal/config/config.go`、`internal/config/config_test.go`
- `internal/store/config.go`、`internal/store/store.go`、`internal/store/migrate.go`
- `internal/store/migrations/0001_core.sql`
- `internal/store/store_test.go`、`internal/store/postgres_integration_test.go`
- 总计划与本阶段方案状态

行为变化：`cmd/server` 现在必须先完成 PostgreSQL Ping 和迁移才监听 HTTP；数据库失败会非零退出。无 LLM Key 不阻止启动，`/health` 仍返回 200，`/agent` 仍返回 503。HTTP 优雅退出后才关闭连接池。两个 smoke 命令不连接数据库。

## 2. 实际验证结果

以下检查均实际执行：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -race -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

结果：全部通过；`gofmt` 无输出，diff 无空白错误。

真实 PostgreSQL 验证不是 Skip，使用本机 Homebrew PostgreSQL 17.12 和独立测试数据库实际执行：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 -v ./internal/store

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=10 ./internal/store
```

结果：建表、重复迁移、并发迁移、SQL 回滚、checksum/name 修改拒绝、核心约束、重新 Open 等用例通过；隔离执行的 10 次 race 重复测试全部通过。

一次与并行人工 advisory-lock 持锁探针同时运行的 `-count=5` 测试出现 10 秒锁等待超时；持锁探针结束后，无其他数据库测试并行时 `-count=10` 全部通过，且数据库中无残留 advisory lock。该次并行结果不冒充通过，也不据此认定生产代码存在锁泄漏。

真实服务验收结果：

- 首次启动完成迁移并监听，`/health` 返回 200。
- 无 LLM Key 时 `/agent` 返回 503 `MODEL_NOT_CONFIGURED`。
- SIGTERM 正常退出；第二次启动成功。
- `schema_migrations` 只有 `0001_core.sql` 一条版本 1 记录，checksum 长度为 64。
- 数据库不可达时进程退出码为 1，HTTP 端口未监听；合成密码 `review_secret` 未出现在输出中。
- 外部设置含合成秘密的 `DATABASE_URL`、`DATABASE_TIMEOUT=17s`、`DATABASE_MAX_CONNS=7` 后，`TestLoadUsesDefaults` 仍通过且未输出秘密。

## 3. 必须修改的问题

### 3.1 方案要求的关键失败路径和约束反例没有全部落实为自动化测试

位置：

- `internal/store/postgres_integration_test.go:264`
- `internal/store/postgres_integration_test.go:302`
- `internal/config/config_test.go:559`

证据与缺口：

1. `TestIntegrationMigrateHonorsCanceledContext` 只使用预先取消的 Context 和空迁移集合，没有进入 advisory lock 等待路径，也没有断言 `errors.Is(err, context.DeadlineExceeded)`。方案 §8.2 第 13 项要求的“锁等待按 deadline 返回、清理后可继续”因此没有回归保护。人工探针已验证当前实现能在持锁冲突时超时，但手工结果不能替代自动化测试。
2. 约束测试只覆盖了跨 tenant message 和非 object `arguments`，没有覆盖跨 tenant `agent_runs`、跨 tenant `tool_calls` 以及非 object `output`。这些都是方案 §8.2 明确列出的多租户外键和 JSON object 反例。
3. 数据库配置测试覆盖了默认值、进程环境覆盖、空值和非法值，但没有直接覆盖三个数据库配置的 `.env` 读取及“进程环境优先于 `.env`”，与方案 §8.1 的测试清单不完全一致。

失败场景：未来如果把事务锁改为会话锁、丢失迁移超时包装、写错复合外键或漏接 `.env` 配置，现有测试可能仍然全绿；多租户隔离和启动失败边界只能在真实故障中暴露。

修改建议：

- 用另一真实连接持有 `pg_advisory_lock(migrateLockKey)`，让 `Migrate` 在短 Timeout 下失败，断言 `DeadlineExceeded`；释放锁后重试成功并正常 Close，以证明没有遗留连接或阻塞。不要使用容易波动的 goroutine 数量断言。
- 增加跨 tenant Run、跨 tenant tool call、非 object `output` 的直接 SQL 拒绝用例；最好检查 PostgreSQL SQLSTATE，避免把非约束错误误当成断言成功。
- 在 `TestDatabaseConfig` 增加三个配置的 `.env` 值及进程环境覆盖断言。
- 重新运行普通全量测试、race、真实 PostgreSQL 集成测试；真实用例不得用 Skip 代替通过。

## 4. 八维度审查

### 4.1 代码规范：通过

证据：`gofmt -l cmd internal` 无输出；包职责和命名清晰，`cmd` 只负责生命周期，`config -> store` 依赖方向正确，迁移与 Schema 文件职责明确。`go vet ./...` 和 `go build ./...` 通过。

处置建议：无必须修改项。

### 4.2 逻辑正确性：通过

证据：`cmd/server/main.go:64-99` 按配置、Agent、Open、Migrate 的顺序启动，失败发生在监听前；`cmd/server/main.go:150-164` 在 HTTP Shutdown 后返回并由 defer 关闭 Store。`internal/store/migrate.go:83-104` 对整个 Migrate 使用统一 Timeout，逐文件独立事务；`0001_core.sql` 的主键、唯一约束、状态约束和默认值与方案一致。

处置建议：无必须修改项。

### 4.3 异常处理：通过

证据：Open 失败关闭 pool；迁移在 Begin、加锁、查询、SQL、版本记录和 Commit 各步骤均返回错误，defer rollback 覆盖未提交事务。Context 错误通过 `%w` 保留，历史 checksum/name 不一致拒绝继续。真实错误 SQL 回滚、锁等待超时和数据库不可达探针均验证了失败路径。

处置建议：无必须修改项。

### 4.4 性能问题：通过

证据：连接数由 `MaxConns` 限界，迁移只 Acquire 一个连接；迁移文件只读取、排序一次，不存在无效循环或重复连接。当前没有业务查询，N+1 不适用。

处置建议：无必须修改项。

### 4.5 并发安全：通过

证据：`pg_advisory_xact_lock` 覆盖版本检查、DDL 和版本记录；同 schema 双 goroutine 真实迁移最终只有一条版本记录，race 检查通过。固定锁会使不同测试 schema 的并发迁移串行，这是当前迁移锁语义，不是数据竞争。并行人工持锁导致的超时符合方案失败契约。

处置建议：按 3.1 增加锁等待自动化回归测试。

### 4.6 安全性：通过

证据：生产错误和 Config 格式化输出不回显 DSN/密码；真实不可达数据库探针未泄露合成密码。Compose 仅绑定 `127.0.0.1`；核心表外键携带 tenant 维度，没有级联删除。真实测试使用唯一 schema，并只删除对应 schema。

处置建议：补齐跨 tenant Run/tool call 的约束反例，防止后续迁移破坏隔离边界。

### 4.7 可维护性：通过

证据：Store 的 pool 与 timeout 为私有字段，没有新增全局连接、公共 DB interface 或提前建设 Repository 抽象；配置、连接、迁移和启动生命周期分层明确。README 记录了当前真实启动依赖和限制。

处置建议：无必须修改项。

### 4.8 可测试性：有问题

证据：现有普通测试和真实集成测试能够实际失败并覆盖主要成功/失败路径，但存在第 3.1 节列出的方案测试缺口，尤其是 advisory lock 等待超时没有自动化覆盖。

处置建议：只补测试，不要求为测试引入 FakePool 或公共 DB interface；完成后复审实际 diff 和真实 PostgreSQL 输出。

## 5. 已知限制

- Docker 当前不可用，因此没有实际启动 `postgres:16-alpine` Compose 服务；真实验证使用的是 Homebrew PostgreSQL 17.12，不能写成已验证 PostgreSQL 16 运行时。
- 本阶段只有 Schema 和迁移，没有会话、消息、Run 或工具记录的业务读写能力。
- 本轮未调用真实模型；模型主链不在本阶段改动范围内，不能据此声称完成新的真实模型验收。

审查完成后停等修改与复审，不自动进入第 2 周第 2 阶段。
