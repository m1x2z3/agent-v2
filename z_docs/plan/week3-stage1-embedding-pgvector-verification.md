# 第三周第一阶段：Embedding 客户端与 pgvector 验收

- 状态：四个实施步骤已完成，总体代码审查通过，Owner 已确认并提交。
- 实现提交：`7f182b3`，`feat(embedding): add local client and pgvector smoke verification`。
- 文档性质：2026-12-03 补录归档，依据本会话已确认的方案、实际实现和验证记录整理；不是重新实施指令，也不声称本文件在实现前已经存在。
- 前置条件：第二周持久化主线已交付；第三周采用单轮 RAG，不注入会话历史；继续使用本机 PostgreSQL，Embedding 使用本地 Ollama。
- 本阶段共 4 步，实施时逐步推进、每步完成后等待 Owner 确认。后续阶段继续遵循 [AGENTS.md](../../AGENTS.md)。

## 1. 目标与非目标

### 1.1 目标

1. 确定真实可用的本地 Embedding 模型、完整摘要、维度及调用边界。
2. 提供独立、可并发复用、有输入和超时预算的 Embedding 客户端。
3. 验证本机 PostgreSQL 的 pgvector 扩展能够保存、读取并计算向量余弦距离。
4. 通过一个独立 smoke 入口完成真实模型与数据库联合验证，明确区分 Fake 和外部服务验证。

### 1.2 非目标

- 不创建正式 `documents`、`document_versions`、`chunks` 业务表，不修改应用迁移。
- 不实现文件导入、切分、检索、引用校验或拒答。
- 不接入 HTTP、Agent 或现有 `search_project_docs` 工具。
- 不实现多供应商网关、缓存、重试、向量索引或归一化。
- 不升级或重启 PostgreSQL，不切换到 Docker，不新增 Go 依赖。

## 2. 已确定的环境

以下是本阶段真实验收时的本机环境记录，不代表服务此刻仍运行，也不代表其他环境已验证。

| 项目 | 验收值 |
| --- | --- |
| Ollama | `0.40.19`，Homebrew formula `0.40.19_1` |
| 地址 | `http://127.0.0.1:11434`，本机回环地址 |
| 模型 | `bge-m3:latest`，F16 |
| 完整摘要 | `7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab` |
| 向量维度 | 1024 |
| PostgreSQL | `17.12 (Homebrew)` |
| pgvector | `0.8.7`，安装于 `public` schema |
| 数据库 | 开发库 `agent_v2`、测试库 `agent_v2_test` |

pgvector 使用官方 `v0.8.7` 源码，显式指定 `/opt/homebrew/opt/postgresql@17/bin/pg_config` 编译安装。源码包 SHA-256 为 `cac0b10c360f05b2d521200105ba3697e773d4cd3731f5a915a7e37ebe0bea85`，不使用面向其他 PostgreSQL 主版本的 Homebrew 扩展包。

安装由环境准备步骤显式执行；应用启动、smoke 和测试均不自动安装或删除扩展。安装路径与启停说明见 [README](../../README.md#本地-embedding-环境)，不在本文件重复维护操作手册。

## 3. 核心契约

### 3.1 独立 Embedding 客户端

位置：`internal/embedding/client.go`、`errors.go`、`client_test.go`。

```go
type Config struct {
    BaseURL    string
    Model      string
    Digest     string
    Dimensions int
    Timeout    time.Duration
}

type Batch struct {
    Vectors    [][]float32
    Model      string
    Digest     string
    Dimensions int
}

func NewClient(cfg Config) (*Client, error)
func (c *Client) Embed(ctx context.Context, inputs []string) (Batch, error)
```

- 构造时只校验和复制配置，不联网。仅允许 HTTP 回环根地址，禁止 URL 凭证、查询参数和 fragment，禁用代理与重定向。
- 模型名非空且为合法 UTF-8；摘要必须为完整 64 位十六进制值；维度和超时必须为正数。客户端不固定只接受 1024 维，而是校验配置的预期维度。
- 每批 1～16 条，每条最多 8 KiB，整批最多 64 KiB；拒绝空白或非法 UTF-8，保留原文。
- 每次调用先访问 `GET /api/tags`，核对模型名和完整摘要，再访问 `POST /api/embed`，请求包含 `model`、`input`、`truncate:false`。
- 两次请求共享同一个超时预算，并服从调用方更早的截止时间。构造和非法输入不触发网络请求，不重试。
- 仅接受 HTTP 200；每个成功响应最多读取 2 MiB。不读取非 200 错误正文，不回显上游数据。
- 返回模型名、向量数量及每条维度必须匹配；拒绝 null、非有限元素、全零向量。按输入顺序复制为 `[][]float32`，不归一化，不返回部分批次。
- 错误分类包括非法请求、取消、超时、传输失败、鉴权、限流、上游状态、非法响应及模型不匹配；保留可检查的内部原因，公开错误只输出受控内容。

### 3.2 配置

改动：`internal/config/config.go`、`config_test.go`、`.env.example`。

| 环境变量 | 默认值 |
| --- | --- |
| `EMBEDDING_BASE_URL` | `http://127.0.0.1:11434` |
| `EMBEDDING_MODEL` | `bge-m3:latest` |
| `EMBEDDING_MODEL_DIGEST` | 第 2 节中的完整摘要 |
| `EMBEDDING_DIMENSIONS` | `1024` |
| `EMBEDDING_TIMEOUT` | `60s` |

沿用进程环境变量、当前目录 `.env`、默认值的优先级。空环境变量回到默认值，不回退到 `.env`。配置加载只解析数值，不构造客户端、不探测模型；URL 和摘要在客户端构造时校验。

现有服务未接入 Embedding，但非法维度或超时仍会导致共用的配置加载失败；不能宣称所有 Embedding 配置错误均不影响服务启动。

### 3.3 Smoke 与临时表探针

位置：`cmd/embedding-smoke/main.go`、`main_test.go`、`postgres_integration_test.go`。

- 默认使用两条固定非敏感中文文本，只调用本地 Embedding，不连接数据库、不调用对话模型。
- 仅支持显式 `-check-db` 开关；开启后先校验数据库地址，再调用模型，随后验证数据库。
- 数据库地址必须为带数据库名的回环 PostgreSQL URL；查询参数仅允许单个 `sslmode`、`connect_timeout`，禁止 `PGSERVICE` 覆盖，清除继承的会话参数。
- 要求目标库已在 `public` 启用 pgvector `0.8.7`；探针不执行应用迁移或全局扩展 DDL。
- 数据库步骤共用 `DATABASE_TIMEOUT`，使用一条连接、一个事务及连接私有临时表。
- 通过 `real[]` 参数转换为 `public.vector` 写入，校验数量、维度、逐元素往返和有限且接近零的自距离，再查询到首条向量的余弦距离排序。
- 结束时回滚、核对临时表消失并关闭连接；回滚和关闭各使用独立的有界 5 秒 Context。清理错误合并返回，不得在清理失败时报告成功。
- 成功只打印数量、维度和清理状态；失败非零退出，不打印输入、向量、DSN、配置或原始供应商响应。

## 4. 调用链与失败路径

```text
配置加载 -> 客户端构造 -> 输入校验
  -> 核对模型名与摘要 -> 批量生成向量 -> 校验完整批次
  -> 默认模式：输出安全统计
  -> -check-db 模式：连接数据库 -> 核对扩展 -> 开始事务
       -> 临时表写入与往返校验 -> 余弦距离排序
       -> 回滚与清理校验 -> 关闭连接 -> 输出安全统计
```

- 模型缺失或摘要变化时停止，不继续生成向量；无效元数据与模型不匹配分别分类。
- 任一向量非法则整批失败；输入超限或模型拒绝长输入时不静默截断。
- 超时与取消保留对应 Context 分类，不能统一归为普通上游失败。
- 数据库连接、扩展、SQL、结果校验和清理失败均阻止联合成功摘要。
- 数据库错误仅暴露受控操作名和合法 SQLSTATE，不回显服务端错误原文。
- 真实数据库测试由 `PGVECTOR_TEST=1` 门控；未启用明确 Skip，启用后缺少 `DATABASE_TEST_URL` 必须失败。

## 5. 四个实施步骤

| 步骤 | 已完成交付 | 验证范围 |
| --- | --- | --- |
| 1. pgvector 环境准备 | 为本机 PG17 安装兼容扩展，在开发库和测试库启用；未修改业务表或 Go 代码。 | 确定性 1024 维向量往返、距离 0/1/2、错误维度拒绝、回滚清理、既有数据库回归。 |
| 2. Embedding 客户端 | 独立客户端、错误分类、中文关键流程注释及确定性测试。 | 配置、输入边界、协议、摘要、非法向量、响应上限、取消/超时、重定向、资源关闭与并发复用。 |
| 3. 配置与基础 smoke | 环境变量接线、示例配置、默认 smoke 入口和测试。 | Fake 成功及失败路径；真实 Ollama 两条 1024 维向量；错误摘要的负向验收。 |
| 4. 数据库联合验收 | `-check-db`、临时表探针、集成测试与 README。 | 真实 PostgreSQL 的排序和失败清理、public 对象保留、入口 Fake 接线、真实模型与数据库联合验证及全量回归。 |

本阶段实际仓库改动共 11 个文件：上述客户端 3 个、smoke 3 个、配置 2 个，以及 `.env.example`、`README.md`、`AGENTS.md`。没有修改现有 Store/Agent/HTTP 业务实现、迁移或 Go 依赖。本文件是随后补录的归档，不属于实现提交 `7f182b3`。

## 6. 验证命令与已记录结果

### 6.1 可复现命令

以下命令需要对应的本机服务和环境已准备好；执行验收不等于重新安装依赖。

```bash
# 默认只验证真实 Embedding。
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/embedding-smoke

# 真实模型与数据库联合验证。
env -u GOROOT \
  DATABASE_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go run ./cmd/embedding-smoke -check-db

# 全量测试与 race，显式启用真实数据库测试。
env -u GOROOT PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -count=1

env -u GOROOT PGVECTOR_TEST=1 \
  DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' \
  /Users/mengxiangzhi/sdk/go1.25.1/bin/go test ./... -race -count=1

env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go vet ./...
env -u GOROOT /Users/mengxiangzhi/sdk/go1.25.1/bin/go build ./...
/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal
git diff --check
```

联合成功输出：

```text
embedding_ok vectors=2 dimensions=1024
pgvector_ok temporary_table_cleaned=true
```

### 6.2 总体审查时的实际结果

以下为已完成审查的历史记录，本次补录文档未重新运行测试或真实服务验收。

- 全量测试及 race：在显式配置测试库、允许本机网络访问后通过。
- vet、构建、gofmt 和 `git diff --check`：通过。
- 本阶段三个包重复测试 3 次全部通过；覆盖率为 Embedding 95.8%、配置 100%、smoke 81.0%。
- 真实 Ollama 与 PostgreSQL 联合验收通过：两条 1024 维向量完成临时表往返及清理。
- 验收后只读核对：PostgreSQL 17.12、pgvector 0.8.7/public，探针表残留为 0。
- 未开启门控时 6 个数据库测试全部 Skip，未计为数据库验证通过；开启但缺少地址时按预期失败。
- 首次命令因 shell 引号问题未执行；随后沙箱内测试因禁止监听端口和连接数据库失败。修正命令并获准在沙箱外执行后通过，没有将环境失败隐藏或描述为通过。
- 总体审查覆盖约定的八个维度，未发现必须修改的问题；Owner 明确确认后提交为 `7f182b3`。

## 7. 已知限制与后续边界

- 摘要检查与推理不是原子操作，调用期间不得更新模型标签。
- 字节预算不是 token 保证；只验收短文本链路，未验收长输入边界或 RAG 质量。
- 数据库取消用例覆盖探针调用前取消或过期；未注入 SQL 执行中断线、回滚失败等故障。
- pgvector 是针对 PG17 的源码安装；数据库升级后需要重新检查，不承诺其他 PostgreSQL 或模型版本已通过。
- 基础客户端 Fake 测试、真实数据库加 Fake 模型测试、真实 Ollama 联合验证是三类证据，不能互相替代。
- 阶段完成不代表第三周 RAG 已完成。下一阶段为 [文档导入与向量持久化](week3-stage2-document-import-vector-persistence.md)，须按该方案逐步实施并停等确认。
