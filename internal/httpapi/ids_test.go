package httpapi

import (
	"bytes"
	cryptorand "crypto/rand"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
)

// uuidV4Pattern 匹配标准的 UUID v4 文本（8-4-4-4-12，version 位为 4）。
var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestNewPrefixedIDFormat(t *testing.T) {
	id, err := newPrefixedID("req_", bytes.NewReader(make([]byte, 16)))
	if err != nil {
		t.Fatalf("newPrefixedID() error = %v, want nil", err)
	}

	if len(id) <= len("req_") {
		t.Fatalf("id = %q, want a prefix plus a UUID", id)
	}
	uuid := id[len("req_"):]
	if !uuidV4Pattern.MatchString(uuid) {
		t.Fatalf("uuid = %q, want a UUID v4", uuid)
	}
}

func TestNewPrefixedIDSetsVersionAndVariantBits(t *testing.T) {
	// 全 1 的输入经过置位后，version 必须是 4、variant 必须是 10xx。
	raw := bytes.Repeat([]byte{0xff}, 16)
	id, err := newPrefixedID("run_", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("newPrefixedID() error = %v, want nil", err)
	}

	uuid := id[len("run_"):]
	if uuid[14] != '4' {
		t.Fatalf("version nibble = %q, want '4'", uuid[14])
	}
	if uuid[19] != '8' && uuid[19] != '9' && uuid[19] != 'a' && uuid[19] != 'b' {
		t.Fatalf("variant nibble = %q, want one of 8/9/a/b", uuid[19])
	}
}

func TestNewPrefixedIDIsRandom(t *testing.T) {
	seen := make(map[string]struct{}, 64)

	for i := 0; i < 64; i++ {
		id, err := newPrefixedID("req_", cryptorand.Reader)
		if err != nil {
			t.Fatalf("newPrefixedID() error = %v, want nil", err)
		}
		if _, duplicate := seen[id]; duplicate {
			t.Fatalf("generated a duplicate id %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestNewRequestAndRunIDsAreIndependent(t *testing.T) {
	requestID, err := newRequestID()
	if err != nil {
		t.Fatalf("newRequestID() error = %v, want nil", err)
	}
	runID, err := newRunID()
	if err != nil {
		t.Fatalf("newRunID() error = %v, want nil", err)
	}

	if requestID == runID {
		t.Fatalf("request_id and run_id are identical: %q", requestID)
	}
	// 不能只是换前缀：去掉前缀后的随机部分也必须不同。
	if requestID[len(requestIDPrefix):] == runID[len(runIDPrefix):] {
		t.Fatalf("ids share the same random part: %q / %q", requestID, runID)
	}
}

func TestNewPrefixedIDPropagatesRandomFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader io.Reader
	}{
		{name: "read error", reader: errorReader{}},
		{name: "short read", reader: bytes.NewReader([]byte{1, 2, 3})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := newPrefixedID("req_", tc.reader)
			if err == nil {
				t.Fatalf("newPrefixedID() = %q, want an error", id)
			}
			if id != "" {
				t.Fatalf("id = %q, want an empty id on failure", id)
			}
		})
	}
}

// errorReader 永远返回错误，用于覆盖随机源失败路径。
type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("random source failed") }

func TestConversationAndMessageIDs(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		gen    func() (string, error)
	}{
		{"conversation", "conv_", newConversationID},
		{"message", "msg_", newMessageID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(map[string]struct{}, 64)
			for i := 0; i < 64; i++ {
				id, err := tc.gen()
				if err != nil {
					t.Fatalf("%s() error = %v, want nil", tc.name, err)
				}
				if !strings.HasPrefix(id, tc.prefix) {
					t.Fatalf("id = %q, want prefix %q", id, tc.prefix)
				}
				uuid := strings.TrimPrefix(id, tc.prefix)
				if !uuidV4Pattern.MatchString(uuid) {
					t.Fatalf("uuid = %q, want a UUID v4", uuid)
				}
				if _, dup := seen[id]; dup {
					t.Fatalf("duplicate id %q", id)
				}
				seen[id] = struct{}{}
			}
		})
	}
}

func TestConversationAndMessageIDsAreIndependent(t *testing.T) {
	conversationID, err := newConversationID()
	if err != nil {
		t.Fatalf("newConversationID() error = %v", err)
	}
	messageID, err := newMessageID()
	if err != nil {
		t.Fatalf("newMessageID() error = %v", err)
	}

	if conversationID == messageID {
		t.Fatal("conversation and message IDs must differ")
	}
	if strings.HasPrefix(messageID, "conv_") || strings.HasPrefix(conversationID, "msg_") {
		t.Fatal("conversation and message IDs must not share prefixes")
	}
}
