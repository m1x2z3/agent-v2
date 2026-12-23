package queue

import (
	"errors"
	"testing"
)

func TestDecodeRedisStreamReplyRESP3Map(t *testing.T) {
	raw := map[interface{}]interface{}{
		"agent-v2:async-runs": []interface{}{
			[]interface{}{
				"1740000000000-0",
				[]interface{}{"run_id", "run-1", "tenant_id", "tenant-1"},
			},
		},
	}

	messages, err := decodeRedisStreamReply(raw)
	if err != nil {
		t.Fatalf("decodeRedisStreamReply() error = %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("decoded message count = %d, want 1", len(messages))
	}
	if messages[0].ID != "1740000000000-0" {
		t.Fatalf("decoded message ID = %q", messages[0].ID)
	}
	if len(messages[0].Fields) != 2 || messages[0].Fields[0].Key != "run_id" ||
		messages[0].Fields[0].Value != "run-1" {
		t.Fatalf("decoded fields = %#v", messages[0].Fields)
	}
}

func TestDecodeRedisStreamReplyRESP2Array(t *testing.T) {
	raw := []interface{}{
		[]interface{}{
			"agent-v2:async-runs",
			[]interface{}{
				[]interface{}{
					[]byte("1740000000000-0"),
					[]interface{}{[]byte("run_id"), []byte("run-1")},
				},
			},
		},
	}

	messages, err := decodeRedisStreamReply(raw)
	if err != nil {
		t.Fatalf("decodeRedisStreamReply() error = %v", err)
	}
	if len(messages) != 1 || messages[0].Fields[0].Value != "run-1" {
		t.Fatalf("decoded messages = %#v", messages)
	}
}

func TestDecodeRedisStreamReplyRejectsMalformedMap(t *testing.T) {
	raw := map[interface{}]interface{}{
		"agent-v2:async-runs": "not-a-message-list",
	}

	_, err := decodeRedisStreamReply(raw)
	if !errors.Is(err, ErrConsumerRead) {
		t.Fatalf("decodeRedisStreamReply() error = %v, want %v", err, ErrConsumerRead)
	}
}
