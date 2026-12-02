# 第 2 周第 2 阶段复审：会话与消息持久化

- 日期：2026-12-02
- 复审对象：上一轮 PostgreSQL text 输入边界问题的修复及当前完整工作树
- 结论：**复审通过。上一轮必须修改的问题已修复，原始反例全部转为预期结果，本轮没有新的必须修改问题。**

## 1. 当前阶段与剩余阶段

当前阶段：第 2 周第 2 阶段，会话与消息持久化。

剩余阶段：Run 创建、事务与幂等；真实 Agent 执行与结果落库；查询 API 与重启验收。本复审没有提前实现或验收这些能力。

本轮主要改动：

- `internal/httpapi/conversations.go` 新增 `validText`，在 Title、Content 和 path conversation ID 上拒绝非法 UTF-8/NUL。
- `internal/store/conversations.go` 对 tenant、ID、Title、Content 做同样的 pool 前置校验，防止其他调用方绕过 HTTP。
- HTTP、Store 普通测试和真实 PostgreSQL 测试增加编码边界反例。

行为变化：NUL Title/Content 现在返回 400 `INVALID_REQUEST`；`%FF`/`%00` 消息路径按未匹配路由返回 404 `NOT_FOUND`。有效创建会话和追加消息仍返回 201。

## 2. 上一轮问题修复核对

原问题：JSON `"\u0000"` 和非法 path ID 被传入 PostgreSQL，随后映射为 500 `INTERNAL_ERROR`。

修复证据：

- `internal/httpapi/conversations.go:61-84`：路由解析调用 `validText`，要求合法 UTF-8 且不含 NUL。
- `internal/httpapi/conversations.go:92-139`：Title/Content 在生成实体 ID和调用 Store 前完成校验。
- `internal/store/conversations.go:64-68`、`86-99`、`130-152`：Store 直调同样在访问 pool 前返回 `ErrInvalidInput`。
- `internal/httpapi/conversations_test.go`：新增 NUL Title/Content 和 `%00`/`%FF` 路径反例，并检查非法请求不调用 Fake Store。
- `internal/store/conversations_test.go`：覆盖 Store 直调的非法 UTF-8/NUL tenant、ID、Title、Content。
- `internal/store/conversations_integration_test.go:492-520`：真实库环境确认编码反例返回 `ErrInvalidInput` 且消息数不增加。

修复同时覆盖 HTTP 和 Store 两层，没有通过笼统映射所有 PostgreSQL 错误为 400 来掩盖问题。

## 3. 实际验证结果

普通与静态检查：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

结果：全部通过；gofmt 无输出，diff 无空白错误。

真实 PostgreSQL 全量 race：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 ./...
```

结果：全部包通过，真实集成测试实际执行，不是 Skip。既有并发、事务回滚、双租户隔离、锁等待和取消测试保持通过，新编码反例也通过。

重新构建真实 `cmd/server` 后，原始反例结果：

```text
{"title":"\u0000"}                  -> 400 INVALID_REQUEST
{"content":"before\u0000after"}    -> 400 INVALID_REQUEST
POST /conversations/%FF/messages   -> 404 NOT_FOUND
POST /conversations/%00/messages   -> 404 NOT_FOUND
```

数据库副作用核对：

- 非法 Title 请求前后 `conversations` 总数均为 5，没有新增会话。
- 非法 Content 请求后目标会话消息数为 0。
- 随后有效创建会话和追加消息均返回 201，证明校验没有破坏正常路径。
- 服务 SIGTERM 正常退出。
- 日志只含 request ID、状态和稳定 code，没有回显非法原值、Title、Content、DSN 或原始数据库错误。

## 4. 八维度复审

### 4.1 代码规范：通过

证据：gofmt、vet、build 和 diff 检查通过；`validText` 在各包内职责单一，命名与注释准确。

处置建议：无必须修改项。

### 4.2 逻辑正确性：通过

证据：上一轮四个原始反例全部得到约定结果；有效请求仍为 201。原有 sequence、事务回滚和重启持久化逻辑未被改变。

处置建议：无必须修改项。

### 4.3 异常处理：通过

证据：非法编码在访问 pool 前转为 `ErrInvalidInput` 或 HTTP 输入错误，不再进入 500 默认分支；Context、未找到和真实数据库错误的既有分类保持不变。

处置建议：无必须修改项。

### 4.4 性能问题：通过

证据：新增检查为线性 UTF-8/NUL 扫描，发生在有界输入上；非法请求不再进行数据库往返。没有新增循环查询或额外连接。

处置建议：无必须修改项。

### 4.5 并发安全：通过

证据：全量 race 与真实 20 路并发追加测试通过；新增校验只读取调用方字符串，没有共享可变状态。

处置建议：无必须修改项。

### 4.6 安全性：通过

证据：HTTP 和 Store 双层封闭 PostgreSQL text 输入边界，非法 path 不再进入 SQL；原始值不进入错误或日志。既有参数化 SQL、固定 tenant 和跨 tenant 隔离测试继续通过。

处置建议：无必须修改项。

### 4.7 可维护性：通过

证据：修复复用小型包内 helper，没有新增通用错误框架、全局状态或跨层事务抽象；测试与实现职责对应清楚。

处置建议：无必须修改项。

### 4.8 可测试性：通过

证据：上一轮缺失的 HTTP、Store 直调和真实数据库反例已经补齐；断言检查具体状态/code、错误哨兵、Store 不调用和数据库无写入，能够真实失败。普通与真实全量测试均实际执行通过。

处置建议：无必须修改项。

## 5. 已知限制

- 真实数据库仍为本机 PostgreSQL 17.12；本轮没有启动 Compose PostgreSQL 16。
- 本阶段写接口不幂等，没有 GET 查询、Run 或 Agent 结果落库。
- 本轮未调用真实模型，只验证 `/agent` 既有行为和共享请求逻辑回归。

复审完成，停等用户确认；不自动提交或进入第 3 阶段。
