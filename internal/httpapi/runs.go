package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"agent-v2/internal/store"
)

// 创建 Run 的接口常量。
const (
	// idempotencyKeyHeader 是幂等键请求头，本阶段必填。
	idempotencyKeyHeader = "Idempotency-Key"
	// maxIdempotencyKeyBytes 是幂等键的最大字节数。
	maxIdempotencyKeyBytes = 128
	// codeIdempotencyConflict 表示同键被复用于不同会话或不同问题。
	codeIdempotencyConflict = "IDEMPOTENCY_CONFLICT"
)

// runRequest 用 RawMessage 保留原始类型，便于拒绝 null 与非 string。
type runRequest struct {
	Question json.RawMessage `json:"question"`
}

// runResponse 是创建/重放 Run 的响应体。
type runResponse struct {
	RequestID         string    `json:"request_id"`
	OriginalRequestID string    `json:"original_request_id"`
	RunID             string    `json:"run_id"`
	ConversationID    string    `json:"conversation_id"`
	UserMessageID     string    `json:"user_message_id"`
	Status            string    `json:"status"`
	Model             string    `json:"model"`
	Created           bool      `json:"created"`
	CreatedAt         time.Time `json:"created_at"`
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
//
// 拒绝内部空格、控制字符、NUL 与非 ASCII，避免 Header 编码或 Unicode
// 规范化差异破坏幂等语义。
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
// 本阶段只创建 running Run：不调用模型，也不写 assistant 消息、工具或 token。
func (h *Handler) serveCreateRun(w http.ResponseWriter, r *http.Request, conversationID string) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.PersistenceTimeout, msg: "run request"})
	defer scope.finish()
	if !ok {
		return
	}

	w = scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx

	// 幂等键先校验：缺失或非法时不必读取 body。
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

	// 输入校验通过后才生成候选 ID；重放时它们会被 Store 忽略。
	runID, err := h.newRunID()
	if err != nil {
		closeUnreadBody(w, r)
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not generate run id")
		return
	}
	userMessageID, err := h.newMessageID()
	if err != nil {
		closeUnreadBody(w, r)
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not generate message id")
		return
	}

	run, created, err := h.store.StartRun(ctx, store.StartRunParams{
		TenantID:       localTenantID,
		ConversationID: conversationID,
		RunID:          runID,
		UserMessageID:  userMessageID,
		RequestID:      requestID,
		IdempotencyKey: idempotencyKey,
		Model:          h.config.RunModel,
		Question:       question,
	})
	if err != nil {
		h.writeRunError(w, state, requestID, err)
		return
	}

	// 只有 Store 成功返回后才记录 Run ID：失败时不能把候选 ID 当成真实 Run。
	state.runID = run.ID

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, runResponse{
		RequestID:         requestID,
		OriginalRequestID: run.RequestID,
		RunID:             run.ID,
		ConversationID:    run.ConversationID,
		UserMessageID:     run.UserMessageID,
		Status:            string(run.Status),
		Model:             run.Model,
		Created:           created,
		CreatedAt:         run.CreatedAt,
	})
}

// writeRunError 把 Store 错误映射为稳定的 HTTP 响应。
func (h *Handler) writeRunError(w http.ResponseWriter, state *requestLog, requestID string, err error) {
	state.err = err

	switch {
	case errors.Is(err, context.Canceled):
		// 客户端已断开：不写虚构响应，日志 status 保持 0。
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
