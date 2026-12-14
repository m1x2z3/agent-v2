package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testJWTConfig() JWTConfig {
	return JWTConfig{Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), Issuer: "test-issuer", Audience: "test-audience"}
}

func TestTokenClaimsAndTime(t *testing.T) {
	now := time.Unix(1800000000, 0)
	m, err := newTokenManager(testJWTConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.Sign("user-a", "team-a")
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Verify(token)
	if err != nil || got.UserID != "user-a" || got.TenantID != "team-a" ||
		!got.ExpiresAt.Equal(time.Unix(now.Unix()+3600, 0).UTC()) {
		t.Fatal("签发后验签失败")
	}
	// 用真实签名构造各种不合法 Claims，确保拒绝来自语义校验而非签名错误。
	base := jwt.MapClaims{"iss": m.issuer, "aud": m.audience, "sub": "user-a", "tenant_id": "team-a", "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Unix() + 3600}
	for _, field := range []string{"iss", "aud", "sub", "tenant_id", "iat", "nbf", "exp"} {
		t.Run("missing-"+field, func(t *testing.T) {
			claims := jwt.MapClaims{}
			for k, v := range base {
				if k != field {
					claims[k] = v
				}
			}
			assertInvalidClaims(t, m, claims, jwt.SigningMethodHS256)
		})
	}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"issuer", "iss", "other"}, {"audience", "aud", "other"}, {"blank", "sub", " "}, {"nul", "tenant_id", "a\x00"},
		{"float", "iat", 1800000000.5}, {"string", "exp", "1800003600"}, {"null", "nbf", nil},
		{"long", "exp", now.Unix() + 3601}, {"zero", "exp", now.Unix()}, {"future", "iat", now.Unix() + 1},
		{"nbf", "nbf", now.Unix() - 1}, {"overflow", "exp", int64(9223372036854775807)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{}
			for k, v := range base {
				claims[k] = v
			}
			claims[tc.field] = tc.value
			assertInvalidClaims(t, m, claims, jwt.SigningMethodHS256)
		})
	}
	assertInvalidClaims(t, m, base, jwt.SigningMethodHS384)
	now = now.Add(3599 * time.Second)
	if _, err := m.Verify(token); err != nil {
		t.Fatal("到期前被拒绝")
	}
	now = now.Add(time.Second)
	if _, err := m.Verify(token); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("到期边界未拒绝")
	}
}

func assertInvalidClaims(t *testing.T, m *TokenManager, claims jwt.MapClaims, method jwt.SigningMethod) {
	t.Helper()
	token, err := jwt.NewWithClaims(method, claims).SignedString(m.key)
	if err != nil {
		t.Fatal(err)
	}
	if identity, err := m.Verify(token); !errors.Is(err, ErrInvalidToken) || identity != (TokenIdentity{}) {
		t.Fatal("无效凭证产生身份")
	}
}

func TestTokenRestartEncodingAndRedaction(t *testing.T) {
	cfg := testJWTConfig()
	m, err := NewTokenManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.Sign("user-a", "team-a")
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := NewTokenManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Verify(token); err != nil {
		t.Fatal("同密钥不能验证旧凭证")
	}
	cfg.Secret = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("z", 32)))
	rotated, err := NewTokenManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.Verify(token); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("换密钥后旧凭证仍有效")
	}
	for _, input := range []string{"", token + " ", token + "\n", "Bearer " + token, strings.Repeat("a", MaxTokenBytes+1), "a.b.c", token + "="} {
		if _, err := m.Verify(input); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("非法编码被接受")
		}
	}
	for _, id := range []string{"", " ", "a\x00", "a\xff", strings.Repeat("x", MaxTokenBytes+1)} {
		if _, err := m.Sign(id, "a"); !errors.Is(err, ErrInvalidTokenIdentity) {
			t.Fatal("非法身份被签发")
		}
	}
	var empty *TokenManager
	if _, err := empty.Sign("a", "b"); !errors.Is(err, ErrTokenManager) {
		t.Fatal(err)
	}
	if _, err := empty.Verify(token); !errors.Is(err, ErrTokenManager) {
		t.Fatal(err)
	}
	for _, value := range []any{m, cfg, TokenIdentity{UserID: "private-user", TenantID: "private-team"}, LoginInput{Username: "private-user", Password: testPassword}, LoginResult{AccessToken: token}, CurrentIdentity{UserID: "private-user"}} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("%v %+v %#v %s", value, value, value, data)
		for _, secret := range []string{token, cfg.Secret, testPassword, "private-user", "private-team"} {
			if strings.Contains(text, secret) {
				t.Fatal("整体输出泄露敏感字段")
			}
		}
	}
}

func TestJWTConfigAndConcurrentTokens(t *testing.T) {
	for _, secret := range []string{"", strings.Repeat("x", 32), base64.StdEncoding.EncodeToString(make([]byte, 31)), base64.RawStdEncoding.EncodeToString(make([]byte, 32)), strings.Repeat("!", 44)} {
		cfg := testJWTConfig()
		cfg.Secret = secret
		if cfg.Validate() == nil {
			t.Fatal("错误密钥格式被接受")
		}
	}
	for _, value := range []string{"", " ", "x\n", "x\x00", "\xff"} {
		cfg := testJWTConfig()
		cfg.Issuer = value
		if cfg.Validate() == nil {
			t.Fatal("错误 issuer 被接受")
		}
		cfg = testJWTConfig()
		cfg.Audience = value
		if cfg.Validate() == nil {
			t.Fatal("错误 audience 被接受")
		}
	}
	m, err := NewTokenManager(testJWTConfig())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			token, err := m.Sign("user", "team")
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := m.Verify(token); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestTokenConstructionAndSigningLimits(t *testing.T) {
	if _, err := newTokenManager(testJWTConfig(), nil); !errors.Is(err, ErrTokenManager) {
		t.Fatal("空时钟被接受")
	}
	if _, err := NewTokenManager(JWTConfig{}); err == nil {
		t.Fatal("非法配置被接受")
	}
	for _, at := range []int64{-1, maxTokenUnix} {
		m, err := newTokenManager(testJWTConfig(), func() time.Time { return time.Unix(at, 0) })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Sign("user", "team"); !errors.Is(err, ErrTokenSigning) {
			t.Fatal("不可签发时间被接受")
		}
	}
	m, err := NewTokenManager(testJWTConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Sign(strings.Repeat("a", MaxTokenBytes), "team"); !errors.Is(err, ErrTokenSigning) {
		t.Fatal("超长编码未拒绝")
	}
	claims := jwt.MapClaims{"sub": "user", "tenant_id": "team"}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(unsigned); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("none 算法被接受")
	}
}
