package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
)

// 创建 Run 的接口常量。
const (
	// idempotencyKeyHeader 是幂等键请求头，本阶段必填。
	idempotencyKeyHeader = "Idempotency-Key"
	// maxIdempotencyKeyBytes 是幂等键的最大字节数。
	maxIdempotencyKeyBytes = 128
	// codeIdempotencyConflict 表示同键被复用于不同会话、问题或模式。
	codeIdempotencyConflict = "IDEMPOTENCY_CONFLICT"
	// codeRunInProgress 表示重放时原 Run 仍处于 running。
	codeRunInProgress = "RUN_IN_PROGRESS"
	// codeRunPersistenceFailed 表示收尾/读取结果未能持久化。
	codeRunPersistenceFailed = "RUN_PERSISTENCE_FAILED"
)

// runRequest 用 RawMessage 保留原始类型，便于拒绝 null 与非 string。
type runRequest struct {
	Question json.RawMessage `json:"question"`
	Mode     json.RawMessage `json:"mode"`
}

// toolCallResponse 是一条工具调用的响应表示。
type toolCallResponse struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// tokenUsageResponse 是 token 计量的响应表示。
type tokenUsageResponse struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// runResponse 是创建/重放/终态快照的响应体。
type runResponse struct {
	RequestID          string                  `json:"request_id"`
	OriginalRequestID  string                  `json:"original_request_id"`
	RunID              string                  `json:"run_id"`
	ConversationID     string                  `json:"conversation_id"`
	UserMessageID      string                  `json:"user_message_id"`
	AssistantMessageID string                  `json:"assistant_message_id,omitempty"`
	Status             string                  `json:"status"`
	Model              string                  `json:"model"`
	Created            bool                    `json:"created"`
	Answer             string                  `json:"answer,omitempty"`
	AnalysisSummary    string                  `json:"analysis_summary,omitempty"`
	ToolCalls          []toolCallResponse      `json:"tool_calls"`
	TokenUsage         *tokenUsageResponse     `json:"token_usage,omitempty"`
	ErrorCode          string                  `json:"error_code,omitempty"`
	ErrorStage         string                  `json:"error_stage,omitempty"`
	ErrorOp            string                  `json:"error_op,omitempty"`
	CreatedAt          time.Time               `json:"created_at"`
	FinishedAt         *time.Time              `json:"finished_at,omitempty"`
	Mode               string                  `json:"mode,omitempty"`
	DocumentAnswer     *documentAnswerResponse `json:"document_answer,omitempty"`
}

// question 解析必填的 question：必须是 string、去空白后非空、≤4000 runes、无 NUL。
func (p runRequest) question() (string, *requestProblem) {
	if len(p.Question) == 0 {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is required"}
	}
	if isJSONNull(p.Question) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must be a string"}
	}

	var question string
	if err := json.Unmarshal(p.Question, &question); err != nil {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must be a string"}
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must not be empty"}
	}
	if !validText(question) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question contains invalid characters"}
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is too long"}
	}
	return question, nil
}

// parseIdempotencyKey 校验请求头：去空白后 1~128 字节，且全部是可见 ASCII。
func parseIdempotencyKey(raw string) (string, *requestProblem) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "idempotency key is required"}
	}
	if len(key) > maxIdempotencyKeyBytes {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "idempotency key is too long"}
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "idempotency key must be visible ASCII"}
		}
	}
	return key, nil
}

// serveCreateRun 处理 POST /conversations/{conversation_id}/runs。
//
// 新创建的 Run 在当前请求内同步执行 Agent 并收尾；幂等重放只读取原结果。
func (h *Handler) serveCreateRun(w http.ResponseWriter, r *http.Request, conversationID string) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.AgentRequestTimeout, msg: "run request"})
	defer scope.finish()
	if !ok {
		return
	}
	h.handleCreateRun(scope, r, conversationID)
}

// handleCreateRun 在已认证的生产 scope 上执行；身份缺失时按未认证拒绝。
func (h *Handler) handleCreateRun(scope *requestScope, r *http.Request, conversationID string) {
	w := scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	idempotencyKey, problem := parseIdempotencyKey(r.Header.Get(idempotencyKeyHeader))
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, false)
		return
	}

	var payload runRequest
	consumed, problem := readStrictJSONObject(ctx, scope.recorder.ResponseWriter, r, &payload)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, consumed)
		return
	}

	question, problem := payload.question()
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}
	mode, problem := parseRunMode(payload.Mode)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}

	// 无模型配置：在候选 ID 与 StartRun 之前拒绝，不制造必然失败的 Run。
	if h.agent == nil {
		state.code = codeModelNotConfigured
		writeError(w, http.StatusServiceUnavailable, requestID, "", codeModelNotConfigured, "model is not configured")
		return
	}

	runID, err := h.newRunID()
	if err != nil {
		h.writeRunIDFailure(w, state, requestID, "could not generate run id")
		return
	}
	userMessageID, err := h.newMessageID()
	if err != nil {
		h.writeRunIDFailure(w, state, requestID, "could not generate message id")
		return
	}
	assistantMessageID, err := h.newMessageID()
	if err != nil {
		h.writeRunIDFailure(w, state, requestID, "could not generate message id")
		return
	}

	run, created, err := h.store.StartRun(ctx, store.StartRunParams{
		TenantID:       identity.Membership.TenantID,
		UserID:         identity.UserID,
		ConversationID: conversationID,
		RunID:          runID,
		UserMessageID:  userMessageID,
		RequestID:      requestID,
		IdempotencyKey: idempotencyKey,
		Model:          h.config.RunModel,
		Question:       question,
		Mode:           mode,
	})
	if err != nil {
		h.writeRunError(w, state, requestID, err)
		return
	}
	state.runID = run.ID

	if !created {
		h.serveRunReplay(w, state, requestID, ctx, identity, run)
		return
	}

	agentResult, err := h.executeAgent(ctx, question, mode)
	if err != nil {
		h.finishFailedRun(w, state, requestID, ctx, identity, run, err)
		return
	}

	toolCalls := finishToolCalls(agentResult.ToolCalls)
	usage := tokenUsageFromAgent(agentResult.Usage)

	// 规范化文本与 Store 一致，并同时用于落库和首次响应：
	// 首次 201 与之后 200 重放必须是同一份文本。
	answer := strings.TrimSpace(agentResult.Answer.Answer)
	summary := strings.TrimSpace(agentResult.Analysis.Summary)

	finished, err := h.store.FinishRun(context.WithoutCancel(ctx), store.FinishRunParams{
		TenantID:           identity.Membership.TenantID,
		UserID:             identity.UserID,
		RunID:              run.ID,
		AssistantMessageID: assistantMessageID,
		Answer:             answer,
		AnalysisSummary:    summary,
		ToolCalls:          toolCalls,
		TokenUsage:         usage,
		Mode:               mode,
		DocumentAnswer:     documentAnswerForStore(agentResult.DocumentAnswer),
	})
	if err != nil {
		// FinishRun 失败时不自动 FailRun：事务结果不确定，二次收尾可能覆盖。
		state.code = codeRunPersistenceFailed
		writeError(w, http.StatusInternalServerError, requestID, run.ID,
			codeRunPersistenceFailed, "could not persist the run result")
		return
	}

	state.toolCalls = len(toolCalls)
	state.counted = true

	writeJSON(w, http.StatusCreated, runResponseFromFinish(
		requestID, finished, answer, summary, toolCalls,
	))
}

// serveRunReplay 处理 created=false：running 返回 409，终态读取并返回原结果。
func (h *Handler) serveRunReplay(w http.ResponseWriter, state *requestLog, requestID string, ctx context.Context, identity auth.CurrentIdentity, run store.Run) {
	if run.Status == store.RunStatusRunning {
		state.code = codeRunInProgress
		writeError(w, http.StatusConflict, requestID, run.ID, codeRunInProgress, "the run is still in progress")
		return
	}

	result, err := h.store.GetRunResult(ctx, identity.Membership.TenantID, identity.UserID, run.ID)
	if err != nil {
		h.writeRunPersistenceError(w, state, requestID, run.ID, err)
		return
	}

	writeJSON(w, http.StatusOK, runResponseFromResult(requestID, false, result))
}

// finishFailedRun 收尾失败的 Run：取消不写响应，其余先落库再返回稳定错误。
func (h *Handler) finishFailedRun(w http.ResponseWriter, state *requestLog, requestID string, ctx context.Context, identity auth.CurrentIdentity, run store.Run, runErr error) {
	failure := classifyAgentFailure(ctx, runErr)

	if failure.Status == 0 {
		// 客户端取消：尽量写 canceled，但不写虚构响应。
		state.code = codeRequestCanceled
		if err := h.persistFailedRun(ctx, identity, run, failure); err != nil {
			state.err = err
		}
		return
	}

	if err := h.persistFailedRun(ctx, identity, run, failure); err != nil {
		state.err = err
		state.code = codeRunPersistenceFailed
		writeError(w, http.StatusInternalServerError, requestID, run.ID,
			codeRunPersistenceFailed, "could not persist the run result")
		return
	}

	state.code = failure.Code
	writeError(w, failure.Status, requestID, run.ID, failure.Code, failure.Message)
}

// persistFailedRun 用脱离请求取消的 Context 写入 failed/canceled 终态。
func (h *Handler) persistFailedRun(ctx context.Context, identity auth.CurrentIdentity, run store.Run, failure agentFailure) error {
	status := store.RunStatusFailed
	code := failure.Code
	if failure.Status == 0 {
		status = store.RunStatusCanceled
		code = codeRequestCanceled
	}

	_, err := h.store.FailRun(context.WithoutCancel(ctx), store.FailRunParams{
		TenantID:   identity.Membership.TenantID,
		UserID:     identity.UserID,
		RunID:      run.ID,
		Status:     status,
		ErrorCode:  code,
		ErrorStage: failure.Stage,
		ErrorOp:    failure.Op,
	})
	return err
}

// writeRunIDFailure 统一处理候选实体 ID 生成失败。
func (h *Handler) writeRunIDFailure(w http.ResponseWriter, state *requestLog, requestID, message string) {
	state.code = codeInternalError
	writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, message)
}

// writeRunPersistenceError 映射读取/写入 Run 结果时的持久化错误。
func (h *Handler) writeRunPersistenceError(w http.ResponseWriter, state *requestLog, requestID, runID string, err error) {
	state.err = err

	if errors.Is(err, context.Canceled) {
		state.code = codeRequestCanceled
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		state.code = codeRequestTimeout
		writeError(w, http.StatusGatewayTimeout, requestID, runID, codeRequestTimeout, "the request timed out")
		return
	}

	state.code = codeRunPersistenceFailed
	writeError(w, http.StatusInternalServerError, requestID, runID,
		codeRunPersistenceFailed, "could not load the run result")
}

// runResponseFromFinish 用成功收尾后的 Run 与 Agent 结果构造响应。
func runResponseFromFinish(
	requestID string,
	finished store.Run,
	answer, summary string,
	toolCalls []store.FinishToolCallParams,
) runResponse {
	response := runResponse{
		RequestID:          requestID,
		OriginalRequestID:  finished.RequestID,
		RunID:              finished.ID,
		ConversationID:     finished.ConversationID,
		UserMessageID:      finished.UserMessageID,
		AssistantMessageID: finished.AssistantMessageID,
		Status:             string(finished.Status),
		Model:              finished.Model,
		Created:            true,
		Answer:             answer,
		AnalysisSummary:    summary,
		ToolCalls:          toolCallResponsesFromFinish(toolCalls),
		TokenUsage:         tokenUsageResponseOf(finished.TokenUsage),
		CreatedAt:          finished.CreatedAt,
		FinishedAt:         finished.FinishedAt,
	}
	response.setDocumentAnswer(finished)
	return response
}

// runResponseFromResult 用存储的完整结果构造重放响应。
func runResponseFromResult(requestID string, created bool, result store.RunResult) runResponse {
	response := runResponse{
		RequestID:          requestID,
		OriginalRequestID:  result.Run.RequestID,
		RunID:              result.Run.ID,
		ConversationID:     result.Run.ConversationID,
		UserMessageID:      result.Run.UserMessageID,
		AssistantMessageID: result.Run.AssistantMessageID,
		Status:             string(result.Run.Status),
		Model:              result.Run.Model,
		Created:            created,
		Answer:             result.Answer,
		AnalysisSummary:    result.Run.AnalysisSummary,
		ToolCalls:          toolCallResponses(result.ToolCalls),
		TokenUsage:         tokenUsageResponseOf(result.Run.TokenUsage),
		ErrorCode:          result.Run.ErrorCode,
		ErrorStage:         result.Run.ErrorStage,
		ErrorOp:            result.Run.ErrorOp,
		CreatedAt:          result.Run.CreatedAt,
		FinishedAt:         result.Run.FinishedAt,
	}
	response.setDocumentAnswer(result.Run)
	return response
}

// 首次响应、GET 和重放都以 Store 返回的模式与快照为准；auto 不新增响应字段。
// 文档失败/运行中只标识模式，不把部分执行元数据包装成成功结果。
func (r *runResponse) setDocumentAnswer(run store.Run) {
	if run.Mode == store.RunModeDocuments {
		r.Mode = string(run.Mode)
		if run.Status == store.RunStatusSucceeded {
			r.DocumentAnswer = documentAnswerFromStore(run.DocumentAnswer)
		}
	}
}

// toolCallResponses 从存储模型构造工具响应；没有工具时返回空数组而不是 null。
func toolCallResponses(calls []store.ToolCall) []toolCallResponse {
	out := make([]toolCallResponse, 0, len(calls))
	for _, call := range calls {
		out = append(out, toolCallResponse{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return out
}

// toolCallResponsesFromFinish 从收尾参数构造工具响应。
func toolCallResponsesFromFinish(calls []store.FinishToolCallParams) []toolCallResponse {
	out := make([]toolCallResponse, 0, len(calls))
	for _, call := range calls {
		out = append(out, toolCallResponse{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return out
}

// tokenUsageResponseOf 把存储用量转成响应；nil 表示没有完整计量。
func tokenUsageResponseOf(usage *store.TokenUsage) *tokenUsageResponse {
	if usage == nil {
		return nil
	}
	return &tokenUsageResponse{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	}
}

// finishToolCalls 把 Agent 工具记录转换为收尾参数。
func finishToolCalls(calls []agent.ToolCall) []store.FinishToolCallParams {
	out := make([]store.FinishToolCallParams, 0, len(calls))
	for _, call := range calls {
		out = append(out, store.FinishToolCallParams{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return out
}

// tokenUsageFromAgent 把 Agent 汇总计量转换为 Store 参数。
func tokenUsageFromAgent(usage *llm.Usage) *store.TokenUsage {
	if usage == nil {
		return nil
	}
	return &store.TokenUsage{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	}
}

// writeRunError 把 StartRun 错误映射为稳定的 HTTP 响应。
func (h *Handler) writeRunError(w http.ResponseWriter, state *requestLog, requestID string, err error) {
	state.err = err

	switch {
	case errors.Is(err, context.Canceled):
		state.code = codeRequestCanceled
	case errors.Is(err, context.DeadlineExceeded):
		state.code = codeRequestTimeout
		writeError(w, http.StatusGatewayTimeout, requestID, "", codeRequestTimeout, "the request timed out")
	case errors.Is(err, store.ErrConversationNotFound):
		state.code = codeConversationNotFound
		writeError(w, http.StatusNotFound, requestID, "", codeConversationNotFound, "conversation not found")
	case errors.Is(err, store.ErrIdempotencyConflict):
		state.code = codeIdempotencyConflict
		writeError(w, http.StatusConflict, requestID, "", codeIdempotencyConflict,
			"idempotency key was reused for a different request")
	case errors.Is(err, store.ErrInvalidInput):
		state.code = codeInvalidRequest
		writeError(w, http.StatusBadRequest, requestID, "", codeInvalidRequest, "invalid request")
	default:
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not create the run")
	}
}
