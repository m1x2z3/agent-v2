package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

const codeRunNotFound = "RUN_NOT_FOUND"

type queryMessage struct {
	ID             string    `json:"id"`
	ConversationID string    `json:"conversation_id"`
	Sequence       int64     `json:"sequence"`
	Role           string    `json:"role"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"created_at"`
}

type messagesResponse struct {
	RequestID         string         `json:"request_id"`
	ConversationID    string         `json:"conversation_id"`
	Messages          []queryMessage `json:"messages"`
	HasMore           bool           `json:"has_more"`
	NextAfterSequence int64          `json:"next_after_sequence"`
}

type queryRunSummary struct {
	RunID      string            `json:"run_id"`
	Status     string            `json:"status"`
	Model      string            `json:"model"`
	CreatedAt  time.Time         `json:"created_at"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	ErrorCode  string            `json:"error_code,omitempty"`
	Async      *asyncRunResponse `json:"async,omitempty"`
}

type runsResponse struct {
	RequestID      string            `json:"request_id"`
	ConversationID string            `json:"conversation_id"`
	Runs           []queryRunSummary `json:"runs"`
}

// 仅处理当前两个列表的数字参数；详情调用时不开放任何参数。
func parseQueryParameters(raw string, allowLimit, allowAfter bool) (limit int, after int64, err error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return 0, 0, store.ErrInvalidInput
	}
	limit = 20
	for key, entries := range values {
		allowed := key == "limit" && allowLimit || key == "after_sequence" && allowAfter
		if len(entries) != 1 || !allowed {
			return 0, 0, store.ErrInvalidInput
		}
		text := entries[0]
		if text == "" {
			return 0, 0, store.ErrInvalidInput
		}
		for i := range text {
			if text[i] < '0' || text[i] > '9' {
				return 0, 0, store.ErrInvalidInput
			}
		}
		number, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return 0, 0, store.ErrInvalidInput
		}
		switch key {
		case "limit":
			if number < 1 || number > 100 {
				return 0, 0, store.ErrInvalidInput
			}
			limit = int(number)
		case "after_sequence":
			after = number
		}
	}
	return limit, after, nil
}

func (h *Handler) serveQueryConversation(w http.ResponseWriter, r *http.Request, id string) {
	scope, ok := h.beginQueryRequest(w, r, "conversation query", "GET")
	defer scope.finish()
	if !ok {
		return
	}
	h.handleQueryConversation(scope, r, id)
}

// handleQueryConversation 在已认证的生产 scope 上执行查询；身份缺失时按未认证拒绝。
func (h *Handler) handleQueryConversation(scope *requestScope, r *http.Request, id string) {
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	if _, _, err := parseQueryParameters(r.URL.RawQuery, false, false); err != nil {
		scope.writeQueryError(err)
		return
	}
	conversation, err := h.store.GetConversation(scope.ctx, identity.Membership.TenantID, identity.UserID, id)
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	writeJSON(scope.recorder, http.StatusOK, createConversationResponse{
		RequestID: scope.requestID, ID: conversation.ID, Title: conversation.Title,
		CreatedAt: conversation.CreatedAt, UpdatedAt: conversation.UpdatedAt,
	})
}

func (h *Handler) serveQueryMessages(w http.ResponseWriter, r *http.Request, id string) {
	scope, ok := h.beginQueryRequest(w, r, "messages query", "GET, POST")
	defer scope.finish()
	if !ok {
		return
	}
	h.handleQueryMessages(scope, r, id)
}

// handleQueryMessages 在已认证的生产 scope 上执行查询；身份缺失时按未认证拒绝。
func (h *Handler) handleQueryMessages(scope *requestScope, r *http.Request, id string) {
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	if !ok {
		return
	}
	limit, after, err := parseQueryParameters(r.URL.RawQuery, true, true)
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	page, err := h.store.ListMessages(scope.ctx, store.ListMessagesParams{
		TenantID: identity.Membership.TenantID, UserID: identity.UserID,
		ConversationID: id, Limit: limit, AfterSequence: after,
	})
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	messages := make([]queryMessage, 0, len(page.Messages))
	for _, message := range page.Messages {
		messages = append(messages, queryMessage{
			ID: message.ID, ConversationID: message.ConversationID, Sequence: message.Sequence,
			Role: string(message.Role), Content: message.Content, CreatedAt: message.CreatedAt,
		})
	}
	writeJSON(scope.recorder, http.StatusOK, messagesResponse{
		RequestID: scope.requestID, ConversationID: id, Messages: messages,
		HasMore: page.HasMore, NextAfterSequence: page.NextAfterSequence,
	})
}

func (h *Handler) serveQueryRuns(w http.ResponseWriter, r *http.Request, id string) {
	scope, ok := h.beginQueryRequest(w, r, "runs query", "GET, POST")
	defer scope.finish()
	if !ok {
		return
	}
	h.handleQueryRuns(scope, r, id)
}

// handleQueryRuns 在已认证的生产 scope 上执行查询；身份缺失时按未认证拒绝。
func (h *Handler) handleQueryRuns(scope *requestScope, r *http.Request, id string) {
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	if !ok {
		return
	}
	limit, _, err := parseQueryParameters(r.URL.RawQuery, true, false)
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	results, err := h.store.ListRuns(scope.ctx, store.ListRunsParams{
		TenantID: identity.Membership.TenantID, UserID: identity.UserID,
		ConversationID: id, Limit: limit,
	})
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	runs := make([]queryRunSummary, 0, len(results))
	for _, run := range results {
		runs = append(runs, queryRunSummary{
			RunID: run.ID, Status: string(run.Status), Model: run.Model,
			CreatedAt: run.CreatedAt, FinishedAt: run.FinishedAt, ErrorCode: run.ErrorCode,
			Async: asyncRunResponseOf(run.Async),
		})
	}
	writeJSON(scope.recorder, http.StatusOK, runsResponse{
		RequestID: scope.requestID, ConversationID: id, Runs: runs,
	})
}

func (h *Handler) serveQueryRun(w http.ResponseWriter, r *http.Request, id string) {
	scope, ok := h.beginQueryRequest(w, r, "run query", "GET")
	defer scope.finish()
	if !ok {
		return
	}
	h.handleQueryRun(scope, r, id)
}

// handleQueryRun 在已认证的生产 scope 上执行查询；身份缺失时按未认证拒绝。
func (h *Handler) handleQueryRun(scope *requestScope, r *http.Request, id string) {
	identity, ok := scope.requireIdentity()
	if !ok {
		return
	}

	if !ok {
		return
	}
	if _, _, err := parseQueryParameters(r.URL.RawQuery, false, false); err != nil {
		scope.writeQueryError(err)
		return
	}
	result, err := h.store.GetRunResult(scope.ctx, identity.Membership.TenantID, identity.UserID, id)
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	scope.state.runID = result.Run.ID
	writeJSON(scope.recorder, http.StatusOK, runResponseFromResult(scope.requestID, false, result))
}

func (s *requestScope) writeQueryError(err error) {
	s.state.err = err
	status, code, message := http.StatusInternalServerError, codeInternalError, "could not read the requested resource"
	switch {
	case errors.Is(err, store.ErrRunSnapshotTimeout):
		// 局部超时保留存储错误；只有父请求也结束时才按取消或请求超时处理。
		if errors.Is(s.ctx.Err(), context.Canceled) {
			s.state.code = codeRequestCanceled
			return
		}
		if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
			status, code, message = http.StatusGatewayTimeout, codeRequestTimeout, "the request timed out"
		}
	case errors.Is(err, context.Canceled):
		s.state.code = codeRequestCanceled
		return
	case errors.Is(err, context.DeadlineExceeded):
		status, code, message = http.StatusGatewayTimeout, codeRequestTimeout, "the request timed out"
	case errors.Is(err, store.ErrConversationNotFound):
		status, code, message = http.StatusNotFound, codeConversationNotFound, "conversation not found"
	case errors.Is(err, store.ErrRunNotFound):
		status, code, message = http.StatusNotFound, codeRunNotFound, "run not found"
	case errors.Is(err, store.ErrInvalidInput):
		status, code, message = http.StatusBadRequest, codeInvalidRequest, "invalid request"
	case errors.Is(err, auth.ErrUnauthenticated):
		status, code, message = http.StatusUnauthorized, codeUnauthenticated, "authentication required"
	case errors.Is(err, auth.ErrTenantAccessDenied):
		status, code, message = http.StatusForbidden, codeTenantAccessDenied, "tenant access denied"
	case errors.Is(err, auth.ErrPermissionDenied):
		status, code, message = http.StatusForbidden, codePermissionDenied, "permission denied"
	}
	s.state.code = code
	writeError(s.recorder, status, s.requestID, "", code, message)
}
