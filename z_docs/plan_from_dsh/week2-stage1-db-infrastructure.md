# 第 2 周第 1 阶段：PostgreSQL 基础设施与迁移

- 阶段日期：2026-12-08～2026-12-14（第 2 周）内的第一个子阶段。
- 状态：方案已拟定，待项目Owner确认后实施。
- 前置状态：第 1 周闭环（`fc1183c`），`cmd/server` 已提供 `/health` 与 `POST /agent`。
- 上游依据：主计划第 2 周交付物「用迁移创建四组核心表」的前置部分——先有可用的连接与迁移机制。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。

## 1. 阶段目标

给服务装上一条稳定、可验证的 PostgreSQL 生命周期：配置 → 连接池 → 迁移 → 启动自检。

```text
cmd/server
  -> config.Load（新增 DATABASE_URL）
  -> db.Open(ctx, cfg.DatabaseURL)     -> pgxpool + Ping
  -> db.Migrate(ctx, pool)             -> schema_migrations + 待执行 SQL
  -> 启动 HTTP（/health、/agent 行为不变）
```

完成标准：

1. `DATABASE_URL` 缺失或非法时，`cmd/server` 在监听端口前失败退出，错误只报配置名与固定描述。
2. 迁移可重复执行：同一版本只应用一次，重复启动是幂等的。
3. 迁移过程使用 advisory lock，两个进程同时启动不会互相踩踏。
4. 连接池在启动时 `Ping`，失败即启动失败；连接池参数有明确默认值。
5. 迁移文件通过 `go:embed` 打进二进制，部署不需要额外文件。
6. 本阶段不新增任何业务表；表结构属于阶段 2。

## 2. 非目标

本阶段不得实现或预留：

- `conversations` / `messages` / `agent_runs` / `tool_calls` 四张表（阶段 2）。
- 任何 Repository、SQL 查询、HTTP 持久化接口（阶段 2、3）。
- `/agent` 的落库与幂等（阶段 4）。
- 会话/消息/run 的查询接口（阶段 5）。
- 迁移回滚、版本降级、多数据库方言、连接池动态调参、读写分离。
- 数据库健康检查进入 `/health` 响应（保持现有契约，不新增字段）。
- 连接重试、熔断、连接泄漏监控、指标。

## 3. 前置环境（必须最先完成）

第 2 周依赖 PostgreSQL，本机当前没有。阶段 1 开始前执行：

```bash
brew install postgresql@17
brew services start postgresql@17
createdb agent_v2
```

- 安装与建库是系统级操作，由项目Owner执行或明确授权后执行；安装过程不属于代码提交范围。
- 连接串：`DATABASE_URL=postgres://localhost:5432/agent_v2?sslmode=disable`（brew 默认当前用户可连）。
- 第 3 周才需要 pgvector，本阶段不安装扩展。

## 4. 文件范围

实现只能新增或修改下列文件；发现必须增加文件时先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `internal/db/db.go` | `Open`：解析连接串、建 pgxpool、Ping、关闭；错误不泄露连接串。 |
| `internal/db/migrate.go` | `Migrate`：读取 `fs.FS` 迁移目录、advisory lock、按版本执行、记录 `schema_migrations`。 |
| `internal/db/migrations/migrations.go` | `go:embed` 声明，导出给调用方的迁移文件系统。 |
| `internal/db/db_test.go` | 连接失败路径、连接串脱敏、pool 关闭。 |
| `internal/db/migrate_test.go` | 幂等、乱序、并发、失败回滚；用 `fstest.MapFS` 注入测试迁移。 |
| `internal/config/config.go` | 新增 `DATABASE_URL`（必填、不回显）与默认连接池上限。 |
| `internal/config/config_test.go` | 新配置的默认值、必填校验、非法值、脱敏。 |
| `cmd/server/main.go` | 启动时 Open + Migrate；失败即退出；关闭时释放连接池。 |
| `.env.example` | 增加 `DATABASE_URL` 与连接池说明。 |
| `README.md` | 启动前置、迁移说明、已知限制。 |

不修改 `internal/agent`、`internal/tool`、`internal/llm`、`internal/structuredoutput`、`internal/jsonstrict`、`internal/httpapi`。

## 5. 依赖

新增唯一直接依赖：`github.com/jackc/pgx/v5`（含 `pgxpool`）。

- 不引入 ORM、查询构建器、迁移框架（如 goose/migrate）；迁移执行器自己写，约 100 行。
- `go.mod` 增加 pgx 及其直接依赖；`go mod tidy` 后必须无变化。

## 6. 配置契约

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DATABASE_URL` | 无（必填） | PostgreSQL 连接串；为空或非法时 `cmd/server` 启动失败。 |
| `DATABASE_MAX_CONNS` | `10` | 连接池最大连接数，必须为正整数。 |

规则：

- 沿用现有「进程环境变量 > `.env` > 默认值」优先级与 `durationValue`/`stringValue` 风格，新增 `intValue`。
- **连接串永不进入错误文本与日志**：解析失败只报 `DATABASE_URL is not a valid connection string`。
- 启动日志只输出主机/端口/库名（从解析结果取，不含 userinfo/query），或干脆只输出 `database=migrated`。
- `cmd/agent-smoke`、`cmd/llm-smoke` 不读 `DATABASE_URL`，行为不变。

## 7. 连接池契约

```go
func Open(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error)
```

- `pgxpool.ParseConfig` → 设置 `MaxConns` → `pgxpool.NewWithConfig` → `Ping`（带 5 秒超时）。
- 任何一步失败都 `Close` 已建资源后返回错误，错误只含固定描述。
- 连接池由 `cmd/server` 持有，退出时 `pool.Close()`（在优雅退出之后）。
- 不做重试；连不上就启动失败，避免半可用状态。

## 8. 迁移契约

```go
func Migrate(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) error
```

- 迁移目录约定：`*.sql`，文件名前缀为递增版本号，如 `0001_core.sql`；本阶段目录里没有业务表文件（阶段 2 加入 `0001_core.sql`）。
- 首次运行创建 `schema_migrations(version int primary key, applied_at timestamptz not null default now())`。
- 执行流程：
  1. `pg_advisory_lock(<固定 key>)`，`defer` 解锁；
  2. 读取已应用版本集合；
  3. 按版本升序、只执行未应用的文件；
  4. 每个文件在**单独事务**里执行 `Exec` + 插入 `schema_migrations`，失败则整体回滚；
  5. 版本号重复或文件名为空时立即报错（迁移目录自身有问题）。
- 不提供 down 迁移；回滚靠新迁移。
- 已应用文件内容变更不检测 checksum（本阶段不引入；阶段 2 视需要再评估）。

## 9. 失败路径

| 场景 | 期望 |
| --- | --- |
| `DATABASE_URL` 为空 | 启动失败，错误只报配置名 |
| `DATABASE_URL` 无法解析 | 启动失败，错误不含原始连接串 |
| PostgreSQL 未启动 / 连不上 | 启动失败，错误为固定描述（不含 dsn） |
| 迁移 SQL 语法错误 | 该迁移事务回滚，进程退出，`schema_migrations` 不新增版本 |
| 两个进程同时启动 | advisory lock 串行化，后者等待后跳过已应用版本 |
| 迁移中途 `ctx` 取消 | 当前迁移回滚，返回 Context 错误 |
| 重复执行迁移 | 无变更，直接返回 nil |
| 优雅退出 | 连接池在 HTTP Shutdown 之后 `Close`，不阻塞退出 |

## 10. 测试范围

### 10.1 不需要数据库

- `internal/db`：连接串解析失败、`maxConns` 非法、pool 为 nil 时的防护。
- 迁移执行器的版本排序、重复版本、空目录、非法文件名——用 `fstest.MapFS` 注入，不连库。
- `internal/config`：`DATABASE_URL` 必填/空值/非法、`DATABASE_MAX_CONNS` 默认与非法值、错误不回显连接串。

### 10.2 需要真实数据库

用 `TEST_DATABASE_URL`（未设置则 `t.Skip`），验证：

1. 首次迁移创建 `schema_migrations` 并应用测试迁移。
2. 第二次迁移幂等（版本数不变）。
3. 并发两个 `Migrate` 不报错、不重复应用。
4. SQL 错误迁移整体回滚（表不存在、版本不写入）。
5. `Open` 成功后可 `Ping`，`Close` 后可再次 `Open`。

真实数据库测试与被跳过的测试必须在汇报里分开列出，不把 skip 说成通过。

### 10.3 手动验证

```bash
# 1) 迁移
DATABASE_URL=postgres://localhost:5432/agent_v2?sslmode=disable \
  env -u GOROOT $GO run ./cmd/server
# 另开终端
psql agent_v2 -c 'select * from schema_migrations;'

# 2) 幂等：重启一次，版本数不变

# 3) 失败路径：DATABASE_URL 指向未启动的端口，进程以非零退出且错误不含 dsn
```

## 11. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" mod tidy
env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
git diff --check

# 有数据库时
TEST_DATABASE_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable \
  env -u GOROOT "$GO" test ./internal/db -count=1 -v
```

## 12. 实施顺序

1. 配置：`DATABASE_URL` + `DATABASE_MAX_CONNS` 与测试（不连库）。
2. `db.Open` 与连接串脱敏测试。
3. `db.Migrate` + `fstest.MapFS` 单测（版本排序、重复、回滚、并发用假执行器？并发必须真实库）。
4. `cmd/server` 装配：Open → Migrate → 启动；退出顺序连接池在后。
5. `.env.example`、README；
6. 本机装 PostgreSQL，跑真实库测试与手动验证；
7. 汇报后停止，等确认再做阶段 2。

## 13. 阶段验收与交付汇报

- 启动前连库 + 迁移，失败即退出且错误不含连接串。
- 迁移幂等、并发安全、失败整体回滚，均有真实库测试。
- 没有任何业务表、Repository 或 HTTP 持久化接口。
- 无新迁移框架、无 ORM；`go.mod` 只增加 pgx。
- 全量测试、vet、race、build 通过；真实库测试实际执行（不是 skip）。
- README 记录启动前置与迁移方式。

交付汇报包含：改动文件、启动时序、迁移执行流程、失败路径、验证结果（真实库测试与跳过项分开）、已知限制。

## 14. 需要项目Owner先确认的三件事

1. **`DATABASE_URL` 必填**：`cmd/server` 没有它就不能启动（/health 也不可用）。如果你希望「没有数据库也能起服务、只是不持久化」，需要在本阶段就引入降级分支，请明确。
2. **连接池上限默认 10**，新增 `DATABASE_MAX_CONNS`；不做动态调参。
3. **本机安装 PostgreSQL 17**：我先给出命令，由你执行；或你授权我在本机执行 `brew install`。
