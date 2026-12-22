package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/embedding"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
)

// 说明：Load 按进程当前工作目录查找 .env，并读取进程环境变量，
// 因此本文件所有用例都串行执行（不使用 t.Parallel），且都在临时目录中运行。

// useTempWorkdir 把工作目录切到空的临时目录，保证测试既不读取仓库里真实的 .env，
// 也不会改写开发者本地配置。
func useTempWorkdir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir %s: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Errorf("restore workdir %s: %v", previous, err)
		}
	})
	return dir
}

// unsetEnv 让配置项处于“未设置”状态，并在用例结束后还原开发者原有的环境变量。
func unsetEnv(t *testing.T, key string) {
	t.Helper()

	previous, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv %s: %v", key, err)
	}
	t.Cleanup(func() {
		if existed {
			if err := os.Setenv(key, previous); err != nil {
				t.Errorf("restore env %s: %v", key, err)
			}
			return
		}
		if err := os.Unsetenv(key); err != nil {
			t.Errorf("unset env %s: %v", key, err)
		}
	})
}

// clearConfigEnv 清空本阶段的全部配置项，让用例从确定的初始状态开始。
func clearConfigEnv(t *testing.T) {
	t.Helper()

	for _, key := range []string{
		envHTTPAddr, envHTTPReadHeaderTimeout, envHTTPShutdownTimeout, envAgentRequestTimeout,
		envDatabaseURL, envDatabaseTimeout, envDatabaseMaxConns,
		envLLMBaseURL, envLLMAPIKey, envLLMModel, envLLMTimeout,
		envEmbeddingBaseURL, envEmbeddingModel, envEmbeddingDigest,
		envEmbeddingDimensions, envEmbeddingTimeout, envDocumentImportTimeout, envDocumentSearchTimeout,
		envDocumentModelAccessAllowlist, envIssueModelAccessAllowlist,
		envErrorLogSearchTimeout, envErrorLogModelAccess,
		envRedisAddr, envRedisPassword, envRedisDB, envRedisStream, envRedisTimeout,
		envAsyncWorkerGroup, envAsyncWorkerName, envAsyncWorkerBlock, envAsyncWorkerBatch,
		envAsyncRecoveryIdleThreshold, envAsyncRecoveryPendingLimit,
		envAsyncTaskBudget, envAsyncProfileVersion,
	} {
		unsetEnv(t, key)
	}
}

// writeDotenv 在临时工作目录写入 .env。
func writeDotenv(t *testing.T, dir, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, dotenvFile), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", dotenvFile, err)
	}
}

// defaultConfig 返回与代码默认值一致的期望配置。
func defaultConfig() Config {
	return Config{
		HTTPAddr:              "127.0.0.1:18080",
		ReadHeaderTimeout:     5 * time.Second,
		ShutdownTimeout:       10 * time.Second,
		AgentRequestTimeout:   15 * time.Minute,
		DocumentImportTimeout: 5 * time.Minute,
		DocumentSearchTimeout: 90 * time.Second,
		GitReadTimeout:        5 * time.Second,
		ErrorLogSearchTimeout: 5 * time.Second,
		Database: store.Config{
			DSN:      defaultDatabaseURL,
			Timeout:  10 * time.Second,
			MaxConns: 10,
		},
		LLM: llm.Config{
			BaseURL: "https://api.deepseek.com/v1",
			APIKey:  "",
			Model:   "deepseek-chat",
			Timeout: 30 * time.Second,
		},
		Embedding: embedding.Config{
			BaseURL:    "http://127.0.0.1:11434",
			Model:      "bge-m3:latest",
			Digest:     "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab",
			Dimensions: 1024,
			Timeout:    60 * time.Second,
		},
		Redis: RedisConfig{
			Addr:                  defaultRedisAddr,
			DB:                    int(defaultRedisDB),
			Stream:                defaultRedisStream,
			Timeout:               defaultRedisTimeout,
			WorkerGroup:           defaultAsyncWorkerGroup,
			WorkerBlock:           defaultAsyncWorkerBlock,
			WorkerBatch:           defaultAsyncWorkerBatch,
			RecoveryIdleThreshold: defaultAsyncRecoveryIdleThreshold,
			RecoveryPendingLimit:  defaultAsyncRecoveryPendingLimit,
		},
	}
}

func TestLoadUsesDefaults(t *testing.T) {
	useTempWorkdir(t)
	clearConfigEnv(t)

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	if want := defaultConfig(); got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestRedisConfigBoundariesAndRedaction(t *testing.T) {
	valid := map[string]string{
		envRedisAddr: "127.0.0.1:6380", envRedisPassword: "private-password",
		envRedisDB: "15", envRedisStream: "agent-v2:test", envRedisTimeout: "2s",
	}
	got, err := loadRedisConfig(valid)
	if err != nil || got.Addr != "127.0.0.1:6380" || got.DB != 15 ||
		got.Stream != "agent-v2:test" || got.Timeout != 2*time.Second ||
		got.Password != "private-password" {
		t.Fatalf("loadRedisConfig() = %+v, %v", got, err)
	}
	formatted := fmt.Sprintf("%v %+v %#v", got, got, got)
	if strings.Contains(formatted, "private-password") {
		t.Fatalf("RedisConfig formatting leaked password: %s", formatted)
	}

	for name, values := range map[string]map[string]string{
		"missing port": {envRedisAddr: "127.0.0.1"},
		"URL":          {envRedisAddr: "redis://127.0.0.1:6379"},
		"bad DB":       {envRedisDB: "16"},
		"bad stream":   {envRedisStream: "agent-v2\nstream"},
		"bad timeout":  {envRedisTimeout: "0s"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadRedisConfig(values); err == nil {
				t.Fatal("loadRedisConfig() error = nil, want validation error")
			}
		})
	}
}

func TestRecoveryConfigBoundaries(t *testing.T) {
	got, err := loadRedisConfig(map[string]string{
		envAsyncRecoveryIdleThreshold: "2m",
		envAsyncRecoveryPendingLimit:  "25",
	})
	if err != nil || got.RecoveryIdleThreshold != 2*time.Minute || got.RecoveryPendingLimit != 25 {
		t.Fatalf("loadRedisConfig() recovery values = %+v, %v", got, err)
	}

	for _, tc := range []struct {
		name   string
		values map[string]string
	}{
		{name: "idle zero", values: map[string]string{envAsyncRecoveryIdleThreshold: "0s"}},
		{name: "idle negative", values: map[string]string{envAsyncRecoveryIdleThreshold: "-1s"}},
		{name: "limit zero", values: map[string]string{envAsyncRecoveryPendingLimit: "0"}},
		{name: "limit too large", values: map[string]string{envAsyncRecoveryPendingLimit: "1001"}},
		{name: "limit invalid", values: map[string]string{envAsyncRecoveryPendingLimit: "private-value"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadRedisConfig(tc.values); err == nil {
				t.Fatal("recovery configuration accepted an invalid value")
			}
		})
	}
}

func TestAsyncProfileHashIsStableAndModeBound(t *testing.T) {
	// 先用同一 provider 重复计算，确认 API 与 Worker 共享的摘要是稳定值。
	provider, err := NewAsyncProfileProvider(AsyncProfileVersion, "deepseek-chat")
	if err != nil {
		t.Fatalf("NewAsyncProfileProvider() error = %v", err)
	}

	hashes := make(map[store.RunMode]string)
	for _, mode := range []store.RunMode{store.RunModeAuto, store.RunModeDocuments, store.RunModeCreateIssue} {
		first, err := provider.ProfileHash(mode)
		if err != nil {
			t.Fatalf("ProfileHash(%q) error = %v", mode, err)
		}
		second, err := provider.ProfileHash(mode)
		if err != nil || first != second || len(first) != 64 {
			t.Fatalf("ProfileHash(%q) = %q/%q, %v; want stable 64-char hash", mode, first, second, err)
		}
		hashes[mode] = first
	}
	if hashes[store.RunModeAuto] == hashes[store.RunModeDocuments] ||
		hashes[store.RunModeAuto] == hashes[store.RunModeCreateIssue] ||
		hashes[store.RunModeDocuments] == hashes[store.RunModeCreateIssue] {
		t.Fatal("different run modes must have different profile hashes")
	}

	// 模型变化必须改变摘要，防止 Worker 使用不同模型执行历史任务。
	otherModel, err := NewAsyncProfileProvider(AsyncProfileVersion, "another-model")
	if err != nil {
		t.Fatalf("NewAsyncProfileProvider(other model) error = %v", err)
	}
	otherHash, err := otherModel.ProfileHash(store.RunModeAuto)
	if err != nil || otherHash == hashes[store.RunModeAuto] {
		t.Fatalf("different models produced the same profile hash: %q/%q", otherHash, hashes[store.RunModeAuto])
	}
}

func TestAsyncProfileAndConfigRejectInvalidValuesWithoutLeakingSecrets(t *testing.T) {
	// 非法版本和空模型在 provider 构造阶段拒绝，错误不能回显敏感配置原值。
	for _, version := range []string{"", " async-run-profile-v2 ", "private-profile-version"} {
		if _, err := NewAsyncProfileProvider(version, "deepseek-chat"); err == nil {
			t.Fatalf("version %q was accepted", version)
		}
	}
	if _, err := NewAsyncProfileProvider(AsyncProfileVersion, ""); err == nil {
		t.Fatal("empty model was accepted")
	}

	if _, err := loadAsyncConfig(map[string]string{envAsyncProfileVersion: "private-value"}); err == nil ||
		strings.Contains(err.Error(), "private-value") {
		t.Fatalf("invalid profile version error = %v, must be stable and redacted", err)
	}

	// 配置结构的格式化仍必须隐藏 Redis 密码，避免调试输出泄露凭据。
	cfg, err := loadRedisConfig(map[string]string{envRedisPassword: "private-password"})
	if err != nil {
		t.Fatalf("loadRedisConfig() error = %v", err)
	}
	formatted := fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg)
	if strings.Contains(formatted, "private-password") {
		t.Fatalf("configuration formatting leaked secret: %s", formatted)
	}
}

func TestHTTPAddrValues(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "IPv4 loopback", raw: "127.0.0.1:8080"},
		{name: "IPv4 loopback range", raw: "127.255.255.254:18080"},
		{name: "IPv6 loopback", raw: "[::1]:8080"},
		{name: "expanded IPv6", raw: "[0:0:0:0:0:0:0:1]:8080"},
		{name: "IPv4 mapped loopback", raw: "[::ffff:127.0.0.1]:8080"},
		{name: "ephemeral port", raw: "127.0.0.1:0"},
		{name: "lowest fixed port", raw: "[::1]:1"},
		{name: "highest port", raw: "127.0.0.1:65535"},
		{name: "trimmed whitespace", raw: " 127.0.0.1:18080 "},
		{name: "missing host", raw: ":8080", wantErr: true},
		{name: "IPv4 wildcard", raw: "0.0.0.0:8080", wantErr: true},
		{name: "IPv6 wildcard", raw: "[::]:8080", wantErr: true},
		{name: "LAN address", raw: "192.168.1.10:8080", wantErr: true},
		{name: "public address", raw: "8.8.8.8:8080", wantErr: true},
		{name: "IPv6 private address", raw: "[fd00::1]:8080", wantErr: true},
		{name: "mapped wildcard", raw: "[::ffff:0.0.0.0]:8080", wantErr: true},
		{name: "mapped LAN address", raw: "[::ffff:192.168.1.10]:8080", wantErr: true},
		{name: "localhost name", raw: "localhost:8080", wantErr: true},
		{name: "other host name", raw: "private-host.example:8080", wantErr: true},
		{name: "missing port", raw: "127.0.0.1", wantErr: true},
		{name: "empty port", raw: "127.0.0.1:", wantErr: true},
		{name: "port overflow", raw: "127.0.0.1:65536", wantErr: true},
		{name: "negative port", raw: "127.0.0.1:-1", wantErr: true},
		{name: "signed port", raw: "127.0.0.1:+80", wantErr: true},
		{name: "service name port", raw: "127.0.0.1:http", wantErr: true},
		{name: "fractional port", raw: "127.0.0.1:80.5", wantErr: true},
		{name: "IPv6 without brackets", raw: "::1:8080", wantErr: true},
		{name: "IPv4 with brackets", raw: "[127.0.0.1]:8080", wantErr: true},
		{name: "IPv6 zone", raw: "[::1%lo0]:8080", wantErr: true},
		{name: "short IPv4", raw: "127.1:8080", wantErr: true},
		{name: "IPv4 leading zero", raw: "127.0.0.01:8080", wantErr: true},
		{name: "invalid IPv4 octet", raw: "127.0.0.256:8080", wantErr: true},
		{name: "inner whitespace", raw: "127.0.0.1: 8080", wantErr: true},
		{name: "URL instead of address", raw: "http://127.0.0.1:8080", wantErr: true},
		{name: "sensitive invalid value", raw: "private-token@127.0.0.1:8080", wantErr: true},
	}
	for _, source := range []string{"environment", "dotenv"} {
		for _, tt := range tests {
			t.Run(source+"/"+tt.name, func(t *testing.T) {
				dir := useTempWorkdir(t)
				clearConfigEnv(t)
				if source == "environment" {
					t.Setenv(envHTTPAddr, tt.raw)
				} else {
					writeDotenv(t, dir, fmt.Sprintf("HTTP_ADDR=%q\n", tt.raw))
				}

				got, err := Load()
				if tt.wantErr {
					if err == nil || !strings.Contains(err.Error(), envHTTPAddr) {
						t.Fatalf("expected HTTP_ADDR validation error, got %v", err)
					}
					if got != (Config{}) {
						t.Fatal("invalid HTTP address returned partial configuration")
					}
					if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), tt.raw) {
						t.Fatal("HTTP address validation error leaked its input")
					}
					return
				}
				if err != nil {
					t.Fatalf("Load() error = %v, want nil", err)
				}
				if want := strings.TrimSpace(tt.raw); got.HTTPAddr != want {
					t.Fatalf("HTTPAddr = %q, want %q", got.HTTPAddr, want)
				}
			})
		}
	}
}

func TestHTTPAddrSourcePrecedence(t *testing.T) {
	for _, tt := range []struct {
		name, dotenv, env, want string
		setEnv, wantErr         bool
	}{
		{name: "empty dotenv", dotenv: " ", want: "127.0.0.1:18080"},
		{name: "valid env overrides unsafe dotenv", dotenv: ":8080", env: "[::1]:18080", setEnv: true, want: "[::1]:18080"},
		{name: "empty env overrides unsafe dotenv", dotenv: ":8080", env: " ", setEnv: true, want: "127.0.0.1:18080"},
		{name: "unsafe env does not fall back", dotenv: "127.0.0.1:8080", env: ":18080", setEnv: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			writeDotenv(t, dir, fmt.Sprintf("HTTP_ADDR=%q\n", tt.dotenv))
			if tt.setEnv {
				t.Setenv(envHTTPAddr, tt.env)
			}
			got, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), envHTTPAddr) {
					t.Fatalf("expected HTTP_ADDR validation error, got %v", err)
				}
				return
			}
			if err != nil || got.HTTPAddr != tt.want {
				t.Fatalf("HTTPAddr = %q, err = %v, want %q", got.HTTPAddr, err, tt.want)
			}
		})
	}
}

func TestEmbeddingConfigSources(t *testing.T) {
	for _, mode := range []string{"dotenv", "environment", "empty environment"} {
		t.Run(mode, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			digest := strings.Repeat("a", 64)
			writeDotenv(t, dir, strings.Join([]string{
				"EMBEDDING_BASE_URL=http://localhost:11435",
				"EMBEDDING_MODEL=dotenv-model",
				"EMBEDDING_MODEL_DIGEST=" + digest,
				"EMBEDDING_DIMENSIONS=768",
				"EMBEDDING_TIMEOUT=15s",
			}, "\n"))
			want := embedding.Config{
				BaseURL: "http://localhost:11435", Model: "dotenv-model",
				Digest: digest, Dimensions: 768, Timeout: 15 * time.Second,
			}
			if mode == "environment" {
				t.Setenv(envEmbeddingBaseURL, " http://127.0.0.1:11436 ")
				t.Setenv(envEmbeddingModel, " env-model ")
				t.Setenv(envEmbeddingDigest, strings.Repeat("b", 64))
				t.Setenv(envEmbeddingDimensions, "512")
				t.Setenv(envEmbeddingTimeout, "2s")
				want = embedding.Config{
					BaseURL: "http://127.0.0.1:11436", Model: "env-model",
					Digest: strings.Repeat("b", 64), Dimensions: 512, Timeout: 2 * time.Second,
				}
			} else if mode == "empty environment" {
				// 已设置但为空的环境变量回到默认值，不重新使用 .env 中的值。
				for _, key := range []string{envEmbeddingBaseURL, envEmbeddingModel, envEmbeddingDigest, envEmbeddingDimensions, envEmbeddingTimeout} {
					t.Setenv(key, " ")
				}
				want = defaultConfig().Embedding
			}
			got, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if got.Embedding != want {
				t.Fatal("embedding configuration did not follow source precedence")
			}
		})
	}
}

func TestEmbeddingNumericConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		key string
		raw string
	}{
		{envEmbeddingDimensions, "0"}, {envEmbeddingDimensions, "-1"},
		{envEmbeddingDimensions, "1.5"}, {envEmbeddingDimensions, "2147483648"},
		{envEmbeddingDimensions, "private-value"},
		{envEmbeddingTimeout, "0s"}, {envEmbeddingTimeout, "-1s"},
		{envEmbeddingTimeout, "private-value"}, {envEmbeddingTimeout, "999999999999999h"},
	} {
		t.Run(tc.key+"/"+tc.raw, func(t *testing.T) {
			useTempWorkdir(t)
			clearConfigEnv(t)
			t.Setenv(tc.key, tc.raw)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("expected a field-specific configuration error, got %v", err)
			}
			if strings.Contains(err.Error(), "private-value") {
				t.Fatal("configuration error leaked its value")
			}
		})
	}
}

func TestEmbeddingValidationIsDeferredToClient(t *testing.T) {
	useTempWorkdir(t)
	clearConfigEnv(t)
	t.Setenv(envEmbeddingBaseURL, "invalid-url")
	t.Setenv(envEmbeddingDigest, "invalid-digest")
	cfg, err := Load()
	if err != nil {
		t.Fatal("loading unused embedding configuration must not construct a client")
	}
	if cfg.Embedding.BaseURL != "invalid-url" || cfg.Embedding.Digest != "invalid-digest" {
		t.Fatal("configuration values were not passed to the client boundary")
	}
	if _, err := embedding.NewClient(cfg.Embedding); err == nil {
		t.Fatal("client accepted invalid configuration")
	}
}

func TestLoadMissingDotenvIsNotAnError(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	if _, err := os.Stat(filepath.Join(dir, dotenvFile)); !os.IsNotExist(err) {
		t.Fatalf("stat %s: err = %v, want a missing file", dotenvFile, err)
	}

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil when %s is absent", err, dotenvFile)
	}
	if want := defaultConfig(); got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadReadsDotenv(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, strings.Join([]string{
		"HTTP_ADDR=127.0.0.1:18081",
		"HTTP_READ_HEADER_TIMEOUT=3s",
		"HTTP_SHUTDOWN_TIMEOUT=7s",
		"",
	}, "\n"))

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	want := defaultConfig()
	want.HTTPAddr = "127.0.0.1:18081"
	want.ReadHeaderTimeout = 3 * time.Second
	want.ShutdownTimeout = 7 * time.Second
	if got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadDotenvTrimsWhitespace(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, "HTTP_ADDR=  127.0.0.1:18081  \n")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 只出现一个键时，其余两项走默认值。
	want := defaultConfig()
	want.HTTPAddr = "127.0.0.1:18081"
	if got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestProcessEnvOverridesDotenv(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, strings.Join([]string{
		"HTTP_ADDR=127.0.0.1:18081",
		"HTTP_READ_HEADER_TIMEOUT=3s",
		"HTTP_SHUTDOWN_TIMEOUT=7s",
		"",
	}, "\n"))

	t.Setenv(envHTTPAddr, "127.0.0.1:19090")
	t.Setenv(envHTTPReadHeaderTimeout, "9s")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 进程环境变量覆盖同名配置，其余项仍来自 .env。
	want := defaultConfig()
	want.HTTPAddr = "127.0.0.1:19090"
	want.ReadHeaderTimeout = 9 * time.Second
	want.ShutdownTimeout = 7 * time.Second
	if got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestEmptyValueFallsBackToDefault(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, "HTTP_ADDR=127.0.0.1:18081\n")

	t.Setenv(envHTTPAddr, "")
	t.Setenv(envHTTPReadHeaderTimeout, "   ")
	t.Setenv(envHTTPShutdownTimeout, "")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 空值按约定使用代码默认值，不再回退到 .env 中的同名配置。
	if want := defaultConfig(); got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadMalformedDotenvReturnsError(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	// 引号未闭合时 godotenv 的原始错误会回显这段内容；它等同于未来的密钥，
	// 不允许出现在启动错误里。
	const secret = "should-not-appear-in-logs"
	writeDotenv(t, dir, "HTTP_ADDR=\""+secret+"\n")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error for a malformed .env")
	}
	if !strings.Contains(err.Error(), dotenvFile) {
		t.Fatalf("Load() error = %q, want it to mention %s", err, dotenvFile)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("Load() error = %q, must not echo .env content", err)
	}
}

func TestLoadUnreadableDotenvReturnsError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受文件权限位限制，无法构造不可读的 .env")
	}

	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, "HTTP_ADDR=127.0.0.1:18080\n")

	path := filepath.Join(dir, dotenvFile)
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o600); err != nil {
			t.Errorf("restore permission of %s: %v", path, err)
		}
	})

	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want an error for an unreadable .env")
	}
}

func TestDurationValues(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{name: "valid seconds", raw: "3s", want: 3 * time.Second},
		{name: "valid milliseconds", raw: "500ms", want: 500 * time.Millisecond},
		{name: "invalid missing unit", raw: "5", wantErr: true},
		{name: "invalid text", raw: "abc", wantErr: true},
		{name: "zero", raw: "0s", wantErr: true},
		{name: "negative", raw: "-1s", wantErr: true},
	}

	for _, key := range []string{envHTTPReadHeaderTimeout, envHTTPShutdownTimeout, envAgentRequestTimeout, envDocumentImportTimeout, envDocumentSearchTimeout} {
		for _, tt := range tests {
			t.Run(key+"/"+tt.name, func(t *testing.T) {
				useTempWorkdir(t)
				clearConfigEnv(t)
				t.Setenv(key, tt.raw)

				got, err := Load()
				if tt.wantErr {
					if err == nil {
						t.Fatalf("Load() error = nil, want an error for %s=%q", key, tt.raw)
					}
					if !strings.Contains(err.Error(), key) {
						t.Fatalf("Load() error = %q, want it to mention %s", err, key)
					}
					return
				}

				if err != nil {
					t.Fatalf("Load() error = %v, want nil", err)
				}

				want := defaultConfig()
				switch key {
				case envHTTPReadHeaderTimeout:
					want.ReadHeaderTimeout = tt.want
				case envHTTPShutdownTimeout:
					want.ShutdownTimeout = tt.want
				case envAgentRequestTimeout:
					want.AgentRequestTimeout = tt.want
				case envDocumentImportTimeout:
					want.DocumentImportTimeout = tt.want
				case envDocumentSearchTimeout:
					want.DocumentSearchTimeout = tt.want
				}
				if got != want {
					t.Fatalf("Load() = %+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestDocumentSearchTimeoutSources(t *testing.T) {
	for _, tc := range []struct {
		name, dotenv, env string
		setEnv            bool
		want              time.Duration
	}{
		{name: "default", want: 90 * time.Second},
		{name: "dotenv", dotenv: "2m", want: 2 * time.Minute},
		{name: "environment", dotenv: "2m", env: " 45s ", setEnv: true, want: 45 * time.Second},
		{name: "empty environment", dotenv: "2m", env: " ", setEnv: true, want: 90 * time.Second},
		{name: "empty dotenv", dotenv: " ", want: 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			writeDotenv(t, dir, "DOCUMENT_SEARCH_TIMEOUT="+tc.dotenv)
			if tc.setEnv {
				t.Setenv(envDocumentSearchTimeout, tc.env)
			}
			got, err := Load()
			if err != nil || got.DocumentSearchTimeout != tc.want {
				t.Fatalf("search timeout=%v err=%v want=%v", got.DocumentSearchTimeout, err, tc.want)
			}
		})
	}
	for _, source := range []string{"environment", "dotenv"} {
		for _, raw := range []string{"private-timeout", "999999999999999h", "0s", "-1s"} {
			t.Run(source+"/"+raw, func(t *testing.T) {
				dir := useTempWorkdir(t)
				clearConfigEnv(t)
				if source == "environment" {
					t.Setenv(envDocumentSearchTimeout, raw)
				} else {
					writeDotenv(t, dir, "DOCUMENT_SEARCH_TIMEOUT="+raw)
				}
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), envDocumentSearchTimeout) {
					t.Fatal("missing field-specific search timeout error")
				}
				if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), raw) {
					t.Fatal("search timeout error leaked configuration")
				}
			})
		}
	}
}

func TestDocumentImportTimeoutSources(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dotenv string
		env    string
		setEnv bool
		want   time.Duration
	}{
		{name: "default", want: 5 * time.Minute},
		{name: "dotenv", dotenv: "2m", want: 2 * time.Minute},
		{name: "environment", dotenv: "2m", env: " 45s ", setEnv: true, want: 45 * time.Second},
		{name: "empty environment", dotenv: "2m", env: " ", setEnv: true, want: 5 * time.Minute},
		{name: "empty dotenv", dotenv: " ", want: 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			writeDotenv(t, dir, "DOCUMENT_IMPORT_TIMEOUT="+tc.dotenv)
			if tc.setEnv {
				t.Setenv(envDocumentImportTimeout, tc.env)
			}
			got, err := Load()
			if err != nil || got.DocumentImportTimeout != tc.want {
				t.Fatalf("timeout = %v, err = %v, want %v", got.DocumentImportTimeout, err, tc.want)
			}
		})
	}
	for _, raw := range []string{"private-value", "999999999999999h", "0s", "-1s"} {
		for _, source := range []string{"environment", "dotenv"} {
			t.Run(source+"/"+raw, func(t *testing.T) {
				dir := useTempWorkdir(t)
				clearConfigEnv(t)
				if source == "environment" {
					t.Setenv(envDocumentImportTimeout, raw)
				} else {
					writeDotenv(t, dir, "DOCUMENT_IMPORT_TIMEOUT="+raw)
				}
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), envDocumentImportTimeout) {
					t.Fatalf("expected field-specific error, got %v", err)
				}
				if strings.Contains(err.Error(), raw) {
					t.Fatal("configuration error leaked its value")
				}
			})
		}
	}
}

func TestLoadLLMDefaults(t *testing.T) {
	useTempWorkdir(t)
	clearConfigEnv(t)

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	if got.LLM.BaseURL != "https://api.deepseek.com/v1" {
		t.Fatalf("LLM.BaseURL = %q, want the openai-compatible default", got.LLM.BaseURL)
	}
	if got.LLM.Model != "deepseek-chat" {
		t.Fatalf("LLM.Model = %q, want %q", got.LLM.Model, "deepseek-chat")
	}
	if got.LLM.Timeout != 30*time.Second {
		t.Fatalf("LLM.Timeout = %v, want %v", got.LLM.Timeout, 30*time.Second)
	}
	// API Key 没有默认值：空表示尚未配置模型，但仍然可以启动。
	if got.LLM.APIKey != "" {
		t.Fatalf("LLM.APIKey = %q, want an empty default", got.LLM.APIKey)
	}
}

func TestLoadReadsLLMFromDotenv(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, strings.Join([]string{
		"LLM_BASE_URL=https://example.com/v1",
		"LLM_API_KEY=dotenv-key",
		"LLM_MODEL=dotenv-model",
		"LLM_TIMEOUT=45s",
		"",
	}, "\n"))

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	want := llm.Config{
		BaseURL: "https://example.com/v1",
		APIKey:  "dotenv-key",
		Model:   "dotenv-model",
		Timeout: 45 * time.Second,
	}
	if got.LLM != want {
		t.Fatalf("LLM = %+v, want %+v", got.LLM, want)
	}
	// 没有提供的 HTTP 配置仍使用默认值。
	if got.HTTPAddr != "127.0.0.1:18080" {
		t.Fatalf("HTTPAddr = %q, want the default", got.HTTPAddr)
	}
}

func TestProcessEnvOverridesLLMDotenv(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, strings.Join([]string{
		"LLM_BASE_URL=https://dotenv.example.com/v1",
		"LLM_API_KEY=dotenv-key",
		"LLM_MODEL=dotenv-model",
		"LLM_TIMEOUT=45s",
		"",
	}, "\n"))

	t.Setenv(envLLMBaseURL, "https://env.example.com/v1")
	t.Setenv(envLLMTimeout, "15s")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 环境变量覆盖同名项，其余仍来自 .env。
	want := llm.Config{
		BaseURL: "https://env.example.com/v1",
		APIKey:  "dotenv-key",
		Model:   "dotenv-model",
		Timeout: 15 * time.Second,
	}
	if got.LLM != want {
		t.Fatalf("LLM = %+v, want %+v", got.LLM, want)
	}
}

func TestEmptyLLMEnvFallsBackToDefault(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, "LLM_MODEL=dotenv-model\n")

	t.Setenv(envLLMModel, "")
	t.Setenv(envLLMAPIKey, "  ")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 空值按约定使用默认值，不回退到 .env 中的同名配置。
	if got.LLM.Model != "deepseek-chat" {
		t.Fatalf("LLM.Model = %q, want the default", got.LLM.Model)
	}
	if got.LLM.APIKey != "" {
		t.Fatalf("LLM.APIKey = %q, want empty", got.LLM.APIKey)
	}
}

func TestLLMTimeoutValues(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{name: "valid seconds", raw: "12s", want: 12 * time.Second},
		{name: "valid milliseconds", raw: "750ms", want: 750 * time.Millisecond},
		{name: "invalid missing unit", raw: "30", wantErr: true},
		{name: "invalid text", raw: "abc", wantErr: true},
		{name: "zero", raw: "0s", wantErr: true},
		{name: "negative", raw: "-5s", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useTempWorkdir(t)
			clearConfigEnv(t)
			t.Setenv(envLLMTimeout, tt.raw)

			got, err := Load()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Load() error = nil, want an error for %s=%q", envLLMTimeout, tt.raw)
				}
				if !strings.Contains(err.Error(), envLLMTimeout) {
					t.Fatalf("Load() error = %q, want it to mention %s", err, envLLMTimeout)
				}
				return
			}

			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if got.LLM.Timeout != tt.want {
				t.Fatalf("LLM.Timeout = %v, want %v", got.LLM.Timeout, tt.want)
			}
		})
	}
}

func TestConfigStringRedactsAPIKey(t *testing.T) {
	const secret = "sk-config-should-not-appear"

	cfg := defaultConfig()
	cfg.LLM.APIKey = secret

	for _, format := range []string{"%v", "%+v"} {
		got := fmt.Sprintf(format, cfg)
		if strings.Contains(got, secret) {
			t.Fatalf("%s = %q, must not contain the API key", format, got)
		}
	}
}

func TestLoadDoesNotValidateBaseURL(t *testing.T) {
	useTempWorkdir(t)
	clearConfigEnv(t)

	// URL 结构校验属于 llm.NewClient；config 只负责解析，不做格式判断。
	t.Setenv(envLLMBaseURL, "not-a-url")
	t.Setenv(envLLMAPIKey, "test-key")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil: URL validation belongs to llm.NewClient", err)
	}
	if cfg.LLM.BaseURL != "not-a-url" {
		t.Fatalf("LLM.BaseURL = %q, want the raw value", cfg.LLM.BaseURL)
	}

	if _, err := llm.NewClient(cfg.LLM); err == nil {
		t.Fatal("llm.NewClient() error = nil, want it to reject the invalid base url")
	}
}

func TestAgentRequestTimeoutDefaultsAndOverrides(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if got.AgentRequestTimeout != 15*time.Minute {
		t.Fatalf("AgentRequestTimeout = %v, want 15m", got.AgentRequestTimeout)
	}

	writeDotenv(t, dir, "AGENT_REQUEST_TIMEOUT=90s")
	got, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if got.AgentRequestTimeout != 90*time.Second {
		t.Fatalf("AgentRequestTimeout = %v, want 90s from .env", got.AgentRequestTimeout)
	}

	// 进程环境变量优先于 .env。
	t.Setenv(envAgentRequestTimeout, "2m")
	got, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if got.AgentRequestTimeout != 2*time.Minute {
		t.Fatalf("AgentRequestTimeout = %v, want 2m from the process env", got.AgentRequestTimeout)
	}
}

func TestClearConfigEnvUnsetsAgentRequestTimeout(t *testing.T) {
	// 防止外部 AGENT_REQUEST_TIMEOUT 污染默认值测试。
	t.Setenv(envAgentRequestTimeout, "17s")

	clearConfigEnv(t)

	if value, ok := os.LookupEnv(envAgentRequestTimeout); ok {
		t.Fatalf("%s = %q, want it to be unset", envAgentRequestTimeout, value)
	}
}

func TestDatabaseConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		useTempWorkdir(t)
		clearConfigEnv(t)

		got, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		want := store.Config{
			DSN:      defaultDatabaseURL,
			Timeout:  10 * time.Second,
			MaxConns: 10,
		}
		if got.Database != want {
			t.Fatalf("Database = %+v, want %+v", got.Database, want)
		}
	})

	t.Run("environment overrides", func(t *testing.T) {
		useTempWorkdir(t)
		clearConfigEnv(t)
		t.Setenv(envDatabaseURL, "postgres://127.0.0.1:5432/other?sslmode=disable")
		t.Setenv(envDatabaseTimeout, "3s")
		t.Setenv(envDatabaseMaxConns, "25")

		got, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		want := store.Config{
			DSN:      "postgres://127.0.0.1:5432/other?sslmode=disable",
			Timeout:  3 * time.Second,
			MaxConns: 25,
		}
		if got.Database != want {
			t.Fatalf("Database = %+v, want %+v", got.Database, want)
		}
	})

	t.Run("blank values fall back to defaults", func(t *testing.T) {
		useTempWorkdir(t)
		clearConfigEnv(t)
		t.Setenv(envDatabaseURL, "   ")
		t.Setenv(envDatabaseTimeout, "   ")
		t.Setenv(envDatabaseMaxConns, "   ")

		got, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if got.Database.DSN != defaultDatabaseURL || got.Database.Timeout != 10*time.Second || got.Database.MaxConns != 10 {
			t.Fatalf("Database = %+v, want the defaults", got.Database)
		}
	})

	t.Run("invalid timeout", func(t *testing.T) {
		for _, raw := range []string{"0s", "-1s", "abc"} {
			useTempWorkdir(t)
			clearConfigEnv(t)
			t.Setenv(envDatabaseTimeout, raw)

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() error = nil, want an error for %s=%q", envDatabaseTimeout, raw)
			}
			if !strings.Contains(err.Error(), envDatabaseTimeout) {
				t.Fatalf("error = %q, want it to mention %s", err, envDatabaseTimeout)
			}
		}
	})

	t.Run("invalid max conns", func(t *testing.T) {
		for _, raw := range []string{"abc", "0", "-1", "1.5", "2147483648"} {
			useTempWorkdir(t)
			clearConfigEnv(t)
			t.Setenv(envDatabaseMaxConns, raw)

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() error = nil, want an error for %s=%q", envDatabaseMaxConns, raw)
			}
			if !strings.Contains(err.Error(), envDatabaseMaxConns) {
				t.Fatalf("error = %q, want it to mention %s", err, envDatabaseMaxConns)
			}
		}
	})

	t.Run("config does not echo the dsn", func(t *testing.T) {
		useTempWorkdir(t)
		clearConfigEnv(t)
		const secret = "external_secret"
		t.Setenv(envDatabaseURL, "postgres://user:"+secret+"@127.0.0.1:5432/other")

		got, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}

		for _, rendered := range []string{
			fmt.Sprintf("%v", got.Database),
			fmt.Sprintf("%+v", got.Database),
			fmt.Sprintf("%#v", got.Database),
		} {
			if strings.Contains(rendered, secret) {
				t.Fatalf("rendered config = %q, want no secret", rendered)
			}
			if strings.Contains(rendered, "postgres://") {
				t.Fatalf("rendered config = %q, want no raw DSN", rendered)
			}
		}
	})
}

func TestDatabaseConfigDotenv(t *testing.T) {
	t.Run("values come from .env", func(t *testing.T) {
		dir := useTempWorkdir(t)
		clearConfigEnv(t)
		writeDotenv(t, dir, `
DATABASE_URL=postgres://127.0.0.1:5432/from_dotenv?sslmode=disable
DATABASE_TIMEOUT=7s
DATABASE_MAX_CONNS=13
`)

		got, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		want := store.Config{
			DSN:      "postgres://127.0.0.1:5432/from_dotenv?sslmode=disable",
			Timeout:  7 * time.Second,
			MaxConns: 13,
		}
		if got.Database != want {
			t.Fatalf("Database = %+v, want %+v", got.Database, want)
		}
	})

	t.Run("process environment wins over .env", func(t *testing.T) {
		dir := useTempWorkdir(t)
		clearConfigEnv(t)
		writeDotenv(t, dir, `
DATABASE_URL=postgres://127.0.0.1:5432/from_dotenv?sslmode=disable
DATABASE_TIMEOUT=7s
DATABASE_MAX_CONNS=13
`)
		t.Setenv(envDatabaseURL, "postgres://127.0.0.1:5432/from_env?sslmode=disable")

		got, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if got.Database.DSN != "postgres://127.0.0.1:5432/from_env?sslmode=disable" {
			t.Fatalf("DSN = %q, want the process environment value", got.Database.DSN)
		}
		// 未被进程环境覆盖的项仍来自 .env。
		if got.Database.Timeout != 7*time.Second || got.Database.MaxConns != 13 {
			t.Fatalf("rest = %+v, want 7s/13 from .env", got.Database)
		}
	})
}
