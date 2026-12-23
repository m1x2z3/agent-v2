package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrAsyncRunNotCancellable 表示目标不是仍可由 API 取消的 queued 异步 Run。
	ErrAsyncRunNotCancellable = errors.New("store: async run is not cancellable")
)

// CancelAsyncRunParams 是异步取消的可信身份和资源标识。
type CancelAsyncRunParams struct {
	TenantID string
	UserID   string
	RunID    string
}

func (CancelAsyncRunParams) String() string   { return "store.CancelAsyncRunParams{redacted}" }
func (CancelAsyncRunParams) GoString() string { return "store.CancelAsyncRunParams{redacted}" }

// CancelAsyncRun 只把当前用户本人仍处于 queued 的异步 Run 取消为固定终态。
//
// 事务顺序：校验 -> 锁团队和成员 -> 锁 Run -> 校验异步快照与状态 ->
// 写入 canceled 终态 -> 提交。async_* 字段完全不更新，迟到 Stream 消息仍可由 Worker 核对后 ACK。
func (s *Store) CancelAsyncRun(ctx context.Context, params CancelAsyncRunParams) (out Run, retErr error) {
	params.RunID = strings.TrimSpace(params.RunID)
	if !validIdentityID(params.TenantID) {
		return Run{}, invalidInput("tenant_id")
	}
	if !validIdentityID(params.UserID) {
		return Run{}, invalidInput("user_id")
	}
	if params.RunID == "" || !validText(params.RunID) {
		return Run{}, invalidInput("run_id")
	}
	if ctx == nil {
		return Run{}, errors.New("store: cancel async run requires a context")
	}
	if err := ctx.Err(); err != nil {
		return Run{}, fmt.Errorf("store: cancel async run: %w", err)
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return Run{}, errors.New("store: cancel async run failed")
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Run{}, storeOpError(opCtx, "begin cancel async run")
	}
	defer func() {
		if rollbackErr := rollbackTeamMemberTx(tx, "cancel async run"); rollbackErr != nil {
			out, retErr = Run{}, errors.Join(retErr, rollbackErr)
		}
	}()

	// 1. 先锁租户、当前账号和成员关系，确保跨租户和失效账号不能绕过 Store 层复查。
	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return Run{}, err
	}
	actors, err := lockApprovalActors(opCtx, tx, params.TenantID, params.UserID)
	if err != nil {
		return Run{}, err
	}
	if err := actors[params.UserID].requireRequester(); err != nil {
		return Run{}, err
	}

	// 2. 只按租户、Run 所有者和 Run ID 锁定资源；不匹配时统一返回不存在，避免探测他人记录。
	var status string
	var mode RunMode
	var contractVersion *int
	var deadline *time.Time
	var createdAt time.Time
	var profileHash, inputHash, dispatchStatus, streamID *string
	var attemptedAt, publishedAt *time.Time
	err = tx.QueryRow(opCtx, `
		select status, mode, async_contract_version, async_deadline_at,
		       async_profile_hash, async_input_hash, async_dispatch_status,
		       async_stream_id, async_dispatch_attempted_at, async_published_at,
		       created_at
		from agent_runs
		where tenant_id=$1 and id=$2 and created_by=$3
		for update`,
		params.TenantID, params.RunID, params.UserID).Scan(
		&status, &mode, &contractVersion, &deadline, &profileHash, &inputHash,
		&dispatchStatus, &streamID, &attemptedAt, &publishedAt, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrRunNotFound
	}
	if err != nil {
		return Run{}, storeOpError(opCtx, "lock async run for cancel")
	}

	// 3. 取消前严格核对异步快照；同步 Run、已领取 Run、审批等待和终态都不可取消。
	if RunStatus(status) != RunStatusQueued || contractVersion == nil {
		return Run{}, ErrAsyncRunNotCancellable
	}
	asyncSnapshot, err := asyncSnapshotFromColumns(RunStatus(status), createdAt, contractVersion,
		deadline, profileHash, inputHash, dispatchStatus, streamID, attemptedAt, publishedAt)
	if err != nil {
		return Run{}, err
	}

	// 4. 条件更新只写入取消错误和完成时间，保留全部异步绑定、审批人和投递事实。
	var finishedAt time.Time
	err = tx.QueryRow(opCtx, `
		update agent_runs
		set status='canceled', error_code='ASYNC_RUN_CANCELED',
		    error_stage='http', error_op='cancel', finished_at=clock_timestamp()
		where tenant_id=$1 and id=$2 and created_by=$3 and status='queued'
		returning conversation_id, user_message_id, request_id, model, coalesce(approver_user_id, ''),
		          draft_deadline_at, coalesce(execution_version, 0), finished_at`,
		params.TenantID, params.RunID, params.UserID).Scan(
		&out.ConversationID, &out.UserMessageID, &out.RequestID, &out.Model, &out.ApproverUserID,
		&out.DraftDeadlineAt, &out.ExecutionVersion, &finishedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrAsyncRunNotCancellable
	}
	if err != nil {
		return Run{}, storeOpError(opCtx, "cancel async run")
	}
	out.ID = params.RunID
	out.Status = RunStatusCanceled
	out.Mode = mode
	out.ErrorCode = "ASYNC_RUN_CANCELED"
	out.ErrorStage = "http"
	out.ErrorOp = "cancel"
	out.CreatedAt = createdAt
	out.FinishedAt = &finishedAt
	out.Async = asyncSnapshot

	if err := opCtx.Err(); err != nil {
		return Run{}, err
	}
	if err := tx.Commit(opCtx); err != nil {
		if knownCommitRollback(err) {
			return Run{}, storeOpError(opCtx, "commit cancel async run")
		}
		return Run{}, errors.Join(ErrRunCommitUnknown, storeOpError(opCtx, "commit cancel async run"))
	}
	return out, nil
}
