# 第 1 周第 5 阶段代码复审：同步 Agent HTTP 入口

- 复审日期：2026-12-01。
- 复审对象：首轮审查后工作树中的最新实际改动。
- 对照方案：`z_docs/plan/week1-stage5-agent-http-entry.md`。
- 首轮报告：`z_docs/code_review/week1-stage5-agent-http-entry.md`。
- 复审结论：**通过，首轮 3 项必须修改的问题均已关闭，本轮没有发现新的必须修改问题。**

## 1. 当前阶段与剩余工作

当前仍处于第 1 周第 5 阶段。本轮代码复审通过；等待用户确认后，再由用户决定是否提交。提交前不把“已提交”或“第 1 周已闭环”当成本次复审已经验证的事实。

第 1 周没有剩余实现阶段；用户确认并完成提交后，才进入第 2 周方案阶段。本次没有实施生产代码或测试代码修改，也没有自动提交。

## 2. 改动文件与行为变化

本阶段实际改动覆盖：

- `internal/httpapi/agent.go`：`POST /agent` 编排、统一请求 deadline、严格输入解析、错误映射、结束日志与响应 DTO。
- `internal/httpapi/ids.go`：基于 `crypto/rand` 的 request/run UUID v4。
- `internal/httpapi/handler.go`：`NewHandler` 与路由接入。
- `cmd/server/main.go`：启动时构造一次 Agent；无 API Key 时保留健康检查，`/agent` 返回 503。
- `internal/config/config.go`：新增默认 6m 的 `AGENT_REQUEST_TIMEOUT`。
- 对应测试、`.env.example`、README 和计划文档。

本轮修复后的关键行为：

1. 请求体读取和 `Agent.Run` 共用同一请求 deadline；真实网络 body Read 同时受连接读 deadline 约束。
2. 请求仍存活时，工具自身的 `DeadlineExceeded` 返回 502 `AGENT_FAILED`；请求 deadline 到期和 LLM 超时仍返回 504。
3. body 读取期间客户端断开不写虚构响应，结束日志为 `status=0`、`code=REQUEST_CANCELED`。
4. 配置测试统一清理 `AGENT_REQUEST_TIMEOUT`，外部同名环境变量不再污染默认值测试。

## 3. 首轮问题逐项复核

### 3.1 请求体读取未纳入整请求超时：已修复

证据：

- `internal/httpapi/agent.go:108-120` 在 body 读取前建立统一 `context.WithDeadline`，并对真实连接的 `ResponseWriter` 调用 `http.NewResponseController(...).SetReadDeadline(deadline)`。
- `internal/httpapi/agent.go:274-290` 在 `io.ReadAll` 失败后检查请求 Context 和本请求 deadline，区分 504 与客户端取消，不再一律映射为 400。
- `internal/httpapi/agent_test.go:1193-1236` 使用真实 `httptest.Server` 和 TCP 连接发送不完整 body，验证 100ms 请求预算到期后返回 504，且只有一条对应结束日志。
- `internal/httpapi/agent_test.go:1238-1280` 在真实网络 body 读取期间断开客户端，验证不写响应，日志为 `status=0`、`code=REQUEST_CANCELED`。

两个网络用例连同错误分类用例重复运行 20 次通过；完整 `-race` 测试也通过。该问题关闭。

### 3.2 工具本地 Deadline 被误映射为 504：已修复

证据：

- `internal/httpapi/agent.go:362-390` 先检查请求 Context，再处理 `llm.CodeTimeout`；请求仍存活时，其余工具执行错误统一进入 502 `AGENT_FAILED`。
- `internal/httpapi/agent_test.go:1158-1191` 覆盖活动请求 Context + 工具 Deadline → 502、已到期请求 Context + Deadline → 504、已取消请求 → 不写响应，以及 LLM 超时 → 504。

首轮同形反例现在由仓库内回归测试直接覆盖并实际通过。该问题关闭。

### 3.3 配置测试受外部 `AGENT_REQUEST_TIMEOUT` 污染：已修复

证据：

- `internal/config/config_test.go:63-65` 已将 `envAgentRequestTimeout` 加入 `clearConfigEnv` 的统一清理列表。
- `internal/config/config_test.go:522-541` 增加专门的环境清理回归断言。
- 在外部设置 `AGENT_REQUEST_TIMEOUT=17s` 后，首轮失败的 `TestLoadUsesDefaults` 现已通过；同一污染环境下的完整 `internal/config` 测试也通过。

该问题关闭。

## 4. 八个固定审查维度

| 维度 | 结论 | 证据与说明 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | 所有改动 Go 文件的 `gofmt -l` 无输出，`git diff --check` 通过；HTTP 编排、ID、配置和启动职责保持清晰。 | 无需修改。 |
| 逻辑正确性 | 通过 | 首轮超时边界与错误语义问题分别由 `agent.go:108-120`、`agent.go:362-390` 修复；严格字段、ID 生命周期和空 ToolCalls 行为回归通过。 | 无需修改。 |
| 异常处理 | 通过 | body 读取错误按取消/请求超时/大小超限/普通读取失败分流；工具 Deadline 不再冒充整请求超时；错误响应不暴露原始内部错误。 | 无需修改。 |
| 性能问题 | 通过 | 16 KiB body 空间上限与连接读 deadline 同时生效；慢速不完整 body 的真实网络测试通过；Agent 仍只在启动时构造一次。 | 无需修改。 |
| 并发安全 | 通过 | `go test -race -count=1 ./...` 全部通过；真实网络取消/超时与并发复用测试通过，未发现共享请求状态或数据竞争。 | 无需修改。 |
| 安全性 | 通过 | 严格输入边界保持不变；固定错误响应和安全分类日志不回显问题、答案、Prompt、工具数据、原始错误或 API Key。 | 无需修改。 |
| 可维护性 | 通过 | 使用标准库 `ResponseController` 约束真实连接读取，没有新增平行 Runner、全局状态或额外框架；分类逻辑集中且对照测试明确。 | 无需修改。 |
| 可测试性 | 通过 | 三个首轮问题均有真实可失败的回归测试；配置环境污染反例转绿，网络用例重复 20 次通过，常规测试与 race 测试均实际执行。 | 无需修改。 |

## 5. 实际验证结果

以下命令均在最新工作树实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
git diff --check
```

所有改动 Go 文件的 `gofmt -l` 无输出。

专项复核也全部通过：

```bash
AGENT_REQUEST_TIMEOUT=17s env -u GOROOT "$GO" \
  test ./internal/config -run '^TestLoadUsesDefaults$' -count=1 -v

AGENT_REQUEST_TIMEOUT=17s env -u GOROOT "$GO" \
  test ./internal/config -count=1

env -u GOROOT "$GO" test ./internal/httpapi \
  -run 'TestAgent(SlowRequestBodyIsBoundedByRequestTimeout|CanceledDuringBodyReadWritesNoResponse)$|TestClassifyAgentErrorUsesRequestContext' \
  -count=20
```

## 6. 已知限制

- 本轮没有重新调用真实模型；结论来自确定性 Fake 上游、真实 Agent/llm.Client 和真实 TCP/HTTP 测试，不能替代新的真实模型 smoke。
- 本轮只处理并复核第 5 阶段及其首轮问题，没有扩大到第 2 周持久化、认证、并发配额或流式输出。
- 未执行 commit 或 push；等待用户明确指令。
