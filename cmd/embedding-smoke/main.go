// Command embedding-smoke 验证本地向量生成，可显式开启 PostgreSQL 临时表验证。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
	"time"

	"agent-v2/internal/config"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func main() {
	// 中断信号传递给整次调用，模型检查和向量生成不会各自重新开始计时。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		// 只输出受控错误，不打印配置、原始上游错误或输入文本。
		fmt.Fprintln(os.Stderr, "embedding-smoke:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, output io.Writer) error {
	// 不使用默认 flag 输出，避免解析错误回显用户传入的敏感参数。
	flags := flag.NewFlagSet("embedding-smoke", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	checkDB := flags.Bool("check-db", false, "验证 PostgreSQL 临时向量表")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("invalid arguments; only -check-db is supported")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if *checkDB {
		// 在调用模型前拒绝非法数据库地址，但默认模式完全不解析或连接数据库。
		if _, err := parseDatabaseConfig(cfg.Database.DSN); err != nil {
			return err
		}
	}
	client, err := embedding.NewClient(cfg.Embedding)
	if err != nil {
		return err
	}

	// 固定使用非敏感示例，不从参数或文件读取用户内容，也不调用云端对话模型。
	batch, err := client.Embed(ctx, []string{
		"数据库事务确保一组写入全部成功或全部回滚。",
		"重置密码需要验证账户身份。",
	})
	if err != nil {
		return err
	}

	if *checkDB {
		if _, err := checkDatabase(ctx, cfg.Database, batch); err != nil {
			return err
		}
	}
	// 成功只报告安全统计；不能把完整向量、输入文本或配置值写入终端。
	summary := fmt.Sprintf("embedding_ok vectors=%d dimensions=%d\n", len(batch.Vectors), batch.Dimensions)
	if *checkDB {
		summary += "pgvector_ok temporary_table_cleaned=true\n"
	}
	if _, err := io.WriteString(output, summary); err != nil {
		return errors.New("cannot write verification summary")
	}
	return nil
}

// parseDatabaseConfig 限制目标地址及可覆盖参数，防止 host、service、options 等绕过本机边界。
func parseDatabaseConfig(dsn string) (*pgx.ConnConfig, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Opaque != "" || strings.Contains(dsn, "#") || u.Path == "" || u.Path == "/" {
		return nil, errors.New("database check requires a PostgreSQL URL with a database name")
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		return nil, errors.New("database check requires a loopback host")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("database check has invalid URL parameters")
	}
	for key, values := range query {
		if (key != "sslmode" && key != "connect_timeout") || len(values) != 1 {
			return nil, errors.New("database check only allows sslmode/connect_timeout parameters")
		}
	}
	// pgx 会读取 PGSERVICE；禁止其引入额外连接配置或读取服务文件。
	if os.Getenv("PGSERVICE") != "" {
		return nil, errors.New("database check requires PGSERVICE to be unset")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("database check configuration is invalid")
	}
	if cfg.Host != u.Hostname() {
		return nil, errors.New("database check resolved an unexpected host")
	}
	for _, fallback := range cfg.Fallbacks {
		if fallback.Host != u.Hostname() {
			return nil, errors.New("database check resolved an unexpected fallback host")
		}
	}
	// 忽略 PGOPTIONS 等继承的会话参数，SQL 始终显式指定 public 或 pg_temp。
	cfg.RuntimeParams = map[string]string{}
	return cfg, nil
}

type databaseResult struct {
	order     []int
	distances []float64
}

// checkDatabase 只创建连接私有的临时表，不执行应用迁移，不安装或删除全局扩展。
func checkDatabase(ctx context.Context, cfg store.Config, batch embedding.Batch) (result databaseResult, retErr error) {
	if cfg.Timeout <= 0 || batch.Dimensions <= 0 || len(batch.Vectors) == 0 {
		return result, errors.New("database check requires a positive timeout and a nonempty vector batch")
	}
	connCfg, err := parseDatabaseConfig(cfg.DSN)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		return result, databaseError(ctx, "connect", err)
	}
	defer func() {
		// 主调用取消后仍用独立的有界 Context 关闭连接，不能把临时资源清理一起取消。
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := conn.Close(cleanupCtx); err != nil {
			retErr = errors.Join(retErr, databaseError(cleanupCtx, "close connection", err))
		}
	}()
	var version, schema string
	if err := conn.QueryRow(ctx, `SELECT e.extversion, n.nspname
		FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace
		WHERE e.extname='vector'`).Scan(&version, &schema); err != nil {
		return result, databaseError(ctx, "read vector extension", err)
	}
	if version != "0.8.7" || schema != "public" {
		return result, errors.New("database check requires vector 0.8.7 in public")
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return result, databaseError(ctx, "begin temporary probe", err)
	}
	defer func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			retErr = errors.Join(retErr, databaseError(cleanupCtx, "rollback temporary probe", err))
			return
		}
		// 明确核对回滚已删除本次临时表；检查失败不能仍输出成功摘要。
		var cleaned bool
		if err := conn.QueryRow(cleanupCtx,
			`SELECT to_regclass('pg_temp.embedding_smoke_vectors') IS NULL`).Scan(&cleaned); err != nil {
			retErr = errors.Join(retErr, databaseError(cleanupCtx, "verify temporary cleanup", err))
		} else if !cleaned {
			retErr = errors.Join(retErr, errors.New("database check temporary table was not cleaned"))
		}
	}()
	result, err = probeVectors(ctx, tx, batch)
	return result, err
}

// probeVectors 使用同一个事务完成写入、逐条往返校验和到首条向量的余弦距离排序。
func probeVectors(ctx context.Context, tx pgx.Tx, batch embedding.Batch) (databaseResult, error) {
	var result databaseResult
	// DDL 中只有已检查为正数的维度；所有向量值通过 pgx 的 real[] 参数编码。
	if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE TEMP TABLE embedding_smoke_vectors
		(id integer PRIMARY KEY, embedding public.vector(%d) NOT NULL) ON COMMIT DROP`, batch.Dimensions)); err != nil {
		return result, databaseError(ctx, "create temporary table", err)
	}
	for i, vector := range batch.Vectors {
		if _, err := tx.Exec(ctx, `INSERT INTO pg_temp.embedding_smoke_vectors VALUES ($1,$2::real[]::public.vector)`,
			i+1, vector); err != nil {
			return result, databaseError(ctx, "insert temporary vector", err)
		}
	}
	rows, err := tx.Query(ctx, `SELECT id, embedding::real[], public.vector_dims(embedding),
		embedding OPERATOR(public.<=>) embedding
		FROM pg_temp.embedding_smoke_vectors ORDER BY id`)
	if err != nil {
		return result, databaseError(ctx, "read temporary vectors", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id, dimensions int
		var vector []float32
		var distance float64
		if err := rows.Scan(&id, &vector, &dimensions, &distance); err != nil {
			return result, databaseError(ctx, "decode temporary vector", err)
		}
		if count >= len(batch.Vectors) || id != count+1 || dimensions != batch.Dimensions ||
			!reflect.DeepEqual(vector, batch.Vectors[count]) ||
			math.IsNaN(distance) || math.IsInf(distance, 0) || math.Abs(distance) > 1e-6 {
			return result, errors.New("database check vector round trip or self-distance failed")
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return result, databaseError(ctx, "read temporary vectors", err)
	}
	if count != len(batch.Vectors) {
		return result, errors.New("database check vector count mismatch")
	}
	rows, err = tx.Query(ctx, `SELECT id, embedding OPERATOR(public.<=>) $1::real[]::public.vector AS distance
		FROM pg_temp.embedding_smoke_vectors ORDER BY distance, id`, batch.Vectors[0])
	if err != nil {
		return result, databaseError(ctx, "rank temporary vectors", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var distance float64
		if err := rows.Scan(&id, &distance); err != nil {
			return result, databaseError(ctx, "decode vector distance", err)
		}
		if math.IsNaN(distance) || math.IsInf(distance, 0) {
			return result, errors.New("database check distance is not finite")
		}
		result.order = append(result.order, id)
		result.distances = append(result.distances, distance)
	}
	if err := rows.Err(); err != nil {
		return result, databaseError(ctx, "rank temporary vectors", err)
	}
	if len(result.order) != count {
		return result, errors.New("database check ranking count mismatch")
	}
	return result, nil
}

// databaseError 保留操作和 SQLSTATE，舍弃可能包含 DSN、向量或服务器原文的错误文本。
func databaseError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("database check: %s: %w", operation, ctx.Err())
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("database check: %s: required row is missing", operation)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// 只接受标准长度的 ASCII SQLSTATE，不能回显任意服务器字段。
		if len(pgErr.Code) == 5 && strings.IndexFunc(pgErr.Code, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z')
		}) == -1 {
			return fmt.Errorf("database check: %s failed (SQLSTATE %s)", operation, pgErr.Code)
		}
	}
	return fmt.Errorf("database check: %s failed", operation)
}
