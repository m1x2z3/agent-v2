# 第五周第一阶段：最小 MCP Server

## 阶段定位

第五周唯一目标是让 Agent 后续可以通过独立 MCP Server 使用研发工具。本阶段只交付独立 Server 的最小协议与鉴权边界，先暴露 `get_issue`，不接入现有 Agent。

### 本周轮廓

| 阶段 | 唯一主增量 | 完成后能做什么 |
| --- | --- | --- |
| 1 | 最小独立 MCP Server | 测试客户端使用专用测试凭证调用 `get_issue`。 |
| 2 | Agent 接入 MCP | API 内部签发专用短期 Token，最小 MCP Client 接入真实 Agent 工具链；不新增公开 Token 兑换接口。[方案初稿](week5-stage2-agent-mcp-integration.md)，待确认、未实施。 |
| 3 | 补齐研发工具 | Server 暴露文档、Issue、Git 提交、错误日志四个工具；Agent 至少通过 MCP 使用文档和 Issue。[方案初稿](week5-stage3-research-tools.md)，待确认、未实施。 |
| 4 | 故障与恢复 | [有限恢复方案](week5-stage4-mcp-recovery.md)已拟定，待确认、未实施；核验能力发现、版本兼容、超时、断连、重新连接和重启后新请求恢复；不承诺在途透明续跑。 |
| 5 | 整周验收 | [整周验收方案](week5-stage5-acceptance.md)已拟定，待确认、未实施；完成文档与 Issue 联合查询演示、权限隔离和故障回归、总体审查。 |

本表只保留交付轮廓。按 Owner 最新安排，后续阶段方案可以逐个提前拟定，但每拟完一个就停等确认；实施前须依据前序阶段实际结果复核和调整，不把方案当作实现。本次已补充第二至第五阶段方案草稿，均待确认、未实施。第一阶段的客户端和签发凭证只用于测试，不等于生产 MCP Client 或 API 签发链路已经接入。第二阶段正式签发的 MCP Token 不得超过原登录 Token 的剩余有效期；Run ID 仅用于关联，不作为授权事实。

本阶段采用：

- Streamable HTTP。
- 同机双进程：现有 API/Agent 服务与独立 MCP Server 分开启动。
- MCP Server 默认监听 `127.0.0.1:18081`，端点为 `/mcp`。
- 独立 MCP JWT：独立密钥、Issuer、Audience，最长有效期 5 分钟。
- 每次请求重新验签、查询当前用户/团队/角色，并重新执行资源和工具权限检查。

## 目标

- 新增 `cmd/mcp-server` 独立启动入口。
- 使用官方 Go MCP SDK 的 Streamable HTTP Server。
- 仅公布 `get_issue` 工具。
- 复用现有 `issue.Reader` 和 `tool.Executor`，不复制 Issue 查询、团队隔离和外发白名单逻辑。
- MCP 请求只能使用服务端固定地址，不能由用户或模型提供目标 URL。
- 提供有限请求体、响应大小、请求超时和错误脱敏边界。
- 使用确定性 Fake 完成单测，并使用真实 HTTP 进程完成可选验收。

## 非目标

- 不接入现有 Agent 或 `/agent`。
- 不实现 MCP Client。
- 不实现 API 到 MCP 的 Token 签发接口；该能力放到第五周第二阶段。
- 不暴露文档、Git 提交和错误日志工具。
- 不实现 OAuth、Token 撤销、复杂 Capability 签名或完整 SSRF 攻防。
- 不实现断线重连、事件恢复或透明重试。
- 不支持 `stdio`、旧版 HTTP+SSE 或任意出站地址。
- 不新增业务表、迁移、工具注册中心或通用网关。

## 第一步先交付的配置与依赖

- 固定 `github.com/modelcontextprotocol/go-sdk` 当前核验版本 `v1.9.1`。
- 增加 `MCP_ADDR`，默认 `127.0.0.1:18081`，只允许数字回环 IP 和端口。
- 增加独立 MCP JWT 配置读取入口：
  - `MCP_JWT_SECRET`：必须是 32 字节标准 Base64。
  - `MCP_JWT_ISSUER`：默认 `agent-v2-mcp`。
  - `MCP_JWT_AUDIENCE`：默认 `agent-v2-mcp`。
- MCP JWT 的最大有效期固定为 5 分钟；本步骤只准备配置，不接入签发或验签。
- 更新 `.env.example`，只保留空密钥占位，不写入真实密钥。

配置采用独立 `config.LoadMCP()` 入口，返回 MCP 监听地址与 `auth.MCPJWTConfig`；不向通用 `Load()` 强加 MCP 配置，也不改变现有 `LoadJWT()` 的 API 凭证语义。格式校验与监听地址校验只复用已有规则，不引入通用认证框架。

配置优先级仍为进程环境 > 可选 `.env` > 默认值。地址、Issuer、Audience 的空值使用各自默认值；密钥空值明确拒绝。同一配置来源里 MCP 密钥、Issuer、Audience 分别不能与 API 相同，但 MCP 进程不要求持有 API 密钥；不同配置来源之间的独立性仍需部署者保证。

### 改动文件

- 第 1 步：`go.mod`、`go.sum`、`internal/auth/config.go`、`internal/config/config.go`、新增 `internal/config/mcp.go`、`.env.example` 和本方案。
- 后续生产步骤：专用 Token Manager 位于 `internal/auth/`，MCP 协议适配位于 `internal/mcpserver/`，启动入口为 `cmd/mcp-server/main.go`；不提前创建空文件或包。
- 最终测试：上述配置、鉴权、MCP 适配和启动入口的测试文件，以及 `README.md` 的实际能力说明；不改业务表和既有迁移。

## 核心契约

### 第一阶段审查修复约束（2026-12-14）

按 Owner 授权修复本阶段审查问题，不实施第二阶段：

- MCP HTTP 出口增加 512 KiB 有界缓冲。成功工具结果不变；协议错误只保留 JSON-RPC ID、错误码与固定文案，删除原始参数/诊断；版本不兼容只保留 SDK 可信支持版本列表。纯文本 HTTP 错误保留状态码并转换为安全 JSON。
- 30 秒总预算前移至认证之前，同时设置连接读写期限。SDK 新协议开启请求取消传播；接收中间件合并原 HTTP 预算与 SDK Context，旧协议也继承取消及期限，不改变已支持的协议集合。
- 最后统一补正式回归：协议响应/日志脱敏、两个协议版本的取消/超时、真实 IdentityService 贯通与团队/批准匹配，以及独立 MCP 进程启动失败、查询和退出。真实数据库测试仅用 `DATABASE_TEST_URL` 的回环隔离 schema，未配置明确 Skip。
- 验证结果写回原审查文档；不自动提交，不将实现自检描述为独立复审通过。

### HTTP

- MCP 地址固定由 `MCP_ADDR` 配置，默认 `127.0.0.1:18081`。
- 仅注册 `/mcp`；其它路径由启动入口返回 404。
- 认证失败返回 401，并设置 `WWW-Authenticate: Bearer`。
- 不把 Token、Authorization 请求头、JSON-RPC 参数、Issue 内容或底层错误写入日志。

### MCP 工具

工具名固定为 `get_issue`，参数只有：

```json
{"issue_id":"ISSUE-001"}
```

用户、团队、数据源、外发许可和角色均不能由工具参数提供。

工具结果沿用现有 `schema_version/data_source/found/issue` 契约。未找到返回 `found=false`；未批准、角色不足、查询故障分别保持不同错误分类，不返回原始错误或未批准正文。

### 传输边界

- 使用 SDK 的无状态 Streamable HTTP 和 JSON 响应模式，不保留跨请求的授权会话。
- 开启请求取消传播，请求体上限 256 KiB；Issue 参数和输出继续遵守既有工具上限。
- 保留 SDK 的本机 Host 防护，应用错误和日志不得回显请求或上游原始内容。
- 能力发现与初始化按固定 SDK 实际支持的协议版本处理，不自行实现 JSON-RPC 或把不同协议代际的初始化步骤混为一谈。
- 初始化、能力发现及工具调用同样需要鉴权；未配置批准列表时仍公布静态工具，由执行边界拒绝未批准内容。

### 身份与授权

```text
HTTP /mcp
  -> 验证专用 MCP JWT
  -> 查询当前用户、团队和成员关系
  -> 将 CurrentIdentity 放入 Context
  -> MCP JSON-RPC tools/call
  -> Executor 再次复查身份和角色
  -> Issue Reader 检查团队范围及内容外发批准
  -> 返回稳定工具结果
```

MCP Token 不包含角色。API JWT 与 MCP JWT 使用不同密钥和 Audience，不能互相接受。

## 计划实施步骤

1. 固定 MCP SDK 版本，增加 `MCP_ADDR` 和 MCP JWT 配置读取，维护 `.env.example`。
2. 增加专用 MCP JWT Manager，复用现有 Token 校验边界，但使用独立密钥、Audience 和 5 分钟最大有效期。
3. 实现 MCP Bearer 认证中间件，将当前身份写入请求 Context。
4. 实现 `get_issue` MCP 工具适配器，复用现有 Executor。
5. 实现 `internal/mcpserver` 的 Streamable HTTP Handler。
6. 实现 `cmd/mcp-server` 的数据库连接、迁移、监听和优雅退出。
7. 更新 README，只记录当前真实的独立 MCP Server 能力和未实现的 Agent 接入边界。
8. 本阶段最后一步统一补充单测、HTTP 集成测试和可选 PostgreSQL 真实进程测试。
9. 执行普通测试、race、vet、构建、格式检查及必要的真实 HTTP 验收。

第 8～9 项是阶段末的测试实现与验证收尾，不在前七项中新增或调整单测。每完成一个已约定步骤停等 Owner 确认，不自动提交。

## 测试与验收

新增测试统一留到本阶段最后一步实现；中间步骤只运行已有测试、编译和静态检查。

应覆盖：

- MCP JWT 的正确签名、Issuer、Audience、过期和 5 分钟上限。
- API JWT 被 MCP Server 拒绝，MCP JWT 不被 API 服务接受。
- 未认证、错误凭证、禁用账号、已移除成员和无效团队。
- `tools/list` 只公布 `get_issue`。
- Developer、Maintainer、Admin 的已批准 Issue 查询。
- Viewer、跨团队、未批准 Issue 和查询故障。
- 非法参数、重复字段、未知字段、超大请求体和错误路径。
- 真实 HTTP 进程的初始化、能力发现和 `get_issue` 调用。

验证命令：

```bash
env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -race ./... -count=1

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...

env -u GOROOT GOTOOLCHAIN=local \
/Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...

gofmt -l .
```

`DATABASE_TEST_URL` 未设置时，真实 PostgreSQL/真实独立进程验收明确标记为未执行或 Skip，不能描述为通过。

## 第一阶段完成标准

- 独立 MCP Server 可以监听 `127.0.0.1:18081/mcp`。
- 只接受专用 MCP JWT，并在每个请求重新检查当前身份。
- `tools/list` 只返回 `get_issue`。
- `get_issue` 复用现有 Issue 查询、团队隔离、角色权限和外发批准。
- API JWT、无效 Token、Viewer、跨团队和未批准数据均不能取得 Issue 正文。
- 所有测试和静态检查结果真实记录。
- 本阶段结束时，Server 尚未接入 Agent；Token 签发归入第二阶段。

## 实施进度

当前状态（2026-12-14）：第 1～9 步及独立审查后的修复已实现，自检通过，待复审与 Owner 确认。以下分步记录保留当时的验证范围，不能替代末尾最新修复记录。

| 步骤 | 状态 |
| --- | --- |
| 1：依赖与配置 | 已完成，已有测试回归及静态检查通过；专项测试待阶段末补齐 |
| 2：专用 MCP JWT Manager | 已完成；独立密钥/Issuer/Audience，5 分钟上限；专项测试待阶段末补齐 |
| 3：MCP Bearer 认证中间件 | 已完成；验签后查询当前身份并写入 Context；专项测试待阶段末补齐 |
| 4：`get_issue` MCP 工具适配器 | 已完成；复用 Executor，稳定错误分类；专项测试待阶段末补齐 |
| 5：Streamable HTTP Handler | 已完成；无状态 JSON 响应、`/mcp`、256 KiB 上限、认证与超时；专项测试待阶段末补齐 |
| 6：`cmd/mcp-server` 启动入口 | 已完成；配置、专用验签、数据库迁移、Issue Reader、监听与优雅退出；专项测试待阶段末补齐 |
| 7：README 运行说明 | 已完成；启动、配置、协议边界、鉴权与未实现边界已记录 |
| 8：专项测试与 HTTP 集成测试 | 已完成；auth/config/mcpserver 测试及 SDK 客户端协议流通过 |
| 9：最终验收 | 测试已执行；独立审查问题已修复并补正式进程回归，自检通过，待复审 |

第 1 步待补专项测试：MCP 配置优先级、显式空密钥、地址边界、密钥编码及长度、Issuer/Audience 格式与 API 配置隔离、错误/格式化/JSON 脱敏、失败时零值返回、通用加载不依赖 MCP 配置。专项测试留到阶段末，不把已有测试回归当成本阶段验收。

### 第 1 步实施记录（2026-12-12）

- 已固定官方 Go SDK `v1.9.1` 及 MCP 包编译所需的六项新增间接依赖，没有升级原有依赖或 Go 版本。SDK 尚未被生产代码导入，因此暂由 Go 工具标为 `indirect`；后续实际接入时再整理依赖，不以空导入保留依赖。
- 已增加 `config.LoadMCP()` 和独立 `auth.MCPJWTConfig`。通用 `Load()`、`LoadJWT()` 与 API TokenManager 行为未改，MCP 配置不会自动加载到现有入口。
- API 与 MCP 复用密钥/声明格式和数字回环地址校验，错误仅包含固定字段名与约束；没有新增通用鉴权框架。
- `.env.example` 已增加四项 MCP 配置及未接入说明，没有修改本地 `.env`，没有生成真实密钥。
- 未创建 MCP Server、专用 Token Manager、中间件或 Agent Client；未启动服务、迁移数据库或调用模型。

以下 Go 命令均使用 `env -u GOROOT GOTOOLCHAIN=local /Users/mengxiangzhi/sdk/go1.25.1/bin/go`，结果为本步骤的回归与兼容性检查，不是阶段验收：

| 实际检查 | 结果 |
| --- | --- |
| `test -mod=readonly ./internal/config ./internal/auth -count=1` | 两个包的已有测试通过。 |
| `test -mod=readonly -race ./internal/config ./internal/auth -count=1` | 两个包的已有 race 测试通过。 |
| `vet -mod=readonly ./...` | 通过。 |
| `build -mod=readonly ./... github.com/modelcontextprotocol/go-sdk/mcp` | 项目及 SDK 包编译通过。 |
| `mod verify` | 所有模块校验通过。 |
| Go SDK 的 `gofmt -l` 检查本次三个改动 Go 文件 | 无输出，通过。 |
| `git diff --check` | 无输出，通过。 |

未执行本阶段新增专项测试、全仓库普通/race 测试、真实 MCP HTTP/进程与 PostgreSQL 验收；待阶段末按约定交付。本步完成后停等 Owner 确认，不自动实施第 2 步，不提交。

### 第 2 步实施记录（2026-12-14）

- 新增 `internal/auth/mcp_token.go`：
  - `MCPTokenLifetime = 5 * time.Minute`；
  - `MCPTokenManager`、`NewMCPTokenManager(MCPJWTConfig)`；
  - `Sign(userID, tenantID, lifetime)`，有效期为 1 秒～5 分钟；
  - `Verify` 使用独立 `mcpTokenClaims`，强制 Issuer/Audience、HS256、iat/nbf/exp 和 `exp-iat ≤ 300`；
  - `ErrMCPTokenLifetime` 区分配置错误与普通 Token 无效。
- 独立类型不会与 API `TokenManager` 混用；MCP Token 不含角色，角色仍由后续认证中间件查库确认。
- 未修改 API `TokenManager`、`LoadJWT()` 或现有登录链路；未创建 MCP Server、中间件或工具适配器。
- 未新增/调整测试（按方案留到第 8～9 步）；未启动服务、未迁移数据库、未调用模型。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| MCP 5 分钟 Token 签发/验签 | 通过，身份一致。 |
| API 验签 MCP Token | `ErrInvalidToken`，拒绝。 |
| MCP 验签 API Token | `ErrInvalidToken`，拒绝。 |
| 超过 5 分钟 / 小于 1 秒 | `ErrMCPTokenLifetime`。 |
| 手工构造 301 秒 MCP Token | `ErrInvalidToken`。 |
| 过期 MCP Token | `ErrInvalidToken`。 |
| `go build ./...` | 通过。 |
| 专项测试 | 未执行，留到阶段末。 |

第 2 步完成后停等 Owner 确认，不自动实施第 3 步，不提交。

### 第 3 步实施记录（2026-12-14）

- 新增 `internal/mcpserver/auth.go`，创建 `mcpserver` 包：
  - `BearerAuth`、`NewBearerAuth(*auth.IdentityService)`、`Middleware(http.Handler)`；
  - 严格解析单个 `Authorization: Bearer`，不读取 Cookie、查询参数或正文；
  - 调用 `IdentityService.Authenticate` 重新验签并查询当前用户、团队和成员关系；
  - 成功后 `auth.WithIdentity` 写入请求 Context。
- 认证失败：401 带 `WWW-Authenticate: Bearer`；成员缺失 403 `TENANT_ACCESS_DENIED`；内部故障 500；超时 504；客户端取消不写响应。响应不回显 Token、身份或底层错误。
- 中间件只接受由 MCP 专用 `MCPTokenManager` 构造的 `IdentityService`；API JWT 无法通过。未创建 MCP Server、工具或启动入口。
- 未新增/调整测试（按方案留到第 8～9 步）；未启动服务、未迁移数据库、未调用模型。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| 无 Authorization | 401，带 `WWW-Authenticate: Bearer`。 |
| 有效 MCP Token | 200，Context 中身份为 `user/team`。 |
| 重复 Authorization | 401。 |
| API Token | 401。 |
| scheme 大小写不敏感 | 200。 |
| 禁用账号 | 401。 |
| 非成员团队 | 403 `TENANT_ACCESS_DENIED`。 |
| `go build ./...` | 通过。 |
| 专项测试 | 未执行，留到阶段末。 |

第 3 步完成后停等 Owner 确认，不自动实施第 4 步，不提交。

### 第 4 步实施记录（2026-12-14）

- 新增 `internal/mcpserver/get_issue.go`：
  - `GetIssueAdapter`、`NewGetIssueAdapter(*tool.Executor)`；
  - `Tool()` 返回 MCP `get_issue` 定义，输入 schema 只允许必填 `issue_id`，`additionalProperties:false`；
  - `Handler()` 使用低层 `mcp.ToolHandler` 保留原始 Arguments，交给既有 `Executor.Invoke` 做严格解析；
  - 成功结果把既有 JSON 输出放入 TextContent，不改写 Issue 契约；
  - 失败使用 `IsError` + 固定 JSON 错误分类，不把原始错误或未批准正文返回客户端。
- 错误码：`INVALID_ARGUMENTS`、`UNAUTHENTICATED`、`TENANT_ACCESS_DENIED`、`PERMISSION_DENIED`、`MODEL_ACCESS_NOT_APPROVED`、`ISSUE_LOOKUP_FAILED`、`REQUEST_TIMEOUT`、`TOOL_FAILED`；客户端取消按协议取消传播。
- 未复制 Issue 查询、团队隔离、角色检查或外发白名单；未创建 MCP Server、HTTP Handler 或启动入口。
- 因生产代码开始导入官方 SDK，`go mod tidy` 将 `github.com/modelcontextprotocol/go-sdk v1.9.1` 从间接依赖整理为直接依赖；未升级 Go 版本或其他依赖。
- 未新增/调整测试（按方案留到第 8～9 步）；未启动服务、未迁移数据库、未调用模型。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| `get_issue` 已批准记录 | 成功返回既有 JSON，`found=true`。 |
| 未知字段 | `INVALID_ARGUMENTS`，IsError。 |
| 未批准内容 | `MODEL_ACCESS_NOT_APPROVED`，不返回正文。 |
| Viewer 角色 | `PERMISSION_DENIED`。 |
| `Tool()` 名称/schema | 名称为 `get_issue`，schema 仅 `issue_id`。 |
| `go build ./...` | 通过。 |
| 专项测试 | 未执行，留到阶段末。 |

第 4 步完成后停等 Owner 确认，不自动实施第 5 步，不提交。

### 第 5 步实施记录（2026-12-14）

- 新增 `internal/mcpserver/handler.go`：
  - `NewHandler(*auth.IdentityService, *tool.Executor)`；
  - 官方 SDK 无状态 Streamable HTTP，`JSONResponse: true`；
  - 只注册 `/mcp`，其它路径直接 404 且不要求凭证；
  - 认证中间件只包裹 `/mcp`；
  - 请求体上限 256 KiB；SDK 默认本机 Host 防护保留；
  - 请求 Context 30 秒超时；工具输出继续受既有 64 KiB 上限；
  - SDK logger 设为 nil，不把参数、工具内容或底层诊断写入日志；
  - 低层 `AddTool` 只注册 `get_issue`，`tools/list` 只返回该项。
- 未创建 `cmd/mcp-server`、数据库连接、迁移或优雅退出。
- 未新增/调整测试（按方案留到第 8～9 步）；未启动真实独立进程、未迁移数据库、未调用模型。

实际检查（临时探针已删除，不作为阶段验收）：

| 检查 | 实际结果 |
| --- | --- |
| SDK 客户端初始化 + `tools/list` | 连接成功，只返回 `get_issue`。 |
| `tools/call get_issue` | 成功返回既有 JSON，`found=true`。 |
| 未知字段参数 | `IsError`，`INVALID_ARGUMENTS`。 |
| 未认证连接 | 认证失败，不能进入协议处理。 |
| `/mcp` Streamable HTTP | JSON 响应正常。 |
| `go build ./...` | 通过。 |
| 专项测试 | 未执行，留到阶段末。 |

第 5 步完成后停等 Owner 确认，不自动实施第 6 步，不提交。

### 第 6 步实施记录（2026-12-14）

- 新增 `cmd/mcp-server/main.go`：
  - `config.Load()` 读取数据库、Issue 外发白名单和关闭超时；
  - `config.LoadMCP()` 读取 `MCP_ADDR` 与独立 JWT 配置；
  - `auth.NewMCPTokenManager` 独立验签；
  - `store.Open` + `Migrate`；
  - `issue.NewReader` + `tool.NewExecutor(nil, identity, issueReader, nil, nil)`；
  - `mcpserver.NewHandler`，监听 `MCP_ADDR`，`ReadHeaderTimeout` 复用现有配置；
  - SIGINT/SIGTERM 优雅退出并释放连接池。
- 不加载 API JWT、不构造 LLM、不公布文档/Git/日志工具；日志不输出 DSN、密钥或 Token。
- 未新增/调整测试（按方案留到第 8～9 步）；未调用模型。

实际检查（本机 `agent_v2_test`，非开发库；临时二进制已删除）：

| 检查 | 实际结果 |
| --- | --- |
| 启动 | 数据库迁移后监听 `127.0.0.1:0`。 |
| SIGTERM 优雅退出 | 退出码 0，输出 `mcp server stopped`。 |
| `go build ./...` | 通过。 |
| 真实固定端口 MCP 调用 | 未在本步执行；第 5 步已在 `httptest` 中验证协议，固定端口/真实进程验收留第 8～9 步。 |

第 6 步完成后停等 Owner 确认，不自动实施第 7 步，不提交。

### 第 7 步实施记录（2026-12-14）

- `README.md` 增加：
  - 当前状态：第五周第一阶段第 1～6 步生产代码、第 7 步文档、第 8～9 步测试未执行；
  - “MCP 配置”小节：`MCP_ADDR`、`MCP_JWT_SECRET`、Issuer、Audience 与隔离要求；
  - “独立 MCP Server（第一阶段）”章节：启动命令、启动顺序、`/mcp` 协议边界、Bearer 鉴权、`get_issue` 前置条件、未实现能力和当前验证状态。
- 明确当前没有 Token 签发 CLI/HTTP 接口，测试 Token 只能由阶段测试生成；没有写入真实密钥。
- 未修改生产代码；未新增/调整测试；未启动固定端口验收。

实际检查：

| 检查 | 实际结果 |
| --- | --- |
| `git diff --check` | 通过。 |
| README MCP 配置/启动/边界 | 已覆盖；未宣称阶段验收通过。 |
| 构建/测试 | 本步只改文档，沿用第 6 步构建结果。 |

第 7 步完成后停等 Owner 确认，不自动实施第 8 步，不提交。

### 第 8 步实施记录（2026-12-14）

新增测试：

- `internal/auth/mcp_token_test.go`：签发/验签、5 分钟上限、过期、Issuer/Audience、严格 Claims、API/MCP 互拒、未就绪 Manager。
- `internal/config/mcp_test.go`：默认值、环境覆盖、空密钥、回环地址边界、API 配置复用拒绝、`.env` 优先级、脱敏、通用 `Load()` 不依赖 MCP 配置。
- `internal/mcpserver/auth_test.go`：缺失/重复/非法 Bearer、API Token、禁用账号、非成员、401 挑战头、内部错误 500、无效 Token 不泄露解析细节。
- `internal/mcpserver/get_issue_test.go`：成功、未知/重复/缺失参数、Viewer、未批准、未找到、Developer/Maintainer/Admin、错误码不泄露正文。
- `internal/mcpserver/handler_test.go`：SDK 客户端初始化、`tools/list` 仅 `get_issue`、`tools/call`、未知字段、未认证、未知路径、256 KiB 请求体上限、依赖缺失。

实际执行：

| 检查 | 结果 |
| --- | --- |
| `go test ./...`（无数据库） | 通过。 |
| `go test -race ./...`（无数据库） | 通过。 |
| `go test ./...`（隔离 PostgreSQL） | 通过；MCP 测试本身不依赖数据库。 |
| `go vet ./...` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 干净。 |
| SDK 客户端 `tools/list` / `tools/call` | 通过。 |
| 超大请求体 | 413。 |
| 未认证连接 | 401，不能进入协议。 |

限制：真实固定端口独立进程的 MCP 调用留第 9 步；未调用真实模型、未迁移开发库。第 8 步完成后停等 Owner 确认，不自动实施第 9 步，不提交。

### 第 9 步实施记录（2026-12-14）

固定端口真实验收：

- 专用隔离 schema；PostgreSQL `17.12`；`cmd/mcp-server` 真实二进制。
- 固定监听 `127.0.0.1:18091`。
- 真实登录用户：Developer、Viewer；真实 `get_issue` 数据；按实际内容哈希写入 `ISSUE_MODEL_ACCESS_ALLOWLIST`。
- 真实 MCP SDK 客户端完成初始化、`tools/list`、`tools/call`。
- 结果：
  - Developer 调用 `get_issue` 成功，`found=true`；
  - Viewer 返回 `PERMISSION_DENIED`；
  - API JWT 不能建立 MCP 会话；
  - 非 `/mcp` 路径 404；
  - SIGTERM 优雅退出，日志包含 `mcp server stopped`。
- 验收进程使用 Fake/无对话模型调用；验收 schema 在结束后清理。

最终检查：

| 检查 | 结果 |
| --- | --- |
| `go test ./...`（无数据库） | 通过。 |
| `go test -race ./...`（无数据库） | 通过。 |
| `go test ./...`（隔离 PostgreSQL） | 通过。 |
| `go vet ./...` | 通过。 |
| `go build ./...` | 通过。 |
| `gofmt -l cmd internal` / `git diff --check` | 干净。 |
| 固定端口真实 MCP 进程 + SDK 客户端 | 通过。 |

限制：

- 未接入 Agent、未实现 MCP Client 或 Token 签发 API；这些属于后续阶段。
- 未调用真实模型；未验证线上日志源、OAuth、Token 撤销或断线重连。
- 未提交、未推送；开发库未迁移。

第 9 步完成后停等 Owner 确认，不自动提交或推进第五周第二阶段。

### 独立审查修复记录（2026-12-14）

- `internal/mcpserver/response.go` 新增有界响应转换，拦截 SDK 参数解码、协议头和 HTTP 错误的原始诊断，保留错误码、关联 ID 和可信版本列表。
- `handler.go` 将预算移至认证前；接收中间件恢复旧协议 HTTP 取消/期限，并保留 SDK Context；新协议开启 SDK 原生取消传播。
- `get_issue.go` 拒绝 nil 请求及 nil Params。
- 补充 `response_test.go`、`lifetime_test.go`、`authorization_test.go`，覆盖真实 SDK 边界、严格身份/团队/批准参数与关键失败；调整适配器非法请求测试。
- `cmd/mcp-server/main_integration_test.go` 保留可重跑独立进程测试，使用专用测试库随机 schema 与临时回环端口；不读取开发 `.env`，不调用模型。
- 实际验证：带隔离数据库全量普通测试、无数据库全量 race、带数据库 MCP 专项 race、MCP 20 轮、vet/build/gofmt/diff 检查通过。未运行全量数据库 race；本机 PostgreSQL 17.12 / pgvector 0.8.7，相关测试 schema 残留为 0。
- 首轮测试文件括号/导入错误、协议夹具元数据/错误码预期错误及 shell 引号问题已修正后重跑，没有将这些失败计为通过。
- 完整证据见 `z_docs/code_review/week5-stage1-mcp-server.md` 第 9 节。本次属于授权修复与自检，不宣称独立复审通过；未提交，未推进第二阶段。
