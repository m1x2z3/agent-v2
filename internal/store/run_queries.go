package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrRunSnapshotTimeout 标记快照读取被中断。保留底层错误链，由 HTTP 层检查父请求是否也已结束。
var ErrRunSnapshotTimeout = errors.New("store: run snapshot timed out")

func runSnapshotError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.Join(ErrRunSnapshotTimeout, err)
	}
	return err
}

type ListRunsParams struct {
	TenantID string
	// UserID 是可信身份中的访问者；会话必须属于该用户，Run 也必须属于该用户。
	UserID         string
	ConversationID string
	Limit          int
}

// RunSummary 只承载列表投影，不读取提案和工具正文。
type RunSummary struct {
	ID             string
	Status         RunStatus
	Mode           RunMode
	Model          string
	ErrorCode      string
	ApproverUserID string
	Approval       *RunApproval
	Async          *AsyncExecutionSnapshot
	CreatedAt      time.Time
	FinishedAt     *time.Time
}

// ListRuns 按原排序返回最近一页，只有跨期候选需要批量加锁重读。
func (s *Store) ListRuns(ctx context.Context, params ListRunsParams) (out []RunSummary, retErr error) {
	params.ConversationID = strings.TrimSpace(params.ConversationID)
	if err := validateConversationQuery(params.TenantID, params.ConversationID); err != nil {
		return nil, err
	}
	if !validIdentityID(params.UserID) {
		return nil, invalidInput("user_id")
	}
	if params.Limit < 1 || params.Limit > maxQueryLimit {
		return nil, invalidInput("limit")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return nil, errors.New("store: list runs failed")
	}
	// 会话归属检查与列表共用一次读取预算，此时尚不能判断列表中有哪些模式。
	defer func() { retErr = runSnapshotError(retErr) }()
	if err := s.requireOwnedConversation(opCtx, params.TenantID, params.UserID, params.ConversationID, "list runs"); err != nil {
		return nil, err
	}

	var expired []string
	runs, err := readRunPage(opCtx, s.pool, params, nil, &expired)
	if err != nil || len(expired) == 0 {
		return runs, err
	}
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, createIssueError(opCtx, "begin list snapshot", err)
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, "list snapshot"); err != nil {
			out, retErr = nil, errors.Join(retErr, err)
		}
	}()
	if err := lockSnapshotRuns(opCtx, tx, params.TenantID, params.UserID, expired); err != nil {
		return nil, err
	}
	rechecked, err := readRunPage(opCtx, tx, params, expired, nil)
	if err != nil {
		return nil, err
	}
	if len(rechecked) != len(expired) {
		return nil, ErrRunNotFound
	}
	// 两次都按不可变的创建时间和 ID 排序，不把并发新建记录挤入原页。
	for i, j := 0, 0; i < len(runs) && j < len(rechecked); i++ {
		if runs[i].ID == rechecked[j].ID {
			runs[i] = rechecked[j]
			j++
		}
	}
	return runs, nil
}

func readRunPage(opCtx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, params ListRunsParams, ids []string, expired *[]string) ([]RunSummary, error) {
	rows, err := q.Query(opCtx, `
		select r.id, r.status, r.mode, r.model, coalesce(r.error_code, ''),
		       coalesce(r.approver_user_id, ''), r.draft_deadline_at,
		       r.created_at, r.finished_at,
		       a.approval_id, a.status, a.created_at, a.expires_at, clock_timestamp(),
		       coalesce(r.error_stage, ''), coalesce(r.error_op, ''),
		       r.async_contract_version, r.async_deadline_at, r.async_profile_hash,
		       r.async_input_hash, r.async_dispatch_status, r.async_stream_id,
		       r.async_dispatch_attempted_at, r.async_published_at
		from agent_runs r
		left join approvals a
		  on a.run_id is not null and array[a.tenant_id,a.run_id]=array[r.tenant_id,r.id]
		where r.tenant_id = $1 and r.conversation_id = $2 and r.created_by = $3
		  and ($5::text[] is null or r.id=any($5))
		  and (r.mode <> 'create_issue' or exists (
		    select 1 from memberships m join users u on u.id=m.user_id
		    where m.tenant_id=$1 and m.user_id=$3 and not u.disabled))
		order by r.created_at desc, r.id desc
		limit $4`,
		params.TenantID, params.ConversationID, params.UserID, params.Limit, ids,
	)
	if err != nil {
		return nil, storeOpError(opCtx, "list runs")
	}
	defer rows.Close()

	runs := make([]RunSummary, 0, params.Limit)
	for rows.Next() {
		var run RunSummary
		var status string
		var draftDeadline *time.Time
		var approvalID, approvalStatus *string
		var approvalCreated, approvalExpires *time.Time
		var now time.Time
		var stage, op string
		var contractVersion *int
		var asyncDeadline *time.Time
		var profileHash, inputHash, dispatchStatus, streamID *string
		var attemptedAt, publishedAt *time.Time
		if err := rows.Scan(&run.ID, &status, &run.Mode, &run.Model, &run.ErrorCode,
			&run.ApproverUserID, &draftDeadline, &run.CreatedAt, &run.FinishedAt,
			&approvalID, &approvalStatus, &approvalCreated, &approvalExpires, &now, &stage, &op,
			&contractVersion, &asyncDeadline, &profileHash, &inputHash, &dispatchStatus,
			&streamID, &attemptedAt, &publishedAt); err != nil {
			return nil, storeOpError(opCtx, "list runs")
		}
		run.Status = RunStatus(status)
		asyncSnapshot, err := asyncSnapshotFromColumnsForRead(run.Status, run.CreatedAt, contractVersion,
			asyncDeadline, profileHash, inputHash, dispatchStatus, streamID, attemptedAt, publishedAt)
		if err != nil {
			return nil, err
		}
		full := Run{Status: run.Status, Mode: run.Mode, ErrorCode: run.ErrorCode, ErrorStage: stage, ErrorOp: op,
			DraftDeadlineAt: draftDeadline, CreatedAt: run.CreatedAt, FinishedAt: run.FinishedAt, Async: asyncSnapshot}
		// 列表在派生过期前使用同一行的数据库时钟校验实际终态，不逐条查询详情。
		if approvalID != nil {
			if approvalStatus == nil || approvalCreated == nil || approvalExpires == nil || draftDeadline == nil ||
				!validWorkflowApprovalTime(*approvalCreated, run.CreatedAt, *draftDeadline, now) {
				return nil, ErrInvalidApprovalData
			}
			a := Approval{Status: ApprovalStatus(*approvalStatus), ExpiresAt: approvalExpires.UTC()}
			if !validWorkflowPair(&full, &a, now) {
				return nil, ErrInvalidApprovalData
			}
			full.Approval = &RunApproval{ApprovalID: *approvalID, Status: a.Status, ExpiresAt: a.ExpiresAt}
		} else if run.Mode == RunModeCreateIssue && (run.ErrorCode == "APPROVAL_EXPIRED" || run.ErrorCode == issueWriteNotCommitted) {
			return nil, ErrInvalidApprovalData
		}
		if err := deriveRunStatus(&full, now); err != nil {
			return nil, err
		}
		if expired != nil && full.Status != run.Status {
			*expired = append(*expired, run.ID)
		}
		run.Status, run.ErrorCode, run.FinishedAt, run.Approval = full.Status, full.ErrorCode, full.FinishedAt, full.Approval
		run.Async = asyncSnapshot
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, storeOpError(opCtx, "list runs")
	}
	return runs, nil
}
