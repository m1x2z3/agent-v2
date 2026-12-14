package auth

import (
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

const (
	TokenLifetime = time.Hour
	MaxTokenBytes = 4 * 1024
	// 限制时间在常见日历范围，后续时间差运算不会因恶意整数溢出。
	maxTokenUnix = 253402300799
)

var (
	ErrInvalidToken         = errors.New("auth: invalid token")
	ErrInvalidTokenIdentity = errors.New("auth: invalid token identity")
	ErrTokenManager         = errors.New("auth: token manager is not initialized")
	ErrTokenSigning         = errors.New("auth: token signing failed")
)

// TokenIdentity 仅说明签名身份和凭证到期时间，不包含当前角色，
// 也不表示账号或成员关系仍有效。ExpiresAt 只在完整验签成功后填充。
type TokenIdentity struct {
	UserID    string    `json:"-"`
	TenantID  string    `json:"-"`
	ExpiresAt time.Time `json:"-"`
}

func (TokenIdentity) String() string   { return "auth.TokenIdentity{redacted}" }
func (TokenIdentity) GoString() string { return "auth.TokenIdentity{redacted}" }

// TokenManager 构造后不修改配置或密钥；每次验证使用独立 Claims 和解析器。
// 生产时钟可并发调用；测试注入时钟也必须满足这一约束。
type TokenManager struct {
	key      []byte
	issuer   string
	audience string
	now      func() time.Time
}

func (TokenManager) String() string   { return "auth.TokenManager{redacted}" }
func (TokenManager) GoString() string { return "auth.TokenManager{redacted}" }

func NewTokenManager(cfg JWTConfig) (*TokenManager, error) {
	return newTokenManager(cfg, time.Now)
}

func newTokenManager(cfg JWTConfig, now func() time.Time) (*TokenManager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		return nil, ErrTokenManager
	}
	// 解码分配独立密钥，不保留原始 Base64 字符串，也不开放密钥切片供外部修改。
	key, err := base64.StdEncoding.Strict().DecodeString(cfg.Secret)
	if err != nil {
		return nil, ErrTokenManager
	}
	return &TokenManager{key: key, issuer: cfg.Issuer, audience: cfg.Audience, now: now}, nil
}

// Sign 只签发可信调用方已确认的用户/团队身份，不承担认证或成员授权。
func (m *TokenManager) Sign(userID, tenantID string) (string, error) {
	if !m.ready() {
		return "", ErrTokenManager
	}
	// 长度预检避免明显无法装入 4 KiB Token 的身份导致额外分配。
	if !validTokenID(userID) || !validTokenID(tenantID) {
		return "", ErrInvalidTokenIdentity
	}
	issued := m.now().Unix()
	if issued < 0 || issued > maxTokenUnix-int64(TokenLifetime/time.Second) {
		return "", ErrTokenSigning
	}
	expires := issued + int64(TokenLifetime/time.Second)
	claims := tokenClaims{
		Issuer: m.issuer, Audience: jwt.ClaimStrings{m.audience},
		Subject: userID, TenantID: tenantID,
		IssuedAt: &issued, NotBefore: &issued, ExpiresAt: &expires,
	}
	// 只使用库的 HS256，不根据输入或配置选择算法；不把角色写入 Token。
	encoded, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.key)
	if err != nil || len(encoded) > MaxTokenBytes {
		return "", ErrTokenSigning
	}
	return encoded, nil
}

// Verify 完成凭证验证后只返回身份；任何失败均返回零值，不泄露原始解析错误。
func (m *TokenManager) Verify(encoded string) (TokenIdentity, error) {
	if !m.ready() {
		return TokenIdentity{}, ErrTokenManager
	}
	if len(encoded) == 0 || len(encoded) > MaxTokenBytes {
		return TokenIdentity{}, ErrInvalidToken
	}
	// 紧凑 JWT 只允许无填充 Base64url 及分隔点；拒绝空白和标准 Base64 字符，
	// 不让库对换行等宽松解码产生多种等价凭证表示。
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return TokenIdentity{}, ErrInvalidToken
		}
	}
	now := m.now()
	var claims tokenClaims
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(m.issuer), jwt.WithAudience(m.audience),
		jwt.WithExpirationRequired(), jwt.WithNotBeforeRequired(), jwt.WithIssuedAt(),
		jwt.WithStrictDecoding(), jwt.WithTimeFunc(func() time.Time { return now }),
	)
	token, err := parser.ParseWithClaims(encoded, &claims, func(token *jwt.Token) (any, error) {
		// 算法白名单之外再检查具体实现，禁止用其他算法解释同一份 HMAC 密钥。
		if token.Method != jwt.SigningMethodHS256 {
			return nil, ErrInvalidToken
		}
		return m.key, nil
	})
	if err != nil || !token.Valid {
		return TokenIdentity{}, ErrInvalidToken
	}
	// Claims 已通过签名、时间和范围校验；这里只复制已验证的 exp，不再重新解析原始 Token。
	return TokenIdentity{
		UserID: claims.Subject, TenantID: claims.TenantID,
		ExpiresAt: time.Unix(*claims.ExpiresAt, 0).UTC(),
	}, nil
}

func (m *TokenManager) ready() bool {
	return m != nil && len(m.key) == 32 && m.now != nil && m.issuer != "" && m.audience != ""
}

func validTokenID(value string) bool {
	// 不修剪身份，保持与 Store 的精确匹配语义一致。
	return len(value) <= MaxTokenBytes && strings.TrimSpace(value) != "" &&
		utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// tokenClaims 使用整数秒指针区分缺失与零值，JSON 解码直接拒绝浮点/字符串时间。
// JSON 标签用于 JWT 库签名，不能将 Claims 对象当日志或业务响应输出。
type tokenClaims struct {
	Issuer    string           `json:"iss"`
	Audience  jwt.ClaimStrings `json:"aud"`
	Subject   string           `json:"sub"`
	TenantID  string           `json:"tenant_id"`
	IssuedAt  *int64           `json:"iat"`
	NotBefore *int64           `json:"nbf"`
	ExpiresAt *int64           `json:"exp"`
}

func (tokenClaims) String() string   { return "auth.tokenClaims{redacted}" }
func (tokenClaims) GoString() string { return "auth.tokenClaims{redacted}" }

// Validate 补充库默认检查之外的必需 iat、身份字段和时间关系。
// 库会在验签之后调用它，同时检查 issuer/audience 和当前时刻的有效性。
func (c tokenClaims) Validate() error {
	if !validTokenID(c.Subject) || !validTokenID(c.TenantID) ||
		c.IssuedAt == nil || c.NotBefore == nil || c.ExpiresAt == nil {
		return ErrInvalidToken
	}
	iat, nbf, exp := *c.IssuedAt, *c.NotBefore, *c.ExpiresAt
	if iat < 0 || iat > maxTokenUnix || nbf != iat ||
		exp < 0 || exp > maxTokenUnix || exp <= iat || exp-iat > int64(TokenLifetime/time.Second) {
		return ErrInvalidToken
	}
	return nil
}

// 下列适配方法将整数秒交给成熟库处理过期、生效时间和注册字段校验，不自写验签。
func (c tokenClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	return tokenDate(c.ExpiresAt)
}
func (c tokenClaims) GetIssuedAt() (*jwt.NumericDate, error)  { return tokenDate(c.IssuedAt) }
func (c tokenClaims) GetNotBefore() (*jwt.NumericDate, error) { return tokenDate(c.NotBefore) }
func (c tokenClaims) GetIssuer() (string, error)              { return c.Issuer, nil }
func (c tokenClaims) GetSubject() (string, error)             { return c.Subject, nil }
func (c tokenClaims) GetAudience() (jwt.ClaimStrings, error)  { return c.Audience, nil }

func tokenDate(seconds *int64) (*jwt.NumericDate, error) {
	if seconds == nil {
		return nil, nil
	}
	if *seconds < 0 || *seconds > maxTokenUnix {
		return nil, ErrInvalidToken
	}
	return &jwt.NumericDate{Time: time.Unix(*seconds, 0)}, nil
}
