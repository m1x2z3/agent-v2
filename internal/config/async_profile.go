package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"agent-v2/internal/store"
)

const (
	// AsyncProfileVersion 是 API 与 Worker 共同使用的 profile 规范版本。
	AsyncProfileVersion     = "async-run-profile-v1"
	asyncToolCatalogVersion = "tool-catalog-v1"
	asyncPolicyVersion      = "execution-policy-v1"
	asyncApprovalVersion    = "approval-protocol-v1"
)

// AsyncConfig 是 API 与 Worker 共用的异步任务最小配置。
//
// 它独立于历史 Config 结构，避免改变旧启动器和组件测试按值比较的配置契约。
type AsyncConfig struct {
	TaskBudget     time.Duration
	ProfileVersion string
}

// AsyncProfileProvider 按固定字段顺序生成异步执行 profile 摘要。
//
// 只把版本、模式、模型和非敏感协议版本纳入摘要，不读取密钥、问题正文或工具参数。
type AsyncProfileProvider struct {
	version string
	model   string
}

// NewAsyncProfileProvider 创建 API/Worker 可复用的 profile 计算器。
func NewAsyncProfileProvider(version, model string) (*AsyncProfileProvider, error) {
	version = strings.TrimSpace(version)
	model = strings.TrimSpace(model)
	if version != AsyncProfileVersion || model == "" {
		return nil, errors.New("config: invalid async profile configuration")
	}
	return &AsyncProfileProvider{version: version, model: model}, nil
}

// ProfileHash 计算指定 Run 模式的稳定 SHA-256 摘要。
func (p *AsyncProfileProvider) ProfileHash(mode store.RunMode) (string, error) {
	if p == nil || p.version != AsyncProfileVersion || p.model == "" {
		return "", errors.New("config: async profile provider is not ready")
	}
	switch mode {
	case store.RunModeAuto, store.RunModeDocuments, store.RunModeCreateIssue:
	default:
		return "", errors.New("config: invalid async run mode")
	}

	// 使用带固定分隔符的规范化字段，确保 API 与 Worker 对同一配置得到同一摘要。
	payload := strings.Join([]string{
		p.version,
		string(mode),
		p.model,
		asyncToolCatalogVersion,
		asyncPolicyVersion,
		asyncApprovalVersion,
	}, "\x00")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:]), nil
}

func asyncProfileVersionValue(values map[string]string) (string, error) {
	raw := stringValue(envAsyncProfileVersion, values, defaultAsyncProfileVersion)
	if raw != defaultAsyncProfileVersion {
		return "", errors.New("config: ASYNC_PROFILE_VERSION must be async-run-profile-v1")
	}
	return raw, nil
}

func loadAsyncConfig(values map[string]string) (AsyncConfig, error) {
	taskBudget, err := durationValue(envAsyncTaskBudget, values, defaultAsyncTaskBudget)
	if err != nil {
		return AsyncConfig{}, err
	}
	profileVersion, err := asyncProfileVersionValue(values)
	if err != nil {
		return AsyncConfig{}, err
	}
	return AsyncConfig{TaskBudget: taskBudget, ProfileVersion: profileVersion}, nil
}

// LoadAsyncConfig 读取 API 与 Worker 共用的异步配置，不建立任何外部连接。
func LoadAsyncConfig() (AsyncConfig, error) {
	values, err := readDotenv(dotenvFile)
	if err != nil {
		return AsyncConfig{}, err
	}
	return loadAsyncConfig(values)
}
