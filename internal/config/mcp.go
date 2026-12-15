package config

import (
	"errors"
	"time"

	"agent-v2/internal/auth"
)

const (
	envMCPAddr        = "MCP_ADDR"
	envMCPJWTSecret   = "MCP_JWT_SECRET"
	envMCPJWTIssuer   = "MCP_JWT_ISSUER"
	envMCPJWTAudience = "MCP_JWT_AUDIENCE"
	envMCPCallTimeout = "MCP_CALL_TIMEOUT"

	defaultMCPAddr        = "127.0.0.1:18081"
	defaultMCPJWTIssuer   = "agent-v2-mcp"
	defaultMCPJWTAudience = "agent-v2-mcp"
	defaultMCPCallTimeout = 120 * time.Second
	maxMCPCallTimeout     = 5 * time.Minute
)

// MCPConfig 只包含独立 MCP 入口的配置；数据库及已有查询参数仍使用 Config。
// 不支持整体序列化或日志输出，尤其不能单独记录 JWT.Secret。
type MCPConfig struct {
	Addr string            `json:"-"`
	JWT  auth.MCPJWTConfig `json:"-"`
}

func (MCPConfig) String() string   { return "config.MCPConfig{redacted}" }
func (MCPConfig) GoString() string { return "config.MCPConfig{redacted}" }

// MCPClientConfig 只由 API 进程的 MCP Client 显式加载；Server 不读取超时，
// Client 也不接受监听端口 0。JWT 仍使用同一套独立 MCP 凭证。
type MCPClientConfig struct {
	Addr        string            `json:"-"`
	JWT         auth.MCPJWTConfig `json:"-"`
	CallTimeout time.Duration     `json:"-"`
}

func (MCPClientConfig) String() string   { return "config.MCPClientConfig{redacted}" }
func (MCPClientConfig) GoString() string { return "config.MCPClientConfig{redacted}" }

// LoadMCP 仅由独立 MCP 入口显式调用，不改变 Load 或 LoadJWT 的行为。
// 本函数只读取配置和检查格式，不监听端口、不连接数据库、不签发或验证 Token。
func LoadMCP() (MCPConfig, error) {
	values, err := readDotenv(dotenvFile)
	if err != nil {
		return MCPConfig{}, err
	}
	addr, err := loopbackAddrValue(envMCPAddr, values, defaultMCPAddr)
	if err != nil {
		return MCPConfig{}, err
	}
	jwtConfig, err := loadMCPJWTConfig(values)
	if err != nil {
		return MCPConfig{}, err
	}
	return MCPConfig{Addr: addr, JWT: jwtConfig}, nil
}

// LoadMCPClient 仅由需要调用独立 MCP Server 的 API 进程显式调用。
// 它不接受端口 0，且把整次远端操作的默认预算固定为 120 秒、上限 5 分钟。
func LoadMCPClient() (MCPClientConfig, error) {
	values, err := readDotenv(dotenvFile)
	if err != nil {
		return MCPClientConfig{}, err
	}
	addr, err := loopbackClientAddrValue(envMCPAddr, values, defaultMCPAddr)
	if err != nil {
		return MCPClientConfig{}, err
	}
	callTimeout, err := durationValue(envMCPCallTimeout, values, defaultMCPCallTimeout)
	if err != nil {
		return MCPClientConfig{}, err
	}
	if callTimeout > maxMCPCallTimeout {
		return MCPClientConfig{}, errors.New("config: MCP_CALL_TIMEOUT must not exceed 5m")
	}
	jwtConfig, err := loadMCPJWTConfig(values)
	if err != nil {
		return MCPClientConfig{}, err
	}
	return MCPClientConfig{Addr: addr, JWT: jwtConfig, CallTimeout: callTimeout}, nil
}

// loadMCPJWTConfig 复用 Server/Client 的 MCP 凭证解析与 API 隔离检查。
func loadMCPJWTConfig(values map[string]string) (auth.MCPJWTConfig, error) {
	cfg := auth.MCPJWTConfig{
		// 密钥没有默认值，也不回退到 API 密钥；进程空值会覆盖 .env。
		Secret:   stringValue(envMCPJWTSecret, values, ""),
		Issuer:   stringValue(envMCPJWTIssuer, values, defaultMCPJWTIssuer),
		Audience: stringValue(envMCPJWTAudience, values, defaultMCPJWTAudience),
	}
	if err := cfg.Validate(); err != nil {
		// 不返回含密钥的半成品配置，底层校验只报告字段名及约束。
		return auth.MCPJWTConfig{}, err
	}

	// 两个进程共用配置来源时，拒绝意外复用 API 的凭证配置。
	// MCP 进程不要求提供 API 密钥；这里只比较可见配置，不加载或校验 API JWT。
	if cfg.Secret == stringValue(envJWTSecret, values, "") {
		return auth.MCPJWTConfig{}, errors.New("config: MCP_JWT_SECRET must differ from AUTH_JWT_SECRET")
	}
	if cfg.Issuer == stringValue(envJWTIssuer, values, defaultJWTIssuer) {
		return auth.MCPJWTConfig{}, errors.New("config: MCP_JWT_ISSUER must differ from AUTH_JWT_ISSUER")
	}
	if cfg.Audience == stringValue(envJWTAudience, values, defaultJWTAudience) {
		return auth.MCPJWTConfig{}, errors.New("config: MCP_JWT_AUDIENCE must differ from AUTH_JWT_AUDIENCE")
	}
	return cfg, nil
}
