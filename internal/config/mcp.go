package config

import (
	"errors"

	"agent-v2/internal/auth"
)

const (
	envMCPAddr        = "MCP_ADDR"
	envMCPJWTSecret   = "MCP_JWT_SECRET"
	envMCPJWTIssuer   = "MCP_JWT_ISSUER"
	envMCPJWTAudience = "MCP_JWT_AUDIENCE"

	defaultMCPAddr        = "127.0.0.1:18081"
	defaultMCPJWTIssuer   = "agent-v2-mcp"
	defaultMCPJWTAudience = "agent-v2-mcp"
)

// MCPConfig 只包含独立 MCP 入口的配置；数据库及已有查询参数仍使用 Config。
// 不支持整体序列化或日志输出，尤其不能单独记录 JWT.Secret。
type MCPConfig struct {
	Addr string            `json:"-"`
	JWT  auth.MCPJWTConfig `json:"-"`
}

func (MCPConfig) String() string   { return "config.MCPConfig{redacted}" }
func (MCPConfig) GoString() string { return "config.MCPConfig{redacted}" }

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
	cfg := MCPConfig{
		Addr: addr,
		JWT: auth.MCPJWTConfig{
			// 密钥没有默认值，也不回退到 API 密钥；进程空值会覆盖 .env。
			Secret:   stringValue(envMCPJWTSecret, values, ""),
			Issuer:   stringValue(envMCPJWTIssuer, values, defaultMCPJWTIssuer),
			Audience: stringValue(envMCPJWTAudience, values, defaultMCPJWTAudience),
		},
	}
	if err := cfg.JWT.Validate(); err != nil {
		// 不返回含密钥的半成品配置，底层校验只报告字段名及约束。
		return MCPConfig{}, err
	}

	// 两个进程共用配置来源时，拒绝意外复用 API 的凭证配置。
	// MCP 进程不要求提供 API 密钥；这里只比较可见配置，不加载或校验 API JWT。
	if cfg.JWT.Secret == stringValue(envJWTSecret, values, "") {
		return MCPConfig{}, errors.New("config: MCP_JWT_SECRET must differ from AUTH_JWT_SECRET")
	}
	if cfg.JWT.Issuer == stringValue(envJWTIssuer, values, defaultJWTIssuer) {
		return MCPConfig{}, errors.New("config: MCP_JWT_ISSUER must differ from AUTH_JWT_ISSUER")
	}
	if cfg.JWT.Audience == stringValue(envJWTAudience, values, defaultJWTAudience) {
		return MCPConfig{}, errors.New("config: MCP_JWT_AUDIENCE must differ from AUTH_JWT_AUDIENCE")
	}
	return cfg, nil
}
