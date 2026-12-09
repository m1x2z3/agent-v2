package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const maxQueryLimit = 100

type ListMessagesParams struct {
	TenantID string
	// UserID 是可信身份中的访问者；会话必须属于该用户，否则与不存在同样处理。
	UserID         string
	ConversationID string
	AfterSequence  int64
	Limit          int
}

type MessagePage struct {
	Messages          []Message
	HasMore           bool
	NextAfterSequence int64
}

func (s *Store) GetConversation(ctx context.Context, tenantID, userID, conversationID string) (Conversation, error) {
	conversationID = strings.TrimSpace(conversationID)
	if err := validateConversationQuery(tenantID, conversationID); err != nil {
		return Conversation{}, err
	}
	if !validIdentityID(userID) {
		return Conversation{}, invalidInput("user_id")
	}
	if err := ctx.Err(); err != nil {
		return Conversation{}, fmt.Errorf("store: get conversation: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return Conversation{}, errors.New("store: get conversation failed")
	}

	var conversation Conversation
	err := s.pool.QueryRow(opCtx, `
		select id, title, created_at, updated_at
		from conversations
		where tenant_id = $1 and id = $2 and created_by = $3`,
		tenantID, conversationID, userID,
	).Scan(&conversation.ID, &conversation.Title, &conversation.CreatedAt, &conversation.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Conversation{}, ErrConversationNotFound
	}
	if err != nil {
		return Conversation{}, storeOpError(opCtx, "get conversation")
	}
	return conversation, nil
}

// ListMessages returns an ordered page; its cursor remains usable after an empty read.
func (s *Store) ListMessages(ctx context.Context, params ListMessagesParams) (MessagePage, error) {
	params.ConversationID = strings.TrimSpace(params.ConversationID)
	if err := validateConversationQuery(params.TenantID, params.ConversationID); err != nil {
		return MessagePage{}, err
	}
	if !validIdentityID(params.UserID) {
		return MessagePage{}, invalidInput("user_id")
	}
	if params.AfterSequence < 0 {
		return MessagePage{}, invalidInput("after_sequence")
	}
	if params.Limit < 1 || params.Limit > maxQueryLimit {
		return MessagePage{}, invalidInput("limit")
	}
	if err := ctx.Err(); err != nil {
		return MessagePage{}, fmt.Errorf("store: list messages: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return MessagePage{}, errors.New("store: list messages failed")
	}
	if err := s.requireOwnedConversation(opCtx, params.TenantID, params.UserID, params.ConversationID, "list messages"); err != nil {
		return MessagePage{}, err
	}

	rows, err := s.pool.Query(opCtx, `
		select id, conversation_id, sequence, role, content, created_at
		from messages
		where tenant_id = $1 and conversation_id = $2 and sequence > $3
		order by sequence asc
		limit $4`,
		params.TenantID, params.ConversationID, params.AfterSequence, params.Limit+1,
	)
	if err != nil {
		return MessagePage{}, storeOpError(opCtx, "list messages")
	}
	defer rows.Close()

	page := MessagePage{
		Messages:          make([]Message, 0, params.Limit),
		NextAfterSequence: params.AfterSequence,
	}
	for rows.Next() {
		var message Message
		var role string
		if err := rows.Scan(&message.ID, &message.ConversationID, &message.Sequence,
			&role, &message.Content, &message.CreatedAt); err != nil {
			return MessagePage{}, storeOpError(opCtx, "list messages")
		}
		message.Role = MessageRole(role)
		// The extra row only establishes HasMore; never advance the cursor past it.
		if len(page.Messages) == params.Limit {
			page.HasMore = true
			continue
		}
		page.Messages = append(page.Messages, message)
		page.NextAfterSequence = message.Sequence
	}
	if err := rows.Err(); err != nil {
		return MessagePage{}, storeOpError(opCtx, "list messages")
	}
	return page, nil
}

func validateConversationQuery(tenantID, conversationID string) error {
	if !validIdentityID(tenantID) {
		return invalidInput("tenant_id")
	}
	if conversationID == "" || !validText(conversationID) {
		return invalidInput("conversation_id")
	}
	return nil
}

// Both lists distinguish an absent parent from an existing parent with no entries.
// Use the caller's operation context so both queries share one timeout budget.
func (s *Store) requireConversation(ctx context.Context, tenantID, conversationID, op string) error {
	var id string
	err := s.pool.QueryRow(ctx, `
		select id from conversations
		where tenant_id = $1 and id = $2`,
		tenantID, conversationID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConversationNotFound
	}
	if err != nil {
		return storeOpError(ctx, op)
	}
	return nil
}

// requireOwnedConversation 在团队范围内再校验会话创建者；
// 不属于该用户的会话与不存在的会话统一返回未找到，不泄露存在性。
// Run 列表在第 11 步切换到本检查，当前保留旧的团队级 helper。
func (s *Store) requireOwnedConversation(ctx context.Context, tenantID, userID, conversationID, op string) error {
	var id string
	err := s.pool.QueryRow(ctx, `
		select id from conversations
		where tenant_id = $1 and id = $2 and created_by = $3`,
		tenantID, conversationID, userID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConversationNotFound
	}
	if err != nil {
		return storeOpError(ctx, op)
	}
	return nil
}
