// Package config 负责解析 HTTP 服务、数据库与模型客户端所需的配置。
//
// 配置来源按优先级从高到低为：进程环境变量、当前工作目录下可选的 .env 文件、
// 代码默认值。本包只加载配置，不实例化模型客户端，也不发起任何网络请求。
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"agent-v2/internal/embedding"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
)

// 配置项的环境变量名。错误信息直接引用这些名字，保证与部署文档一致。
const (
	envHTTPAddr              = "HTTP_ADDR"
	envHTTPReadHeaderTimeout = "HTTP_READ_HEADER_TIMEOUT"
	envHTTPShutdownTimeout   = "HTTP_SHUTDOWN_TIMEOUT"
	envAgentRequestTimeout   = "AGENT_REQUEST_TIMEOUT"
	envAsyncTaskBudget       = "ASYNC_TASK_BUDGET"
	envAsyncProfileVersion   = "ASYNC_PROFILE_VERSION"
	envDocumentImportTimeout = "DOCUMENT_IMPORT_TIMEOUT"
	envDocumentSearchTimeout = "DOCUMENT_SEARCH_TIMEOUT"

	envDatabaseURL      = "DATABASE_URL"
	envDatabaseTimeout  = "DATABASE_TIMEOUT"
	envDatabaseMaxConns = "DATABASE_MAX_CONNS"

	envLLMBaseURL = "LLM_BASE_URL"
	envLLMAPIKey  = "LLM_API_KEY"
	envLLMModel   = "LLM_MODEL"
	envLLMTimeout = "LLM_TIMEOUT"

	envEmbeddingBaseURL    = "EMBEDDING_BASE_URL"
	envEmbeddingModel      = "EMBEDDING_MODEL"
	envEmbeddingDigest     = "EMBEDDING_MODEL_DIGEST"
	envEmbeddingDimensions = "EMBEDDING_DIMENSIONS"
	envEmbeddingTimeout    = "EMBEDDING_TIMEOUT"

	envRedisAddr                  = "REDIS_ADDR"
	envRedisPassword              = "REDIS_PASSWORD"
	envRedisDB                    = "REDIS_DB"
	envRedisStream                = "REDIS_STREAM"
	envRedisTimeout               = "REDIS_TIMEOUT"
	envAsyncWorkerGroup           = "ASYNC_WORKER_GROUP"
	envAsyncWorkerName            = "ASYNC_WORKER_NAME"
	envAsyncWorkerBlock           = "ASYNC_WORKER_BLOCK"
	envAsyncWorkerBatch           = "ASYNC_WORKER_BATCH"
	envAsyncRecoveryIdleThreshold = "ASYNC_RECOVERY_PENDING_IDLE"
	envAsyncRecoveryPendingLimit  = "ASYNC_RECOVERY_PENDING_LIMIT"
)

// 代码默认值，与 .env.example 保持一致。
//
// LLM_BASE_URL 是 OpenAI 兼容接口的根路径（不是完整的 chat completions 地址），
// 客户端会在其后拼接 /chat/completions。LLM_API_KEY 没有默认值：
// 空表示「未配置模型」，服务仍可启动。
const (
	defaultHTTPAddr          = "127.0.0.1:18080"
	defaultReadHeaderTimeout = 5 * time.Second
	defaultShutdownTimeout   = 10 * time.Second

	// defaultAgentRequestTimeout 覆盖 Agent 理论最坏路径：10 次模型调用 × 30s
	// 加上 6 次检索 × 90s 约为 14m，这里留出调度与本地处理的余量。
	defaultAgentRequestTimeout   = 15 * time.Minute
	defaultAsyncTaskBudget       = 15 * time.Minute
	defaultAsyncProfileVersion   = AsyncProfileVersion
	defaultDocumentImportTimeout = 5 * time.Minute
	defaultDocumentSearchTimeout = 90 * time.Second

	// 本地 Compose / Homebrew 示例值；真实 DSN 只放在 .env 或进程环境里。
	defaultDatabaseURL      = "postgres://agent_v2:agent_v2_local@127.0.0.1:5432/agent_v2?sslmode=disable"
	defaultDatabaseTimeout  = 10 * time.Second
	defaultDatabaseMaxConns = 10

	defaultLLMBaseURL = "https://api.deepseek.com/v1"
	defaultLLMModel   = "deepseek-chat"
	defaultLLMTimeout = 30 * time.Second

	defaultEmbeddingBaseURL    = "http://127.0.0.1:11434"
	defaultEmbeddingModel      = "bge-m3:latest"
	defaultEmbeddingDigest     = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	defaultEmbeddingDimensions = 1024
	defaultEmbeddingTimeout    = 60 * time.Second

	defaultRedisAddr                  = "127.0.0.1:6379"
	defaultRedisStream                = "agent-v2:async-runs"
	defaultRedisDB                    = int32(0)
	defaultRedisTimeout               = 5 * time.Second
	defaultAsyncWorkerGroup           = "agent-v2:async-workers"
	defaultAsyncWorkerBlock           = 5 * time.Second
	defaultAsyncWorkerBatch           = 1
	defaultAsyncRecoveryIdleThreshold = time.Minute
	defaultAsyncRecoveryPendingLimit  = 1000
)

// dotenvFile 是相对当前工作目录查找的可选配置文件。
const dotenvFile = ".env"

// Config 是服务启动所需的全部配置。
type Config struct {
	// HTTPAddr 是数字回环 IP 与端口，例如 "127.0.0.1:18080" 或 "[::1]:18080"。
	HTTPAddr string
	// ReadHeaderTimeout 是读取请求头的超时时间，必须大于 0。
	ReadHeaderTimeout time.Duration
	// ShutdownTimeout 是优雅退出的最长等待时间，必须大于 0。
	ShutdownTimeout time.Duration
	// AgentRequestTimeout 是单个 POST /agent 请求的整请求上限，必须大于 0。
	AgentRequestTimeout time.Duration
	// DocumentImportTimeout 覆盖整次内存文档导入，必须大于 0。
	DocumentImportTimeout time.Duration
	// DocumentSearchTimeout 覆盖问题向量化和数据库检索，必须大于 0。
	DocumentSearchTimeout time.Duration
	// DocumentModelAccessAllowlist 是只读的文档模型访问配置；nil 表示没有任何批准。
	// 此处只加载批准范围，不执行检索或授权检查。
	DocumentModelAccessAllowlist *DocumentModelAccessAllowlist
	// IssueModelAccessAllowlist 是只读的 Issue 模型外发配置；nil 表示没有任何批准。
	// 只加载批准范围，不执行查询或授权检查。
	IssueModelAccessAllowlist *IssueModelAccessAllowlist
	// GitReadTimeout 是 Git 查询、解析与外发校验的总预算；仓库绑定改由数据库维护。
	GitReadTimeout time.Duration
	// GitModelAccessAllowlist 是提交外发白名单；nil 表示没有任何批准。
	// 仅加载静态安全策略，不查库、不扫描文件系统。
	GitModelAccessAllowlist *GitModelAccessAllowlist
	// ErrorLogSearchTimeout 是日志 Reader 查询、校验、哈希与批准的总预算。
	ErrorLogSearchTimeout time.Duration
	// ErrorLogModelAccessAllowlist 是日志外发白名单；nil 表示没有任何批准。
	// 配置加载不查库、不读取日志内容。
	ErrorLogModelAccessAllowlist *ErrorLogModelAccessAllowlist
	// Database 是 PostgreSQL 连接配置。
	// 依赖方向为 config -> store；store 不反向导入本包。
	Database store.Config
	// LLM 是模型客户端配置。APIKey 为空表示尚未配置模型，
	// 是否可用由 llm.NewClient 在构造时判断。
	LLM llm.Config
	// Embedding 供 embedding-smoke、文档导入器与检索器使用，不在服务启动时探测 Ollama。
	// 依赖方向为 config -> embedding，客户端不反向读取配置。
	Embedding embedding.Config
	// Redis 只描述异步 Publisher 所需的连接参数；Load 不创建客户端、不 Ping Redis。
	Redis RedisConfig
}

// Load 读取并校验配置。它只读取配置，不启动监听器：
// 调用方需要在拿到错误时放弃启动。
func Load() (Config, error) {
	dotenvValues, err := readDotenv(dotenvFile)
	if err != nil {
		return Config{}, err
	}

	httpAddr, err := httpAddrValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}

	readHeaderTimeout, err := durationValue(envHTTPReadHeaderTimeout, dotenvValues, defaultReadHeaderTimeout)
	if err != nil {
		return Config{}, err
	}

	shutdownTimeout, err := durationValue(envHTTPShutdownTimeout, dotenvValues, defaultShutdownTimeout)
	if err != nil {
		return Config{}, err
	}

	agentRequestTimeout, err := durationValue(envAgentRequestTimeout, dotenvValues, defaultAgentRequestTimeout)
	if err != nil {
		return Config{}, err
	}
	if _, err := loadAsyncConfig(dotenvValues); err != nil {
		return Config{}, err
	}
	documentImportTimeout, err := durationValue(envDocumentImportTimeout, dotenvValues, defaultDocumentImportTimeout)
	if err != nil {
		return Config{}, err
	}
	documentSearchTimeout, err := durationValue(envDocumentSearchTimeout, dotenvValues, defaultDocumentSearchTimeout)
	if err != nil {
		return Config{}, err
	}
	documentModelAccessAllowlist, err := documentModelAccessAllowlistValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}
	issueModelAccessAllowlist, err := issueModelAccessAllowlistValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}
	gitReadTimeout, err := gitReadTimeoutValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}
	gitModelAccessAllowlist, err := gitModelAccessAllowlistValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}
	errorLogSearchTimeout, err := errorLogSearchTimeoutValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}
	errorLogModelAccessAllowlist, err := errorLogModelAccessValue(dotenvValues)
	if err != nil {
		return Config{}, err
	}

	llmTimeout, err := durationValue(envLLMTimeout, dotenvValues, defaultLLMTimeout)
	if err != nil {
		return Config{}, err
	}

	databaseTimeout, err := durationValue(envDatabaseTimeout, dotenvValues, defaultDatabaseTimeout)
	if err != nil {
		return Config{}, err
	}

	databaseMaxConns, err := int32Value(envDatabaseMaxConns, dotenvValues, defaultDatabaseMaxConns)
	if err != nil {
		return Config{}, err
	}

	// 这里只解析数值；URL、模型摘要和模型可用性留到实际构造、调用客户端时校验。
	embeddingTimeout, err := durationValue(envEmbeddingTimeout, dotenvValues, defaultEmbeddingTimeout)
	if err != nil {
		return Config{}, err
	}
	embeddingDimensions, err := int32Value(envEmbeddingDimensions, dotenvValues, defaultEmbeddingDimensions)
	if err != nil {
		return Config{}, err
	}
	redisConfig, err := loadRedisConfig(dotenvValues)
	if err != nil {
		return Config{}, err
	}

	return Config{
		HTTPAddr:                     httpAddr,
		ReadHeaderTimeout:            readHeaderTimeout,
		ShutdownTimeout:              shutdownTimeout,
		AgentRequestTimeout:          agentRequestTimeout,
		DocumentImportTimeout:        documentImportTimeout,
		DocumentSearchTimeout:        documentSearchTimeout,
		DocumentModelAccessAllowlist: documentModelAccessAllowlist,
		IssueModelAccessAllowlist:    issueModelAccessAllowlist,
		GitReadTimeout:               gitReadTimeout,
		GitModelAccessAllowlist:      gitModelAccessAllowlist,
		ErrorLogSearchTimeout:        errorLogSearchTimeout,
		ErrorLogModelAccessAllowlist: errorLogModelAccessAllowlist,
		Database: store.Config{
			DSN:      stringValue(envDatabaseURL, dotenvValues, defaultDatabaseURL),
			Timeout:  databaseTimeout,
			MaxConns: databaseMaxConns,
		},
		LLM: llm.Config{
			BaseURL: stringValue(envLLMBaseURL, dotenvValues, defaultLLMBaseURL),
			// 空 Key 是合法状态：服务照常启动，只是不能调用模型。
			APIKey:  stringValue(envLLMAPIKey, dotenvValues, ""),
			Model:   stringValue(envLLMModel, dotenvValues, defaultLLMModel),
			Timeout: llmTimeout,
		},
		Embedding: embedding.Config{
			BaseURL:    stringValue(envEmbeddingBaseURL, dotenvValues, defaultEmbeddingBaseURL),
			Model:      stringValue(envEmbeddingModel, dotenvValues, defaultEmbeddingModel),
			Digest:     stringValue(envEmbeddingDigest, dotenvValues, defaultEmbeddingDigest),
			Dimensions: int(embeddingDimensions),
			Timeout:    embeddingTimeout,
		},
		Redis: redisConfig,
	}, nil
}

// readDotenv 读取可选的 .env 文件。
//
// 文件不存在表示没有额外配置，返回空映射；文件存在但无法打开或解析时返回错误，
// 由调用方终止启动，避免带着半个配置继续运行。
//
// 这里先自行打开文件再交给 godotenv 解析，是为了控制错误信息：godotenv 的解析
// 错误会把 .env 的内容片段（例如密钥）带进 message，而启动错误会被写入日志，
// 因此解析失败只报告文件不可用，不回显内容。
func readDotenv(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		// 打开失败只涉及路径与权限，保留原因便于排查；
		// *fs.PathError 自带 "open <path>: " 前缀，这里不再重复拼路径。
		return nil, fmt.Errorf("config: %w", err)
	}
	defer file.Close()

	values, err := godotenv.Parse(file)
	if err != nil {
		return nil, fmt.Errorf("config: %s is not a valid .env file", path)
	}
	return values, nil
}

// lookup 返回配置项的原始值（已去除首尾空白）。
//
// 进程环境变量只要存在就优先生效，即使值为空也不再回退到 .env，
// 避免“空值到底算未设置还是覆盖”的歧义；空值统一由调用方替换为默认值。
func lookup(key string, dotenvValues map[string]string) (string, bool) {
	if raw, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(raw), true
	}
	if raw, ok := dotenvValues[key]; ok {
		return strings.TrimSpace(raw), true
	}
	return "", false
}

// stringValue 解析字符串配置项，未设置或为空时返回默认值。
func stringValue(key string, dotenvValues map[string]string, fallback string) string {
	raw, ok := lookup(key, dotenvValues)
	if !ok || raw == "" {
		return fallback
	}
	return raw
}

// httpAddrValue 在任何外部连接前限制服务只能监听本机回环地址。
func httpAddrValue(dotenvValues map[string]string) (string, error) {
	return loopbackAddrValue(envHTTPAddr, dotenvValues, defaultHTTPAddr)
}

// loopbackAddrValue 供 API 与 MCP 监听地址共用，错误只引用配置项名。
func loopbackAddrValue(key string, dotenvValues map[string]string, fallback string) (string, error) {
	return loopbackAddrValueWithPort(key, dotenvValues, fallback, true)
}

// loopbackClientAddrValue 用于出站客户端：不允许端口 0，避免把系统临时端口
// 误当成可连接的固定目标。监听地址仍由 loopbackAddrValue 保留端口 0。
func loopbackClientAddrValue(key string, dotenvValues map[string]string, fallback string) (string, error) {
	return loopbackAddrValueWithPort(key, dotenvValues, fallback, false)
}

func loopbackAddrValueWithPort(key string, dotenvValues map[string]string, fallback string, allowZeroPort bool) (string, error) {
	raw := stringValue(key, dotenvValues, fallback)

	// 直接解析数字 IP 与端口，不执行 DNS 或服务名解析，避免主机名解析结果
	// 改变监听范围。回环地址不需要 zone；端口 0 只对监听入口保留。
	addr, err := netip.ParseAddrPort(raw)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" ||
		(!allowZeroPort && addr.Port() == 0) {
		// 标准库解析错误会包含原配置值，只返回字段与约束，不回显误填的敏感内容。
		ports := "0-65535"
		if !allowZeroPort {
			ports = "1-65535"
		}
		return "", fmt.Errorf("config: %s must be a loopback IP address and numeric port (%s), without a zone", key, ports)
	}
	return raw, nil
}

// int32Value 解析 int32 配置项，未设置或为空时返回默认值。
//
// 解析失败、非正数或超出 int32 范围时返回错误，错误只指出环境变量名。
func int32Value(key string, dotenvValues map[string]string, fallback int32) (int32, error) {
	raw, ok := lookup(key, dotenvValues)
	if !ok || raw == "" {
		return fallback, nil
	}

	value, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a 32-bit integer", key)
	}
	if value <= 0 {
		return 0, fmt.Errorf("config: %s must be greater than 0", key)
	}
	return int32(value), nil
}

// durationValue 解析时间间隔配置项，未设置或为空时返回默认值。
//
// 解析失败或值不为正数时返回错误，错误只指出环境变量名，不回显配置值。
func durationValue(key string, dotenvValues map[string]string, fallback time.Duration) (time.Duration, error) {
	raw, ok := lookup(key, dotenvValues)
	if !ok || raw == "" {
		return fallback, nil
	}

	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a duration such as 5s or 500ms", key)
	}
	if value <= 0 {
		return 0, fmt.Errorf("config: %s must be greater than 0", key)
	}
	return value, nil
}
