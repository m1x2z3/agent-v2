package config

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

func clearMCPEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{envMCPAddr, envMCPJWTSecret, envMCPJWTIssuer, envMCPJWTAudience, envJWTSecret, envJWTIssuer, envJWTAudience} {
		unsetEnv(t, key)
	}
}

func validMCPSecret() string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32)))
}

func TestLoadMCPDefaultsAndOverrides(t *testing.T) {
	useTempWorkdir(t)
	clearMCPEnv(t)
	t.Setenv(envMCPJWTSecret, validMCPSecret())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != defaultMCPAddr || cfg.JWT.Issuer != defaultMCPJWTIssuer || cfg.JWT.Audience != defaultMCPJWTAudience {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg.JWT.Secret != validMCPSecret() {
		t.Fatal("secret mismatch")
	}

	t.Setenv(envMCPAddr, "127.0.0.1:19081")
	t.Setenv(envMCPJWTIssuer, "custom-mcp")
	t.Setenv(envMCPJWTAudience, "custom-audience")
	cfg, err = LoadMCP()
	if err != nil || cfg.Addr != "127.0.0.1:19081" || cfg.JWT.Issuer != "custom-mcp" || cfg.JWT.Audience != "custom-audience" {
		t.Fatalf("overrides = %+v, %v", cfg, err)
	}
}

func TestLoadMCPRejectsInvalidConfig(t *testing.T) {
	useTempWorkdir(t)
	clearMCPEnv(t)
	if _, err := LoadMCP(); err == nil {
		t.Fatal("empty MCP secret accepted")
	}
	t.Setenv(envMCPJWTSecret, validMCPSecret())
	for _, addr := range []string{"0.0.0.0:18081", "localhost:18081", "127.0.0.1:abc", "127.0.0.1:70000", "[::1%lo0]:18081", ""} {
		t.Setenv(envMCPAddr, addr)
		if _, err := LoadMCP(); err == nil && addr != "" {
			t.Fatalf("address %q accepted", addr)
		}
	}
}

func TestLoadMCPRejectsAPIConfigReuse(t *testing.T) {
	useTempWorkdir(t)
	clearMCPEnv(t)
	secret := validMCPSecret()
	t.Setenv(envMCPJWTSecret, secret)
	t.Setenv(envJWTSecret, secret)
	if _, err := LoadMCP(); err == nil {
		t.Fatal("same MCP/API secret accepted")
	}
	t.Setenv(envJWTSecret, "")
	t.Setenv(envMCPJWTIssuer, "same-issuer")
	t.Setenv(envJWTIssuer, "same-issuer")
	if _, err := LoadMCP(); err == nil {
		t.Fatal("same MCP/API issuer accepted")
	}
	t.Setenv(envJWTIssuer, "")
	t.Setenv(envMCPJWTAudience, "same-audience")
	t.Setenv(envJWTAudience, "same-audience")
	if _, err := LoadMCP(); err == nil {
		t.Fatal("same MCP/API audience accepted")
	}
}

func TestLoadMCPDotenvAndEnvPrecedence(t *testing.T) {
	dir := useTempWorkdir(t)
	clearMCPEnv(t)
	secret := validMCPSecret()
	writeDotenv(t, dir, "MCP_ADDR=127.0.0.1:19082\nMCP_JWT_SECRET="+secret+"\nMCP_JWT_ISSUER=dotenv-issuer\nMCP_JWT_AUDIENCE=dotenv-audience\n")
	cfg, err := LoadMCP()
	if err != nil || cfg.Addr != "127.0.0.1:19082" || cfg.JWT.Issuer != "dotenv-issuer" {
		t.Fatalf("dotenv config = %+v, %v", cfg, err)
	}
	// 进程环境覆盖 .env；显式空值仍回退默认值。
	t.Setenv(envMCPAddr, "127.0.0.1:19083")
	t.Setenv(envMCPJWTIssuer, "")
	cfg, err = LoadMCP()
	if err != nil || cfg.Addr != "127.0.0.1:19083" || cfg.JWT.Issuer != defaultMCPJWTIssuer {
		t.Fatalf("env precedence = %+v, %v", cfg, err)
	}
}

func TestMCPConfigDoesNotExposeSecret(t *testing.T) {
	useTempWorkdir(t)
	clearMCPEnv(t)
	t.Setenv(envMCPJWTSecret, validMCPSecret())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{cfg.String(), cfg.GoString()} {
		if strings.Contains(text, cfg.JWT.Secret) {
			t.Fatal("config formatting exposed secret")
		}
	}
	// 未设置 MCP 配置时通用 Load 不应因 MCP 密钥缺失而失败。
	for _, key := range []string{envMCPJWTSecret, envMCPJWTIssuer, envMCPJWTAudience, envMCPAddr} {
		_ = os.Unsetenv(key)
	}
	if _, err := Load(); err != nil {
		t.Fatalf("Load depends on MCP config: %v", err)
	}
}
