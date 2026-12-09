package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type ListRunsParams struct {
	TenantID string
	// UserID 是可信身份中的访问者；会话必须属于该用户，Run 也必须属于该用户。
	UserID         string
	ConversationID string
	Limit          int
}

// RunSummary is the recent-list projection, not a complete execution result.
type RunSummary struct {
	ID         string
	Status     RunStatus
	Model      string
	ErrorCode  string
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// ListRuns returns at most Limit recent runs; it does not paginate all history.
func (s *Store) ListRuns(ctx context.Context, params ListRunsParams) ([]RunSummary, error) {
	params.ConversationID = strings.TrimSpace(params.ConversationID)
	if err := validateConversationQuery(params.TenantID, params.ConversationID); err != nil {
		return nil, err
	}
	if !validIdentityID(params.UserID) {
		return nil, invalidInput("user_id")
	}
	if params.Limit < 1 || params.Limit > maxQueryLimit {
		return nil, invalidInput("limit")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return nil, errors.New("store: list runs failed")
	}
	if err := s.requireOwnedConversation(opCtx, params.TenantID, params.UserID, params.ConversationID, "list runs"); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(opCtx, `
		select id, status, model, coalesce(error_code, ''), created_at, finished_at
		from agent_runs
		where tenant_id = $1 and conversation_id = $2 and created_by = $3
		order by created_at desc, id desc
		limit $4`,
		params.TenantID, params.ConversationID, params.UserID, params.Limit,
	)
	if err != nil {
		return nil, storeOpError(opCtx, "list runs")
	}
	defer rows.Close()

	runs := make([]RunSummary, 0, params.Limit)
	for rows.Next() {
		var run RunSummary
		var status string
		if err := rows.Scan(&run.ID, &status, &run.Model, &run.ErrorCode,
			&run.CreatedAt, &run.FinishedAt); err != nil {
			return nil, storeOpError(opCtx, "list runs")
		}
		run.Status = RunStatus(status)
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, storeOpError(opCtx, "list runs")
	}
	return runs, nil
}
