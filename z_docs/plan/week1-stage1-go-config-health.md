# 第 1 周第 1 阶段：Go Module、配置加载与健康检查

- 阶段日期：2026-12-01～2026-12-07 内的一个子阶段。
- 状态：已实现、审查并提交（`baa9c5f`）。审查发现的 4 项已修复：日志回显 `.env` 内容（密钥风险）、缺「`.env` 不可读」测试、断言偏弱、`http.Server` 未接 `ErrorLog`；2 项作为已知限制保留：`main` 中的防御性不可达分支、`.env` 拼错键被静默忽略。
- 实现职责：生产代码和测试由项目Owner指定的其他模型完成；本会话只负责后续代码审查。

## 1. 阶段目标

交付一个可以从项目根目录启动的最小 Go HTTP 服务：

```text
进程环境变量 + 可选 .env + 代码默认值
  -> internal/config.Load
  -> cmd/server 配置 http.Server
  -> internal/httpapi.NewHandler
  -> GET /health 返回 {"status":"ok"}
```

完成标准：不配置模型、不连接外部依赖即可启动；配置优先级可测试；健康检查和基础 HTTP 错误响应可测试；收到 SIGINT/SIGTERM 后可以优雅退出。

## 2. 非目标

本阶段不得实现或预留以下功能的空包、接口和配置：

- OpenAI 兼容模型客户端、API Key、模型路由或真实模型调用。
- Eino Chain/Graph、结构化输出、ToolLoopRuntime 或任何 Tool。
- Agent 请求入口、Run、Conversation、request ID 中间件。
- PostgreSQL、Redis、RAG、MCP、JWT、审批、Worker。
- 多进程部署、Docker、OpenAPI、SSE、复杂日志框架。

健康检查只表示 HTTP 进程可响应，不宣称模型、数据库或其他依赖健康。

## 3. 文件范围

实现只能新增或修改下列文件；如发现必须增加文件，先报告并等待确认。

| 文件 | 责任 |
| --- | --- |
| `go.mod` | 声明模块和 Go 版本，记录唯一第三方依赖。 |
| `go.sum` | 由 Go 命令生成的依赖校验文件。 |
| `.gitignore` | 忽略 `.env`、本地二进制和覆盖率输出，不忽略 `.env.example`。 |
| `.env.example` | 只列本阶段三个 HTTP 配置项及其默认值。 |
| `cmd/server/main.go` | 加载配置、初始化日志和 HTTP Server、处理启动错误与优雅退出。 |
| `internal/config/config.go` | 配置类型、默认值、`.env` 加载、环境变量解析与校验。 |
| `internal/config/config_test.go` | 配置优先级、默认值和错误路径测试。 |
| `internal/httpapi/handler.go` | 路由、健康检查、JSON 成功与错误响应。 |
| `internal/httpapi/handler_test.go` | HTTP 行为测试，不启动真实端口。 |
| `README.md` | 更新当前状态，补充本阶段启动、配置和验证命令。 |

不创建 `internal/server`、`internal/middleware` 或其他仅有单一 trivial 实现的包。

## 4. Go Module 与依赖

- Module path：`agent-v2`。
- Go directive：`go 1.25.1`。
- HTTP 使用标准库 `net/http`，日志使用标准库 `log/slog`。
- `.env` 解析使用 `github.com/joho/godotenv v1.5.1`，不自行实现 dotenv 解析器。
- 除上述 dotenv 依赖外，本阶段不引入其他第三方依赖。
- 执行 `go mod tidy` 后再进行测试。

## 5. 配置契约

### 5.1 类型与入口

`internal/config` 只暴露：

```go
type Config struct {
    HTTPAddr           string
    ReadHeaderTimeout  time.Duration
    ShutdownTimeout    time.Duration
}

func Load() (Config, error)
```

字段名可以在实现时按 Go 惯例微调，但不得增加本阶段未使用的配置字段。

### 5.2 配置项

| 环境变量 | 默认值 | 校验 |
| --- | --- | --- |
| `HTTP_ADDR` | `:8080` | 去除首尾空白；空值使用默认值。地址是否能监听由启动阶段验证。 |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | 使用 `time.ParseDuration`，必须大于 0。 |
| `HTTP_SHUTDOWN_TIMEOUT` | `10s` | 使用 `time.ParseDuration`，必须大于 0。 |

`.env.example` 内容与上述默认值一致，不包含任何密钥或模型变量。

### 5.3 加载顺序与错误语义

1. 从进程当前工作目录读取可选的 `.env`；运行文档统一要求从项目根目录启动。
2. `.env` 不存在时继续，不视为错误；存在但无法解析或读取时返回带上下文的错误并终止启动。
3. 已存在的进程环境变量优先，`.env` 不得覆盖进程环境变量。
4. 未设置或设置为空字符串的配置使用代码默认值。
5. Duration 无法解析或小于等于 0 时，错误必须指出具体环境变量名，但不需要回显配置值。
6. 配置加载失败不得启动 Listener；`main` 记录错误后以非零状态退出。

## 6. HTTP 契约

`internal/httpapi` 暴露：

```go
func NewHandler() http.Handler
```

Handler 不依赖全局配置或全局 Logger，便于直接使用 `httptest` 测试。

### 6.1 路由与响应

| 请求 | 状态码 | 额外 Header | 响应体 |
| --- | --- | --- | --- |
| `GET /health` | `200` | `Content-Type: application/json` | `{"status":"ok"}` |
| 其他方法请求 `/health` | `405` | `Allow: GET`、JSON Content-Type | `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed"}}` |
| 未注册路径 | `404` | JSON Content-Type | `{"error":{"code":"NOT_FOUND","message":"route not found"}}` |

要求：

- JSON 后允许存在一个换行符，测试按 JSON 语义解码，不断言无关格式。
- `/health/` 不属于 `/health`，按未注册路径返回 404。
- 本阶段错误体只包含稳定的 `code` 和可读的 `message`，不暴露内部堆栈。
- 不在这个阶段提前加入 request ID、run ID、认证或 CORS。

## 7. 服务生命周期

`cmd/server/main.go` 负责：

1. 调用 `config.Load()`，失败时输出错误并非零退出。
2. 使用 `slog` 输出结构化日志；启动日志只记录监听地址，不记录环境变量全集。
3. 构造 `http.Server`，设置 `Addr`、`Handler` 和 `ReadHeaderTimeout`。
4. 使用 `signal.NotifyContext` 监听 SIGINT、SIGTERM。
5. Listener 发生非 `http.ErrServerClosed` 错误时记录并非零退出。
6. 收到退出信号后，用 `ShutdownTimeout` 创建 Context 并调用 `Server.Shutdown`；优雅退出失败时记录错误并非零退出。
7. 不使用 `log.Fatal` 包住可能延迟执行清理的复杂逻辑；由 `main` 调用可测试的 `run` 函数或直接返回退出码均可，但本阶段不为此新增通用框架。

## 8. 实施顺序

1. 初始化 `go.mod`、`.gitignore`、`.env.example`，添加指定 dotenv 依赖。
2. 先写配置测试，再实现 `config.Load`：默认值、`.env`、环境变量覆盖和错误路径。
3. 先写 Handler 测试，再实现 `/health`、405、404 和 JSON 响应。
4. 实现 `cmd/server` 启动与优雅退出，不把生命周期逻辑移入 `httpapi`。
5. 更新 README，只写当前真实具备的启动和健康检查能力。
6. 执行下方全部自动验证与手动验证，记录真实结果和已知限制后停止，不进入模型客户端阶段。

## 9. 测试范围

### 9.1 `internal/config`

至少覆盖：

1. 无 `.env`、无环境变量时返回三个默认值。
2. 存在 `.env` 时读取其中的合法配置。
3. 进程环境变量覆盖 `.env` 中的同名配置。
4. 空环境变量按约定使用默认值。
5. `.env` 不存在不报错。
6. `.env` 存在但格式错误时返回错误。
7. 两个 Duration 配置分别覆盖：合法值、非法格式、0、负数。
8. 错误信息包含出错的环境变量名。

涉及修改进程工作目录或环境变量的测试不得并行执行；使用临时目录隔离 `.env`，不得读取或修改开发者真实的 `.env`。

### 9.2 `internal/httpapi`

至少覆盖：

1. `GET /health` 返回 200、JSON Content-Type 和 `status=ok`。
2. `POST /health` 返回 405、`Allow: GET` 和稳定错误码。
3. `GET /unknown` 返回 404 和稳定错误码。
4. `GET /health/` 返回 404。
5. 所有响应均为合法 JSON，Handler 测试不访问网络或外部模型。

### 9.3 手动验证

自动测试不替代真实进程验证：默认端口启动、自定义端口启动、curl 成功与失败响应、SIGTERM 优雅退出都必须实际执行。

## 10. 验证命令

以下命令均从项目根目录执行：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO mod tidy
$GO fmt ./...
$GO test ./...
$GO vet ./...
$GO test -race ./...
```

默认配置启动：

```bash
$GO run ./cmd/server
curl -i http://localhost:8080/health
curl -i -X POST http://localhost:8080/health
curl -i http://localhost:8080/unknown
```

自定义配置启动：

```bash
HTTP_ADDR=:18080 \
HTTP_READ_HEADER_TIMEOUT=3s \
HTTP_SHUTDOWN_TIMEOUT=5s \
$GO run ./cmd/server

curl -i http://localhost:18080/health
```

最后向服务进程发送 SIGTERM，确认它在配置的超时时间内退出，且没有把它报告成启动或服务异常。

## 11. 阶段验收与交付汇报

只有同时满足以下条件，本阶段才算完成：

- 三个自动验证命令 `test`、`vet`、`test -race` 全部通过，格式检查无未格式化文件。
- 无 `.env` 时可以启动，自定义环境变量生效，非法配置会阻止启动。
- `/health`、405、404 的实际响应符合契约。
- SIGINT/SIGTERM 至少实际验证一种，另一种在代码路径上共用同一处理逻辑。
- 没有提前实现第 2 阶段或后续周能力。
- README 的命令与实际行为一致，`.env` 未提交。

实现模型交付后应汇报：改动文件、实际行为、执行过的命令及结果、手动验证结果、已知限制。随后由本会话审查实际 diff，再决定是否通过本阶段；不得自动进入第 2 阶段。
