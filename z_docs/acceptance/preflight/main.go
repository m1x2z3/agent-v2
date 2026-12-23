package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const (
	workerGroup       = "agent-v2:async-workers"
	publicationPrefix = "agent-v2:async-publication:"
)

type options struct {
	envFile string
	cleanup bool
}

func main() {
	opts, err := parseOptions()
	if err != nil {
		fatal(err)
	}
	if opts.cleanup {
		if err := cleanup(context.Background(), opts); err != nil {
			fatal(err)
		}
		return
	}
	if err := prepare(context.Background(), opts); err != nil {
		fatal(err)
	}
}

func parseOptions() (options, error) {
	flags := flag.NewFlagSet("week7-preflight", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	var opts options
	flags.StringVar(&opts.envFile, "env-file", "", "temporary acceptance environment file")
	flags.BoolVar(&opts.cleanup, "cleanup", false, "clean resources described by the sourced environment")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return options{}, err
	}
	if opts.envFile == "" {
		return options{}, errors.New("-env-file is required")
	}
	if flags.NArg() != 0 {
		return options{}, errors.New("positional arguments are not allowed")
	}
	return opts, nil
}

func prepare(ctx context.Context, opts options) error {
	dsn, err := requiredEnv("DATABASE_TEST_URL")
	if err != nil {
		return err
	}
	redisAddr, err := requiredEnv("REDIS_TEST_ADDR")
	if err != nil {
		return err
	}
	redisDB, err := redisDBEnv("REDIS_TEST_DB")
	if err != nil {
		return err
	}
	if err := validatePostgresURL(dsn); err != nil {
		return err
	}
	if err := validateLoopbackAddr(redisAddr, "REDIS_TEST_ADDR"); err != nil {
		return err
	}

	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	schema := "accept_w7_" + suffix
	stream := "agent-v2:accept:" + suffix + ":async-runs"
	consumer := "accept-w7-" + suffix

	adminCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(adminCtx, dsn)
	if err != nil {
		return errors.New("connect to DATABASE_TEST_URL failed")
	}
	// 先创建唯一 schema，后续服务和集成测试都通过 search_path 限定在这里。
	if _, err := conn.Exec(adminCtx, "create schema "+pgx.Identifier{schema}.Sanitize()); err != nil {
		_ = conn.Close(context.Background())
		return errors.New("create acceptance PostgreSQL schema failed")
	}
	resourcesReady := true
	defer func() {
		if resourcesReady {
			_ = cleanupResources(context.Background(), dsn, redisAddr, redisDB, schema, stream)
		}
	}()
	if err := conn.Close(adminCtx); err != nil {
		return errors.New("close acceptance PostgreSQL connection failed")
	}

	redisClient := newRedisClient(redisAddr, redisDB, strings.TrimSpace(os.Getenv("REDIS_TEST_PASSWORD")))
	defer redisClient.Close()
	if err := redisClient.Ping(adminCtx).Err(); err != nil {
		return errors.New("connect to REDIS_TEST_ADDR failed")
	}
	if err := redisClient.XGroupCreateMkStream(adminCtx, stream, workerGroup, "0").Err(); err != nil {
		return errors.New("create acceptance Redis consumer group failed")
	}
	if err := ensureConsumer(adminCtx, redisClient, stream, consumer); err != nil {
		return err
	}
	if err := verifyConsumer(adminCtx, redisClient, stream, consumer); err != nil {
		return err
	}

	acceptanceDSN, err := withSearchPath(dsn, schema)
	if err != nil {
		return err
	}
	values := map[string]string{
		"DATABASE_URL":       acceptanceDSN,
		"REDIS_ADDR":         redisAddr,
		"REDIS_DB":           strconv.Itoa(redisDB),
		"REDIS_STREAM":       stream,
		"ASYNC_WORKER_GROUP": workerGroup,
		"ASYNC_WORKER_NAME":  consumer,
		"ACCEPTANCE_SCHEMA":  schema,
	}
	if password := strings.TrimSpace(os.Getenv("REDIS_TEST_PASSWORD")); password != "" {
		values["REDIS_PASSWORD"] = password
	}
	if err := writeEnvFile(opts.envFile, values); err != nil {
		// 环境文件落盘失败时立即撤销刚创建的资源，避免留下无人管理的测试 schema。
		_ = cleanupResources(context.Background(), dsn, redisAddr, redisDB, schema, stream)
		return err
	}
	resourcesReady = false

	fmt.Printf("acceptance resources created: schema=%s stream=%s group=%s consumer=%s env_file=%s\n",
		schema, stream, workerGroup, consumer, filepath.Clean(opts.envFile))
	return nil
}

func cleanup(ctx context.Context, opts options) error {
	// 从已加载的临时环境中读取本次资源定位信息，拒绝凭默认值清理开发资源。
	schema := strings.TrimSpace(os.Getenv("ACCEPTANCE_SCHEMA"))
	stream := strings.TrimSpace(os.Getenv("REDIS_STREAM"))
	if schema == "" || stream == "" {
		return errors.New("ACCEPTANCE_SCHEMA and REDIS_STREAM must be loaded before cleanup")
	}
	dsn, err := requiredEnv("DATABASE_TEST_URL")
	if err != nil {
		return err
	}
	redisAddr, err := requiredEnv("REDIS_ADDR")
	if err != nil {
		return err
	}
	redisDB, err := redisDBEnv("REDIS_DB")
	if err != nil {
		return err
	}
	if err := validatePostgresURL(dsn); err != nil {
		return err
	}
	if err := validateLoopbackAddr(redisAddr, "REDIS_ADDR"); err != nil {
		return err
	}
	if err := cleanupResources(ctx, dsn, redisAddr, redisDB, schema, stream); err != nil {
		return err
	}
	fmt.Printf("acceptance resources cleaned: schema=%s stream=%s env_file=%s\n",
		schema, stream, filepath.Clean(opts.envFile))
	return nil
}

func cleanupResources(ctx context.Context, dsn, redisAddr string, redisDB int, schema, stream string) error {
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// 先清理数据库 schema，再清理 Redis 的唯一 Stream 和发布标记。
	if err := dropSchema(cleanupCtx, dsn, schema); err != nil {
		return err
	}

	redisClient := newRedisClient(redisAddr, redisDB, acceptanceRedisPassword())
	defer redisClient.Close()
	if err := deletePublicationMarkers(cleanupCtx, redisClient); err != nil {
		return err
	}
	if err := redisClient.Del(cleanupCtx, stream).Err(); err != nil {
		return errors.New("delete acceptance Redis stream failed")
	}
	return nil
}

func dropSchema(ctx context.Context, dsn, schema string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return errors.New("connect to DATABASE_TEST_URL for schema cleanup failed")
	}
	_, execErr := conn.Exec(ctx, "drop schema "+pgx.Identifier{schema}.Sanitize()+" cascade")
	closeErr := conn.Close(ctx)
	if execErr != nil {
		return errors.New("drop acceptance PostgreSQL schema failed")
	}
	if closeErr != nil {
		return errors.New("close acceptance PostgreSQL cleanup connection failed")
	}
	return nil
}

func ensureConsumer(ctx context.Context, client *redis.Client, stream, consumer string) error {
	// 用一条临时消息触发 Consumer 创建，再确认并删除它，避免空 Stream 的 Redis 版本差异。
	id, err := client.XAdd(ctx, &redis.XAddArgs{
		Stream: stream,
		Values: map[string]any{"acceptance": "probe"},
	}).Result()
	if err != nil {
		return errors.New("write acceptance Redis probe entry failed")
	}
	_, err = client.Do(ctx, "XREADGROUP", "GROUP", workerGroup, consumer,
		"COUNT", 1, "STREAMS", stream, ">").Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return errors.New("create acceptance Redis consumer failed")
	}
	acked, err := client.XAck(ctx, stream, workerGroup, id).Result()
	if err != nil || acked != 1 {
		return errors.New("acknowledge acceptance Redis probe entry failed")
	}
	if err := client.XDel(ctx, stream, id).Err(); err != nil {
		return errors.New("delete acceptance Redis probe entry failed")
	}
	return nil
}

func verifyConsumer(ctx context.Context, client *redis.Client, stream, consumer string) error {
	groups, err := client.XInfoGroups(ctx, stream).Result()
	if err != nil || len(groups) != 1 || groups[0].Name != workerGroup {
		return errors.New("acceptance Redis consumer group verification failed")
	}
	consumers, err := client.XInfoConsumers(ctx, stream, workerGroup).Result()
	if err != nil {
		return errors.New("read acceptance Redis consumers failed")
	}
	for _, item := range consumers {
		if item.Name == consumer {
			return nil
		}
	}
	return errors.New("acceptance Redis consumer verification failed")
}

func deletePublicationMarkers(ctx context.Context, client *redis.Client) error {
	var cursor uint64
	for {
		keys, next, err := client.Scan(ctx, cursor, publicationPrefix+"*", 100).Result()
		if err != nil {
			return errors.New("scan acceptance Redis publication markers failed")
		}
		if len(keys) > 0 {
			if err := client.Del(ctx, keys...).Err(); err != nil {
				return errors.New("delete acceptance Redis publication markers failed")
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}

func newRedisClient(addr string, db int, password string) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         addr,
		Password:     password,
		DB:           db,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
}

func acceptanceRedisPassword() string {
	if password := strings.TrimSpace(os.Getenv("REDIS_TEST_PASSWORD")); password != "" {
		return password
	}
	return strings.TrimSpace(os.Getenv("REDIS_PASSWORD"))
}

func writeEnvFile(path string, values map[string]string) error {
	// 目录和文件都限制为当前用户可访问，避免 DSN 或 Redis 密码进入共享文件。
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return errors.New("create acceptance environment directory failed")
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".week7-env-*")
	if err != nil {
		return errors.New("create acceptance environment file failed")
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return errors.New("protect acceptance environment file failed")
	}
	for _, key := range []string{
		"DATABASE_URL", "REDIS_ADDR", "REDIS_DB", "REDIS_STREAM",
		"ASYNC_WORKER_GROUP", "ASYNC_WORKER_NAME", "ACCEPTANCE_SCHEMA", "REDIS_PASSWORD",
	} {
		value, ok := values[key]
		if !ok {
			continue
		}
		if _, err := fmt.Fprintf(temp, "export %s=%s\n", key, shellQuote(value)); err != nil {
			_ = temp.Close()
			return errors.New("write acceptance environment file failed")
		}
	}
	if err := temp.Close(); err != nil {
		return errors.New("close acceptance environment file failed")
	}
	// 采用同目录原子替换，避免其他进程读到半份环境配置。
	if err := os.Rename(tempName, path); err != nil {
		return errors.New("install acceptance environment file failed")
	}
	return nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func withSearchPath(raw, schema string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		return "", errors.New("DATABASE_TEST_URL must be a PostgreSQL URL")
	}
	query := parsed.Query()
	if query.Get("search_path") != "" {
		return "", errors.New("DATABASE_TEST_URL must not preset search_path")
	}
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func validatePostgresURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") ||
		parsed.Hostname() == "" || !isLoopbackHost(parsed.Hostname()) || parsed.Fragment != "" {
		return errors.New("DATABASE_TEST_URL must be a loopback PostgreSQL URL")
	}
	for key := range parsed.Query() {
		if key != "sslmode" && key != "connect_timeout" {
			return errors.New("DATABASE_TEST_URL contains an unsupported query parameter")
		}
	}
	return nil
}

func validateLoopbackAddr(raw, name string) error {
	host, port, err := net.SplitHostPort(raw)
	if err != nil || !isLoopbackHost(host) {
		return fmt.Errorf("%s must be a loopback host and numeric port", name)
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return fmt.Errorf("%s must use a port between 1 and 65535", name)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func redisDBEnv(name string) (int, error) {
	raw, err := requiredEnv(name)
	if err != nil {
		return 0, err
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 || value > 15 {
		return 0, fmt.Errorf("%s must be between 0 and 15", name)
	}
	return value, nil
}

func requiredEnv(name string) (string, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return "", fmt.Errorf("%s must be set", name)
	}
	return value, nil
}

func randomSuffix() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", errors.New("generate acceptance resource suffix failed")
	}
	return hex.EncodeToString(raw), nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "week7-preflight:", err)
	os.Exit(1)
}
