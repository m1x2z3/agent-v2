package config

import "agent-v2/internal/auth"

const (
	envJWTSecret       = "AUTH_JWT_SECRET"
	envJWTIssuer       = "AUTH_JWT_ISSUER"
	envJWTAudience     = "AUTH_JWT_AUDIENCE"
	defaultJWTIssuer   = "agent-v2"
	defaultJWTAudience = "agent-v2-api"
)

// LoadJWT 仅由需要认证的入口显式调用；与通用 Load 分离，
// 使文档及维护 CLI 不需要签名密钥；认证服务器在连接数据库前强制调用。
func LoadJWT() (auth.JWTConfig, error) {
	values, err := readDotenv(dotenvFile)
	if err != nil {
		return auth.JWTConfig{}, err
	}
	cfg := auth.JWTConfig{
		// 进程空值会覆盖 .env，密钥无默认值，校验时必须拒绝。
		Secret:   stringValue(envJWTSecret, values, ""),
		Issuer:   stringValue(envJWTIssuer, values, defaultJWTIssuer),
		Audience: stringValue(envJWTAudience, values, defaultJWTAudience),
	}
	if err := cfg.Validate(); err != nil {
		// 失败不返回包含密钥的半成品配置；校验错误只含固定字段名与约束。
		return auth.JWTConfig{}, err
	}
	return cfg, nil
}
