# 第 1 周代码总体审查

- 审查日期：2026-12-01。
- 审查范围：第 1 周五个阶段的全部生产代码与测试，从 `baa9c5f` 到当前 HEAD `df9e682`，不是只检查第 5 阶段增量。
- 审查结论：**暂不通过，有 2 项需要修改的问题。** 五个阶段的总体架构可以保留，无需重做调用链或引入新框架。
- 报告原则：只列已复现、会影响资源边界或敏感信息安全的问题；不列样式、一般性加固和当前不可触发的低优先级建议。

## 1. 总体结论与调用链复核

当前真实主链为：

```text
cmd/server
  -> config.Load
  -> llm.NewClient（配置 API Key 时）
  -> agent.New（启动时编译一次 Eino Chain）
  -> httpapi.Handler
  -> POST /agent
       -> 严格请求解析
       -> Agent.Run
            -> Analysis
            -> 受控 ToolDecision / 只读工具循环
            -> FinalAnswer
       -> answer + tool_calls + request/run ID
```

已复核并实际验证的主要边界：

- 模型请求有单次超时、1 MiB 响应上限、稳定错误分类，不跟随重定向。
- 结构化输出和工具参数拒绝未知字段、重复 key 与已知字段大小写变体。
- Agent 使用显式 `runState`，工具调用与模型调用次数有硬上限；正常路径最多 10 次模型调用、6 次工具执行。
- 工具执行保留静态白名单、严格参数、只读实现、2 秒本地超时和 4 KiB 输出上限。
- `/agent` 正常读取路径共享请求 deadline 与连接读 deadline；工具本地 Deadline 不再误映射为整请求 504。
- HTTP 错误与结束日志不回显 Question、Answer、Prompt、工具参数/结果或独立配置的 `LLM_API_KEY`。
- 全量测试、静态检查、race 和构建均通过；但下述两个专项反例证明现有测试仍有盲区。

## 2. 必须修改的问题

### 2.1 [重要] 未消费请求体的路由会阻塞在 net/http 自动 drain，响应也无法及时送达

位置：

- `internal/httpapi/handler.go:92-102`：404 直接返回，没有处理未消费 body。
- `internal/httpapi/handler.go:106-116`：健康检查成功及 405 都没有处理未消费 body。
- `internal/httpapi/agent.go:95-106`：`/agent` 的 405/415 在设置连接读 deadline 之前返回。
- `internal/httpapi/agent.go:108-120`：读 deadline 只覆盖通过方法和 Content-Type 校验后的路径。
- `cmd/server/main.go:77-84`：服务器只有 `ReadHeaderTimeout`，没有覆盖上述请求 body 的读超时。

失败场景：客户端声明 `Content-Length: 100`，只发送 2 字节 body 后停止发送。对于 `GET /health`、`GET /agent` 和带 `Content-Type: text/plain` 的 `POST /agent`，Handler 已经生成 200/405/415，但客户端等待 300ms 后仍收不到响应，只能由测试自己的读 deadline 退出。

这不是单纯的连接收尾延迟。Go 1.25.1 的 `net/http` 在响应首次写出时会为连接复用自动消费最多 256 KiB 的剩余请求体（标准库 `server.go:1428-1454`）；当前这些路径没有读 deadline，慢速客户端可以长期占住连接和 goroutine，同时让预期响应无法送达。

只读 overlay 真实 TCP 探针已连续运行两轮，六个场景执行全部失败：

```text
health:                  read tcp ...: i/o timeout
agent wrong method:      read tcp ...: i/o timeout
agent wrong content type: read tcp ...: i/o timeout
```

探针命令：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -overlay=/tmp/agent-v2-week1-early-body-overlay.json \
  ./internal/httpapi \
  -run '^TestWeek1EarlyResponseDoesNotWaitForeverForBody$' \
  -count=2
```

修改要求：

1. 为**所有路由**的请求体读取和 net/http 自动 drain 建立明确的时间边界，不能只保护成功进入 `decodeAgentQuestion` 的请求。
2. `/agent` 的统一请求 deadline 必须在方法、Content-Type 等任何提前返回之前生效；否则 405/415 仍可绕过。
3. 对不准备读取 body 的 `/health`、404、405、415 响应，应明确选择有界 drain 或关闭连接，避免为了复用连接而无限等待。具体实现保持局部，不需要新增服务器框架。
4. 增加真实 `httptest.Server` + TCP 测试，至少覆盖 `/health`、`/agent` 405、`/agent` 415 和未知路径的未完成 body；断言客户端能及时收到预期状态，而不是仅检查 Handler 内部写出的 recorder 状态。
5. 修复后重跑正常 body、慢速 body、读取中取消和 keep-alive 回归，避免用关闭所有连接的方式无意改变正常请求行为。

### 2.2 [重要] 非法 LLM_BASE_URL 的启动错误会回显其中嵌入的凭据

位置：

- `internal/llm/client.go:329-332`：直接包装 `url.Parse(trimmed)` 的错误。
- `cmd/server/main.go:27-29`：启动失败会把该错误写入日志。
- `cmd/llm-smoke/main.go:24-28`：smoke 也会打印同一错误。

`url.Parse` 的 `*url.Error` 包含完整原始 URL。当前 `%w` 包装因此把 `LLM_BASE_URL` 原值带进公开错误。正常独立的 `LLM_API_KEY` 不会出现在这里，但操作者如果把账号、令牌或密钥误放进一个格式非法的 BaseURL，该秘密会被启动日志或 smoke 输出原样记录，违反项目“不泄露敏感信息”的固定边界。

已通过只读 overlay 对真实 `llm.NewClient` 复现，使用合成秘密 `sk-week1-review-secret`：

```text
NewClient() error echoes a credential embedded in the malformed base URL:
"llm: LLM_BASE_URL is not a valid URL: parse
 \"https://user:sk-week1-review-secret@example.com/v1\\x7f\":
 net/url: invalid control character in URL"
```

探针命令：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -overlay=/tmp/agent-v2-week1-url-secret-overlay.json \
  ./internal/llm \
  -run '^TestWeek1MalformedBaseURLErrorDoesNotEchoCredentials$' \
  -count=1 -v
```

修改要求：

1. 非法 BaseURL 的公开错误只保留 `LLM_BASE_URL` 配置名和固定描述，不包装或拼接包含原始 URL 的 `url.Error`。
2. 保留“非法 URL 会在网络请求前失败”的现有行为；不需要放宽 URL 校验。
3. 增加包含合成 userinfo/query 秘密的 malformed URL 回归测试，断言错误既不包含秘密，也不包含完整原始 URL。
4. 同一路径已被 `cmd/server` 和 `cmd/llm-smoke` 共用，修复 `llm.NewClient` 的错误构造即可覆盖两个入口；无需在两个命令里分别做字符串清洗。

## 3. 八个固定审查维度

| 维度 | 结论 | 证据与说明 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | `cmd`、`internal` 全部 Go 文件 `gofmt -l` 无输出；`go vet ./...` 与提交范围 `git diff --check` 通过；目录职责和命名一致。 | 无需修改。 |
| 逻辑正确性 | 有问题 | 2.1 中 Handler 已决定响应，但请求体未消费使客户端无法及时收到；其余结构化字段、工具预算、错误分类和 ID 生命周期未发现新的必须修改问题。 | 按 2.1 补齐所有提前返回路径。 |
| 异常处理 | 有问题 | 2.2 的 URL 解析错误把敏感配置原文带入启动错误；2.1 的提前响应路径缺少 body 收尾策略。其他模型/工具错误分类和 `errors.Is`/`errors.As` 保留正常。 | 按 2.1、2.2 局部修复。 |
| 性能问题 | 有问题 | 2.1 可让连接和 goroutine 长期阻塞在自动 drain；正常 Agent 没有每请求重复编译，模型/工具输入输出均有大小和次数上限。 | 为未消费 body 设置有界策略并做真实网络回归。 |
| 并发安全 | 通过 | `go test -race -count=1 ./...` 全部通过；Agent 并发复用、请求 ID 隔离和日志缓冲测试通过，未发现共享可变 runState。 | 无需修改。 |
| 安全性 | 有问题 | 2.2 是实际可复现的凭据入日志路径；2.1 提供慢连接资源占用入口。独立 API Key、Prompt、Answer 和工具数据的既有脱敏未发现其他必须修改问题。 | 修复原始 URL 回显与 body 时间边界。 |
| 可维护性 | 通过 | 模型调用仍只有 `llm.Client` 一条路径；没有新增平行 Runtime、供应商网关或全局执行状态。两个问题都可在现有包内局部解决。 | 不引入新框架。 |
| 可测试性 | 有问题 | 常规测试覆盖率高且真实执行，但 2.1 需要真实 TCP 才能暴露，recorder 测试看不到 net/http drain；2.2 缺少 malformed URL 含秘密的断言。两个 overlay 反例均稳定失败。 | 将探针转化为仓库内确定性回归测试。 |

## 4. 实际验证结果

以下常规命令均在当前 HEAD 实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
env -u GOROOT "$GO" test -cover -count=1 ./internal/...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check baa9c5f^..HEAD
```

覆盖率诊断（不是质量结论的替代）：

```text
agent             97.4%
config           100.0%
httpapi           97.7%
jsonstrict        92.9%
llm               97.1%
structuredoutput  95.9%
tool              93.8%
```

两个专项 overlay 探针按预期失败，分别证明 2.1 和 2.2。它们是审查反例，不与常规测试全通过矛盾，也没有修改仓库生产代码或测试代码。

## 5. 已知限制与后续

- 本轮没有重新消耗真实模型调用；结论基于代码审查、确定性 Fake 上游、真实 Agent/llm.Client 和真实 TCP/HTTP 探针。
- 未列出当前内置语料不可触发的 Unicode 检索细节、上游错误连接复用、部署环境 tzdata、文档措辞等低优先级事项。
- 请实现模型优先修复上述两项并交付 diff；本会话再做针对性复审。当前不自动修改代码、不提交，也不进入第 2 周方案。
