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

// RunStatus 是 Run 的状态。本阶段只创建 running，收尾状态属于第 4 阶段。
type RunStatus string

// RunStatusRunning 表示 Run 已创建、尚未执行完成。
const RunStatusRunning RunStatus = "running"

// 其余终态由第 4 阶段的收尾流程写入。
const (
	RunStatusSucceeded RunStatus = "succeeded"
	RunStatusFailed    RunStatus = "failed"
	RunStatusCanceled  RunStatus = "canceled"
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
}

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
	AnalysisSummary    string
	ErrorCode          string
	ErrorStage         string
	ErrorOp            string
	TokenUsage         *TokenUsage
	DocumentAnswer     *DocumentAnswer
	CreatedAt          time.Time
	FinishedAt         *time.Time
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

// RunResult 是重放所需的完整 Run 结果。
type RunResult struct {
	Run       Run
	Answer    string
	ToolCalls []ToolCall
}

// ErrIdempotencyConflict 表示同 tenant 下幂等键已存在，但会话、问题或模式不同。
var ErrIdempotencyConflict = errors.New("store: idempotency key conflict")

// ErrRunNotFound 表示 Run 不存在，或不属于当前 tenant。
var ErrRunNotFound = errors.New("store: run not found")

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
func (s *Store) StartRun(ctx context.Context, params StartRunParams) (Run, bool, error) {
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
	defer func() { _ = tx.Rollback(context.WithoutCancel(opCtx)) }()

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
		if existing.ConversationID == params.ConversationID && existingQuestion == params.Question && existing.Mode == params.Mode {
			// 同会话 + 同问题 + 同模式才是同一个逻辑请求的重试：返回原 Run，零写入。
			// 这里只做了只读查询，defer 会把空事务回滚。
			return existing, false, nil
		}
		// 键相同但会话、问题或模式不同，不能返回旧结果。
		return Run{}, false, ErrIdempotencyConflict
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

	// Run 使用本次候选 ID；重放路径不会走到这里，因此候选 ID 不会覆盖原记录。
	run := Run{
		ID:             params.RunID,
		ConversationID: params.ConversationID,
		UserMessageID:  params.UserMessageID,
		RequestID:      params.RequestID,
		Status:         RunStatusRunning,
		Model:          params.Model,
		Mode:           params.Mode,
	}
	// 插入 running Run：created_at 由数据库生成；
	// finished_at、assistant_message_id、error_code 保持 NULL，满足 CHECK 约束。
	err = tx.QueryRow(opCtx, `
		insert into agent_runs
			(tenant_id, id, conversation_id, user_message_id, request_id, idempotency_key, status, model, mode, created_by)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		returning created_at`,
		params.TenantID, params.RunID, params.ConversationID, params.UserMessageID,
		params.RequestID, params.IdempotencyKey, string(RunStatusRunning), params.Model, params.Mode,
		params.UserID,
	).Scan(&run.CreatedAt)
	if err != nil {
		if isIdempotencyConflict(err) {
			// 5. 只有「幂等键唯一约束」冲突才走这条兜底路径：
			//    不同会话不共享父行锁，可能同时通过「尚未存在」检查，
			//    失败方在这里整体回滚，再用同一个操作 Context 有界重查一次。
			//    request_id 等其他唯一冲突属于安全失败，不重查、不重放。
			_ = tx.Rollback(context.WithoutCancel(opCtx))
			return s.replayAfterConflict(opCtx, params)
		}
		return Run{}, false, storeOpError(opCtx, "start run")
	}

	// 6. 提交后 user 消息与 Run 同时生效；任一步失败都会由 defer 回滚。
	if err := tx.Commit(opCtx); err != nil {
		return Run{}, false, storeOpError(opCtx, "start run")
	}
	return run, true, nil
}

// replayAfterConflict 在幂等键唯一冲突回滚后重查一次。
//
// 只重查一次、不循环；查到后仍然要比较会话、问题与模式，
// 不能因为键相同就把另一个会话的 Run 当作本次请求的成功重放。
func (s *Store) replayAfterConflict(ctx context.Context, params StartRunParams) (Run, bool, error) {
	mode, err := normalizeRunMode(params.Mode)
	if err != nil {
		return Run{}, false, err
	}
	existing, existingQuestion, found, err := findRunByKey(ctx, s.pool, params.TenantID, params.UserID, params.IdempotencyKey)
	if err != nil {
		return Run{}, false, storeOpError(ctx, "start run")
	}
	if !found {
		return Run{}, false, errors.New("store: start run failed")
	}
	if existing.ConversationID == params.ConversationID && existingQuestion == params.Question && existing.Mode == mode {
		return existing, false, nil
	}
	return Run{}, false, ErrIdempotencyConflict
}

// findRunByKey 按 tenant + 幂等键查找已有 Run，并 JOIN 出用户消息内容用于比较问题。
func findRunByKey(ctx context.Context, q rowQuerier, tenantID, userID, idempotencyKey string) (Run, string, bool, error) {
	var run Run
	var status string
	var question string

	err := q.QueryRow(ctx, `
		select r.id, r.conversation_id, r.user_message_id, r.request_id, r.status, r.model, r.mode, r.created_at, m.content
		from agent_runs r
		join messages m
		  on m.tenant_id = r.tenant_id
		 and m.conversation_id = r.conversation_id
		 and m.id = r.user_message_id
		where r.tenant_id = $1 and r.created_by = $2 and r.idempotency_key = $3`,
		tenantID, userID, idempotencyKey,
	).Scan(&run.ID, &run.ConversationID, &run.UserMessageID, &run.RequestID, &status, &run.Model, &run.Mode, &run.CreatedAt, &question)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, "", false, nil
	}
	if err != nil {
		return Run{}, "", false, err
	}

	run.Status = RunStatus(status)
	return run, question, true, nil
}

// isIdempotencyConflict 判断错误是否来自幂等键唯一约束。
func isIdempotencyConflict(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505" && pgErr.ConstraintName == idempotencyUniqueConstraint
}

// validateStartRun 校验并规范化入参；错误只含字段名，不回显值。
func validateStartRun(params StartRunParams) (StartRunParams, error) {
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
	var answer string
	var documentAnswer []byte

	err := s.pool.QueryRow(opCtx, `
		select r.id, r.conversation_id, r.user_message_id,
		       coalesce(r.assistant_message_id, ''),
		       r.request_id, r.status, r.model, r.mode, r.document_answer,
		       coalesce(r.analysis_summary, ''),
		       coalesce(r.error_code, ''),
		       coalesce(r.error_stage, ''),
		       coalesce(r.error_op, ''),
		       r.prompt_tokens, r.completion_tokens, r.total_tokens,
		       r.created_at, r.finished_at,
		       coalesce(m.content, '')
		from agent_runs r
		left join messages m
		  on m.tenant_id = r.tenant_id
		 and m.conversation_id = r.conversation_id
		 and m.id = r.assistant_message_id
		where r.tenant_id = $1 and r.id = $2 and r.created_by = $3`,
		tenantID, runID, userID,
	).Scan(
		&result.Run.ID, &result.Run.ConversationID, &result.Run.UserMessageID,
		&result.Run.AssistantMessageID,
		&result.Run.RequestID, &status, &result.Run.Model, &result.Run.Mode, &documentAnswer,
		&result.Run.AnalysisSummary,
		&result.Run.ErrorCode, &result.Run.ErrorStage, &result.Run.ErrorOp,
		&promptTokens, &completionTokens, &totalTokens,
		&result.Run.CreatedAt, &result.Run.FinishedAt,
		&answer,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunResult{}, ErrRunNotFound
	}
	if err != nil {
		return RunResult{}, storeOpError(opCtx, "get run")
	}

	result.Run.Status = RunStatus(status)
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

	result.Answer = answer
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
