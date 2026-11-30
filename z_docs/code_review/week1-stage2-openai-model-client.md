# 第 1 周第 2 阶段代码审查：OpenAI 兼容模型客户端

- 审查日期：2026-11-30
- 审查对象：当前工作区中的第 2 阶段实现
- 阶段基线：第 1 阶段提交 `baa9c5f`
- 验收依据：`z_docs/plan/week1-stage2-openai-model-client.md`
- 当前结论：初次审查发现已完成一轮修改；最新结论见复审文档。
- 复审结果：`z_docs/code_review/week1-stage2-openai-model-client-rereview.md`。
- 修改分工：实现模型根据建议修改，本会话负责后续复审，不直接修复。

## 1. 审查范围

重点检查：

- `config -> llm` 的依赖方向和配置兼容性。
- OpenAI Chat Completions 请求、响应与 URL 路径。
- Context 取消、客户端 Timeout、传输错误和 HTTP 状态分类。
- 隐藏重试、响应大小、重定向和敏感信息处理。
- 无模型调用时现有 HTTP 健康服务是否保持独立。
- Fake 上游测试、race 检查与真实模型 smoke。
- 是否提前引入 Eino、接口、Tool 或其他方案外能力。

## 2. 实际验证结果

以下自动验证均通过：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -race -count=1 ./...
```

其他结果：

- 没有新增第三方依赖，`go.mod` 仍只有 `godotenv`。
- 当前本地配置下启动服务后，`GET /health` 返回 200。
- 本次审查实际执行了一次真实 `llm-smoke`，调用成功，退出码 0，上游返回模型为 `deepseek-flash`。
- 真实调用的具体延迟和实际输出未写入仓库，仍需按方案补充证据。
- 测试已覆盖状态码映射、无重试、响应大小限制、双 JSON 值、Context 取消与 Deadline、客户端 Timeout、重定向和敏感信息不泄漏等路径。

## 3. 重要问题

### 3.1 返回类型超出已确认的 Reply 契约

位置：`internal/llm/client.go:59`

方案最终约定：

```go
type Reply struct {
    Content string
    Model   string
}
```

实现仍定义并返回包含以下字段的 `ChatResponse`：

- `ID`
- `Model`
- `Content`
- `FinishReason`
- `Usage`

`cmd/llm-smoke/main.go:65-69` 也输出额外字段，测试进一步固化了越契约行为。

影响：

- 后续调用方按方案使用 `Reply` 时会遇到 API 不一致。
- 本阶段提前固化了明确推迟的用量统计结构。
- 违背“出现真实消费方时再增加字段”的最小化原则。

建议：

1. 将返回类型改为 `Reply`。
2. 只保留 `Content` 和 `Model`。
3. 删除 `Usage` 类型以及 `ID`、`FinishReason` 字段。
4. 删除 smoke 中对应输出。
5. 调整测试，只断言 Content、Model，以及额外上游字段不会影响解析。

如果项目Owner希望保留这些字段，需要明确批准扩界并同步更新方案；从当前阶段目标出发，更推荐收缩实现。

### 3.2 实现新增非回环地址禁止明文 HTTP 的限制

位置：`internal/llm/client.go:354`

方案允许 `http` 和 `https`，实现额外限制：

- 回环地址可以使用明文 HTTP。
- 非回环地址必须使用 HTTPS。

因此局域网模型服务，例如 `http://192.168.1.10:8000/v1`，会在网络请求前被拒绝。

该安全限制本身合理，但属于未经过项目Owner确认的契约收窄。

建议二选一：

1. **推荐：保留实现**，由项目Owner确认后，在方案中明确“明文 HTTP 只允许回环地址”。
2. 如果需要访问局域网明文 HTTP 模型服务，则移除限制或重新讨论契约。

无论选择哪种方式，都需要让方案、实现、`.env.example` 和 README 保持一致。

## 4. 低优先级问题

### 4.1 `%#v` 可以绕过 API Key 脱敏

位置：`internal/llm/client.go:76`

`Config.String()` 可以处理 `%v`、`%+v`、`%s`，但 `fmt.Sprintf("%#v", cfg)` 不调用 `String()`，可能直接输出包含 APIKey 的 Go 语法结构体。

建议：

- 为 `llm.Config` 实现同样脱敏的 `GoString() string`。
- 增加 `%#v` 测试，断言输出不包含测试密钥。
- 日常日志仍避免打印完整 Config，不能只依赖格式化脱敏。

### 4.2 `.env.example` 对失败时机的描述不准确

位置：`.env.example:14`

当前注释容易让人理解为非法 `LLM_BASE_URL` 会导致 HTTP 服务启动失败。实际上 `cmd/server` 不调用 `llm.NewClient`，只有 `llm-smoke` 会在模型请求前拒绝该配置。

建议改为：

> 非回环主机使用明文 HTTP 时，`llm-smoke` 会在发起模型请求前拒绝配置；不影响健康服务启动。

如果第 3.2 项选择移除限制，则应同步删除或调整这段说明。

### 4.3 `config` 包注释仍停留在第 1 阶段

位置：`internal/config/config.go:4`

注释仍称“只包含 HTTP 服务相关配置，不涉及模型或外部依赖”，与当前 `LLM llm.Config` 字段和依赖方向矛盾。

建议改为：

> 配置包负责 HTTP 服务和 LLM 客户端配置解析；只加载配置，不实例化模型客户端或发起网络请求。

### 4.4 按字节截断错误信息可能破坏 UTF-8

位置：`internal/llm/client.go:300`

`safeErrorDetail` 使用 `text[:120]` 按字节截断。如果边界落在中文等多字节字符中间，会产生非法 UTF-8 或乱码。

建议：

- 按 rune 截断，或截断后回退到合法 UTF-8 边界。
- 增加超过截断长度的中文错误测试，验证结果合法且不泄漏敏感内容。

### 4.5 真实 smoke 结果尚未写入项目文档

位置：`README.md:7`

本次审查已经实际跑通真实 smoke，但仓库中没有记录供应商、模型、延迟和实际输出，尚不满足方案要求的书面证据形式。

建议：

- 在 README 或阶段文档中增加简短的真实 smoke 记录。
- 至少包含供应商、模型、执行结果、延迟和实际输出。
- 不记录 API Key、Authorization Header、完整 `.env` 或其他敏感信息。

## 5. 推荐处理顺序

1. 收缩 `Reply`，使实现符合已确认的最小契约。
2. 由项目Owner确认是否保留非回环明文 HTTP 限制；推荐保留并更新方案。
3. 修复 `%#v` 脱敏与 UTF-8 截断。
4. 修正 `.env.example` 和 `config` 包注释。
5. 补充真实 smoke 验证记录。
6. 重新运行 `test`、`vet`、`test -race`，再进行针对性复审。

## 6. 复审重点

实现模型修改后，复审只需重点确认：

- 两项重要偏差已经消除，或有项目Owner明确批准的方案变更。
- 原测试没有通过简单删除断言来掩盖行为变化。
- `Reply` 收缩后 smoke 和全部调用方一致。
- `%#v` 与中文截断新增测试确实能防止原问题。
- 第 1 阶段健康服务行为没有回归。
- 未借修复之机引入 Eino、ModelClient 接口、Fake 客户端、Tool 或其他后续阶段能力。
