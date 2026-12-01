# 第 1 周代码总体审查复审

- 复审日期：2026-12-01。
- 复审对象：`z_docs/code_review/week1-overall-review.md` 两项问题修复后的最新工作树。
- 复审结论：**暂不通过。非法 BaseURL 凭据回显已关闭；未消费 body 的主路径已修复，但 request ID 生成失败的 500 提前返回仍残留同一问题。本轮只剩 1 项必须修改的问题。**

## 1. 当前阶段与改动范围

当前处于第 1 周总体审查的修复复审。修复剩余路径后再做一次针对性复审；不自动进入第 2 周，也不自动修改生产代码、测试代码或执行 Git 提交。

本次实际改动文件：

- `internal/httpapi/handler.go`
- `internal/httpapi/agent.go`
- `internal/httpapi/handler_test.go`
- `internal/llm/client.go`
- `internal/llm/client_test.go`

已经生效的修复：

1. `/health`、未知路由、`/agent` 405/415 和 body 读取失败路径，对未消费 body 声明 `Connection: close`，使 net/http 跳过自动 drain。
2. 无 body 的正常健康检查继续保持 keep-alive。
3. 非法 `LLM_BASE_URL` 的解析错误改为固定描述，只保留配置名，不再包装含原始 URL 的 `url.Error`。

## 2. 原问题复核

### 2.1 未消费 body 的自动 drain 阻塞：主要路径已修复，但仍有一条残留

已通过的代码与测试证据：

- `internal/httpapi/handler.go` 的 404、健康检查与 `closeUnreadBody` 覆盖对应路由。
- `internal/httpapi/agent.go:95-107` 覆盖 `/agent` 405/415。
- `internal/httpapi/agent.go:127-133` 及 `decodeAgentQuestion` 的 `bodyConsumed` 返回值覆盖 body 读取失败与完整读取后的校验失败。
- 新增真实 TCP 测试覆盖 `/health`、未知路由、`/agent` 405 和 `/agent` 415，及时收到预期状态且连接关闭。
- 新增同一 TCP 连接连续两次无 body 健康检查，证明正常 keep-alive 未被关闭。
- 首轮 overlay 原始反例连续运行 5 轮通过；新增提前响应/keep-alive 与既有慢速 body、读取中取消测试合并重复 20 次通过；新增提前响应和 keep-alive 测试另在 race 下重复 20 次通过。

### 2.2 非法 LLM_BASE_URL 回显嵌入凭据：已修复

代码与测试证据：

- `internal/llm/client.go:329-335`：`url.Parse` 失败时不再使用 `%w` 暴露 `*url.Error`，改为固定错误 `llm: LLM_BASE_URL is not a valid URL`。
- `internal/llm/client_test.go` 新增 malformed URL 的 userinfo、query、path 三类合成秘密用例，同时断言不泄露秘密、不包含原始 URL，并保留 `LLM_BASE_URL` 配置名。
- 首轮 overlay 原始凭据反例连续运行 5 轮通过；新增脱敏测试重复 100 次通过。

`cmd/server` 与 `cmd/llm-smoke` 共用该错误构造路径，因此两个入口同时得到修复。该问题关闭。

## 3. 剩余必须修改的问题

### 3.1 [重要] request ID 生成失败的 500 仍会阻塞在未消费 body 上

位置：`internal/httpapi/agent.go:86-91`。

`h.newRequestID()` 失败时，当前代码直接调用 `writeError(..., 500, ...)` 并返回。该路径发生在方法校验、Content-Type 校验和 `SetReadDeadline` 之前，也没有调用 `closeUnreadBody`。

因此只要随机源失败与未完成 body 同时出现，net/http 仍会在响应 flush 前自动 drain，客户端收不到已经决定的 500。随机源失败本身已有仓库测试通过替换 `newRequestID` 模拟，因此该分支是明确支持、需要保证响应行为的错误路径，不是不可达防御代码。

真实 TCP 只读 overlay 探针连续运行两次均失败：

```text
500 response was not flushed while request body remained incomplete:
read tcp ...: i/o timeout
```

复现命令：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -overlay=/tmp/agent-v2-week1-request-id-overlay.json \
  ./internal/httpapi \
  -run '^TestWeek1RequestIDFailureDoesNotWaitForUnreadBody$' \
  -count=2 -v
```

修改要求：

1. 在 request ID 生成失败的 500 返回前，对未消费 body 应用与 405/415 相同的连接关闭策略；最小修复可以是在 `writeError` 前调用现有 `closeUnreadBody(w, r)`，不需要新框架。
2. 增加真实 TCP 回归：替换 `newRequestID` 返回确定性错误，声明 `Content-Length: 100` 但只发送部分 body，断言及时收到 500 `INTERNAL_ERROR`，且连接关闭。
3. 保留现有无 body keep-alive、正常 `/agent`、慢速 body 504 和读取中取消行为。

## 4. 八个固定审查维度

| 维度 | 结论 | 证据与说明 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | 全部改动 Go 文件 `gofmt -l` 无输出；`go vet ./...` 和 `git diff --check` 通过；辅助逻辑保持在现有 HTTP 文件内。 | 无需修改。 |
| 逻辑正确性 | 有问题 | 主要提前响应路径已修复，但 `agent.go:86-91` 的 500 仍未执行 body 收尾，专项探针稳定复现。 | 按 3.1 补齐最后一个提前返回。 |
| 异常处理 | 通过（除 3.1 的响应交付） | URL 解析失败不再暴露原始 URL；既有 504、413、客户端取消和 `status=0` 分类未回归。 | 只需修复 3.1。 |
| 性能问题 | 有问题 | 普通路由的 drain 阻塞已关闭；3.1 在随机源失败时仍可让连接和 goroutine 等待未完成 body。 | 复用现有 `closeUnreadBody`。 |
| 并发安全 | 通过 | 全量 `go test -race -count=1 ./...` 及额外两轮全量 race 通过；网络专项重复运行未发现数据竞争。 | 无需修改。 |
| 安全性 | 通过（本轮范围内） | malformed BaseURL 中 userinfo/query/path 秘密均不再进入错误；普通慢速 body 提前响应路径已关闭。3.1 的资源边界残留单独列出。 | 修复 3.1。 |
| 可维护性 | 通过 | 修复集中在现有 Handler 与 llm 客户端，没有引入中间件框架、新配置项或平行调用链；剩余问题也可一行复用现有辅助函数。 | 不引入新抽象。 |
| 可测试性 | 有问题 | 新增真实 TCP 与脱敏测试有效，但 request ID 失败测试仍只用 recorder，无法覆盖 net/http 自动 drain；overlay 已证明该缺口。 | 将 3.1 探针转化为仓库内回归。 |

## 5. 实际验证结果

以下常规命令均实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" test -race -count=2 ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

原始两个专项反例均已转绿：

- 未完成 body 的 `/health`、`/agent` 405/415：原始 overlay 连续 5 轮通过。
- malformed BaseURL 凭据回显：原始 overlay 连续 5 轮通过。

新增回归稳定性验证也全部通过：

- 提前响应、keep-alive、慢速 body 和读取中取消：合并重复 20 次通过。
- 提前响应与 keep-alive：race 下重复 20 次通过，普通模式重复 100 次通过。
- URL 脱敏：重复 100 次通过。
- 修改的 `httpapi`、`llm` 包完整测试：重复 10 次通过。

只有 3.1 的 request ID 失败真实 TCP 探针连续两次按预期失败，证明剩余问题；它与常规测试全通过不矛盾。

## 6. 后续

请实现模型只补 3.1 及对应真实 TCP 测试即可，不需要重做本轮已经通过的其他修复。交付后再做针对性复审；不自动修改代码、不提交，也不进入第 2 周方案。
