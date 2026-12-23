package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// ConfigManifestSchemaVersion 是配置版本 Manifest 的当前结构版本。
	ConfigManifestSchemaVersion = 1
	configReferenceMaxBytes     = 128
)

var configReferencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// ConfigReference 是 Prompt、Schema、工具或策略的安全版本引用。
//
// 它只允许标识符和摘要，不承载正文、密钥、问题或模型输出。
type ConfigReference struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Digest  string `json:"digest"`
}

// ConfigModelReference 是模型名称、非敏感配置引用和摘要。
type ConfigModelReference struct {
	Name      string `json:"name"`
	ConfigRef string `json:"config_ref"`
	Digest    string `json:"digest"`
}

// ConfigManifest 描述一组可被后续阶段激活的配置引用。
//
// 所有字段都代表引用或摘要；实际 Prompt、密钥和模型输出不进入该结构。
type ConfigManifest struct {
	SchemaVersion int                  `json:"schema_version"`
	Prompts       []ConfigReference    `json:"prompts"`
	Schemas       []ConfigReference    `json:"schemas"`
	Model         ConfigModelReference `json:"model"`
	Tools         []ConfigReference    `json:"tools"`
	Policies      []ConfigReference    `json:"policies"`
}

func (ConfigReference) String() string      { return "config.ConfigReference{redacted}" }
func (ConfigReference) GoString() string    { return "config.ConfigReference{redacted}" }
func (ConfigModelReference) String() string { return "config.ConfigModelReference{redacted}" }
func (ConfigModelReference) GoString() string {
	return "config.ConfigModelReference{redacted}"
}
func (ConfigManifest) String() string   { return "config.ConfigManifest{redacted}" }
func (ConfigManifest) GoString() string { return "config.ConfigManifest{redacted}" }

// ParseConfigManifest 严格解析并规范化 JSON，返回可持久化的规范字节和摘要。
//
// 解析阶段拒绝未知字段、多个 JSON 值和不安全引用；随后排序引用并只从
// 规范化结构生成摘要，确保不同字段顺序不会产生不同的配置版本指纹。
func ParseConfigManifest(raw []byte) (ConfigManifest, []byte, string, error) {
	// 先独立检查重复键，避免标准 JSON 解码器用后出现值覆盖前一个值。
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return ConfigManifest{}, nil, "", errors.New("config: invalid configuration manifest")
	}
	var manifest ConfigManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	// 只接受一个对象并拒绝未声明字段，防止将正文或密钥悄悄写入版本记录。
	if err := decoder.Decode(&manifest); err != nil {
		return ConfigManifest{}, nil, "", errors.New("config: invalid configuration manifest")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return ConfigManifest{}, nil, "", errors.New("config: configuration manifest must contain one JSON value")
	}

	normalized, err := NormalizeConfigManifest(manifest)
	if err != nil {
		return ConfigManifest{}, nil, "", err
	}
	// 只从规范化结构序列化和计算摘要，保证输入字段顺序不影响版本指纹。
	canonical, err := json.Marshal(normalized)
	if err != nil {
		return ConfigManifest{}, nil, "", errors.New("config: cannot encode configuration manifest")
	}
	sum := sha256.Sum256(canonical)
	return normalized, canonical, hex.EncodeToString(sum[:]), nil
}

// rejectDuplicateJSONKeys 在结构化解码前检查所有 JSON 对象的键是否唯一。
//
// encoding/json 默认接受重复键并使用后一个值覆盖前一个值；配置版本必须
// 保留单一明确的输入，因此递归遍历对象和数组，发现重复键立即拒绝。
func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := walkJSONValue(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("config: multiple JSON values")
		}
		return err
	}
	return nil
}

func walkJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch delimiter := token.(type) {
	case json.Delim:
		switch delimiter {
		case '{':
			seen := make(map[string]struct{})
			// 对象键逐个记录，重复键直接拒绝，避免产生含义不确定的配置。
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return errors.New("config: JSON object key is not a string")
				}
				if _, ok := seen[name]; ok {
					return errors.New("config: duplicate JSON object key")
				}
				seen[name] = struct{}{}
				if err := walkJSONValue(decoder); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil {
				return err
			}
			if end != json.Delim('}') {
				return errors.New("config: malformed JSON object")
			}
		case '[':
			// 数组元素递归检查，确保嵌套 Manifest 结构也没有重复对象键。
			for decoder.More() {
				if err := walkJSONValue(decoder); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil {
				return err
			}
			if end != json.Delim(']') {
				return errors.New("config: malformed JSON array")
			}
		default:
			return errors.New("config: malformed JSON delimiter")
		}
	}
	return nil
}

// NormalizeConfigManifest 校验并复制 Manifest，避免调用方后续修改内部切片。
func NormalizeConfigManifest(manifest ConfigManifest) (ConfigManifest, error) {
	// 先校验结构版本和模型引用，确保固定字段具备可持久化含义。
	if manifest.SchemaVersion != ConfigManifestSchemaVersion {
		return ConfigManifest{}, errors.New("config: unsupported configuration manifest version")
	}
	if err := validateConfigModelReference(manifest.Model); err != nil {
		return ConfigManifest{}, err
	}

	normalized := ConfigManifest{
		SchemaVersion: manifest.SchemaVersion,
		Model:         manifest.Model,
	}
	// 复制并分别规范化四类引用，避免调用方切片修改已校验结果。
	for _, item := range []struct {
		name string
		from []ConfigReference
		to   *[]ConfigReference
	}{
		{name: "prompts", from: manifest.Prompts, to: &normalized.Prompts},
		{name: "schemas", from: manifest.Schemas, to: &normalized.Schemas},
		{name: "tools", from: manifest.Tools, to: &normalized.Tools},
		{name: "policies", from: manifest.Policies, to: &normalized.Policies},
	} {
		items, err := normalizeConfigReferences(item.name, item.from)
		if err != nil {
			return ConfigManifest{}, err
		}
		*item.to = items
	}
	return normalized, nil
}

func normalizeConfigReferences(field string, values []ConfigReference) ([]ConfigReference, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("config: %s must contain at least one reference", field)
	}
	// 先复制输入切片，再校验标识符和名称唯一性，防止返回值别名调用方数据。
	out := append([]ConfigReference(nil), values...)
	seen := make(map[string]struct{}, len(out))
	for i := range out {
		if err := validateConfigReference(out[i]); err != nil {
			return nil, fmt.Errorf("config: invalid %s reference", field)
		}
		if _, ok := seen[out[i].Name]; ok {
			return nil, fmt.Errorf("config: duplicate %s reference", field)
		}
		seen[out[i].Name] = struct{}{}
	}
	// 按固定字段排序，使同一组引用在不同输入顺序下产生同一规范 JSON。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Version != out[j].Version {
			return out[i].Version < out[j].Version
		}
		return out[i].Digest < out[j].Digest
	})
	return out, nil
}

func validateConfigReference(value ConfigReference) error {
	if !validConfigIdentifier(value.Name) || !validConfigIdentifier(value.Version) ||
		!validConfigDigest(value.Digest) {
		return errors.New("config: invalid configuration reference")
	}
	return nil
}

func validateConfigModelReference(value ConfigModelReference) error {
	if !validConfigIdentifier(value.Name) || !validConfigIdentifier(value.ConfigRef) ||
		!validConfigDigest(value.Digest) {
		return errors.New("config: invalid model configuration reference")
	}
	return nil
}

func validConfigIdentifier(value string) bool {
	if len(value) == 0 || len(value) > configReferenceMaxBytes || !utf8.ValidString(value) ||
		strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r == '\x00' {
			return false
		}
	}
	return configReferencePattern.MatchString(value)
}

func validConfigDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	if value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
