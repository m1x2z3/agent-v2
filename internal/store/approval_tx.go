package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrApprovalCommitFailed  = errors.New("store: approval commit failed")
	ErrApprovalCommitUnknown = errors.New("store: approval commit outcome unknown")
	errApprovalRollback      = errors.New("store: approval rollback failed")
)

// approvalWrite 在调用方的总预算内完成一次审批写事务，不重试提交。
// 调用方只有在本函数返回 nil 后才能交付回调中的暂定结果。
func (s *Store) approvalWrite(ctx context.Context, tenantID string, run func(pgx.Tx) error) (retErr error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return createIssueError(ctx, "begin approval", err)
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, "approval"); err != nil {
			retErr = errors.Join(retErr, errApprovalRollback, err)
		}
	}()
	if err := lockTeamMemberTenant(ctx, tx, tenantID); err != nil {
		return err
	}
	if err := run(tx); err != nil {
		return err
	}
	return commitApproval(ctx, tx)
}

func commitApproval(ctx context.Context, tx pgx.Tx) error {
	if ctx == nil || tx == nil {
		return ErrApprovalCommitFailed
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrApprovalCommitFailed, err)
	}
	if err := tx.Commit(ctx); err != nil {
		failure := createIssueError(ctx, "commit approval", err)
		if knownCommitRollback(err) {
			return errors.Join(ErrApprovalCommitFailed, failure)
		}
		return errors.Join(ErrApprovalCommitUnknown, failure)
	}
	return nil
}

type approvalActor struct {
	enabled bool
	member  bool
	role    MembershipRole
}

// 先按 ID 去重锁全部账号，再按相同字节序锁成员。只保存事实，不能因申请人
// 失权提前拒绝错摘要、已过期或终态重放的请求。
func lockApprovalActors(ctx context.Context, tx pgx.Tx, tenantID string, ids ...string) (map[string]approvalActor, error) {
	users, err := lockTeamMemberUsers(ctx, tx, ids...)
	if err != nil {
		return nil, err
	}
	actors := make(map[string]approvalActor, len(users))
	for id, user := range users {
		actors[id] = approvalActor{enabled: !user.Disabled}
	}
	rows, err := tx.Query(ctx, `select user_id, role from memberships
		where tenant_id=$1 and user_id=any($2::text[]) order by user_id collate "C" for share`, tenantID, ids)
	if err != nil {
		return nil, createIssueError(ctx, "lock approval members", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var role MembershipRole
		if err := rows.Scan(&id, &role); err != nil {
			return nil, createIssueError(ctx, "scan approval member", err)
		}
		actors[id] = approvalActor{enabled: actors[id].enabled, member: true, role: role}
	}
	if err := rows.Err(); err != nil {
		return nil, createIssueError(ctx, "read approval members", err)
	}
	return actors, ctx.Err()
}

func (a approvalActor) requireRequester() error {
	if !a.enabled {
		return ErrTeamMemberOperatorUnauthenticated
	}
	if !a.member {
		return ErrTeamMemberTenantAccessDenied
	}
	err := requireCreateIssueRole(a.role)
	if errors.Is(err, ErrCreateIssuePermissionDenied) {
		return ErrTeamMemberPermissionDenied
	}
	return err
}

func (a approvalActor) requireApprover() error {
	if err := a.requireRequester(); err != nil {
		return err
	}
	if !canApprove(a.role) {
		return ErrTeamMemberPermissionDenied
	}
	return nil
}

func canApprove(role MembershipRole) bool {
	return role == RoleMaintainer || role == RoleAdmin
}

// GetApproval 先复查操作者，再用参与关系限制读取，避免无关成员探知损坏的原单。
func (s *Store) GetApproval(ctx context.Context, tenantID, approvalID, actorUserID string) (result Approval, retErr error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil {
		return Approval{}, ErrInvalidInput
	}
	if !validIdentityID(tenantID) || !validApprovalID(approvalID) || !validIdentityID(actorUserID) {
		return Approval{}, ErrApprovalNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Approval{}, createIssueError(ctx, "begin approval read", err)
	}
	defer func() {
		// 详情不写库，独立 5 秒预算回滚释放共享锁；清理失败不能交付正文。
		if err := rollbackTeamMemberTx(tx, "approval read"); err != nil {
			result, retErr = Approval{}, errors.Join(retErr, errApprovalRollback, err)
		}
	}()
	var id string
	if err := tx.QueryRow(ctx, `select id from tenants where id=$1 for share`, tenantID).Scan(&id); err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return Approval{}, ErrTeamMemberTenantAccessDenied
		}
		return Approval{}, createIssueError(ctx, "lock approval tenant", err)
	}
	actors, err := lockApprovalActors(ctx, tx, tenantID, actorUserID)
	if err != nil {
		return Approval{}, err
	}
	actor := actors[actorUserID]
	if err := actor.requireRequester(); err != nil {
		return Approval{}, err
	}
	approval, err := scanApproval(ctx, tx.QueryRow(ctx, approvalColumns+approvalByID+`
		and (requester_user_id=$3 or (approver_user_id=$3 and $4)) for share`,
		tenantID, approvalID, actorUserID, canApprove(actor.role)))
	if err != nil {
		return Approval{}, err
	}
	return deriveApprovalStatus(ctx, tx, approval)
}

// 只在锁后用数据库时钟派生 expired，不把派生状态写回数据库。
func deriveApprovalStatus(ctx context.Context, tx pgx.Tx, approval Approval) (Approval, error) {
	if approval.Status == ApprovalStatusPending {
		var now time.Time
		if err := tx.QueryRow(ctx, `select clock_timestamp()`).Scan(&now); err != nil {
			return Approval{}, createIssueError(ctx, "read approval status clock", err)
		}
		approval.Status = ApprovalStatusAt(approval, now)
	}
	return approval, nil
}

// 对应 approvals_id_uq，详情、决定预查、锁行与条件更新都按同一团队复合键定位。
const approvalByID = ` where array[tenant_id, approval_id] = array[$1::text, $2::text]`

const approvalColumns = `
	select approval_id, tenant_id, requester_user_id, approver_user_id, idempotency_key,
	       operation_id, tool_name, tool_version, target_kind, require_absent, issue_id,
	       title, description, kind, initial_status, assignee, binding_hash, status,
	       created_at, expires_at, decided_at, decided_by
	from approvals`

func scanApproval(ctx context.Context, row pgx.Row) (Approval, error) {
	var a Approval
	if err := row.Scan(&a.ApprovalID, &a.TenantID, &a.RequesterUserID, &a.ApproverUserID, &a.RequestKey,
		&a.OperationID, &a.ToolName, &a.ToolVersion, &a.TargetKind, &a.RequireAbsent, &a.IssueID,
		&a.Title, &a.Description, &a.Kind, &a.InitialStatus, &a.Assignee, &a.BindingHash, &a.Status,
		&a.CreatedAt, &a.ExpiresAt, &a.DecidedAt, &a.DecidedBy); err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return Approval{}, ErrApprovalNotFound
		}
		return Approval{}, createIssueError(ctx, "read approval", err)
	}
	if err := ValidateApproval(a); err != nil {
		return Approval{}, err
	}
	return a, nil
}
