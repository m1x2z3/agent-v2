package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrApprovalAlreadyDecided     = errors.New("store: approval already decided")
	ErrApprovalExpired            = errors.New("store: approval expired")
	ErrApprovalPreconditionFailed = errors.New("store: approval precondition failed")
)

// DecideApprovalRequest 的审批人身份和路径 ID 都来自可信入口。
type DecideApprovalRequest struct {
	TenantID       string
	ApprovalID     string
	ApproverUserID string
	BindingHash    string
	Decision       ApprovalStatus
}

func (DecideApprovalRequest) String() string   { return "store.DecideApprovalRequest{redacted}" }
func (DecideApprovalRequest) GoString() string { return "store.DecideApprovalRequest{redacted}" }

type DecideApprovalResult struct {
	Approval Approval
	Changed  bool
}

// DecideApproval 只记录一次决定，不执行提案。每次重放也要复查当前审批资格。
func (s *Store) DecideApproval(ctx context.Context, req DecideApprovalRequest) (DecideApprovalResult, error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil {
		return DecideApprovalResult{}, ErrInvalidInput
	}
	if err := validateDecideApprovalRequest(req); err != nil {
		return DecideApprovalResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var result DecideApprovalResult
	err := s.approvalWrite(ctx, req.TenantID, func(tx pgx.Tx) error {
		var err error
		result, err = decideApprovalTx(ctx, tx, req, createIssueToolVersion)
		return err
	})
	if err != nil {
		return DecideApprovalResult{}, err
	}
	return result, nil
}

func decideApprovalTx(ctx context.Context, tx pgx.Tx, req DecideApprovalRequest, supportedVersion int) (DecideApprovalResult, error) {
	// 预查只确定参与关系及需要锁的账号。即使没有命中，仍先复查操作者当前权限。
	var requester string
	err := tx.QueryRow(ctx, `select requester_user_id from approvals`+approvalByID+`
		and (requester_user_id=$3 or approver_user_id=$3)`,
		req.TenantID, req.ApprovalID, req.ApproverUserID).Scan(&requester)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return DecideApprovalResult{}, createIssueError(ctx, "precheck approval decision", err)
	}
	ids := []string{req.ApproverUserID}
	if found && req.Decision == ApprovalStatusApproved && requester != req.ApproverUserID {
		ids = append(ids, requester)
	}
	actors, err := lockApprovalActors(ctx, tx, req.TenantID, ids...)
	if err != nil {
		return DecideApprovalResult{}, err
	}
	if err := actors[req.ApproverUserID].requireApprover(); err != nil {
		return DecideApprovalResult{}, err
	}
	if !found {
		return DecideApprovalResult{}, ErrApprovalNotFound
	}
	if requester == req.ApproverUserID {
		return DecideApprovalResult{}, ErrApprovalSelfApproval
	}

	// 必须按已锁定的双方重读并校验存量，不能把损坏的记录当作客户端摘要错误。
	a, err := readApprovalForUpdate(ctx, tx, req, requester)
	if err != nil {
		return DecideApprovalResult{}, err
	}
	if a.Status == req.Decision {
		return DecideApprovalResult{Approval: a}, nil
	}
	if a.Status != ApprovalStatusPending {
		return DecideApprovalResult{}, ErrApprovalAlreadyDecided
	}
	if req.Decision == ApprovalStatusApproved {
		if err := checkApprovalPreconditions(ctx, tx, a, actors[requester], supportedVersion); err != nil {
			return DecideApprovalResult{}, err
		}
	}

	// 用同一数据库时点限制期限并写决定。返回真实决定字段，不再重复锁行查询。
	err = tx.QueryRow(ctx, `
		with clock as (select clock_timestamp() as now)
		update approvals
		set status=$3, decided_by=$4, decided_at=clock.now
		from clock`+approvalByID+`
		  and approver_user_id=$4
		  and binding_hash=$5 and status='pending' and created_at <= clock.now and clock.now < expires_at
		returning status, decided_by, decided_at`,
		req.TenantID, req.ApprovalID, req.Decision, req.ApproverUserID, req.BindingHash,
	).Scan(&a.Status, &a.DecidedBy, &a.DecidedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// 条件更新前可能刚好过期。重新核对仍无法解释零行时按内部异常处理。
		current, checkErr := readApprovalForUpdate(ctx, tx, req, requester)
		if checkErr != nil {
			return DecideApprovalResult{}, checkErr
		}
		if current.Status != ApprovalStatusPending {
			return DecideApprovalResult{}, ErrApprovalAlreadyDecided
		}
		return DecideApprovalResult{}, ErrInvalidApprovalData
	}
	if err != nil {
		return DecideApprovalResult{}, createIssueError(ctx, "update approval decision", err)
	}
	if a.Status != req.Decision || ValidateApproval(a) != nil {
		return DecideApprovalResult{}, ErrInvalidApprovalData
	}
	return DecideApprovalResult{Approval: a, Changed: true}, nil
}

func readApprovalForUpdate(ctx context.Context, tx pgx.Tx, req DecideApprovalRequest, requester string) (Approval, error) {
	a, err := scanApproval(ctx, tx.QueryRow(ctx, approvalColumns+approvalByID+`
		and approver_user_id=$3 and requester_user_id=$4 for update`,
		req.TenantID, req.ApprovalID, req.ApproverUserID, requester))
	if err != nil {
		return Approval{}, err
	}
	if a.BindingHash != req.BindingHash {
		return Approval{}, ErrApprovalBindingMismatch
	}
	if a.Status == ApprovalStatusPending {
		var now time.Time
		if err := tx.QueryRow(ctx, `select clock_timestamp()`).Scan(&now); err != nil {
			return Approval{}, createIssueError(ctx, "read approval decision clock", err)
		}
		if !now.Before(a.ExpiresAt) {
			return Approval{}, ErrApprovalExpired
		}
	}
	return a, nil
}

// 历史绑定按原版本校验；只有首次同意才要求当前写入规则仍支持该版本。
func checkApprovalPreconditions(ctx context.Context, tx pgx.Tx, a Approval, requester approvalActor, supportedVersion int) error {
	if err := requester.requireRequester(); err != nil {
		if errors.Is(err, ErrInvalidIdentityData) {
			return err
		}
		return errors.Join(ErrApprovalPreconditionFailed, ErrApprovalRequesterUnavailable)
	}
	if a.ToolVersion != supportedVersion {
		return errors.Join(ErrApprovalPreconditionFailed, ErrCreateIssueUnsupportedVersion)
	}
	occupied, err := issueTargetOccupied(ctx, tx, a.TenantID, a.IssueID, a.OperationID)
	if err != nil {
		return err
	}
	if occupied {
		return errors.Join(ErrApprovalPreconditionFailed, ErrApprovalTargetOccupied)
	}
	return nil
}

func validateDecideApprovalRequest(req DecideApprovalRequest) error {
	if !validIdentityID(req.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validApprovalID(req.ApprovalID) {
		return invalidInput("approval_id")
	}
	if !validIdentityID(req.ApproverUserID) {
		return invalidInput("approver_user_id")
	}
	if !validBindingHash(req.BindingHash) {
		return invalidInput("binding_hash")
	}
	if req.Decision != ApprovalStatusApproved && req.Decision != ApprovalStatusRejected {
		return invalidInput("decision")
	}
	return nil
}

func validBindingHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := range value {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}
