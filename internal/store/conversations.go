package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// MessageRole 是消息角色。当前 HTTP 只写 user；assistant 由后续阶段的
// Run 收尾写入。
type MessageRole string

const (
	MessageRoleUser      MessageRole = "user"
	MessageRoleAssistant MessageRole = "assistant"
)

// CreateConversationParams 是创建会话的入参。TenantID 与 ID 由调用方提供，
// Store 不生成随机 ID，也不持有租户。
type CreateConversationParams struct {
	TenantID string
	ID       string
	Title    string
}

// AppendMessageParams 是追加消息的入参。
type AppendMessageParams struct {
	TenantID       string
	ConversationID string
	ID             string
	Role           MessageRole
	Content        string
}

// Conversation 是会话的对外结构，不包含 tenant，避免 HTTP DTO 泄露隔离字段。
type Conversation struct {
	ID        string
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Message 是消息的对外结构。
type Message struct {
	ID             string
	ConversationID string
	Sequence       int64
	Role           MessageRole
	Content        string
	CreatedAt      time.Time
}

// ErrConversationNotFound 表示会话不存在或不属于当前租户，两者不可区分。
var ErrConversationNotFound = errors.New("store: conversation not found")

// ErrInvalidInput 表示入参校验失败，只附加字段名，不附加值。
var ErrInvalidInput = errors.New("store: invalid input")

// validText 判断字符串能否作为 PostgreSQL text 保存：
// 必须是合法 UTF-8，且不能包含 NUL（text 不允许 0x00）。
func validText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// invalidInput 包装 ErrInvalidInput，只暴露字段名。
func invalidInput(field string) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, field)
}

// storeOpError 保留 Context 分类；其余失败只返回固定操作名。
func storeOpError(ctx context.Context, op string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("store: %s: %w", op, ctxErr)
	}
	return fmt.Errorf("store: %s failed", op)
}

// CreateConversation 插入一条会话记录。
//
// 单条 SQL 完成，不为单语句开启事务；时间由数据库生成。
func (s *Store) CreateConversation(ctx context.Context, params CreateConversationParams) (Conversation, error) {
	tenantID := strings.TrimSpace(params.TenantID)
	id := strings.TrimSpace(params.ID)
	title := strings.TrimSpace(params.Title)

	if tenantID == "" || !validText(tenantID) {
		return Conversation{}, invalidInput("tenant_id")
	}
	if id == "" || !validText(id) {
		return Conversation{}, invalidInput("id")
	}
	if !validText(title) {
		return Conversation{}, invalidInput("title")
	}
	// 参数校验后、访问 pool 前先检查调用方 Context。
	if err := ctx.Err(); err != nil {
		return Conversation{}, fmt.Errorf("store: create conversation: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.pool == nil {
		return Conversation{}, errors.New("store: create conversation failed")
	}

	var conversation Conversation
	err := s.pool.QueryRow(opCtx, `
		insert into conversations (tenant_id, id, title)
		values ($1, $2, $3)
		returning id, title, created_at, updated_at`,
		tenantID, id, title,
	).Scan(&conversation.ID, &conversation.Title, &conversation.CreatedAt, &conversation.UpdatedAt)
	if err != nil {
		return Conversation{}, storeOpError(opCtx, "create conversation")
	}

	return conversation, nil
}

// AppendMessage 在事务里锁定会话、分配序号并插入消息。
//
// 事务顺序固定：UPDATE 会话（存在性检查 + 行锁 + 更新时间）-> 读取最大序号
// -> 插入消息。任一步失败整体回滚，不会留下已更新的 updated_at。
func (s *Store) AppendMessage(ctx context.Context, params AppendMessageParams) (Message, error) {
	tenantID := strings.TrimSpace(params.TenantID)
	conversationID := strings.TrimSpace(params.ConversationID)
	id := strings.TrimSpace(params.ID)
	content := strings.TrimSpace(params.Content)

	if tenantID == "" || !validText(tenantID) {
		return Message{}, invalidInput("tenant_id")
	}
	if conversationID == "" || !validText(conversationID) {
		return Message{}, invalidInput("conversation_id")
	}
	if id == "" || !validText(id) {
		return Message{}, invalidInput("id")
	}
	switch params.Role {
	case MessageRoleUser, MessageRoleAssistant:
	default:
		return Message{}, invalidInput("role")
	}
	if content == "" || !validText(content) {
		return Message{}, invalidInput("content")
	}
	if err := ctx.Err(); err != nil {
		return Message{}, fmt.Errorf("store: append message: %w", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.pool == nil {
		return Message{}, errors.New("store: append message failed")
	}

	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return Message{}, storeOpError(opCtx, "append message")
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(opCtx)) }()

	// 更新父行同时完成存在性检查与会话行锁：并发追加在这里串行。
	var lockedID string
	err = tx.QueryRow(opCtx, `
		update conversations
		set updated_at = now()
		where tenant_id = $1 and id = $2
		returning id`,
		tenantID, conversationID,
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Message{}, ErrConversationNotFound
	}
	if err != nil {
		return Message{}, storeOpError(opCtx, "append message")
	}

	var sequence int64
	if err := tx.QueryRow(opCtx, `
		select coalesce(max(sequence), 0) + 1
		from messages
		where tenant_id = $1 and conversation_id = $2`,
		tenantID, conversationID,
	).Scan(&sequence); err != nil {
		return Message{}, storeOpError(opCtx, "append message")
	}

	message := Message{
		ID:             id,
		ConversationID: conversationID,
		Sequence:       sequence,
		Role:           params.Role,
		Content:        content,
	}
	if err := tx.QueryRow(opCtx, `
		insert into messages (tenant_id, conversation_id, id, sequence, role, content)
		values ($1, $2, $3, $4, $5, $6)
		returning created_at`,
		tenantID, conversationID, id, sequence, string(params.Role), content,
	).Scan(&message.CreatedAt); err != nil {
		return Message{}, storeOpError(opCtx, "append message")
	}

	if err := tx.Commit(opCtx); err != nil {
		return Message{}, storeOpError(opCtx, "append message")
	}

	return message, nil
}
