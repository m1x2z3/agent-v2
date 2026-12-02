package httpapi

import (
	"crypto/rand"
	"fmt"
	"io"
)

// request/run ID 的前缀。两者都只在本次响应与日志中用于关联，不持久化。
const (
	requestIDPrefix      = "req_"
	runIDPrefix          = "run_"
	conversationIDPrefix = "conv_"
	messageIDPrefix      = "msg_"
)

// newRequestID 生成一次请求的 request ID。
func newRequestID() (string, error) {
	return newPrefixedID(requestIDPrefix, rand.Reader)
}

// newRunID 生成一次真正进入 Agent 的执行 run ID。
func newRunID() (string, error) {
	return newPrefixedID(runIDPrefix, rand.Reader)
}

// newConversationID 生成一个会话 ID。
func newConversationID() (string, error) {
	return newPrefixedID(conversationIDPrefix, rand.Reader)
}

// newMessageID 生成一个消息 ID。
func newMessageID() (string, error) {
	return newPrefixedID(messageIDPrefix, rand.Reader)
}

// newPrefixedID 用给定随机源生成「前缀 + UUID v4 文本」。
//
// 抽取随机源参数是为了让随机源失败可以被确定性测试覆盖；
// 生产调用始终传入 crypto/rand.Reader。随机源失败时返回错误，
// 不退化为空 ID、固定 ID 或时间戳。
func newPrefixedID(prefix string, reader io.Reader) (string, error) {
	var raw [16]byte
	if _, err := io.ReadFull(reader, raw[:]); err != nil {
		return "", fmt.Errorf("httpapi: generate id: %w", err)
	}

	// RFC 4122：设置 version 4 与 variant 10xx。
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80

	return prefix + formatUUID(raw), nil
}

// formatUUID 把 16 字节格式化成 8-4-4-4-12 的小写十六进制文本。
func formatUUID(raw [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}
