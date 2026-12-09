package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// noPoolStore 只有合法 Timeout、pool 为 nil，用于验证参数与 Context 前置失败：
// 如果实现越过校验访问 pool，这里会失败而不是静默通过。
func noPoolStore() *Store {
	return &Store{timeout: time.Second}
}

func TestCreateConversationRejectsInvalidInput(t *testing.T) {
	store := noPoolStore()

	cases := map[string]CreateConversationParams{
		"empty tenant":       {TenantID: "   ", ID: "conv_1"},
		"empty id":           {TenantID: "local", ID: "  "},
		"nul tenant":         {TenantID: "local\x00", ID: "conv_1"},
		"invalid utf8 id":    {TenantID: "local", ID: "conv_\xff"},
		"invalid utf8 title": {TenantID: "local", ID: "conv_1", Title: "\xff"},
	}
	for name, params := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := store.CreateConversation(context.Background(), params)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestAppendMessageRejectsInvalidInput(t *testing.T) {
	store := noPoolStore()

	cases := map[string]AppendMessageParams{
		"empty tenant":         {TenantID: " ", ConversationID: "conv_1", ID: "msg_1", Role: MessageRoleUser, Content: "x"},
		"empty conv id":        {TenantID: "local", ConversationID: " ", ID: "msg_1", Role: MessageRoleUser, Content: "x"},
		"empty message id":     {TenantID: "local", ConversationID: "conv_1", ID: " ", Role: MessageRoleUser, Content: "x"},
		"invalid role":         {TenantID: "local", ConversationID: "conv_1", ID: "msg_1", Role: "system", Content: "x"},
		"blank content":        {TenantID: "local", ConversationID: "conv_1", ID: "msg_1", Role: MessageRoleUser, Content: "   "},
		"nul content":          {TenantID: "local", ConversationID: "conv_1", ID: "msg_1", Role: MessageRoleUser, Content: "a\x00b"},
		"invalid utf8 content": {TenantID: "local", ConversationID: "conv_1", ID: "msg_1", Role: MessageRoleUser, Content: "\xff"},
		"nul conversation":     {TenantID: "local", ConversationID: "conv\x00", ID: "msg_1", Role: MessageRoleUser, Content: "x"},
	}
	for name, params := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := store.AppendMessage(context.Background(), params)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestConversationWritesHonorCanceledContext(t *testing.T) {
	store := noPoolStore()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := store.CreateConversation(ctx, CreateConversationParams{TenantID: "local", UserID: testUserID, ID: "conv_1"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateConversation error = %v, want context.Canceled", err)
	}

	_, err = store.AppendMessage(ctx, AppendMessageParams{
		TenantID:       "local",
		UserID:         "user-1",
		ConversationID: "conv_1",
		ID:             "msg_1",
		Role:           MessageRoleUser,
		Content:        "hello",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("AppendMessage error = %v, want context.Canceled", err)
	}
}

func TestStoreErrorsDoNotLeakValues(t *testing.T) {
	store := noPoolStore()
	const secret = "sk-should-not-leak"

	// pool 为 nil：合法参数会走到「固定操作失败」，错误里不能带 Title/Content。
	_, err := store.CreateConversation(context.Background(), CreateConversationParams{
		TenantID: "local",
		UserID:   testUserID,
		ID:       "conv_1",
		Title:    secret,
	})
	if err == nil {
		t.Fatal("CreateConversation() error = nil, want a failure with a nil pool")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the title: %v", err)
	}

	_, err = store.AppendMessage(context.Background(), AppendMessageParams{
		TenantID:       "local",
		UserID:         testUserID,
		ConversationID: "conv_1",
		ID:             "msg_1",
		Role:           MessageRoleUser,
		Content:        secret,
	})
	if err == nil {
		t.Fatal("AppendMessage() error = nil, want a failure with a nil pool")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the content: %v", err)
	}
}
