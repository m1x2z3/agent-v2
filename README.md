# agent-v2

面向研发团队的多租户协作 Agent，采用 Go + Eino 构建。

## 当前状态

**第 1 周第 1、2、3 阶段已完成并提交；第 4 阶段（受控 ToolLoopRuntime 与只读工具）已实现、审查并提交。**

当前有三个可执行入口：`cmd/server` 提供健康检查（**尚未接入模型**）、`cmd/llm-smoke` 验证单次模型调用、`cmd/agent-smoke` 跑一次「分析 + 决策 + 回答」的结构化链路（含工具轨迹）。没有数据库、RAG 或 Agent HTTP 入口。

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

## 结构化调用链与受控工具循环

`internal/agent` 用 Eino `compose.Chain` 串联模型调用，在分析与回答之间插入一个有界决策循环：

```text
Run(question)
  -> prepareAnalysis -> Chat -> parseAnalysis            => TaskAnalysis
  -> ToolLoopRuntime.run                                  <= 有界决策循环
       decision -> Chat -> DecodeToolDecision
         answer   -> 退出循环
         continue -> 不执行工具，下一轮决策
         call_tool-> tool.Executor.Invoke -> 记录 -> 下一轮
  -> prepareAnswer -> Chat -> parseAnswer                 => FinalAnswer
  -> Result{Analysis, Answer, ToolCalls}
```

**调用次数**：无工具成功路径恰好调用模型 **3 次**（分析 + 一次 answer 决策 + 回答）；每次工具调用后多一轮决策。上限是 **6 次工具、8 次决策、10 次模型调用**，达到后强制进入回答，不返回错误。

**只读工具（`internal/tool`）**：

| 工具 | 参数 | 输出 |
| --- | --- | --- |
| `get_current_time` | `{"timezone":"Asia/Shanghai"}`（可省略，默认 UTC；显式空值与非 IANA 的 `Local` 都判非法） | `{"timezone","current_time"}`，RFC3339 |
| `search_project_docs` | `{"query":"Eino"}`（必填，≤200 字符） | 最多 3 条 `{"id","title","snippet"}`，按 `2×标题命中 + 正文命中` 排序，同分按 ID 升序 |

可信执行边界：

- 模型只能给出 `ToolDecision`（不可信意图），**执行权在 `Executor`**：名称精确匹配静态白名单，未知名称一律拒绝。
- 工具参数**不假设**经过结构化解码，`Executor` 自己再做一次有界（≤8 KiB）、单 object、无重复 key、无未知字段的严格解码。
- 单次调用 2 秒墙钟超时；输出必须是合法 JSON object 且 ≤4 KiB（`search_project_docs` 先结构化裁剪，仍超限才报错）。
- 两个工具都是内存/本地时区操作：不写文件、不读磁盘、不访问网络。
- 工具结果作为**不可信数据**进入后续 Prompt，最终回答之后没有任何工具执行路径。

**结构化输出**由 `internal/structuredoutput` 严格解码：64 KiB 上限、只接受单个 JSON object、拒绝未知字段与重复 key、仅做有限的代码围栏规范化（语言标记与内容之间允许没有换行，围栏外不得有其它文字）。

**失败分类**：`ErrInvalidJSON` / `ErrInvalidSemantics` 区分 JSON 与语义问题；外层 `agent.StageError` 标注 `stage`（`analysis`/`tool_decision`/`tool`/`answer`）与 `op`（`model`/`decode`/`execute`），`errors.Is`/`errors.As` 可穿透到 `llm.Error`、`tool.ErrUnknownTool`/`ErrInvalidArguments`/`ErrToolFailed` 与 Context 错误。

| 类型 | 字段 | 规则 |
| --- | --- | --- |
| `TaskAnalysis` | `summary` | 必填、去空白后非空 |
| `FinalAnswer` | `answer` | 必填、去空白后非空 |
| `ToolDecision` | `action`、`tool_name`、`arguments` | `call_tool` 要求工具名非空且参数为 JSON object；`answer` 与 `continue` 要求无工具名、参数为 null 或省略 |

结构化解码的已知边界：

- **重复 JSON 键一律拒绝**（`internal/jsonstrict`），包括嵌套的 `arguments`，不会出现 last-wins 静默覆盖。
- **未知字段一律拒绝**：模型多写一个字段就会整条失败。这是「严格契约」的代价，靠提示词约束。
- 问题长度目前不设上限，输入校验留给 HTTP 入口阶段。
- 调试提示：工具超时是 **2 秒墙钟时间**，在调试器里停在断点上会让它过期并返回 `context.DeadlineExceeded`；这是预期行为，用 Run 模式跑即可。

手动验证：

```bash
# 默认问题就会演示工具路径：输出第一行是 tool_calls[0]
$GO run ./cmd/agent-smoke

# 换成不需要工具的问题时，会看到 tool_calls: (none)
$GO run ./cmd/agent-smoke -question "用一句话说明为什么结构化输出便于程序校验"
```

### 真实工具路径记录

2026-12-01，真实模型的一次调用（退出码 `0`，端到端 2.62s，4 次模型调用）：

```text
# question 是人工补记的输入：程序本身只打印 tool_calls、summary、answer 和 configured_model
question: 请调用 get_current_time 查询 Asia/Shanghai 当前时间，再用一句话告诉我。
tool_calls[0]: name=get_current_time arguments={"timezone":"Asia/Shanghai"} output={"timezone":"Asia/Shanghai","current_time":"2026-12-01T10:10:39+08:00"}
summary: 查询 Asia/Shanghai 当前时间并用一句话告知
answer: Asia/Shanghai 当前时间是 2026-12-01 10:10:39（UTC+08:00）。
configured_model=deepseek-chat          # 配置值，不是上游返回值
```

工具确实执行了一次：参数由模型给出，时间来自工具而不是模型编造。记录中不含 API Key、Authorization Header 或完整 Prompt。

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

第 4 阶段已审查通过并提交，下一步是第 5 阶段（同步 Agent HTTP 入口 + request ID / run ID + 端到端演示）。不提前展开第 5 阶段之外的详细设计。
