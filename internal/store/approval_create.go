package store

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrApprovalNotFound             = errors.New("store: approval not found")
	ErrApprovalIdempotencyConflict  = errors.New("store: approval idempotency conflict")
	ErrApprovalRequesterUnavailable = errors.New("store: approval requester unavailable")
	ErrApprovalApproverUnavailable  = errors.New("store: approval approver unavailable")
	ErrApprovalSelfApproval         = errors.New("store: approval self approval")
	ErrApprovalTargetOccupied       = errors.New("store: approval target occupied")
	ErrApprovalIDGeneration         = errors.New("store: approval id generation failed")
	errApprovalKeyRace              = errors.New("store: approval request key race")
)

// CreateApprovalRequest 是审批创建的可信输入；三个 ID 和非业务字段由服务端生成。
type CreateApprovalRequest struct {
	TenantID        string
	RequesterUserID string
	ApproverUserID  string
	RequestKey      string
	Title           string
	Description     string
	Kind            IssueKind
}

func (CreateApprovalRequest) String() string   { return "store.CreateApprovalRequest{redacted}" }
func (CreateApprovalRequest) GoString() string { return "store.CreateApprovalRequest{redacted}" }

type CreateApprovalResult struct {
	Approval Approval
	Created  bool
}

// CreateApproval 只创建 pending 审批单。同键重放不重新发号，也不重置期限。
func (s *Store) CreateApproval(ctx context.Context, req CreateApprovalRequest, random io.Reader) (CreateApprovalResult, error) {
	if s == nil || s.pool == nil || s.timeout <= 0 || ctx == nil || random == nil {
		return CreateApprovalResult{}, ErrInvalidInput
	}
	if err := validateCreateApprovalRequest(req); err != nil {
		return CreateApprovalResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var result CreateApprovalResult
	err := s.approvalWrite(ctx, req.TenantID, func(tx pgx.Tx) error {
		var err error
		result, err = createApprovalTx(ctx, tx, req, random)
		return err
	})
	if errors.Is(err, errApprovalKeyRace) && !errors.Is(err, errApprovalRollback) {
		// 唯一键竞争已回滚；在原预算内重新授权，只按原键读一次，不能再次插入。
		var existing Approval
		checkErr := s.approvalWrite(ctx, req.TenantID, func(tx pgx.Tx) error {
			actors, err := lockApprovalActors(ctx, tx, req.TenantID, req.RequesterUserID)
			if err != nil {
				return err
			}
			if err := actors[req.RequesterUserID].requireRequester(); err != nil {
				return err
			}
			existing, err = replayApproval(ctx, tx, req)
			return err
		})
		if checkErr != nil {
			return CreateApprovalResult{}, errors.Join(err, checkErr)
		}
		return CreateApprovalResult{Approval: existing}, nil
	}
	if err != nil {
		return CreateApprovalResult{}, err
	}
	return result, nil
}

func validateCreateApprovalRequest(req CreateApprovalRequest) error {
	if !validIdentityID(req.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validIdentityID(req.RequesterUserID) {
		return invalidInput("requester_user_id")
	}
	if !validTeamMemberID(req.ApproverUserID) {
		return invalidInput("approver_user_id")
	}
	if !validIdempotencyKey(req.RequestKey) {
		return invalidInput("idempotency_key")
	}
	return validateApprovalFields(req.Title, req.Description, req.Kind)
}

// 与申请键索引使用相同表达式，按原始团队、申请人和幂等键逐项比较。
// 手工审批只查手工空间；Workflow 单的 idempotency_key 为 NULL，不能进入
// 手工键重放或冲突比较。
const approvalByKey = ` where run_id is null and array[tenant_id, requester_user_id, idempotency_key] = array[$1::text, $2::text, $3::text]`

func createApprovalTx(ctx context.Context, tx pgx.Tx, req CreateApprovalRequest, random io.Reader) (CreateApprovalResult, error) {
	// 预查仅用于确定锁集合。命中时即使请求改了指定人，也不探测新候选账号。
	var found bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from approvals`+approvalByKey+`)`,
		req.TenantID, req.RequesterUserID, req.RequestKey).Scan(&found); err != nil {
		return CreateApprovalResult{}, createIssueError(ctx, "precheck approval", err)
	}
	ids := []string{req.RequesterUserID}
	if !found {
		ids = append(ids, req.ApproverUserID)
	}
	actors, err := lockApprovalActors(ctx, tx, req.TenantID, ids...)
	if err != nil {
		return CreateApprovalResult{}, err
	}
	if err := actors[req.RequesterUserID].requireRequester(); err != nil {
		return CreateApprovalResult{}, err
	}
	if found {
		existing, err := replayApproval(ctx, tx, req)
		return CreateApprovalResult{Approval: existing}, err
	}
	if req.RequesterUserID == req.ApproverUserID {
		return CreateApprovalResult{}, ErrApprovalSelfApproval
	}
	if err := actors[req.ApproverUserID].requireApprover(); err != nil {
		if errors.Is(err, ErrInvalidIdentityData) {
			return CreateApprovalResult{}, err
		}
		return CreateApprovalResult{}, ErrApprovalApproverUnavailable
	}
	approval, err := insertApproval(ctx, tx, req, random)
	if err != nil {
		return CreateApprovalResult{}, err
	}
	return CreateApprovalResult{Approval: approval, Created: true}, nil
}

func replayApproval(ctx context.Context, tx pgx.Tx, req CreateApprovalRequest) (Approval, error) {
	existing, err := scanApproval(ctx, tx, tx.QueryRow(ctx, approvalColumns+approvalByKey+` for share`,
		req.TenantID, req.RequesterUserID, req.RequestKey))
	if errors.Is(err, ErrApprovalNotFound) {
		// 已命中或碰到唯一约束却没有原单，不能当作新申请或普通的资源不存在。
		return Approval{}, ErrInvalidApprovalData
	}
	if err != nil {
		return Approval{}, err
	}
	if existing.ApproverUserID != req.ApproverUserID || existing.Title != req.Title ||
		existing.Description != req.Description || existing.Kind != req.Kind {
		return Approval{}, ErrApprovalIdempotencyConflict
	}
	return deriveApprovalStatus(ctx, tx, existing)
}

func insertApproval(ctx context.Context, tx pgx.Tx, req CreateApprovalRequest, random io.Reader) (Approval, error) {
	proposal, err := NewCreateIssueRequest(req.TenantID, req.RequesterUserID,
		req.Title, req.Description, req.Kind, random)
	if err != nil {
		if errors.Is(err, ErrCreateIssueIDGeneration) {
			return Approval{}, errors.Join(ErrApprovalIDGeneration, err)
		}
		return Approval{}, err
	}
	id, err := newCreateID(random, "apr_")
	if err != nil {
		return Approval{}, errors.Join(ErrApprovalIDGeneration, createIssueError(ctx, "generate approval id", err))
	}
	occupied, err := issueTargetOccupied(ctx, tx, proposal.TenantID, proposal.IssueID, proposal.OperationID)
	if err != nil {
		return Approval{}, err
	}
	if occupied {
		return Approval{}, ErrApprovalTargetOccupied
	}
	// 同一数据库时点同时用于摘要、持久化和响应，避免微秒截断造成重算不一致。
	var createdAt time.Time
	if err := tx.QueryRow(ctx, `select clock_timestamp()`).Scan(&createdAt); err != nil {
		return Approval{}, createIssueError(ctx, "read approval clock", err)
	}
	createdAt = createdAt.UTC().Truncate(time.Microsecond)
	a := Approval{
		ApprovalID: id, TenantID: req.TenantID, RequestKey: req.RequestKey,
		RequesterUserID: req.RequesterUserID, ApproverUserID: req.ApproverUserID,
		OperationID: proposal.OperationID, ToolName: "create_issue", ToolVersion: proposal.ToolVersion,
		TargetKind: "local_issue", RequireAbsent: true, IssueID: proposal.IssueID,
		Title: proposal.Title, Description: proposal.Description, Kind: proposal.Kind,
		InitialStatus: proposal.Status, Status: ApprovalStatusPending,
		CreatedAt: createdAt, ExpiresAt: createdAt.Add(24 * time.Hour),
	}
	a.BindingHash, err = ApprovalBindingHash(a.BindingInput())
	if err != nil {
		return Approval{}, err
	}
	_, err = tx.Exec(ctx, `
		insert into approvals
			(approval_id, tenant_id, requester_user_id, approver_user_id, idempotency_key,
			 operation_id, tool_name, tool_version, target_kind, require_absent, issue_id,
			 title, description, kind, initial_status, assignee, binding_hash, status, created_at, expires_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
		a.ApprovalID, a.TenantID, a.RequesterUserID, a.ApproverUserID, a.RequestKey,
		a.OperationID, a.ToolName, a.ToolVersion, a.TargetKind, a.RequireAbsent, a.IssueID,
		a.Title, a.Description, a.Kind, a.InitialStatus, a.Assignee, a.BindingHash, a.Status,
		a.CreatedAt, a.ExpiresAt)
	if err != nil {
		return Approval{}, classifyApprovalInsertError(ctx, err)
	}
	return a, nil
}

func classifyApprovalInsertError(ctx context.Context, err error) error {
	failure := createIssueError(ctx, "insert approval", err)
	var pgErr *pgconn.PgError
	// 0011 的精确等值排斥冲突为 23P01，其他约束失败不得触发重放。
	if !errors.As(err, &pgErr) || pgErr.Code != "23P01" {
		return failure
	}
	switch pgErr.ConstraintName {
	case "approvals_request_key_uq":
		return errors.Join(errApprovalKeyRace, failure)
	case "approvals_id_uq", "approvals_operation_uq":
		return errors.Join(ErrApprovalIDGeneration, failure)
	default:
		return failure
	}
}
