# agent-v2

面向研发团队的多租户协作 Agent，采用 Go + Eino 构建。

## 当前状态

**第 1 周第 1、2 阶段已完成并提交；第 3 阶段（Eino 结构化调用链）已实现，等待审查。**

当前有三个可执行入口：`cmd/server` 提供健康检查（**尚未接入模型**）、`cmd/llm-smoke` 验证单次模型调用、`cmd/agent-smoke` 跑一次两段结构化链路。没有数据库、RAG、工具执行或 Agent HTTP 入口。

完整计划见：[`z_docs/plan/agent-v2-mainline-first-17-weeks.md`](z_docs/plan/agent-v2-mainline-first-17-weeks.md)。

- 计划周期：2026-12-01 至 2027-03-29，共 17 周。
- 旧项目 `../agent` 已暂停，只作为参考，不整包复制代码。
- 本项目从零开始，先贯通核心主线，再补可靠性、安全、性能与平台治理。

## 运行

需要 Go 1.25.1。**必须从项目根目录启动**，否则找不到 `.env`：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO run ./cmd/server
```

默认监听 `:8080`。健康检查：

```bash
curl -i http://localhost:8080/health
```

```text
HTTP/1.1 200 OK
Content-Type: application/json

{"status":"ok"}
```

`/health` 只表示 HTTP 进程可以响应，不代表模型、数据库或其他依赖健康。

## 配置

优先级：**进程环境变量 > 项目根目录 `.env` > 代码默认值**。未设置或值为空时使用默认值；进程环境变量一旦存在就优先生效，空值不会回退到 `.env`。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HTTP_ADDR` | `:8080` | HTTP 监听地址 |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | 读取请求头超时，必须大于 0 |
| `HTTP_SHUTDOWN_TIMEOUT` | `10s` | 收到退出信号后等待在途请求结束的上限，必须大于 0 |

模型配置（当前只有 `cmd/llm-smoke` 使用）：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LLM_BASE_URL` | `https://api.deepseek.com/v1` | OpenAI 兼容接口根路径，客户端在其后拼接 `/chat/completions`；明文 `http://` 只允许回环地址（`localhost`/`127.0.0.1`/`::1`）；路径中不允许出现查询或片段（含 `%3F`/`%23` 编码形式） |
| `LLM_API_KEY` | 空 | **空表示未配置模型**，服务仍可启动；真实 Key 只放本地 `.env` |
| `LLM_MODEL` | `deepseek-chat` | 模型名 |
| `LLM_TIMEOUT` | `30s` | 单次调用超时，必须大于 0 |

`.env` 为可选文件：不存在时正常启动；存在但无法解析时启动失败。`.env` 已被 `.gitignore` 忽略，不要提交。需要本地覆盖时复制模板：

```bash
cp .env.example .env
```

自定义端口启动：

```bash
HTTP_ADDR=:18080 $GO run ./cmd/server
```

Duration 解析失败或不大于 0 时，进程输出错误并以非零状态退出；错误只指出环境变量名，不回显配置值。

## HTTP 接口

| 请求 | 状态码 | 响应体 |
| --- | --- | --- |
| `GET /health` | `200` | `{"status":"ok"}` |
| 其他方法请求 `/health` | `405`（带 `Allow: GET`） | `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed"}}` |
| 未注册路径（含 `/health/`） | `404` | `{"error":{"code":"NOT_FOUND","message":"route not found"}}` |

所有响应都是 `Content-Type: application/json`。错误体只包含稳定的 `code` 和可读的 `message`，不暴露内部堆栈。

## 退出

收到 `SIGINT` 或 `SIGTERM` 后停止接收新请求，最多等待 `HTTP_SHUTDOWN_TIMEOUT` 让在途请求结束，然后退出。

- 正常退出：退出码 `0`。
- 配置加载失败、监听失败（如端口占用）或优雅退出超时：输出错误并以退出码 `1` 退出。

开发时用 `$GO run ./cmd/server` 启动，终端里的 `Ctrl-C`（SIGINT）会正常触发优雅退出。若在脚本里用 `kill -TERM` 终止进程，请对编译后的二进制或 `go run` 的服务子进程发信号：`go run` 的包装进程只处理 SIGINT/SIGQUIT，不转发 SIGTERM，直接杀掉包装进程会留下仍在监听的服务子进程。

## 模型客户端

`internal/llm` 是一个独立的 OpenAI 兼容 Chat Completions 客户端：单次非流式调用、不重试、不跟随重定向、不接入工具调用，也不依赖供应商 SDK。它目前只被 `cmd/llm-smoke` 使用，`cmd/server` 没有接入。

上游失败被映射为稳定错误码（`llm.Error.Code`），错误文本不含 API Key、请求头和上游响应正文：

| 错误码 | 触发条件 |
| --- | --- |
| `LLM_INVALID_REQUEST` | 本地消息不合法，请求未发出 |
| `LLM_CANCELED` | 调用方取消 Context |
| `LLM_TIMEOUT` | 客户端超时、调用方 Deadline 或上游 408 |
| `LLM_TRANSPORT` | DNS、连接、TLS 或响应体读取中断；错误文本附带去掉 URL 的短原因，例如 `transport failure: connection refused` |
| `LLM_AUTH` | 上游 401、403 |
| `LLM_RATE_LIMITED` | 上游 429 |
| `LLM_UPSTREAM` | 其它非 200 状态（含 3xx、400、404、5xx） |
| `LLM_INVALID_RESPONSE` | 200 但响应超过 1 MiB、JSON 非法、无 choices 或 content 为空 |

手动验证一次真实调用（stdout 只有模型文本，诊断信息走 stderr）：

```bash
$GO run ./cmd/llm-smoke
$GO run ./cmd/llm-smoke -prompt "只回复两个字：成功"
```

未配置 `LLM_API_KEY` 时它在发起网络请求之前就失败，退出码 `1`。

### 真实调用记录

| 日期 | 端点 | 上游返回模型 | 结果 | 端到端耗时 | stdout |
| --- | --- | --- | --- | --- | --- |
| 2026-11-30 | DeepSeek 兼容端点（默认 `LLM_BASE_URL`） | `deepseek-flash` | 成功，退出码 `0` | 0.99s、1.01s（两次实测） | `模型调用成功` |

耗时用 `/usr/bin/time -p` 测量编译后二进制的端到端调用（不含构建）。记录中不含 API Key、Authorization Header 或完整 `.env`。

## 结构化调用链

`internal/agent` 用 Eino `compose.Chain` 串联两次模型调用，把模型输出变成可校验的结构化数据：

```text
Run(question)
  -> prepareAnalysis -> llm.Client.Chat -> parseAnalysis   => TaskAnalysis
  -> prepareAnswer   -> llm.Client.Chat -> parseAnswer     => FinalAnswer
  -> Result{Analysis, Answer}
```

- 成功一次 `Run` 恰好调用模型两次；分析阶段失败不会进入回答阶段。
- 模型调用仍然只走 `internal/llm`，没有第二条 HTTP 路径。
- 结构化输出由 `internal/structuredoutput` 严格解码：64 KiB 上限、只接受单个 JSON object、拒绝未知字段、仅做有限的代码围栏规范化（语言标记与内容之间允许没有换行，围栏外不得有其它文字）。
- 失败分类：`ErrInvalidJSON` / `ErrInvalidSemantics` 区分 JSON 与语义问题；外层 `agent.StageError` 标注 `stage`（`analysis`/`answer`）与 `op`（`model`/`decode`），`errors.Is`/`errors.As` 可穿透到 `llm.Error` 与 Context 错误。

| 类型 | 字段 | 规则 |
| --- | --- | --- |
| `TaskAnalysis` | `summary` | 必填、去空白后非空 |
| `FinalAnswer` | `answer` | 必填、去空白后非空 |
| `ToolDecision` | `action`、`tool_name`、`arguments` | `call_tool` 要求工具名非空且参数为 JSON object；`answer` 要求无工具名、参数为 null 或省略 |

`ToolDecision` **只解码与校验，不执行任何工具**：它只代表不可信的模型意图，不构成授权事实。工具执行与 `ToolLoopRuntime` 属于后续阶段。

结构化解码的已知边界：

- **重复 JSON 键采用 last-wins**（`encoding/json` 的行为），本阶段不检测。接入工具执行前（第 4 阶段）必须关闭或明确防护，避免出现歧义的 `action`。
- **未知字段一律拒绝**：模型多写一个字段就会整条失败。这是「严格契约」的代价，靠提示词约束；如果真实模型长期多写字段，需要重新评估该契约。
- 问题长度目前不设上限，输入校验留给 HTTP 入口阶段。

手动验证：

```bash
$GO run ./cmd/agent-smoke
$GO run ./cmd/agent-smoke -question "用一句话解释什么是结构化输出"
```

### 真实两段链记录

2026-11-30 重跑一次（换成答案会与摘要不同的题目），两段链路各调用一次模型，均成功（退出码 `0`，端到端 2.24s）：

```text
# question 是人工补记的输入：程序本身只打印 summary、answer 和 configured_model
question: 用一句话说明结构化调用链里第二次模型调用与第一次的区别
summary:  在结构化调用链中，第二次模型调用与第一次的区别在于：第一次模型调用直接生成最终答案，而第二次模型调用是在第一次结果基础上进行结构化解析或修正，以输出符合格式要求的 JSON 结果。
answer:   第一次模型调用直接生成答案，第二次模型调用则在第一次结果基础上进行结构化解析或修正，以输出符合格式要求的 JSON。
configured_model=deepseek-chat          # 配置值，不是上游返回值
```

上面的 summary 与 answer 是本次模型的真实输出，两次调用的内容确实不同；question 为人工补记。记录中不含 API Key、Authorization Header 或完整 Prompt。

## 验证

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO fmt ./...
$GO test ./...
$GO vet ./...
$GO test -race ./...
$GO build ./...
$GO test ./internal/agent -run TestAgent -v
```

## 推进顺序

```text
第 1～8 周：Agent、持久化、RAG、租户、MCP、审批、Worker、配置与部署主线
第 9～14 周：可靠执行、Replay、模型治理、安全、评测、性能与恢复补强
第 15 周：项目冻结、证据、简历与演示
第 16～17 周：岗位投递、模拟面试与反馈补强
```

## 每周验收

每周只有一个主增量，必须同时满足：

1. 能独立运行本周演示。
2. 能解释新增调用链、数据流和失败路径。
3. 能独立完成一个小修改并运行测试。
4. 能在一次集中审查中读完本周 diff。

未达到条件时不进入下一周的新主题。

## 协作约定

具体分工遵循 [`AGENTS.md`](AGENTS.md)：本会话只负责拟具体实施方案和后续代码审查，生产代码与测试由项目Owner指定的其他模型实现。一次只推进一个阶段，方案或审查完成后停下等待明确确认，不自动编码或进入下一阶段。

## 下一步

审查[第 1 周第 3 阶段](z_docs/plan/week1-stage3-eino-structured-output.md)的实际实现；通过后进入第 4 阶段（`ToolLoopRuntime` 与受控工具），不提前展开 Agent HTTP 入口的详细设计。
