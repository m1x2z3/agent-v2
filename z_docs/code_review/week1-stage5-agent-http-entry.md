# 第 1 周第 5 阶段代码审查：同步 Agent HTTP 入口

- 审查日期：2026-12-01。
- 审查对象：当前工作树相对第 4 阶段提交 `07ae47a` 的实际实现，包括未跟踪的 HTTP 新文件。
- 对照方案：`z_docs/plan/week1-stage5-agent-http-entry.md`。
- 审查结论：**暂不通过，有 3 项需要修改的问题。**
- 报告范围：只列影响超时、错误语义、资源边界或测试可靠性的实质问题，不列格式和低优先级建议。

## 1. 当前阶段与改动范围

当前处于第 1 周第 5 阶段。修复本报告问题并复审通过后，才确认第 1 周闭环；不提前进入第 2 周。

本次审查覆盖：

- `internal/httpapi/handler.go`
- `internal/httpapi/agent.go`
- `internal/httpapi/ids.go`
- `internal/config/config.go`
- `cmd/server/main.go`
- 上述代码对应测试、`.env.example`、README 和计划状态。

实际实现已经在同一 `cmd/server` 中提供 `/health` 和 `POST /agent`，复用启动时构造一次的 Agent；成功响应包含 answer、结构化 ToolCalls、request/run ID。严格输入、无 Key 503、429/502/504 映射、单条结束日志、取消不写响应和并发复用均有实现与测试。

## 2. 必须修改的问题

### 2.1 [重要] 整请求超时没有覆盖请求体读取

位置：

- `internal/httpapi/agent.go:111-115`
- `internal/httpapi/agent.go:132-135`
- `cmd/server/main.go:77-84`

当前先在 `decodeAgentQuestion` 中执行 `io.ReadAll`，直到请求体读取和校验完成后才创建 `context.WithTimeout`。`cmd/server` 只有 `ReadHeaderTimeout`，没有请求 body 的 ReadTimeout。

因此 `AGENT_REQUEST_TIMEOUT` 实际只约束 `Agent.Run`，不是方案、配置注释和 README 声明的“整个 POST /agent 请求”。

具体失败场景：

- 客户端缓慢发送一个不超过 16 KiB 的请求体，可以长期阻塞在 `io.ReadAll`；即使已经超过 6m，也不会触发本配置的 504。
- 请求体读取期间客户端取消若表现为 read error，当前会尝试写 400 `INVALID_REQUEST`，而不是按取消契约不写响应并记录 `status=0`。

修改要求：

1. 在请求入口确定统一 deadline，使 body 读取和 Agent 执行共享同一个总预算。
2. 让真实网络 body 读取实际受到 read deadline 或服务器读超时约束。**仅把 `context.WithTimeout` 移到 ReadAll 前面不够**，派生 Context 不会自动中断已经阻塞的网络 Read。
3. body 读取失败时检查请求 Context：客户端取消不写响应、日志 status=0；服务器请求 deadline 到达按 504 处理。
4. 增加真实 `httptest.Server` 网络测试：慢速 body 超过请求预算必须及时终止；读取中取消不得写 400/500，且只写一条 status=0 日志。
5. 若实现选择缩小配置语义而不是补齐请求读取超时，必须先报告方案变化并等待确认，不能只改文档掩盖当前差异。

### 2.2 [重要] 工具自身 2 秒超时被误映射为整请求 504

位置：`internal/httpapi/agent.go:326-347`。

`tool.Executor.Invoke` 的工具自身超时也包装 `context.DeadlineExceeded`，并通过 `StageError` 保留到 HTTP 层。当前 `classifyAgentError` 对任何 `DeadlineExceeded` 都直接返回 504 `REQUEST_TIMEOUT`。

具体失败场景：工具因调试器断点、机器休眠或调度停顿超过自身 2s 预算，而 6m 请求预算仍充足，客户端却收到“整请求超时”。方案要求这种工具执行失败返回 502 `AGENT_FAILED`。

修改要求：

1. 错误分类时传入请求 Context，优先检查请求 Context 自身是否已经 Canceled/DeadlineExceeded。
2. `llm.CodeTimeout` 继续映射 504；请求仍存活时的 `StageTool/execute + context.DeadlineExceeded` 应进入 502。
3. 客户端取消仍不写响应，不被后续 llm/tool 分类覆盖。
4. 增加两个同形错误对照测试：活动请求 Context + 工具 Deadline → 502；已到期的请求 Context + Deadline → 504。

已通过只读 overlay 对真实 `classifyAgentError` 复现：

```text
tool-local timeout mapped to status=504 code=REQUEST_TIMEOUT, want 502/AGENT_FAILED
```

### 2.3 [重要] 新环境变量未加入测试环境清理，默认配置测试会受外部环境污染

位置：`internal/config/config_test.go:59-69`。

`clearConfigEnv` 没有包含 `envAgentRequestTimeout`。开发者在支持的环境变量配置下运行测试时，默认值、`.env` 覆盖和优先级测试都会受到外部进程设置影响。

实际复现命令：

```bash
AGENT_REQUEST_TIMEOUT=17s env -u GOROOT \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test ./internal/config -run '^TestLoadUsesDefaults$' -count=1 -v
```

实际结果：测试失败，`AgentRequestTimeout` 为 17s，而默认期望为 6m。

修改要求：把 `envAgentRequestTimeout` 加入统一清理列表，保留上述外部环境下的回归验证，确保所有配置测试都从确定状态开始。

## 3. 八个固定审查维度

| 维度 | 结论 | 证据与说明 |
| --- | --- | --- |
| 代码规范 | 通过 | 修改的 Go 文件 `gofmt -l` 无输出，`git diff --check` 通过；包和文件职责基本清晰。 |
| 逻辑正确性 | 有问题 | 见 2.1、2.2；ID 生命周期、严格字段、ToolCalls 空数组和主要路由逻辑未发现其他阻断问题。 |
| 异常处理 | 有问题 | 工具 Deadline 与请求 Deadline 混为一谈，body 读取期间取消也会误写 400；其余 Agent 错误使用固定响应并保留安全分类日志。 |
| 性能问题 | 有问题 | body 有 16 KiB 空间上限但缺少读取时间上限，见 2.1；Agent 启动时只构造一次，没有每请求重复编译 Chain。 |
| 并发安全 | 通过 | `go test -race -count=1 ./...` 全部通过；请求状态独立，Agent 并发复用和 ID 隔离测试通过。 |
| 安全性 | 通过（本报告范围内） | 输入拒绝重复/未知/大小写变体字段；错误和日志不回显 Question、Answer、Prompt、工具数据、原始错误或 API Key。body 读取资源边界归入 2.1。 |
| 可维护性 | 通过（本报告范围内） | HTTP DTO、ID 生成和错误映射职责明确，没有新增 Runner 接口或第二条模型路径。 |
| 可测试性 | 有问题 | 正常测试覆盖成功、主要失败、超时、取消、日志和并发，但配置测试隔离存在 2.3 的实际失败；2.1、2.2 需要补对应回归测试。 |

## 4. 验证结果

以下常规命令均已在当前工作树实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
git diff --check
```

修改文件的 `gofmt -l` 也无输出。

另有两个专项反例按预期暴露问题：

- 外部 `AGENT_REQUEST_TIMEOUT=17s` 下默认配置测试失败，证明 2.3。
- 工具本地 Deadline 探针得到 504 而非 502，证明 2.2。

这些专项失败是问题复现证据，不与上述常规测试全通过相矛盾。

## 5. 真实验证与已知限制

- 本次没有重复消耗真实模型调用；README 中记录了真实 curl 成功与响应/日志 ID 对应，本会话只核对了记录与代码契约，未重新执行真实请求。
- Fake 上游测试与真实模型证据继续分开，不把 Fake 通过描述成真实模型验证。
- 除上述 3 项外，本报告不列低优先级文档、注释或补充边界测试建议。

请实现模型修复后交付最新 diff，本会话再复审；不自动确认第 1 周完成。
