package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const maxErrorLogSeedBatch = 500

var (
	// ErrErrorLogSeedTenantNotFound 表示目标团队不存在；种子命令不能隐式创建团队。
	ErrErrorLogSeedTenantNotFound = errors.New("store: error log seed tenant not found")
	// ErrErrorLogSeedConflict 表示同编号已有内容与种子不同；整批回滚，不覆盖。
	ErrErrorLogSeedConflict = errors.New("store: error log seed content conflict")
	// ErrErrorLogSeedCommitUnknown 表示提交结果不确定；不能宣称成功或已回滚。
	ErrErrorLogSeedCommitUnknown = errors.New("store: error log seed commit outcome unknown")
)

// ErrorLogSeedResult 只统计本次事务实际写入与跳过的数量。
type ErrorLogSeedResult struct {
	Inserted int
	Skipped  int
}

// SeedErrorLogs 在单事务内导入固定日志样例。
// 先锁团队行串行化同团队导入，再按目标编号批量读取并逐条比较业务字段；
// 完全相同跳过、不同则整批回滚，不修改目标批次之外的记录。
func (s *Store) SeedErrorLogs(ctx context.Context, tenantID string, seeds []ErrorLog) (result ErrorLogSeedResult, retErr error) {
	if ctx == nil {
		return result, errors.New("store: error log seed requires a context")
	}
	if tenantID == "" || !validText(tenantID) {
		return result, invalidInput("tenant_id")
	}
	if len(seeds) == 0 || len(seeds) > maxErrorLogSeedBatch {
		return result, invalidInput("logs")
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return result, errorLogSeedError(ctx, "error log seed", errors.New("store is not ready"))
	}

	// 入参先完整校验并确认批内编号唯一，避免事务内做可提前失败的工作。
	candidates := make([]ErrorLog, 0, len(seeds))
	seen := make(map[string]struct{}, len(seeds))
	for _, seed := range seeds {
		if seed.TenantID != tenantID {
			return result, invalidInput("tenant_id")
		}
		if err := ValidateErrorLog(seed); err != nil {
			return result, err
		}
		if _, duplicate := seen[seed.LogID]; duplicate {
			return result, invalidInput("log_id")
		}
		seen[seed.LogID] = struct{}{}
		candidates = append(candidates, seed)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, errorLogSeedError(opCtx, "begin error log seed", err)
	}
	defer func() {
		if err := rollbackErrorLogSeed(tx); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	// 锁团队行：同团队导入串行，后进入者能看到前一个事务提交的内容。
	var locked string
	if err := tx.QueryRow(opCtx, `select id from tenants where id = $1 for update`, tenantID).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrErrorLogSeedTenantNotFound
		}
		return result, errorLogSeedError(opCtx, "lock error log seed tenant", err)
	}

	existing, err := readErrorLogSeedState(opCtx, tx, tenantID, candidates)
	if err != nil {
		return result, err
	}

	missing := make([]ErrorLog, 0, len(candidates))
	for _, seed := range candidates {
		current, exists := existing[seed.LogID]
		if !exists {
			missing = append(missing, seed)
			continue
		}
		// 业务字段全部一致才幂等跳过；created_at 不参与内容比较。
		if !current.OccurredAt.Equal(seed.OccurredAt) ||
			current.Service != seed.Service ||
			current.ErrorType != seed.ErrorType ||
			current.Message != seed.Message {
			// 失败时不返回部分计数，避免调用方误以为已有提交。
			return ErrorLogSeedResult{}, ErrErrorLogSeedConflict
		}
		result.Skipped++
	}

	if len(missing) > 0 {
		logIDs := make([]string, len(missing))
		occurredAt := make([]time.Time, len(missing))
		services := make([]string, len(missing))
		errorTypes := make([]string, len(missing))
		messages := make([]string, len(missing))
		for i, log := range missing {
			logIDs[i] = log.LogID
			occurredAt[i] = log.OccurredAt.UTC()
			services[i] = log.Service
			errorTypes[i] = log.ErrorType
			messages[i] = log.Message
		}
		// 缺少项一次批量插入，不逐条 N+1。
		if _, err := tx.Exec(opCtx, `
			insert into error_logs (tenant_id, log_id, occurred_at, service, error_type, message)
			select $1, item.log_id, item.occurred_at, item.service, item.error_type, item.message
			from unnest($2::text[], $3::timestamptz[], $4::text[], $5::text[], $6::text[])
			     as item(log_id, occurred_at, service, error_type, message)`,
			tenantID, logIDs, occurredAt, services, errorTypes, messages,
		); err != nil {
			return result, errorLogSeedError(opCtx, "insert error log seed", err)
		}
		result.Inserted = len(missing)
	}

	if err := commitErrorLogSeed(opCtx, tx); err != nil {
		return result, err
	}
	return result, nil
}

// readErrorLogSeedState 只读取目标批次编号，不扫描团队全部日志。
func readErrorLogSeedState(ctx context.Context, tx pgx.Tx, tenantID string, seeds []ErrorLog) (map[string]ErrorLog, error) {
	ids := make([]string, len(seeds))
	for i, seed := range seeds {
		ids[i] = seed.LogID
	}
	rows, err := tx.Query(ctx, `
		select log_id, occurred_at, service, error_type, message
		from error_logs
		where tenant_id = $1 and log_id = any($2)`, tenantID, ids)
	if err != nil {
		return nil, errorLogSeedError(ctx, "read error log seed", err)
	}
	defer rows.Close()

	existing := make(map[string]ErrorLog, len(seeds))
	for rows.Next() {
		var log ErrorLog
		log.TenantID = tenantID
		if err := rows.Scan(&log.LogID, &log.OccurredAt, &log.Service, &log.ErrorType, &log.Message); err != nil {
			return nil, errorLogSeedError(ctx, "read error log seed", err)
		}
		if err := ValidateErrorLog(log); err != nil {
			return nil, fmt.Errorf("%w: stored row", ErrInvalidErrorLogData)
		}
		existing[log.LogID] = log
	}
	if err := rows.Err(); err != nil {
		return nil, errorLogSeedError(ctx, "read error log seed", err)
	}
	return existing, nil
}

// 调用方取消时仍用独立短预算释放事务和团队锁；与提交分类相邻维护清理失败语义。
func rollbackErrorLogSeed(tx pgx.Tx) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return errorLogSeedError(ctx, "rollback error log seed", err)
	}
	return nil
}

func errorLogSeedError(ctx context.Context, op string, cause error) error {
	return &claimDBError{op: op, cause: cause, context: ctx.Err()}
}

func commitErrorLogSeed(ctx context.Context, tx pgx.Tx) error {
	// 尚未发送 COMMIT 的取消可以明确回滚；发送后断线或超时不能推断结果。
	if err := ctx.Err(); err != nil {
		return errorLogSeedError(ctx, "before error log seed commit", err)
	}
	err := tx.Commit(ctx)
	if err == nil {
		return nil
	}
	failure := errorLogSeedError(ctx, "commit error log seed", err)
	knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" &&
		pgErr.Code != "40003" && !strings.HasPrefix(pgErr.Code, "08") {
		knownRollback = true
	}
	if !knownRollback {
		return errors.Join(ErrErrorLogSeedCommitUnknown, failure)
	}
	return failure
}
