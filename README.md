# agent-v2

面向研发团队的多租户协作 Agent，采用 Go + Eino 构建。

## 当前状态

**第 1 周第 1 阶段已实现，等待代码审查。** 当前是一个只能启动和响应健康检查的最小 HTTP 服务：不连接模型、数据库或其他外部依赖。

完整计划见：[`z_docs/plan/agent-v2-mainline-first-17-weeks.md`](z_docs/plan/agent-v2-mainline-first-17-weeks.md)。

- 计划周期：2026-12-01 至 2027-03-29，共 17 周。
- 旧项目 `../agent` 已暂停，只作为参考，不整包复制代码。
- 本项目从零开始，先贯通核心主线，再补可靠性、安全、性能与平台治理。

## 运行

需要 Go 1.25.1。**必须从项目根目录启动**，否则找不到 `.env`：

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO run ./cmd/server
```

默认监听 `:8080`。健康检查：

```bash
curl -i http://localhost:8080/health
```

```text
HTTP/1.1 200 OK
Content-Type: application/json

{"status":"ok"}
```

`/health` 只表示 HTTP 进程可以响应，不代表模型、数据库或其他依赖健康。

## 配置

优先级：**进程环境变量 > 项目根目录 `.env` > 代码默认值**。未设置或值为空时使用默认值；进程环境变量一旦存在就优先生效，空值不会回退到 `.env`。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HTTP_ADDR` | `:8080` | HTTP 监听地址 |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | 读取请求头超时，必须大于 0 |
| `HTTP_SHUTDOWN_TIMEOUT` | `10s` | 收到退出信号后等待在途请求结束的上限，必须大于 0 |

`.env` 为可选文件：不存在时正常启动；存在但无法解析时启动失败。`.env` 已被 `.gitignore` 忽略，不要提交。需要本地覆盖时复制模板：

```bash
cp .env.example .env
```

自定义端口启动：

```bash
HTTP_ADDR=:18080 $GO run ./cmd/server
```

Duration 解析失败或不大于 0 时，进程输出错误并以非零状态退出；错误只指出环境变量名，不回显配置值。

## HTTP 接口

| 请求 | 状态码 | 响应体 |
| --- | --- | --- |
| `GET /health` | `200` | `{"status":"ok"}` |
| 其他方法请求 `/health` | `405`（带 `Allow: GET`） | `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed"}}` |
| 未注册路径（含 `/health/`） | `404` | `{"error":{"code":"NOT_FOUND","message":"route not found"}}` |

所有响应都是 `Content-Type: application/json`。错误体只包含稳定的 `code` 和可读的 `message`，不暴露内部堆栈。

## 退出

收到 `SIGINT` 或 `SIGTERM` 后停止接收新请求，最多等待 `HTTP_SHUTDOWN_TIMEOUT` 让在途请求结束，然后退出。

- 正常退出：退出码 `0`。
- 配置加载失败、监听失败（如端口占用）或优雅退出超时：输出错误并以退出码 `1` 退出。

开发时用 `$GO run ./cmd/server` 启动，终端里的 `Ctrl-C`（SIGINT）会正常触发优雅退出。若在脚本里用 `kill -TERM` 终止进程，请对编译后的二进制或 `go run` 的服务子进程发信号：`go run` 的包装进程只处理 SIGINT/SIGQUIT，不转发 SIGTERM，直接杀掉包装进程会留下仍在监听的服务子进程。

## 验证

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO fmt ./...
$GO test ./...
$GO vet ./...
$GO test -race ./...
```

## 推进顺序

```text
第 1～8 周：Agent、持久化、RAG、租户、MCP、审批、Worker、配置与部署主线
第 9～14 周：可靠执行、Replay、模型治理、安全、评测、性能与恢复补强
第 15 周：项目冻结、证据、简历与演示
第 16～17 周：岗位投递、模拟面试与反馈补强
```

## 每周验收

每周只有一个主增量，必须同时满足：

1. 能独立运行本周演示。
2. 能解释新增调用链、数据流和失败路径。
3. 能独立完成一个小修改并运行测试。
4. 能在一次集中审查中读完本周 diff。

未达到条件时不进入下一周的新主题。

## 协作约定

具体分工遵循 [`AGENTS.md`](AGENTS.md)：本会话只负责拟具体实施方案和后续代码审查，生产代码与测试由项目Owner指定的其他模型实现。一次只推进一个阶段，方案或审查完成后停下等待明确确认，不自动编码或进入下一阶段。

## 下一步

审查[第 1 周第 1 阶段](z_docs/plan/week1-stage1-go-config-health.md)的实际实现；通过并确认后再拟第 2 阶段方案，不提前展开后续周的设计。
