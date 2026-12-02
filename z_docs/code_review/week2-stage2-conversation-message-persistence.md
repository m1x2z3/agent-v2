# 第 2 周第 2 阶段代码审查：会话与消息持久化

- 日期：2026-12-02
- 审查对象：当前工作树中的会话/消息 Store、两个 HTTP 写接口及共享请求逻辑重构
- 结论：**有 1 个必须修改的问题。核心事务、并发序号和租户隔离实现正确，但 PostgreSQL text 输入边界未在校验层封闭，需修复后复审。**

## 1. 当前阶段与改动范围

当前阶段：第 2 周第 2 阶段。后续仍有 Run 创建与幂等、真实 Agent 执行落库、查询 API 与重启验收。

主要改动：

- `internal/store/conversations.go`：CreateConversation、AppendMessage、角色、参数与安全错误。
- `internal/store/conversations_test.go`：无数据库参数和 Context 反例。
- `internal/store/conversations_integration_test.go`：真实 PostgreSQL 写入、并发、回滚、双租户和锁等待测试。
- `internal/httpapi/conversations.go`：两个写接口、DTO、路径解析和错误映射。
- `internal/httpapi/handler.go`、`agent.go`：抽取共享严格 JSON 与请求前置流程。
- `internal/httpapi/ids.go`：`conv_`、`msg_` ID。
- `cmd/server/main.go`：接入真实 Store 和 persistenceTimeout。
- README、`.env.example` 和总计划状态。

行为变化：新增 `POST /conversations` 和 `POST /conversations/{id}/messages`；`/agent` 的外部契约保持不变。本阶段没有 Run 写入、Assistant HTTP 入口或 GET 查询能力。

## 2. 实际验证结果

以下检查全部实际执行并通过：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

真实 PostgreSQL 不是 Skip：

```bash
DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 -v ./internal/store

DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go \
  test -race -count=1 ./...
```

结果：全部通过。实际运行并通过了 20 路同会话并发追加、sequence 1～20、重复消息 ID 整体回滚、真实跨 tenant 拒绝、同业务 ID 双租户隔离、行锁等待 deadline、取消不写数据及第 1 阶段迁移回归。测试数据库没有残留 `test_%` schema。

真实 `cmd/server` 验收：

- 创建会话和追加两条消息均返回 201。
- 两条消息在数据库中为 `role=user`、sequence 1/2。
- 不存在会话返回 404 `CONVERSATION_NOT_FOUND`。
- 无 LLM Key 时 `/agent` 保持 503。
- 慢速未完成请求体在 `DATABASE_TIMEOUT=2s` 时返回 504 `REQUEST_TIMEOUT`。
- 两次 SIGTERM 均正常退出；重启后消息仍可查询。
- 日志只包含 request ID、状态和稳定错误码，没有 Title、Content、DSN 或原始 PostgreSQL 错误。

## 3. 必须修改的问题

### 3.1 用户可控字符串没有拒绝 PostgreSQL text 无法表示的值，合法 JSON 被错误映射为 500

位置：

- `internal/httpapi/conversations.go:61-77`：path conversation ID 未检查合法 UTF-8 和 NUL。
- `internal/httpapi/conversations.go:87-127`：Title/Content 只检查类型、空白和长度，没有拒绝 NUL。
- `internal/store/conversations.go:79-110`、`120-199`：Store 直接将相关字符串交给 PostgreSQL。
- `internal/httpapi/conversations.go:291-294`：数据库编码错误最终落入 `INTERNAL_ERROR`。

已通过真实服务和真实 PostgreSQL 复现：

```text
POST /conversations
{"title":"\u0000"}
=> 500 INTERNAL_ERROR

POST /conversations/<真实 ID>/messages
{"content":"before\u0000after"}
=> 500 INTERNAL_ERROR

POST /conversations/%FF/messages
{"content":"x"}
=> 500 INTERNAL_ERROR

POST /conversations/%00/messages
{"content":"x"}
=> 500 INTERNAL_ERROR
```

`\u0000` 在 JSON 中是合法 string，也符合当前文档公开的类型、非空和长度契约；PostgreSQL text 不允许 0x00。路径 `%FF` 会产生非法 UTF-8 的 Go string，同样不能在 PostgreSQL UTF-8 text 中编码。当前实现把客户端输入问题推给数据库，再误报为服务器内部故障。

失败场景：任何客户端都能稳定制造 500 和误导性的内部错误日志。后续直接调用 Store 的非 HTTP 写入方也能绕过 HTTP 校验，重复出现同样问题。现有成功、400 反例和全量 race 测试都无法发现，因为没有这类输入。

修改建议：

1. HTTP 在生成实体 ID和调用 Store 前拒绝 Title、Content 中的 NUL，返回 400 `INVALID_REQUEST`；错误消息不包含原值。
2. path conversation ID 必须满足 `utf8.ValidString` 且不含 NUL；非法路径可按未匹配路由 404，或明确约定 400，但不能进入 Store。
3. Store 对所有进入 PostgreSQL text 的调用方参数做同样的最小防御：非法 UTF-8 或 NUL 在访问 pool 前返回 `ErrInvalidInput`。至少覆盖 tenant、conversation/message ID、Title 和 Content；不能只修 HTTP 表层。
4. 增加可失败的回归测试：JSON `"\u0000"` Title/Content、path `%00`/`%FF`、Store 直接传入非法 UTF-8/NUL。断言 HTTP 状态、稳定 code、Store 调用次数为 0，以及数据库无部分写入。
5. 修复后重新执行普通全量测试、真实 PostgreSQL race 测试，并用上述四个真实 HTTP 反例确认不再返回 500。

不需要引入 PostgreSQL 全量错误分类框架；在当前可信输入边界拒绝这些值即可。

## 4. 八维度审查

### 4.1 代码规范：通过

证据：gofmt、vet、build 和 diff 检查通过。Store、HTTP DTO、ID 生成与共享请求逻辑职责明确，没有目录或依赖方向违规。

处置建议：无必须修改项。

### 4.2 逻辑正确性：有问题

证据：创建会话、序号分配、会话更新和响应映射的主路径正确，但第 3.1 节的合法 JSON/非法路径输入会进入数据库并返回 500，违反稳定输入契约。

其余证据：真实并发测试确认 sequence 恰好为 1～20；重复 ID 回滚后消息数和 `updated_at` 不变；不同会话序号独立。

处置建议：修复第 3.1 节，不需要改变事务协议。

### 4.3 异常处理：有问题

证据：数据库编码异常被 `storeOpError` 隐藏原始原因后，由 HTTP 默认分支映射为 500；异常分类的根本原因是输入没有在可信边界拒绝。其他数据库错误、Context deadline/cancel、未找到和事务回滚路径均符合方案。

处置建议：以前置输入校验修复，不建议把全部 PostgreSQL 错误笼统映射成 400。

### 4.4 性能问题：通过

证据：创建会话为单条 INSERT；追加消息为一个事务三条 SQL，无 N+1、无效循环或额外连接。连接池有界，同会话只在必要期间持锁，不同会话不使用全局锁。

处置建议：无必须修改项。

### 4.5 并发安全：通过

证据：`UPDATE conversations ... RETURNING` 在读取最大序号之前取得父行锁，数据库唯一约束提供最终保护。真实 20 路 race 测试全部成功且序号连续；行锁等待超时后事务回滚。Fake 的共享可变状态有 Mutex 保护。

处置建议：无必须修改项。

### 4.6 安全性：有问题

证据：第 3.1 节是明确的输入边界缺口，可远程稳定制造内部错误。除此之外，所有 SQL 使用参数，Store 写操作显式带 tenant，HTTP 固定 local 且不允许客户端指定 role/tenant/主键；跨 tenant 真实反例通过，日志与错误未泄露 Title、Content、DSN 或原始数据库错误。

处置建议：按第 3.1 节同时封闭 HTTP 和 Store 输入边界；无需引入新的认证或 RLS 范围。

### 4.7 可维护性：通过

证据：`conversationStore` 只有两个真实消费方法，不是通用 DB interface；共享 `beginJSONRequest` 和 `readStrictJSONObject` 保持 `/agent` 原行为并消除安全校验重复。事务顺序集中在一个 Store 方法中，没有向上层暴露 tx。

处置建议：无必须修改项。

### 4.8 可测试性：有问题

证据：普通 Fake、真实 PostgreSQL、真实 TCP 和真实服务验证均存在且能够实际失败，主路径覆盖充分；但缺少第 3.1 节四类编码边界反例，所以当前全绿不能证明输入分类正确。

处置建议：补 NUL、非法 UTF-8 path 和 Store 直调反例；不要用仅断言“err 非 nil”的方式替代 HTTP 400/404、Store 不调用和无写入断言。

## 5. 已知限制

- 真实验证使用 Homebrew PostgreSQL 17.12；Docker Compose 的 PostgreSQL 16 运行时未在本轮启动验证。
- 本阶段接口刻意不幂等，客户端重试可能产生新会话或新消息。
- 没有 GET 查询、Run 或 Agent 结果落库，重启验收通过 SQL 完成。
- 本轮未调用真实模型；`/agent` 只验证既有无 Key 503 和共享请求重构回归。

审查后停等修复与复审，不自动进入第 3 阶段。
