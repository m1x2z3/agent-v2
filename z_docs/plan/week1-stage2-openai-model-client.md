# 第 1 周第 2 阶段：OpenAI 兼容非流式模型客户端

- 阶段日期：2026-12-01～2026-12-07 内的一个子阶段。
- 状态：已实现并经三轮代码审查，提交为 `58176d4`；审查意见中仅剩文档与证据项在验收收尾时处理。
- 前置状态：第 1 阶段已实现、审查并提交，提交为 `baa9c5f`。
- 实现职责：生产代码和测试由项目Owner指定的其他模型完成；本会话只负责后续代码审查。

## 1. 阶段目标

交付一个独立、可测试的 OpenAI 兼容 Chat Completions 客户端：

```text
调用方提供 Context + Messages
  -> llm.Client 校验并编码请求
  -> POST {LLM_BASE_URL}/chat/completions
  -> Context 取消或 LLM_TIMEOUT 超时控制
  -> HTTP 状态分类 / 有界响应读取 / JSON 校验
  -> 成功返回 Reply{Content, Model} 或稳定的 *llm.Error
```

同时提供 `cmd/llm-smoke` 作为手动真实模型验证入口。现有 `cmd/server` 和 `/health` 不接入模型，没有 API Key 时仍可启动。

## 2. 非目标

本阶段不得实现：

- Eino、Prompt 模板、TaskAnalysis、ToolDecision、FinalAnswer 或结构化输出修复。
- Tool、ToolLoopRuntime、原生 function calling、Agent API、request ID 或 run ID。
- SSE、流式响应、重试、退避、熔断、降级、多供应商路由或故障转移。
- 不定义 `ModelClient` 接口，不创建 Fake 客户端对象；当前只有一个真实实现，自动化测试只伪造 HTTP 上游。
- Token 价格、预算、用量统计、上下文裁剪、缓存、持久化或配置注册中心。
- 自动读取旧项目 `.env`、复制旧客户端或引入供应商官方 SDK。
- 把模型健康状态加入 `/health`，或让缺少模型 API Key 阻碍现有 HTTP 服务启动。

## 3. 文件范围

实现只能新增或修改下列文件；发现必须增加文件时先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `internal/llm/client.go` | 配置、消息与响应类型、客户端构造、Chat Completions 请求和响应处理。 |
| `internal/llm/errors.go` | 稳定错误码、`Error` 类型及安全的错误文本。 |
| `internal/llm/client_test.go` | 使用 `httptest` 的客户端成功与失败测试。 |
| `internal/config/config.go` | 增加四个 LLM 环境变量及默认值；不实例化客户端。 |
| `internal/config/config_test.go` | 增加 LLM 配置解析和优先级测试，保留现有 HTTP 测试。 |
| `cmd/llm-smoke/main.go` | 手动调用一个真实模型并打印安全的最小结果。 |
| `.env.example` | 增加 LLM 配置示例，API Key 保持空值。 |
| `README.md` | 说明客户端边界、配置、Fake 测试与真实模型 smoke 命令。 |

`go.mod` 和 `go.sum` 不应出现新依赖；本阶段只使用 Go 标准库和现有 dotenv 依赖。

不得修改 `cmd/server/main.go` 或 `internal/httpapi/`；现有健康检查行为保持不变。

## 4. 配置契约

### 4.1 类型归属

`internal/llm` 定义：

```go
type Config struct {
    BaseURL string
    APIKey  string
    Model   string
    Timeout time.Duration
}
```

`internal/config.Config` 增加 `LLM llm.Config` 字段，由配置包填充。依赖方向只能是 `internal/config -> internal/llm`，`llm` 不得反向导入配置包。

### 4.2 环境变量

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LLM_BASE_URL` | `https://api.deepseek.com/v1` | OpenAI 兼容 API 根路径，不是完整 chat completions URL。 |
| `LLM_API_KEY` | 空 | 只允许从环境变量或本地 `.env` 注入，不得提供真实示例值。 |
| `LLM_MODEL` | `deepseek-chat` | 默认手动验证模型，可通过配置替换。 |
| `LLM_TIMEOUT` | `30s` | 单次 Chat 调用总超时，必须大于 0。 |

规则：

1. 沿用现有优先级：进程环境变量 > `.env` > 默认值；已存在但为空的环境变量不回退到 `.env`。
2. 空的 BaseURL、Model 使用默认值；空 APIKey 保持为空。
3. `LLM_TIMEOUT` 复用现有 Duration 解析规则，格式非法或不大于 0 时指出变量名，不回显配置值。
4. `config.Load` 不校验 APIKey 必填，也不发起网络请求，因此健康服务仍能无密钥启动。
5. `llm.NewClient` 在实际构造客户端时校验 BaseURL、APIKey、Model 和 Timeout；缺 API Key 时 smoke 命令必须在网络请求前失败。

## 5. 客户端公开契约

### 5.1 消息与结果

`internal/llm` 只暴露以下最小领域类型：

```go
type Role string

const (
    RoleSystem    Role = "system"
    RoleUser      Role = "user"
    RoleAssistant Role = "assistant"
)

type Message struct {
    Role    Role
    Content string
}

type Reply struct {
    Content string
    Model   string
}

func NewClient(cfg Config) (*Client, error)
func (c *Client) Chat(ctx context.Context, messages []Message) (Reply, error)
```

JSON tag 按 OpenAI 契约设置。本阶段只返回调用方真正需要的 Content 和上游 Model；ID、FinishReason、Usage 等字段等出现真实消费方时再增加，不提前设计统计接口。

### 5.2 构造校验

`NewClient` 必须：

1. 去除 BaseURL、APIKey、Model 的首尾空白，三者均不能为空。
2. 要求 Timeout 大于 0。
3. 解析 BaseURL，只允许 `http` 和 `https`；明文 `http` **仅限回环主机**（`localhost`、`127.0.0.1`、`::1`），其它主机必须使用 `https`，以保证 API Key 不经过明文网络。
4. 拒绝带 Userinfo、Query 或 Fragment 的 BaseURL，**包括 `%3F`、`%23` 等编码形式**；拒绝 `.`、`..` 点段（含 `%2e%2e` 编码形式）；允许 `/v1` 等路径，并用 `EscapedPath` 重组以保留百分号编码语义。
5. 保存不可变配置副本，构造后调用方修改原 Config 不得影响客户端。
6. 创建标准库 `http.Client`，禁止自动跟随重定向；本阶段不信任或转发重定向中的认证信息。
7. 不发起健康探测或任何网络请求。

### 5.3 请求行为

`Chat` 必须：

1. 校验至少一条消息；Role 只能是 system/user/assistant，Content 去空白后不能为空。
2. 使用配置中的 Model，发送 OpenAI 兼容的 `model`、`messages` 和 `stream:false`；不发送 tools、response_format 或未定义的扩展字段。
3. 使用 `http.NewRequestWithContext`，调用路径为 BaseURL 去除末尾 `/` 后的 `/chat/completions`，必须保留 `/v1` 前缀。
4. 设置 `Content-Type: application/json`、`Accept: application/json` 和 `Authorization: Bearer <APIKey>`。
5. 在传入 Context 上增加 `Timeout`，覆盖连接、响应头和响应体读取全过程；调用结束立即 cancel。
6. 每次 Chat 只发送一次请求，不因 429、5xx 或网络错误自动重试。
7. 客户端不得在日志或错误中输出 API Key、完整 Prompt、完整响应体或 Authorization Header。

## 6. 响应契约

1. 只有 HTTP 200 进入成功响应解析；其他状态进入稳定错误分类。
2. 成功响应体最大为 **1 MiB**。超过限制返回 `LLM_INVALID_RESPONSE`，不继续无界读取。
3. 使用标准 JSON 解析，允许上游存在本阶段未使用的扩展字段，但响应只能包含一个完整 JSON 值。
4. OpenAI 成功响应至少要有 `choices[0].message.content`，且 Content 去空白后不能为空；没有 choices、Content 缺失或类型错误都视为无效响应。
5. 只取第一个 choice，不引入多候选结果。
6. 只返回上游 Content 和 Model；ID、FinishReason、Usage 及其他扩展字段本阶段不解析、不保存，也不自行编造值。
7. 所有路径都必须关闭响应 Body。
8. 非 200 响应只使用状态码分类，不把上游错误原文放进公开错误，避免泄露敏感内容或返回不可控的大段文本。

## 7. 稳定错误契约

`internal/llm` 定义：

```go
type Code string

type Error struct {
    Code       Code
    HTTPStatus int
    // 内部 cause 不直接暴露原始响应或密钥。
}

func (e *Error) Error() string
func (e *Error) Unwrap() error
```

调用方可以通过 `errors.As` 获取 `*llm.Error`，通过 `errors.Is` 判断 Context 取消和超时。

| Code | 场景 | HTTPStatus |
| --- | --- | --- |
| `LLM_INVALID_REQUEST` | 本地消息校验失败 | 0 |
| `LLM_CANCELED` | 调用方主动取消 Context | 0 |
| `LLM_TIMEOUT` | 调用方 Deadline、客户端 Timeout 或上游 HTTP 408 | 0 或 408 |
| `LLM_TRANSPORT` | DNS、连接、TLS 等其他传输错误 | 0 |
| `LLM_AUTH` | HTTP 401、403 | 对应状态码 |
| `LLM_RATE_LIMITED` | HTTP 429 | 429 |
| `LLM_UPSTREAM` | 其他非 200 状态，包括 400、404、3xx 和 5xx | 对应状态码 |
| `LLM_INVALID_RESPONSE` | 200 但响应过大、JSON 非法或缺少必要内容 | 200 |

要求：

- 优先检查调用方 Context：主动取消归为 CANCELED，Deadline 归为 TIMEOUT；客户端自身 Timeout 归为 TIMEOUT。
- Context 错误通过 Unwrap 保留，其他底层传输错误也可以保留，但 Error 文本不得包含请求 Header 或响应正文。
- 构造配置错误可以返回普通带上下文错误；Chat 运行期错误必须使用上述稳定类型。
- 不增加 Retryable、熔断状态或自动重试接口，这些等真实需要出现时再设计。

## 8. `llm-smoke` 手动入口

`cmd/llm-smoke` 只用于本阶段手动验证：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  run ./cmd/llm-smoke -prompt "请只回复：模型调用成功"
```

行为：

1. 调用现有 `config.Load`，再调用 `llm.NewClient`；配置或密钥缺失时非零退出。
2. `-prompt` 默认为 `请只回复：模型调用成功`，去除空白后为空时拒绝执行。
3. 发送一条 User 消息，使用可取消的 signal Context；客户端自身 Timeout 仍生效。
4. 成功时 stdout 输出模型文本，stderr 可以输出上游模型名；不得输出 API Key 或完整请求。
5. 失败时只输出稳定错误码、HTTP 状态和安全错误文本，非零退出。
6. 不启动 HTTP 服务，不写数据库，不调用工具，不成为后续阶段的通用 CLI 框架。

真实密钥由项目Owner配置，不得从 `../agent/.env` 自动读取、复制或打印。

## 9. 实施顺序

1. 在 `internal/llm` 定义类型、稳定错误和构造校验，不先接主服务。
2. 使用 `httptest.Server` 编写请求与成功响应测试，再实现最小请求链路。
3. 补齐状态码、Context、传输、响应大小和无效 JSON 测试，确保所有错误安全且稳定。
4. 扩展现有配置与 `.env.example`，验证缺少 API Key 不影响 `/health`。
5. 增加 `cmd/llm-smoke`，先用缺失密钥验证网络前失败，再由项目Owner配置真实密钥执行一次调用。
6. 更新 README，执行全部自动和手动验证，汇报真实结果与限制后停止，不进入 Eino 阶段。

## 10. 测试范围

### 10.1 配置测试

至少覆盖：

1. LLM BaseURL、Model、Timeout 默认值和空 APIKey。
2. `.env` 中的 LLM 配置可以读取。
3. 进程环境变量覆盖 `.env`，空进程环境变量的既有语义不变。
4. `LLM_TIMEOUT` 的合法值、非法格式、0 和负数。
5. 原有三项 HTTP 配置测试继续通过。

### 10.2 构造与请求测试

至少覆盖：

1. 用表驱动覆盖空 BaseURL、APIKey、Model，非法 URL、非法 Scheme、Userinfo、Query、Fragment、非回环主机的明文 HTTP、编码查询/片段（`%3F`、`%23`）、点段（`.`、`..`、`%2e%2e`）和非正 Timeout。
2. 空消息、非法 Role、空 Content 在网络请求前返回 `LLM_INVALID_REQUEST`，并用计数器确认 Fake Server 未被调用。
3. Fake Server 验证方法为 POST、路径保留 `/v1/chat/completions`、JSON 请求字段、必要 Header 和 `stream:false`；并断言上游实际收到的 escaped path 与配置一致（`%2F`、`%20` 等不被解码改写）。
4. 所有单元测试只访问 `httptest`，不访问真实模型，不创建 Fake 客户端对象。

### 10.3 成功响应测试

至少覆盖：

1. 标准 OpenAI 响应正确映射 Content 和 Model。
2. 用一条响应同时包含额外 ID、FinishReason、Usage 和未知扩展字段，验证兼容解析且 Reply 不暴露这些字段。
3. 多 choices 只取第一个。

### 10.4 失败与边界测试

至少覆盖：

1. 用状态码表驱动覆盖：401/403 → `LLM_AUTH`，429 → `LLM_RATE_LIMITED`，408 → `LLM_TIMEOUT`，400/404/500/503/3xx → `LLM_UPSTREAM`，并断言 HTTPStatus。
2. 429 和 500 时 Fake Server 命中次数严格为 1，证明没有隐藏重试。
3. 非 200 响应包含敏感测试文本时，公开错误不包含该文本；所有错误路径都不包含测试 API Key。
4. 用表驱动覆盖非法 JSON、两个连续 JSON 值、零 choices、空 Content、Content 类型错误、超过 1 MiB → `LLM_INVALID_RESPONSE`。
5. 分别验证客户端 Timeout 和调用方 Deadline → `LLM_TIMEOUT`，调用方取消 → `LLM_CANCELED`；Context 错误支持相应的 `errors.Is` 判断。
6. 连接已关闭的本地端口或其他确定传输失败 → `LLM_TRANSPORT`。
7. 测试服务器及时释放请求和连接，不使用真实睡眠造成长期悬挂；race 测试不能泄漏 goroutine。

### 10.5 手动验证

1. 无 API Key 时 smoke 在网络前失败。
2. 无 API Key 时 `cmd/server` 仍能启动，`GET /health` 返回 200。
3. 配置真实密钥后 smoke 成功一次，记录实际 BaseURL 的供应商名、模型名、延迟和输出，不记录密钥。
4. 真实 401/403 已由 Fake Server 覆盖，不要求为了验证失败路径额外消耗真实请求。

## 11. 验证命令

从项目根目录执行。当前会话存在失效的外部 `GOROOT`，使用 `env -u GOROOT` 确保绝对路径 Go 使用自身工具链：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
```

现有服务回归：

```bash
env -u GOROOT "$GO" run ./cmd/server
curl -i http://localhost:8080/health
```

真实模型 smoke 使用第 8 节命令；Fake 测试通过不能替代真实 smoke，真实 smoke 成功也不能替代确定性的错误路径测试。

## 12. 阶段验收与交付汇报

只有同时满足以下条件，本阶段才算完成：

- 自动测试、`vet` 和 race 全部通过，无新增第三方依赖。
- 请求路径、认证 Header、非流式请求和响应映射经过 Fake Server 验证。
- 所有稳定错误分类、无重试、响应大小限制和 Context 行为经过测试。
- 错误与日志不泄露 API Key、完整 Prompt 或上游响应正文。
- 无 API Key 时现有健康服务行为不变。
- 真实模型 smoke 已执行并如实记录结果；若因密钥或外部服务原因未执行，本阶段只能标记为“自动验证完成，真实调用待验证”，不得宣称全部完成。
- 没有提前实现 Eino、结构化输出、Tool 或 Agent API。

实现模型交付后应汇报：改动文件、调用链、错误分类、执行命令及结果、真实 smoke 结果、已知限制。随后由本会话审查实际 diff，再决定是否通过本阶段；不得自动进入第 3 阶段。
