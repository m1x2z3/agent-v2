package httpapi

import (
	"context"
	"errors"
	"net/http"

	"agent-v2/internal/auth"
	"agent-v2/internal/queue"
	"agent-v2/internal/store"
)

const (
	codeAsyncDispatchUnknown = "ASYNC_DISPATCH_UNKNOWN"
)

// handleAsyncCreateRun 接通异步 Run 的受理与首次投递。
//
// 先检查异步依赖并生成服务端执行快照，再由 Store 原子创建 queued Run；
// 只有本次确实新建成功时才发布一次，幂等重放不会追加消息、刷新期限或重复访问 Redis。
func (h *Handler) handleAsyncCreateRun(
	scope *requestScope,
	identity auth.CurrentIdentity,
	conversationID, idempotencyKey, question string,
	mode store.RunMode,
	approverUserID string,
) {
	asyncStore, ok := h.store.(asyncRunStore)
	if !ok || h.asyncPublisher == nil || h.asyncProfileProvider == nil ||
		h.config.AsyncTaskBudget <= 0 || h.config.AsyncProfileVersion == "" {
		h.writeAsyncNotReady(scope)
		return
	}
	if identity.ExpiresAt.IsZero() {
		h.writeAsyncNotReady(scope)
		return
	}

	profileHash, err := h.asyncProfileProvider.ProfileHash(mode)
	if err != nil {
		scope.state.err = err
		h.writeAsyncNotReady(scope)
		return
	}
	runID, err := h.newRunID()
	if err != nil {
		h.writeRunIDFailure(scope.recorder, scope.state, scope.requestID, "could not generate run id")
		return
	}
	userMessageID, err := h.newMessageID()
	if err != nil {
		h.writeRunIDFailure(scope.recorder, scope.state, scope.requestID, "could not generate message id")
		return
	}

	// Store 使用数据库时钟计算绝对截止时间，并在同一事务内锁定权限、追加消息和创建 queued Run。
	run, created, err := asyncStore.StartAsyncRun(scope.ctx, store.StartAsyncRunParams{
		TenantID:       identity.Membership.TenantID,
		UserID:         identity.UserID,
		ConversationID: conversationID,
		RunID:          runID,
		UserMessageID:  userMessageID,
		RequestID:      scope.requestID,
		IdempotencyKey: idempotencyKey,
		Model:          h.config.RunModel,
		Question:       question,
		Mode:           mode,
		ApproverUserID: approverUserID,
		Execution: store.AsyncExecutionParams{
			ContractVersion:     queue.AsyncContractVersion,
			ProfileHash:         profileHash,
			TaskBudget:          h.config.AsyncTaskBudget,
			CredentialExpiresAt: identity.ExpiresAt,
		},
	})
	if err != nil {
		h.writeAsyncStartError(scope, err)
		return
	}
	scope.state.runID = run.ID

	// 幂等重放直接返回数据库已有快照，绝不再次投递；只有 created=true 才允许访问 Publisher。
	if !created {
		writeJSON(scope.recorder, http.StatusOK, runResponseFromResult(scope.requestID, false, store.RunResult{Run: run}))
		return
	}

	publishResult, publishErr := h.asyncPublisher.PublishAsyncRun(scope.ctx, queue.PublishAsyncRunParams{
		TenantID: identity.Membership.TenantID,
		RunID:    run.ID,
	})
	if run.Async != nil {
		run.Async.DispatchStatus = asyncDispatchStatusAfterPublish(run.Async.DispatchStatus, publishResult, publishErr)
	}
	if publishErr != nil {
		scope.state.err = publishErr
		scope.state.code = codeAsyncDispatchUnknown
	}
	// 数据库已经明确受理后统一返回 202；投递事实通过 async.dispatch_status 区分。
	writeJSON(scope.recorder, http.StatusAccepted, runResponseFromResult(scope.requestID, true, store.RunResult{Run: run}))
}

// asyncDispatchStatusAfterPublish 只把 Publisher 已明确知道的结果映射到 HTTP 安全投影。
//
// 未尝试表示数据库仍保持 pending；Redis 或确认结果不确定时显示 unknown，避免伪造 published。
func asyncDispatchStatusAfterPublish(
	current store.AsyncDispatchStatus,
	result queue.PublishAsyncRunResult,
	err error,
) store.AsyncDispatchStatus {
	switch {
	case err == nil && (result.Status == queue.PublishStatusConfirmed ||
		result.Status == queue.PublishStatusAlreadyPublished):
		return store.AsyncDispatchStatusPublished
	case errors.Is(err, queue.ErrAsyncPublishNotAttempted):
		return current
	case errors.Is(err, queue.ErrAsyncPublishUnknown),
		errors.Is(err, queue.ErrAsyncPublishPersistence),
		result.Status == queue.PublishStatusUnknown:
		return store.AsyncDispatchStatusUnknown
	default:
		return store.AsyncDispatchStatusUnknown
	}
}

// writeAsyncNotReady 在异步依赖不完整时于写库前返回固定错误，避免生成无法投递的 Run。
func (h *Handler) writeAsyncNotReady(scope *requestScope) {
	scope.state.code = codeAsyncNotReady
	writeError(scope.recorder, http.StatusServiceUnavailable, scope.requestID, "",
		codeAsyncNotReady, "async run submission is not ready")
}

// writeAsyncStartError 将异步受理阶段的内部错误映射为不泄露细节的稳定响应。
func (h *Handler) writeAsyncStartError(scope *requestScope, err error) {
	scope.state.err = err
	switch {
	case errors.Is(err, context.Canceled):
		scope.state.code = codeRequestCanceled
	case errors.Is(err, context.DeadlineExceeded):
		scope.state.code = codeRequestTimeout
		writeError(scope.recorder, http.StatusGatewayTimeout, scope.requestID, "",
			codeRequestTimeout, "the request timed out")
	case errors.Is(err, store.ErrAsyncCredentialExpired):
		scope.state.code = codeUnauthenticated
		scope.recorder.Header().Set("WWW-Authenticate", "Bearer")
		writeError(scope.recorder, http.StatusUnauthorized, scope.requestID, "",
			codeUnauthenticated, "authentication required")
	case errors.Is(err, store.ErrRunCommitUnknown):
		scope.state.code = codeRunCommitUnknown
		writeError(scope.recorder, http.StatusInternalServerError, scope.requestID, "",
			codeRunCommitUnknown, "run outcome is unknown; check the original conversation")
	default:
		h.writeRunError(scope.recorder, scope.state, scope.requestID, err)
	}
}
