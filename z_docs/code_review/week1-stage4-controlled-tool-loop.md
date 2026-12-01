# 第 1 周第 4 阶段代码审查：受控 ToolLoopRuntime 与只读工具

- 审查日期：2026-12-01。
- 审查对象：当前工作树相对第 3 阶段提交 `325d20e` 的实际改动，包括未跟踪的新实现文件。
- 审查结论：**暂不通过，有 1 项必须修改的问题。**
- 报告范围：按要求只列影响正确性、安全边界或关键契约的问题，不列格式、风格和一般改进建议。

## 1. 当前阶段与改动范围

当前处于第 1 周第 4 阶段；修复本报告问题并复审通过后，才进入第 5 阶段。

本次审查覆盖：

- `internal/agent/chain.go`
- `internal/agent/tool_loop_runtime.go`
- `internal/agent/prompts.go`
- `internal/tool/executor.go`
- `internal/tool/arguments.go`
- `internal/tool/read_tools.go`
- `internal/jsonstrict/duplicates.go`
- `internal/structuredoutput/types.go`
- `internal/structuredoutput/decode.go`
- `cmd/agent-smoke/main.go`
- 上述实现对应的测试及 README、总计划状态更新。

实际主链保持为同一个 `Agent.Run` 和 Eino Chain，在 Analysis 与 FinalAnswer 之间插入 ToolLoopRuntime。已实现的控制边界包括 6 次工具、8 次 ToolDecision、10 次模型调用，静态工具白名单、严格参数、只读工具、输出大小限制和工具结果不可信标记。

## 2. 必须修改

### [重要] 大小写变体可以绕过重复 `action` 防护并触发工具执行

位置：

- `internal/structuredoutput/decode.go:83-98`
- `internal/jsonstrict/duplicates.go:85-105`
- 同类问题也存在于 `internal/tool/arguments.go:38-47`

当前 `jsonstrict` 只用精确字符串作为 map key 检测重复，例如 `action` 与 `Action` 会被视为两个不同 key。但随后的 `encoding/json` 在解码到 Go struct 时，会对字段名做不区分大小写的匹配；`DisallowUnknownFields` 也不会拒绝已知字段的大小写变体。因此两个 key 会依次写入同一个字段，后一个值覆盖前一个值。

可直接触发问题的决策：

```json
{
  "action": "answer",
  "Action": "call_tool",
  "tool_name": "get_current_time",
  "arguments": {}
}
```

实际结果不是拒绝，而是得到：

```text
action="call_tool" tool_name="get_current_time"
```

随后 `ToolLoopRuntime` 会按 `call_tool` 分支执行工具。这绕过了本阶段用于消除歧义 Action 的关键安全边界，必须修复。

工具参数也有同类问题。例如 `timezone` / `TIMEZONE`、`query` / `QUERY` 会被标准库映射到同一字段并发生后值覆盖，不能认为 Executor 的独立严格解码已经消除了这类歧义。

修改要求：

1. 在 `structuredoutput` 的结构化对象边界强制字段名与 Schema 精确匹配；即使只出现 `Action` 而没有 `action`，也应按未知字段拒绝。
2. 在两个工具的参数边界做同样的精确字段名校验，不能只依赖 `DisallowUnknownFields`。
3. 保留现有精确重复 key 检查，但不要把它当作大小写变体防护。
4. 不建议全局把所有嵌套 object key 都改成大小写不敏感去重；应在已知 Schema 的字段边界做最小精确校验，避免误伤大小写敏感的普通 JSON 数据。
5. 增加回归测试：
   - 上述混合大小写 `action` / `Action` 输入必须返回 `ErrInvalidJSON`，且工具执行次数为 0。
   - 单独的 `Action` 等非精确字段名必须被拒绝。
   - `timezone` / `TIMEZONE` 和 `query` / `QUERY` 必须返回 `ErrInvalidArguments`，不能由后一个值生效。

## 3. 验证结果

以下常规验证均已实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" fmt ./...
env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
```

`git diff --check` 也通过。常规测试全部通过并不能覆盖本报告的大小写变体反例。

另外使用只读 Go overlay 注入专项审查测试，直接调用真实 `DecodeToolDecision`，没有修改仓库中的生产代码或测试文件。专项测试因当前实现错误接受歧义决策而失败，复现输出为：

```text
ambiguous decision was accepted as action="call_tool" tool="get_current_time"
```

这次专项失败是上述问题的复现证据，不表示常规测试套件失败。

## 4. 真实验证与已知限制

- 本次审查没有重复消耗真实模型调用；实现方已在 README 记录一次成功的 `get_current_time` 真实工具路径。
- 自动测试使用本地 Fake 上游，不能替代真实模型 smoke；两者应继续分开记录。
- 除上述必须修改项外，本报告不列其他低优先级问题。

请实现模型修复该项并交付新 diff，本会话再进行复审；不自动进入第 5 阶段。
