package config

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestLoadJWTSources(t *testing.T) {
	dir := useTempWorkdir(t)
	for _, key := range []string{envJWTSecret, envJWTIssuer, envJWTAudience} {
		unsetEnv(t, key)
	}
	if _, err := LoadJWT(); err == nil {
		t.Fatal("缺少密钥不能启动")
	}
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	writeDotenv(t, dir, "AUTH_JWT_SECRET="+secret+"\n")
	cfg, err := LoadJWT()
	if err != nil || cfg.Secret != secret || cfg.Issuer != defaultJWTIssuer || cfg.Audience != defaultJWTAudience {
		t.Fatal("文件配置或默认声明错误")
	}
	t.Setenv(envJWTIssuer, " custom ")
	t.Setenv(envJWTAudience, " another ")
	cfg, err = LoadJWT()
	if err != nil || cfg.Issuer != "custom" || cfg.Audience != "another" {
		t.Fatal("进程配置未覆盖")
	}
	t.Setenv(envJWTSecret, "")
	cfg, err = LoadJWT()
	if err == nil || cfg.Secret != "" {
		t.Fatal("进程空密钥不应回退文件")
	}
	t.Setenv(envJWTSecret, "invalid-private-secret")
	if _, err := LoadJWT(); err == nil || strings.Contains(err.Error(), "invalid-private-secret") {
		t.Fatal("非法密钥处理错误")
	}
}
