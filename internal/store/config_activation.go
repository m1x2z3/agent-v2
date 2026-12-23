package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	configActivationCreatedBy       = "config-admin"
	configActivationLockKey   int64 = 0x636f6e6669675f61
)

var (
	// ErrConfigActivationNotFound 表示当前作用域尚未激活任何配置版本。
	ErrConfigActivationNotFound = errors.New("store: config activation not found")
	// ErrInvalidConfigActivation 表示激活请求不满足固定作用域或维护者契约。
	ErrInvalidConfigActivation = errors.New("store: invalid config activation")
)

// ConfigActivationParams 是激活或回滚配置版本的可信维护参数。
type ConfigActivationParams struct {
	Scope     string
	VersionID string
	CreatedBy string
}

// ConfigActivation 是当前配置指针的安全投影。
type ConfigActivation struct {
	Scope        string
	VersionID    string
	Revision     int64
	ManifestHash string
	ActivatedAt  time.Time
	ActivatedBy  string
}

// RunConfigSnapshot 是 Run 创建时固定的配置版本和实际模型名。
type RunConfigSnapshot struct {
	VersionID    string
	Revision     int64
	ManifestHash string
	Model        string
}

func (RunConfigSnapshot) String() string {
	return "store.RunConfigSnapshot{redacted}"
}

func (RunConfigSnapshot) GoString() string {
	return "store.RunConfigSnapshot{redacted}"
}

func (ConfigActivationParams) String() string {
	return "store.ConfigActivationParams{redacted}"
}

func (ConfigActivationParams) GoString() string {
	return "store.ConfigActivationParams{redacted}"
}

func (ConfigActivation) String() string {
	return "store.ConfigActivation{redacted}"
}

func (ConfigActivation) GoString() string {
	return "store.ConfigActivation{redacted}"
}

// GetConfigActivation 读取指定作用域的当前配置指针，不读取 Manifest 正文。
func (s *Store) GetConfigActivation(ctx context.Context, scope string) (ConfigActivation, error) {
	if err := validateConfigActivationScope(scope); err != nil {
		return ConfigActivation{}, err
	}
	if ctx == nil {
		return ConfigActivation{}, errors.New("store: get config activation requires a context")
	}
	if err := ctx.Err(); err != nil {
		return ConfigActivation{}, fmt.Errorf("store: get config activation: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return ConfigActivation{}, errors.New("store: get config activation failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var out ConfigActivation
	err := s.pool.QueryRow(opCtx, `
		select scope, version_id, revision, manifest_hash, activated_at, activated_by
		from config_activation
		where scope = $1`,
		scope,
	).Scan(&out.Scope, &out.VersionID, &out.Revision, &out.ManifestHash,
		&out.ActivatedAt, &out.ActivatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfigActivation{}, ErrConfigActivationNotFound
	}
	if err != nil {
		if opCtx.Err() != nil {
			return ConfigActivation{}, fmt.Errorf("store: get config activation: %w", opCtx.Err())
		}
		return ConfigActivation{}, errors.New("store: get config activation failed")
	}
	if err := validateStoredConfigActivation(out); err != nil {
		return ConfigActivation{}, err
	}
	return out, nil
}

// GetActiveConfigVersion 读取当前指针及其不可变 Manifest。
func (s *Store) GetActiveConfigVersion(ctx context.Context, scope string) (ConfigVersion, error) {
	if err := validateConfigActivationScope(scope); err != nil {
		return ConfigVersion{}, err
	}
	if ctx == nil {
		return ConfigVersion{}, errors.New("store: get active config version requires a context")
	}
	if err := ctx.Err(); err != nil {
		return ConfigVersion{}, fmt.Errorf("store: get active config version: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return ConfigVersion{}, errors.New("store: get active config version failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var out ConfigVersion
	err := s.pool.QueryRow(opCtx, `
		select v.version_id, v.revision, v.scope, v.manifest, v.manifest_hash,
		       v.created_at, v.created_by
		from config_activation a
		join config_versions v
		  on v.scope = a.scope and v.version_id = a.version_id
		where a.scope = $1`,
		scope,
	).Scan(&out.VersionID, &out.Revision, &out.Scope, &out.Manifest,
		&out.ManifestHash, &out.CreatedAt, &out.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfigVersion{}, ErrConfigActivationNotFound
	}
	if err != nil {
		if opCtx.Err() != nil {
			return ConfigVersion{}, fmt.Errorf("store: get active config version: %w", opCtx.Err())
		}
		return ConfigVersion{}, errors.New("store: get active config version failed")
	}
	if err := validateStoredConfigVersion(out); err != nil {
		return ConfigVersion{}, err
	}
	return out, nil
}

// ActivateConfigVersion 原子替换当前配置指针；目标已是当前版本时保持幂等。
func (s *Store) ActivateConfigVersion(ctx context.Context, params ConfigActivationParams) (out ConfigActivation, retErr error) {
	if err := validateConfigActivationParams(params); err != nil {
		return ConfigActivation{}, err
	}
	if ctx == nil {
		return ConfigActivation{}, errors.New("store: activate config version requires a context")
	}
	if err := ctx.Err(); err != nil {
		return ConfigActivation{}, fmt.Errorf("store: activate config version: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return ConfigActivation{}, errors.New("store: activate config version failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ConfigActivation{}, storeOpError(opCtx, "begin activate config version")
	}
	defer func() {
		if rollbackErr := rollbackTeamMemberTx(tx, "activate config version"); rollbackErr != nil {
			out = ConfigActivation{}
			retErr = errors.Join(retErr, rollbackErr)
		}
	}()

	// 激活和新 Run 创建共用事务级锁；即使当前没有指针行，也能串行化首次激活与创建。
	if _, err := tx.Exec(opCtx, "select pg_advisory_xact_lock($1)", configActivationLockKey); err != nil {
		return ConfigActivation{}, storeOpError(opCtx, "lock config activation")
	}

	var target ConfigActivation
	err = tx.QueryRow(opCtx, `
		select scope, version_id, revision, manifest_hash
		from config_versions
		where scope = $1 and version_id = $2
		for update`,
		params.Scope, params.VersionID,
	).Scan(&target.Scope, &target.VersionID, &target.Revision, &target.ManifestHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConfigActivation{}, ErrConfigVersionNotFound
	}
	if err != nil {
		return ConfigActivation{}, storeOpError(opCtx, "activate config version")
	}

	// 锁住当前指针后再比较，确保并发 activate 不会互相覆盖成不完整的版本绑定。
	var current ConfigActivation
	err = tx.QueryRow(opCtx, `
		select scope, version_id, revision, manifest_hash, activated_at, activated_by
		from config_activation
		where scope = $1
		for update`,
		params.Scope,
	).Scan(&current.Scope, &current.VersionID, &current.Revision, &current.ManifestHash,
		&current.ActivatedAt, &current.ActivatedBy)
	if err == nil {
		if err := validateStoredConfigActivation(current); err != nil {
			return ConfigActivation{}, err
		}
		if current.VersionID == target.VersionID &&
			current.Revision == target.Revision &&
			current.ManifestHash == target.ManifestHash {
			return current, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ConfigActivation{}, storeOpError(opCtx, "activate config version")
	}

	err = tx.QueryRow(opCtx, `
		insert into config_activation (scope, version_id, revision, manifest_hash, activated_by)
		values ($1, $2, $3, $4, $5)
		on conflict (scope) do update set
			version_id = excluded.version_id,
			revision = excluded.revision,
			manifest_hash = excluded.manifest_hash,
			activated_at = clock_timestamp(),
			activated_by = excluded.activated_by
		returning scope, version_id, revision, manifest_hash, activated_at, activated_by`,
		target.Scope, target.VersionID, target.Revision, target.ManifestHash, params.CreatedBy,
	).Scan(&out.Scope, &out.VersionID, &out.Revision, &out.ManifestHash,
		&out.ActivatedAt, &out.ActivatedBy)
	if err != nil {
		if opCtx.Err() != nil {
			return ConfigActivation{}, fmt.Errorf("store: activate config version: %w", opCtx.Err())
		}
		return ConfigActivation{}, errors.New("store: activate config version failed")
	}
	if err := validateStoredConfigActivation(out); err != nil {
		return ConfigActivation{}, err
	}
	if err := opCtx.Err(); err != nil {
		return ConfigActivation{}, err
	}
	if err := tx.Commit(opCtx); err != nil {
		return ConfigActivation{}, createIssueError(opCtx, "commit config activation", err)
	}
	return out, nil
}

func loadRunConfigSnapshotTx(ctx context.Context, tx pgx.Tx) (RunConfigSnapshot, error) {
	// 与激活命令共用同一事务锁，保证读取到的指针不会在 Run 写入前切换。
	if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock($1)", configActivationLockKey); err != nil {
		return RunConfigSnapshot{}, storeOpError(ctx, "lock config activation")
	}

	var snapshot RunConfigSnapshot
	err := tx.QueryRow(ctx, `
		select v.version_id, v.revision, v.manifest_hash, v.manifest->'model'->>'name'
		from config_activation a
		join config_versions v
		  on v.scope = a.scope and v.version_id = a.version_id
		where a.scope = $1
		for update of a, v`,
		configVersionScopeGlobal,
	).Scan(&snapshot.VersionID, &snapshot.Revision, &snapshot.ManifestHash, &snapshot.Model)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunConfigSnapshot{}, ErrConfigActivationNotFound
	}
	if err != nil {
		return RunConfigSnapshot{}, storeOpError(ctx, "read active config version")
	}
	if err := validateRunConfigSnapshot(snapshot); err != nil {
		return RunConfigSnapshot{}, err
	}
	return snapshot, nil
}

func validateRunConfigSnapshot(value RunConfigSnapshot) error {
	if !validConfigVersionID(value.VersionID) ||
		value.Revision <= 0 ||
		!validConfigVersionHash(value.ManifestHash) ||
		value.Model == "" ||
		!validText(value.Model) {
		return ErrInvalidConfigActivation
	}
	return nil
}

func validateConfigActivationParams(params ConfigActivationParams) error {
	if err := validateConfigActivationScope(params.Scope); err != nil {
		return err
	}
	if !validConfigVersionID(params.VersionID) || params.CreatedBy != configActivationCreatedBy {
		return ErrInvalidConfigActivation
	}
	return nil
}

func validateConfigActivationScope(scope string) error {
	if strings.TrimSpace(scope) != configVersionScopeGlobal {
		return ErrInvalidConfigActivation
	}
	return nil
}

func validateStoredConfigActivation(value ConfigActivation) error {
	if validateConfigActivationScope(value.Scope) != nil ||
		!validConfigVersionID(value.VersionID) ||
		value.Revision <= 0 ||
		!validConfigVersionHash(value.ManifestHash) ||
		value.ActivatedAt.IsZero() ||
		value.ActivatedBy != configActivationCreatedBy {
		return ErrInvalidConfigActivation
	}
	return nil
}
