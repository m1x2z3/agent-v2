package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	configVersionScopeGlobal = "global"
	configVersionCreatedBy   = "config-admin"
	maxConfigVersionManifest = 64 * 1024
	maxConfigVersionLimit    = 100
)

var (
	// ErrConfigVersionNotFound 表示目标作用域中不存在指定版本。
	ErrConfigVersionNotFound = errors.New("store: config version not found")
	// ErrConfigVersionConflict 表示版本 ID 或同作用域摘要已经被占用。
	ErrConfigVersionConflict = errors.New("store: config version conflict")
	// ErrInvalidConfigVersion 表示配置版本输入或数据库中的记录不满足当前契约。
	ErrInvalidConfigVersion = errors.New("store: invalid config version")
)

// ConfigVersionParams 是配置层传入 Store 的已规范化版本内容。
//
// Manifest 只能包含安全引用和摘要；Store 不接受 Prompt 正文、密钥或模型输出。
type ConfigVersionParams struct {
	Scope        string
	Manifest     []byte
	ManifestHash string
	CreatedBy    string
}

// ConfigVersion 是配置版本的安全持久化投影。
type ConfigVersion struct {
	VersionID    string
	Revision     int64
	Scope        string
	Manifest     []byte
	ManifestHash string
	CreatedAt    time.Time
	CreatedBy    string
}

// ConfigVersionSummary 是列表查询使用的元数据投影，不包含 Manifest 内容。
type ConfigVersionSummary struct {
	VersionID    string
	Revision     int64
	Scope        string
	ManifestHash string
	CreatedAt    time.Time
	CreatedBy    string
}

func (ConfigVersionParams) String() string { return "store.ConfigVersionParams{redacted}" }
func (ConfigVersionParams) GoString() string {
	return "store.ConfigVersionParams{redacted}"
}
func (ConfigVersion) String() string   { return "store.ConfigVersion{redacted}" }
func (ConfigVersion) GoString() string { return "store.ConfigVersion{redacted}" }
func (ConfigVersionSummary) String() string {
	return "store.ConfigVersionSummary{redacted}"
}
func (ConfigVersionSummary) GoString() string {
	return "store.ConfigVersionSummary{redacted}"
}

// CreateConfigVersion 持久化一条不可变配置版本。
//
// 先在 SQL 外完成字节、摘要和固定创建者校验，再用一次 INSERT 原子写入；
// 数据库唯一约束负责并发冲突，失败时只返回稳定错误分类，不回显 Manifest。
func (s *Store) CreateConfigVersion(ctx context.Context, params ConfigVersionParams) (ConfigVersion, error) {
	// 先校验调用方提供的规范 Manifest，避免无效数据进入数据库事务。
	if err := validateConfigVersionParams(params); err != nil {
		return ConfigVersion{}, err
	}
	if ctx == nil {
		return ConfigVersion{}, errors.New("store: create config version requires a context")
	}
	if err := ctx.Err(); err != nil {
		return ConfigVersion{}, fmt.Errorf("store: create config version: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return ConfigVersion{}, errors.New("store: create config version failed")
	}

	// ID 在写库前生成；随机源失败时不使用时间戳或固定值避免碰撞。
	versionID, err := newCreateID(rand.Reader, "cfg_")
	if err != nil {
		return ConfigVersion{}, errors.New("store: create config version id failed")
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var out ConfigVersion
	// 单条 INSERT 同时写入版本和摘要；唯一约束负责并发重复版本的最终仲裁。
	err = s.pool.QueryRow(opCtx, `
		insert into config_versions (version_id, scope, manifest, manifest_hash, created_by)
		values ($1, $2, $3::json, $4, $5)
		returning version_id, revision, scope, manifest, manifest_hash, created_at, created_by`,
		versionID, params.Scope, string(params.Manifest), params.ManifestHash, params.CreatedBy,
	).Scan(&out.VersionID, &out.Revision, &out.Scope, &out.Manifest,
		&out.ManifestHash, &out.CreatedAt, &out.CreatedBy)
	if err == nil {
		// 对数据库返回值再次校验，防止脏数据被 Store 继续传播给上层。
		if err := validateStoredConfigVersion(out); err != nil {
			return ConfigVersion{}, err
		}
		return out, nil
	}
	if opCtx.Err() != nil {
		return ConfigVersion{}, fmt.Errorf("store: create config version: %w", opCtx.Err())
	}
	// 只将已知唯一约束冲突转换为稳定业务错误，不向调用方暴露 PostgreSQL 原文。
	if isConfigVersionUniqueConflict(err) {
		return ConfigVersion{}, ErrConfigVersionConflict
	}
	return ConfigVersion{}, errors.New("store: create config version failed")
}

// GetConfigVersion 按作用域和版本 ID读取完整的安全 Manifest。
func (s *Store) GetConfigVersion(ctx context.Context, scope, versionID string) (ConfigVersion, error) {
	// 查询前严格校验作用域和 ID，避免把任意输入带入 SQL 查询链。
	if err := validateConfigVersionTarget(scope, versionID); err != nil {
		return ConfigVersion{}, err
	}
	if ctx == nil {
		return ConfigVersion{}, errors.New("store: get config version requires a context")
	}
	if err := ctx.Err(); err != nil {
		return ConfigVersion{}, fmt.Errorf("store: get config version: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return ConfigVersion{}, errors.New("store: get config version failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var out ConfigVersion
	// 只按固定作用域和版本 ID 读取完整 Manifest，列表接口不会走这条路径。
	err := s.pool.QueryRow(opCtx, `
		select version_id, revision, scope, manifest, manifest_hash, created_at, created_by
		from config_versions
		where scope = $1 and version_id = $2`,
		scope, versionID,
	).Scan(&out.VersionID, &out.Revision, &out.Scope, &out.Manifest,
		&out.ManifestHash, &out.CreatedAt, &out.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfigVersion{}, ErrConfigVersionNotFound
	}
	if err != nil {
		if opCtx.Err() != nil {
			return ConfigVersion{}, fmt.Errorf("store: get config version: %w", opCtx.Err())
		}
		return ConfigVersion{}, errors.New("store: get config version failed")
	}
	// 读取后重新核对摘要和固定字段，防止数据库异常记录越过 Store 边界。
	if err := validateStoredConfigVersion(out); err != nil {
		return ConfigVersion{}, err
	}
	return out, nil
}

// ListConfigVersions 按 revision 倒序返回一个有界的配置版本元数据页。
func (s *Store) ListConfigVersions(ctx context.Context, scope string, limit int) ([]ConfigVersionSummary, error) {
	// 列表只允许全局作用域和有限页大小，避免无界查询拖垮维护命令。
	if strings.TrimSpace(scope) != configVersionScopeGlobal || limit < 1 || limit > maxConfigVersionLimit {
		return nil, ErrInvalidConfigVersion
	}
	if ctx == nil {
		return nil, errors.New("store: list config versions requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: list config versions: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return nil, errors.New("store: list config versions failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	// 只查询元数据，不读取 Manifest 正文，减少列表命令的敏感数据暴露面和传输量。
	rows, err := s.pool.Query(opCtx, `
		select version_id, revision, scope, manifest_hash, created_at, created_by
		from config_versions
		where scope = $1
		order by revision desc, version_id desc
		limit $2`, scope, limit)
	if err != nil {
		if opCtx.Err() != nil {
			return nil, fmt.Errorf("store: list config versions: %w", opCtx.Err())
		}
		return nil, errors.New("store: list config versions failed")
	}
	defer rows.Close()

	result := make([]ConfigVersionSummary, 0, limit)
	for rows.Next() {
		var item ConfigVersionSummary
		if err := rows.Scan(&item.VersionID, &item.Revision, &item.Scope,
			&item.ManifestHash, &item.CreatedAt, &item.CreatedBy); err != nil {
			return nil, errors.New("store: decode config version failed")
		}
		// 每一行都独立校验，坏行直接让整个列表失败，不返回部分可信结果。
		if err := validateStoredConfigVersionSummary(item); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		if opCtx.Err() != nil {
			return nil, fmt.Errorf("store: list config versions: %w", opCtx.Err())
		}
		return nil, errors.New("store: read config versions failed")
	}
	return result, nil
}

func validateConfigVersionParams(params ConfigVersionParams) error {
	// 先检查固定边界和字节上限，再解析 JSON，避免对明显非法输入做额外工作。
	if strings.TrimSpace(params.Scope) != configVersionScopeGlobal ||
		params.CreatedBy != configVersionCreatedBy ||
		!validConfigVersionHash(params.ManifestHash) ||
		len(params.Manifest) == 0 || len(params.Manifest) > maxConfigVersionManifest {
		return ErrInvalidConfigVersion
	}
	if !json.Valid(params.Manifest) {
		return ErrInvalidConfigVersion
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(params.Manifest, &object); err != nil || object == nil {
		return ErrInvalidConfigVersion
	}
	// Store 只负责确认数据库安全边界和摘要一致性；字段语义由 config 包统一解析。
	sum := sha256.Sum256(params.Manifest)
	if hex.EncodeToString(sum[:]) != params.ManifestHash {
		return ErrInvalidConfigVersion
	}
	return nil
}

func validateConfigVersionTarget(scope, versionID string) error {
	if strings.TrimSpace(scope) != configVersionScopeGlobal || !validConfigVersionID(versionID) {
		return ErrInvalidConfigVersion
	}
	return nil
}

func validateStoredConfigVersion(value ConfigVersion) error {
	if !validConfigVersionID(value.VersionID) ||
		value.Revision <= 0 ||
		value.Scope != configVersionScopeGlobal ||
		!validConfigVersionHash(value.ManifestHash) ||
		value.CreatedBy != configVersionCreatedBy ||
		value.CreatedAt.IsZero() {
		return ErrInvalidConfigVersion
	}
	return validateConfigVersionParams(ConfigVersionParams{
		Scope: value.Scope, Manifest: value.Manifest,
		ManifestHash: value.ManifestHash, CreatedBy: value.CreatedBy,
	})
}

func validateStoredConfigVersionSummary(value ConfigVersionSummary) error {
	if !validConfigVersionID(value.VersionID) ||
		value.Revision <= 0 ||
		value.Scope != configVersionScopeGlobal ||
		!validConfigVersionHash(value.ManifestHash) ||
		value.CreatedBy != configVersionCreatedBy ||
		value.CreatedAt.IsZero() {
		return ErrInvalidConfigVersion
	}
	return nil
}

func validConfigVersionID(value string) bool {
	if !strings.HasPrefix(value, "cfg_") {
		return false
	}
	value = strings.TrimPrefix(value, "cfg_")
	if len(value) != 16*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validConfigVersionHash(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func isConfigVersionUniqueConflict(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	switch pgErr.ConstraintName {
	case "config_versions_pkey", "config_versions_scope_hash_uq", "config_versions_revision_key":
		return true
	default:
		return false
	}
}
