package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxTeamMemberIDBytes   = 4096
	maxTeamMemberPageLimit = 100
)

var (
	// 以下错误只描述操作者在事务复查后的权限状态，不包含用户或团队标识。
	ErrTeamMemberOperatorUnauthenticated = errors.New("store: team member operator unauthenticated")
	ErrTeamMemberTenantAccessDenied      = errors.New("store: team member tenant access denied")
	ErrTeamMemberPermissionDenied        = errors.New("store: team member permission denied")
	ErrInvalidTeamMemberData             = errors.New("store: invalid team member data")
)

// TeamMember 是当前团队成员的公开字段，不包含密码哈希、其他团队关系或私有业务数据。
type TeamMember struct {
	UserID   string
	Username string
	Role     MembershipRole
	Disabled bool
}

// ListTeamMembersParams 中的操作者和团队只能来自可信身份；AfterUserID 才是客户端游标。
type ListTeamMembersParams struct {
	OperatorUserID string
	TenantID       string
	AfterUserID    string
	Limit          int
}

// TeamMemberPage 不返回总数；只有确认存在下一页时才给出下一页游标。
type TeamMemberPage struct {
	Members         []TeamMember
	NextAfterUserID string
}

// ListTeamMembers 在短事务内重新确认操作者仍是启用的当前团队 Admin，再读取一页成员。
// 团队行和操作者账号的 SHARE 锁与后续成员写入的锁顺序协调，避免入口认证后继续沿用失权快照。
func (s *Store) ListTeamMembers(ctx context.Context, params ListTeamMembersParams) (page TeamMemberPage, retErr error) {
	const op = "list team members"
	if err := validateListTeamMembersParams(params); err != nil {
		return TeamMemberPage{}, err
	}
	if ctx == nil {
		return TeamMemberPage{}, errors.New("store: list team members requires a context")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return TeamMemberPage{}, storeOpError(ctx, op)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return TeamMemberPage{}, teamMemberError(opCtx, "begin "+op, err)
	}
	defer func() {
		// 请求取消后仍需释放团队锁；回滚失败保留错误链，且不公布任何成员页。
		if err := rollbackTeamMemberTx(tx, op); err != nil {
			retErr = errors.Join(retErr, err)
			page = TeamMemberPage{}
		}
	}()

	if err := requireTeamMemberAdmin(opCtx, tx, params.OperatorUserID, params.TenantID); err != nil {
		return TeamMemberPage{}, err
	}

	// 空游标在 C 排序下先于所有合法非空 ID，因此首页和后续页共用同一条参数化查询。
	// 多读一行只用于判断是否还有下一页，绝不让游标越过最后一条实际返回的成员。
	rows, err := tx.Query(opCtx, `
		select u.id, u.username, m.role, u.disabled
		from memberships m
		join users u on u.id = m.user_id
		where m.tenant_id = $1 and m.user_id collate "C" > $2
		order by m.user_id collate "C"
		limit $3`, params.TenantID, params.AfterUserID, params.Limit+1)
	if err != nil {
		return TeamMemberPage{}, teamMemberError(opCtx, op, err)
	}

	page.Members = make([]TeamMember, 0, params.Limit)
	hasMore := false
	for rows.Next() {
		var member TeamMember
		var role string
		if err := rows.Scan(&member.UserID, &member.Username, &role, &member.Disabled); err != nil {
			rows.Close()
			return TeamMemberPage{}, teamMemberError(opCtx, "decode "+op, err)
		}
		member.Role = MembershipRole(role)
		// 包括额外探测行在内，任何损坏记录都使整页失败，不返回部分结果。
		if err := validateStoredTeamMember(member); err != nil {
			rows.Close()
			return TeamMemberPage{}, fmt.Errorf("store: %s: %w", op, err)
		}
		if len(page.Members) == params.Limit {
			hasMore = true
			continue
		}
		page.Members = append(page.Members, member)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return TeamMemberPage{}, teamMemberError(opCtx, "read "+op, err)
	}
	if err := opCtx.Err(); err != nil {
		return TeamMemberPage{}, teamMemberError(opCtx, "finish "+op, err)
	}
	if hasMore {
		page.NextAfterUserID = page.Members[len(page.Members)-1].UserID
	}

	// 只读事务也显式提交后才公布结果；提交失败不能伪装成成功空页或部分页。
	if err := tx.Commit(opCtx); err != nil {
		return TeamMemberPage{}, teamMemberError(opCtx, "commit "+op, err)
	}
	return page, nil
}

func validateListTeamMembersParams(params ListTeamMembersParams) error {
	if !validIdentityID(params.OperatorUserID) {
		return invalidInput("operator_user_id")
	}
	if !validIdentityID(params.TenantID) {
		return invalidInput("tenant_id")
	}
	// 空字符串只表示首页；非空游标与目标用户 ID 共用本阶段的有界文本约束。
	if params.AfterUserID != "" && !validTeamMemberID(params.AfterUserID) {
		return invalidInput("after_user_id")
	}
	if params.Limit < 1 || params.Limit > maxTeamMemberPageLimit {
		return invalidInput("limit")
	}
	return nil
}

func sortedMembershipIDs(ids []string) {
	sort.Strings(ids)
}

func validTeamMemberID(id string) bool {
	// 不修剪输入，也不改变既有全局身份约束；只限制本阶段 HTTP/游标接受的文本。
	return len(id) <= maxTeamMemberIDBytes && strings.TrimSpace(id) != "" && validText(id)
}

func validateStoredTeamMember(member TeamMember) error {
	if !validTeamMemberID(member.UserID) || !validNormalizedUsername(member.Username) {
		return ErrInvalidTeamMemberData
	}
	switch member.Role {
	case RoleViewer, RoleDeveloper, RoleMaintainer, RoleAdmin:
		return nil
	default:
		return ErrInvalidTeamMemberData
	}
}

// requireTeamMemberAdmin 固定先锁团队、再锁操作者账号，与未来同团队写事务保持相同顺序。
// 锁后读取成员角色，排队通过认证但已降级、移除或禁用的请求不能继续读取成员列表。
func requireTeamMemberAdmin(ctx context.Context, tx pgx.Tx, operatorUserID, tenantID string) error {
	var id string
	err := tx.QueryRow(ctx, `select id from tenants where id = $1 for share`, tenantID).Scan(&id)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamMemberTenantAccessDenied
		}
		return teamMemberError(ctx, "lock team member tenant", err)
	}
	if err := ctx.Err(); err != nil {
		return teamMemberError(ctx, "lock team member tenant", err)
	}

	var disabled bool
	err = tx.QueryRow(ctx, `select disabled from users where id = $1 for share`, operatorUserID).Scan(&disabled)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamMemberOperatorUnauthenticated
		}
		return teamMemberError(ctx, "lock team member operator", err)
	}
	// 即使数据库在预算耗尽时返回了结果，也不能用过期快照作出权限决定。
	if err := ctx.Err(); err != nil {
		return teamMemberError(ctx, "lock team member operator", err)
	}
	if disabled {
		return ErrTeamMemberOperatorUnauthenticated
	}

	var role string
	err = tx.QueryRow(ctx, `
		select role from memberships where user_id = $1 and tenant_id = $2`,
		operatorUserID, tenantID).Scan(&role)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamMemberTenantAccessDenied
		}
		return teamMemberError(ctx, "recheck team member operator", err)
	}
	if err := ctx.Err(); err != nil {
		return teamMemberError(ctx, "recheck team member operator", err)
	}
	if MembershipRole(role) == RoleAdmin {
		return nil
	}
	switch MembershipRole(role) {
	case RoleViewer, RoleDeveloper, RoleMaintainer:
		return ErrTeamMemberPermissionDenied
	default:
		return ErrInvalidTeamMemberData
	}
}

// teamMemberOperationError 保留底层原因供 errors.Is/As 分类，但格式化只输出固定操作名。
// 数据库诊断可能含用户标识，调用方不得记录解包后的原因。
type teamMemberOperationError struct {
	op      string
	cause   error
	context error
}

func (e *teamMemberOperationError) Error() string {
	message := "store: " + e.op + " failed"
	if e.context != nil {
		message += ": " + e.context.Error()
	}
	return message
}

func (e *teamMemberOperationError) GoString() string { return e.Error() }
func (e *teamMemberOperationError) Unwrap() []error {
	causes := []error{e.cause}
	if e.context != nil {
		causes = append(causes, e.context)
	}
	return causes
}

func teamMemberError(ctx context.Context, op string, cause error) error {
	return &teamMemberOperationError{op: op, cause: cause, context: ctx.Err()}
}

// rollbackTeamMemberTx 使用脱离请求取消的短预算释放事务和锁。
// 已提交事务的 ErrTxClosed 是正常清理；其他失败由调用方并入原错误链。
func rollbackTeamMemberTx(tx pgx.Tx, op string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return teamMemberError(ctx, "rollback "+op, err)
	}
	return nil
}

// AddTeamMemberParams 的操作者、团队只来自可信身份；目标用户只接受已有账号 ID。
type AddTeamMemberParams struct {
	OperatorUserID string
	TenantID       string
	TargetUserID   string
	Role           MembershipRole
}

var (
	// ErrTeamMemberUserUnavailable 表示目标账号不存在或已禁用；对外统一 404。
	ErrTeamMemberUserUnavailable = errors.New("store: team member user unavailable")
	// ErrTeamMemberMembershipExists 表示目标已是当前团队成员；添加接口不改角色。
	ErrTeamMemberMembershipExists = errors.New("store: team member membership exists")
	// ErrTeamMemberCommitUnknown 表示成员写入提交结果不确定。
	ErrTeamMemberCommitUnknown = errors.New("store: team member commit outcome unknown")
)

// AddTeamMember 只新增成员，不修改已有角色、不恢复禁用账号。
// 事务先锁团队，再按固定 ID 顺序锁操作者和目标账号，重新确认操作者权限后插入。
func (s *Store) AddTeamMember(ctx context.Context, params AddTeamMemberParams) (member TeamMember, retErr error) {
	const op = "add team member"
	if err := validateAddTeamMemberParams(params); err != nil {
		return TeamMember{}, err
	}
	if ctx == nil {
		return TeamMember{}, errors.New("store: add team member requires a context")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return TeamMember{}, storeOpError(ctx, op)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return TeamMember{}, teamMemberError(opCtx, "begin "+op, err)
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, op); err != nil {
			retErr = errors.Join(retErr, err)
			member = TeamMember{}
		}
	}()

	// 团队写锁串行化同团队所有成员写入，包括 Owner 维护命令。
	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return TeamMember{}, err
	}
	users, err := lockTeamMemberUsers(opCtx, tx, params.OperatorUserID, params.TargetUserID)
	if err != nil {
		return TeamMember{}, err
	}
	operator, ok := users[params.OperatorUserID]
	if !ok || operator.Disabled {
		return TeamMember{}, ErrTeamMemberOperatorUnauthenticated
	}
	// 先复查操作者仍是 Admin，再判断目标账号是否存在/禁用；
	// 非管理员不能借错误差异探测其他账号。
	if err := recheckTeamMemberAdmin(opCtx, tx, params.OperatorUserID, params.TenantID); err != nil {
		return TeamMember{}, err
	}
	target, ok := users[params.TargetUserID]
	if !ok || target.Disabled {
		return TeamMember{}, ErrTeamMemberUserUnavailable
	}

	// 团队写锁已串行化同团队添加；这里再次确认，避免 Owner 命令并发造成覆盖。
	var exists bool
	if err := tx.QueryRow(opCtx, `
		select exists (
			select 1 from memberships where user_id = $1 and tenant_id = $2
		)`, params.TargetUserID, params.TenantID).Scan(&exists); err != nil {
		return TeamMember{}, teamMemberError(opCtx, "check "+op, err)
	}
	if exists {
		return TeamMember{}, ErrTeamMemberMembershipExists
	}
	if _, err := tx.Exec(opCtx, `
		insert into memberships (user_id, tenant_id, role) values ($1,$2,$3)`,
		params.TargetUserID, params.TenantID, string(params.Role)); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "memberships_pkey" {
			return TeamMember{}, ErrTeamMemberMembershipExists
		}
		return TeamMember{}, teamMemberError(opCtx, "insert "+op, err)
	}
	if err := ctx.Err(); err != nil {
		return TeamMember{}, teamMemberError(opCtx, "before "+op+" commit", err)
	}
	if err := commitTeamMemberWrite(opCtx, tx, op); err != nil {
		return TeamMember{}, err
	}
	return TeamMember{UserID: params.TargetUserID, Username: target.Username, Role: params.Role}, nil
}

func validateAddTeamMemberParams(params AddTeamMemberParams) error {
	if !validIdentityID(params.OperatorUserID) {
		return invalidInput("operator_user_id")
	}
	if !validIdentityID(params.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validTeamMemberID(params.TargetUserID) {
		return invalidInput("user_id")
	}
	switch params.Role {
	case RoleViewer, RoleDeveloper, RoleMaintainer, RoleAdmin:
		return nil
	default:
		return invalidInput("role")
	}
}

// lockTeamMemberTenant 固定团队写锁；不存在时按操作者越权处理，不区分具体原因。
func lockTeamMemberTenant(ctx context.Context, tx pgx.Tx, tenantID string) error {
	var id string
	err := tx.QueryRow(ctx, `select id from tenants where id = $1 for no key update`, tenantID).Scan(&id)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamMemberTenantAccessDenied
		}
		return teamMemberError(ctx, "lock team member tenant", err)
	}
	if err := ctx.Err(); err != nil {
		return teamMemberError(ctx, "lock team member tenant", err)
	}
	return nil
}

type lockedTeamMemberUser struct {
	Username string
	Disabled bool
}

// lockTeamMemberUsers 按固定 ID 字典序加 SHARE 锁，避免两个写事务以不同顺序互锁。
func lockTeamMemberUsers(ctx context.Context, tx pgx.Tx, ids ...string) (map[string]lockedTeamMemberUser, error) {
	unique := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		unique[id] = struct{}{}
	}
	ordered := make([]string, 0, len(unique))
	for id := range unique {
		ordered = append(ordered, id)
	}
	sortedMembershipIDs(ordered)

	users := make(map[string]lockedTeamMemberUser, len(ordered))
	for _, id := range ordered {
		var user lockedTeamMemberUser
		err := tx.QueryRow(ctx, `select username, disabled from users where id = $1 for share`, id).
			Scan(&user.Username, &user.Disabled)
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
				// 由调用方根据操作者/目标上下文映射为 401 或 404。
				continue
			}
			return nil, teamMemberError(ctx, "lock team member user", err)
		}
		if err := ctx.Err(); err != nil {
			return nil, teamMemberError(ctx, "lock team member user", err)
		}
		users[id] = user
	}
	return users, nil
}

// recheckTeamMemberAdmin 在已持有团队和账号锁后只读复查角色，不重复加锁。
func recheckTeamMemberAdmin(ctx context.Context, tx pgx.Tx, operatorUserID, tenantID string) error {
	var role string
	err := tx.QueryRow(ctx, `
		select role from memberships where user_id = $1 and tenant_id = $2`,
		operatorUserID, tenantID).Scan(&role)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamMemberTenantAccessDenied
		}
		return teamMemberError(ctx, "recheck team member operator", err)
	}
	if err := ctx.Err(); err != nil {
		return teamMemberError(ctx, "recheck team member operator", err)
	}
	if MembershipRole(role) == RoleAdmin {
		return nil
	}
	switch MembershipRole(role) {
	case RoleViewer, RoleDeveloper, RoleMaintainer:
		return ErrTeamMemberPermissionDenied
	default:
		return ErrInvalidTeamMemberData
	}
}

func commitTeamMemberWrite(ctx context.Context, tx pgx.Tx, op string) error {
	if err := ctx.Err(); err != nil {
		return teamMemberError(ctx, "before "+op+" commit", err)
	}
	err := tx.Commit(ctx)
	if err == nil {
		return nil
	}
	failure := teamMemberError(ctx, "commit "+op, err)
	knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" &&
		pgErr.Code != "40003" && !strings.HasPrefix(pgErr.Code, "08") {
		knownRollback = true
	}
	if !knownRollback {
		return errors.Join(ErrTeamMemberCommitUnknown, failure)
	}
	return failure
}

// SetTeamMemberRoleParams 只调整当前团队成员角色；目标 ID 来自请求，操作者/团队来自可信身份。
type SetTeamMemberRoleParams struct {
	OperatorUserID string
	TenantID       string
	TargetUserID   string
	Role           MembershipRole
}

var (
	// ErrTeamMemberMembershipNotFound 表示目标不是当前团队成员；不区分其他团队关系。
	ErrTeamMemberMembershipNotFound = errors.New("store: team member membership not found")
	// ErrTeamMemberSelfChangeForbidden 表示 Admin 试图对自己降级或移除。
	ErrTeamMemberSelfChangeForbidden = errors.New("store: team member self change forbidden")
)

// SetTeamMemberRole 只调整本团队已有成员角色，不恢复禁用账号、不改变其他字段。
// 相同角色成功且不刷新 updated_at；Admin 自降级被拒绝，自设 Admin 幂等成功。
func (s *Store) SetTeamMemberRole(ctx context.Context, params SetTeamMemberRoleParams) (member TeamMember, retErr error) {
	const op = "set team member role"
	if err := validateSetTeamMemberRoleParams(params); err != nil {
		return TeamMember{}, err
	}
	if ctx == nil {
		return TeamMember{}, errors.New("store: set team member role requires a context")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return TeamMember{}, storeOpError(ctx, op)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return TeamMember{}, teamMemberError(opCtx, "begin "+op, err)
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, op); err != nil {
			retErr = errors.Join(retErr, err)
			member = TeamMember{}
		}
	}()

	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return TeamMember{}, err
	}
	users, err := lockTeamMemberUsers(opCtx, tx, params.OperatorUserID, params.TargetUserID)
	if err != nil {
		return TeamMember{}, err
	}
	operator, ok := users[params.OperatorUserID]
	if !ok || operator.Disabled {
		return TeamMember{}, ErrTeamMemberOperatorUnauthenticated
	}
	if err := recheckTeamMemberAdmin(opCtx, tx, params.OperatorUserID, params.TenantID); err != nil {
		return TeamMember{}, err
	}
	if params.TargetUserID == params.OperatorUserID && params.Role != RoleAdmin {
		return TeamMember{}, ErrTeamMemberSelfChangeForbidden
	}

	target, ok := users[params.TargetUserID]
	if !ok {
		return TeamMember{}, ErrTeamMemberMembershipNotFound
	}
	var currentRole string
	err = tx.QueryRow(opCtx, `
		select role from memberships where user_id = $1 and tenant_id = $2`,
		params.TargetUserID, params.TenantID).Scan(&currentRole)
	if err != nil {
		if opCtx.Err() == nil && errors.Is(err, pgx.ErrNoRows) {
			return TeamMember{}, ErrTeamMemberMembershipNotFound
		}
		return TeamMember{}, teamMemberError(opCtx, "read "+op, err)
	}
	if err := opCtx.Err(); err != nil {
		return TeamMember{}, teamMemberError(opCtx, "read "+op, err)
	}
	result := TeamMember{
		UserID: params.TargetUserID, Username: target.Username,
		Role: params.Role, Disabled: target.Disabled,
	}
	// 相同角色是成功的无变化操作，不刷新更新时间。
	if MembershipRole(currentRole) == params.Role {
		if err := commitTeamMemberWrite(opCtx, tx, op); err != nil {
			return TeamMember{}, err
		}
		return result, nil
	}
	if _, err := tx.Exec(opCtx, `
		update memberships
		set role = $3, updated_at = clock_timestamp()
		where user_id = $1 and tenant_id = $2`,
		params.TargetUserID, params.TenantID, string(params.Role)); err != nil {
		return TeamMember{}, teamMemberError(opCtx, "update "+op, err)
	}
	if err := ctx.Err(); err != nil {
		return TeamMember{}, teamMemberError(opCtx, "before "+op+" commit", err)
	}
	if err := commitTeamMemberWrite(opCtx, tx, op); err != nil {
		return TeamMember{}, err
	}
	return result, nil
}

func validateSetTeamMemberRoleParams(params SetTeamMemberRoleParams) error {
	if !validIdentityID(params.OperatorUserID) {
		return invalidInput("operator_user_id")
	}
	if !validIdentityID(params.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validTeamMemberID(params.TargetUserID) {
		return invalidInput("user_id")
	}
	switch params.Role {
	case RoleViewer, RoleDeveloper, RoleMaintainer, RoleAdmin:
		return nil
	default:
		return invalidInput("role")
	}
}

// RemoveTeamMemberParams 的操作者/团队来自可信身份，目标只操作当前团队成员。
type RemoveTeamMemberParams struct {
	OperatorUserID string
	TenantID       string
	TargetUserID   string
}

// RemoveTeamMember 只删除当前团队成员关系，不删除账号、会话、Run 或其他历史数据。
// Admin 不能自移除；目标不存在于当前团队时统一返回成员关系不存在。
func (s *Store) RemoveTeamMember(ctx context.Context, params RemoveTeamMemberParams) (retErr error) {
	const op = "remove team member"
	if err := validateRemoveTeamMemberParams(params); err != nil {
		return err
	}
	if ctx == nil {
		return errors.New("store: remove team member requires a context")
	}
	if ctx.Err() != nil || s == nil || s.pool == nil || s.timeout <= 0 {
		return storeOpError(ctx, op)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return teamMemberError(opCtx, "begin "+op, err)
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, op); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	if err := lockTeamMemberTenant(opCtx, tx, params.TenantID); err != nil {
		return err
	}
	users, err := lockTeamMemberUsers(opCtx, tx, params.OperatorUserID, params.TargetUserID)
	if err != nil {
		return err
	}
	operator, ok := users[params.OperatorUserID]
	if !ok || operator.Disabled {
		return ErrTeamMemberOperatorUnauthenticated
	}
	if err := recheckTeamMemberAdmin(opCtx, tx, params.OperatorUserID, params.TenantID); err != nil {
		return err
	}
	if params.TargetUserID == params.OperatorUserID {
		return ErrTeamMemberSelfChangeForbidden
	}
	if _, ok := users[params.TargetUserID]; !ok {
		return ErrTeamMemberMembershipNotFound
	}

	tag, err := tx.Exec(opCtx, `
		delete from memberships where user_id = $1 and tenant_id = $2`,
		params.TargetUserID, params.TenantID)
	if err != nil {
		return teamMemberError(opCtx, "delete "+op, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTeamMemberMembershipNotFound
	}
	if err := ctx.Err(); err != nil {
		return teamMemberError(opCtx, "before "+op+" commit", err)
	}
	return commitTeamMemberWrite(opCtx, tx, op)
}

func validateRemoveTeamMemberParams(params RemoveTeamMemberParams) error {
	if !validIdentityID(params.OperatorUserID) {
		return invalidInput("operator_user_id")
	}
	if !validIdentityID(params.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validTeamMemberID(params.TargetUserID) {
		return invalidInput("user_id")
	}
	return nil
}
