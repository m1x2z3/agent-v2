package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrConversationOwnershipConflict        = errors.New("store: conversation ownership conflict")
	ErrConversationClaimIdempotencyConflict = errors.New("store: conversation claim idempotency conflict")
	ErrConversationClaimCommitUnknown       = errors.New("store: conversation claim commit outcome unknown")
)

// ConversationClaimResult 只返回本次新增认领数量，不暴露用户或业务数据。
type ConversationClaimResult struct {
	Conversations int64
	Runs          int64
}

// ClaimLocalConversations 供可信维护入口显式调用，不是普通 Admin 的业务接口。
// 目标用户只能来自 local 团队的初始创建者；不会迁移数据库或自动初始化 Owner。
func (s *Store) ClaimLocalConversations(ctx context.Context) (result ConversationClaimResult, retErr error) {
	if ctx == nil {
		return result, errors.New("store: claim local conversations requires a context")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return result, storeOpError(ctx, "claim local conversations")
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, conversationClaimError(opCtx, "begin conversation claim", err)
	}
	defer func() {
		// 即使调用方取消，也用独立短预算释放事务和锁；失败时不返回成功数量。
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			retErr = errors.Join(retErr, conversationClaimError(cleanupCtx, "rollback conversation claim", err))
		}
		if retErr != nil {
			result = ConversationClaimResult{}
		}
	}()

	// 仅低频维护使用表锁：串行认领并阻止业务写入穿过检查与更新之间的窗口。
	// 普通 SELECT 不受此锁阻塞；等待锁和后续 SQL 共用本次操作预算。
	if _, err := tx.Exec(opCtx, `lock table conversations, agent_runs in share row exclusive mode`); err != nil {
		return result, conversationClaimError(opCtx, "lock conversation claim", err)
	}
	var ownerID string
	// SHARE 行锁在事务内保护创建者记录，不能仅根据当前 Admin 角色猜测 Owner。
	err = tx.QueryRow(opCtx, `select created_by from tenants where id='local' for share`).Scan(&ownerID)
	if opCtx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return result, ErrIdentityNotInitialized
	}
	if err != nil {
		return result, conversationClaimError(opCtx, "read conversation claim owner", err)
	}
	if !validIdentityID(ownerID) {
		return result, ErrInvalidIdentityData
	}
	var userID string
	err = tx.QueryRow(opCtx, `select id from users where id=$1 for key share`, ownerID).Scan(&userID)
	if opCtx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
		return result, ErrUserNotFound
	}
	if err != nil {
		return result, conversationClaimError(opCtx, "check conversation claim owner", err)
	}

	// 按认领后的归属检查全部 local Run：NULL 只能变为初始 Owner。
	// 他人的完整归属保持原样；若 NULL Run 挂在他人会话下，或已有归属互相
	// 矛盾，则拒绝整次认领，不能把已有记录改给 Owner 来掩盖不一致。
	var inconsistent bool
	err = tx.QueryRow(opCtx, `
		select exists (
			select 1 from agent_runs r
			left join conversations c on c.tenant_id=r.tenant_id and c.id=r.conversation_id
			where r.tenant_id='local'
			  and (c.id is null or
			       coalesce(r.created_by, $1) is distinct from coalesce(c.created_by, $1))
		)`, ownerID).Scan(&inconsistent)
	if err != nil {
		return result, conversationClaimError(opCtx, "check conversation claim ownership", err)
	}
	if inconsistent {
		return result, ErrConversationOwnershipConflict
	}

	// 先更新父会话再更新 Run，满足立即检查的复合外键；只改 created_by，
	// 不触碰正文、业务时间、消息顺序、Run 状态、引用快照或其他团队数据。
	conversations, err := tx.Exec(opCtx, `
		update conversations set created_by=$1
		where tenant_id='local' and created_by is null`, ownerID)
	if err != nil {
		return result, conversationClaimError(opCtx, "claim conversations", err)
	}
	runs, err := tx.Exec(opCtx, `
		update agent_runs set created_by=$1
		where tenant_id='local' and created_by is null`, ownerID)
	if err != nil {
		failure := conversationClaimError(opCtx, "claim conversation runs", err)
		var pgErr *pgconn.PgError
		if opCtx.Err() == nil && errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			pgErr.ConstraintName == idempotencyUniqueConstraint {
			return result, errors.Join(ErrConversationClaimIdempotencyConflict, failure)
		}
		return result, failure
	}
	if err := commitConversationClaim(opCtx, tx); err != nil {
		return result, err
	}
	// 只有确定提交成功才公布数量；重复认领没有 NULL 行可更新，返回零。
	return ConversationClaimResult{
		Conversations: conversations.RowsAffected(),
		Runs:          runs.RowsAffected(),
	}, nil
}

func commitConversationClaim(ctx context.Context, tx pgx.Tx) error {
	// 尚未发送 COMMIT 的取消可以明确回滚；发送后断线或超时则不能推断失败。
	if err := ctx.Err(); err != nil {
		return conversationClaimError(ctx, "before conversation claim commit", err)
	}
	err := tx.Commit(ctx)
	if err == nil {
		return nil
	}
	failure := conversationClaimError(ctx, "commit conversation claim", err)
	knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" &&
		pgErr.Code != "40003" && !strings.HasPrefix(pgErr.Code, "08") {
		knownRollback = true
	}
	if !knownRollback {
		return errors.Join(ErrConversationClaimCommitUnknown, failure)
	}
	return failure
}

// claimDBError 保留内部错误供 errors.Is/As 判断，但格式化不输出数据库诊断，
// 因为唯一约束错误详情可能带有幂等键或用户标识；禁止单独记录解包后的原因。
type claimDBError struct {
	op      string
	cause   error
	context error
}

func (e *claimDBError) Error() string {
	message := "store: " + e.op + " failed"
	if e.context != nil {
		message += ": " + e.context.Error()
	}
	return message
}

func (e *claimDBError) GoString() string { return e.Error() }
func (e *claimDBError) Unwrap() []error {
	causes := []error{e.cause}
	if e.context != nil {
		causes = append(causes, e.context)
	}
	return causes
}

func conversationClaimError(ctx context.Context, op string, cause error) error {
	return &claimDBError{op: op, cause: cause, context: ctx.Err()}
}
