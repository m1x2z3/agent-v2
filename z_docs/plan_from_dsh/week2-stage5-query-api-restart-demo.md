# 第 2 周第 5 阶段：查询 API 与重启演示

- 阶段日期：第 2 周（2026-12-08～2026-12-14）的第 5 个子阶段，也是第 2 周的收尾。
- 前置基线：第 4 阶段已提交（`e9cf8c0`），`POST /conversations/{id}/runs` 能同步执行 Agent 并把回答、工具、token、终态写入 PostgreSQL；`/agent` 仍是无状态临时执行。
- 上游依据：主计划第 2 周交付物「实现创建会话、追加消息、创建 Run、**查询 Run 的 API**」与演示「完成一次 Agent 请求，**重启 API，仍能查询会话、消息和工具摘要**」。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出）。
- 本阶段状态：方案已拟，待项目Owner确认。

## 1. 阶段目标

补齐只读能力，让第 2 周的持久化结果可以被查询，并完成重启演示：

```text
GET /conversations/{id}                    会话详情
GET /conversations/{id}/messages           消息列表（按 sequence）
GET /conversations/{id}/runs               Run 列表（按创建时间倒序）
GET /runs/{id}                             Run 详情（回答、工具、token、错误）
```

完成标准：

1. 重启服务后，用上述接口能查到之前创建的会话、消息和 Run（含 answer、tool_calls、token）。
2. 所有查询强制带 tenant（当前固定 `local`），跨租户返回 404。
3. 列表接口有上限，不返回无界结果；非法分页参数返回 400。
4. 查询不修改任何数据，不调用模型或工具。
5. `/agent`、四个写接口的现有契约不变。

## 2. 非目标

本阶段不做：

- 会话列表（`GET /conversations`）、消息搜索、全文检索、向量检索。
- 修改/删除接口（PATCH/PUT/DELETE）。
- Run 列表的游标分页（只做 `limit`）。
- 流式订阅、SSE、长轮询、WebSocket。
- 真实身份/权限（第 4 周）、RLS。
- 响应缓存、ETag、条件请求。
- 多租户切换、租户参数从客户端读取。
- 新表、新迁移、索引调整（现有索引满足本阶段查询，必要时再评估）。

## 3. 端点与响应契约

### 3.1 GET /conversations/{conversation_id}

```json
{
  "id": "conv_...",
  "title": "构建失败排查",
  "created_at": "2026-12-08T11:00:00Z",
  "updated_at": "2026-12-08T11:00:05Z"
}
```

- 404 `CONVERSATION_NOT_FOUND`：不存在或跨 tenant。
- 405 `METHOD_NOT_ALLOWED`：允许 `GET`（同一路径的 `PUT`/`DELETE` 等）。

### 3.2 GET /conversations/{conversation_id}/messages

查询参数：

| 参数 | 规则 |
| --- | --- |
| `limit` | 可选，1～200，默认 50 |
| `after_sequence` | 可选，非负整数；只返回 `sequence > after_sequence` |

```json
{
  "items": [
    {"id": "msg_...", "sequence": 1, "role": "user", "content": "现在几点", "created_at": "..."},
    {"id": "msg_...", "sequence": 2, "role": "assistant", "content": "最终答案", "created_at": "..."}
  ],
  "has_more": false,
  "next_after_sequence": 2
}
```

- 按 `sequence` 升序；`next_after_sequence` 为最后一条的 sequence（无数据时省略）。
- `has_more` 由「读取 limit+1 条」判断，不额外 COUNT。
- 非法 `limit` / `after_sequence` → 400 `INVALID_REQUEST`。
- 会话不存在/跨租户 → 404 `CONVERSATION_NOT_FOUND`；存在但无消息 → 200 + `items: []`。

### 3.3 GET /conversations/{conversation_id}/runs

| 参数 | 规则 |
| --- | --- |
| `limit` | 可选，1～100，默认 20 |

```json
{
  "items": [
    {
      "run_id": "run_...",
      "status": "succeeded",
      "model": "deepseek-chat",
      "total_tokens": 45,
      "created_at": "...",
      "finished_at": "...",
      "error_code": "",
      "tool_call_count": 1
    }
  ]
}
```

- 按 `created_at DESC, id DESC` 排序（同一时刻的 Run 有稳定顺序）。
- `total_tokens` 在 token 三列缺失时省略；`error_code` 为空时省略。
- `tool_call_count` 用聚合查询得到，避免 N+1（允许 COUNT 子查询）。
- 会话不存在/跨租户 → 404。

### 3.4 GET /runs/{run_id}

```json
{
  "run_id": "run_...",
  "conversation_id": "conv_...",
  "user_message_id": "msg_...",
  "assistant_message_id": "msg_...",
  "status": "succeeded",
  "model": "deepseek-chat",
  "answer": "最终答案",
  "analysis_summary": "任务摘要",
  "tool_calls": [
    {"tool_name": "get_current_time", "arguments": {}, "output": {"timezone": "UTC", "current_time": "..."}}
  ],
  "token_usage": {"prompt_tokens": 30, "completion_tokens": 15, "total_tokens": 45},
  "error_code": "AGENT_FAILED",
  "error_stage": "analysis",
  "error_op": "model",
  "created_at": "...",
  "finished_at": "..."
}
```

- 复用第 4 阶段的 `GetRunResult`（answer、tool_calls、token、错误字段）。
- 404 `RUN_NOT_FOUND`：不存在或跨 tenant。
- running 的 Run 返回空 answer、空 tool_calls、无 finished_at。

### 3.5 通用约定

- 所有查询响应设置 `X-Request-ID` 头；响应体不重复 request ID。
- 使用 `DATABASE_TIMEOUT` 作为整请求预算（与两个写接口一致）；不调用 Agent。
- 查询参数只认精确名称；未知参数忽略还是拒绝？**拒绝未知参数**（400），避免拼写错误静默降级。
- 不返回 tenant_id、idempotency_key、request_id、analysis 原始 Prompt 或模型全文以外的内容。

## 4. Store 契约

### 4.1 新增方法

```go
// conversations.go
func (s *Store) GetConversation(ctx context.Context, tenantID, conversationID string) (Conversation, error)

// afterSequence 为 0 表示从头开始；limit 由调用方校验并传入。
func (s *Store) ListMessages(
    ctx context.Context,
    tenantID, conversationID string,
    afterSequence int64,
    limit int,
) ([]Message, error)

// runs.go
func (s *Store) ListRuns(ctx context.Context, tenantID, conversationID string, limit int) ([]Run, error)
```

### 4.2 语义

- `GetConversation`：按 `(tenant_id, id)` 读取；不存在/跨租户 → `ErrConversationNotFound`。
- `ListMessages`：
  - 先确认会话存在（或直接用 JOIN 导致空结果？**必须区分「会话不存在」与「没有消息」**，因此先做存在性查询）。
  - `WHERE tenant_id=$1 AND conversation_id=$2 AND sequence > $3 ORDER BY sequence ASC LIMIT $4`。
  - 返回 `[]Message`（`ID/Sequence/Role/Content/CreatedAt`）。
- `ListRuns`：
  - 先确认会话存在。
  - `ORDER BY created_at DESC, id DESC LIMIT $1`。
  - 返回 `[]Run`（既有字段 + token + error + finished_at）；`tool_call_count` 由查询聚合：
    ```sql
    LEFT JOIN (SELECT run_id, count(*) AS tool_count FROM tool_calls WHERE tenant_id=$1 GROUP BY run_id) t
    ```
    或在 Go 里对每个 Run 再查一次（**不采用**，会 N+1）。
- 所有方法复用 `validText`、`invalidInput`、`storeOpError`、`s.timeout`、nil pool 防御。
- 参数校验：`limit` 必须在 1..上限（Store 内再校验一次，防止其他调用方绕过 HTTP）；`afterSequence >= 0`。

### 4.3 Run 增加 ToolCallCount

列表需要工具数量，但 `Run` 模型当前没有该字段。两种做法：

| 方案 | 说明 |
| --- | --- |
| A. 列表查询内聚合，返回 `[]RunWithToolCount` | 新增类型，GetRunResult 不受影响 |
| B. 给 `Run` 增加 `ToolCallCount int`，列表填充，详情不填 | 类型复用，但同一结构体在不同接口语义不同 |

**建议 A**：新增 `RunSummary` 类型（`Run` + `ToolCallCount`），列表返回 `[]RunSummary`，避免 `Run` 承担「有时有、有时没有」的字段。

## 5. HTTP 层设计

### 5.1 路由

```text
GET  /conversations/{id}          -> serveGetConversation
GET  /conversations/{id}/messages -> serveListMessages
POST /conversations/{id}/messages -> serveCreateMessage（已存在）
GET  /conversations/{id}/runs     -> serveListRuns
POST /conversations/{id}/runs     -> serveCreateRun（已存在）
GET  /runs/{id}                   -> serveGetRun
```

- 复用 `conversationSubresourcePath` 解析 `/conversations/<id>/<resource>`；新增 `conversationPathID` 与 `runPathID` 两个固定 helper。
- 未匹配路径 → 404；匹配路径但方法不允许 → 405 + `Allow`（如 `/conversations/<id>/messages` 允许 `GET, POST`）。
- 非法 ID（空、NUL、非法 UTF-8、多余斜杠、尾斜杠）→ 404。

### 5.2 查询请求 scope

现有 `beginJSONRequest` 面向 JSON POST（校验 Content-Type、读取 body、连接收尾）。查询接口需要另一个 helper：

```go
func (h *Handler) beginQueryRequest(
    w http.ResponseWriter,
    r *http.Request,
    allowedMethods []string,
    msg string,
) (*queryScope, bool)
```

职责：

- 生成 request ID、写入 `X-Request-ID`；
- 方法不在允许集合 → 405 + `Allow`；
- 设置 `DATABASE_TIMEOUT` 的 Context；
- 不读取 body、不校验 Content-Type；
- 结束日志（status/code/duration/request_id，msg 区分）。

> 与 `beginJSONRequest` 共享 request ID 生成与结束日志的实现细节，但不强行合并：一个要读 body 和 Content-Type，一个不要。

### 5.3 查询参数解析

```go
type messageQuery struct {
    Limit         int
    AfterSequence int64
}
```

- 只接受 `limit`、`after_sequence`；出现其他参数 → 400。
- `limit`：空 → 默认；非整数/越界 → 400。
- `after_sequence`：空 → 0；非整数/负数 → 400。
- 列表最多读取 `limit+1`，用 `has_more` 判断并丢弃多余一条。

### 5.4 错误码

| 场景 | HTTP | code |
| --- | --- | --- |
| 非法 ID/分页参数/未知参数 | 400 | `INVALID_REQUEST` |
| 会话不存在/跨 tenant | 404 | `CONVERSATION_NOT_FOUND` |
| Run 不存在/跨 tenant | 404 | `RUN_NOT_FOUND` |
| 方法不允许 | 405 | `METHOD_NOT_ALLOWED` |
| 请求超时 | 504 | `REQUEST_TIMEOUT` |
| 客户端取消 | 不写响应，日志 status=0 | `REQUEST_CANCELED` |
| 数据库错误 | 500 | `INTERNAL_ERROR` |

### 5.5 日志

- `msg`：`conversation request`、`messages request`、`runs request`、`run request`（写接口沿用）。
- 字段：status、duration_ms、request_id、run_id（仅 Run 详情）、code。
- 不记录 content/answer/工具参数；错误只记录稳定 code。

## 6. 改动文件

| 文件 | 责任 |
| --- | --- |
| `internal/store/conversations.go` | `GetConversation`、`ListMessages` |
| `internal/store/runs.go` | `RunSummary`、`ListRuns` |
| `internal/store/conversations_test.go`、`runs_test.go` | 无库参数/Context/安全错误 |
| `internal/store/conversations_integration_test.go`、`runs_integration_test.go` | 存在性、排序、分页、跨租户、空结果 |
| `internal/httpapi/queries.go` | 4 个查询 handler、DTO、分页解析 |
| `internal/httpapi/queries_test.go` | Fake Store 的 200/400/404/405/504、分页、空列表、日志 |
| `internal/httpapi/handler.go` | `beginQueryRequest`、路由 helper、`persistenceStore` 增加 3 个读方法 |
| `internal/httpapi/conversations_test.go` | Fake 增加 3 个读方法与记录字段 |
| `internal/httpapi/runs_test.go` | 仅当 Fake 或构造变化触发时调整 |
| `cmd/server/main.go` | 无改动（Handler 依赖不变） |
| `README.md` | 查询接口示例、分页、404、重启演示 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 实际状态 |

不修改 Schema、迁移、配置、`.env.example`、Agent/LLM/Tool 或写接口契约。

## 7. 失败路径

| 场景 | 期望 |
| --- | --- |
| 会话不存在/跨租户 | 404，不泄露是否存在 |
| Run 不存在/跨租户 | 404 |
| 空会话/空 Run 列表 | 200 + `[]`（不是 404） |
| `limit=0`、负数、>上限、非整数 | 400 |
| `after_sequence` 负数/非整数 | 400 |
| 未知查询参数 | 400 |
| 方法不允许 | 405 + `Allow` |
| 数据库超时/取消 | 504 / 不写响应 |
| 数据库错误 | 500 安全响应 |
| 响应含 NUL/非法 UTF-8 的旧数据 | 按数据库原值返回；不因展示而 500（数据写入时已校验） |

## 8. 测试范围

### 8.1 无数据库

- Store：空/非法 tenant、conversationID、limit、afterSequence；预取消 Context；错误不泄露值。
- HTTP：DTO、分页参数边界、未知参数、404/405/504/取消、空列表、日志字段、`X-Request-ID`。
- Fake Store 记录读方法的参数（含 limit/afterSequence）。

### 8.2 真实 PostgreSQL

1. `GetConversation`：返回正确字段；不存在/跨租户 → `ErrConversationNotFound`。
2. `ListMessages`：按 sequence 升序；`after_sequence` 生效；limit 生效；空会话返回空切片。
3. `ListMessages` 对不存在会话 → `ErrConversationNotFound`（与「空消息」区分）。
4. `ListRuns`：按 created_at DESC、id DESC；limit；`ToolCallCount` 与实际行数一致；token/error 正确。
5. 列表隔离：另一租户同 ID 会话不可见。
6. 分页边界：请求 limit+1 时 `has_more` 为 true。
7. 测试 schema 清理，无残留。

### 8.3 真实服务重启演示

使用真实 `cmd/server`、真实 PostgreSQL、本地 Fake 上游：

```text
1. 创建会话；POST runs（带工具的问题）-> 201 succeeded
2. GET /conversations/{id}          -> 200，title/时间正确
3. GET .../messages?limit=10        -> 200，user+assistant 两条
4. GET .../runs?limit=10            -> 200，一条 succeeded，tool_call_count=1，total_tokens
5. GET /runs/{id}                   -> 200，answer/摘要/工具/token 完整
6. 重启 cmd/server
7. 重复 2~5                         -> 结果与重启前一致
8. 重放同幂等键                      -> 200 原 Run，模型调用数不增加
9. 跨租户（手工 SQL 造另一租户数据） -> 404
10. /agent                          -> 200，不新增 Run
```

## 9. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 ./...
```

## 10. 实施顺序

1. Store：`GetConversation`、`ListMessages`、`RunSummary`、`ListRuns` + 无库测试。
2. 真实库集成测试（排序、分页、跨租户、空结果、tool count）。
3. HTTP：`beginQueryRequest`、路由、4 个 handler、分页解析 + Fake 测试。
4. `persistenceStore` 与 Fake 扩展；写接口回归。
5. 真实服务重启演示（Fake 上游）；README 与状态。
6. 全量 test/race/vet/build/gofmt/diff + 真实库全量。

## 11. 验收标准

- 四个查询端点按契约返回，404/400/405/504 稳定。
- 重启后同一会话、消息、Run 详情可查且与重启前一致。
- 查询不写库、不调用模型、不产生新 Run。
- 列表有上限且分页正确，无 N+1。
- 既有写接口与 `/agent` 契约不变。
- 真实库与真实服务证据分别汇报，Skip 不算通过。

## 12. 需要项目Owner确认的四件事

1. **端点集合**：会话详情、消息列表、Run 列表、Run 详情四个 GET；不做会话列表与搜索。
2. **分页**：消息用 `limit + after_sequence`；Run 列表只用 `limit`；未知查询参数直接 400。
3. **Run 列表工具数**：新增 `RunSummary`（Run + ToolCallCount），不修改 `Run` 结构。
4. **路由允许方法**：`/conversations/{id}/messages` 允许 `GET, POST`；`.../runs` 允许 `GET, POST`；405 时返回 `Allow`。
