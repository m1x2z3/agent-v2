package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// RunStatus 是 Run 的持久化状态。
type RunStatus string

// RunStatusRunning 表示 Run 已创建、尚未执行完成。
const RunStatusRunning RunStatus = "running"

const (
	// RunStatusQueued 表示异步 Run 已提交数据库，但尚未领取或投递确认。
	RunStatusQueued              RunStatus = "queued"
	RunStatusSucceeded           RunStatus = "succeeded"
	RunStatusFailed              RunStatus = "failed"
	RunStatusCanceled            RunStatus = "canceled"
	RunStatusWaitingApproval     RunStatus = "waiting_approval"
	RunStatusPendingVerification RunStatus = "pending_verification"
	RunStatusNeedInput           RunStatus = "need_input"
)

// StartRunParams 是创建 Run 的入参。
//
// TenantID 与各类 ID 由可信调用方传入；Store 不生成随机 ID，
// 也不读取固定 tenant 或模型配置。
type StartRunParams struct {
	TenantID string
	// UserID 是可信身份中的执行者；创建、查重和冲突重查都限定在同一用户范围。
	UserID         string
	ConversationID string
	RunID          string
	UserMessageID  string
	RequestID      string
	IdempotencyKey string
	Model          string
	Question       string
	Mode           RunMode
	// ApproverUserID 仅 create_issue 使用；其他模式必须为空。
	ApproverUserID string
	// ParentDeadline 是本次申请请求的绝对期限；仅 create_issue 用于固定草拟期限。
	ParentDeadline time.Time
}

func (StartRunParams) String() string   { return "store.StartRunParams{redacted}" }
func (StartRunParams) GoString() string { return "store.StartRunParams{redacted}" }

// Run 是 Run 的只读模型；收尾字段在未成功/未结束时保持零值。
type Run struct {
	ID                 string
	ConversationID     string
	UserMessageID      string
	AssistantMessageID string
	RequestID          string
	Status             RunStatus
	Mode               RunMode
	Model              string
	Config             *RunConfigSnapshot
	AnalysisSummary    string
	ErrorCode          string
	ErrorStage         string
	ErrorOp            string
	TokenUsage         *TokenUsage
	DocumentAnswer     *DocumentAnswer
	ApproverUserID     string
	DraftDeadlineAt    *time.Time
	ExecutionVersion   int
	Approval           *RunApproval
	Async              *AsyncExecutionSnapshot
	CreatedAt          time.Time
	FinishedAt         *time.Time
}

func (Run) String() string   { return "store.Run{redacted}" }
func (Run) GoString() string { return "store.Run{redacted}" }

// RunApproval 是 Run 详情中允许展示的最小审批关联；不包含提案正文。
type RunApproval struct {
	ApprovalID string
	Status     ApprovalStatus
	ExpiresAt  time.Time
}

// TokenUsage 是一次 Run 的汇总 token 计量。
//
// 数据库三列必须同时有值或同时为 NULL；GetRunResult 遇到部分 NULL 会返回
// 安全错误，不拼出貌似完整的总量。
type TokenUsage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
}

// ToolCall 是一次成功执行的工具调用。
//
// Arguments/Output 是 JSON object 的原始字节；GetRunResult 返回前会复制，
// 不与调用方或其他查询共享底层数组。
type ToolCall struct {
	ID        string
	Sequence  int
	ToolName  string
	Arguments json.RawMessage
	Output    json.RawMessage
}

func (ToolCall) String() string   { return "store.ToolCall{redacted}" }
func (ToolCall) GoString() string { return "store.ToolCall{redacted}" }

// RunResult 是重放所需的完整 Run 结果。
type RunResult struct {
	Run       Run
	IssueID   string
	Answer    string
	ToolCalls []ToolCall
}

func (RunResult) String() string   { return "store.RunResult{redacted}" }
func (RunResult) GoString() string { return "store.RunResult{redacted}" }

// ErrIdempotencyConflict 表示同 tenant 下幂等键已存在，但会话、问题或模式不同。
var ErrIdempotencyConflict = errors.New("store: idempotency key conflict")

// ErrRunNotFound 表示 Run 不存在，或不属于当前 tenant。
var ErrRunNotFound = errors.New("store: run not found")

// create_issue 启动与普通收尾相关错误。
var (
	ErrRunDraftBudget     = errors.New("store: run draft budget unavailable")
	ErrRunWorkflowManaged = errors.New("store: run is managed by workflow")
	ErrRunCommitUnknown   = errors.New("store: run start commit outcome unknown")
)

// 幂等唯一约束名：只有该约束冲突才允许按「已存在」重查。
const idempotencyUniqueConstraint = "agent_runs_idempotency_unique"

// rowQuerier 让同一段查询既能跑在事务内，也能跑在 pool 上。
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// StartRun 在一个事务里创建「用户消息 + running Run」。
//
// 事务很小：不调用模型，也不写 assistant 消息、工具记录或 token。
// 关键顺序：校验 -> 锁会话 -> 查幂等键 -> 追加消息 + 插入 Run -> 提交。
// 返回 created=false 表示命中完全相同的已有请求（不会插入任何新行）；
// 同 tenant 下幂等键已存在但会话、问题或模式不同时返回 ErrIdempotencyConflict。
func (s *Store) StartRun(ctx context.Context, params StartRunParams) (out Run, created bool, retErr error) {
	// 1. 参数校验：错误只带字段名，不回显问题、幂等键等原值。
	params, err := validateStartRun(params)
	if err != nil {
		return Run{}, false, err
	}
	// 参数校验后、访问 pool 前检查调用方 Context：已取消的请求不进入 SQL。
	if err := ctx.Err(); err != nil {
		return Run{}, false, fmt.Errorf("store: start run: %w", err)
	}

	// 单次操作超时：与调用方 Context 叠加，实际生效的是更早的 deadline。
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.pool == nil {
		return Run{}, false, errors.New("store: start run failed")
	}

	// 事务使用默认隔离级别（READ COMMITTED）：拿到会话行锁后，
	// 后续读能看到之前已提交的行。
	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return Run{}, false, storeOpError(opCtx, "start run")
	}
	defer func() {
		if err := rollbackTeamMemberTx(tx, "start run"); err != nil {
			out, created, retErr = Run{}, false, errors.Join(retErr, err)
		}
	}()

	var actors map[string]approvalActor
	if params.Mode == RunModeCreateIssue {
		actors, err = lockRunApplicants(opCtx, tx, params, false)
		if err != nil {
			return Run{}, false, err
		}
	}

	// 2. 锁目标会话，同时完成三件事：
	//    - 存在性检查：没有行就是会话不存在；
	//    - 租户隔离：tenant_id 不匹配等价于不存在；
	//    - 行锁：同会话的写入在这里排队，后进入者能看到前一个提交的 Run。
	var lockedID string
	err = tx.QueryRow(opCtx, `
		select id from conversations
		where tenant_id = $1 and id = $2 and created_by = $3
		for update`,
		params.TenantID, params.ConversationID, params.UserID,
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, false, ErrConversationNotFound
	}
	if err != nil {
		return Run{}, false, storeOpError(opCtx, "start run")
	}

	// 3. 按 (tenant, 幂等键) 查已有 Run，并 JOIN 出用户消息原文用于比较问题。
	//    这一步必须在会话锁之后：同会话同键的并发请求已经被行锁串行化。
	existing, existingQuestion, found, err := findRunByKey(opCtx, tx, params.TenantID, params.UserID, params.IdempotencyKey)
	if err != nil {
		return Run{}, false, storeOpError(opCtx, "start run")
	}
	if found {
		if existing.Status != RunStatusQueued && sameRunRequest(existing, params, existingQuestion) {
			// 同会话 + 同问题 + 同模式才是同一个逻辑请求的重试：返回原 Run，零写入。
			// 这里只做了只读查询，defer 会把空事务回滚。
			return existing, false, nil
		}
		// 键相同但会话、问题或模式不同，不能返回旧结果。
		return Run{}, false, ErrIdempotencyConflict
	}

	configSnapshot, err := loadRunConfigSnapshotTx(opCtx, tx)
	if err != nil {
		return Run{}, false, err
	}

	// create_issue 新建时先确认双方当前资格；重放不探测后来的候选变化。
	if params.Mode == RunModeCreateIssue {
		if err := actors[params.ApproverUserID].requireApprover(); err != nil {
			if errors.Is(err, ErrInvalidIdentityData) {
				return Run{}, false, err
			}
			return Run{}, false, ErrApprovalApproverUnavailable
		}
	}

	// 4. 新请求：在同一事务里追加 user 消息。
	//    appendMessageTx 会更新会话 updated_at、分配 sequence 并插入消息；
	//    之后任何一步失败都会让它一起回滚。
	if _, err := appendMessageTx(opCtx, tx, AppendMessageParams{
		TenantID:       params.TenantID,
		UserID:         params.UserID,
		ConversationID: params.ConversationID,
		ID:             params.UserMessageID,
		Role:           MessageRoleUser,
		Content:        params.Question,
	}); err != nil {
		return Run{}, false, err
	}

	// Workflow 的草拟期限必须在锁后、插入前固定；它不从客户端或 DB 超时生成。
	var draftDeadline any
	var executionVersion any
	var draftDeadlineAt *time.Time
	if params.Mode == RunModeCreateIssue {
		var dbNow time.Time
		if err := tx.QueryRow(opCtx, `select clock_timestamp()`).Scan(&dbNow); err != nil {
			return Run{}, false, storeOpError(opCtx, "start run")
		}
		remaining := time.Until(params.ParentDeadline)
		if remaining <= 0 {
			return Run{}, false, ErrRunDraftBudget
		}
		deadline := dbNow.Add(remaining).UTC().Truncate(time.Microsecond)
		draftDeadline = deadline
		draftDeadlineAt = &deadline
		executionVersion = 1
	}
	// Run 使用本次候选 ID；重放路径不会走到这里，因此候选 ID 不会覆盖本记录。
	run := Run{
		ID:              params.RunID,
		ConversationID:  params.ConversationID,
		UserMessageID:   params.UserMessageID,
		RequestID:       params.RequestID,
		Status:          RunStatusRunning,
		Model:           configSnapshot.Model,
		Config:          &configSnapshot,
		Mode:            params.Mode,
		ApproverUserID:  params.ApproverUserID,
		DraftDeadlineAt: draftDeadlineAt,
		ExecutionVersion: func() int {
			if executionVersion != nil {
				return 1
			}
			return 0
		}(),
	}
	// 插入 running Run：created_at 由数据库生成；
	// finished_at、assistant_message_id、error_code 保持 NULL，满足 CHECK 约束。
	err = tx.QueryRow(opCtx, `
		insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, mode, created_by,
			 config_version_id, config_revision, config_manifest_hash,
			 approver_user_id, draft_deadline_at, execution_version)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		returning created_at`,
		params.TenantID, params.RunID, params.ConversationID, params.UserMessageID,
		params.RequestID, params.IdempotencyKey, string(RunStatusRunning), configSnapshot.Model, params.Mode,
		params.UserID, configSnapshot.VersionID, configSnapshot.Revision, configSnapshot.ManifestHash,
		nullableString(params.ApproverUserID), draftDeadline, executionVersion,
	).Scan(&run.CreatedAt)
	if err != nil {
		if isIdempotencyConflict(err) {
			// 5. 只有「幂等键唯一约束」冲突才走这条兜底路径：
			//    不同会话不共享父行锁，可能同时通过「尚未存在」检查，
			//    失败方在这里整体回滚，再用同一个操作 Context 有界重查一次。
			//    request_id 等其他唯一冲突属于安全失败，不重查、不重放。
			if rollbackErr := rollbackTeamMemberTx(tx, "run conflict"); rollbackErr != nil {
				return Run{}, false, errors.Join(createIssueError(opCtx, "start run conflict", err), rollbackErr)
			}
			return s.replayAfterConflict(opCtx, params)
		}
		return Run{}, false, storeOpError(opCtx, "start run")
	}

	// 6. 提交后 user 消息与 Run 同时生效；任一步失败都会由 defer 回滚。
	if err := opCtx.Err(); err != nil {
		return Run{}, false, err
	}
	if err := tx.Commit(opCtx); err != nil {
		failure := createIssueError(opCtx, "commit run", err)
		if knownCommitRollback(err) || params.Mode != RunModeCreateIssue {
			return Run{}, false, failure
		}
		return Run{}, false, errors.Join(ErrRunCommitUnknown, failure)
	}
	return run, true, nil
}

// replayAfterConflict 在幂等键唯一冲突回滚后重查一次。
//
// 只重查一次、不循环；查到后仍然要比较会话、问题与模式，
// 不能因为键相同就把另一个会话的 Run 当作本次请求的成功重放。
func (s *Store) replayAfterConflict(ctx context.Context, params StartRunParams) (out Run, created bool, retErr error) {
	mode, err := normalizeRunMode(params.Mode)
	if err != nil {
		return Run{}, false, err
	}
	var q rowQuerier = s.pool
	if mode == RunModeCreateIssue {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return Run{}, false, createIssueError(ctx, "begin run replay", err)
		}
		defer func() {
			if err := rollbackTeamMemberTx(tx, "run replay"); err != nil {
				out, retErr = Run{}, errors.Join(retErr, err)
			}
		}()
		if _, err := lockRunApplicants(ctx, tx, params, true); err != nil {
			return Run{}, false, err
		}
		var id string
		err = tx.QueryRow(ctx, `select id from conversations where tenant_id=$1 and id=$2 and created_by=$3 for share`,
			params.TenantID, params.ConversationID, params.UserID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return Run{}, false, ErrConversationNotFound
		}
		if err != nil {
			return Run{}, false, createIssueError(ctx, "lock replay conversation", err)
		}
		q = tx
	}
	existing, existingQuestion, found, err := findRunByKey(ctx, q, params.TenantID, params.UserID, params.IdempotencyKey)
	if err != nil {
		return Run{}, false, storeOpError(ctx, "start run")
	}
	if !found {
		return Run{}, false, errors.New("store: start run failed")
	}
	if existing.ConversationID == params.ConversationID && existingQuestion == params.Question &&
		existing.Status != RunStatusQueued && sameRunRequest(existing, params, existingQuestion) {
		return existing, false, nil
	}
	return Run{}, false, ErrIdempotencyConflict
}

// findRunByKey 按 tenant + 用户 + 幂等键查找已有 Run，并读出重放比较所需的绑定快照。
func findRunByKey(ctx context.Context, q rowQuerier, tenantID, userID, idempotencyKey string) (Run, string, bool, error) {
	var run Run
	var status string
	var question string
	var draftDeadlineAt *time.Time
	var executionVersion *int
	var configVersionID *string
	var configRevision *int64
	var configManifestHash *string

	// 只按租户、创建者和幂等键读取；用户消息原文只用于事务内的精确重放比较。
	err := q.QueryRow(ctx, `
		select r.id, r.conversation_id, r.user_message_id, r.request_id, r.status, r.model, r.mode,
		       r.config_version_id, r.config_revision, r.config_manifest_hash,
		       coalesce(r.approver_user_id, ''), r.draft_deadline_at, r.execution_version,
		       r.created_at, m.content
		from agent_runs r
		join messages m
		  on m.tenant_id = r.tenant_id
		 and m.conversation_id = r.conversation_id
		 and m.id = r.user_message_id
		where r.tenant_id = $1 and r.created_by = $2 and r.idempotency_key = $3`,
		tenantID, userID, idempotencyKey,
	).Scan(&run.ID, &run.ConversationID, &run.UserMessageID, &run.RequestID, &status, &run.Model, &run.Mode,
		&configVersionID, &configRevision, &configManifestHash,
		&run.ApproverUserID, &draftDeadlineAt, &executionVersion, &run.CreatedAt, &question)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, "", false, nil
	}
	if err != nil {
		return Run{}, "", false, err
	}

	// 将 Workflow 字段恢复到内部模型；异步快照由异步入口在确认 queued 后单独读取。
	run.Status = RunStatus(status)
	run.DraftDeadlineAt = draftDeadlineAt
	if executionVersion != nil {
		run.ExecutionVersion = *executionVersion
	}
	if configVersionID != nil || configRevision != nil || configManifestHash != nil {
		if configVersionID == nil || configRevision == nil || configManifestHash == nil {
			return Run{}, "", false, ErrInvalidConfigActivation
		}
		run.Config = &RunConfigSnapshot{
			VersionID: *configVersionID, Revision: *configRevision, ManifestHash: *configManifestHash,
			Model: run.Model,
		}
		if err := validateRunConfigSnapshot(*run.Config); err != nil {
			return Run{}, "", false, err
		}
	}
	return run, question, true, nil
}

// sameRunRequest 比较幂等重放的业务绑定，不比较新候选 ID、模型或服务端预算。
func sameRunRequest(existing Run, params StartRunParams, question string) bool {
	return existing.ConversationID == params.ConversationID &&
		question == params.Question &&
		existing.Mode == params.Mode &&
		existing.ApproverUserID == params.ApproverUserID
}

// isIdempotencyConflict 判断错误是否来自幂等键唯一约束。
func isIdempotencyConflict(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505" && pgErr.ConstraintName == idempotencyUniqueConstraint
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// 预查只决定锁集合。命中原键不探测候选，锁住会话后仍需重新比较完整请求。
func lockRunApplicants(ctx context.Context, tx pgx.Tx, p StartRunParams, replay bool) (map[string]approvalActor, error) {
	if err := lockTeamMemberTenant(ctx, tx, p.TenantID); err != nil {
		return nil, err
	}
	if !replay {
		err := tx.QueryRow(ctx, `select exists(select 1 from agent_runs
			where tenant_id=$1 and created_by=$2 and idempotency_key=$3)`,
			p.TenantID, p.UserID, p.IdempotencyKey).Scan(&replay)
		if err != nil {
			return nil, createIssueError(ctx, "precheck run key", err)
		}
	}
	ids := []string{p.UserID}
	if !replay && p.Mode == RunModeCreateIssue {
		ids = append(ids, p.ApproverUserID)
	}
	actors, err := lockApprovalActors(ctx, tx, p.TenantID, ids...)
	if err != nil {
		return nil, err
	}
	return actors, actors[p.UserID].requireRequester()
}

// normalizeRunStartParams 校验并规范化同步、异步入口共用的 Run 字段。
//
// 它不校验 ParentDeadline：该字段只属于同步 create_issue 草拟预算，
// 异步任务使用自己的服务端预算和凭证到期时间。
func normalizeRunStartParams(params StartRunParams) (StartRunParams, error) {
	// 先统一模式和可修剪文本，确保同步、异步入口对同一个请求得到同一规范化值。
	mode, err := normalizeRunMode(params.Mode)
	if err != nil {
		return params, err
	}
	params.Mode = mode
	if !validIdentityID(params.TenantID) {
		return params, invalidInput("tenant_id")
	}
	params.ConversationID = strings.TrimSpace(params.ConversationID)
	params.RunID = strings.TrimSpace(params.RunID)
	params.UserMessageID = strings.TrimSpace(params.UserMessageID)
	params.RequestID = strings.TrimSpace(params.RequestID)
	params.IdempotencyKey = strings.TrimSpace(params.IdempotencyKey)
	params.Model = strings.TrimSpace(params.Model)
	params.Question = strings.TrimSpace(params.Question)

	// 公共标识和模型名只做字段级合法性校验，错误只暴露字段名，不回显业务内容。
	textFields := []struct {
		name  string
		value string
	}{
		{"tenant_id", params.TenantID},
		{"conversation_id", params.ConversationID},
		{"run_id", params.RunID},
		{"user_message_id", params.UserMessageID},
		{"request_id", params.RequestID},
		{"model", params.Model},
	}
	for _, field := range textFields {
		if field.value == "" || !validText(field.value) {
			return params, invalidInput(field.name)
		}
	}

	if !validIdentityID(params.UserID) {
		return params, invalidInput("user_id")
	}
	if params.Question == "" || !validText(params.Question) {
		return params, invalidInput("question")
	}
	if !validIdempotencyKey(params.IdempotencyKey) {
		return params, invalidInput("idempotency_key")
	}

	// create_issue 的候选人和 Run ID 属于两种入口共用的业务绑定；
	// ParentDeadline 留给同步校验，避免异步任务继承 HTTP 请求期限。
	if params.Mode == RunModeCreateIssue {
		if !workflowRunID.MatchString(params.RunID) {
			return params, invalidInput("run_id")
		}
		if !validTeamMemberID(params.ApproverUserID) || params.ApproverUserID == params.UserID {
			return params, invalidInput("approver_user_id")
		}
	} else if params.ApproverUserID != "" {
		return params, invalidInput("approver_user_id")
	}
	return params, nil
}

// validateStartRun 校验同步 Run 的公共字段和 create_issue 父请求期限。
// 异步入口复用 normalizeRunStartParams，不会把 HTTP 请求期限带入持久任务。
func validateStartRun(params StartRunParams) (StartRunParams, error) {
	params, err := normalizeRunStartParams(params)
	if err != nil {
		return params, err
	}
	if params.Mode == RunModeCreateIssue && params.ParentDeadline.IsZero() {
		return params, invalidInput("parent_deadline")
	}
	return params, nil
}

// validIdempotencyKey 要求 1~128 字节，且每个字节都是可见 ASCII（0x21~0x7e）。
//
// 拒绝内部空格、控制字符、NUL 与非 ASCII，避免 Unicode 规范化或 Header
// 编码差异破坏幂等语义。
func validIdempotencyKey(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// GetRunResult 读取一次 Run 的完整结果，供幂等重放使用。
//
// succeeded 才加载 assistant 内容与工具记录；running/failed/canceled 不伪造
// Answer 或工具。不存在或跨 tenant 返回 ErrRunNotFound。
func (s *Store) GetRunResult(ctx context.Context, tenantID, userID, runID string) (RunResult, error) {
	runID = strings.TrimSpace(runID)

	if !validIdentityID(tenantID) {
		return RunResult{}, invalidInput("tenant_id")
	}
	if !validIdentityID(userID) {
		return RunResult{}, invalidInput("user_id")
	}
	if runID == "" || !validText(runID) {
		return RunResult{}, invalidInput("run_id")
	}
	if err := ctx.Err(); err != nil {
		return RunResult{}, fmt.Errorf("store: get run: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.pool == nil {
		return RunResult{}, errors.New("store: get run failed")
	}

	// 三列 token 先扫描到指针，用于区分「全部 NULL」与「部分 NULL」。
	var promptTokens, completionTokens, totalTokens *int64
	var status string
	var result RunResult
	var answer *string
	var documentAnswer []byte

	var executionVersion *int
	var assistantMessageID, analysisSummary *string
	var errorCode, errorStage, errorOp *string
	var userRole, userContent *string
	var asyncContractVersion *int
	var asyncDeadline *time.Time
	var asyncProfileHash, asyncInputHash, asyncDispatchStatus, asyncStreamID *string
	var asyncAttemptedAt, asyncPublishedAt *time.Time
	var configVersionID *string
	var configRevision *int64
	var configManifestHash *string
	err := s.pool.QueryRow(opCtx, `
		select r.id, r.conversation_id, r.user_message_id,
		       r.assistant_message_id,
		       r.request_id, r.status, r.model, r.mode, r.document_answer,
		       r.config_version_id, r.config_revision, r.config_manifest_hash,
		       r.analysis_summary, r.error_code, r.error_stage, r.error_op,
		       r.prompt_tokens, r.completion_tokens, r.total_tokens,
		       coalesce(r.approver_user_id, ''), r.draft_deadline_at, r.execution_version,
		       r.created_at, r.finished_at, m.content, u.role, u.content,
		       r.async_contract_version, r.async_deadline_at, r.async_profile_hash,
		       r.async_input_hash, r.async_dispatch_status, r.async_stream_id,
		       r.async_dispatch_attempted_at, r.async_published_at
		from agent_runs r
		left join messages m
		  on m.tenant_id = r.tenant_id
		 and m.conversation_id = r.conversation_id
		 and m.id = r.assistant_message_id
		left join messages u
		  on u.tenant_id = r.tenant_id
		 and u.conversation_id = r.conversation_id
		 and u.id = r.user_message_id
		where r.tenant_id = $1 and r.id = $2 and r.created_by = $3`,
		tenantID, runID, userID,
	).Scan(
		&result.Run.ID, &result.Run.ConversationID, &result.Run.UserMessageID,
		&assistantMessageID,
		&result.Run.RequestID, &status, &result.Run.Model, &result.Run.Mode, &documentAnswer,
		&configVersionID, &configRevision, &configManifestHash,
		&analysisSummary, &errorCode, &errorStage, &errorOp,
		&promptTokens, &completionTokens, &totalTokens,
		&result.Run.ApproverUserID, &result.Run.DraftDeadlineAt, &executionVersion,
		&result.Run.CreatedAt, &result.Run.FinishedAt,
		&answer, &userRole, &userContent,
		&asyncContractVersion, &asyncDeadline, &asyncProfileHash, &asyncInputHash, &asyncDispatchStatus,
		&asyncStreamID, &asyncAttemptedAt, &asyncPublishedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunResult{}, ErrRunNotFound
	}
	if err != nil {
		// 首查失败时尚未取得模式，不能等到 Workflow 分流后才标记快照超时。
		return RunResult{}, runSnapshotError(storeOpError(opCtx, "get run"))
	}
	result.Run.Status = RunStatus(status)
	result.Run.AssistantMessageID = stringValue(assistantMessageID)
	result.Run.AnalysisSummary = stringValue(analysisSummary)
	result.Run.ErrorCode = stringValue(errorCode)
	result.Run.ErrorStage = stringValue(errorStage)
	result.Run.ErrorOp = stringValue(errorOp)
	result.Answer = stringValue(answer)
	if configVersionID != nil || configRevision != nil || configManifestHash != nil {
		if configVersionID == nil || configRevision == nil || configManifestHash == nil {
			return RunResult{}, ErrInvalidConfigActivation
		}
		result.Run.Config = &RunConfigSnapshot{
			VersionID: *configVersionID, Revision: *configRevision, ManifestHash: *configManifestHash,
			Model: result.Run.Model,
		}
		if err := validateRunConfigSnapshot(*result.Run.Config); err != nil {
			return RunResult{}, err
		}
	}
	asyncSnapshot, err := asyncSnapshotFromColumnsForRead(result.Run.Status, result.Run.CreatedAt, asyncContractVersion,
		asyncDeadline, asyncProfileHash, asyncInputHash, asyncDispatchStatus,
		asyncStreamID, asyncAttemptedAt, asyncPublishedAt)
	if err != nil {
		return RunResult{}, err
	}
	result.Run.Async = asyncSnapshot
	if result.Run.Mode == RunModeCreateIssue {
		// 此处只做模式分流，不能拼接两次读取的字段。完整证据由同一条语句重新取得。
		snapshot, err := s.getIssueRun(opCtx, tenantID, userID, runID)
		return snapshot, runSnapshotError(err)
	}
	if executionVersion != nil || result.Run.ApproverUserID != "" || result.Run.DraftDeadlineAt != nil {
		return RunResult{}, ErrInvalidApprovalData
	}
	if result.Run.Async != nil {
		if userRole == nil || MessageRole(*userRole) != MessageRoleUser || userContent == nil ||
			asyncInputHashForStored(tenantID, userID, result.Run.ConversationID,
				result.Run.Mode, result.Run.ApproverUserID, *userContent) != result.Run.Async.InputHash {
			return RunResult{}, ErrInvalidAsyncRunData
		}
		if result.Run.Status == RunStatusQueued &&
			(assistantMessageID != nil || analysisSummary != nil || errorCode != nil ||
				errorStage != nil || errorOp != nil || answer != nil ||
				promptTokens != nil || completionTokens != nil || totalTokens != nil) {
			return RunResult{}, ErrInvalidAsyncRunData
		}
	}
	// 只读已存快照；即使文档已更新，也不能用新检索结果替换历史引用。
	result.Run.DocumentAnswer, err = decodeRunDocumentAnswer(result.Run.Mode, result.Run.Status, documentAnswer)
	if err != nil {
		return RunResult{}, err
	}

	// token 三列必须同时有值或同时为 NULL。
	nonNull := 0
	for _, value := range []*int64{promptTokens, completionTokens, totalTokens} {
		if value != nil {
			nonNull++
		}
	}
	switch nonNull {
	case 0:
		result.Run.TokenUsage = nil
	case 3:
		result.Run.TokenUsage = &TokenUsage{
			PromptTokens:     *promptTokens,
			CompletionTokens: *completionTokens,
			TotalTokens:      *totalTokens,
		}
	default:
		return RunResult{}, errors.New("store: get run failed")
	}

	if result.Run.Status != RunStatusSucceeded {
		return result, nil
	}

	toolCalls, err := loadToolCalls(opCtx, s.pool, tenantID, runID)
	if err != nil {
		return RunResult{}, err
	}
	result.ToolCalls = toolCalls
	return result, nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// deriveRunStatus 用数据库时钟派生草拟/审批超时，不写回数据库。
func deriveRunStatus(run *Run, now time.Time) error {
	if run.Mode != RunModeCreateIssue {
		return nil
	}
	if run.Status == RunStatusRunning {
		if run.DraftDeadlineAt == nil {
			return ErrInvalidApprovalData
		}
		if !now.Before(*run.DraftDeadlineAt) {
			run.Status = RunStatusFailed
			run.ErrorCode = "ISSUE_DRAFT_TIMEOUT"
			run.FinishedAt = run.DraftDeadlineAt
		}
		return nil
	}
	if run.Status == RunStatusWaitingApproval {
		if run.Approval == nil {
			return ErrInvalidApprovalData
		}
		if run.Approval.Status != ApprovalStatusPending {
			return ErrInvalidApprovalData
		}
		if !now.Before(run.Approval.ExpiresAt) {
			run.Status = RunStatusFailed
			run.ErrorCode = "APPROVAL_EXPIRED"
			run.FinishedAt = &run.Approval.ExpiresAt
			run.Approval.Status = ApprovalStatusExpired
		}
	}
	return nil
}

// loadToolCalls 读取一次 Run 的工具记录，并按 sequence 升序返回。
func loadToolCalls(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, tenantID, runID string) ([]ToolCall, error) {
	rows, err := q.Query(ctx, `
		select id, sequence, tool_name, arguments, output
		from tool_calls
		where tenant_id = $1 and run_id = $2
		order by sequence`,
		tenantID, runID,
	)
	if err != nil {
		return nil, storeOpError(ctx, "get run")
	}
	defer rows.Close()

	var calls []ToolCall
	for rows.Next() {
		var call ToolCall
		var arguments, output []byte
		if err := rows.Scan(&call.ID, &call.Sequence, &call.ToolName, &arguments, &output); err != nil {
			return nil, storeOpError(ctx, "get run")
		}
		call.Arguments = cloneRaw(arguments)
		call.Output = cloneRaw(output)
		calls = append(calls, call)
	}
	if err := rows.Err(); err != nil {
		return nil, storeOpError(ctx, "get run")
	}
	return calls, nil
}

// cloneRaw 复制 JSON 原始字节，避免查询结果与调用方共享底层数组。
func cloneRaw(raw []byte) json.RawMessage {
	if raw == nil {
		return nil
	}
	cloned := make(json.RawMessage, len(raw))
	copy(cloned, raw)
	return cloned
}
