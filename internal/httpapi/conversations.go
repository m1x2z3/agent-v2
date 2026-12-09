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

// 会话与消息接口的稳定错误码与边界。
const (
	// maxTitleRunes 与 maxContentRunes 是业务长度上限，传输层校验。
	maxTitleRunes   = 200
	maxContentRunes = 4000

	codeConversationNotFound = "CONVERSATION_NOT_FOUND"
)

// createConversationRequest 用 RawMessage 保留原始类型，便于拒绝 null。
type createConversationRequest struct {
	Title json.RawMessage `json:"title"`
}

// appendMessageRequest 同理：content 必填且必须是 string。
type appendMessageRequest struct {
	Content json.RawMessage `json:"content"`
}

// createConversationResponse 是 POST /conversations 的 201 响应体。
type createConversationResponse struct {
	RequestID string    `json:"request_id"`
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// appendMessageResponse 是 POST /conversations/{id}/messages 的 201 响应体。
type appendMessageResponse struct {
	RequestID      string    `json:"request_id"`
	ID             string    `json:"id"`
	ConversationID string    `json:"conversation_id"`
	Sequence       int64     `json:"sequence"`
	Role           string    `json:"role"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"created_at"`
}

// title 解析可选的 title：缺省为空；出现时必须是 string，拒绝 null 与其他类型。
func (p createConversationRequest) title() (string, *requestProblem) {
	if len(p.Title) == 0 {
		return "", nil
	}
	if isJSONNull(p.Title) {
		return "", invalidType("title")
	}

	var title string
	if err := json.Unmarshal(p.Title, &title); err != nil {
		return "", invalidType("title")
	}
	title = strings.TrimSpace(title)
	if !validText(title) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "title contains invalid characters"}
	}
	if utf8.RuneCountInString(title) > maxTitleRunes {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "title is too long"}
	}
	return title, nil
}

// content 解析必填的 content：必须是 string、去空白后非空、长度有界。
func (p appendMessageRequest) content() (string, *requestProblem) {
	if len(p.Content) == 0 {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "content is required"}
	}
	if isJSONNull(p.Content) {
		return "", invalidType("content")
	}

	var content string
	if err := json.Unmarshal(p.Content, &content); err != nil {
		return "", invalidType("content")
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "content must not be empty"}
	}
	if !validText(content) {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "content contains invalid characters"}
	}
	if utf8.RuneCountInString(content) > maxContentRunes {
		return "", &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "content is too long"}
	}
	return content, nil
}

// serveCreateConversation 处理 POST /conversations（组件路径，自行建立 scope）。
func (h *Handler) serveCreateConversation(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.PersistenceTimeout, msg: "conversation request"})
	defer scope.finish()
	if !ok {
		return
	}
	h.handleCreateConversation(scope, r)
}

// handleCreateConversation 在已认证的生产 scope 上执行；
// 团队与创建者只来自本次请求的可信身份，缺失时按未认证拒绝。
func (h *Handler) handleCreateConversation(scope *requestScope, r *http.Request) {
	w := scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	var payload createConversationRequest
	consumed, problem := readStrictJSONObject(ctx, scope.recorder.ResponseWriter, r, &payload)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, consumed)
		return
	}

	title, problem := payload.title()
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}

	conversationID, err := h.newConversationID()
	if err != nil {
		closeUnreadBody(w, r)
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not generate conversation id")
		return
	}

	conversation, err := h.store.CreateConversation(ctx, store.CreateConversationParams{
		TenantID: identity.Membership.TenantID,
		UserID:   identity.UserID,
		ID:       conversationID,
		Title:    title,
	})
	if err != nil {
		h.writePersistenceError(w, state, requestID, err)
		return
	}

	writeJSON(w, http.StatusCreated, createConversationResponse{
		RequestID: requestID,
		ID:        conversation.ID,
		Title:     conversation.Title,
		CreatedAt: conversation.CreatedAt,
		UpdatedAt: conversation.UpdatedAt,
	})
}

// serveCreateMessage 处理 POST /conversations/{conversation_id}/messages（组件路径）。
//
// conversationID 由路由层解析并传入：未命中该模式时路由层直接 404。
func (h *Handler) serveCreateMessage(w http.ResponseWriter, r *http.Request, conversationID string) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.PersistenceTimeout, msg: "conversation request"})
	defer scope.finish()
	if !ok {
		return
	}
	h.handleCreateMessage(scope, r, conversationID)
}

// handleCreateMessage 在已认证的生产 scope 上执行；身份缺失时按未认证拒绝。
func (h *Handler) handleCreateMessage(scope *requestScope, r *http.Request, conversationID string) {
	w := scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	var payload appendMessageRequest
	consumed, problem := readStrictJSONObject(ctx, scope.recorder.ResponseWriter, r, &payload)
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, consumed)
		return
	}

	content, problem := payload.content()
	if problem != nil {
		h.writePersistenceProblem(w, r, state, requestID, problem, true)
		return
	}

	messageID, err := h.newMessageID()
	if err != nil {
		closeUnreadBody(w, r)
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not generate message id")
		return
	}

	message, err := h.store.AppendMessage(ctx, store.AppendMessageParams{
		TenantID:       identity.Membership.TenantID,
		UserID:         identity.UserID,
		ConversationID: conversationID,
		ID:             messageID,
		Role:           store.MessageRoleUser,
		Content:        content,
	})
	if err != nil {
		h.writePersistenceError(w, state, requestID, err)
		return
	}

	writeJSON(w, http.StatusCreated, appendMessageResponse{
		RequestID:      requestID,
		ID:             message.ID,
		ConversationID: message.ConversationID,
		Sequence:       message.Sequence,
		Role:           string(message.Role),
		Content:        message.Content,
		CreatedAt:      message.CreatedAt,
	})
}

// writePersistenceProblem 写出输入/读取阶段的问题；status 为 0 表示不写响应。
func (h *Handler) writePersistenceProblem(
	w http.ResponseWriter,
	r *http.Request,
	state *requestLog,
	requestID string,
	problem *requestProblem,
	consumed bool,
) {
	state.code = problem.code
	if problem.status == 0 {
		return
	}
	if !consumed {
		closeUnreadBody(w, r)
	}
	writeError(w, problem.status, requestID, "", problem.code, problem.message)
}

// writePersistenceError 把 Store 错误映射为稳定的 HTTP 响应。
func (h *Handler) writePersistenceError(w http.ResponseWriter, state *requestLog, requestID string, err error) {
	state.err = err

	switch {
	case errors.Is(err, context.Canceled):
		// 客户端已断开：不写虚构状态码，日志 status 保持 0。
		state.code = codeRequestCanceled
	case errors.Is(err, context.DeadlineExceeded):
		state.code = codeRequestTimeout
		writeError(w, http.StatusGatewayTimeout, requestID, "", codeRequestTimeout, "the request timed out")
	case errors.Is(err, store.ErrConversationNotFound):
		state.code = codeConversationNotFound
		writeError(w, http.StatusNotFound, requestID, "", codeConversationNotFound, "conversation not found")
	case errors.Is(err, store.ErrInvalidInput):
		state.code = codeInvalidRequest
		writeError(w, http.StatusBadRequest, requestID, "", codeInvalidRequest, "invalid request")
	default:
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not persist the request")
	}
}
