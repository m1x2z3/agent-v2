# 第 2 周第 5 阶段：查询 API 与重启验收

- 状态：第 1～4 步已完成并审查通过；第 5～6 步真实进程重启、全量验证与文档同步已完成，新增改动待审查，Owner 独立演示与理解门槛待确认，第 5 阶段及第 2 周尚未标记整体闭环。
- 日期：2026-12-02。
- 前置基线：第 4 阶段实现 `e9cf8c0`，文档归档 `f4a9e6b`；阶段方案及审查记录均明确复审通过。
- 本阶段唯一主增量：**通过只读 HTTP API 查询持久化的会话、消息和 Run；服务重启且未配置模型时，仍能读取原执行结果。**
- 项目 Owner 已修正协作约定，允许本会话按指令拟方案、实施和审查；先依次授权第 1～4 步，本次又明确授权完成第 2 周剩余工作，即本方案第 5～6 步。此授权不代替审查、Owner 验收或提交/推送指令。第 4 阶段审查通过状态引用已归档复审记录。
- 合并说明：吸收 DSH 方案的会话下最近 Run 查询、独立列表摘要、Run 查询日志关联和真实 HTTP 租户/临时执行回归；不引入工具数量统计，保留本方案的消息分页、严格参数校验和无 Key 重启验收契约。

## 1. 目标与非目标

### 1.1 目标

新增四个接口：

| 接口 | 用途 |
| --- | --- |
| `GET /conversations/{id}` | 读取会话元数据 |
| `GET /conversations/{id}/messages` | 按 sequence 升序、有界分页读取用户及 Assistant 消息 |
| `GET /conversations/{id}/runs` | 按创建时间倒序读取有限条最近 Run 摘要，供发现 run ID |
| `GET /runs/{id}` | 读取 Run 状态、回答、摘要、工具记录、用量及安全错误分类 |

具体要求：

1. GET 不依赖 Agent、模型配置、Idempotency-Key 或原始问题，只读数据库。
2. 复用已有 `Store.GetRunResult`，不另写一套 Run 结果 SQL 或执行流程。
3. 所有 Store 查询显式限定 tenant；HTTP 继续使用固定 `local`，不信任客户端指定租户。
4. 查询 running、succeeded、failed、canceled 均返回 200 快照，不改变状态、不调用模型或工具。
5. 完成真实 PostgreSQL、真实服务进程重启、本地确定性模型上游的可重复验收。
6. 更新 README 中与当前持久化链路直接相关的过时说明，保留真实限制。

### 1.2 非目标

- 会话列表、Run 列表游标分页、独立 ToolCall 列表、单条消息详情、搜索与统计（含工具数量统计）。
- 编辑、删除、客户端选择 tenant、JWT、RLS、真实多租户 HTTP 身份认证。
- 新表、迁移、索引、依赖、配置项、Service 层或通用分页框架。
- 自动恢复 running、重新执行、后台补偿、异步 Worker、事件、Checkpoint、Replay。
- 历史消息注入 Prompt、多轮上下文、RAG、SSE。
- 更改既有 POST 的业务语义、响应字段、幂等协议或 `/agent` 行为。

范围说明：项目 Owner 已确认增加会话下最近 Run 列表，使调用方在 POST 响应丢失、未保存 run ID 时仍可从已知会话找到最近执行记录。它只提供有上限的最近记录，不保证找到任意久远的 Run，不宣称支持完整历史遍历；完整结果仍通过 Run 详情读取。

## 2. 核心 HTTP 契约

### 2.1 会话详情

`GET /conversations/{id}` 不接受查询参数，成功返回 200：

```json
{
  "request_id": "req_current",
  "id": "conv_original",
  "title": "项目排查",
  "created_at": "2026-12-02T08:00:00Z",
  "updated_at": "2026-12-02T08:00:03Z"
}
```

字段与已有建会话响应一致；可以复用或局部重命名现有 DTO，但不得改变 POST JSON。不存在或不属于当前 tenant 均为 404 `CONVERSATION_NOT_FOUND`。

### 2.2 消息列表与最小分页

`GET /conversations/{id}/messages?after_sequence=0&limit=20`：

- 缺省 `after_sequence=0`，范围为 `[0, MaxInt64]`。
- 缺省 `limit=20`，允许 `1..100`；显式空值不等于缺省。
- 参数必须为 ASCII 十进制数字；拒绝符号、空白、小数、溢出、重复参数、未知参数及错误 URL 编码。
- 使用 `url.ParseQuery` 并处理解析错误，不用会忽略解析错误的便捷调用放过畸形参数。
- `sequence > after_sequence ORDER BY sequence ASC LIMIT limit+1`；最多取 101 条，不使用 OFFSET 或 COUNT。
- 多取的一条仅用于判断 `has_more`，不放进返回列表。
- `next_after_sequence` 始终返回：有结果时为本页最后一条已返回消息的 sequence，无结果时等于请求的 after_sequence。
- `has_more` 表示这次查询可见的数据中是否还有下一页，不承诺将来不会追加消息。
- 同一个会话不存在或跨 tenant：404。存在但无消息、游标超过末尾：200、`messages=[]`、`has_more=false`。

```json
{
  "request_id": "req_current",
  "conversation_id": "conv_original",
  "messages": [
    {
      "id": "msg_user",
      "conversation_id": "conv_original",
      "sequence": 1,
      "role": "user",
      "content": "现在几点",
      "created_at": "2026-12-02T08:00:00Z"
    }
  ],
  "has_more": true,
  "next_after_sequence": 1
}
```

列表项不重复 request_id；返回原始已存储 content，不做二次裁剪或摘要化。消息顺序只由 sequence 定义，不按 created_at 排序，不假定 user/assistant 必须相邻。

分页不是跨请求快照：并发追加的消息可能出现在后续页；客户端可从最后的 next_after_sequence 再查。当前没有消息删除或编辑，不新增快照事务或分页签名。

### 2.3 Run 详情

`GET /runs/{id}` 不接受查询参数；复用 `runResponseFromResult(requestID, false, result)`：

- JSON 与已有 POST 终态重放一致，`created=false` 固定表示本次请求没有创建 Run。
- `request_id` 和 `X-Request-ID` 是本次 GET 的新值；`original_request_id`、Model、各实体 ID、结果和时间来自数据库。
- succeeded 返回原 Answer、Summary、Assistant ID、按执行顺序排列的工具记录和可选 Token。
- failed/canceled 返回原安全 error_code/error_stage/error_op；查询成功为 200，不重现执行时的 429/502/504。
- running 返回 200、status=running；缺失的完成字段继续省略，工具列表为 `[]`，不虚构失败或自动重跑。
- Token 未完整计量时保持省略，不能补成零。
- 不存在或跨 tenant 返回 404 `RUN_NOT_FOUND`。
- 工具响应维持现有 tool_name/arguments/output，不扩展 ID、sequence 等字段。

特别区分：**GET 查询 running 为 200；POST 同键重放 running 仍为 409 `RUN_IN_PROGRESS`。** 两者不可共用 POST 的重放控制流程，只复用结果 DTO 映射。

### 2.4 会话下最近 Run 列表

`GET /conversations/{id}/runs?limit=20`：

- 只接受 `limit`，缺省 20，范围 `1..100`；采用与消息分页相同的严格整数、重复参数、未知参数及 URL 编码校验。显式空值、after_sequence、offset、cursor 均拒绝。
- 按 `created_at DESC, id DESC` 排序，时间相同时以 ID 提供确定的次序，不将 ID 顺序解释为真实执行先后。
- 最多返回 limit 条，直接使用 SQL LIMIT；不查询总数、不多取一条，不返回 has_more 或下一页游标。
- 会话不存在或跨 tenant：404 `CONVERSATION_NOT_FOUND`；存在但没有 Run：200、`runs=[]`。
- 四种状态均可出现在列表中；状态、模型和时间均来自数据库，不读取当前模型配置。
- 列表只返回下列轻量字段；不返回 Answer、Summary、工具记录、tool_call_count 或 Token 统计。error_code 为空、finished_at 不存在时省略。

```json
{
  "request_id": "req_current",
  "conversation_id": "conv_original",
  "runs": [
    {
      "run_id": "run_original",
      "status": "succeeded",
      "model": "deepseek-chat",
      "created_at": "2026-12-02T08:00:00Z",
      "finished_at": "2026-12-02T08:00:03Z"
    }
  ]
}
```

每次列表查询反映当时可见的最近记录，不保证不同请求之间列表不变。响应不充当幂等匹配凭证；已有 Idempotency-Key 协议保持不变。

## 3. 请求入口与失败路径

### 3.1 路由与方法

- 保持精确路径匹配，不自动重定向尾斜杠，不替换路由框架。
- `/conversations/{id}`、`/runs/{id}` 仅允许 GET，其余方法 405，`Allow: GET`。
- `/conversations/{id}/messages` 和 `/conversations/{id}/runs` 允许 GET、POST，其余方法 405，`Allow: GET, POST`。
- `/conversations` 仍只允许 POST，不增加会话集合 GET。
- `/agent`、`/health`、未匹配路径维持现有行为。
- ID 延续现有单路径段、合法 UTF-8、无 NUL 规则；空段、额外路径段、尾斜杠不匹配，返回 404；不突然强制 UUID 格式。
- 共享 messages/runs 路由先分派方法，保证错误的 Allow 不会落回只认 POST 的 helper；POST 业务处理保持原样。
- HEAD 不作为新增能力，仍按不支持的方法处理。

### 3.2 GET 请求生命周期

在 httpapi 包内增加小型只读请求入口 helper，复用现有 requestScope、日志和错误 DTO；不要把 beginJSONRequest 改成一套通用中间件框架。

1. 为命中的查询请求生成新 request ID；随机源失败 500，不能调用 Store。
2. 校验方法和参数；不要求 Content-Type 或 Idempotency-Key。
3. GET 不接受请求体：`ContentLength != 0`（含 chunked 的未知长度）时返回 400 `INVALID_REQUEST`，调用已有 closeUnreadBody，不等待读取或 drain。
4. 使用 PersistenceTimeout 建立请求 Context，Store 内继续叠加自己的操作 Timeout。
5. 查询 Context 保留取消传播，禁止使用 WithoutCancel；读操作不需要脱离请求收尾。
6. 成功或失败都恰好一条结束日志，复用当前安全日志字段。
7. 新增 GET 响应设置 `Cache-Control: no-store`，包含成功与错误；不增加缓存或 ETag。

无声明 body 的 GET 保持 keep-alive。方法错误、随机源失败等早返回同样处理未消费 body；真实 TCP 回归必须证明不会等待慢客户端把 body 发送完。

查询结束日志的 msg 分别为 `conversation query`、`messages query`、`runs query`、`run query`，既有写接口日志不变。Run 详情成功读取后，将数据库结果的 Run ID 写入现有 requestLog.runID；断言日志中的 run_id 与响应一致、request_id 与本次响应头一致。未找到或读取失败时不将未经数据库确认的路径值作为已知 Run 写入日志；Run 列表不逐条记录 ID，不额外输出列表内容。

### 3.3 错误映射

| 条件 | HTTP / code | 行为 |
| --- | --- | --- |
| 非法查询参数、声明请求体 | 400 `INVALID_REQUEST` | 不调用 Store |
| Store ErrInvalidInput | 400 `INVALID_REQUEST` | 安全固定描述 |
| 会话不存在或跨 tenant | 404 `CONVERSATION_NOT_FOUND` | 不透露另一个租户是否存在 |
| Run 不存在或跨 tenant | 404 `RUN_NOT_FOUND` | 不改为执行入口 |
| 请求或数据库 deadline | 504 `REQUEST_TIMEOUT` | 不返回部分列表 |
| 客户端取消 | 不写响应 | 日志 status=0、REQUEST_CANCELED |
| 其他读取错误 | 500 `INTERNAL_ERROR` | 固定读取失败描述，不输出原始错误 |
| 未配置模型 | 正常查询 | 不应产生 MODEL_NOT_CONFIGURED |

新 GET 使用只读错误映射，不直接套用含“persist”描述和 RUN_PERSISTENCE_FAILED 的 POST 收尾 helper；不改已有 POST 的错误契约。

安全边界：消息正文、最终回答、摘要和既有工具结果属于本地查询接口的预期数据；日志与错误体不得复制这些内容、Prompt、API Key、幂等键、DSN、SQL 或原始异常。固定 local 不代表已经具备用户认证，当前仍只适合受控本地环境。

## 4. Store 契约与数据流

只增加以下三个公开读方法，扩展现有 persistenceStore 接口；复用现有 Conversation、Message、ErrConversationNotFound、ErrInvalidInput。RunSummary 是实际列表投影，不嵌入完整 Run，也不修改已有 Run 类型：

```go
type ListMessagesParams struct {
    TenantID       string
    ConversationID string
    AfterSequence  int64
    Limit          int
}

type MessagePage struct {
    Messages          []Message
    HasMore           bool
    NextAfterSequence int64
}

func (s *Store) GetConversation(
    ctx context.Context, tenantID, conversationID string,
) (Conversation, error)

func (s *Store) ListMessages(
    ctx context.Context, params ListMessagesParams,
) (MessagePage, error)

type ListRunsParams struct {
    TenantID       string
    ConversationID string
    Limit          int
}

type RunSummary struct {
    ID         string
    Status     RunStatus
    Model      string
    ErrorCode  string
    CreatedAt  time.Time
    FinishedAt *time.Time
}

func (s *Store) ListRuns(
    ctx context.Context, params ListRunsParams,
) ([]RunSummary, error)
```

约束：

- Store 再次校验 tenant、conversation ID、非负游标及 `1..100` 的 limit；默认值仅由 HTTP 解析器提供，Store 不静默纠正越界值。
- 与当前 Store 一致，参数校验后、访问 pool 前检查 Context；所有 SQL 参数化，错误只包含固定操作名或字段名。
- GetConversation 单条 SELECT，按 `(tenant_id,id)` 查元数据，无更新、无行锁。
- ListMessages 在同一个有界操作 Context 内先检查父会话存在，再做一次有界消息查询；父会话跨 tenant 与不存在统一返回未找到。
- ListRuns 同样先检查父会话，再按 tenant + conversation 查询 agent_runs 的摘要列，使用 `ORDER BY created_at DESC, id DESC LIMIT`。不逐条调用 GetRunResult，不 JOIN messages/tool_calls，不聚合整个 tenant 的工具记录。
- 两次 SELECT 足够；当前没有删除会话路径，不为存在性检查引入事务或锁。不要通过逐消息查询组成列表。
- 读取 rows 后保证 Close，检查 Scan 和 rows.Err；任何失败返回错误，不返回半页成功。
- 复用已有 `(tenant_id,conversation_id,sequence)` 唯一索引，不改迁移。
- 最近 Run 查询复用已有 `agent_runs_tenant_conversation_created_idx`，不新增索引；limit 同样由 Store 再次校验为 `1..100`。
- 不计算 `after_sequence+1`，避免 MaxInt64 溢出；limit 校验后再加一。
- 结果不共享可变切片；无缓存、无全局分页状态。

调用链：

```text
GET conversation -> 只读请求入口 -> GetConversation -> JSON
GET messages     -> 参数解析 -> ListMessages
                      -> 父会话存在性检查 -> 有界有序 SELECT -> MessagePage -> JSON
GET runs         -> 参数解析 -> ListRuns
                      -> 父会话存在性检查 -> 有界倒序 SELECT -> RunSummary 列表 -> JSON
GET run          -> 只读请求入口 -> 已有 GetRunResult
                      -> Run/Assistant 查询 -> 成功时加载有序工具 -> 既有响应映射
```

以上路径均不经过 StartRun、Agent.Run、FinishRun、FailRun，也不更新 conversation.updated_at。不同 GET 之间不保证同一时点快照；终态由第 4 阶段事务保证完整，running 是读取时观察到的状态。

## 5. 改动文件

| 文件 | 预期改动 |
| --- | --- |
| `internal/store/conversation_queries.go`（新增） | GetConversation、ListMessages 与具体分页类型 |
| `internal/store/conversation_queries_test.go`（新增） | 参数、Context、无 pool 的安全错误测试 |
| `internal/store/conversation_queries_integration_test.go`（新增） | 真实查询、分页、租户隔离、只读与超时测试 |
| `internal/store/run_queries.go`（新增） | ListRuns、ListRunsParams、轻量 RunSummary |
| `internal/store/run_queries_test.go`、`run_queries_integration_test.go`（新增） | 最近 Run 查询参数、排序、上限、空列表、租户隔离和取消/超时 |
| `internal/httpapi/queries.go`（新增） | 四个 GET handler、DTO、查询参数解析、只读请求入口和错误映射 |
| `internal/httpapi/queries_test.go`（新增） | GET 契约、四种 Run 状态、失败、安全日志及 TCP 测试 |
| `internal/httpapi/handler.go` | 路由、窄接口增加三个读方法，修正相关注释 |
| `internal/httpapi/conversations.go` | 仅按需复用路径解析、DTO；不改变写入逻辑 |
| `internal/httpapi/conversations_test.go` | 扩展现有线程安全 Fake，记录只读调用与参数 |
| `internal/httpapi/handler_test.go` | 新路由及 Allow 回归 |
| `internal/httpapi/runs_test.go` | 仅在共享 Fake 或 GET/POST 契约对照需要时调整 |
| `cmd/server/main_integration_test.go`（新增） | 真实子进程、真实 PostgreSQL、Fake 上游及无 Key 重启测试 |
| `README.md` | 四个 GET 示例、消息分页与最近 Run 限制、重启演示、准确的当前能力 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 仅记录实际实现、验证及审查状态 |

不改 cmd/server 生产启动流程、Agent/LLM/Tool、配置、Schema、依赖或其他阶段文档。已有 GetRunResult 不需要重写；若发现它有独立缺陷或必须突破上述边界，先报告 Owner，确认后处理。

README 同步修正直接影响当前链路的旧描述：没有 GET、Run 幂等属于后续阶段、模型客户端未接入 server、超时只适用于 /agent，以及验证命令代码围栏。不要把文档整理扩大为架构重写。

## 6. 测试范围

### 6.1 Store 普通测试

- 空/非法 UTF-8/NUL tenant 与 conversation ID；负游标；limit=0、负数、101。
- 预取消、已过期 Context 在访问 pool 前失败；错误保留 Context 分类。
- 无 pool 安全失败，错误不含传入敏感标记。
- MaxInt64 游标合法，不发生加一溢出。
- ListRuns 同样覆盖 tenant/conversation ID、limit、预取消、过期 Context 和无 pool；不将无效 limit 静默纠正成默认值。

### 6.2 真实 PostgreSQL 集成测试

复用本包已有回环 DSN、唯一 schema、迁移与清理 helper，不触碰 public：

1. 创建后读取会话字段和时间一致；不存在与跨 tenant 都是 ErrConversationNotFound。
2. 存在空会话得到空页；不存在会话不能伪装为空页。
3. 混合 user/assistant 消息按 sequence 返回；构造相同或乱序时间戳，证明不依赖 created_at。
4. 多页遍历恰好返回所有消息，不重复、不遗漏；覆盖 0、恰好 limit、limit+1、末页和超末尾游标。
5. 页间追加消息后能从上一页游标查到新消息；空页游标不倒退；MaxInt64 返回空页。
6. 相同会话 ID 分属两个 tenant 时，元数据与消息互不泄露。
7. 查询前后四张业务表行数、会话 updated_at、Run 状态及完成字段不变。
8. 用受控数据库锁等待验证读超时及取消传播，释放后同一 Store 仍可读取；不能用普通行锁假装 SELECT 会被阻塞。
9. 现有 GetRunResult 的四种状态、工具顺序、Token NULL 与跨 tenant 测试保持通过。
10. ListRuns 覆盖四种状态与可选错误码/完成时间；不同创建时间倒序，同一时间按 ID 倒序；构造确定时间数据，不依赖 sleep。
11. ListRuns 覆盖空会话、不存在、仅其他租户存在、两个租户同会话 ID，以及 1/100 上限和超过 limit 的截断；只返回本会话最近记录。
12. ListRuns 同样验证取消、读超时后可继续读取及零写入；不增加逐 Run 的详情/工具查询。

### 6.3 HTTP 确定性测试

1. nil Agent 时四个 GET 均成功；不要求 Content-Type 或 Idempotency-Key，只传 local tenant。
2. GET 不调用任何写方法、不生成实体 ID、不调用模型；同时用有计数的已配置 Fake 模型验证调用数为零，不能只靠 nil Agent 证明。
3. request ID 每次更新，响应头与正文一致；Run 的 original_request_id、model、时间、Answer/工具数据仍取原存储值。
4. Run 四种状态均为 200；running GET=200 与既有 POST 重放=409 的区别有断言。
5. 消息分页默认值、1/100 边界、空页、重复/空/未知/溢出参数、分号及无效 percent 编码；不合法时 Store 调用数为零。
6. 详情 GET 拒绝所有查询参数，包括 tenant_id；两个列表也不能从 Header 或参数切换租户。
7. 404、504、500、Context 取消映射；查询失败不泄露 Fake 注入的敏感错误文本，不返回部分成功结果。
8. 请求 ID 随机源失败不查库；每个命中查询请求恰好一条日志，msg 区分四种查询；成功 Run 详情的 run_id/request_id 与响应对应，失败不记录未经确认的 Run ID，无正文、工具数据和密钥。
9. GET/POST messages 和 runs 路由与 Allow 正确；其他既有路由、尾斜杠、额外路径、非法 ID、HEAD 行为明确。
10. 真实 TCP：声明未发送完的 GET body 立即 400，错误方法立即 405、随机源失败立即 500；不等待 body。无 body 的 GET 可复用连接。
11. GET 成功和错误均 no-store；空工具、空消息、空 Run 列表均为 `[]`，缺失用量不转成零。
12. 最近 Run 列表默认及边界 limit、非法/重复/空/未知参数；DTO 仅包含约定摘要字段，无工具/Token 统计或虚构分页字段。列表处理只调用 ListRuns，不逐条调用 GetRunResult。

## 7. 真实进程重启验收

新增显式集成测试 `TestIntegrationQueryAfterRestart`，使用真实 cmd/server 二进制、真实 PostgreSQL 和 httptest 本地 OpenAI 兼容上游。未设置 DATABASE_TEST_URL 时明确 Skip，普通测试不访问外部模型。

测试设施限定：

- 使用绝对 Go 工具路径构建到 t.TempDir；如需对子进程检查 race，构建时传 `-race`，不把父测试的 race 等同于子进程已启用 race。
- 回环数据库 URL，测试独占随机 schema，通过 DSN search_path 传给真实服务；只删除本测试 schema。
- 仅启动和终止本测试创建的进程，给已构建二进制发 SIGTERM 并 Wait；失败兜底 Kill+Wait，退出后再清理 schema。
- 子进程工作目录使用无 .env 的临时目录，显式提供数据库、模型、HTTP 地址和 timeout 环境；不读取项目真实 Key。
- 使用空闲回环端口，启动失败不能连接到其他进程冒充成功；启动就绪与退出等待均有上限，失败输出脱敏诊断。
- Fake 上游调用计数并发安全，故障开关可控；同步用通道/有界条件等待，不靠固定 sleep 判定正确性。
- 测试 helper 保留在该测试文件中，不引入生产测试模式或公共测试框架。

验收步骤：

1. 启动第一代服务，创建会话；通过真实 POST runs 生成含一条工具记录、完整 usage、Answer/Summary 的 succeeded Run。
2. GET 会话、消息、最近 Run 列表、Run 详情，核对 user/assistant 顺序和首次 POST 返回的持久化字段；用 limit=1 遍历两条消息，并仅凭 conversation ID 从最近列表取得 run ID，再查详情。
3. 同 key POST 重放仍为 200，Fake 调用计数不增加。
4. 将 Fake 上游切为 429，创建另一个 failed Run；首次请求 429，而 GET 返回 200、failed/LLM_RATE_LIMITED。
5. 如需演示遗留 running，使用 Store.StartRun 显式创建测试夹具并记录来源，不将此夹具宣称为真实崩溃恢复验证。
6. 在同一测试 schema 内使用 Store 创建另一个 tenant 独占 ID 的会话、消息和 Run 夹具。通过第一代真实 HTTP 服务请求该会话详情、消息列表、最近 Run 列表和 Run 详情，均返回对应 404；这证明 local 的生产接线，不宣称已实现身份认证。不要修改开发库或伪造身份 Header。
7. 将 Fake 上游恢复成功模式，在第一代已配置模型的服务调用 `/agent`，确认 200、上游调用数按预期增加，但四表行数及原会话 updated_at、Run 状态不变。
8. 所有夹具和写入完成后，重新读取并保存四个 GET 的持久化字段、最近 Run 列表顺序、四表行数、会话 updated_at、上游调用计数；停止第一代服务并确认退出。不能拿新增 failed/夹具前的列表作为重启对照。
9. 对同一 schema 启动第二代服务，显式设置 `LLM_API_KEY=""`，模型名换成另一测试值。
10. 四个 GET 仍成功；除当前 request_id 外，原列表及已完成结果、时间、model、original_request_id 和工具 JSON 语义均不变；failed 仍按快照返回，running 夹具仍 running；再次检查其他 tenant 独占资源的四种 GET 均 404。
11. 验证 GET 前后没有业务写入、没有上游调用、没有迁移版本增加；JSON object 按语义比较，不依赖 JSONB 键顺序。
12. 无 Key 的 POST runs 和 `/agent` 仍返回 503，行数和上游调用数不增加；GET 无需重放 POST、提交问题或幂等键。
13. 检查两代服务日志，成功 Run 详情能关联当前 request_id 和原 run_id，敏感测试标记不出现；停止进程、关闭连接并清理唯一 schema。

有真实模型配置时，可另外执行一次真实供应商写入及无 Key 重启查询；没有则标注“未执行真实模型验证”。Fake 只证明应用、数据库与进程重启链路，不代表真实供应商兼容性验收。

## 8. 验证命令

从仓库根目录执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./internal/store

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./cmd/server \
  -run '^TestIntegrationQueryAfterRestart$'

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 ./...
```

Skip、未执行、环境失败和测试失败分别记录，不能统称通过。当前命令是实现后的验收要求，不是本方案已经执行的结果。

README 应给出四个 curl 查询示例及重启命令，演示通过已知 conversation ID 列出最近 Run，再使用列表返回的 run ID 查询详情；说明最近列表不支持完整历史遍历。无 Key 重启必须显式 `LLM_API_KEY=''`，不能仅 unset 后又被 .env 补回。

## 9. 实施步骤与交付

按当前分步执行口径归并为六步，交付范围不变：

1. 实现三个 Store 读方法及普通测试，固定消息分页、最近 Run 摘要与未找到语义。
2. 用真实数据库验证顺序、租户、边界、取消、只读和分页完整性。
3. 扩展 HTTP Fake 与窄接口，接入四个 GET、请求入口、精确路由、错误映射和查询日志，并交付基础 HTTP 测试；Run 详情只复用已有 GetRunResult 和结果映射。
4. 补齐 HTTP 契约与真实 TCP 回归，覆盖慢请求体早返回、连接复用及剩余边界。
5. 实现真实进程重启测试，证明无模型查询、local 租户隔离和 `/agent` 不落库；不得为通过测试修改生产启动协议。
6. 执行全量测试、race、vet、build、格式检查及真实数据库/进程验收；更新 README 和总计划实际状态，交付改动文件、行为变化、验证命令/结果、Skip 与已知限制，等待用户安排审查，不自行提交或推送。

阶段完成条件：

- 四个只读 API 与重启验收通过，旧 POST 契约无回归，八维度代码审查没有必须修改项。
- 项目 Owner 能独立演示“创建会话 -> 执行 Run -> 从会话列出最近 Run -> 查详情 -> 重启且无 Key -> 再查询”，并解释两次写事务和纯读取链路。
- 项目 Owner 能解释 GET running=200 与 POST running=409 的差异，知道历史消息尚未进入 Prompt、遗留 running 不会恢复。
- 项目 Owner 独立完成一次分页边界测试的小改动并运行对应测试；理解门槛未确认前，不标注第 2 周整体闭环。

本阶段审查后，第 2 周没有另行预设的实现阶段；是否完成周验收、是否进入第 3 周，仍需 Owner 明确确认。实现按 Owner 当次授权的步骤推进，不自动完成其余步骤。

## 10. 第 1 步实际进度

2026-12-02，按项目 Owner 当次指令完成：

- 新增 `conversation_queries.go`、`run_queries.go`：GetConversation、ListMessages、ListRuns 及约定类型；未修改 HTTP 接口、Schema、依赖或既有写入流程。
- 新增对应两个普通测试文件：参数及边界、预取消与过期 Context、无 pool 安全错误；合法 limit 和 MaxInt64 游标只验证通过前置校验，不代表数据库查询结果已验证。
- 实际运行普通全量测试、全量 race、vet、build、新文件 gofmt 检查及 git diff --check，均通过。首次沙箱运行因 Go 缓存访问及 httptest 端口监听权限失败，获得权限后重跑通过。
- 普通测试及 race 显式移除 DATABASE_TEST_URL，真实 PostgreSQL 集成用例跳过，不计为通过；未调用真实模型，未执行服务重启验收。

本步已实现不等于审查通过。真实 SQL、排序、分页、租户隔离、取消/超时和零写入验收留待第 2 步；HTTP 接入及后续步骤仍未完成，等待用户下一步指令。

## 11. 第 2 步实际进度

2026-12-02，按项目 Owner “继续下一步”指令完成，未修改生产代码或接入 HTTP：

- 新增 `conversation_queries_integration_test.go`、`run_queries_integration_test.go`，使用本机 PostgreSQL 17.12（Homebrew）、`agent_v2_test`、每测试独占 schema。
- 验证会话元数据、同 ID 双租户隔离、未找到与空列表区别；101 条混合消息的升序、多页完整性、limit 上限、MaxInt64 游标、末页后追加；最近 Run 四种状态、倒序与相同时间的 ID 次序、截断及隔离。
- 对会话存在性 SELECT 和消息/Run 列表 SELECT 分别注入 ACCESS EXCLUSIVE 表锁，通过 pg_locks 确认真实等待，再验证取消、Store timeout、请求 timeout，以及解锁后同一 Store 可继续查询。
- 并发复用查询与返回值修改隔离通过；四张业务表完整行快照前后一致，包含会话 updated_at、Run 状态/完成时间与工具数据。独占 schema 内临时重命名列模拟 SQL 失败，确认安全错误、无部分返回以及恢复后可查询。
- 首轮新增测试有失败：测试用 reflect.DeepEqual 比较 UTC 夹具与查询返回的本地时区时间，虽代表同一时刻却判为不同。改为 time.Equal 语义比较后重跑；这是测试断言问题，未修改生产结果或放宽顺序、字段和分页断言。
- 连接探针首次因沙箱禁止本地 TCP 失败，获准后正常连接。测试结束只读核对 `test_[0-9a-f]{12}` schema 数为 0，未清理其他数据。

实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=3 -v ./internal/store \
  -run '^TestIntegration(ConversationQueries|ListMessages|QueriesCancelAndTimeout|QueryErrorsAreSafe|ListRuns)'

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -count=1 ./...

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 ./...

env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

新增真实库测试连续三次 race 通过，无 Skip；全量回归包含既有 GetRunResult、事务和并发测试。本机 PostgreSQL 通过不代表 Compose PostgreSQL 16 已验证；未调用真实模型、未执行 HTTP 查询或真实服务重启验收。第 1～2 步仍待审查，不据此标注第 5 阶段通过；停等用户确认后再进行第 3 步 HTTP 接入。

## 12. 第 3 步实际进度

2026-12-02，按项目 Owner “继续下一步”指令完成：

- 新增 `internal/httpapi/queries.go`：四个 GET、严格数字与 URL 查询参数校验、独立只读请求入口、稳定错误映射、no-store 和查询日志。
- 修改 `handler.go`：窄接口增加三个查询方法，精确分派详情及 GET/POST 共享路径；既有 POST 业务处理未修改。GET Run 四种状态均返回 200，POST running 重放仍为 409。
- 新增 `queries_test.go`，扩展 `conversations_test.go` 中线程安全 Fake，更新 `runs_test.go` 中因新增路由而变化的断言。覆盖无模型查询、已配置 Fake 模型零调用、固定 local、零写入、参数默认值与边界、快照 DTO、空数组、错误脱敏、单条日志、body/方法/随机源失败，以及请求取消和 deadline 传播。
- 本步没有修改 Store、Schema、依赖、配置或生产启动流程；未执行真实进程重启验收。

实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./internal/httpapi
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -count=1 ./...
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

首次 HTTP 测试因沙箱限制 Go 缓存访问而未能启动，获准后重跑通过。两条全量测试命令首次因数据库 URL 未加引号，被 zsh 通配符规则拒绝，测试未启动；修正引号后均通过，不能将命令错误算作产品测试失败或通过。

全量测试与 race 显式配置本机 PostgreSQL 测试库，Store 集成测试实际执行；HTTP 查询测试使用确定性 Fake，不等于 HTTP 到真实数据库的端到端验收，也不等于真实模型通过。新增 GET 的真实 TCP 慢 body/连接复用回归、真实服务无 Key 重启、README 最终同步及阶段审查仍待后续步骤；本步完成不代表第 5 阶段或第 2 周已通过验收。

## 13. 第 4 步实际进度

2026-12-02，按项目 Owner “继续”指令完成。本步仅修改 `internal/httpapi/queries_test.go` 和进度文档，未修改生产代码、依赖、Schema 或启动协议。

- 新增 68 个真实 TCP 子用例：四个接口分别验证 Content-Length/chunked 未发送完的 body、错误方法、HEAD 和随机源失败的完整早返回（32 个）；无 body 的成功、参数错误、未找到、读取失败、超时、随机源失败、错误方法和 HEAD 均可在同一连接连续请求（32 个）；客户端实际断开后取消四种 Store 查询（4 个）。
- TCP 读写均有 deadline，慢 body 用例不补发剩余请求体、不提前关闭客户端，不依赖 sleep；断开测试通过通道确认已进入 Store，再断开并等待 Handler 完成，检查没有主动写响应及日志 status=0。
- 增加 32 路并发查询，验证 request ID 独立、响应与日志一一对应、零写入和无内容泄漏；将请求 timeout、父 Context timeout 和取消传播扩展到四种查询。
- 加强 DTO 断言：四种 Run 摘要字段与顺序、running 缺失字段省略、成功但无完整计量时省略 token_usage、明确计量为零时保留零值，以及工具顺序和 JSON 语义不变。
- 修正最近 Run 测试的 Fake 夹具，使 limit=1 时只返回一条；没有改动 SQL 截断逻辑。增加畸形编码混合合法参数、大小写参数名、空/非法路径 ID 与合法非 UUID/中文 ID 覆盖。

实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 -run '^TestQuer' ./internal/httpapi
env -u GOROOT "$GO" test -race -count=3 -run '^TestQuer' ./internal/httpapi
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -count=1 ./...
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

首次定向测试因沙箱禁止访问 Go 缓存未能启动，获准后重跑通过；实际启动后的测试无失败。最终查询测试连续三次 race 通过，无 Skip；全量普通/race 回归显式使用本机 PostgreSQL 测试库，Store 集成测试实际执行。

上述 TCP 验证运行真实 HTTP Handler 和回环连接，但 Store 使用确定性 Fake；不能算作真实 HTTP 到 PostgreSQL 或真实进程重启验收。本步未调用真实模型、未执行第 5 步无 Key 重启、未提交或推送。第 1～4 步仍待审查；停等 Owner 确认后再开展第 5 步，第 6 步最终验收及文档同步也尚未完成。

## 14. 第 1～4 步审查结论

2026-12-02，审查实际 diff 及未跟踪新增文件，共 4 个生产代码文件、7 个测试文件。代码规范、逻辑正确性、异常处理、性能、并发安全、安全性、可维护性、可测试性八个维度均通过，未发现必须修改项；详细证据已在本会话审查报告中逐项列出。

审查时独立重跑全量普通测试、全量 race、查询测试 `-race -shuffle=on -count=5`、vet、build、gofmt 与 diff 检查，均通过。全量测试显式使用本机 PostgreSQL 17.12；测试结束后独占测试 schema 残留为 0。

本结论仅适用于第 1～4 步。HTTP/TCP 使用 Fake Store，真实模型、真实进程无 Key 重启及其他 PostgreSQL 版本尚未验证。Owner 随后明确要求提交；该指令不等于授权推送或自动实施第 5～6 步。

## 15. 第 5 步实际进度

2026-12-02，按 Owner “完成第二周剩余工作”的新授权完成。此前各节保留当时进度，最新状态以本文顶部及第 15～16 节为准。

- 新增 `cmd/server/main_integration_test.go`，真实 `cmd/server` 二进制显式以 `-race` 构建，使用本机 PostgreSQL 17.12（Homebrew）、`test_restart_` 加随机后缀的独占 schema、本地确定性 OpenAI 兼容 Fake 上游。
- 第一代服务通过真实 POST 创建会话和含一条工具记录、完整 usage 的 succeeded Run；验证四种 GET、limit=1 的两页消息、从会话发现 run ID、持久化字段与 POST 一致、同 key 重放不增加模型调用。
- Fake 切为 429 后，首次 POST 返回 429，GET 返回 failed/LLM_RATE_LIMITED/analysis/model 快照。通过 `Store.StartRun` 显式创建 running 及其他 tenant 的夹具：GET running=200、配置模型时同 key POST=409；两代服务对其他 tenant 的四种 GET 均返回 404。
- 第一代 `/agent` 调用成功并增加预期模型调用，但完整业务表与迁移表快照不变。所有写入/夹具完成后才记录重启基线，包含最近 Run 顺序、消息、完成字段、工具 JSON、会话 updated_at 与迁移记录。
- 第一代 SIGTERM + Wait 后，以相同 schema、显式空 Key、不同模型名启动第二代。四个 GET 及 failed/running 详情保持原快照，当前 request ID 更新；业务表、迁移表和 Fake 计数不变。无 Key 的 Run POST（包含原 key 重放）和 `/agent` 返回 503，不产生写入或上游调用。
- 两代进程使用无 `.env` 的临时工作目录和显式环境变量；数据库 URL 拒绝非回环主机以及可绕过隔离的 host/service/options/search_path 参数。启动就绪要求响应 request ID 出现在本子进程日志中，不以其他监听者的健康响应冒充成功。
- 启动、退出、HTTP、数据库操作均有上限；只终止本测试子进程，SIGTERM 超时后 Kill + Wait。异常到无法确认子进程退出时报告失败并保留 schema，不抢先删库。正常路径先退出服务、关闭连接，再删除本测试 schema。
- 日志断言在解码 JSON 后检查密钥、DSN、问题/回答/标题、幂等键、完整 Prompt/模型文本及工具数据；同时核对 query request ID 与原 run ID 的关联。普通测试覆盖回环 URL 防绕过和日志断言本身的正反例，错误响应核对固定安全文案。

本步没有修改生产代码、API、配置项、表结构、依赖或启动协议，没有引入公共测试框架。running 来自已标注的夹具，不是崩溃恢复验收；固定 local 的接线检查不等于身份认证。

## 16. 第 6 步验证与交付

2026-12-02，实际执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

# 不依赖外部数据库的路径；真实库/进程用例明确 Skip。
env -u GOROOT -u DATABASE_TEST_URL "$GO" test -count=1 ./...
env -u GOROOT -u DATABASE_TEST_URL "$GO" test -race -count=1 ./...
env -u GOROOT -u DATABASE_TEST_URL "$GO" test -race -count=1 -v ./cmd/server

# 真实 PostgreSQL 及真实服务进程，模型为本地 Fake。
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -count=1 ./...
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -race -count=1 ./...
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -race -count=1 -v ./internal/store
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -race -count=1 -v ./cmd/server -run '^TestIntegrationQueryAfterRestart$'
env -u GOROOT 'DATABASE_TEST_URL=postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  "$GO" test -race -count=3 -v ./cmd/server

env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

结果：

- 上述已执行用例通过；最终版重启验收连续三次 race 通过，子进程也显式启用 race。配置数据库的专项验收无 Skip；无数据库配置时集成用例的 Skip 不计为真实外部验证通过。
- 首次本机数据库探针因沙箱禁止 TCP 失败，首次测试启动因 Go 缓存权限失败；获准后重跑成功。实际开始执行后的测试没有断言失败，也未遇到需要改动生产代码才能通过的产品问题。
- 退出后只读核对 PostgreSQL 版本及 schema：`17.12 (Homebrew)`，`test_restart_[0-9a-f]{12}` 与 Store 使用的 `test_[0-9a-f]{12}` 残留数均为 0；未触碰开发/public 数据。
- `README.md` 补齐四个 GET、分页和最近列表边界、从 conversation ID 发现 Run、编译后二进制的 SIGTERM/Wait 与显式空 Key 重启命令，并纠正“没有 GET”“Run 幂等未实现”“server 未接入模型”等过时说明。
- 总计划只更新当前状态及下一步，保留此前 Owner 已授权的总体计划调整；没有扩展本阶段范围。未修改 DSH 参考方案，未提交或推送。

交付文件：新增 `cmd/server/main_integration_test.go`；更新 `README.md`、本阶段计划、`agent-v2-mainline-first-17-weeks.md`。本轮行为变化仅为新增可重复验收和运行说明，没有新的生产 API 行为。

已知限制与停等：

- 未执行本阶段真实模型验证；本机 PostgreSQL 17.12 通过不代表 Compose PostgreSQL 16 或其他版本通过。
- 不提供真实 HTTP 身份认证、多轮 Prompt、running 自动恢复、完整历史 Run 分页或后续周能力。
- 第 1～4 步的既有审查结论不自动覆盖本轮新增测试；本轮是实现与验证交付，等待 Owner 安排八维度审查，不自行标记审查通过。
- 审查无必须修改项后，还需 Owner 独立完成重启演示、解释两次写事务和只读链路、完成分页边界测试的小改动，并明确确认。第 2 周不再预设新的实施阶段，但这些验收条件未确认前不能标记整体闭环，不自动开始第 3 周。
