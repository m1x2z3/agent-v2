package auth

import (
	"encoding/base64"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// JWTConfig 只保存认证所需配置；没有默认签名密钥或跳过校验的开关。
// 整体输出脱敏不代表字段可以直接记录，尤其禁止单独输出 Secret。
type JWTConfig struct {
	Secret   string `json:"-"`
	Issuer   string `json:"-"`
	Audience string `json:"-"`
}

func (JWTConfig) String() string   { return "auth.JWTConfig{redacted}" }
func (JWTConfig) GoString() string { return "auth.JWTConfig{redacted}" }

// MCPJWTConfig 是 MCP 专用配置，不能直接传入 API 的 TokenManager。
// 独立类型用于区分凭证用途；实际验签和有效期限制由各自的 Manager 执行。
type MCPJWTConfig JWTConfig

func (MCPJWTConfig) String() string   { return "auth.MCPJWTConfig{redacted}" }
func (MCPJWTConfig) GoString() string { return "auth.MCPJWTConfig{redacted}" }

// Validate 只验证格式及长度，不证明密钥确实来自安全随机源。
// 配置加载负责默认值与修剪；直接构造配置的调用方也必须满足同一契约。
func (c JWTConfig) Validate() error {
	return validateJWTConfig(c, "AUTH_JWT")
}

// Validate 复用相同的密钥和声明格式约束，错误只引用 MCP 配置字段名。
func (c MCPJWTConfig) Validate() error {
	return validateJWTConfig(JWTConfig(c), "MCP_JWT")
}

func validateJWTConfig(c JWTConfig, prefix string) error {
	// 32 字节的标准带填充 Base64 恰为 44 字符。先限制长度再解码，
	// 避免错误配置造成无界分配；重新编码比较拒绝换行和非规范编码。
	if len(c.Secret) != 44 {
		return fmt.Errorf("auth: %s_SECRET must be standard Base64 encoding of 32 bytes", prefix)
	}
	key, err := base64.StdEncoding.Strict().DecodeString(c.Secret)
	if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != c.Secret {
		return fmt.Errorf("auth: %s_SECRET must be standard Base64 encoding of 32 bytes", prefix)
	}
	if !validJWTClaimConfig(c.Issuer) {
		return fmt.Errorf("auth: %s_ISSUER must be nonempty valid text without control characters", prefix)
	}
	if !validJWTClaimConfig(c.Audience) {
		return fmt.Errorf("auth: %s_AUDIENCE must be nonempty valid text without control characters", prefix)
	}
	return nil
}

func validJWTClaimConfig(value string) bool {
	if strings.TrimSpace(value) == "" || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
