package auth

import (
	"encoding/base64"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// MCPTokenLifetime 是 MCP 专用 Token 的固定最大有效期。
// 签发方必须按原登录 Token 的剩余有效期取更短值，不能突破该上限。
const MCPTokenLifetime = 5 * time.Minute

// ErrMCPTokenLifetime 表示请求的 MCP Token 有效期无效或超过 5 分钟。
var ErrMCPTokenLifetime = errors.New("auth: MCP token lifetime must be between 1 second and 5 minutes")

// MCPTokenManager 只验证 MCP 专用凭证；独立类型防止误传给 API TokenManager。
// 它与 API TokenManager 使用不同配置、密钥和 Audience，不能互相接受 Token。
type MCPTokenManager struct {
	key      []byte
	issuer   string
	audience string
	now      func() time.Time
}

func (MCPTokenManager) String() string   { return "auth.MCPTokenManager{redacted}" }
func (MCPTokenManager) GoString() string { return "auth.MCPTokenManager{redacted}" }

// NewMCPTokenManager 使用独立 MCP 配置构造验签器，不读取或回退 API 凭证。
func NewMCPTokenManager(cfg MCPJWTConfig) (*MCPTokenManager, error) {
	return newMCPTokenManager(cfg, time.Now)
}

func newMCPTokenManager(cfg MCPJWTConfig, now func() time.Time) (*MCPTokenManager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		return nil, ErrTokenManager
	}
	key, err := base64.StdEncoding.Strict().DecodeString(cfg.Secret)
	if err != nil {
		return nil, ErrTokenManager
	}
	return &MCPTokenManager{key: key, issuer: cfg.Issuer, audience: cfg.Audience, now: now}, nil
}

// Sign 只签发可信调用方已确认的用户/团队身份，并强制有效期不超过 5 分钟。
// lifetime 小于 1 秒或超过上限都拒绝，避免生成没有可用窗口或越界的 Token。
func (m *MCPTokenManager) Sign(userID, tenantID string, lifetime time.Duration) (string, error) {
	if !m.ready() {
		return "", ErrTokenManager
	}
	if !validTokenID(userID) || !validTokenID(tenantID) {
		return "", ErrInvalidTokenIdentity
	}
	if lifetime <= 0 || lifetime > MCPTokenLifetime {
		return "", ErrMCPTokenLifetime
	}
	seconds := int64(lifetime / time.Second)
	if seconds < 1 {
		return "", ErrMCPTokenLifetime
	}
	now := m.now()
	if now.Unix() < 0 || now.Unix() > maxTokenUnix-seconds {
		return "", ErrTokenSigning
	}
	encoded, _, err := m.signAt(userID, tenantID, now, now.Add(time.Duration(seconds)*time.Second))
	return encoded, err
}

// signUntil 用调用方已取得的同一 now 和原登录绝对到期时间签发。
// 到期时间取 now+5m 与原期限的较早值；不足完整 1 秒时拒绝。
func (m *MCPTokenManager) signUntil(userID, tenantID string, now, limit time.Time) (string, time.Time, error) {
	if !m.ready() {
		return "", time.Time{}, ErrTokenManager
	}
	if !validTokenID(userID) || !validTokenID(tenantID) {
		return "", time.Time{}, ErrInvalidTokenIdentity
	}
	if now.IsZero() || limit.IsZero() {
		return "", time.Time{}, ErrMCPTokenLifetime
	}
	expires := now.Add(MCPTokenLifetime)
	if limit.Before(expires) {
		expires = limit
	}
	return m.signAt(userID, tenantID, now, expires)
}

// signAt 是 MCP Claims 构造和签名的唯一位置；只接受已经过校验的时间。
func (m *MCPTokenManager) signAt(userID, tenantID string, now, expires time.Time) (string, time.Time, error) {
	issued := now.Unix()
	expiresUnix := expires.Unix()
	if issued < 0 || issued > maxTokenUnix || expiresUnix <= issued || expiresUnix > maxTokenUnix ||
		expiresUnix-issued > int64(MCPTokenLifetime/time.Second) {
		return "", time.Time{}, ErrMCPTokenLifetime
	}
	claims := mcpTokenClaims{
		Issuer: m.issuer, Audience: jwt.ClaimStrings{m.audience},
		Subject: userID, TenantID: tenantID,
		IssuedAt: &issued, NotBefore: &issued, ExpiresAt: &expiresUnix,
	}
	encoded, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.key)
	if err != nil || len(encoded) > MaxTokenBytes {
		return "", time.Time{}, ErrTokenSigning
	}
	return encoded, time.Unix(expiresUnix, 0).UTC(), nil
}

// Verify 只接受独立 MCP Issuer/Audience/密钥签发的 Token；失败返回零值。
func (m *MCPTokenManager) Verify(encoded string) (TokenIdentity, error) {
	if !m.ready() {
		return TokenIdentity{}, ErrTokenManager
	}
	if len(encoded) == 0 || len(encoded) > MaxTokenBytes {
		return TokenIdentity{}, ErrInvalidToken
	}
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return TokenIdentity{}, ErrInvalidToken
		}
	}
	now := m.now()
	var claims mcpTokenClaims
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(m.issuer), jwt.WithAudience(m.audience),
		jwt.WithExpirationRequired(), jwt.WithNotBeforeRequired(), jwt.WithIssuedAt(),
		jwt.WithStrictDecoding(), jwt.WithTimeFunc(func() time.Time { return now }),
	)
	token, err := parser.ParseWithClaims(encoded, &claims, func(token *jwt.Token) (any, error) {
		if token.Method != jwt.SigningMethodHS256 {
			return nil, ErrInvalidToken
		}
		return m.key, nil
	})
	if err != nil || !token.Valid {
		return TokenIdentity{}, ErrInvalidToken
	}
	// Claims 已通过签名、时间和范围校验；只复制已验证的 exp，供入口收紧期限。
	return TokenIdentity{
		UserID: claims.Subject, TenantID: claims.TenantID,
		ExpiresAt: time.Unix(*claims.ExpiresAt, 0).UTC(),
	}, nil
}

func (m *MCPTokenManager) ready() bool {
	return m != nil && len(m.key) == 32 && m.now != nil && m.issuer != "" && m.audience != ""
}

// mcpTokenClaims 与 API Claims 分离，避免 MCP 的 5 分钟上限被 API 的 1 小时校验复用。
type mcpTokenClaims struct {
	Issuer    string           `json:"iss"`
	Audience  jwt.ClaimStrings `json:"aud"`
	Subject   string           `json:"sub"`
	TenantID  string           `json:"tenant_id"`
	IssuedAt  *int64           `json:"iat"`
	NotBefore *int64           `json:"nbf"`
	ExpiresAt *int64           `json:"exp"`
}

func (mcpTokenClaims) String() string   { return "auth.mcpTokenClaims{redacted}" }
func (mcpTokenClaims) GoString() string { return "auth.mcpTokenClaims{redacted}" }

func (c mcpTokenClaims) Validate() error {
	if !validTokenID(c.Subject) || !validTokenID(c.TenantID) ||
		c.IssuedAt == nil || c.NotBefore == nil || c.ExpiresAt == nil {
		return ErrInvalidToken
	}
	iat, nbf, exp := *c.IssuedAt, *c.NotBefore, *c.ExpiresAt
	if iat < 0 || iat > maxTokenUnix || nbf != iat ||
		exp < 0 || exp > maxTokenUnix || exp <= iat ||
		exp-iat > int64(MCPTokenLifetime/time.Second) {
		return ErrInvalidToken
	}
	return nil
}

func (c mcpTokenClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	return tokenDate(c.ExpiresAt)
}
func (c mcpTokenClaims) GetIssuedAt() (*jwt.NumericDate, error)  { return tokenDate(c.IssuedAt) }
func (c mcpTokenClaims) GetNotBefore() (*jwt.NumericDate, error) { return tokenDate(c.NotBefore) }
func (c mcpTokenClaims) GetIssuer() (string, error)              { return c.Issuer, nil }
func (c mcpTokenClaims) GetSubject() (string, error)             { return c.Subject, nil }
func (c mcpTokenClaims) GetAudience() (jwt.ClaimStrings, error)  { return c.Audience, nil }
