# 第八周第二阶段：配置激活、回滚与 Run 快照

- 基线：`main`，第八周第一阶段提交 `4dcdac0`。
- 本阶段目标：让配置版本可以激活/回滚，并让新 Run 固定配置快照。
- 本阶段共五步；每完成一步停下等待 Owner 确认。

## 1. 目标与非目标

### 1.1 目标

- 增加 `global` 作用域的当前配置激活指针。
- 提供可信本机 `config-admin activate/rollback`，回滚等价于重新激活历史版本。
- 激活或回滚无需重启 API/Worker；新 Run 读取当前激活版本。
- 新 Run 固定配置版本 ID、revision、manifest hash 和模型名；在途、审批等待及恢复中的 Run 不漂移。
- 只有 `model.name` 参与实际模型选择；`config_ref` 和 digest 用于版本校验与快照核对。
- Prompt、Schema、工具和策略正文仍由当前代码提供，本阶段不建设运行时正文替换。

### 1.2 非目标

- 不提供配置管理 UI 或 HTTP 管理 API。
- 不实现多租户配置作用域、灰度发布、发布门禁或多供应商路由。
- 不把 API Key、BaseURL、超时或 Prompt 正文写入数据库。
- 没有激活版本时不自动创建版本；服务可启动，但拒绝新建 Run。
- 不为历史缺失快照的 Run 伪造配置版本。

## 2. 核心契约

- 当前作用域固定为 `global`。
- 激活记录必须引用已存在的不可变 `config_versions`。
- 激活与新 Run 创建使用数据库锁串行化，每个新 Run 获取一个完整且稳定的配置快照。
- `config-admin rollback -version-id <id>` 与再次 `activate` 指定历史版本语义相同。
- `model.name` 是新 Run 的模型名；LLM Base URL、API Key 和超时继续来自环境变量。
- 配置引用、版本、摘要和实际模型名不接受用户请求参数覆盖。

## 3. 数据与调用链

### 3.1 激活

```text
config-admin activate/rollback
  -> 校验版本 ID
  -> Store 锁定目标 config_versions
  -> 原子写入 global 当前激活指针
  -> 返回版本元数据
```

### 3.2 新 Run

```text
读取当前激活版本
  -> 解析并校验 Manifest
  -> 在创建 Run 事务中锁定激活指针
  -> 写入用户消息、Run 配置快照和模型名
  -> 提交
  -> 执行时只使用 Run 自身快照
```

没有激活版本时，查询和配置维护仍可用；同步、异步和写操作新 Run 均返回稳定的配置未激活错误。

## 4. 计划改动

1. 新增 `0020_config_activation.sql`，实现全局激活指针及引用约束；新增 Store 查询/激活方法。
2. 实现 `config-admin activate/rollback`。
3. 为同步和异步 Run 增加配置快照，并接入创建事务。
4. 接入模型名按 Run 快照选择，更新 HTTP 和 Worker 执行链。
5. 扩展异步消息协议、领取核对，集中补齐测试、README 和完整验证。

## 5. 测试与验收

- 激活不存在版本失败；重复激活不产生多余指针。
- 激活/回滚只改变当前指针，不修改不可变版本记录。
- 并发激活最终只有一个完整指针。
- 没有激活版本时新 Run 被拒绝，且不写入消息或 Run。
- 新同步/异步 Run 固定版本 ID、revision、hash 和模型名。
- 激活切换后新 Run 使用新模型；旧 Run 查询、执行和恢复仍使用原快照。
- Stream 与数据库配置快照不一致、版本不存在或摘要不匹配时禁止执行。
- 日志、错误和输出不泄露 Prompt、Question、Answer、工具数据、API Key 或 DSN。
- 阶段末执行普通测试、race、vet、build、gofmt、diff 检查及本机 PostgreSQL 隔离 schema 验收。

## 实施记录

### 第一步：激活指针与 Store 能力

- 新增 `internal/store/migrations/0020_config_activation.sql`：
  - 创建 `global` 作用域的 `config_activation` 当前指针表。
  - 通过外键、检查约束和触发器，保证版本 ID、revision、Manifest hash 与不可变版本一致。
- 新增 `internal/store/config_activation.go`：
  - 提供当前激活指针查询、当前激活版本查询和原子激活方法。
  - 激活事务锁定目标版本和当前指针；重复激活同一版本保持幂等。
- 更新迁移测试，断言第 20 个迁移和 `config_activation` 表存在。

### 第二步：可信本机激活与回滚命令

- 更新 `cmd/config-admin/main.go`：
  - 增加 `config-admin activate -version-id <id>`。
  - 增加 `config-admin rollback -version-id <id>`；其语义等同于重新激活指定历史版本。
  - 两个命令都只接受合法 `cfg_` 版本 ID，复用同一个 Store 事务激活路径。
  - 成功输出仅包含 scope、version ID、revision、Manifest hash、激活时间和维护者，不输出 Manifest 正文或其他敏感数据。
- 本步未改 Run、HTTP、Worker 及异步消息协议。
- 已执行：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w cmd/config-admin/main.go`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./cmd/config-admin -count=1`
  - `git diff --check`

### 第三步：同步与异步 Run 配置快照

- 新增 `internal/store/migrations/0021_run_config_snapshots.sql`：
  - 为 `agent_runs` 增加 `config_version_id`、`config_revision` 和 `config_manifest_hash`。
  - 通过外键、完整性约束和触发器，核对快照版本、revision、Manifest hash 与实际模型名。
  - 历史 Run 允许保持空快照；新增配置驱动 Run 必须写入完整快照。
- 更新 `internal/store/config_activation.go`：
  - 增加 `RunConfigSnapshot`。
  - 同步/异步创建事务使用同一个 PostgreSQL advisory lock 读取当前 `global` 激活版本。
  - 未激活版本时返回 `ErrConfigActivationNotFound`，不写入消息或 Run。
- 更新 `internal/store/runs.go` 和 `internal/store/async_runs.go`：
  - 新同步/异步 Run 的模型名改为使用激活 Manifest 中的 `model.name`。
  - 创建时保存版本 ID、revision 和 Manifest hash；幂等重放读取原有快照。
  - Run 详情读取时恢复并校验配置快照。
- 更新迁移断言：
  - 迁移总数从 20 调整为 21。
  - 增加 `0021_run_config_snapshots.sql` 的嵌入和 PostgreSQL 迁移顺序断言。
- 本步未修改 HTTP 执行链、Worker 核对、Redis Stream 协议或阶段最终测试。
- 已执行：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/store/config_activation.go internal/store/runs.go internal/store/async_runs.go internal/store/store_test.go internal/store/postgres_integration_test.go`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./...`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/store ./cmd/config-admin`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/store ./cmd/config-admin`
  - `git diff --check`
- 未执行本机 PostgreSQL 集成验收：当前未设置 `DATABASE_TEST_URL`。

### 第四步：按 Run 快照选择模型

- 新增 `llm.Client.ChatWithModel`，按调用选择模型名但不修改共享客户端配置。
- Agent 增加带模型的自动、文档和 Issue 草拟入口；工作流状态在所有模型调用节点间传递 Run 快照模型。
- 同步 HTTP Run 使用创建事务返回的 `run.Model`；异步 Worker 使用领取结果中的 `execution.Model`。
- 保留旧 Agent/Worker 入口，兼容非 Run 调用和已有确定性测试替身。
- 已执行：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w` 相关 Go 文件
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/llm ./internal/agent ./internal/httpapi ./internal/queue`
  - `git diff --check`

### 第五步：异步协议、恢复核对与阶段验证

- Stream、Store 领取和恢复核对统一携带并校验 `config_version_id`、`config_revision`、`config_manifest_hash`，防止消息与 Run 配置快照不一致时执行。
- 因新增配置快照字段改变消息字段契约，`schema_version` 升级为字符串 `"2"`；Worker 拒绝旧版本消息，不把旧消息误认为当前协议。
- 补齐 Publisher、Consumer、Worker、Recovery 及 LLM 按调用模型的测试夹具和断言。
- 已执行：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./...`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race ./internal/agent ./internal/llm ./internal/queue ./internal/recovery ./internal/store`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l $(rg --files -g '*.go')`
  - `git diff --check`
- 未执行本机 PostgreSQL 隔离 schema 验收：`DATABASE_TEST_URL` 未设置。

### 阶段复查修正

- 异步发布、领取和恢复读取配置快照列时改为显式处理 NULL；历史缺失快照的 Run 返回无效数据并禁止进入异步执行链，不把数据库扫描错误误报为可执行任务。
- Worker 接口改为强制提供带模型入口，移除沿用启动默认模型的静默回退，确保异步 Run 始终使用自身快照模型。
- 修正后重新执行普通测试、race、vet、build、gofmt 和 `git diff --check`，均通过。
