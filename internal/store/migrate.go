package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationFS 把 SQL 迁移打进二进制，运行时不依赖当前工作目录。
//
//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// migrationFS 返回迁移目录本身（去掉 embed 的 migrations/ 前缀），
// 否则 loadMigrations 在根目录只会看到一个子目录并跳过全部迁移。
func migrationFS() (fs.FS, error) {
	return fs.Sub(embeddedMigrations, "migrations")
}

// migrateLockKey 是迁移事务使用的 advisory lock 键。
//
// 必须是固定常量：目的是让同一数据库上的并发迁移串行执行，不能从 DSN
// 或随机值生成。
const migrateLockKey int64 = 0x6167656e745f7632

// migrationTableDDL 创建迁移版本表；重复执行安全。
const migrationTableDDL = `create table if not exists schema_migrations (
	version    bigint      primary key,
	name       text        not null,
	checksum   text        not null,
	applied_at timestamptz not null default now()
)`

// migrationNamePattern 要求文件名形如 0001_core.sql。
var migrationNamePattern = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// migration 是一个已校验的迁移文件。
type migration struct {
	version  int64
	name     string
	checksum string
	sql      string
}

// Migrate 把嵌入的未应用迁移按版本号升序执行。
func (s *Store) Migrate(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("store: migrate requires an opened store")
	}
	files, err := migrationFS()
	if err != nil {
		return errors.New("store: cannot read embedded migrations")
	}
	return migrate(ctx, s.pool, s.timeout, files)
}

// migrate 是 Migrate 的包内实现，便于用 fstest.MapFS 做确定性测试。
func migrate(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration, files fs.FS) error {
	if pool == nil {
		return errors.New("store: migrate requires a connection pool")
	}
	if timeout <= 0 {
		return errors.New("store: migrate requires a positive timeout")
	}

	migrations, err := loadMigrations(files)
	if err != nil {
		return err
	}

	migrateCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := pool.Acquire(migrateCtx)
	if err != nil {
		if ctxErr := migrateCtx.Err(); ctxErr != nil {
			return fmt.Errorf("store: migrate: %w", ctxErr)
		}
		return errors.New("store: cannot acquire a connection for migration")
	}
	defer conn.Release()

	if err := ensureMigrationTable(migrateCtx, conn.Conn()); err != nil {
		return err
	}

	for _, item := range migrations {
		if err := applyMigration(migrateCtx, conn.Conn(), item); err != nil {
			return err
		}
	}
	return nil
}

// ensureMigrationTable 在 advisory lock 保护下创建版本表。
func ensureMigrationTable(ctx context.Context, conn *pgx.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return migrationError(ctx, "cannot begin migration setup")
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock($1)", migrateLockKey); err != nil {
		return migrationError(ctx, "cannot acquire the migration lock")
	}
	if _, err := tx.Exec(ctx, migrationTableDDL); err != nil {
		return migrationError(ctx, "cannot create schema_migrations")
	}
	if err := tx.Commit(ctx); err != nil {
		return migrationError(ctx, "cannot commit migration setup")
	}
	return nil
}

// applyMigration 在一个事务里完成版本检查、DDL 执行和版本记录。
func applyMigration(ctx context.Context, conn *pgx.Conn, item migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return migrationError(ctx, "cannot begin migration "+item.name)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// 每个迁移事务先拿锁，保证并发迁移时「检查 + 执行 + 记录」是原子的。
	if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock($1)", migrateLockKey); err != nil {
		return migrationError(ctx, "cannot acquire the migration lock")
	}

	var appliedName, appliedChecksum string
	err = tx.QueryRow(ctx,
		"select name, checksum from schema_migrations where version = $1", item.version,
	).Scan(&appliedName, &appliedChecksum)

	switch {
	case err == nil:
		if appliedName != item.name || appliedChecksum != item.checksum {
			return fmt.Errorf("store: migration %s was modified after being applied", item.name)
		}
		// 已应用且一致：回滚空事务后继续。
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		// 尚未应用，继续执行。
	default:
		return migrationError(ctx, "cannot read applied migrations")
	}

	// 刻意不带参数：pgx 在「无参数」时总是走 simple protocol，单个文件里的
	// 多条语句才能被 PostgreSQL 接受。若将来要传参数，必须先把 SQL 拆成
	// 单语句，否则扩展协议会拒绝多语句（cannot insert multiple commands）。
	if _, err := tx.Exec(ctx, item.sql); err != nil {
		// 只放行已知的扩展前提错误；不把其他 PostgreSQL 错误正文写入启动日志。
		var pgErr *pgconn.PgError
		if item.name == "0002_documents.sql" && errors.As(err, &pgErr) &&
			pgErr.Code == "55000" && pgErr.Message == "documents require vector 0.8.7 in public" {
			return errors.New("store: migration 0002_documents.sql requires vector 0.8.7 in public")
		}
		return migrationError(ctx, "migration "+item.name+" failed")
	}
	if _, err := tx.Exec(ctx,
		"insert into schema_migrations (version, name, checksum) values ($1, $2, $3)",
		item.version, item.name, item.checksum,
	); err != nil {
		return migrationError(ctx, "cannot record migration "+item.name)
	}
	if err := tx.Commit(ctx); err != nil {
		return migrationError(ctx, "cannot commit migration "+item.name)
	}
	return nil
}

// migrationError 在操作失败时保留 Context 分类，其余情况返回固定描述。
func migrationError(ctx context.Context, detail string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("store: %s: %w", detail, ctxErr)
	}
	return errors.New("store: " + detail)
}

// loadMigrations 读取并校验迁移目录。
//
// 规则：只认 *.sql；文件名必须是 0001_core.sql 形式；版本唯一且大于 0；
// SQL 去空白后不能为空。
func loadMigrations(files fs.FS) ([]migration, error) {
	if files == nil {
		return nil, errors.New("store: migrate requires a migration filesystem")
	}

	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, errors.New("store: cannot read the migrations directory")
	}

	var migrations []migration
	seen := make(map[int64]string, len(entries))

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}

		version, err := parseMigrationName(name)
		if err != nil {
			return nil, err
		}
		if previous, ok := seen[version]; ok {
			return nil, fmt.Errorf("store: duplicate migration version %d (%s and %s)", version, previous, name)
		}
		seen[version] = name

		content, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, fmt.Errorf("store: cannot read migration %s", name)
		}
		sql := strings.TrimSpace(string(content))
		if sql == "" {
			return nil, fmt.Errorf("store: migration %s is empty", name)
		}

		sum := sha256.Sum256(content)
		migrations = append(migrations, migration{
			version:  version,
			name:     name,
			checksum: hex.EncodeToString(sum[:]),
			sql:      sql,
		})
	}

	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })
	return migrations, nil
}

// parseMigrationName 从 0001_core.sql 中解析出 1。
func parseMigrationName(name string) (int64, error) {
	match := migrationNamePattern.FindStringSubmatch(name)
	if match == nil {
		return 0, fmt.Errorf("store: migration %q must be named <0001>_<name>.sql", name)
	}

	version, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("store: migration %q has an invalid version", name)
	}
	return version, nil
}
