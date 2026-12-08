package auth

import (
	"encoding/base64"
	"errors"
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

// Validate 只验证格式及长度，不证明密钥确实来自安全随机源。
// 配置加载负责默认值与修剪；直接构造配置的调用方也必须满足同一契约。
func (c JWTConfig) Validate() error {
	// 32 字节的标准带填充 Base64 恰为 44 字符。先限制长度再解码，
	// 避免错误配置造成无界分配；重新编码比较拒绝换行和非规范编码。
	if len(c.Secret) != 44 {
		return errors.New("auth: AUTH_JWT_SECRET must be standard Base64 encoding of 32 bytes")
	}
	key, err := base64.StdEncoding.Strict().DecodeString(c.Secret)
	if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != c.Secret {
		return errors.New("auth: AUTH_JWT_SECRET must be standard Base64 encoding of 32 bytes")
	}
	if !validJWTClaimConfig(c.Issuer) {
		return errors.New("auth: AUTH_JWT_ISSUER must be nonempty valid text without control characters")
	}
	if !validJWTClaimConfig(c.Audience) {
		return errors.New("auth: AUTH_JWT_AUDIENCE must be nonempty valid text without control characters")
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
