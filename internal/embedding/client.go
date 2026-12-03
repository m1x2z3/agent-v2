// Package embedding 封装有界的本地 Ollama 向量生成调用。
// 本包不做重试、输入截断、向量持久化或对话模型调用。
package embedding

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxBatchSize     = 16
	maxInputBytes    = 8 << 10
	maxBatchBytes    = 64 << 10
	maxResponseBytes = 2 << 20
)

// Config 指定一个本地模型及其预期的完整 SHA-256 摘要。
// 配置默认值和环境变量加载由调用方负责。
type Config struct {
	BaseURL    string
	Model      string
	Digest     string
	Dimensions int
	Timeout    time.Duration
}

// String 对配置值做脱敏，避免调用方传入的非法配置泄露敏感信息。
func (c Config) String() string {
	return fmt.Sprintf("embedding.Config{BaseURL:<withheld> Model:<withheld> Digest:<withheld> Dimensions:%d Timeout:%s}",
		c.Dimensions, c.Timeout)
}

func (c Config) GoString() string { return c.String() }

// Batch 按输入顺序保存向量。Digest 在向量生成前已核对；
// 调用期间不得修改模型标签的指向。
type Batch struct {
	Vectors    [][]float32
	Model      string
	Digest     string
	Dimensions int
}

// Client 可并发复用，每次调用独立持有请求和结果数据。
type Client struct {
	cfg        Config
	httpClient *http.Client
}

// NewClient 校验并复制配置，构造过程不发起网络请求。
func NewClient(cfg Config) (*Client, error) {
	baseURL, err := parseBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	cfg.BaseURL = baseURL
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.Digest = strings.ToLower(strings.TrimSpace(cfg.Digest))
	if cfg.Model == "" || !utf8.ValidString(cfg.Model) {
		return nil, errors.New("embedding: EMBEDDING_MODEL must be nonempty valid UTF-8")
	}
	if !validDigest(cfg.Digest) {
		return nil, errors.New("embedding: EMBEDDING_MODEL_DIGEST must be a full SHA-256 hex digest")
	}
	if cfg.Dimensions <= 0 {
		return nil, errors.New("embedding: EMBEDDING_DIMENSIONS must be greater than 0")
	}
	if cfg.Timeout <= 0 {
		return nil, errors.New("embedding: EMBEDDING_TIMEOUT must be greater than 0")
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			// 使用独立 Transport，避免进程代理设置和可变的默认 Transport 影响调用。
			Transport: &http.Transport{
				Proxy:           nil,
				MaxIdleConns:    16,
				IdleConnTimeout: 90 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Embed 先核对模型身份，再批量生成向量，两次请求共用一个超时预算。
// 任一步骤失败都不返回部分批次结果。
func (c *Client) Embed(ctx context.Context, inputs []string) (Batch, error) {
	if ctx == nil {
		return Batch{}, newError(CodeInvalidRequest, 0, "context must not be nil", nil)
	}
	if err := validateInputs(inputs); err != nil {
		return Batch{}, err
	}
	// 两个 HTTP 请求共享截止时间，避免检查模型后重新计时，导致总耗时超过预算。
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	if err := contextError(ctx); err != nil {
		return Batch{}, err
	}

	if err := c.checkModel(ctx); err != nil {
		return Batch{}, fmt.Errorf("check model: %w", err)
	}
	// 保留输入原文并禁止静默截断：超长文本应由上游明确拒绝，不能只为部分原文生成向量。
	payload, err := json.Marshal(struct {
		Model    string   `json:"model"`
		Input    []string `json:"input"`
		Truncate bool     `json:"truncate"`
	}{Model: c.cfg.Model, Input: inputs, Truncate: false})
	if err != nil {
		return Batch{}, newError(CodeInvalidRequest, 0, "request could not be encoded", err)
	}
	// 用指针区分 JSON null 与合法的数字 0，避免缺失元素在解码后被误当成零值接受。
	var wire struct {
		Model      string       `json:"model"`
		Embeddings [][]*float32 `json:"embeddings"`
	}
	if err := c.requestJSON(ctx, http.MethodPost, "/api/embed", payload, &wire); err != nil {
		return Batch{}, fmt.Errorf("generate embeddings: %w", err)
	}
	if wire.Model != c.cfg.Model {
		return Batch{}, newError(CodeInvalidResponse, http.StatusOK, "response model does not match", nil)
	}
	if len(wire.Embeddings) != len(inputs) {
		return Batch{}, newError(CodeInvalidResponse, http.StatusOK, "vector count does not match", nil)
	}
	// 外层 i 对应输入文本，内层 j 对应向量维度；按原顺序校验并复制，不做排序或归一化。
	// 只在整批校验通过后返回结果，任一条非法都不能向调用方暴露部分成功的向量。
	vectors := make([][]float32, len(inputs))
	for i, vector := range wire.Embeddings {
		if len(vector) != c.cfg.Dimensions {
			return Batch{}, newError(CodeInvalidResponse, http.StatusOK, "vector dimension does not match", nil)
		}
		vectors[i] = make([]float32, len(vector))
		nonzero := false
		for j, value := range vector {
			if value == nil || math.IsNaN(float64(*value)) || math.IsInf(float64(*value), 0) {
				return Batch{}, newError(CodeInvalidResponse, http.StatusOK, "vector has an invalid element", nil)
			}
			vectors[i][j] = *value
			nonzero = nonzero || *value != 0
		}
		// 单个元素可以为 0，但全零向量没有方向，不能用于后续余弦距离检索。
		if !nonzero {
			return Batch{}, newError(CodeInvalidResponse, http.StatusOK, "vector must not be zero", nil)
		}
	}
	if err := contextError(ctx); err != nil {
		return Batch{}, err
	}
	return Batch{Vectors: vectors, Model: c.cfg.Model, Digest: c.cfg.Digest, Dimensions: c.cfg.Dimensions}, nil
}

// checkModel 每次调用都按模型名核对完整摘要，防止标签不变但实际模型版本已变化。
// 该检查与向量生成不是原子操作，仍要求调用期间不修改模型标签的指向。
func (c *Client) checkModel(ctx context.Context) error {
	var wire struct {
		Models []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"models"`
	}
	if err := c.requestJSON(ctx, http.MethodGet, "/api/tags", nil, &wire); err != nil {
		return err
	}
	if wire.Models == nil {
		return newError(CodeInvalidResponse, http.StatusOK, "model list is missing", nil)
	}
	found := false
	var digest string
	for _, model := range wire.Models {
		if model.Name != c.cfg.Model {
			continue
		}
		// 同名条目重复时无法唯一确定模型身份，不能任选一条；摘要格式错误属于无效响应。
		if found || !validDigest(model.Digest) {
			return newError(CodeInvalidResponse, http.StatusOK, "model identity is invalid or ambiguous", nil)
		}
		found, digest = true, strings.ToLower(model.Digest)
	}
	if !found || digest != c.cfg.Digest {
		return newError(CodeModelMismatch, http.StatusOK, "model is absent or its digest does not match", nil)
	}
	return nil
}

func (c *Client) requestJSON(ctx context.Context, method, path string, payload []byte, target any) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return newError(CodeInvalidRequest, 0, "request could not be created", err)
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	if err := contextError(ctx); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		// 不读取上游错误正文，避免接触或回显其中的输入内容和敏感信息。
		return statusError(resp.StatusCode)
	}
	// 多读一个字节区分“恰好达到上限”和“超过上限”，同时避免无界读取响应。
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return transportError(ctx, err)
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if len(body) > maxResponseBytes {
		return newError(CodeInvalidResponse, http.StatusOK, "response body exceeds the size limit", nil)
	}
	// Unmarshal 拒绝尾随的 JSON 值，同时允许上游增加未知字段。
	if err := json.Unmarshal(body, target); err != nil {
		return newError(CodeInvalidResponse, http.StatusOK, "response JSON is invalid", err)
	}
	return nil
}

func validateInputs(inputs []string) error {
	if len(inputs) == 0 || len(inputs) > maxBatchSize {
		return newError(CodeInvalidRequest, 0, "input count must be between 1 and 16", nil)
	}
	total := 0
	for _, input := range inputs {
		if len(input) > maxInputBytes || !utf8.ValidString(input) || strings.TrimSpace(input) == "" {
			return newError(CodeInvalidRequest, 0, "input must be nonblank UTF-8 within 8 KiB", nil)
		}
		total += len(input)
	}
	if total > maxBatchBytes {
		return newError(CodeInvalidRequest, 0, "batch exceeds 64 KiB", nil)
	}
	return nil
}

func validDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func parseBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.Opaque != "" {
		return "", errors.New("embedding: EMBEDDING_BASE_URL must be a local HTTP URL")
	}
	ip := net.ParseIP(u.Hostname())
	if !strings.EqualFold(u.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
		return "", errors.New("embedding: EMBEDDING_BASE_URL must use a loopback host")
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return "", errors.New("embedding: EMBEDDING_BASE_URL must use the root path without credentials, query or fragment")
	}
	if port := u.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return "", errors.New("embedding: EMBEDDING_BASE_URL has an invalid port")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("embedding: EMBEDDING_BASE_URL has an empty port")
	}
	return "http://" + u.Host, nil
}
