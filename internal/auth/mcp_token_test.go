package auth

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testMCPJWTConfig() MCPJWTConfig {
	return MCPJWTConfig{
		Secret:   base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32))),
		Issuer:   "test-mcp",
		Audience: "test-mcp-audience",
	}
}

func TestMCPTokenLifecycleAndBounds(t *testing.T) {
	now := time.Unix(1800000000, 0)
	clock := func() time.Time { return now }
	m, err := newMCPTokenManager(testMCPJWTConfig(), clock)
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.Sign("user-a", "team-a", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Verify(token)
	if err != nil || got.UserID != "user-a" || got.TenantID != "team-a" ||
		!got.ExpiresAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("verify = %+v, %v", got, err)
	}
	// 5 分钟边界允许；超过上限、短于 1 秒拒绝。
	if _, err := m.Sign("user-a", "team-a", 5*time.Minute+time.Nanosecond); !errors.Is(err, ErrMCPTokenLifetime) {
		t.Fatalf("over max lifetime: %v", err)
	}
	if _, err := m.Sign("user-a", "team-a", 500*time.Millisecond); !errors.Is(err, ErrMCPTokenLifetime) {
		t.Fatalf("sub-second lifetime: %v", err)
	}
	if _, err := m.Sign(" ", "team-a", time.Minute); !errors.Is(err, ErrInvalidTokenIdentity) {
		t.Fatalf("invalid identity: %v", err)
	}

	// 过期后不能通过；时间由注入时钟推进，不依赖真实等待。
	now = now.Add(5*time.Minute + time.Second)
	if _, err := m.Verify(token); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expired token: %v", err)
	}
}

func TestMCPTokenClaimsAreStrict(t *testing.T) {
	now := time.Unix(1800000000, 0)
	m, err := newMCPTokenManager(testMCPJWTConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	key, _ := base64.StdEncoding.DecodeString(testMCPJWTConfig().Secret)
	base := jwt.MapClaims{
		"iss": m.issuer, "aud": m.audience, "sub": "user-a", "tenant_id": "team-a",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Unix() + 300,
	}
	for _, tc := range []struct {
		name  string
		key   string
		value any
	}{
		{"issuer", "iss", "other"},
		{"audience", "aud", "other"},
		{"subject", "sub", " "},
		{"tenant", "tenant_id", "a\x00"},
		{"missing-iat", "iat", nil},
		{"missing-nbf", "nbf", nil},
		{"missing-exp", "exp", nil},
		{"nbf-diff", "nbf", now.Unix() - 1},
		{"exp-too-long", "exp", now.Unix() + 301},
		{"exp-not-after", "exp", now.Unix()},
		{"float", "iat", float64(now.Unix()) + 0.5},
		{"string", "exp", "1800000300"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{}
			for k, v := range base {
				claims[k] = v
			}
			if tc.value == nil {
				delete(claims, tc.key)
			} else {
				claims[tc.key] = tc.value
			}
			raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Verify(raw); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("Verify() error = %v, want invalid token", err)
			}
		})
	}
}

func TestMCPAndAPITokensAreNotInterchangeable(t *testing.T) {
	now := time.Unix(1800000000, 0)
	clock := func() time.Time { return now }
	api, err := newTokenManager(testJWTConfig(), clock)
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := newMCPTokenManager(testMCPJWTConfig(), clock)
	if err != nil {
		t.Fatal(err)
	}
	apiToken, err := api.Sign("user-a", "team-a")
	if err != nil {
		t.Fatal(err)
	}
	mcpToken, err := mcp.Sign("user-a", "team-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mcp.Verify(apiToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("MCP accepted API token: %v", err)
	}
	if _, err := api.Verify(mcpToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("API accepted MCP token: %v", err)
	}
}

func TestMCPTokenManagerConfigAndReadiness(t *testing.T) {
	cfg := testMCPJWTConfig()
	cfg.Secret = "invalid"
	if _, err := NewMCPTokenManager(cfg); err == nil {
		t.Fatal("invalid secret accepted")
	}
	m, err := newMCPTokenManager(testMCPJWTConfig(), func() time.Time { return time.Unix(1800000000, 0) })
	if err != nil {
		t.Fatal(err)
	}
	m.key = nil
	if _, err := m.Sign("user", "team", time.Minute); !errors.Is(err, ErrTokenManager) {
		t.Fatalf("unready sign: %v", err)
	}
	if _, err := m.Verify("token"); !errors.Is(err, ErrTokenManager) {
		t.Fatalf("unready verify: %v", err)
	}
}
