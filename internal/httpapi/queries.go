package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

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
	RunID      string     `json:"run_id"`
	Status     string     `json:"status"`
	Model      string     `json:"model"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ErrorCode  string     `json:"error_code,omitempty"`
}

type runsResponse struct {
	RequestID      string            `json:"request_id"`
	ConversationID string            `json:"conversation_id"`
	Runs           []queryRunSummary `json:"runs"`
}

func queryDetailPath(path, collection string) (string, bool) {
	id, found := strings.CutPrefix(path, collection+"/")
	return id, found && id != "" && !strings.Contains(id, "/") && validText(id)
}

// 查询不读取 body，也不设置连接读 deadline；有声明的 body 在早返回时关闭连接。
func (h *Handler) beginQueryRequest(w http.ResponseWriter, r *http.Request, msg, allow string) (*requestScope, bool) {
	scope := &requestScope{
		handler: h, recorder: &statusRecorder{ResponseWriter: w},
		state: &requestLog{msg: msg}, start: time.Now(),
	}
	scope.recorder.Header().Set("Cache-Control", "no-store")
	requestID, err := h.newRequestID()
	if err != nil {
		closeUnreadBody(scope.recorder, r)
		scope.state.code = codeInternalError
		writeError(scope.recorder, http.StatusInternalServerError, "", "", codeInternalError, "could not generate request id")
		return scope, false
	}
	scope.requestID = requestID
	scope.state.requestID = requestID
	scope.recorder.Header().Set(requestIDHeader, requestID)
	if r.Method != http.MethodGet {
		closeUnreadBody(scope.recorder, r)
		scope.recorder.Header().Set("Allow", allow)
		scope.state.code = codeMethodNotAllowed
		writeError(scope.recorder, http.StatusMethodNotAllowed, requestID, "", codeMethodNotAllowed, "method not allowed")
		return scope, false
	}
	if r.ContentLength != 0 {
		closeUnreadBody(scope.recorder, r)
		scope.writeQueryError(store.ErrInvalidInput)
		return scope, false
	}
	scope.ctx, scope.cancel = context.WithTimeout(r.Context(), h.config.PersistenceTimeout)
	return scope, true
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
	if _, _, err := parseQueryParameters(r.URL.RawQuery, false, false); err != nil {
		scope.writeQueryError(err)
		return
	}
	conversation, err := h.store.GetConversation(scope.ctx, localTenantID, id)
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
	limit, after, err := parseQueryParameters(r.URL.RawQuery, true, true)
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	page, err := h.store.ListMessages(scope.ctx, store.ListMessagesParams{
		TenantID: localTenantID, ConversationID: id, Limit: limit, AfterSequence: after,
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
	limit, _, err := parseQueryParameters(r.URL.RawQuery, true, false)
	if err != nil {
		scope.writeQueryError(err)
		return
	}
	results, err := h.store.ListRuns(scope.ctx, store.ListRunsParams{
		TenantID: localTenantID, ConversationID: id, Limit: limit,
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
	if _, _, err := parseQueryParameters(r.URL.RawQuery, false, false); err != nil {
		scope.writeQueryError(err)
		return
	}
	result, err := h.store.GetRunResult(scope.ctx, localTenantID, id)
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
	}
	s.state.code = code
	writeError(s.recorder, status, s.requestID, "", code, message)
}
