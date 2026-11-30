# 第 1 周第 3 阶段代码审查：Eino 调用链与结构化输出

- 审查日期：2026-11-30
- 审查对象：当前工作区中的第 3 阶段实现
- 前置基线：第 2 阶段提交 `58176d4`
- 验收依据：`z_docs/plan/week1-stage3-eino-structured-output.md`
- 当前结论：未发现重要代码缺陷。两段 Eino Chain、三个结构化契约和主要验收条件均已实现；剩余 5 项低优先级问题，可在阶段收尾时处理。

## 1. 实际验证结果

以下命令全部通过：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go fmt ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -race -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./internal/agent -run TestAgent -v
```

`go mod tidy` 无变化。唯一直接新增依赖为 `github.com/cloudwego/eino v0.9.23`；`eino-contrib/jsonschema` 是 Eino 自身的间接依赖，符合方案约定。

第 1、2 阶段的 config、httpapi、llm 测试全部继续通过。本次审查没有重复消耗真实模型调用；实现方已在 README 记录真实 `agent-smoke`，记录表述问题见第 3.3 项。

## 2. 已确认符合方案的部分

- Eino Chain 真实编译六个 Lambda，成功 Run 恰好执行两次 `llm.Client.Chat`。
- 请求计数测试证明第二次调用真实发生，第二次 Prompt 同时携带原 Question 和第一次解析出的 Summary。
- runState 显式按值传递，Messages 和 Content 有清理逻辑，没有可变的 Agent 全局执行状态。
- 并发 Run 隔离测试在 race 下通过。
- TaskAnalysis、ToolDecision、FinalAnswer 都有严格单对象解析、64 KiB 限制、未知字段拒绝和业务语义校验。
- ToolDecision 使用 Action 与 RawMessage，互斥规则完整，没有任何工具执行路径。
- 有限代码围栏、稳定结构化错误和 StageError 均已实现。
- StageError 保留 `errors.As(*llm.Error)`、`errors.Is` 结构化 sentinel 和 Context 错误判断。
- 错误文本有测试保证不回显模型内容或 API Key。
- Eino 依赖只出现在 `internal/agent/chain.go`，没有泄漏到 llm、HTTP 或命令层。

## 3. 低优先级发现与建议

### 3.1 代码围栏规范化范围大于方案约定

位置：`internal/structuredoutput/decode.go:115`

实现会接受 ` ```json{"summary":"x"}``` `，即 `json` 标记后没有换行也能剥离。方案只允许去除独立首行和末尾围栏，两者不完全一致。

建议二选一：

1. 要求语言标记后必须换行，并增加拒绝测试。
2. 如果认为较宽行为更实用，由项目Owner明确接受后同步方案、README 和测试。

不要继续保持“实现接受、文档表示拒绝”的状态。

### 3.2 重复 JSON 键采用 last-wins 语义

位置：`internal/structuredoutput/decode.go:83`

标准库 `encoding/json` 和 `DisallowUnknownFields` 不检测重复键。例如两个相互矛盾的 `action` 字段会由后一个覆盖前一个。

本阶段没有工具执行，因此当前风险较低；但第 4 阶段接入工具后，这种歧义不值得保留。

建议：

- 最好在第 4 阶段前增加重复键检测并拒绝，至少覆盖 action、tool_name、arguments 和最终回答字段。
- 如果本阶段暂不处理，应记录为已知边界，并在第 4 阶段可信执行边界前关闭或明确防护。

### 3.3 真实 smoke 记录存在复现与证明力歧义

位置：`README.md:167`

记录中的 `answer` 与 `summary` 完全相同，仅凭输出无法直观看出第二次模型调用的作用；Fake 上游测试已经证明 Prompt 传播，因此这不是实现正确性问题。

另外，记录块包含 `question:`，但 `cmd/agent-smoke` 实际只输出 `summary:`、`answer:` 和 `configured_model=`，没有说明 question 是人工添加的记录。

建议：

- 标明 question 是人工记录，不是程序输出。
- 说明 answer 与 summary 相同是本次模型实际输出。
- 如果希望演示更直观，可以换一个答案自然不同于摘要的问题重跑，但不是必须。

### 3.4 缺少回答阶段无效 JSON 测试

位置：`internal/agent/chain_test.go:319`

answer/decode 当前只覆盖空 Answer 的 `ErrInvalidSemantics`，没有覆盖方案要求的回答阶段 `ErrInvalidJSON`。

建议增加第二次模型返回 `not json` 的用例，断言：

- `StageAnswer`
- `Op == "decode"`
- `errors.Is(err, structuredoutput.ErrInvalidJSON)`
- 上游调用次数为 2

### 3.5 parseAnswer 未按方案清理原始 Content

位置：`internal/agent/chain.go:152`

parseAnalysis 会清理 content，parseAnswer 返回前没有清理。当前链已结束且 Result 不携带原始内容，因此没有实际泄露或运行故障。

建议在返回前清空 content，保持节点契约一致；或者在方案中明确终节点无需清理的例外。

## 4. 验收建议

- 当前没有阻断第 3 阶段验收的重要问题。
- 建议至少补齐 answer-stage 无效 JSON 测试，并消除围栏契约与 smoke 记录歧义。
- 重复 JSON 键可以单列为第 4 阶段准入项，避免把有歧义的 ToolDecision 带入工具执行。
- parseAnswer 清理属于一致性改进，不影响当前运行结果。

实现模型修改后，重点做小范围复审即可，不需要重新执行完整的多轮审查流程。
