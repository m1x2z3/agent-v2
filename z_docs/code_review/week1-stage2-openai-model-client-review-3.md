# 第 1 周第 2 阶段第三次审查：OpenAI 兼容模型客户端

- 审查日期：2026-11-30
- 上一轮审查：`z_docs/code_review/week1-stage2-openai-model-client-rereview.md`
- 当前结论：上一轮重要 URL endpoint 问题已真实修复；本轮未发现新的重要代码缺陷。剩余 5 项低优先级问题，其中 3 项是文档或证据缺口，2 项是边缘行为与错误文案问题。功能层面可以通过验收，低优先级项可在验收收尾时处理。

## 1. 上一轮目标验证

### 1.1 `%23`、`%3F` endpoint 问题：已修复

实现现在：

- 在 `internal/llm/client.go:354` 拒绝解码后 Path 含 `?`、`#` 的 BaseURL。
- 在 `internal/llm/client.go:361` 使用 `EscapedPath()` 重组路径。
- 在 `internal/llm/client.go:369-375` 对最终 endpoint 做解析往返检查。
- 通过 `TestNewClientRejectsEncodedQueryOrFragment` 覆盖 `%23`、`%3F` 拒绝路径。
- 通过 `TestChatPreservesEncodedPathSegments` 让 Fake Server 验证 `%2F`、`%20` 的实际 escaped path，而非只测试配置解析。

独立探针也确认 `/v1%23x` 的解码 Path 为 `/v1#x`，会被新增检查拦截。上一轮重要问题可以关闭。

### 1.2 文档与证据项

- 回环 HTTP 规则已体现在实现、`.env.example` 和 README，但阶段方案仍未同步。
- 真实 smoke 已在前一轮实际验证成功，但 README 仍没有实测延迟。
- 总计划仍停留在第 2 阶段待实现的旧状态。

## 2. 本轮验证结果

以下命令全部通过：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go fmt ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -race -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
```

手动复验：

- 无 API Key 时，smoke 在网络请求前失败，退出码 1。
- 无 API Key 时，server 可在 18099 启动，`GET /health` 返回 200。
- SIGTERM 优雅退出正常。
- 没有新增第三方依赖。

## 3. 剩余低优先级问题

### 3.1 编码点段未与明文点段一致规整

位置：`internal/llm/client.go:361`

`path.Clean` 作用于 `EscapedPath`，无法识别 `%2e%2e` 或 `%2f..%2f` 等编码点段。某些上游服务会先解码再规整路径，从而得到与本地校验不同的路由。

该问题不改变主机，也不再破坏 Query/Fragment，风险较低，但会让配置路径与实际路由难以对应。

建议：

- 在现有解码 Path 校验处拒绝点段穿越形式；或对解码 Path 做 Clean 并与 escaped 结果比对。
- 如果本阶段选择不处理，应记录为已知的兼容边界，不宣称支持任意编码路径。

### 3.2 非法 JSON 尾部被误报为第二个 JSON

位置：`internal/llm/client.go:234`

响应为“合法 JSON + HTML/垃圾尾部”时，第二次 Decode 返回语法错误，但当前文案仍是“contains more than one JSON value”。错误码 `LLM_INVALID_RESPONSE` 正确，仅诊断文案不准确。

建议：只有第二次 Decode 成功解出另一个值时才报告多个 JSON；语法错误单独描述为非法尾部数据。

### 3.3 阶段方案未同步回环 HTTP 规则

位置：`z_docs/plan/week1-stage2-openai-model-client.md:125`

实现、`.env.example` 和 README 已一致保留规则，方案第 5.2 节和文件头状态仍未更新。

建议由项目Owner确认该契约后同步文档；如果不批准，则应调整实现而不是仅修改文档。

### 3.4 真实 smoke 记录仍没有实测延迟

位置：`README.md:122`

真实 smoke 已成功并记录输出与模型，但表格缺少方案要求的延迟。提供 `time` 命令示例不等于实际数据。

建议实测补记；如果认为本阶段不需要延迟证据，也可以由项目Owner明确简化方案，避免为了非核心指标反复发起真实请求。

### 3.5 总计划仍停留在第 2 阶段待实现

位置：`z_docs/plan/agent-v2-mainline-first-17-weeks.md:11`、`z_docs/plan/agent-v2-mainline-first-17-weeks.md:458`

应更新为当前真实状态；项目Owner确认验收后，再标记为通过并指向第 3 阶段。

## 4. 验收建议

- 上一轮重要问题已关闭，本轮没有阻断验收的重要代码问题。
- 建议优先同步方案与总计划状态，避免多份文档继续冲突。
- 两个代码低优先级项可以修复后回归，也可以记录为已知限制，不影响当前最小模型客户端主线。
- 不需要为了本轮审查再次执行真实模型调用；已有真实成功证据，只有决定保留延迟要求时才需补一次测量。
