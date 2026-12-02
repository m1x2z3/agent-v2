# 第 2 周第 2 阶段：会话与消息持久化

- 状态：已实现、修复审查问题并经复审通过，提交为 `e70c022`
- 前置基线：第 2 周第 1 阶段已提交 `8ca178a`，已有 PostgreSQL Store、四组核心表和启动迁移。
- 合并说明：吸收 DSH 方案的无数据库参数校验、双租户反例和所有公开写方法的取消/超时测试；不吸收其跨阶段 Run/查询实现、Store 固定租户或提前抽象。
- 本阶段只连接 `conversations` 与 `messages` 的真实写链路，不修改既有表结构。

## 1. 目标与非目标

### 1.1 目标

完成两个可实际调用的 HTTP 写入口：

```text
POST /conversations
POST /conversations/{conversation_id}/messages
```

实现以下最小闭环：

1. 服务端生成会话 ID、消息 ID 和 request ID，客户端不能指定数据库主键。
2. 使用固定本地租户 `local`，所有 Store 方法仍显式接收 tenant，不能把 tenant 全局化。
3. 创建会话后，记录真实写入 `conversations`。
4. 追加用户消息时，在一个事务内锁定会话、分配连续序号、写入消息并更新 `updated_at`。
5. 同会话并发追加不会产生重复 sequence；跨 tenant 或不存在的会话统一按未找到处理。
6. HTTP 输入保持有界、严格 JSON；数据库错误、Content、Title 和 DSN 不进入日志。
7. 普通 HTTP 测试使用确定性的窄接口 Fake，Store 事务与约束由真实 PostgreSQL 验证。

### 1.2 非目标

本阶段不做：

- `agent_runs`、`tool_calls` 的写入或状态迁移。
- 修改 `POST /agent`，不让它自动创建会话、消息或 Run。
- Assistant 消息的 HTTP 写入入口；HTTP 只能追加 `user` 消息。
- 会话列表、会话详情、消息列表、Run 查询等 GET API。
- 消息幂等键、创建会话幂等、重试或去重表。
- 删除、编辑、分页、游标、RLS、用户登录或可客户端选择的 tenant。
- 新迁移、新数据表、新配置项、通用 Repository/UnitOfWork/DB interface。
- Outbox、事件、异步 Worker 或缓存。

已知限制：本阶段两个写接口都不是幂等操作，客户端重试可能创建另一会话或另一条消息；Run 幂等属于第 3 阶段，不在本阶段借 Run 的字段解决。

## 2. 核心领域契约

在 `internal/store/conversations.go` 定义当前需要的具体参数和返回值，避免多个同类型字符串参数错位：

```go
type MessageRole string

const (
    MessageRoleUser      MessageRole = "user"
    MessageRoleAssistant MessageRole = "assistant"
)

type CreateConversationParams struct {
    TenantID string
    ID       string
    Title    string
}

type AppendMessageParams struct {
    TenantID       string
    ConversationID string
    ID             string
    Role           MessageRole
    Content        string
}

type Conversation struct {
    ID        string
    Title     string
    CreatedAt time.Time
    UpdatedAt time.Time
}

type Message struct {
    ID             string
    ConversationID string
    Sequence       int64
    Role           MessageRole
    Content        string
    CreatedAt      time.Time
}
```

公开方法：

```go
func (s *Store) CreateConversation(
    ctx context.Context,
    params CreateConversationParams,
) (Conversation, error)

func (s *Store) AppendMessage(
    ctx context.Context,
    params AppendMessageParams,
) (Message, error)
```

规则：

1. `TenantID`、会话 ID、消息 ID 去空白后必须非空；ID 使用调用方传入的服务端 ID，Store 不自行生成随机数。
2. Title 统一 `strings.TrimSpace` 后保存，允许空字符串；长度限制由 HTTP 层执行。
3. Content 统一 `strings.TrimSpace` 后保存，去空白后不能为空；长度限制由 HTTP 层执行。
4. Store 接受 `user` 和 `assistant` 两种合法角色，拒绝其他值。当前 HTTP 只传 `MessageRoleUser`；Assistant 的真实写入方在第 4 阶段接入。
5. 返回结构不包含 tenant，避免 HTTP DTO 无意中暴露内部隔离字段；查询条件仍必须携带 tenant。
6. 参数校验后、访问 pool 前先检查调用方 Context；已取消的请求不得因为 Store 尚未联网而继续执行 SQL。
7. 每次公开 Store 写操作使用 `context.WithTimeout(ctx, s.timeout)`，直接调用 Store 也有上限。`DATABASE_TIMEOUT` 的含义从“Open/Migrate”扩展为“Open/Migrate/单次 Store 写操作”，不增加配置项。
8. Store 不暴露 pool、tx 或 SQL，也不为了未来 Run 事务提前公开通用 Tx helper。

错误契约：

```go
var ErrConversationNotFound = errors.New("store: conversation not found")
var ErrInvalidInput = errors.New("store: invalid input")
```

- 参数非法：包装 `ErrInvalidInput`，只允许附加字段名，不附加 Title、Content、DSN 或 SQL 值。
- 会话不存在或不属于当前 tenant：返回/包装 `ErrConversationNotFound`，两者不可区分。
- Context 取消或 deadline：保留 `errors.Is(err, context.Canceled/DeadlineExceeded)`。
- 其他数据库失败：返回带固定操作名的安全错误，例如 `store: append message failed`；不把原始 PostgreSQL 错误、SQL、约束值或连接信息直接公开。
- 唯一键冲突不重试。随机 ID 冲突或外部写入方不遵守锁协议时明确失败，不循环生成或覆盖旧数据。

## 3. 事务与并发契约

### 3.1 创建会话

单条 SQL 即可完成，不为单语句额外开启事务：

```sql
insert into conversations (tenant_id, id, title)
values ($1, $2, $3)
returning id, title, created_at, updated_at;
```

数据库生成 `created_at` 和 `updated_at`，Go 不使用客户端时间填充。

### 3.2 追加消息

事务顺序固定：

```text
Begin
  -> UPDATE conversations
       SET updated_at = now()
       WHERE tenant_id = $1 AND id = $2
       RETURNING id
  -> SELECT COALESCE(MAX(sequence), 0) + 1
       FROM messages
       WHERE tenant_id = $1 AND conversation_id = $2
  -> INSERT messages
       (tenant_id, conversation_id, id, sequence, role, content)
       VALUES (...)
       RETURNING sequence, created_at
Commit
```

`UPDATE ... RETURNING` 同时完成存在性检查和会话行锁。它必须在读取最大序号之前执行。

并发保证：

- 同一会话的追加都先争用同一行锁，后进入者在 `READ COMMITTED` 下能看到前一事务已提交的消息，再分配下一个序号。
- 不同会话锁定不同父行，不使用全表锁或 advisory lock。
- 会话行锁只约束遵守本 Store 协议的写入方；数据库唯一约束仍是最后防线。
- 任意后续步骤失败，整个事务回滚：不能留下已更新的 `updated_at` 而没有新消息，也不能留下半条消息。
- 不捕获唯一冲突后盲目重算序号重试，避免掩盖并发协议错误。

## 4. HTTP 契约

### 4.1 固定租户与 ID

- `internal/httpapi` 定义唯一的 `localTenantID = "local"`，本阶段两个接口共用；Store 不读取该常量。
- 新增 `newConversationID()` 和 `newMessageID()`，分别生成 `conv_<uuid-v4>`、`msg_<uuid-v4>`。
- 复用 `crypto/rand` 和现有 `newPrefixedID`，不新增 UUID 依赖。
- 新接口成功和业务错误响应均带服务端生成的 `X-Request-ID`；未命中的普通 404 路由保持现有行为。
- ID 生成函数作为 Handler 私有函数字段，仅供同包测试注入失败。

### 4.2 `POST /conversations`

请求：

```http
POST /conversations
Content-Type: application/json

{"title":"项目排查"}
```

- 请求体必须是单个 JSON object，最多 16 KiB、合法 UTF-8。
- 只允许精确字段 `title`；`{}` 合法，空 Title 保存为 `""`。
- `title` 出现时必须是 JSON string，拒绝 `null`、数字、数组等类型。
- Title 去空白后最多 200 runes。
- 拒绝未知字段、重复 key、大小写变体、空 body、多个 JSON value 和非 object。

成功：`201 Created`

```json
{
  "request_id": "req_<uuid>",
  "id": "conv_<uuid>",
  "title": "项目排查",
  "created_at": "2026-12-08T10:00:00Z",
  "updated_at": "2026-12-08T10:00:00Z"
}
```

时间由 `time.Time` 的标准 JSON 编码输出，不自定义本地时区字符串。

### 4.3 `POST /conversations/{conversation_id}/messages`

请求：

```http
POST /conversations/conv_<uuid>/messages
Content-Type: application/json

{"content":"帮我排查最近的构建失败"}
```

- 路径只能有这两个动态段边界：`/conversations/<一个非空 ID 段>/messages`。
- 空 ID、额外 `/`、尾斜杠或其他子路径都按未注册路由 404 处理。
- 请求体最多 16 KiB，只允许精确字段 `content`，必须是 string；严格 JSON 规则与创建会话一致。
- Content 去空白后非空，最多 4000 runes。
- 客户端不传 `role`、`sequence`、`tenant_id`、消息 ID 或时间；出现这些字段一律 400。
- 本入口固定写入 `role="user"`。

成功：`201 Created`

```json
{
  "request_id": "req_<uuid>",
  "id": "msg_<uuid>",
  "conversation_id": "conv_<uuid>",
  "sequence": 1,
  "role": "user",
  "content": "帮我排查最近的构建失败",
  "created_at": "2026-12-08T10:01:00Z"
}
```

### 4.4 方法与错误

| 场景 | HTTP | code |
| --- | --- | --- |
| 已匹配资源路径但方法不是 POST | 405 | `METHOD_NOT_ALLOWED`，带 `Allow: POST` |
| Content-Type 不是 `application/json` | 415 | `UNSUPPORTED_MEDIA_TYPE` |
| 请求体超限 | 413 | `REQUEST_TOO_LARGE` |
| JSON、字段、类型、Title/Content 校验失败 | 400 | `INVALID_REQUEST` |
| Store 参数校验失败 | 400 | `INVALID_REQUEST` |
| 会话不存在或跨 tenant | 404 | `CONVERSATION_NOT_FOUND` |
| 请求/Store 操作 deadline | 504 | `REQUEST_TIMEOUT` |
| 客户端取消 | 不写虚构响应，日志 `status=0` | `REQUEST_CANCELED` |
| request/会话/消息 ID 随机源失败 | 500 | `INTERNAL_ERROR` |
| 其他 Store 错误 | 500 | `INTERNAL_ERROR` |

错误体复用现有 `errorResponse`，包含 `request_id` 和稳定的 `error.code/message`，不包含原始数据库错误、SQL、Title 或 Content。

### 4.5 请求超时和未消费 body

- `NewHandler` 增加独立的 `persistenceTimeout`，生产传入 `cfg.Database.Timeout`；两个新接口从请求入口创建同一个 Context deadline。
- 与 `/agent` 一样，对真实连接调用 `http.NewResponseController(...).SetReadDeadline(deadline)`，不能只依赖派生 Context 中断网络 Read。
- Store 内部的单次操作 Timeout 与请求 Context 叠加，实际生效的是更早的 deadline。
- 对方法错误、Content-Type 错误、未命中路由和 ID 生成失败等不消费 body 的提前响应，必须调用 `closeUnreadBody`。
- 请求体读取失败时沿用 `/agent` 的分类原则：客户端取消不写响应，请求 deadline 返回 504，不能误报 400。

### 4.6 Handler 依赖

在 `internal/httpapi` 定义消费者侧窄接口：

```go
type conversationStore interface {
    CreateConversation(context.Context, store.CreateConversationParams) (store.Conversation, error)
    AppendMessage(context.Context, store.AppendMessageParams) (store.Message, error)
}
```

- 只包含本阶段真实调用的两个方法，不是通用 DB interface。
- `*store.Store` 在生产中满足该接口；HTTP 单测使用确定性 Fake。
- `NewHandler` 接收该接口并拒绝 nil，同时校验 `agentRequestTimeout` 和 `persistenceTimeout` 均大于 0。
- `cmd/server` 只能在 Store Open 和 Migrate 成功后构造 Handler，保持现有启动顺序。
- HTTP 包只依赖 `internal/store` 的领域参数、返回值和错误，不导入 pgx，不直接执行 SQL。

## 5. 调用链与数据流

### 5.1 创建会话

```text
cmd/server
  -> httpapi.NewHandler(agent, conversationStore, logger, timeouts)

POST /conversations
  -> request ID
  -> 方法 / Content-Type / 有界严格 JSON 校验
  -> conversation ID
  -> persistenceTimeout Context + 连接 ReadDeadline
  -> Store.CreateConversation
       -> 参数校验与 Title 规范化
       -> 单次操作 Timeout
       -> INSERT ... RETURNING
  -> 201 DTO
```

### 5.2 追加用户消息

```text
POST /conversations/{id}/messages
  -> 精确路径匹配
  -> request ID / 输入校验
  -> message ID
  -> Store.AppendMessage(tenant=local, role=user)
       -> Begin
       -> UPDATE 会话并锁行
       -> MAX(sequence)+1
       -> INSERT user message
       -> Commit
  -> 201 DTO
```

### 5.3 生命周期

```text
启动：Open -> Migrate -> NewHandler -> Listen
退出：HTTP Shutdown -> Store.Close
```

`/health`、`/agent`、两个 smoke 命令和 Agent/Tool/LLM 包的行为不变。

## 6. 改动文件

只允许新增或修改以下文件；确需增加时先报告：

| 文件 | 责任 |
| --- | --- |
| `internal/store/conversations.go` | 参数、返回值、角色、错误、CreateConversation 与 AppendMessage 事务 |
| `internal/store/conversations_test.go` | 无数据库的参数校验、错误分类和 Context 前置失败测试 |
| `internal/store/conversations_integration_test.go` | 真实 PostgreSQL 的写入、回滚、双租户隔离、超时和并发验证 |
| `internal/store/config.go` | 只更新 Timeout 注释，说明覆盖单次 Store 写操作 |
| `internal/httpapi/conversations.go` | 新路由处理、DTO、严格输入、错误映射和安全日志 |
| `internal/httpapi/conversations_test.go` | 确定性 Fake 的 HTTP 成功与失败测试 |
| `internal/httpapi/handler.go` | 窄接口、Handler 字段、构造参数和精确路由分发 |
| `internal/httpapi/ids.go` | `conv_`、`msg_` ID 构造函数 |
| `internal/httpapi/ids_test.go` | 新 ID 前缀与随机源失败覆盖 |
| `internal/httpapi/handler_test.go` | 构造参数和共享测试 Fake/helper 的必要调整 |
| `internal/httpapi/agent_test.go` | 仅适配 NewHandler 签名，不改变 Agent 行为断言 |
| `cmd/server/main.go` | 传入真实 Store 与 persistenceTimeout |
| `README.md` | 两个写接口、固定本地租户、超时语义、验证命令与当前限制 |
| `.env.example` | 只更新 `DATABASE_TIMEOUT` 注释，不新增配置 |
| `z_docs/plan/agent-v2-mainline-first-17-weeks.md` | 只更新实际状态，不提前写成已审查或已提交 |

不修改迁移 SQL、Agent、Tool、LLM、配置解析逻辑或 `go.mod/go.sum`。严格 JSON 继续使用现有 `jsonstrict`，不引入新的解码框架。若共享 `/agent` 私有辅助函数能减少重复，只允许同包内机械复用，不改变其外部行为；不做大规模解码器重构。

## 7. 失败路径

实现必须逐项处理：

1. nil Store、非正 persistenceTimeout：构造 Handler 失败，不能带坏依赖监听。
2. request/conversation/message ID 随机源失败：500，未消费 body 时关闭连接，不写入空 ID 数据。
3. 非法路径、方法或 Content-Type：不写数据库；未消费 body 不阻塞响应。
4. 超大、非 UTF-8、空、非 object、重复 key、未知/大小写变体字段、错误类型：400/413/415，Store 调用次数必须为 0。
5. 会话不存在或 tenant 不匹配：`ErrConversationNotFound`，HTTP 404，不能插入孤儿消息。
6. 会话锁等待或数据库操作超时：事务回滚，保留 deadline 分类，HTTP 504；释放锁后 Store 可继续使用。
7. 客户端取消：事务回滚，不写虚构 HTTP 成功/失败状态。
8. 消息 INSERT 失败：会话 `updated_at` 更新必须同时回滚。
9. 同会话并发追加：序号唯一且连续；任一失败必须真实报告，不能吞错后仍宣称完整序列。
10. 连接错误、唯一冲突等未知数据库失败：500 安全错误，不泄露原始错误，不自动重试。
11. 服务收到退出信号：先停止 HTTP 再关 pool，本阶段不改变既有顺序。

## 8. 测试范围

### 8.1 普通确定性测试

Store 普通测试放在 `internal/store/conversations_test.go`，不得设置或依赖 `DATABASE_TEST_URL`：

1. CreateConversation 的空 tenant、空会话 ID 必须在接触 pool 前返回 `ErrInvalidInput`。
2. AppendMessage 的空 tenant、空会话/消息 ID、空白 Content 和非法 role 必须返回 `ErrInvalidInput`。
3. 可以用只有合法 Timeout、pool 为 nil 的 Store 验证上述前置失败；如果实现意外越过参数校验访问 pool，测试必须失败，而不是 panic 后被忽略。
4. 两个公开写方法传入预取消 Context 时保留 `context.Canceled` 分类；能在参数校验后、联网前退出的路径不得依赖真实数据库。
5. 不为这些测试引入 FakePool、通用 DB interface 或 SQL Mock。

HTTP 使用 Fake `conversationStore`，覆盖：

1. 创建会话成功：201、响应字段、固定 tenant `local`、服务端 `conv_` ID、Title 规范化。
2. `{}` 创建空标题；201 不是 200；空 body 不等于 `{}`。
3. 追加消息成功：201、`msg_` ID、固定 user 角色、Content 规范化、Fake 返回的 sequence/time 原样映射。
4. 两个接口的 request ID 响应头与响应体一致；数组/切片等无特殊字段不返回 `null`。
5. 错误方法、错误 Content-Type、未知子路径和尾斜杠。
6. 空 body、非 object、非法 UTF-8、非法 JSON、多 JSON value、未知字段、重复 key、大小写变体、`null`/数字类型。
7. Title 201 runes、Content 4001 runes、空白 Content、16 KiB body 边界；边界测试必须能真实失败。
8. 会话未找到 404，跨 tenant 在 Store 层与未找到同构；HTTP 不允许通过请求指定 tenant。
9. Fake 返回 `ErrInvalidInput`、deadline、cancel 和普通错误时分别验证 400、504、无响应和 500。
10. request/conversation/message ID 生成失败；确认不调用 Store 或写入空 ID。
11. 非法输入时 Fake 调用次数为 0；Fake 记录参数和调用数，并发使用时需要锁，不能引入测试数据竞争。
12. 新接口 Context 有 deadline；真实 TCP 探针覆盖错误方法、错误 Content-Type 和 ID 失败时未消费 body 不阻塞响应。
13. NewHandler 对 nil Store、两个非正 Timeout 的构造反例；既有 `/health`、`/agent` 测试继续通过。

不通过真实 PostgreSQL Skip 来冒充上述 Fake 测试，也不需要 Fake 模拟 SQL 事务结果。

### 8.2 真实 PostgreSQL 集成测试

沿用 `DATABASE_TEST_URL`、回环校验、唯一 schema 和只删除该 schema 的既有边界，至少覆盖：

1. 创建会话并直接 SQL 验证 tenant、ID、Title、created_at/updated_at；空标题合法。
2. 第一条消息 sequence=1，第二条 sequence=2，角色/内容/时间正确，会话 `updated_at` 被更新。
3. 同会话 20 个并发 AppendMessage 全部成功，sequence 恰好为 1～20，无重复、无丢失，消息 ID 均存在。
4. 不同会话可分别写入，sequence 各自从 1 开始，不引入数据库全局序号。
5. 构造真实的双租户反例：tenant A 创建目标会话，tenant B 不创建同 ID 会话；使用 tenant B 参数向该目标 ID 追加消息时必须返回 `ErrConversationNotFound`。失败后 tenant A 的消息数和 `updated_at` 均不变化。
6. 该反例必须保证“目标 ID 在 tenant A 中确实存在”，不能使用一个全库都不存在的 ID 冒充跨 tenant 测试；普通不存在会话与跨 tenant 会话的外部错误必须一致。
7. Store 拒绝空 tenant/ID、空白 Content 和非法 role；这些前置失败由普通测试覆盖，真实库只需确认没有因此产生记录。
8. 人为制造消息主键冲突，验证 INSERT 失败后消息数不增加且会话 `updated_at` 保持尝试前的值，证明整个事务回滚。
9. 用另一事务持有目标会话行锁，短 Timeout 的 AppendMessage 必须返回 `DeadlineExceeded`；解锁后重试成功，pool 可继续工作并正常 Close。
10. CreateConversation 与 AppendMessage 都使用有效参数和预取消 Context 做真实库反例，保留 Context 分类且数据库无任何变化；AppendMessage 还不得更新会话时间。
11. 同 tenant 重复会话 ID 必须冲突；tenant A 与 tenant B 的相同 conversation/message 业务 ID 可以各自独立存在并分别追加，不能被全局唯一假设替代。
12. 测试结束后无残留锁或测试 schema。

事务、并发和约束结果必须来自真实 PostgreSQL，不能用 MapFS 或 Fake 代替。SQLSTATE 断言应区分预期约束错误与测试 SQL 自身错误。

### 8.3 真实服务验收

数据库可用后启动真实 `cmd/server`：

```bash
HTTP_ADDR=127.0.0.1:18080 \
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  run ./cmd/server
```

另终端：

```bash
# 创建会话，保存返回的 id。
curl -i -X POST http://127.0.0.1:18080/conversations \
  -H 'Content-Type: application/json' \
  --data '{"title":"持久化验收"}'

# 将 <conversation_id> 替换为真实返回值，连续追加两条。
curl -i -X POST http://127.0.0.1:18080/conversations/<conversation_id>/messages \
  -H 'Content-Type: application/json' \
  --data '{"content":"第一条消息"}'

curl -i -X POST http://127.0.0.1:18080/conversations/<conversation_id>/messages \
  -H 'Content-Type: application/json' \
  --data '{"content":"第二条消息"}'

# 不存在会话必须是 404，且不能留下消息。
curl -i -X POST http://127.0.0.1:18080/conversations/conv_missing/messages \
  -H 'Content-Type: application/json' \
  --data '{"content":"不应写入"}'
```

使用 psql 核对两个会话时间、两条消息的 role 和 sequence 1/2。停止并重启服务后再次查询，数据必须仍在；由于查询 API 属于第 5 阶段，本阶段用 SQL 验证重启持久化，不伪装成已有 GET 能力。

同时确认：无 LLM Key 时两个新接口仍可写，`/agent` 仍返回 503；新接口不调用模型。

## 9. 验证命令

普通自动化：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

真实 PostgreSQL：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT "$GO" test -race -count=1 -v ./internal/store
```

最终还应设置 `DATABASE_TEST_URL` 运行一次全量测试，避免只跑 Store 包而遗漏组合问题。真实测试若未设置环境而 Skip，必须明确报告，不能写成通过。

## 10. 实施步骤

1. 在 Store 中实现参数校验、Context 前置检查、角色、错误和 CreateConversation；先完成无数据库参数反例与真实数据库基本写入测试。
2. 实现 AppendMessage 的固定事务顺序，补序号、会话不存在、真实双租户隔离、回滚和锁等待测试。
3. 用真实并发测试验证同会话序号；若出现冲突，先修正事务协议，不在测试中隐藏失败。
4. 在 httpapi 增加窄接口、Handler 依赖、两个 ID 构造函数和 persistenceTimeout，适配既有构造调用。
5. 实现两个精确路由、严格输入、DTO、错误映射、Context/ReadDeadline 和安全日志。
6. 用 Fake 覆盖 HTTP 成功与失败路径，用真实 TCP 覆盖未消费 body；确保旧 `/agent` 行为不变。
7. 接入 `cmd/server`，更新 README、`.env.example` 注释和实际阶段状态。
8. 执行普通 test/race/vet/build/gofmt/diff、真实 PostgreSQL 测试和真实服务重启验收；如实记录 Skip、环境限制和失败。
9. 交付实现 diff 与验证输出，等待本会话按八维度审查；不自动进入第 3 阶段。
