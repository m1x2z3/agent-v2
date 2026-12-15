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
	// ErrCreateIssueTenantUnavailable 表示团队不存在或当前身份无权使用该团队。
	ErrCreateIssueTenantUnavailable = errors.New("store: create issue tenant unavailable")
	// ErrCreateIssueIdentityUnavailable 表示发起账号不存在或已禁用。
	ErrCreateIssueIdentityUnavailable = errors.New("store: create issue identity unavailable")
	// ErrCreateIssuePermissionDenied 表示当前成员角色不能申请创建 Issue。
	ErrCreateIssuePermissionDenied = errors.New("store: create issue permission denied")
	// ErrCreateIssueOperationConflict 表示同一操作 ID 的绑定字段不一致。
	ErrCreateIssueOperationConflict = errors.New("store: create issue operation conflict")
	// ErrCreateIssueTargetConflict 表示目标编号已被占用。
	ErrCreateIssueTargetConflict = errors.New("store: create issue target conflict")
	// ErrCreateIssueUnsupportedVersion 表示不能用当前写入规则执行该版本提案。
	ErrCreateIssueUnsupportedVersion = errors.New("store: unsupported create issue version")
)

// CreateIssueRequest 是信任边界内的写入请求；审批结论不在此结构中。
type CreateIssueRequest struct {
	TenantID    string
	CreatedBy   string
	OperationID string
	IssueID     string
	Title       string
	Description string
	Kind        IssueKind
	Status      IssueStatus
	ToolVersion int
}

func (CreateIssueRequest) String() string   { return "store.CreateIssueRequest{redacted}" }
func (CreateIssueRequest) GoString() string { return "store.CreateIssueRequest{redacted}" }

// CreateIssueResult 只描述本次事务的插入/重放结果；提交成功前不能交付。
type CreateIssueResult struct {
	IssueID   string
	CreatedAt time.Time
	Inserted  bool
}

func (CreateIssueResult) String() string   { return "store.CreateIssueResult{redacted}" }
func (CreateIssueResult) GoString() string { return "store.CreateIssueResult{redacted}" }

func createIssueError(ctx context.Context, op string, cause error) error {
	return &claimDBError{op: op, cause: cause, context: ctx.Err()}
}

// createIssueTx 是同事务写原语：先锁定并复查身份，再按操作/目标幂等插入。
// 它不提交事务，不调用模型或 MCP，也不接受调用方提供的 approved 布尔值。
func createIssueTx(ctx context.Context, tx pgx.Tx, req CreateIssueRequest) (CreateIssueResult, error) {
	if ctx == nil || tx == nil {
		return CreateIssueResult{}, ErrInvalidInput
	}
	if err := validateCreateIssueRequest(req); err != nil {
		return CreateIssueResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CreateIssueResult{}, err
	}

	// 与成员维护共用锁顺序；团队锁串行化同团队写入，账号锁阻止检查后禁用。
	var tenantID string
	if err := tx.QueryRow(ctx, `select id from tenants where id = $1 for no key update`, req.TenantID).Scan(&tenantID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CreateIssueResult{}, ErrCreateIssueTenantUnavailable
		}
		return CreateIssueResult{}, createIssueError(ctx, "lock issue tenant", err)
	}
	var userID string
	if err := tx.QueryRow(ctx, `select id from users where id = $1 and disabled = false for share`, req.CreatedBy).Scan(&userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CreateIssueResult{}, ErrCreateIssueIdentityUnavailable
		}
		return CreateIssueResult{}, createIssueError(ctx, "lock issue creator", err)
	}

	// 账号已锁定，继续锁成员行；不能因命中已有操作就跳过当前权限检查。
	row := tx.QueryRow(ctx, createIssueEvidenceColumns+`
		from memberships m
		left join issues i on i.tenant_id = m.tenant_id and i.create_operation_id = $2 and i.source = 'created'
		where m.tenant_id = $1 and m.user_id = $3 for share of m`,
		req.TenantID, req.OperationID, req.CreatedBy)
	result, found, err := readCreateIssueByOperation(ctx, row, req, ErrCreateIssueTenantUnavailable)
	if err != nil {
		return CreateIssueResult{}, err
	}
	if found {
		return result, nil
	}

	var occupied string
	err = tx.QueryRow(ctx, `select issue_id from issues where tenant_id = $1 and issue_id = $2`, req.TenantID, req.IssueID).Scan(&occupied)
	if err == nil {
		return CreateIssueResult{}, ErrCreateIssueTargetConflict
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CreateIssueResult{}, createIssueError(ctx, "check issue target", err)
	}

	var createdAt time.Time
	err = tx.QueryRow(ctx, `
		insert into issues
			(tenant_id, issue_id, title, description, kind, status, assignee, source,
			 created_by, create_operation_id, create_tool_version)
		values ($1, $2, $3, $4, $5, $6, null, 'created', $7, $8, $9)
		returning created_at`,
		req.TenantID, req.IssueID, req.Title, req.Description, string(req.Kind), string(req.Status),
		req.CreatedBy, req.OperationID, req.ToolVersion,
	).Scan(&createdAt)
	if err != nil {
		return CreateIssueResult{}, classifyCreateIssueInsertError(ctx, err)
	}
	return CreateIssueResult{IssueID: req.IssueID, CreatedAt: createdAt.UTC(), Inserted: true}, nil
}

func validateCreateIssueRequest(req CreateIssueRequest) error {
	if !validIdentityID(req.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validIdentityID(req.CreatedBy) {
		return invalidInput("created_by")
	}
	if !validCreateID(req.OperationID, "op_") {
		return invalidInput("create_operation_id")
	}
	if !validCreateID(req.IssueID, "NEW-") {
		return invalidInput("issue_id")
	}
	if req.Status != IssueStatusOpen {
		return invalidInput("status")
	}
	if req.ToolVersion != 1 {
		return ErrCreateIssueUnsupportedVersion
	}
	return ValidateIssue(Issue{
		TenantID: req.TenantID, IssueID: req.IssueID, Title: req.Title,
		Description: req.Description, Kind: req.Kind, Status: req.Status,
	})
}

func validCreateID(value, prefix string) bool {
	if len(value) != len(prefix)+32 || !strings.HasPrefix(value, prefix) {
		return false
	}
	for i := len(prefix); i < len(value); i++ {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}

// 外连接以非空主键判定是否命中；缺失的创建者和版本映射成必定非法的值。
// 负责人必须是 SQL NULL，不能像只读种子那样折叠空字符串。
const createIssueEvidenceColumns = `
	select m.role, i.issue_id is not null, coalesce(i.issue_id, ''), coalesce(i.title, ''),
	       coalesce(i.description, ''), coalesce(i.kind, ''), coalesce(i.status, ''),
	       coalesce(i.created_by, ''), coalesce(i.create_tool_version, 0), i.assignee is null, i.created_at`

func readCreateIssueByOperation(ctx context.Context, row pgx.Row, req CreateIssueRequest, missingActor error) (CreateIssueResult, bool, error) {
	var role *MembershipRole
	var found, unassigned bool
	var createdAt *time.Time
	stored := CreateIssueRequest{TenantID: req.TenantID, OperationID: req.OperationID}
	err := row.Scan(&role, &found, &stored.IssueID, &stored.Title, &stored.Description,
		&stored.Kind, &stored.Status, &stored.CreatedBy, &stored.ToolVersion, &unassigned, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return CreateIssueResult{}, false, missingActor
	}
	if err != nil {
		return CreateIssueResult{}, false, createIssueError(ctx, "read issue operation", err)
	}
	if err := ctx.Err(); err != nil {
		return CreateIssueResult{}, false, err
	}
	if role == nil {
		return CreateIssueResult{}, false, ErrCreateIssueTenantUnavailable
	}
	switch *role {
	case RoleDeveloper, RoleMaintainer, RoleAdmin:
	case RoleViewer:
		return CreateIssueResult{}, false, ErrCreateIssuePermissionDenied
	default:
		return CreateIssueResult{}, false, ErrInvalidIdentityData
	}
	if !found {
		return CreateIssueResult{}, false, nil
	}
	// 存量损坏不是合法的异绑定重放，写入和核对必须按相同规则拒绝。
	if !unassigned || createdAt == nil || createdAt.IsZero() || validateCreateIssueRequest(stored) != nil {
		return CreateIssueResult{}, false, ErrInvalidIssueData
	}
	if stored != req {
		return CreateIssueResult{}, false, ErrCreateIssueOperationConflict
	}
	return CreateIssueResult{IssueID: stored.IssueID, CreatedAt: createdAt.UTC()}, true, nil
}

func classifyCreateIssueInsertError(ctx context.Context, err error) error {
	failure := createIssueError(ctx, "insert issue", err)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return failure
	}
	// PostgreSQL 的 23505 已使事务进入失败状态，不能在同一事务内继续查询。
	// 团队锁已串行化同一团队的正常创建；这里只做精确约束分类，交由上层新事务核对。
	switch pgErr.ConstraintName {
	case "issues_tenant_operation_uidx":
		return errors.Join(ErrCreateIssueOperationConflict, failure)
	case "issues_pkey":
		return errors.Join(ErrCreateIssueTargetConflict, failure)
	default:
		return failure
	}
}

var (
	// ErrCreateIssueCommitFailed 表示提交明确失败或已回滚，可安全报告失败。
	ErrCreateIssueCommitFailed = errors.New("store: create issue commit failed")
	// ErrCreateIssueCommitUnknown 表示尚未证明提交回滚，不能重试写入。
	ErrCreateIssueCommitUnknown = errors.New("store: create issue commit outcome unknown")
	// ErrCreateIssueReconcileUnconfirmed 表示只读核对仍未找到可确认的原操作。
	ErrCreateIssueReconcileUnconfirmed = errors.New("store: create issue outcome unconfirmed")
)

// commitCreateIssue 只分类提交结果，不重试写分支；调用方必须在提交前完成所有校验。
func commitCreateIssue(ctx context.Context, tx pgx.Tx) error {
	if ctx == nil || tx == nil {
		return ErrCreateIssueCommitFailed
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrCreateIssueCommitFailed, err)
	}
	err := tx.Commit(ctx)
	if err == nil {
		return nil
	}
	failure := createIssueError(ctx, "commit issue", err)
	knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" &&
		pgErr.Code != "40003" && !strings.HasPrefix(pgErr.Code, "08") {
		knownRollback = true
	}
	if knownRollback {
		return errors.Join(ErrCreateIssueCommitFailed, failure)
	}
	// 已发送 COMMIT 后保留底层原因，但格式化只显示安全分类；未知结果禁止重写。
	return errors.Join(ErrCreateIssueCommitUnknown, failure)
}

// reconcileCreateIssue 只读核对原团队/操作和完整绑定；它不写库，也不代替提交结果。
func reconcileCreateIssue(ctx context.Context, tx pgx.Tx, req CreateIssueRequest) (CreateIssueResult, error) {
	if ctx == nil || tx == nil {
		return CreateIssueResult{}, ErrInvalidInput
	}
	if err := validateCreateIssueRequest(req); err != nil {
		return CreateIssueResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CreateIssueResult{}, err
	}
	// 新连接可使用真正的 READ ONLY 事务。一次快照同时核对启用账号、
	// 当前成员角色和创建证据，避免在两次查询之间被撤权后仍返回旧结果。
	row := tx.QueryRow(ctx, createIssueEvidenceColumns+`
		from users u
		left join memberships m on m.user_id = u.id and m.tenant_id = $1
		left join issues i on i.tenant_id = m.tenant_id and i.create_operation_id = $2 and i.source = 'created'
		where u.id = $3 and not u.disabled`,
		req.TenantID, req.OperationID, req.CreatedBy)
	result, found, err := readCreateIssueByOperation(ctx, row, req, ErrCreateIssueIdentityUnavailable)
	if err != nil {
		return CreateIssueResult{}, err
	}
	if !found {
		return CreateIssueResult{}, ErrCreateIssueReconcileUnconfirmed
	}
	return result, nil
}
