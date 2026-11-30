# 第 1 周第 2 阶段：OpenAI 兼容模型客户端

- 阶段日期：2026-12-01～2026-12-07 内的一个子阶段，排在阶段 1 之后。
- 状态：方案已拟定，待项目Owner确认后实施。
- 上游依据：主计划第 1 周交付物第 2 条「使用一个 OpenAI 兼容模型供应商，建立带 Context、超时和稳定错误的模型客户端」。
- 方案来源：`z_docs/plan_from_dsh`（本会话产出），与 `z_docs/plan/` 下的阶段 1 方案并列，不互相覆盖。

## 1. 阶段目标

在阶段 1 的最小 HTTP 服务上，增加一个**可以被真正调用**的模型客户端，并且它的失败语义可测试、可分类、不泄密。

```text
环境变量 / .env
  -> internal/config.Load            （新增 4 个模型配置项）
  -> cmd/server 按配置构造 llm.NewClient
  -> internal/llm.Client.Chat(ctx, messages)
       POST {LLM_BASE_URL}/chat/completions
  -> 成功返回 Reply{Content, Model}
  -> 失败返回分类稳定的 *llm.Error（kind + status code，不含 API Key）
```

完成标准：

1. 使用标准库 `net/http` 实现 OpenAI 兼容的 `/chat/completions` 调用，不引入供应商 SDK。
2. 请求受调用方 `context` 与客户端超时共同约束；超时和取消可以被区分。
3. 上游错误被映射为有限、稳定的错误种类，测试可以按种类断言。
4. API Key 不出现在日志、错误信息和测试输出中。
5. 不配置模型时服务仍能启动，`/health` 行为与阶段 1 完全一致。

本阶段只交付「客户端 + 配置 + 启动接线」。**不接 Agent 请求入口**，`/health` 之外不加任何路由。

## 2. 非目标

本阶段不得实现或预留以下内容（避免为后续阶段提前造抽象）：

- **不定义 `ModelClient` 接口，不写 Fake 客户端对象**。当前只有一个实现、一个调用点；等阶段 3/5 出现第二个真实消费方时再引入窄接口。
- 不做流式（SSE）、`stream: true` 参数透传。
- 不做 function calling / tools 字段、不做 JSON mode 或 `response_format`；结构化输出属于阶段 3。
- 不做多供应商路由、模型降级、灰度、A/B。
- 不做重试、退避、熔断、限流、请求去重（可靠性补强在第 9～14 周）。
- 不做 Token 计数、计费、Prompt 模板、上下文裁剪、缓存、Embedding。
- 不引入 Eino、不引入任何第三方 HTTP 或 JSON 库。
- 不新增 `/agent`、`/v1/*` 或任何业务路由；`internal/httpapi` 本阶段不改动。
- 不把 API Key 写入仓库、`.env.example`、测试文件或日志。

## 3. 文件范围

实现只能新增或修改下列文件；如需增加文件，先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `internal/llm/client.go` | 新增。`Config`、`Client`、`Message`、`Reply`、`Chat` 与 HTTP 调用。 |
| `internal/llm/errors.go` | 新增。`Kind` 枚举、`*Error`、状态码映射与 `errors.Is` 支持。 |
| `internal/llm/client_test.go` | 新增。`httptest` 假上游覆盖成功与全部失败路径、密钥不泄漏。 |
| `internal/config/config.go` | 修改。`Config` 增加 `LLM` 子结构，解析 4 个新变量。 |
| `internal/config/config_test.go` | 修改。补新变量测试；已有断言需带上新字段。 |
| `cmd/server/main.go` | 修改。按配置构造客户端并输出一行状态日志（不发起网络调用）。 |
| `.env.example` | 修改。增加 4 个模型配置项与占位说明，不含任何真实 Key。 |
| `README.md` | 修改。补充模型配置、启动行为与「本阶段还没有 Agent 入口」。 |

明确不创建：`internal/llm/fake.go`、`internal/agent`、`internal/prompt`、`cmd/llmcheck`。

## 4. 依赖

- 仅使用标准库：`net/http`、`encoding/json`、`context`、`time`、`errors`、`fmt`。
- `go.mod` 不新增任何 `require`；阶段 1 的 `godotenv` 保持不变。

## 5. 配置契约

### 5.1 类型

`internal/config` 在原 `Config` 上增加子结构，不改变已有三个字段：

```go
type Config struct {
    HTTPAddr          string
    ReadHeaderTimeout time.Duration
    ShutdownTimeout   time.Duration
    LLM               LLMConfig
}

type LLMConfig struct {
    BaseURL string
    APIKey  string
    Model   string
    Timeout time.Duration
}
```

### 5.2 配置项

沿用阶段 1 的解析规则：进程环境变量 > `.env` > 默认值；空值按未设置处理；Duration 错误只报变量名。

| 环境变量 | 默认值 | 校验 |
| --- | --- | --- |
| `LLM_BASE_URL` | `https://api.openai.com/v1` | 必须是 `http`/`https` 绝对 URL 且带 host；去除末尾 `/`。 |
| `LLM_API_KEY` | 空 | 不校验格式；为空表示「未配置模型」，不报错。 |
| `LLM_MODEL` | 空 | 不校验格式；与 API Key 的配伍由客户端构造阶段检查。 |
| `LLM_TIMEOUT` | `60s` | 使用 `time.ParseDuration`，必须大于 0。 |

### 5.3 校验边界

- `config.Load` 只做**单字段格式校验**：URL 可解析、协议合法、Duration 大于 0。错误信息沿用阶段 1 风格，只指出变量名，不回显值。
- 「是否具备可用模型配置」属于客户端构造期判断，放 `llm.NewClient`：`APIKey`、`Model` 为空即返回错误，`Timeout` 不为正即返回错误。
- `.env.example` 只写占位值，`LLM_API_KEY` 留空，并注明真实 Key 放本地 `.env`（已被 `.gitignore` 忽略）。

## 6. 模型客户端契约

### 6.1 类型与入口

```go
package llm

type Config struct {
    BaseURL string
    APIKey  string
    Model   string
    Timeout time.Duration
}

type Message struct {
    Role    string // "system" | "user" | "assistant"
    Content string
}

type Reply struct {
    Content string
    Model   string
}

func NewClient(cfg Config) (*Client, error)

func (c *Client) Chat(ctx context.Context, messages []Message) (Reply, error)
```

- `NewClient` 校验 `BaseURL`、`APIKey`、`Model`、`Timeout`，失败返回 `*Error{Kind: KindInvalidRequest}`。
- `Chat` 不改写调用方的 `context`，只在其上叠加 `Timeout` 上限。
- 响应只取 `choices[0].message.content` 与顶层 `model`。Token 用量等字段等真正有消费方时再加。

### 6.2 请求

```text
POST {BaseURL}/chat/completions
Authorization: Bearer <APIKey>
Content-Type: application/json

{"model":"<Model>","messages":[{"role":"user","content":"..."}]}
```

- 请求体只包含 `model` 与 `messages`；不发送温度、最大 Token、tools 等本阶段未使用的参数。
- 响应体读取上限 1 MiB，超出按 `invalid_response` 处理，避免无界读取。

### 6.3 错误分类

```go
type Kind string

const (
    KindInvalidRequest  Kind = "invalid_request"  // 本地参数不合法：缺字段、空消息、未知 role
    KindAuthentication  Kind = "authentication"   // 401、403
    KindRateLimited     Kind = "rate_limited"     // 429
    KindUpstream        Kind = "upstream"         // 5xx、其它非预期状态码、连接/DNS 失败
    KindTimeout         Kind = "timeout"          // 超时（含客户端 Timeout 与调用方 deadline）
    KindCanceled        Kind = "canceled"         // 调用方主动取消
    KindInvalidResponse Kind = "invalid_response" // 非 JSON、结构不符、无 choices、响应体超限
)
```

`*Error` 至少提供：`Kind()`、`StatusCode()`（无 HTTP 响应时为 0）、`Error()`；包装底层错误但**不包装成可能含密钥的字符串**。支持 `errors.Is(err, llm.ErrTimeout)` 这类哨兵判断，或提供等价的 `IsKind(err, kind)` 辅助函数（实现二选一，不要两套并存）。

### 6.4 安全要求

- `Authorization` 头的值、`APIKey`、完整请求体一律不写日志。
- 上游返回的错误体只允许**有上限地**在错误信息中体现（截断到 200 字符以内），且必须过滤 `APIKey` 子串。
- 测试中断言：所有错误路径的 `err.Error()` 都不包含测试用 Key。

## 7. 服务接线

`cmd/server` 只做最小接线，不发起任何网络调用：

1. `config.Load()` 成功后，若 `cfg.LLM.APIKey == ""`：`slog.Warn("llm not configured", "hint", "...")`，服务照常启动，`/health` 不变。
2. 若 `APIKey` 非空：调用 `llm.NewClient(cfg.LLM)`；成功则 `slog.Info("llm client ready", "base_url", ..., "model", ...)`（**不输出 key**），失败则记录错误并以非零状态退出。
3. 客户端实例在本阶段存入局部变量并在退出日志中保持未使用（或用 `_ = client` 说明原因），**不得**为了「用上」它而去 ping 上游或新增健康检查语义。

阶段 1 的启动、优雅退出、`/health`、405、404 契约全部保持不变。

## 8. 失败路径

| 场景 | 期望行为 |
| --- | --- |
| 未配置 `LLM_API_KEY` | 服务正常启动，Warn 日志，`/health` 200 |
| 配置了 Key 但 `LLM_MODEL` 为空 | `NewClient` 报错 → 启动失败，退出码 1 |
| `LLM_BASE_URL` 非法（非 http/https、无 host） | `config.Load` 报错 → 退出码 1，错误含变量名 |
| `LLM_TIMEOUT` 非 Duration 或 ≤ 0 | `config.Load` 报错 → 退出码 1，错误含变量名 |
| 上游 401/403 | `authentication`，不重试 |
| 上游 429 | `rate_limited`，不重试 |
| 上游 5xx | `upstream` |
| 上游返回非 JSON | `invalid_response` |
| 上游 JSON 无 `choices` | `invalid_response` |
| 上游响应体 > 1 MiB | `invalid_response` |
| 上游超过 `LLM_TIMEOUT` | `timeout` |
| 调用方 `ctx` 取消 | `canceled`（不是 `timeout`） |
| 连接被拒绝 / DNS 失败 | `upstream` |
| `messages` 为空或 role 非法 | `invalid_request`，**不发起 HTTP 请求** |

## 9. 测试范围

### 9.1 `internal/llm`

用 `httptest.NewServer` 充当假上游，不访问真实供应商。

1. 成功：断言方法、路径 `/chat/completions`、`Authorization` 头、请求体 `model` 与 `messages`，并正确解析 `content`/`model`。
2. 表驱动失败映射：401、403、429、500、502、非 JSON、`choices` 为空。
3. 超时：上游 `sleep` 超过 `Timeout`，断言 `timeout`。
4. 取消：请求前取消 `ctx`，断言 `canceled`（与超时区分）。
5. 连接失败：关闭服务后调用，断言 `upstream`。
6. 响应体超限：返回 > 1 MiB，断言 `invalid_response`。
7. `NewClient` 参数校验：空 Key、空 Model、空 BaseURL、非法 URL、`Timeout` 为 0 或负数。
8. 本地参数校验：空消息、未知 role，断言 `invalid_request` 且假上游 `handler` 未被调用（用计数器断言）。
9. 密钥不泄漏：以上所有错误路径断言 `err.Error()` 不含测试 Key。
10. 可选真实调用：`TestRealProvider`，默认 `t.Skip`，仅当 `LLM_INTEGRATION=1` 且提供 `LLM_API_KEY`/`LLM_MODEL` 时执行；结果单独标注，不用它替代假上游测试。

### 9.2 `internal/config`

1. 四个新变量的默认值（`BaseURL`、`Timeout`）。
2. 新变量被环境变量覆盖、被 `.env` 提供。
3. `LLM_TIMEOUT` 合法 / 非法 / 0 / 负数，错误含变量名。
4. `LLM_BASE_URL` 合法、非 http/https、无 host、无法解析，错误含变量名。
5. `LLM_API_KEY` 为空不报错。
6. `BaseURL` 末尾 `/` 被规范化掉。

### 9.3 手动验证

自动测试不替代真实进程：

1. 不带任何 `LLM_*` 启动 → 服务起来，Warn 日志，`curl /health` 200。
2. 带完整 `LLM_*`（假值 Key、假 BaseURL 指向本地不存在的端口）启动 → 仍能启动并打印 `llm client ready`，**启动过程不发起网络请求**（可用一个本地监听端口的连接计数确认）。
3. `LLM_TIMEOUT=abc` 启动 → 退出码 1，错误含 `LLM_TIMEOUT`。
4. `grep` 进程日志，确认不含 Key 明文。
5. 可选：`LLM_INTEGRATION=1` 跑一次真实供应商调用。

## 10. 验证命令

以下命令均从项目根目录执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO mod tidy
$GO fmt ./...
$GO test ./...
$GO vet ./...
$GO test -race ./...
$GO test -cover ./internal/...
```

未配置模型启动（阶段 1 行为不能回归）：

```bash
$GO run ./cmd/server
curl -i http://localhost:8080/health
```

配置模型后启动（不产生网络调用）：

```bash
LLM_API_KEY=test-key \
LLM_MODEL=test-model \
LLM_BASE_URL=http://127.0.0.1:59999/v1 \
$GO run ./cmd/server
```

## 11. 实施顺序

1. 扩展配置：先改 `internal/config/config_test.go` 的期望与新增用例，再实现 `LLMConfig` 解析与校验。
2. 先写 `internal/llm/errors.go` 的错误种类与映射表，再写 `client.go` 的 HTTP 调用。
3. 先写 `httptest` 假上游测试，再让实现全部通过（含超时、取消、超限）。
4. 接线 `cmd/server`：按 Key 是否配置走两条启动路径，不发起网络请求。
5. 更新 `.env.example` 与 `README.md`，只写本阶段真实具备的能力，并明确「还没有 Agent 入口」。
6. 执行第 10 节全部命令与第 9.3 节手动验证，记录真实结果后停止，不进入阶段 3。

## 12. 阶段验收与交付汇报

只有同时满足以下条件才算完成：

- `test`、`vet`、`test -race` 全部通过，`fmt` 无未格式化文件。
- 七个错误种类各自至少被一条测试命中；`timeout` 与 `canceled` 被明确区分。
- 无模型配置时服务可启动且 `/health` 与阶段 1 行为一致。
- 有模型配置时启动不发起网络请求，日志与错误中都不出现 Key。
- 未引入任何新依赖，未新增路由，未提前实现阶段 3 的结构化输出或工具调用。
- README 描述与真实行为一致，`.env.example` 不含真实 Key。

交付时汇报：改动文件、实际行为、执行过的命令及结果、手动验证结果、已知限制。随后由审查方核对实际 diff，再决定是否进入阶段 3；不得自动进入下一阶段。
