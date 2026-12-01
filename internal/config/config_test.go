package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/llm"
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
		envLLMBaseURL, envLLMAPIKey, envLLMModel, envLLMTimeout,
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
		HTTPAddr:            ":8080",
		ReadHeaderTimeout:   5 * time.Second,
		ShutdownTimeout:     10 * time.Second,
		AgentRequestTimeout: 6 * time.Minute,
		LLM: llm.Config{
			BaseURL: "https://api.deepseek.com/v1",
			APIKey:  "",
			Model:   "deepseek-chat",
			Timeout: 30 * time.Second,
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
		"HTTP_ADDR=:18080",
		"HTTP_READ_HEADER_TIMEOUT=3s",
		"HTTP_SHUTDOWN_TIMEOUT=7s",
		"",
	}, "\n"))

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	want := defaultConfig()
	want.HTTPAddr = ":18080"
	want.ReadHeaderTimeout = 3 * time.Second
	want.ShutdownTimeout = 7 * time.Second
	if got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadDotenvTrimsWhitespace(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, "HTTP_ADDR=  :18081  \n")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 只出现一个键时，其余两项走默认值。
	want := defaultConfig()
	want.HTTPAddr = ":18081"
	if got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestProcessEnvOverridesDotenv(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, strings.Join([]string{
		"HTTP_ADDR=:18080",
		"HTTP_READ_HEADER_TIMEOUT=3s",
		"HTTP_SHUTDOWN_TIMEOUT=7s",
		"",
	}, "\n"))

	t.Setenv(envHTTPAddr, ":19090")
	t.Setenv(envHTTPReadHeaderTimeout, "9s")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	// 进程环境变量覆盖同名配置，其余项仍来自 .env。
	want := defaultConfig()
	want.HTTPAddr = ":19090"
	want.ReadHeaderTimeout = 9 * time.Second
	want.ShutdownTimeout = 7 * time.Second
	if got != want {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}
}

func TestEmptyValueFallsBackToDefault(t *testing.T) {
	dir := useTempWorkdir(t)
	clearConfigEnv(t)

	writeDotenv(t, dir, "HTTP_ADDR=:18080\n")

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

	writeDotenv(t, dir, "HTTP_ADDR=:18080\n")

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

	for _, key := range []string{envHTTPReadHeaderTimeout, envHTTPShutdownTimeout, envAgentRequestTimeout} {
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
				}
				if got != want {
					t.Fatalf("Load() = %+v, want %+v", got, want)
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
	if got.HTTPAddr != ":8080" {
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
	if got.AgentRequestTimeout != 6*time.Minute {
		t.Fatalf("AgentRequestTimeout = %v, want 6m", got.AgentRequestTimeout)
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
