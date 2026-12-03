package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/embedding"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

// vectorTestConfig 只在显式启用时连接数据库；启用后缺配置或缺扩展必须失败，不能 Skip。
func vectorTestConfig(t *testing.T) store.Config {
	t.Helper()
	if os.Getenv("PGVECTOR_TEST") != "1" {
		t.Skip("PGVECTOR_TEST=1 is not set; real pgvector verification not run")
	}
	dsn := strings.TrimSpace(os.Getenv("DATABASE_TEST_URL"))
	if dsn == "" {
		t.Fatal("PGVECTOR_TEST=1 requires DATABASE_TEST_URL")
	}
	if _, err := parseDatabaseConfig(dsn); err != nil {
		t.Fatal(err)
	}
	return store.Config{DSN: dsn, Timeout: 10 * time.Second, MaxConns: 1}
}

func deterministicBatch() embedding.Batch {
	vectors := make([][]float32, 3)
	for i := range vectors {
		vectors[i] = make([]float32, 1024)
	}
	// 相同、正交、相反方向到首条向量的余弦距离应依次为 0、1、2。
	vectors[0][0], vectors[1][1], vectors[2][0] = 1, 1, -1
	return embedding.Batch{Vectors: vectors, Dimensions: 1024}
}

func openVectorTestConnection(t *testing.T, cfg store.Config) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()
	parsed, err := parseDatabaseConfig(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ConnectConfig(ctx, parsed)
	if err != nil {
		t.Fatal(databaseError(ctx, "connect test observer", err))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
		defer cancel()
		if err := conn.Close(ctx); err != nil {
			t.Error(databaseError(ctx, "close test observer", err))
		}
	})
	return conn
}

func TestPgvectorRoundTripAndRanking(t *testing.T) {
	cfg := vectorTestConfig(t)
	got, err := checkDatabase(context.Background(), cfg, deterministicBatch())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.order, []int{1, 2, 3}) || len(got.distances) != 3 {
		t.Fatal("unexpected vector ranking")
	}
	for i, distance := range got.distances {
		if math.Abs(distance-float64(i)) > 1e-6 {
			t.Fatal("cosine distance differs from expected 0/1/2")
		}
	}
}

func TestPgvectorFailureCleanup(t *testing.T) {
	cfg := vectorTestConfig(t)
	conn := openVectorTestConnection(t, cfg)
	for _, mode := range []string{"dimension", "zero", "canceled", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
			defer cancel()
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(databaseError(ctx, "begin test", err))
			}
			defer func() {
				cleanupCtx, stop := context.WithTimeout(context.Background(), cfg.Timeout)
				defer stop()
				if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
					t.Error(databaseError(cleanupCtx, "rollback test", err))
				}
			}()
			batch := deterministicBatch()
			probeCtx := ctx
			switch mode {
			case "dimension":
				batch.Vectors[1] = []float32{1, 0}
			case "zero":
				batch.Vectors[1][1] = 0
			case "canceled", "deadline":
				// 先留下同事务临时对象，再取消探针，验证失败不会阻止独立 Context 回滚。
				if _, err := tx.Exec(ctx, "CREATE TEMP TABLE embedding_smoke_cleanup_marker(id int)"); err != nil {
					t.Fatal(databaseError(ctx, "create cleanup marker", err))
				}
				if mode == "canceled" {
					canceled, stop := context.WithCancel(ctx)
					stop()
					probeCtx = canceled
				} else {
					expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
					defer stop()
					probeCtx = expired
				}
			}
			_, err = probeVectors(probeCtx, tx, batch)
			if err == nil {
				t.Fatal("invalid vector or canceled probe unexpectedly passed")
			}
			if mode == "dimension" && !strings.Contains(err.Error(), "SQLSTATE 22000") {
				t.Fatalf("dimension rejection lost SQLSTATE: %v", err)
			}
			if mode == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation cause was lost")
			}
			if mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("deadline cause was lost")
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(databaseError(ctx, "rollback failed probe", err))
			}
			var cleaned bool
			if err := conn.QueryRow(ctx, `SELECT
				to_regclass('pg_temp.embedding_smoke_vectors') IS NULL
				AND to_regclass('pg_temp.embedding_smoke_cleanup_marker') IS NULL`).Scan(&cleaned); err != nil || !cleaned {
				t.Fatal("failed probe left temporary objects")
			}
		})
	}
}

func TestPgvectorCheckDatabaseFailureAndRetry(t *testing.T) {
	cfg := vectorTestConfig(t)
	batch := deterministicBatch()
	batch.Vectors[1] = []float32{1, 0}
	if _, err := checkDatabase(context.Background(), cfg, batch); err == nil ||
		!strings.Contains(err.Error(), "SQLSTATE 22000") {
		t.Fatal("database check must reject the wrong dimension")
	}
	// 用新连接重跑，确认前次失败不影响后续验收，也不修改全局扩展。
	if _, err := checkDatabase(context.Background(), cfg, deterministicBatch()); err != nil {
		t.Fatal(err)
	}
}

func TestPgvectorSmokeWithFakeModel(t *testing.T) {
	cfg := vectorTestConfig(t)
	server, calls := fakeOllama(t, "success")
	isolateConfig(t, server.URL)
	t.Setenv("DATABASE_URL", cfg.DSN)
	var output bytes.Buffer
	if err := run(context.Background(), []string{"-check-db"}, &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "embedding_ok vectors=2 dimensions=3\npgvector_ok temporary_table_cleaned=true\n" ||
		calls.Load() != 2 {
		t.Fatal("combined smoke did not report successful cleanup")
	}
	t.Log("real PostgreSQL + Fake model passed; real Ollama is verified separately")
}

func TestPgvectorSmokeConnectionFailureHasNoSuccessOutput(t *testing.T) {
	cfg := vectorTestConfig(t)
	u, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal("test URL could not be parsed")
	}
	// 仅连接一个不存在的数据库名，不创建数据库或修改现有数据库。
	u.Path = "/missing_smoke_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	u.RawPath = ""
	server, calls := fakeOllama(t, "success")
	isolateConfig(t, server.URL)
	t.Setenv("DATABASE_URL", u.String())
	var output bytes.Buffer
	err = run(context.Background(), []string{"-check-db"}, &output)
	if err == nil || !strings.Contains(err.Error(), "SQLSTATE 3D000") {
		t.Fatalf("expected missing database failure, got %v", err)
	}
	if output.Len() != 0 || calls.Load() != 2 || strings.Contains(err.Error(), u.Path) {
		t.Fatal("database failure emitted success or leaked connection data")
	}
}

func TestPgvectorPreservesPublicObjects(t *testing.T) {
	cfg := vectorTestConfig(t)
	conn := openVectorTestConnection(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()
	snapshot := func() []string {
		t.Helper()
		var objects []string
		if err := conn.QueryRow(ctx, `SELECT COALESCE(array_agg(c.oid::text || ':' || c.relname ORDER BY c.oid),
			ARRAY[]::text[]) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname='public'`).Scan(&objects); err != nil {
			t.Fatal(databaseError(ctx, "snapshot public objects", err))
		}
		return objects
	}
	before := snapshot()
	if _, err := checkDatabase(ctx, cfg, deterministicBatch()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("probe changed public relations")
	}
	var preserved bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension
		WHERE extname='vector' AND extversion='0.8.7' AND extnamespace='public'::regnamespace)`).Scan(&preserved); err != nil || !preserved {
		t.Fatal("probe did not preserve the global vector extension")
	}
}
