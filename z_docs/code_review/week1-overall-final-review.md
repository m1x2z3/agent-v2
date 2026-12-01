# 第 1 周代码总体审查最终复审

- 复审日期：2026-12-01。
- 复审对象：request ID 生成失败分支修复后的最新工作树。
- 前序记录：`week1-overall-review.md`、`week1-overall-rereview.md`。
- 最终结论：**通过。总体审查发现的两项问题及复审残留的 request ID 失败路径均已关闭，本轮没有发现新的必须修改问题。**

## 1. 当前阶段与剩余工作

第 1 周代码总体审查已完成。等待用户确认并决定是否提交本轮修复与审查记录；不自动提交，也不自动进入第 2 周方案。

本轮最新改动：

- `internal/httpapi/agent.go`：request ID 生成失败时，在写 500 前调用现有 `closeUnreadBody(w, r)`。
- `internal/httpapi/agent_test.go`：新增真实 TCP 回归，验证未完成 body 不会阻塞 500 响应。

## 2. 问题关闭证据

### 2.1 request ID 失败的 500 残留路径：已修复

- `internal/httpapi/agent.go:86-94` 在 `h.newRequestID()` 失败后、写响应前调用 `closeUnreadBody`，覆盖了最后一个发生在读 deadline 之前的提前返回。
- `internal/httpapi/agent_test.go:1281-1330` 使用真实 `httptest.Server` 和 TCP 连接，替换随机源返回确定性错误，声明 `Content-Length: 100` 但只发送部分 body；断言及时收到 500、错误码为 `INTERNAL_ERROR`，并关闭连接。
- 上一轮失败的只读 overlay 原始探针连续运行 5 轮，全部通过。

### 2.2 其他提前响应路径：保持通过

- 首轮 `/health`、`/agent` 405/415 原始 overlay 探针再次连续运行 5 轮，全部通过。
- 未知路由、提前响应连接关闭、无 body 健康检查 keep-alive 均继续通过。
- 慢速 body 504、读取中取消不写响应并记录 `status=0` 的行为未回归。
- request ID 失败、其他提前响应、keep-alive、慢速 body 和取消用例合并后，在 race 下重复 20 次全部通过。

### 2.3 非法 BaseURL 凭据回显：保持通过

- `llm.NewClient` 的 URL 解析错误继续只返回固定描述和 `LLM_BASE_URL` 配置名。
- 首轮 malformed BaseURL 含合成秘密的 overlay 原始探针再次连续运行 5 轮，全部通过。
- 仓库内 userinfo、query、path 三类脱敏回归均通过。

## 3. 八个固定审查维度

| 维度 | 结论 | 证据与说明 | 处置建议 |
| --- | --- | --- | --- |
| 代码规范 | 通过 | 全部 Go 文件 `gofmt -l` 无输出；`go vet ./...`、`git diff --check` 通过。 | 无需修改。 |
| 逻辑正确性 | 通过 | request ID 失败、405/415、404、健康检查和 body 读取失败均对未消费 body 做一致处理；完整读取后的校验路径不误关连接。 | 无需修改。 |
| 异常处理 | 通过 | 500 `INTERNAL_ERROR` 现在可及时交付；既有 504、413、取消和 `status=0` 语义保持；URL 错误不暴露原始值。 | 无需修改。 |
| 性能问题 | 通过 | 所有本轮确认的自动 drain 阻塞路径均关闭；无 body 正常请求仍复用连接。 | 无需修改。 |
| 并发安全 | 通过 | 全量 race 通过，全部相关真实网络用例在 race 下重复 20 次通过。 | 无需修改。 |
| 安全性 | 通过 | 慢速 body 的已确认资源占用路径得到处理；malformed BaseURL 中的合成凭据不再进入错误。 | 无需修改。 |
| 可维护性 | 通过 | 最后一处修复直接复用 `closeUnreadBody`，没有新增框架、配置或重复实现。 | 无需修改。 |
| 可测试性 | 通过 | 三项原始失败探针均转绿；request ID 失败已加入仓库内真实 TCP 测试，断言状态、错误码、连接关闭与响应时延。 | 无需修改。 |

## 4. 实际验证结果

以下命令均在最新工作树实际执行并通过：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

env -u GOROOT "$GO" test -count=1 ./...
env -u GOROOT "$GO" vet ./...
env -u GOROOT "$GO" test -race -count=1 ./...
env -u GOROOT "$GO" build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

原始专项反例全部通过：

```bash
env -u GOROOT "$GO" test \
  -overlay=/tmp/agent-v2-week1-request-id-overlay.json \
  ./internal/httpapi \
  -run '^TestWeek1RequestIDFailureDoesNotWaitForUnreadBody$' -count=5 -v

env -u GOROOT "$GO" test \
  -overlay=/tmp/agent-v2-week1-early-body-overlay.json \
  ./internal/httpapi \
  -run '^TestWeek1EarlyResponseDoesNotWaitForeverForBody$' -count=5

env -u GOROOT "$GO" test \
  -overlay=/tmp/agent-v2-week1-url-secret-overlay.json \
  ./internal/llm \
  -run '^TestWeek1MalformedBaseURLErrorDoesNotEchoCredentials$' -count=5
```

网络回归在 race 下重复 20 次通过：

```bash
env -u GOROOT "$GO" test -race ./internal/httpapi \
  -run 'TestRequestIDFailureDoesNotWaitForUnreadBody|TestEarlyResponsesDoNotWaitForUnreadBody|TestHealthKeepsConnectionAliveWithoutBody|TestAgentSlowRequestBodyIsBoundedByRequestTimeout|TestAgentCanceledDuringBodyReadWritesNoResponse' \
  -count=20
```

## 5. 已知限制

- 本轮没有重新调用真实模型；改动集中在本地 HTTP 收尾和错误脱敏，不涉及模型输出契约。
- 未执行 commit 或 push，等待用户明确指令。
- 第 2 周方案需用户确认后另行拟定。
