# 第 1 周第 4 阶段代码复审：受控 ToolLoopRuntime 与只读工具

- 复审日期：2026-12-01。
- 复审对象：针对 `week1-stage4-controlled-tool-loop.md` 中唯一必须修改项的最新修复。
- 复审结论：**通过；原问题已关闭，本次没有发现新的必须修改问题。**
- 报告范围：沿用上一轮要求，不列低优先级或风格问题。

## 1. 原问题修复情况

原问题：`action` / `Action`、`timezone` / `TIMEZONE`、`query` / `QUERY` 等大小写变体可绕过精确重复 key 检查，并被 `encoding/json` 依次解码到同一结构体字段，产生后值覆盖。

本次实际修复：

- 新增 `internal/jsonstrict/fields.go`，通过目标 struct 的 JSON tag 得到允许字段集合，要求所有顶层 key 精确匹配。
- `internal/structuredoutput/decode.go:87-99` 在标准库解码前调用 `jsonstrict.CheckExactFields`，覆盖 TaskAnalysis、ToolDecision 和 FinalAnswer。
- `internal/tool/arguments.go:43-52` 在工具参数解码前独立调用同一检查，没有依赖 structuredoutput 已经校验的假设。
- 检查只作用于已知 Schema 的顶层字段，不递归限制 Arguments 内普通 JSON 数据；工具 Executor 再按各自参数 Schema 校验嵌套 Arguments，边界划分正确。
- 非精确字段统一进入 `ErrInvalidJSON` 或 `ErrInvalidArguments`，错误只包含截断后的字段名，不包含字段值。

因此，上一轮的实际攻击输入现在会在 decode 阶段被拒绝，不会再进入 `call_tool` 执行分支。

## 2. 回归测试核对

已确认新增并真实执行以下测试：

- `TestDecodeRejectsCaseVariantFields`：覆盖 `action` / `Action`、单独的 `Action`、`summary` / `Summary`、`answer` / `Answer`。
- `TestDecodeAllowsCaseVariantNestedArguments`：确认外层 Schema 不错误限制嵌套 Arguments，留给具体工具校验。
- `TestInvokeRejectsCaseVariantArguments`：覆盖 `timezone` / `TIMEZONE`、单独的 `Timezone`、`query` / `QUERY`。
- `TestAgentRejectsCaseVariantDecision`：覆盖完整 Agent 链，确认错误为 `tool_decision/decode`、只发生分析和决策两次模型调用、没有 ToolCalls，也不进入 FinalAnswer。
- 原有 `TestAgentRejectsAmbiguousDecision` 继续通过，精确重复 key 防护没有回归。

上一轮通过只读 overlay 注入的同一个专项反例 `TestReviewRejectsCaseVariantAction` 也已重新执行，结果由原来的复现失败变为 **PASS**。

## 3. 验证结果

以下命令均已在当前最新工作树上实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
```

同时通过：

```bash
git diff --check

env -u GOROOT "$GO" test ./internal/structuredoutput ./internal/tool ./internal/agent \
  -run 'CaseVariant|AmbiguousDecision' -count=1 -v

env -u GOROOT "$GO" test -overlay=/tmp/agent-v2-review-overlay.json \
  ./internal/structuredoutput -run '^TestReviewRejectsCaseVariantAction$' -count=1 -v
```

## 4. 阶段状态与已知限制

- 第 4 阶段代码复审通过，可以按用户当次 Git 指令提交；本会话不自动提交。
- 本次没有重复调用真实模型；真实 `get_current_time` 路径仍采用实现方已记录的 smoke 证据，Fake 上游与真实模型验证不混为一谈。
- 剩余阶段为第 1 周第 5 阶段。等待用户明确确认后再拟方案，不自动展开。
