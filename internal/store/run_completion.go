package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const (
	// maxFinishToolCalls 与 Agent 的单次 Run 工具预算一致。
	maxFinishToolCalls = 6
	// maxErrorFieldBytes 是 error_code/stage/op 的长度上限。
	maxErrorFieldBytes = 200
	// maxToolJSONBytes 是单个工具参数或输出的字节上限。
	maxToolJSONBytes = 64 << 10
)

// FinishToolCallParams 是一次成功工具调用的持久化入参。
type FinishToolCallParams struct {
	ToolName  string
	Arguments json.RawMessage
	Output    json.RawMessage
}

// FinishRunParams 是成功收尾的入参。
type FinishRunParams struct {
	TenantID string
	// UserID 是开始执行时取得的可信用户；收尾仍验证资源归属。
	UserID             string
	RunID              string
	AssistantMessageID string
	Answer             string
	AnalysisSummary    string
	ToolCalls          []FinishToolCallParams
	TokenUsage         *TokenUsage
	Mode               RunMode
	DocumentAnswer     *DocumentAnswer
}

// FailRunParams 是失败/取消收尾的入参。
type FailRunParams struct {
	TenantID string
	// UserID 是开始执行时取得的可信用户；失败收尾仍验证资源归属，不要求当前角色。
	UserID     string
	RunID      string
	Status     RunStatus
	ErrorCode  string
	ErrorStage string
	ErrorOp    string
}

// ErrRunNotRunning 表示 Run 已经处于终态，不能再收尾。
var ErrRunNotRunning = errors.New("store: run is not running")

// FinishRun 在一个事务里把 running Run 收尾为 succeeded：
// 写 assistant 消息、工具记录、引用快照，并更新终态与 token。
//
// 任一步失败整体回滚，Run 保持 running，不会留下半条成功结果。
func (s *Store) FinishRun(ctx context.Context, params FinishRunParams) (Run, error) {
	params, err := validateFinishRun(params)
	if err != nil {
		return Run{}, err
	}
	snapshot, err := encodeDocumentAnswer(params.DocumentAnswer)
	if err != nil {
		return Run{}, err
	}
	// 在校验后复制，既保留 nil 与空数组的区别，也避免为非法大结果分配副本。
	params.DocumentAnswer = cloneDocumentAnswer(params.DocumentAnswer)
	if err := ctx.Err(); err != nil {
		return Run{}, fmt.Errorf("store: finish run: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.pool == nil {
		return Run{}, errors.New("store: finish run failed")
	}

	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return Run{}, storeOpError(opCtx, "finish run")
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(opCtx)) }()

	run, err := lockRunningRun(opCtx, tx, params.TenantID, params.UserID, params.RunID)
	if err != nil {
		return Run{}, err
	}
	if run.Mode == RunModeCreateIssue {
		return Run{}, ErrRunWorkflowManaged
	}
	// 必须以已锁定的 Run 模式为准，不能把另一种执行结果写进此 Run。
	// 在追加消息之前拒绝，避免模式不一致产生任何部分写入。
	if run.Mode != params.Mode {
		return Run{}, invalidInput("mode")
	}

	// assistant 消息与工具记录都挂在同一个 Run 下，必须同一事务提交。
	if _, err := appendMessageTx(opCtx, tx, AppendMessageParams{
		TenantID:       params.TenantID,
		UserID:         params.UserID,
		ConversationID: run.ConversationID,
		ID:             params.AssistantMessageID,
		Role:           MessageRoleAssistant,
		Content:        params.Answer,
	}); err != nil {
		return Run{}, err
	}

	for index, call := range params.ToolCalls {
		sequence := index + 1
		// 工具 ID 由 sequence 确定，只在 Run 内唯一，不需要额外随机源。
		if _, err := tx.Exec(opCtx, `
			insert into tool_calls (tenant_id, run_id, id, sequence, tool_name, arguments, output)
			values ($1, $2, $3, $4, $5, $6, $7)`,
			params.TenantID, params.RunID, fmt.Sprintf("tool_%d", sequence),
			sequence, call.ToolName, []byte(call.Arguments), []byte(call.Output),
		); err != nil {
			return Run{}, storeOpError(opCtx, "finish run")
		}
	}

	var promptTokens, completionTokens, totalTokens *int64
	if params.TokenUsage != nil {
		promptTokens = &params.TokenUsage.PromptTokens
		completionTokens = &params.TokenUsage.CompletionTokens
		totalTokens = &params.TokenUsage.TotalTokens
	}

	// 状态更新带 status='running' 条件：并发收尾时后到者不会覆盖终态。
	var finishedAt any
	err = tx.QueryRow(opCtx, `
		update agent_runs
		set status = $3,
		    assistant_message_id = $4,
		    analysis_summary = $5,
		    prompt_tokens = $6,
		    completion_tokens = $7,
		    total_tokens = $8,
		    document_answer = $9,
		    error_code = null,
		    error_stage = null,
		    error_op = null,
		    finished_at = now()
		where tenant_id = $1 and id = $2 and created_by = $10 and status = 'running'
		returning finished_at`,
		params.TenantID, params.RunID, string(RunStatusSucceeded),
		params.AssistantMessageID, params.AnalysisSummary,
		promptTokens, completionTokens, totalTokens, snapshot, params.UserID,
	).Scan(&finishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrRunNotRunning
	}
	if err != nil {
		return Run{}, storeOpError(opCtx, "finish run")
	}

	if err := tx.Commit(opCtx); err != nil {
		return Run{}, storeOpError(opCtx, "finish run")
	}

	run.AssistantMessageID = params.AssistantMessageID
	run.AnalysisSummary = params.AnalysisSummary
	run.Status = RunStatusSucceeded
	run.TokenUsage = params.TokenUsage
	run.DocumentAnswer = params.DocumentAnswer
	run.FinishedAt = finishedAtTime(finishedAt)
	return run, nil
}

// FailRun 在一个事务里把 running Run 收尾为 failed 或 canceled。
//
// 不写 assistant 消息与工具记录；已结束的 Run 不能被覆盖。
func (s *Store) FailRun(ctx context.Context, params FailRunParams) (Run, error) {
	params, err := validateFailRun(params)
	if err != nil {
		return Run{}, err
	}
	if err := ctx.Err(); err != nil {
		return Run{}, fmt.Errorf("store: fail run: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.pool == nil {
		return Run{}, errors.New("store: fail run failed")
	}

	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return Run{}, storeOpError(opCtx, "fail run")
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(opCtx)) }()

	run, err := lockRunningRun(opCtx, tx, params.TenantID, params.UserID, params.RunID)
	if err != nil {
		return Run{}, err
	}
	if run.Mode == RunModeCreateIssue {
		return Run{}, ErrRunWorkflowManaged
	}

	var errorStage, errorOp any
	if params.ErrorStage != "" {
		errorStage = params.ErrorStage
	}
	if params.ErrorOp != "" {
		errorOp = params.ErrorOp
	}

	var finishedAt any
	err = tx.QueryRow(opCtx, `
		update agent_runs
		set status = $3,
		    error_code = $4,
		    error_stage = $5,
		    error_op = $6,
		    finished_at = now()
		where tenant_id = $1 and id = $2 and created_by = $7 and status = 'running'
		returning finished_at`,
		params.TenantID, params.RunID, string(params.Status),
		params.ErrorCode, errorStage, errorOp, params.UserID,
	).Scan(&finishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrRunNotRunning
	}
	if err != nil {
		return Run{}, storeOpError(opCtx, "fail run")
	}

	if err := tx.Commit(opCtx); err != nil {
		return Run{}, storeOpError(opCtx, "fail run")
	}

	run.Status = params.Status
	run.ErrorCode = params.ErrorCode
	run.ErrorStage = params.ErrorStage
	run.ErrorOp = params.ErrorOp
	run.FinishedAt = finishedAtTime(finishedAt)
	return run, nil
}

// lockRunningRun 锁定 Run 并返回其当前标量；不存在或非 running 返回哨兵。
func lockRunningRun(ctx context.Context, tx pgx.Tx, tenantID, userID, runID string) (Run, error) {
	var run Run
	var status string
	// 收尾统一按「Run 行锁 -> 会话锁」顺序：不属于该用户的 Run 与不存在同样处理，
	// 不泄露存在性；随后 appendMessageTx 再锁定会话时不会与 StartRun 形成交叉等待。
	err := tx.QueryRow(ctx, `
		select id, conversation_id, user_message_id, request_id, status, model, mode, created_at
		from agent_runs
		where tenant_id = $1 and id = $2 and created_by = $3
		for update`,
		tenantID, runID, userID,
	).Scan(&run.ID, &run.ConversationID, &run.UserMessageID, &run.RequestID,
		&status, &run.Model, &run.Mode, &run.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrRunNotFound
	}
	if err != nil {
		return Run{}, storeOpError(ctx, "lock run")
	}

	run.Status = RunStatus(status)
	if run.Status != RunStatusRunning {
		return Run{}, ErrRunNotRunning
	}
	return run, nil
}

// finishedAtTime 把扫描到的 timestamptz 转成指针。
func finishedAtTime(value any) *time.Time {
	if value == nil {
		return nil
	}
	if t, ok := value.(time.Time); ok {
		return &t
	}
	return nil
}

// validateFinishRun 校验并规范化成功收尾参数。
func validateFinishRun(params FinishRunParams) (FinishRunParams, error) {
	mode, err := normalizeRunMode(params.Mode)
	if err != nil {
		return params, err
	}
	params.Mode = mode
	if mode == RunModeCreateIssue {
		return params, ErrRunWorkflowManaged
	}
	if (mode == RunModeDocuments) != (params.DocumentAnswer != nil) {
		return params, invalidInput("document_answer")
	}
	params.RunID = strings.TrimSpace(params.RunID)
	params.AssistantMessageID = strings.TrimSpace(params.AssistantMessageID)
	params.Answer = strings.TrimSpace(params.Answer)
	params.AnalysisSummary = strings.TrimSpace(params.AnalysisSummary)

	if !validIdentityID(params.TenantID) {
		return params, invalidInput("tenant_id")
	}
	if !validIdentityID(params.UserID) {
		return params, invalidInput("user_id")
	}
	if params.RunID == "" || !validText(params.RunID) {
		return params, invalidInput("run_id")
	}
	if params.AssistantMessageID == "" || !validText(params.AssistantMessageID) {
		return params, invalidInput("assistant_message_id")
	}
	if params.Answer == "" || !validText(params.Answer) {
		return params, invalidInput("answer")
	}
	if params.AnalysisSummary == "" || !validText(params.AnalysisSummary) {
		return params, invalidInput("analysis_summary")
	}
	if len(params.ToolCalls) > maxFinishToolCalls {
		return params, invalidInput("tool_calls")
	}

	for index, call := range params.ToolCalls {
		call.ToolName = strings.TrimSpace(call.ToolName)
		if call.ToolName == "" || !validText(call.ToolName) || len(call.ToolName) > maxErrorFieldBytes {
			return params, invalidInput(fmt.Sprintf("tool_calls[%d].tool_name", index))
		}
		if !validToolJSON(call.Arguments) {
			return params, invalidInput(fmt.Sprintf("tool_calls[%d].arguments", index))
		}
		if !validToolJSON(call.Output) {
			return params, invalidInput(fmt.Sprintf("tool_calls[%d].output", index))
		}
		params.ToolCalls[index] = call
	}

	if params.TokenUsage != nil {
		usage := *params.TokenUsage
		if usage.PromptTokens < 0 || usage.CompletionTokens < 0 || usage.TotalTokens < 0 {
			return params, invalidInput("token_usage")
		}
		if usage.PromptTokens > math.MaxInt64-usage.CompletionTokens ||
			usage.PromptTokens+usage.CompletionTokens != usage.TotalTokens {
			return params, invalidInput("token_usage")
		}
	}
	return params, nil
}

// validateFailRun 校验并规范化失败/取消收尾参数。
func validateFailRun(params FailRunParams) (FailRunParams, error) {
	params.RunID = strings.TrimSpace(params.RunID)
	params.ErrorCode = strings.TrimSpace(params.ErrorCode)
	params.ErrorStage = strings.TrimSpace(params.ErrorStage)
	params.ErrorOp = strings.TrimSpace(params.ErrorOp)

	if !validIdentityID(params.TenantID) {
		return params, invalidInput("tenant_id")
	}
	if !validIdentityID(params.UserID) {
		return params, invalidInput("user_id")
	}
	if params.RunID == "" || !validText(params.RunID) {
		return params, invalidInput("run_id")
	}
	switch params.Status {
	case RunStatusFailed, RunStatusCanceled:
	default:
		return params, invalidInput("status")
	}
	if params.ErrorCode == "" || !validText(params.ErrorCode) || len(params.ErrorCode) > maxErrorFieldBytes {
		return params, invalidInput("error_code")
	}
	if params.ErrorStage != "" && (!validText(params.ErrorStage) || len(params.ErrorStage) > maxErrorFieldBytes) {
		return params, invalidInput("error_stage")
	}
	if params.ErrorOp != "" && (!validText(params.ErrorOp) || len(params.ErrorOp) > maxErrorFieldBytes) {
		return params, invalidInput("error_op")
	}
	return params, nil
}

// validToolJSON 要求工具参数/输出是有界、合法 UTF-8、无重复 key、无 NUL 的单个 JSON object。
//
// PostgreSQL jsonb 会拒绝 NUL；提前在 Store 校验，避免收尾事务里变成 500。
func validToolJSON(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > maxToolJSONBytes || !utf8.Valid(raw) {
		return false
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return false
	}
	if err := walkJSONObject(decoder); err != nil {
		return false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

// walkJSONObject 递归检查 object 的 key 与值，拒绝重复 key 与 NUL。
func walkJSONObject(decoder *json.Decoder) error {
	seen := make(map[string]struct{})
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok || strings.ContainsRune(key, 0) {
			return errInvalidToolJSON
		}
		if _, duplicate := seen[key]; duplicate {
			return errInvalidToolJSON
		}
		seen[key] = struct{}{}

		if err := walkJSONValue(decoder); err != nil {
			return err
		}
	}
	_, err := decoder.Token() // 消费 '}'
	return err
}

// walkJSONValue 递归检查单个值。
func walkJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}

	switch value := token.(type) {
	case string:
		if strings.ContainsRune(value, 0) {
			return errInvalidToolJSON
		}
	case json.Delim:
		switch value {
		case '{':
			return walkJSONObject(decoder)
		case '[':
			for decoder.More() {
				if err := walkJSONValue(decoder); err != nil {
					return err
				}
			}
			_, err := decoder.Token() // 消费 ']'
			return err
		}
	}
	return nil
}

// errInvalidToolJSON 是内部哨兵，不出现在对外错误文本中。
var errInvalidToolJSON = errors.New("store: invalid tool json")
