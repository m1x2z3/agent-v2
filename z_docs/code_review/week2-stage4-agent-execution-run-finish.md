# 第 2 周第 4 阶段审查：Agent 同步执行与 Run 结果落库

- 日期：2026-12-02
- 审查对象：当前工作树中第 2 周第 4 阶段全部生产代码、测试、生产接线与文档改动
- 初审结论：发现 2 项必须修改问题，详见第 6 节。
- 复审结论：**审查通过，没有发现必须修改的问题。** 两项问题均已修复并由自动化测试、真实 PostgreSQL 和真实服务复测确认，详见第 8 节。

## 1. 当前阶段与剩余阶段

当前阶段：第 2 周第 4 阶段，Agent 同步执行与 Run 结果落库。

剩余阶段：第 5 阶段，查询 API 与重启验收。

本阶段没有提前实现 GET/List API、异步 Worker、Outbox、Inbox、租约、Checkpoint、新表或新迁移；`/agent` 仍保持临时执行、不落库。

## 2. 改动文件与方案一致性

实际改动均在阶段范围内：

- 新增 `internal/store/run_completion.go`，实现 `FinishRun`、`FailRun`、running 行锁、成功事务和输入校验。
- 修改 `internal/store/runs.go`，扩展 Run/TokenUsage/ToolCall/RunResult，并新增独立 `GetRunResult`。
- 新增 `internal/store/run_completion_test.go`、`run_completion_integration_test.go`，扩展 `runs_test.go`、`runs_integration_test.go`。
- 修改 `internal/httpapi/runs.go`，接入 Agent 执行、成功/失败收尾和终态重放；修改 `agent.go`，共享 Agent 错误分类；修改 `handler.go` 与 `cmd/server/main.go`，接入整请求 Timeout 和运行配置。
- 扩展 `internal/httpapi/runs_test.go`、`agent_test.go`、`conversations_test.go`。
- 修改 `internal/llm/client.go`、`internal/agent/chain.go`、`tool_loop_runtime.go`，解析并汇总可选 Usage，包含工具决策的模型调用；补充对应测试。
- 修改 `internal/structuredoutput/types.go` 及测试，拒绝 Summary/Answer 中的 NUL。
- 更新 README、阶段方案和 17 周总计划状态；DSH 方案仅作为参考文档，不属于生产实现。

没有引入只有单一调用方的 Service 层，也没有扩大数据库 Schema 或供应商边界。

## 3. 行为变化

固定主链路已经接通：

```text
StartRun 短事务
  -> created=true：Agent.Run（数据库事务外）
       -> FinishRun 短事务：assistant + tool_calls + summary/token + succeeded
       -> FailRun：failed/canceled + 稳定错误分类
  -> created=false：
       -> running：409 RUN_IN_PROGRESS
       -> 终态：GetRunResult，返回数据库原结果，不重新执行 Agent
```

其他行为：

- runs 整请求使用 `AGENT_REQUEST_TIMEOUT`；Store 每次操作继续使用 `DATABASE_TIMEOUT`。
- FinishRun/FailRun 使用 `context.WithoutCancel`，再由 Store 添加有界 Timeout。
- FinishRun 失败返回 500 `RUN_PERSISTENCE_FAILED`，不自动二次 FailRun。
- 无模型配置在候选 ID 生成和 StartRun 前返回 503，不制造必然失败的 Run。
- 一次 Agent Run 汇总所有模型调用的 Usage；任意一次缺少 Usage 时最终为 nil，数据库 Token 为 NULL。
- 失败 Run 不保存部分 Answer 或部分工具轨迹。

## 4. 实际验证结果

### 4.1 普通测试与静态检查

实际执行：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

结果：测试、vet、build 全部通过；gofmt 无输出，diff 无空白错误。

### 4.2 真实 PostgreSQL 全量 race

实际执行：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 ./...
```

结果：全部包通过，真实集成测试实际执行，没有 Skip。覆盖了成功事务、Assistant/工具冲突整体回滚、GetRunResult、双租户隔离、并发 Finish、Finish/Fail 竞争、行锁超时后重试和预取消等关键路径。

### 4.3 真实服务验收

使用真实 `cmd/server`、本机 PostgreSQL 和本地可控 OpenAI 兼容 Fake 上游验证：

| 场景 | 实际结果 |
| --- | --- |
| 首次成功 | 201、succeeded；2 条消息、1 条工具记录；Token 汇总为 40/20/60 |
| 同 key 终态重放 | 200，原 Run 结果，模型调用数不增加 |
| 服务重启后重放 | 200，仍返回同一持久化 Run |
| running 同 key 重放 | 409 `RUN_IN_PROGRESS`，原请求继续执行，没有第二次 Agent |
| 真实客户端断连 | Run 最终为 canceled，finished_at 已写入 |
| 上游 429 | 首次 429，Run 为 failed；重放 200 failed，不重新调用模型 |
| 无 LLM Key | 503 `MODEL_NOT_CONFIGURED`，Run 数不增加 |
| `/agent` | 正常返回，但 Run 数不变 |

真实断连探针第一次因脚本沿用旧的上游调用计数基线而过早关闭连接；修正为取消场景自己的计数基线后完整重跑，canceled 落库通过。这是诊断脚本问题，不是产品测试失败。

同时真实复现了首次响应与重放不一致：

```json
{
  "first_answer": "  最终答案  ",
  "replay_answer": "最终答案",
  "first_summary": "  任务摘要  ",
  "replay_summary": "任务摘要"
}
```

### 4.4 日志核对

真实服务日志只记录 request/run ID、状态、耗时、稳定错误码和工具数量。未发现 Question、Answer、Summary、Idempotency-Key、工具参数/结果、API Key、数据库 DSN、原始模型响应或原始数据库错误泄露。

## 5. 初审八维度审查

### 5.1 代码规范：通过

证据：gofmt、vet、build、diff 检查通过；目录和文件职责符合方案，Store 收尾、结果查询、HTTP 编排、错误分类和 Usage 累计各自归属明确。

处置建议：无必须修改项。

### 5.2 逻辑正确性：有问题

证据：主执行链路和终态竞争正确，但 `internal/store/run_completion.go:267-272` 在落库前修剪 Answer/Summary，`internal/httpapi/runs.go:202-224` 的首次 201 响应却直接使用未修剪的 Agent 原值。真实服务已复现首次响应与数据库重放文本不同。

处置建议：修复第 1 项必须修改问题，保证首次响应使用与实际落库相同的规范化文本。

### 5.3 异常处理：有问题

证据：429、超时、普通失败和取消均能进入有界收尾；FinishRun 失败没有不安全的二次覆盖。但 `internal/httpapi/agent.go:318-339` 的三个取消分支重新构造 `agentFailure` 时只保留 Status/Code，丢弃前面提取的 Stage/Op；`internal/httpapi/runs.go:278-284` 因此向 FailRun 写入空阶段信息。真实 canceled 行核对结果为 `REQUEST_CANCELED|NULL|NULL`，不符合方案第 1.1 节的明确契约。

处置建议：修复第 2 项必须修改问题；取消时覆盖 HTTP/Run 状态和错误码，但保留已知 Stage/Op。

### 5.4 性能问题：通过

证据：模型调用不占用数据库事务；StartRun、FinishRun、GetRunResult 和 FailRun 都有单次操作 Timeout。成功工具按 Run 一次有序查询，没有 N+1；幂等重放不重新执行模型或工具；没有无界重试、后台任务或额外轮询。

处置建议：无必须修改项。

### 5.5 并发安全：通过

证据：running Run 使用 `SELECT ... FOR UPDATE` 和状态条件保证收尾竞争只有一个获胜；真实并发 Finish、Finish/Fail 竞争和 running 重放验证通过。Usage 保存在每次 Run 私有状态，Agent 并发测试和全量 race 通过，没有发现共享可变状态或数据竞争。

处置建议：无必须修改项。

### 5.6 安全性：通过

证据：SQL 参数化并显式限定 tenant；跨 tenant 查询返回未找到。Answer/Summary、Tool JSON、Token 和 ID 均有边界校验，JSONB 输入递归拒绝重复 key、NUL 和非法 UTF-8。真实日志和稳定 HTTP 错误未泄露敏感输入、密钥、模型正文、工具数据或原始数据库错误。

处置建议：无必须修改项。

### 5.7 可维护性：通过

证据：独立 GetRunResult 避免扩张 StartRun 职责；`/agent` 与 runs 共享错误分类；Store 事务保持包内私有；没有提前引入 Service、通用事务框架或后续查询 API。本次需要修正的两处都可在现有边界内完成，不需要调整架构。

处置建议：无必须修改项。

### 5.8 可测试性：有问题

证据：现有确定性 Fake、真实 PostgreSQL 和真实服务测试覆盖了大量成功、失败、取消、回滚与并发路径，且断言能够真实失败；但当前测试未捕获“带首尾空白的首次响应与重放不一致”，取消测试也只验证了 canceled/code，没有验证已有 Stage/Op 被保留，因此两个契约缺陷均在测试全绿时存在。

处置建议：随两项修复分别增加回归测试，并在修复后重新执行普通测试、真实 PostgreSQL race 和对应真实服务场景。

## 6. 初审必须修改问题（复审确认均已修复）

### 6.1 首次 201 响应与数据库重放的 Answer/Summary 不一致

- 位置：`internal/httpapi/runs.go:202-224`、`internal/store/run_completion.go:267-272`。
- 原因：Store 的 `validateFinishRun` 对 Answer 和 AnalysisSummary 执行 `strings.TrimSpace`，首次响应却直接使用 `agentResult` 原始文本。
- 后果：同一个持久化 Run 的首次 201 与后续 200 重放语义不一致；客户端首次看到的内容并不是实际保存和以后可重放的内容。
- 修复建议：在调用 FinishRun 前用同一规则生成规范化 Answer/Summary，并同时用于 FinishRun 参数和首次响应；或由 Store 返回实际保存的文本供 HTTP 使用。避免再维护两套不同规范化路径。
- 必补测试：模型返回带首尾空白的 Summary/Answer，断言首次 201、FinishRun 实际参数及终态 200 重放的文本一致。

### 6.2 取消分类丢失已提取的 Stage/Op

- 位置：`internal/httpapi/agent.go:318-339`，落库影响点 `internal/httpapi/runs.go:278-284`。
- 原因：请求 Context 已取消、错误链含 `context.Canceled`、LLM code 为 canceled 三个分支都返回新的 `agentFailure{Status: 0, Code: ...}`，没有携带 `failure.Stage` 和 `failure.Op`。
- 后果：在 analysis、tool_decision 等已知阶段取消时，Run 只保存 `REQUEST_CANCELED`，error_stage/error_op 为空，未达到方案“取消收尾保存稳定错误 code/stage/op”的验收契约。
- 修复建议：三个取消分支保留已经从 StageError 提取的 Stage/Op；没有 StageError 的普通取消仍允许为空，不伪造阶段。
- 必补测试：分别覆盖三个取消分支，使用带 StageError 的取消错误，断言 `FailRunParams` 同时包含 `REQUEST_CANCELED`、canceled 状态和原 Stage/Op；保留无 StageError 时为空的用例。

## 7. 已知限制

- 本轮真实服务使用本地可控 OpenAI 兼容 Fake 上游，没有调用真实 DeepSeek 或其他真实模型；不能据此宣称真实供应商验收通过。
- 真实数据库验证使用本机 PostgreSQL 17.12，没有启动 Compose PostgreSQL 16。
- 真实服务验收向本机 `agent_v2` 数据库写入了验收数据；自动化集成测试仍使用唯一临时 schema 并清理。
- 进程崩溃或 FinishRun 结果不确定时仍可能留下 running Run，本阶段不自动接管或重跑。
- 当前没有 GET/List API；`/agent` 仍是临时执行。完整查询与重启验收属于第 5 阶段。

初审完成后停等实现模型修复，本会话未直接修改生产代码或测试。

## 8. 修复后复审

### 8.1 两项问题修复核对

1. **首次响应与重放一致性：已修复。** `internal/httpapi/runs.go:202-229` 先按 Store 相同规则规范化 Answer/Summary，再将同一组值同时用于 FinishRun 和首次 201 响应。`internal/httpapi/runs_test.go:1002-1046` 新增首尾空白回归测试，检查首次响应、FinishRun 参数和重放文本。真实服务复测的 `consistent=true`，首次与重放的 Answer/Summary 均为修剪后的相同文本。
2. **取消 Stage/Op 保留：已修复。** `internal/httpapi/agent.go:318-354` 的请求 Context 取消、错误链取消和 LLM canceled 三个分支都保留已提取的 Stage/Op；普通无 StageError 取消仍保持为空。`internal/httpapi/agent_test.go:1342-1372` 覆盖三个分支和普通取消，`internal/httpapi/runs_test.go:467-475` 检查实际 FailRun 参数。真实断连后的数据库记录为 `canceled|REQUEST_CANCELED|analysis|model`。

两处修复均在现有 HTTP 边界内完成，没有改变 Store 契约、数据库 Schema、API 形状或阶段范围，也没有引入新的生产依赖。

### 8.2 复审实际验证

重新执行：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 ./...
```

结果：普通测试、vet、build、真实 PostgreSQL 全量 race 全部通过，真实集成测试实际执行，没有 Skip；gofmt 和 `git diff --check` 通过。

重新构建真实 `cmd/server` 并运行本地可控上游完整验收：

- 首次 201 与重放 200 的 Answer/Summary 一致。
- 成功落库、重启后重放、running 409、真实断连 canceled、429 失败及终态重放、无 Key 503 零写入、`/agent` 不落库均保持通过。
- 真实 canceled 行的 error_stage/error_op 分别为 `analysis`/`model`。
- 复审日志仍只含 ID、状态、耗时、稳定错误码和工具数量，未发现敏感信息泄露。

### 8.3 复审八维度结论

1. **代码规范：通过。** 修复代码格式、命名和注释清晰，静态检查通过，职责仍归属现有 HTTP 文件。无必须修改项。
2. **逻辑正确性：通过。** 首次响应与落库使用同一规范化值，真实首次/重放结果一致。无必须修改项。
3. **异常处理：通过。** 三个取消分支保留已知 Stage/Op，无 StageError 时不伪造；其他错误分类和收尾行为未回归。无必须修改项。
4. **性能问题：通过。** 仅增加两次有界字符串规范化，没有新增查询、重试、模型调用或后台任务。无必须修改项。
5. **并发安全：通过。** 修复只使用请求局部值，没有共享可变状态；全量 race 与真实 running/cancel 场景通过。无必须修改项。
6. **安全性：通过。** 未扩大响应、日志或错误内容，未引入敏感信息泄露；真实日志复核通过。无必须修改项。
7. **可维护性：通过。** 修复复用现有规范和错误分类结果，没有新增重复抽象或跨层依赖。无必须修改项。
8. **可测试性：通过。** 新增测试直接断言两项缺陷的关键结果，覆盖三个取消分支及普通取消，断言能够真实失败；真实服务和 SQL 又独立验证了数据库结果。无必须修改项。

**当前必须修改问题：无，第 2 周第 4 阶段复审通过。**

已知限制与第 7 节相同：本轮没有调用真实模型，使用本机 PostgreSQL 17.12；崩溃恢复和 GET/List API 仍不属于本阶段。

复审完成，停等用户明确确认；不自动提交或进入第 5 阶段。
