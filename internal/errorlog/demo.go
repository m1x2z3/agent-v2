// Package errorlog 提供固定错误日志样例与团队级只读查询编排。
package errorlog

import (
	"fmt"
	"time"

	"agent-v2/internal/store"
)

const (
	// DemoDatasetVersion 是固定样例的唯一版本标识。
	DemoDatasetVersion = "error-log-demo-v1"
	// DemoLogCount 是每个团队的固定样例数量。
	DemoLogCount = 500
)

var (
	demoStart = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// 半开范围覆盖最后一对事件 2026-12-06T04:30:00Z。
	demoEnd = time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC)
	// 相邻两个编号共享事件时间，每对间隔 30 分钟。
	demoServices   = []string{"auth-api", "document-api", "task-worker", "gateway"}
	demoErrorTypes = []string{
		"timeout", "connection_failed", "dependency_unavailable",
		"rate_limited", "validation_failed",
	}
	demoMessages = map[string]string{
		"timeout":                "Synthetic dependency request timed out.",
		"connection_failed":      "Synthetic connection to dependency failed.",
		"dependency_unavailable": "Synthetic dependency unavailable.",
		"rate_limited":           "Synthetic upstream rate limit reached.",
		"validation_failed":      "Synthetic request validation failed.",
	}
)

// DemoStartTime 返回样例半开范围的起点（UTC）。
func DemoStartTime() time.Time { return demoStart }

// DemoEndTime 返回样例半开范围的终点（UTC，不含）。
func DemoEndTime() time.Time { return demoEnd }

// DemoLogs 生成当前团队的固定 500 条样例。
// 每次调用返回独立切片；不包含随机数、当前时间、真实用户或真实服务地址。
func DemoLogs(tenantID string) []store.ErrorLog {
	logs := make([]store.ErrorLog, 0, DemoLogCount)
	for i := 1; i <= DemoLogCount; i++ {
		pair := (i - 1) / 2
		service := demoServices[pair%len(demoServices)]
		errorType := demoErrorTypes[pair%len(demoErrorTypes)]
		logs = append(logs, store.ErrorLog{
			TenantID:   tenantID,
			LogID:      fmt.Sprintf("LOG-%04d", i),
			OccurredAt: demoStart.Add(time.Duration(pair) * 30 * time.Minute),
			Service:    service,
			ErrorType:  errorType,
			Message:    demoMessages[errorType],
		})
	}
	return logs
}
