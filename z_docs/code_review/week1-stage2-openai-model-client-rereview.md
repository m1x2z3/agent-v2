# 第 1 周第 2 阶段复审：OpenAI 兼容模型客户端

- 复审日期：2026-11-30
- 初次审查：`z_docs/code_review/week1-stage2-openai-model-client.md`
- 验收依据：`z_docs/plan/week1-stage2-openai-model-client.md`
- 当前结论：上一轮重要 URL endpoint 问题已在第三次审查中确认修复；最新结论见第三次审查文档。
- 第三次审查：`z_docs/code_review/week1-stage2-openai-model-client-review-3.md`。

## 1. 上次发现修复情况

| 上次发现 | 复审结果 | 证据 |
| --- | --- | --- |
| `Reply` 契约越界 | 已修复 | `internal/llm/client.go:57` 只保留 Content、Model；ChatResponse、Usage、FinishReason 已移除；smoke 输出同步收缩。 |
| 非回环明文 HTTP 限制未确认 | 部分修复 | 实现、`.env.example` 和 README 已一致保留限制，但阶段方案未同步，见本次发现 3.2。 |
| `%#v` 绕过密钥脱敏 | 已修复 | 已增加 `GoString()` 和对应测试。 |
| `.env.example` 失败时机不准确 | 已修复 | 注释已改为准确的模型调用前失败语义。 |
| config 包注释过期 | 已修复 | 注释已说明 LLM 配置边界。 |
| 字节截断破坏 UTF-8 | 已修复 | 已改为 rune 安全截断并增加中文测试。 |
| 真实 smoke 缺少记录 | 部分修复 | README 已记录且本次重跑结果一致，但仍缺延迟，见本次发现 3.3。 |

`Reply` 还有反射测试锁定仅两个字段；成功响应包含 ID、Usage 和扩展字段，验证兼容解析但没有重新扩大公开契约。该修复不是简单删除测试。

## 2. 重新验证结果

以下命令全部通过：

```bash
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go fmt ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go test -race -count=1 ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
```

手动验证：

- 无 API Key 时 smoke 在网络请求前失败，退出码 1。
- 无 API Key 时 `cmd/server` 可在干净端口 18099 启动，`GET /health` 返回 200，优雅退出正常。
- 真实 smoke 默认 Prompt 输出 `模型调用成功`，模型为 `deepseek-flash`，退出码 0，与 README 记录一致。
- `go.mod` 没有新增依赖。
- 没有引入 Eino、ModelClient 接口、Fake 客户端、Tool 或其他后续阶段能力。

环境备注：本机 8080 端口有一个此前遗留的 server 进程，本次验证使用 18099；该进程不属于本次代码问题，本次复审未对其做处理。

## 3. 本次发现

### 3.1 重要：编码的 `%23` 和 `%3F` 会改变实际请求端点

位置：`internal/llm/client.go:353`

`parseBaseURL` 使用解码后的 `parsed.Path` 拼回 Base URL，但只检查原始字符串中的字面 `#` 和 `RawQuery`。

例如：

```text
LLM_BASE_URL=https://example.com/v1%23x
```

配置可以通过校验，但拼接后形成：

```text
https://example.com/v1#x/chat/completions
```

`http.NewRequest` 再次解析时，`#x/chat/completions` 成为 fragment，实际请求路径只剩 `/v1`。`%3F` 也会把路径尾部变成 Query。

影响：

- Chat 请求被发送到错误路径。
- 配置错误最终表现为上游 404 或 `LLM_UPSTREAM`，难以定位。
- BaseURL 校验与实际请求语义不一致。

建议：

1. 拼接时使用 `parsed.EscapedPath()` 保留编码语义，或显式拒绝解码后 Path 中的 `?`、`#`。
2. 对最终 endpoint 做一次 URL 解析往返检查，确保没有意外 Query 或 Fragment。
3. 增加 `%23`、`%3F` 测试，不仅断言 NewClient 结果，还要让 Fake Server 断言实际收到的 escaped path。
4. 保留现有 `/v1/chat/completions`、Userinfo、Query、Fragment 和重定向测试。

### 3.2 低优先级：方案仍未记录回环 HTTP 限制

位置：`z_docs/plan/week1-stage2-openai-model-client.md:125`

实现、`.env.example` 和 README 已保留“明文 HTTP 只允许回环地址”的规则，但方案第 5.2 节仍只写允许 `http` 和 `https`，文件头状态也仍是待实现。

建议：

- 项目Owner确认该安全契约后，在方案中明确允许的回环主机及非回环 HTTPS 要求。
- 更新阶段状态为“已实现，复审中”或实际验收状态。
- 如果项目Owner不批准该限制，则应改实现而不是只改文档。

### 3.3 低优先级：真实 smoke 记录仍缺延迟

位置：`README.md:127`

README 表格已包含日期、端点、模型、结果和 stdout，本次复审也确认记录真实，但方案明确要求记录延迟。提供未来可执行的 `time` 命令示例不能替代实际数据。

建议：

- 使用 `time` 实际执行一次真实 smoke。
- 在表格增加延迟列并填入本次真实结果。
- 继续避免记录 API Key、Authorization Header 或 `.env` 内容。

### 3.4 低优先级：总计划仍称模型客户端尚未实现

位置：`z_docs/plan/agent-v2-mainline-first-17-weeks.md:11`

总计划当前状态仍停留在“第 2 阶段方案已拟定，模型客户端尚未实现”，与实际工作区不一致。

建议更新为“第 2 阶段已实现，复审中”；待重要问题关闭并由项目Owner确认后，再更新为验收通过。

## 4. 建议处理顺序

1. 修复 `%23`、`%3F` 导致的 endpoint 语义变化，并增加真实请求路径回归测试。
2. 重新运行 `test`、`vet`、`test -race` 和 build。
3. 由项目Owner确认回环 HTTP 契约，再同步阶段方案。
4. 补记真实 smoke 延迟，更新总计划状态。
5. 对 URL 修复做一次小范围复审，通过后再验收本阶段。
