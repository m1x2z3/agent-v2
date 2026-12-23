# 第八周第一阶段：配置版本模型与最小管理命令

- 基线：`main`，当前迁移版本为 `0018_async_recovery.sql`。
- 第八周共六个阶段：1. 配置版本模型与最小管理命令；2. 配置激活、回滚与 Run 快照衔接；3. Compose 全服务编排；4. 迁移、种子数据与启动说明；5. 核心业务端到端演示串联；6. 整体验收与关键失败场景复测。
- 本文只展开第一个阶段。按 `AGENTS.md` 约定，分步实施时每完成一步停下等待确认。

## 1. 目标与非目标

### 1.1 目标

- 为当前实际使用的 Prompt、Schema、模型配置、工具版本和策略引用建立统一的不可变版本模型。
- 配置版本持久化到 PostgreSQL，为第二阶段的激活和回滚提供稳定记录。
- 只保存安全引用、版本和 SHA-256 摘要，不保存 Prompt 正文、密钥、Question、Answer、完整模型输出或工具数据。
- 提供可信本机 `config-admin` 命令，支持创建、查询和列表。

### 1.2 非目标

- 不实现激活、回滚和当前生效指针。
- 不改造 Run、Worker、Publisher、Agent 或 HTTP 业务调用链。
- 不建设管理 UI、配置中心、多供应商路由、灰度发布或自动门禁。
- 不新增环境变量；命令复用现有 `DATABASE_URL` 配置。
- 不自动迁移数据库；维护命令要求目标库已经完成迁移。

## 2. 核心契约

### 2.1 Manifest

`internal/config` 提供 `ConfigManifest`，固定使用 `schema_version=1`：

```json
{
  "schema_version": 1,
  "prompts": [{"name": "analysis", "version": "v1", "digest": "<64位小写sha256>"}],
  "schemas": [{"name": "search_project_docs", "version": "v1", "digest": "<64位小写sha256>"}],
  "model": {
    "name": "deepseek-chat",
    "config_ref": "llm-default-v1",
    "digest": "<64位小写sha256>"
  },
  "tools": [{"name": "create_issue", "version": "v1", "digest": "<64位小写sha256>"}],
  "policies": [{"name": "execution-policy", "version": "v1", "digest": "<64位小写sha256>"}]
}
```

- 当前作用域固定为 `global`，不在本阶段按团队拆分。
- 只允许固定字段；未知字段、缺失字段、重复引用和重复 JSON 尾部内容均拒绝。
- 引用名称、版本和模型配置引用只允许安全标识符，不接受空白、NUL、控制字符或任意正文。
- Digest 必须是 64 位小写 SHA-256 十六进制。
- 每类引用按名称排序后生成规范 JSON；同类名称重复时拒绝。
- `manifest_hash` 是规范 JSON 的 SHA-256 小写十六进制摘要，后续用于激活和 Run 快照核对。

### 2.2 数据库记录

第二步新增 `0019_config_versions.sql`，创建 `config_versions` 表：

- `version_id`：服务端生成的 `cfg_` 前缀 ID；
- `revision`：数据库生成的单调递增编号；
- `scope`：当前只允许 `global`；
- `manifest`：保留规范字节顺序的 JSON；
- `manifest_hash`：规范 JSON 的 SHA-256；
- `created_at`：数据库时间；
- `created_by`：固定维护命令标识。

配置版本只允许插入和查询，不提供更新、删除或激活字段。

## 3. Store 与命令契约

后续步骤新增：

```go
CreateConfigVersion(context.Context, CreateConfigVersionParams) (ConfigVersion, error)
GetConfigVersion(context.Context, scope, versionID string) (ConfigVersion, error)
ListConfigVersions(context.Context, scope string, limit int) ([]ConfigVersionSummary, error)
```

新增 `cmd/config-admin`：

```text
config-admin create -manifest-file <path>
config-admin get -version-id <id>
config-admin list [-limit <n>]
```

命令使用标准库 `flag` 和 JSON 输出，复用现有 `config.Load`、`store.Open` 与安全错误处理风格。成功输出只包含版本 ID、revision、时间、hash 和安全引用；不回显 DSN、文件原文、密钥、Prompt、问题、答案、模型输出或工具数据。

## 4. 调用链与失败路径

```text
config-admin create
  -> 读取 Manifest 文件
  -> 严格 JSON 解码
  -> 规范化、校验引用和摘要
  -> Store 插入不可变版本
  -> 输出安全 JSON
```

- JSON 非法、未知字段、重复字段或引用非法：连接数据库前拒绝。
- 版本 ID 或同作用域摘要冲突：事务回滚，不创建部分记录。
- 查询不存在的版本：返回稳定未找到错误。
- 数据库连接失败：非零退出，不输出 DSN 或 PostgreSQL 原始错误。
- 输出短写或管道关闭：提示结果可能已提交并要求核对，不声称数据库回滚。
- 迁移失败：保留历史版本和校验和，不继续执行后续业务。

## 5. 改动文件

### 第一阶段第一步

- `internal/config/config_version.go`：Manifest 类型、严格解析、规范化和摘要计算。
- `internal/config/config_version_test.go`：模型成功与失败路径测试。

### 后续步骤

- `internal/store/migrations/0019_config_versions.sql`
- `internal/store/config_versions.go`
- `cmd/config-admin/main.go`
- 对应 Store、迁移和 CLI 测试
- `README.md`

## 6. 测试范围

第一步覆盖：

- 合法 Manifest 解析、排序和稳定 JSON；
- 重复名称、非法摘要、空引用、NUL、控制字符、未知字段、尾部 JSON 和错误版本；
- 摘要稳定性及字段变化导致摘要变化；
- 测试错误和格式化输出不泄露原始正文或敏感标记。

阶段最后一步集中补齐 PostgreSQL 集成测试和 CLI 测试，覆盖迁移回滚、重复版本、查询不存在、输出失败和完整命令流程。

## 7. 验证命令

```bash
GO=/Users/mengxiangzhi/sdk/go1.25.1/bin/go

$GO test -mod=readonly ./internal/config -count=1
$GO test -mod=readonly -race ./internal/config -count=1
$GO vet -mod=readonly ./internal/config
$GO build -mod=readonly ./internal/config
/bin/sh -c 'test -z "$(/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l internal/config)"'
git diff --check
```

PostgreSQL 集成测试在阶段最后一步使用 `DATABASE_TEST_URL` 的回环地址和隔离 schema；未配置时明确记录为未执行，不将 Skip 计为通过。

## 8. 分步实施

1. 定义配置版本 Manifest、严格解析、规范化和摘要计算。
2. 新增 PostgreSQL `0019` 迁移并适配迁移断言。
3. 实现 Store 创建、查询和列表。
4. 实现 `config-admin create/get/list`。
5. 集中补齐测试、更新 README、执行完整验证和阶段审查。

## 第一步实施记录

- 新增 `internal/config/config_version.go`：定义配置引用、模型引用和 Manifest；严格拒绝未知字段、重复 JSON 键、多个 JSON 值、不安全标识符和非小写 SHA-256。
- 实现引用复制、名称去重、固定排序、规范 JSON 序列化和 `manifest_hash` 计算；格式化输出对配置引用脱敏。
- 新增 `internal/config/config_version_test.go`：覆盖规范化排序、稳定摘要、非法版本、未知字段、重复字段、重复引用、非法摘要、正文型引用和格式化脱敏。
- 已执行并通过：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/config -count=1`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/config`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/config`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt`
  - `git diff --check`
- 本步未新增数据库表、Store 方法、CLI 或运行时激活逻辑；等待确认后进入第二步。

## 第二步实施记录

- 新增 `internal/store/migrations/0019_config_versions.sql`：创建全局不可变配置版本表、版本 ID/作用域/Manifest/摘要约束及查询索引。
- 未修改 `0001`～`0018` 的迁移内容；将嵌入迁移总数更新为 19，并增加 `0019` 文件和 `config_versions` 表断言。
- 已执行并通过：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/store -run '^TestEmbeddedMigrationsAreUsable$|^TestMigrateRequiresStore$' -count=1`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/store`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/store`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt`
  - `git diff --check`
- 本步未实现配置版本 Store 读写、`config-admin` 或激活/回滚；等待确认后进入第三步。

## 第三步实施记录

- 新增 `internal/store/config_versions.go`：实现配置版本创建、按作用域和版本 ID 查询、按 revision 倒序分页列表。
- Store 层校验固定作用域、创建者、版本 ID、Manifest JSON object、大小边界和 SHA-256 摘要；数据库使用 `json` 保留规范字节顺序，避免 `jsonb` 读取时重排对象键导致摘要无法复核。不重复实现 `internal/config` 的 Manifest 字段语义，避免形成 `config -> store` 循环依赖。
- 将 `pgx.ErrNoRows` 转换为 `ErrConfigVersionNotFound`，将已知主键、revision 和同作用域摘要唯一冲突转换为 `ErrConfigVersionConflict`；数据库原始错误和 Manifest 内容不向上层暴露。
- 创建和读取后都复核数据库返回值；列表只返回安全元数据，不读取 Manifest 正文。
- 已执行并通过：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w internal/store/config_versions.go`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./internal/store -run '^TestEmbeddedMigrationsAreUsable$|^TestMigrateRequiresStore$' -count=1`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./internal/store`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./internal/store`
  - `test -z "$(/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l internal/store)"`
  - `git diff --check`
- 本步未实现 `config-admin`、激活/回滚或 Run 快照；等待确认后进入第四步。

## 第四步实施记录

- 新增 `cmd/config-admin/main.go`，提供：
  - `config-admin create -manifest-file <path>`：读取并限制 Manifest 文件大小，调用 `config.ParseConfigManifest` 规范化后创建不可变版本。
  - `config-admin get -version-id <id>`：读取指定全局版本并输出安全 Manifest 与元数据。
  - `config-admin list [-limit <n>]`：按 revision 倒序输出版本元数据列表，默认 20 条，最多 100 条。
- 命令复用现有 `config.Load` 和 `store.Open`，要求目标数据库已经迁移，不自动执行迁移。
- 命令参数、文件读取、数据库错误和 JSON 输出均使用固定安全错误分类；不回显路径、DSN、Manifest 原文之外的敏感信息、Prompt 正文、密钥、问题、答案或模型输出。
- 数据库提交成功后若输出失败，明确提示结果可能已提交并要求核对，不声称已回滚。
- 已执行并通过：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -w cmd/config-admin/main.go`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./cmd/config-admin -count=1`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./cmd/config-admin`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./cmd/config-admin`
  - `test -z "$(/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd/config-admin internal/store internal/config)"`
  - `git diff --check`
- 本步未新增 CLI 测试、PostgreSQL 端到端测试或 README 说明；这些内容统一留到第五步补齐。

## 第五步实施记录

- 新增 `cmd/config-admin/main_test.go`：覆盖参数拒绝、帮助输出、Manifest 文件读取与大小上限、短写/断管错误、规范 Manifest 输出、重复摘要冲突、不存在版本和列表输出。
- CLI 集成测试使用 `DATABASE_TEST_URL` 时创建隔离 schema，验证目标库未迁移时命令不会自行迁移，迁移后完成 create/get/list 全链路，并核对输出失败不会回滚已提交记录。
- 修正 `config-admin` 输出写入的短写检测，并拒绝重复 `-limit` 参数；避免维护命令将部分输出或被覆盖参数误报为成功。
- 更新 `README.md`：补充 `config-admin` 使用说明、Manifest 安全边界、当前仅支持 `global` 作用域和 `0019_config_versions.sql` 迁移说明。
- 已执行并通过：
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly ./... -count=1`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go test -mod=readonly -race ./... -count=1`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go vet -mod=readonly ./...`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go build -mod=readonly ./...`
  - `/Users/mengxiangzhi/sdk/go1.25.1/bin/go mod verify`
  - `test -z "$(/Users/mengxiangzhi/sdk/go1.25.1/bin/gofmt -l cmd internal z_docs 2>/dev/null)"`
  - `git diff --check`
- `TestIntegrationConfigAdminLifecycle` 已实际启动，但因未设置 `DATABASE_TEST_URL` 按约定 Skip；真实 PostgreSQL 集成验证未执行，不能等同于通过。
- 第一个阶段的五个实施步骤已完成；本阶段仍未实现配置激活、回滚或 Run 快照，这些属于第二阶段。

## 独立复审与整改记录

- 复审发现数据库 `jsonb` 会在读取时规范化对象键，可能导致 Store 用读取字节复核 `manifest_hash` 时误判；已将 `config_versions.manifest` 改为保留原始规范字节的 `json`，并保留对象类型和 64 KiB 大小约束。
- 复审发现 `config-admin create` 会先连接数据库再读取 Manifest；已调整为先读取、限长和严格解析 Manifest，输入失败不会触发数据库连接。
- 复审发现 CLI 短写检测、重复 `-limit` 参数覆盖和 Store 单元测试覆盖不足；已修复并新增 Store 参数、边界、错误分类、nil 依赖和脱敏格式测试。
- 复审后验证通过：
  - `DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' go test ./internal/store -run '^TestIntegrationMigrateCreatesCoreTables$|^TestIntegrationMigrateConcurrent$' -v -count=1`
  - `DATABASE_TEST_URL='postgres://localhost:5432/agent_v2_test?sslmode=disable' go test ./cmd/config-admin -run '^TestIntegrationConfigAdminLifecycle$' -v -count=1`
  - 全量普通测试、全量 race、全量 vet、全量 build、`go mod verify`、gofmt 和 diff 检查均通过。
