package queue

import (
	"errors"
	"strings"
	"testing"
)

func TestDecodeConsumerEntryRejectsInvalidEnvelope(t *testing.T) {
	base := workerEntry()
	tests := []struct {
		name string
		edit func(*RedisStreamMessage)
		want error
	}{
		{
			name: "missing field",
			edit: func(message *RedisStreamMessage) {
				message.Fields = message.Fields[:len(message.Fields)-1]
			},
			want: ErrInvalidConsumerEntry,
		},
		{
			name: "duplicate field",
			edit: func(message *RedisStreamMessage) {
				message.Fields = append(message.Fields, message.Fields[0])
			},
			want: ErrInvalidConsumerEntry,
		},
		{
			name: "unknown field",
			edit: func(message *RedisStreamMessage) {
				message.Fields = append(message.Fields, RedisStreamField{Key: "question", Value: "private"})
			},
			want: ErrConsumerEntryUnknown,
		},
		{
			name: "invalid stream id",
			edit: func(message *RedisStreamMessage) {
				message.ID = "not-a-stream-id"
			},
			want: ErrInvalidConsumerEntry,
		},
		{
			name: "invalid schema version",
			edit: func(message *RedisStreamMessage) {
				message.Fields[0].Value = "1"
			},
			want: ErrInvalidConsumerEntry,
		},
		{
			name: "invalid deadline",
			edit: func(message *RedisStreamMessage) {
				for index := range message.Fields {
					if message.Fields[index].Key == "async_deadline_at" {
						message.Fields[index].Value = "tomorrow"
					}
				}
			},
			want: ErrInvalidConsumerEntry,
		},
		{
			name: "invalid mode",
			edit: func(message *RedisStreamMessage) {
				for index := range message.Fields {
					if message.Fields[index].Key == "mode" {
						message.Fields[index].Value = "unknown"
					}
				}
			},
			want: ErrInvalidConsumerEntry,
		},
		{
			name: "invalid profile hash",
			edit: func(message *RedisStreamMessage) {
				for index := range message.Fields {
					if message.Fields[index].Key == "async_profile_hash" {
						message.Fields[index].Value = "not-a-hash"
					}
				}
			},
			want: ErrInvalidConsumerEntry,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			message := cloneConsumerMessage(base)
			test.edit(&message)
			_, err := DecodeConsumerEntry(message)
			if !errors.Is(err, test.want) {
				t.Fatalf("DecodeConsumerEntry() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestDecodeConsumerEntryEnforcesIssueApprovalBinding(t *testing.T) {
	message := workerEntry()
	for index := range message.Fields {
		if message.Fields[index].Key == "mode" {
			message.Fields[index].Value = "create_issue"
		}
		if message.Fields[index].Key == "execution_version" {
			message.Fields[index].Value = "1"
		}
	}

	if _, err := DecodeConsumerEntry(message); !errors.Is(err, ErrInvalidConsumerEntry) {
		t.Fatalf("DecodeConsumerEntry() error = %v, want missing approver binding", err)
	}

	message.Fields = append(message.Fields, RedisStreamField{Key: "approver_user_id", Value: "approver-a"})
	if _, err := DecodeConsumerEntry(message); err != nil {
		t.Fatalf("DecodeConsumerEntry() error = %v, want nil", err)
	}
}

func TestDecodeConsumerEntryDoesNotExposeMessageFields(t *testing.T) {
	message := workerEntry()
	message.Fields = append(message.Fields, RedisStreamField{Key: "prompt", Value: "private prompt"})
	_, err := DecodeConsumerEntry(message)
	if !errors.Is(err, ErrConsumerEntryUnknown) {
		t.Fatalf("DecodeConsumerEntry() error = %v, want unknown field", err)
	}
	if strings.Contains(err.Error(), "private prompt") || strings.Contains(err.Error(), "prompt") {
		t.Fatalf("DecodeConsumerEntry() leaked message field: %q", err)
	}
}

func cloneConsumerMessage(message RedisStreamMessage) RedisStreamMessage {
	cloned := RedisStreamMessage{ID: message.ID, Fields: make([]RedisStreamField, len(message.Fields))}
	copy(cloned.Fields, message.Fields)
	return cloned
}
