# 第 2 周第 2 阶段：Repository 与事务

- 阶段日期：第 2 周（2026-12-08～2026-12-14）的第 2 个子阶段。
- 前置状态：第 2 周第 1 阶段已提交 `8ca178a`（PostgreSQL 连接池、嵌入迁移、四张核心表、`cmd/server` 启动接线）。
- 上游依据：主计划第 2 周交付物「实现创建会话、追加消息、创建 Run、查询 Run 的 API」的存储层；本周后续阶段的 HTTP、Agent 落库都建立在本阶段之上。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。
- 本阶段状态：方案已拟，待项目Owner确认。

## 1. 阶段目标

把第 1 阶段建好的四张表变成**唯一可信的业务写入路径**：会话、消息、Run、ToolCall 的创建与查询，全部经由 `internal/store` 的方法完成，事务边界明确，失败不写半条数据。

```text
cmd/server（本阶段不接新路由）
  -> httpapi / agent（后续阶段）
       -> store.CreateConversation / AppendMessage
       -> store.StartRun（幂等）
       -> store.FinishRun / FailRun（一个事务）
       -> store.GetRun / ListMessages / ListRuns
```

完成标准：

1. 一次「用户消息 + Run」写入在同一个事务里，要么都成功，要么都不写。
2. 一次「Run 收尾 + assistant 消息 + 工具记录」在同一个事务里。
3. 同一 `(tenant_id, idempotency_key)` 重复创建 Run 返回**同一条** Run，不重复插入消息、不覆盖原 `request_id`。
4. 消息在会话内 `sequence` 连续且不重复；并发追加不会拿到同一个序号。
5. 所有查询按 `tenant_id` 过滤；跨租户读写不可见。
6. 找不到、幂等冲突、状态不允许时返回可判定的错误，供后续 HTTP 层映射。

## 2. 非目标

本阶段不实现：

- 任何 HTTP 路由（会话/消息/Run 的接口属于第 3 阶段）。
- `POST /agent` 落库、`Idempotency-Key` 请求头解析、Agent 执行与持久化的接线（第 4 阶段）。
- 查询 API 与重启演示（第 5 阶段）。
- 真实身份、JWT、租户切换；本阶段只有配置里的固定租户。
- Outbox、异步 Worker、事件溯源、软删除、分页游标协议、缓存、连接池调优。
- 通用 `DB` 接口或 FakePool：测试继续用真实 PostgreSQL + 唯一 schema。
- 失败 Run 的部分工具轨迹（`tool_calls` 只记录成功 Run 的工具调用，与第 1 阶段表注释一致）。

## 3. 核心决策（需要项目Owner确认）

### 3.1 固定租户标识

主计划要求「当前先使用固定本地租户标识，为第 4 周真实身份接入保留 `tenant_id`」。

- 新增环境变量 `TENANT_ID`，默认 `local`，去空白后不能为空。
- `config.Config` 的 `Database` 增加 `TenantID` 字段（`store.Config.TenantID`），由 `config.Load` 填入。
- Repository 的所有读写都使用 `Store.tenantID`；不暴露「切换租户」的入口。
- 第 4 周接入真实身份时，把租户改为请求级参数，替换这里的固定值。

### 3.2 ID 生成

会话、消息、Run、ToolCall 都需要 ID，且要满足表约束（`text`、非空）。

- 现状：`internal/httpapi/ids.go` 已有 UUID v4 生成（`req_` / `run_` 前缀），带随机源注入以便测试。
- 新增 `internal/idgen` 包：`New(prefix string) (string, error)`、`NewWithReader(prefix string, r io.Reader) (string, error)`，格式与现有实现一致（RFC 4122 v4、小写）。
- `internal/httpapi/ids.go` 改为委托 `idgen`，行为与测试不变（这属于「第二个真实使用方」出现后的去重，不是提前抽象）。
- 前缀约定：`conv_`、`msg_`、`run_`、`tc_`。Run 的 ID 仍由服务端生成，客户端不可指定。

### 3.3 事务边界：两个组合方法，而不是通用 `WithTx`

不向 HTTP 层暴露「开事务」能力，避免调用方自己拼事务。改为两个事务性方法：

```go
// StartRun 在一个事务里：锁会话 -> 分配 user 消息序号 -> 插入消息 -> 插入 running Run。
// 幂等键重复时返回已存在的 Run 与 created=false，不插入任何新行。
func (s *Store) StartRun(ctx context.Context, in StartRunInput) (Run, bool, error)

// FinishRun 在一个事务里：锁 Run -> 插入 assistant 消息 -> 更新 Run 为 succeeded
// -> 写入工具记录（按顺序）。
func (s *Store) FinishRun(ctx context.Context, in FinishRunInput) (Run, error)

// FailRun 在一个事务里：锁 Run -> 更新为 failed/canceled 并写错误分类。
func (s *Store) FailRun(ctx context.Context, in FailRunInput) (Run, error)
```

理由：第 4 阶段需要的正是「消息 + Run」和「Run + 助手消息 + 工具」这两个原子单元；通用 `WithTx` 会把事务管理泄漏给上层，且容易写出嵌套事务。

### 3.4 工具记录只在成功 Run 写入

`tool_calls` 表当前只表示 Agent 能返回的成功工具记录（第 1 阶段方案 §4.5）。`FailRun` 不写工具记录；失败 Run 的轨迹等后续有真实执行语义时再加字段与写入方。

## 4. 改动文件

只允许新增或修改以下文件；确需增加时先报告。

| 文件 | 责任 |
| --- | --- |
| `internal/store/config.go` | `Config` 增加 `TenantID`，校验非空；String/GoString 不变（不含 DSN）。 |
| `internal/store/types.go` | `Conversation`、`Message`、`Run`、`ToolCall` 结构体。 |
| `internal/store/errors.go` | `ErrNotFound`、`ErrRunNotRunning`、`ErrInvalidInput` 等哨兵与错误映射。 |
| `internal/store/conversations.go` | `CreateConversation`、`GetConversation`。 |
| `internal/store/messages.go` | `AppendMessage`、`ListMessages`、内部 `appendMessageTx`。 |
| `internal/store/runs.go` | `StartRun`、`FinishRun`、`FailRun`、`GetRun`、`ListRuns`。 |
| `internal/store/toolcalls.go` | `ListToolCalls`、内部批量插入。 |
| `internal/store/tx.go` | 私有辅助：开事务、按 `cfg.Timeout` 包裹、map pg 错误、分配序号。 |
| `internal/store/repository_integration_test.go` | 唯一 schema 隔离的真实 PostgreSQL 用例。 |
| `internal/store/repository_test.go` | 无数据库的输入校验、错误映射、ID 前缀等确定性测试。 |
| `internal/store/store_test.go` | 更新 `Config` 断言（新增 `TenantID`）。 |
| `internal/idgen/idgen.go` | UUID v4 生成（前缀 + 随机源注入）。 |
| `internal/idgen/idgen_test.go` | 格式、版本位、唯一性、随机源失败。 |
| `internal/httpapi/ids.go` | 改为委托 `idgen`，删除重复实现。 |
| `internal/httpapi/ids_test.go` | 保持原有断言（格式/版本/唯一/失败），必要时调整调用。 |
| `internal/config/config.go` | 新增 `TENANT_ID`，填入 `store.Config.TenantID`。 |
| `internal/config/config_test.go` | `TENANT_ID` 默认值、覆盖、空值、非法值、`.env` 读取。 |
| `.env.example` | 增加 `TENANT_ID=local` 与说明。 |
| `README.md` | 仓库层能力、事务语义、租户说明、测试命令。 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 只更新实际阶段状态。 |

不修改 `internal/agent`、`internal/tool`、`internal/llm`、`internal/structuredoutput`、`internal/jsonstrict`、`cmd/server`、`cmd/*-smoke`。

## 5. 数据结构与 API 契约

### 5.1 类型

```go
type Conversation struct {
    TenantID  string
    ID        string
    Title     string
    CreatedAt time.Time
    UpdatedAt time.Time
}

type Message struct {
    TenantID       string
    ConversationID string
    ID             string
    Sequence       int64
    Role           string // "user" | "assistant"
    Content        string
    CreatedAt      time.Time
}

type Run struct {
    TenantID           string
    ID                 string
    ConversationID     string
    UserMessageID      string
    AssistantMessageID *string
    RequestID          string
    IdempotencyKey     string
    Status             string // running | succeeded | failed | canceled
    Model              string
    AnalysisSummary    *string
    ErrorCode          *string
    ErrorStage         *string
    ErrorOp            *string
    PromptTokens       *int64
    CompletionTokens   *int64
    TotalTokens        *int64
    CreatedAt          time.Time
    FinishedAt         *time.Time
}

type ToolCall struct {
    TenantID  string
    RunID     string
    ID        string
    Sequence  int
    ToolName  string
    Arguments json.RawMessage // 必须是 JSON object
    Output    json.RawMessage // 必须是 JSON object
    CreatedAt time.Time
}
```

### 5.2 方法

```go
// 会话
func (s *Store) CreateConversation(ctx context.Context, title string) (Conversation, error)
func (s *Store) GetConversation(ctx context.Context, conversationID string) (Conversation, error)

// 消息（第 3 阶段 API 用；StartRun 内部复用同一实现）
func (s *Store) AppendMessage(ctx context.Context, conversationID, role, content string) (Message, error)
func (s *Store) ListMessages(ctx context.Context, conversationID string, limit, offset int) ([]Message, error)

// Run
func (s *Store) StartRun(ctx context.Context, in StartRunInput) (Run, bool, error)
func (s *Store) FinishRun(ctx context.Context, in FinishRunInput) (Run, error)
func (s *Store) FailRun(ctx context.Context, in FailRunInput) (Run, error)
func (s *Store) GetRun(ctx context.Context, runID string) (Run, error)
func (s *Store) ListRuns(ctx context.Context, conversationID string, limit, offset int) ([]Run, error)

// 工具记录
func (s *Store) ListToolCalls(ctx context.Context, runID string) ([]ToolCall, error)
```

输入结构：

```go
type StartRunInput struct {
    ConversationID string
    UserContent    string
    RequestID      string // 服务端生成的 req_ 值
    IdempotencyKey string // 客户端提供或服务端生成的幂等键
    Model          string
}

type FinishRunInput struct {
    RunID             string
    Answer            string
    AnalysisSummary   *string
    PromptTokens      *int64
    CompletionTokens  *int64
    TotalTokens       *int64
    ToolCalls         []ToolCallInput
}

type ToolCallInput struct {
    ToolName  string
    Arguments json.RawMessage
    Output    json.RawMessage
}

type FailRunInput struct {
    RunID           string
    Status          string // failed | canceled
    ErrorCode       string
    ErrorStage      string
    ErrorOp        string
    AnalysisSummary *string
    PromptTokens    *int64
    CompletionTokens *int64
    TotalTokens     *int64
}
```

### 5.3 行为契约

**CreateConversation**

- `title` 允许为空（表默认 `''`）；去空白后不改变内容，只做长度上限（例如 500 字符）校验。
- 生成 `conv_<uuid>`，`tenant_id` 取 `Store.tenantID`。
- 返回插入后的行（含 `created_at` / `updated_at`）。

**AppendMessage**

- 校验 `conversationID` 非空、`role ∈ {user, assistant}`、`content` 去空白后非空。
- 事务内：`select id from conversations where tenant_id=$1 and id=$2 for update`（不存在 → `ErrNotFound`），然后 `sequence = coalesce(max(sequence),0)+1`，插入消息，并把 `conversations.updated_at = now()`。
- 并发追加同一会话时，会话行锁保证序号不重复。

**StartRun**

1. 校验输入（`ConversationID`、`UserContent`、`RequestID`、`IdempotencyKey`、`Model` 非空）。
2. 事务内先按 `(tenant_id, idempotency_key)` 查已存在的 Run：
   - 找到 → 返回该 Run 与 `created=false`，**不插入消息、不覆盖 request_id**。
   - 找不到 → 锁会话行、分配序号、插入 user 消息、插入 `running` Run、提交。
3. 并发同键：唯一约束兜底；违反唯一约束时回滚并重查一次，返回已存在的 Run（`created=false`）。
4. `request_id` 唯一约束违反（不同幂等键、相同 request ID）→ 返回 `ErrConflict`，因为请求 ID 不应被复用。

**FinishRun**

1. 事务内 `select ... for update` 锁 Run；不存在 → `ErrNotFound`；状态不是 `running` → `ErrRunNotRunning`。
2. 锁会话行、分配下一个 `sequence`、插入 assistant 消息。
3. 更新 Run：`status='succeeded'`、`assistant_message_id`、`finished_at=now()`、`analysis_summary`、三个 token 字段。
4. 按 `ToolCalls` 顺序插入，`sequence` 从 1 递增；`Arguments`/`Output` 必须是 JSON object（Go 侧先校验，DB CHECK 兜底）。
5. 任一步失败 → 整体回滚，Run 仍为 `running`，不产生 assistant 消息与工具记录。

**FailRun**

1. 锁 Run；状态不是 `running` → `ErrRunNotRunning`；不存在 → `ErrNotFound`。
2. 更新 `status`（`failed`/`canceled`）、`finished_at`、`error_code`/`error_stage`/`error_op`、分析摘要与 token。
3. 不写 assistant 消息、不写工具记录。

**查询**

- 全部按 `(tenant_id, ...)` 过滤；其他租户的行等同不存在。
- `ListMessages` 按 `sequence` 升序；`ListRuns` 按 `created_at, id` 升序。
- `limit` 默认 50、上限 200；`offset` 必须 ≥ 0；非法值返回 `ErrInvalidInput`。

## 6. 错误契约

```go
var (
    ErrNotFound      = errors.New("store: not found")
    ErrConflict      = errors.New("store: conflict")
    ErrRunNotRunning = errors.New("store: run is not running")
    ErrInvalidInput  = errors.New("store: invalid input")
)
```

- 错误文本不含 DSN、SQL、参数值。
- `pgconn.PgError` 映射：
  - `23503`（外键）→ `ErrNotFound`（引用对象不存在或跨租户）
  - `23505`（唯一）→ `ErrConflict`（仅 `request_id` 冲突；幂等键冲突走「重查返回」）
  - `23514`（CHECK）→ `ErrInvalidInput`
- 后续 HTTP 层按哨兵映射 404 / 409 / 400，本阶段只保证哨兵可判定。

## 7. 事务与并发

- 每个方法用 `context.WithTimeout(ctx, cfg.Timeout)` 包裹；调用方更早的 deadline 优先。
- 事务隔离级别使用默认（Read Committed）。
- 删除 / 关闭路径不涉及本阶段。
- 序号分配依赖「会话行 `FOR UPDATE`」，不用全局序列，也不为 `messages` 增加自增主键。

## 8. 失败路径

| 场景 | 期望 |
| --- | --- |
| 会话不存在时追加消息 | `ErrNotFound`，不写行 |
| `StartRun` 指定不存在的会话 | `ErrNotFound`，不写行 |
| 幂等键重复 | 返回原 Run，`created=false`，消息数不增加 |
| 同 request_id、不同幂等键 | `ErrConflict` |
| `FinishRun` 时 Run 已结束 | `ErrRunNotRunning`，不写 assistant 消息与工具 |
| 工具参数/输出不是 object | `ErrInvalidInput`，整个事务回滚，Run 仍 `running` |
| token 为负 | `ErrInvalidInput` |
| 上下文取消 / 超时 | 事务回滚，返回包装后的 Context 错误（`errors.Is` 可判定） |
| 并发追加消息 | 序号唯一，无重复、无丢失 |
| 并发相同幂等键 | 只有一条 Run，另一请求返回同一条 |

## 9. 测试范围

### 9.1 无数据库（确定性）

- `internal/idgen`：前缀、UUID v4 格式、version/variant 位、64 次唯一、随机源失败。
- `internal/store`：输入校验（空 ID、非法 role、空 content、非法 limit/offset、负 token、非 object JSON）。
- 错误映射：用合成 `*pgconn.PgError` 验证 23503/23505/23514 → 哨兵。
- `internal/config`：`TENANT_ID` 默认/覆盖/空值/非法/`.env`。

### 9.2 真实 PostgreSQL（`DATABASE_TEST_URL`，唯一 schema）

1. CreateConversation → GetConversation 往返；不存在 → `ErrNotFound`。
2. AppendMessage 连续三条 → `sequence` 1/2/3；会话 `updated_at` 更新。
3. 两个 goroutine 并发 AppendMessage → 序号无重复、两条都成功。
4. ListMessages 顺序与 limit/offset。
5. StartRun：插入 user 消息 + `running` Run；同一幂等键再调用 → 同一 Run、`created=false`、消息数不变、`request_id` 不被覆盖。
6. 同 request_id、不同幂等键 → `ErrConflict`。
7. FinishRun → assistant 消息、`succeeded`、`finished_at`、token、工具记录顺序 1..n。
8. FinishRun 时 Run 已是 `succeeded` → `ErrRunNotRunning`。
9. FailRun → `failed` + `error_code` + `finished_at`，无 assistant 消息。
10. FinishRun 中一条工具记录为非法 JSON object → 整体回滚：Run 仍 `running`、无 assistant 消息、无工具记录。
11. 租户隔离：Store A（tenant=local）写入，Store B（tenant=other）查询 → `ErrNotFound` / 空列表。
12. GetRun/ListRuns 往返与排序。
13. Context 取消：`StartRun` 与 `FinishRun` 都回滚，不产生半行。

## 10. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
git diff --check

# 真实库
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./internal/store
```

## 11. 实施顺序

1. `internal/idgen` + 测试；`httpapi/ids.go` 改为委托并跑原有用例。
2. `store.Config` 增加 `TenantID`；`config` 增加 `TENANT_ID`；补配置测试。
3. `types.go`、`errors.go`、`tx.go`（事务与错误映射骨架）。
4. `CreateConversation` / `GetConversation` + 集成测试。
5. `AppendMessage` / `ListMessages` + 序号并发测试。
6. `StartRun`（幂等）→ `FinishRun` → `FailRun` + 事务回滚测试。
7. `ListToolCalls` / `GetRun` / `ListRuns`。
8. `.env.example`、README、总计划状态。
9. 全量验证，汇报后停下等审查。

## 12. 验收标准

- 四组数据只通过 Repository 写入；没有绕过事务的散装 SQL。
- 两个事务单元（消息+Run、Run+助手消息+工具）由集成测试证明原子性。
- 幂等、序号并发、租户隔离都有真实 PostgreSQL 回归。
- 无数据库时普通测试全绿；真实用例未执行时明确 Skip，不冒充通过。
- HTTP、Agent、cmd 入口在本阶段没有行为变化。
- 没有新增 ORM、通用 DB 接口、FakePool、Outbox 或提前的业务抽象。

## 13. 需要项目Owner确认的四件事

1. **`TENANT_ID` 默认 `local`**，写进 `store.Config`，本阶段不支持切换租户。
2. **`internal/idgen` + 改造 `httpapi/ids.go`**：去重 UUID 生成；若不想动 httpapi，可让 store 自带一份实现，但会有重复代码。
3. **工具记录只在成功 Run 写入**（失败 Run 不写），与第 1 阶段表注释一致。
4. **错误用哨兵 + `errors.Is`**，HTTP 映射留到第 3 阶段。
