# 第 2 周第 1 阶段：PostgreSQL 接入、启动迁移与核心表

- 阶段日期：第 2 周（2026-12-08～2026-12-14）的第 1 个子阶段。
- 前置状态：第 1 周五个阶段及总体审查均已完成并提交。
- 实现分工：实现模型交付生产代码和测试；本会话只审查实际 diff 并运行验证。
- 本阶段状态：已实现、修复首轮审查问题并提交（`8ca178a`），待复审。
- 参考方案：`z_docs/plan_from_dsh/week2-stage1-db-infrastructure.md`。

## 1. 目标与非目标

### 1.1 唯一目标

把 PostgreSQL 接入真实 `cmd/server` 生命周期：

```text
cmd/server
  -> config.Load
  -> store.Open（配置校验、MaxConns、建池、Ping、Timeout、脱敏）
  -> Store.Migrate（嵌入迁移、事务、advisory lock、checksum）
  -> 开始监听 HTTP
```

首次启动创建 `conversations`、`messages`、`agent_runs`、`tool_calls` 四组核心表；重复启动不重复执行同一迁移。正常退出先停止 HTTP，再关闭数据库连接池。

本阶段完成后只宣称“服务启动时能够连接 PostgreSQL 并完成核心表迁移”，不宣称会话、Run 或 Agent 结果已经落库。

### 1.2 明确的启动行为变化

从本阶段开始：

- PostgreSQL 不可达、DSN 非法或迁移失败时，`cmd/server` 必须在监听端口前非零退出。
- 此时 `/health` 也不可用；不增加无数据库降级分支。
- 服务成功启动后，`/health` 和 `/agent` 的既有 HTTP 契约不变。
- `LLM_API_KEY` 为空仍可启动，前提是 PostgreSQL 可用；此时 `/health` 返回 200、`/agent` 返回 503。
- `cmd/agent-smoke` 和 `cmd/llm-smoke` 不连接数据库，行为不变。

### 1.3 非目标

本阶段不实现：

- Conversation、Message、Run、ToolCall 的 Repository 方法或 HTTP API。
- 创建会话、追加消息、创建 Run、幂等请求处理或 Agent 结果落库。
- 额外的 `cmd/db-migrate` 入口；真实迁移只由 `cmd/server` 启动路径调用。
- 身份认证、JWT 或真实租户；本阶段只建立并约束 `tenant_id`。
- Token 解析、模型执行、工具执行或 Run 状态迁移代码。
- Outbox、Inbox、事件溯源、Checkpoint、租约、异步 Worker。
- pgvector、Embedding、文档表或第 3 周 RAG 能力。
- 通用迁移框架、数据库注册中心、多数据库支持和 Repository 接口层。
- 数据库重试、熔断、动态调参或把数据库状态加入 `/health` 响应。

Store 虽尚未承载业务查询，但连接、迁移和释放已经进入真实服务启动/退出路径，不是仅供未来使用的空包。

## 2. 环境前提与如实验收

方案制定时已实际检查当前环境：

```text
docker compose version -> docker: command not found
psql --version         -> psql: command not found
```

本地 PostgreSQL 16 或 17 均可，选择一种方式即可：

1. **Docker Compose**：使用本阶段交付的 `compose.yaml`。
2. **Homebrew 原生 PostgreSQL**：没有 Docker 时的备选路径，例如：

```bash
brew install postgresql@17
brew services start postgresql@17
createdb agent_v2
```

约束：

- 安装、启动系统服务和建库由项目Owner执行或明确授权后执行；实现模型不得自行安装软件或修改全局环境。
- 原生 PostgreSQL 的当前用户免密连接与 Compose 示例账号不同，通过 `DATABASE_URL` 显式覆盖即可。
- 真实集成测试由 `DATABASE_TEST_URL` 显式开启；未设置时必须 `t.Skip`，普通 `go test ./...` 不强依赖本机数据库。
- **Skip 不等于真实验证通过。** 没有可用 PostgreSQL 时，只能汇报“普通测试完成，真实连接/迁移待验证”，不能确认本阶段完整完成。
- 不为绕过环境缺省访问外部数据库或输出本机其他配置。

## 3. 技术选择与核心契约

### 3.1 驱动与 Store

只新增一个直接依赖：

```text
github.com/jackc/pgx/v5
```

使用 `pgx/v5/pgxpool`，不引入 `lib/pq`、ORM、查询构建器或第三方迁移框架。

`internal/store` 定义：

```go
type Config struct {
    DSN      string
    Timeout  time.Duration
    MaxConns int32
}

// 两种格式化输出都不得包含 DSN，只显示 DSN set/unset、Timeout 和 MaxConns。
func (c Config) String() string
func (c Config) GoString() string

type Store struct {
    // 私有、构造后不可变：*pgxpool.Pool 与 Timeout。
}

func Open(ctx context.Context, cfg Config) (*Store, error)
func (s *Store) Migrate(ctx context.Context) error
func (s *Store) Close()
```

行为契约：

1. DSN 去首尾空白后不能为空；`Timeout > 0`；`MaxConns > 0`。
2. `Open` 复制配置，使用 `pgxpool.ParseConfig`，设置 `MaxConns`，创建池并 Ping。
3. `Open` 和 `Migrate` 分别使用 `Timeout` 包裹本次操作，同时服从调用方 Context 的取消和更早 deadline。
4. Ping 失败必须关闭已创建的 pool 再返回错误。
5. 不把 pool 暴露为全局变量或公共字段；后续 Repository 在同包使用私有 pool。
6. `Close` 在 HTTP 不再处理在途请求后调用，释放全部连接。
7. 不做连接重试；启动失败比半可用状态更明确。
8. 示例 `sslmode=disable` 只用于本地回环 PostgreSQL。生产 TLS 和部署拓扑留到真实部署阶段。

### 3.2 配置

`internal/config.Config` 增加：

```go
Database store.Config
```

依赖方向只能是 `internal/config -> internal/store`，`store` 不得反向导入 `internal/config`。

新增环境变量：

| 环境变量 | 默认值 | 规则 |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://agent_v2:agent_v2_local@127.0.0.1:5432/agent_v2?sslmode=disable` | 本地 Compose 示例；原生 PostgreSQL 通过环境覆盖 |
| `DATABASE_TIMEOUT` | `10s` | 复用 Duration 解析；必须大于 0 |
| `DATABASE_MAX_CONNS` | `10` | 使用有符号 32 位整数解析；必须大于 0 |

规则：

- 沿用“进程环境变量 > `.env` > 默认值”；空字符串使用默认值。
- 保留本地默认 DSN，使 `agent-smoke`/`llm-smoke` 调用 `config.Load` 时不因未配置数据库而失败；它们不会执行 `store.Open`。
- `DATABASE_MAX_CONNS` 使用 `strconv.ParseInt(..., 10, 32)` 或等效方式，拒绝非数字、0、负数和 int32 溢出；不增加其他池参数。
- 示例密码 `agent_v2_local` 是公开、仅限本地的占位值，不是真实秘密。
- `clearConfigEnv` 必须同时清理三个新变量。
- 配置错误、Store 错误和启动日志不得输出完整 DSN、URL password 或原始 malformed DSN。
- `pgxpool.ParseConfig` 错误不能未经检查直接 `%w` 包装后公开；解析失败使用只含 `DATABASE_URL` 配置名的固定描述。
- 连接/Ping 失败保留 open/ping 操作上下文与 Context 分类，但错误文本必须对 DSN 和数据库密码脱敏。

### 3.3 迁移契约

迁移文件：

```text
internal/store/migrations/0001_core.sql
```

通过 `//go:embed migrations/*.sql` 随二进制嵌入，运行时不依赖当前工作目录。

`schema_migrations` 表：

```text
version     bigint PRIMARY KEY
name        text NOT NULL
checksum    text NOT NULL
applied_at  timestamptz NOT NULL DEFAULT now()
```

`Migrate` 行为：

1. 按文件名排序；文件名必须是 `<四位版本>_<名称>.sql`。
2. 拒绝空 SQL、非法文件名、版本 0、重复版本和读取失败。
3. 每个文件在**独立事务**中执行，同一文件的 DDL 与版本记录一起提交或回滚。
4. 事务开始后使用固定常量的 `pg_advisory_xact_lock`，并发启动时串行迁移；锁常量保持稳定，不从 DSN 或随机值生成。
5. 未应用：执行 SQL，插入版本、文件名和 SHA-256 校验和，然后提交。
6. 已应用且名称、checksum 一致：跳过。
7. 已应用但名称或 checksum 不同：报错，禁止静默接受修改后的历史迁移。
8. 某文件失败时，之前文件已经提交的事务不回滚；重跑可继续未应用文件。不宣称所有文件共享一个全局事务。
9. 不提供 down migration、自动改写旧文件或自动修复 checksum。

为便于确定性测试，可让公开方法调用包内私有函数：

```go
func migrate(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration, files fs.FS) error
```

测试用 `fstest.MapFS` 提供迁移内容，事务行为仍由真实 PostgreSQL 验证；不定义 FakePool 或通用 DB 接口。

## 4. 核心表最小 Schema

### 4.1 共同约定

- 使用 `timestamptz`，不保存本地时区文本时间。
- ID 使用 `text`，与现有 `run_<uuid>` / `req_<uuid>` 形式兼容；本阶段不创建公共 ID 包。
- 不使用数据库级工具 allowlist；工具授权仍由 Go 的可信执行边界负责。
- 不添加 DELETE 级联；没有删除业务时默认限制删除。
- 所有业务表都有 `tenant_id`，外键携带 tenant 维度。
- `created_at` 默认 `now()`；后续写入方不得把客户端时间当作可信事实。

### 4.2 `conversations`

字段：

```text
tenant_id   text NOT NULL
id          text NOT NULL
title       text NOT NULL DEFAULT ''
created_at  timestamptz NOT NULL DEFAULT now()
updated_at  timestamptz NOT NULL DEFAULT now()
```

约束与索引：

- `PRIMARY KEY (tenant_id, id)`。
- tenant/id 去空白后非空。
- 索引 `(tenant_id, created_at, id)`。
- 不创建更新时间触发器；下一阶段追加消息时在同事务显式更新 `updated_at`。

### 4.3 `messages`

字段：

```text
tenant_id       text NOT NULL
conversation_id text NOT NULL
id              text NOT NULL
sequence        bigint NOT NULL
role            text NOT NULL
content         text NOT NULL
created_at      timestamptz NOT NULL DEFAULT now()
```

约束与索引：

- `PRIMARY KEY (tenant_id, conversation_id, id)`。
- 外键 `(tenant_id, conversation_id)` 引用 `conversations`。
- `UNIQUE (tenant_id, conversation_id, sequence)`，直接支持会话内顺序查询。
- `sequence > 0`。
- `role IN ('user', 'assistant')`；系统 Prompt 不作为用户消息落库。
- content、各 ID 和 tenant 字段去空白后非空。
- 不用全局自增 ID 代替会话内 sequence；下一阶段在事务中锁会话后分配序号。

### 4.4 `agent_runs`

字段：

```text
tenant_id             text NOT NULL
id                    text NOT NULL
conversation_id       text NOT NULL
user_message_id       text NOT NULL
assistant_message_id  text NULL
request_id            text NOT NULL
idempotency_key       text NOT NULL
status                text NOT NULL
model                 text NOT NULL
analysis_summary      text NULL
error_code            text NULL
error_stage           text NULL
error_op              text NULL
prompt_tokens         bigint NULL
completion_tokens     bigint NULL
total_tokens          bigint NULL
created_at            timestamptz NOT NULL DEFAULT now()
finished_at           timestamptz NULL
```

约束与索引：

- `PRIMARY KEY (tenant_id, id)`。
- 外键 `(tenant_id, conversation_id)` 引用 `conversations`。
- 外键 `(tenant_id, conversation_id, user_message_id)` 引用 `messages`。
- 外键 `(tenant_id, conversation_id, assistant_message_id)` 引用 `messages`。
- `UNIQUE (tenant_id, idempotency_key)`：幂等键按租户唯一，不只按 conversation 唯一。
- `UNIQUE (tenant_id, request_id)`：保存最初创建 Run 的请求 ID，幂等重试不覆盖。
- 索引 `(tenant_id, conversation_id, created_at, id)`。
- `status IN ('running', 'succeeded', 'failed', 'canceled')`；本阶段没有 queued。
- `running` 时 `finished_at IS NULL`，其他状态时 `finished_at IS NOT NULL`。
- `succeeded` 时 `assistant_message_id IS NOT NULL`。
- `failed` / `canceled` 时 `error_code IS NOT NULL`；`running` / `succeeded` 时 `error_code IS NULL`。
- model、request_id、idempotency_key、各 ID 和 tenant 字段去空白后非空。
- Token 字段允许 NULL，非 NULL 时必须 `>= 0`。
- 不保存原始内部错误、API Key、Authorization Header 或完整 Prompt。

### 4.5 `tool_calls`

字段：

```text
tenant_id   text NOT NULL
run_id      text NOT NULL
id          text NOT NULL
sequence    integer NOT NULL
tool_name   text NOT NULL
arguments   jsonb NOT NULL
output      jsonb NOT NULL
created_at  timestamptz NOT NULL DEFAULT now()
```

约束与索引：

- `PRIMARY KEY (tenant_id, run_id, id)`。
- 外键 `(tenant_id, run_id)` 引用 `agent_runs`。
- `UNIQUE (tenant_id, run_id, sequence)`，支持按 Run 和调用顺序查询。
- `sequence > 0`；不把当前 6 次工具预算硬编码进数据库。
- tool_name 去空白后非空。
- arguments/output 的 `jsonb_typeof` 都必须是 `object`。
- 当前表只表示 Agent 能返回的成功工具记录；失败 Run 的部分轨迹等后续有真实执行语义时再处理，不预加失败状态字段。

## 5. 改动文件

只允许新增或修改以下文件；确需增加时先报告：

| 文件 | 责任 |
| --- | --- |
| `go.mod`、`go.sum` | 增加 pgx/v5 及必要间接依赖，执行 `go mod tidy`。 |
| `compose.yaml` | 本地 PostgreSQL 16、回环端口、健康检查和持久卷。 |
| `.env.example` | 三个数据库配置、本地示例及服务启动依赖说明。 |
| `internal/config/config.go` | `Database store.Config`、默认值、Duration 与 int32 解析。 |
| `internal/config/config_test.go` | 默认值、覆盖、空值、非法值、环境清理和脱敏。 |
| `internal/store/config.go` | Store Config、最小校验和脱敏 String/GoString。 |
| `internal/store/store.go` | Open、MaxConns、Ping、Timeout、失败清理、Close 和安全错误。 |
| `internal/store/migrate.go` | 嵌入迁移、排序校验、事务、advisory lock、checksum。 |
| `internal/store/migrations/0001_core.sql` | 四组核心表及约束索引。 |
| `internal/store/store_test.go` | 无数据库的配置、脱敏和迁移文件解析测试。 |
| `internal/store/postgres_integration_test.go` | 显式开启的真实 PostgreSQL 集成测试。 |
| `cmd/server/main.go` | Open → Migrate → Listen；HTTP Shutdown 后 Close。 |
| `README.md` | 本地准备、启动迁移、重复启动、真实测试和当前限制。 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 只更新实际状态，不提前写成已审查或已提交。 |

本阶段不修改 `internal/agent`、`internal/tool`、`internal/llm`、`internal/httpapi`、`internal/structuredoutput` 或 `internal/jsonstrict`。

## 6. `compose.yaml` 契约

只定义一个 `postgres` 服务：

- 镜像：`postgres:16-alpine`。
- 默认数据库、用户、本地占位密码与 `.env.example` DSN 一致。
- 端口只绑定 `127.0.0.1`，默认 5432；不得绑定 `0.0.0.0`。
- 使用 `pg_isready` 健康检查。
- 使用命名卷保存数据；普通 `docker compose down` 不删除卷。
- 不加入 pgvector、Redis、API 容器、初始化业务 SQL 或自动迁移容器。
- README 不把 `down -v` 作为常规命令；清理卷由Owner显式决定。

使用 Homebrew 原生 PostgreSQL 时不执行 Compose，也不需要在仓库增加另一套初始化脚本。

## 7. 启动、退出与失败路径

### 7.1 启动顺序

```text
cmd/server
  -> config.Load
  -> signal.NotifyContext（启动阶段也可取消）
  -> buildAgent（保持无 Key 分支）
  -> store.Open
       -> Config 校验
       -> pgxpool.ParseConfig
       -> 设置 MaxConns
       -> 建池 + 带 Timeout 的 Ping
  -> Store.Migrate
  -> httpapi.NewHandler
  -> ListenAndServe
```

Store Open 成功后立即 `defer Store.Close()`，确保迁移失败、监听失败和正常退出都释放连接池。

### 7.2 退出顺序

```text
SIGINT/SIGTERM
  -> Server.Shutdown（等待在途 HTTP 请求）
  -> run 返回
  -> defer Store.Close
```

不能在 HTTP Shutdown 前关闭 pool，否则后续阶段在途持久化请求会被提前破坏。

### 7.3 必须处理的失败路径

1. DSN 空、Timeout/MaxConns 非正、MaxConns 溢出：联网前失败。
2. malformed DSN：固定错误，不回显原始 DSN 或秘密。
3. PostgreSQL 不可达、认证失败、Ping 超时：关闭 pool，监听前非零退出。
4. 迁移文件非法或为空：执行 SQL 前失败。
5. 迁移 SQL 失败：当前文件事务回滚，不能留下半张表或成功版本记录。
6. 两个服务进程并发启动：advisory lock 串行化，后者等待后跳过；等待超时则明确失败。
7. 重复启动：同版本同 checksum 直接跳过。
8. 历史迁移被修改：checksum mismatch，拒绝继续并关闭 pool。
9. Context 取消或迁移锁等待超时：当前事务回滚，保留 Context 错误判断。
10. 监听失败与优雅退出：都能执行 Store.Close。
11. 日志不得输出 DSN、数据库密码、完整 `.env` 或真实连接配置。

## 8. 测试范围

### 8.1 普通自动化测试（无 PostgreSQL 也运行）

配置：

- 三个数据库配置的默认值、`.env` 覆盖、进程环境优先和空值回退。
- `DATABASE_TIMEOUT` 的合法值、非法格式、0、负数。
- `DATABASE_MAX_CONNS` 的合法值、非数字、0、负数和 int32 溢出。
- `clearConfigEnv` 包含三个新变量；外部环境污染下默认值测试仍通过。
- Config 的 `%v`、`%+v`、`%#v` 不包含测试 DSN 或密码。

Store 纯确定性测试：

- 空 DSN、非正 Timeout、非正 MaxConns 在联网前失败。
- malformed DSN 含 userinfo/query/path 合成秘密时，错误不包含秘密或完整 DSN。
- Config String/GoString 脱敏。
- 迁移排序、非法名称、空 SQL、0 版本、重复版本检测。
- 不通过新建 DB interface 伪造迁移成功。

### 8.2 真实 PostgreSQL 集成测试

仅当 `DATABASE_TEST_URL` 非空时运行；为空时明确 Skip。

为避免误删开发数据：

1. 测试 DSN 只接受回环 PostgreSQL，拒绝对远程数据库执行。
2. 每个测试运行创建唯一 schema，使用安全标识符引用。
3. 将 Store DSN 的 `search_path` 指向该 schema，所有迁移对象落在测试 schema。
4. 关闭 Store 后只 `DROP SCHEMA <唯一 schema> CASCADE`；清理失败必须报告。
5. 不并行共享同一 schema，不 DROP 公共业务表或清空数据库。

至少覆盖：

1. Open + Ping 成功，实际 pool MaxConns 等于配置值。
2. 首次迁移创建 `schema_migrations` 和四组核心表。
3. 重复 Migrate 成功，版本记录仍只有一行。
4. 多 goroutine 对同一新 schema 并发 Migrate，最终只有一个版本记录且所有表可用。
5. 合法 conversation → user message → running Run → succeeded Run + assistant message → tool call 的直接 SQL 样例满足约束。
6. 重复 `(tenant_id, idempotency_key)` 被拒绝。
7. 跨 tenant conversation/message/run 外键组合被拒绝。
8. 非法 status、role、空 content、重复 message/tool sequence 被拒绝。
9. succeeded 无 assistant、failed 无 error_code、running 有 finished_at 等非法组合被拒绝。
10. 非 object arguments/output、负 Token 被拒绝。
11. 用 MapFS 注入错误 SQL，验证事务回滚，无半成品表或版本记录。
12. 已应用版本使用不同 checksum 再迁移，失败且不执行修改后的 SQL。
13. 迁移锁等待/Context 取消按 deadline 返回，不泄漏连接或 goroutine。
14. Store Close 后连接池释放；可以重新 Open 同一大数据库的另一独立 schema。

MapFS 只提供输入；约束、事务和并发结果必须由真实 PostgreSQL 验证。

### 8.3 真实 `cmd/server` 验收

数据库可用后：

```bash
# Compose 路径；原生 PostgreSQL 可跳过。
docker compose up -d --wait postgres

# 终端 1：启动真实服务，启动时应完成 Ping 和迁移。
HTTP_ADDR=127.0.0.1:18080 \
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  run ./cmd/server
```

终端 2：

```bash
curl -i http://127.0.0.1:18080/health
curl -i -X POST http://127.0.0.1:18080/agent \
  -H 'Content-Type: application/json' \
  --data '{"question":"问题"}'
```

无 LLM Key 时应分别得到 200 和 503，证明数据库依赖没有改变既有 HTTP 契约。

停止并重启一次服务，第二次启动应成功且迁移版本数不变。查询：

```bash
docker compose exec postgres psql -U agent_v2 -d agent_v2 \
  -c 'SELECT version, name, length(checksum) FROM schema_migrations;'

docker compose exec postgres psql -U agent_v2 -d agent_v2 -c '\dt'
```

期望：版本 `0001` 只有一条记录，checksum 长度 64，四组核心表存在。原生 PostgreSQL 使用等效本机 `psql` 命令，不打印 DSN/password。

另验证：

- 数据库不可达时服务在配置超时内非零退出，端口未监听，错误不含 DSN 密码。
- 正常 SIGINT/SIGTERM 后 HTTP Shutdown 完成且 Store.Close 执行，无启动/退出错误日志。
- `agent-smoke`、`llm-smoke` 仍只做原配置和模型路径，不尝试连接 PostgreSQL。

## 9. 常规验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" mod tidy
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
git diff --check
```

真实集成测试单独执行并如实记录：

```bash
DATABASE_TEST_URL='postgres://agent_v2:agent_v2_local@127.0.0.1:5432/agent_v2?sslmode=disable' \
env -u GOROOT "$GO" test -race -count=1 -v ./internal/store
```

外部环境反例：

```bash
DATABASE_URL='postgres://user:external_secret@127.0.0.1:5432/other' \
DATABASE_TIMEOUT=17s \
DATABASE_MAX_CONNS=7 \
env -u GOROOT "$GO" test ./internal/config -run '^TestLoadUsesDefaults$' -count=1 -v
```

该命令必须通过，且输出不得打印 `external_secret`。

## 10. 实施步骤

1. 确认 PostgreSQL 环境；不可用时明确真实验证阻塞，不伪造结果。
2. 添加 pgx/v5 与 Store Config，先写三个配置项和脱敏测试。
3. 实现 Open/MaxConns/Ping/Timeout/失败清理，用本地不可达端口验证失败路径。
4. 编写 `0001_core.sql` 与迁移读取测试，再实现事务、advisory lock、checksum。
5. 编写唯一 schema 隔离的真实集成测试，覆盖约束、回滚、重复、并发和取消。
6. 修改 `cmd/server`：启动时 Open/Migrate，任何失败都在监听前返回；退出时先 HTTP Shutdown 后 Close Store。
7. 更新 `.env.example`、`compose.yaml` 和 README，明确数据库是 `cmd/server` 必需依赖，但 smoke 不连接数据库。
8. 执行首次启动、重复重启、数据库不可达和正常退出验收；真实验证未完成时明确写待验证。
9. 执行全部常规与真实集成验证，交付改动文件、Schema、启动/退出时序、失败路径、实际结果、Skip 情况和已知限制。
10. 停下等待本会话审查；不自动进入第 2 阶段，不自行 commit/push。

## 11. 阶段完成标准

只有同时满足以下条件才可确认完整通过：

- `cmd/server` 在监听前完成真实 Ping 与迁移；数据库失败时无降级监听。
- 四组核心表与约束、索引符合方案，迁移嵌入二进制。
- Open/Ping/Migrate 有超时，MaxConns 默认 10 且实际生效，失败清理和脱敏经过测试。
- 首次迁移、重复启动、并发迁移、事务回滚和 checksum mismatch 均由真实 PostgreSQL 验证。
- 退出顺序为 HTTP Shutdown → Store.Close，监听失败和启动失败也释放资源。
- 普通测试不依赖数据库；真实测试未执行时明确标记，不冒充通过。
- `/health`、`/agent` 既有响应契约无回归，smoke 不连接数据库。
- 没有额外迁移命令、ORM、迁移框架或未来功能空包。
- 全量 test/vet/race/build/gofmt/diff 检查通过，README 与实际结果一致。
