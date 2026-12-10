package errorlog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agent-v2/internal/store"
)

var (
	// ErrInvalidReaderConfig 表示 Reader 缺少 Store 或超时非法。
	ErrInvalidReaderConfig = errors.New("errorlog: reader requires store and positive timeout")
	// ErrModelAccessNotApproved 表示选中结果中至少一条未获当前团队/内容哈希批准。
	ErrModelAccessNotApproved = errors.New("errorlog: model access not approved")
	// ErrSearchTimeout 表示日志 Reader 总预算在父请求仍有效时耗尽。
	ErrSearchTimeout = errors.New("errorlog: search timeout")
)

// LogStore 是 Reader 需要的最小查询能力；由 Store 实现，测试使用 Fake。
type LogStore interface {
	SearchErrorLogs(ctx context.Context, params store.SearchErrorLogsParams) ([]store.ErrorLog, error)
}

// ModelAccess 只回答团队/日志编号/内容哈希是否已批准；nil 表示没有任何批准。
type ModelAccess interface {
	IsApproved(tenantID, logID, contentHash string) bool
}

// Entry 是已通过外发批准的单条日志及其实际内容哈希。
type Entry struct {
	Log         store.ErrorLog
	ContentHash string
}

// Reader 编排“按可信团队查询 → 校验 → 实际哈希 → 整批批准”。
// 不缓存团队、查询结果或批准；每次调用独立持有输入与结果。
type Reader struct {
	logs    LogStore
	access  ModelAccess
	timeout time.Duration
}

// NewReader 校验依赖并复制总预算；access 允许为 nil，表示不批准任何日志。
func NewReader(logs LogStore, access ModelAccess, timeout time.Duration) (*Reader, error) {
	if logs == nil || timeout <= 0 {
		return nil, ErrInvalidReaderConfig
	}
	return &Reader{logs: logs, access: access, timeout: timeout}, nil
}

// Search 在可信团队和总预算内查询日志，再逐条重算哈希并检查外发批准。
// 任一选中记录未批准时整次返回 ErrModelAccessNotApproved，绝不返回部分结果。
func (r *Reader) Search(ctx context.Context, tenantID string, params store.SearchErrorLogsParams) ([]Entry, error) {
	if ctx == nil || r == nil || r.logs == nil || r.timeout <= 0 {
		return nil, ErrInvalidReaderConfig
	}
	// 团队只能由可信调用方注入；忽略调用方可能带入的 tenant 值。
	params.TenantID = tenantID
	if err := store.ValidateSearchErrorLogsParams(params); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 查库、行校验、哈希和批准共享同一总预算；Store 内部仍受数据库超时约束。
	opCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	logs, err := r.logs.SearchErrorLogs(opCtx, params)
	if err != nil {
		return nil, r.searchError(ctx, opCtx, "query error logs", err)
	}
	// 依赖可能在期限结束后仍返回成功，包括空结果；先检查预算再处理数据。
	if err := opCtx.Err(); err != nil {
		return nil, r.searchError(ctx, opCtx, "query error logs", err)
	}
	entries := make([]Entry, 0, len(logs))
	for _, log := range logs {
		if err := opCtx.Err(); err != nil {
			return nil, r.searchError(ctx, opCtx, "hash error logs", err)
		}
		// 从实际查询行重新计算，不信任数据库缓存或工具参数提供的摘要。
		hash, err := store.ErrorLogContentHash(log)
		if err != nil {
			// 这是存量数据故障，不暴露校验器的输入错误类别，避免工具层误报用户参数非法。
			err = fmt.Errorf("%w: stored row", store.ErrInvalidErrorLogData)
		}
		if opCtx.Err() != nil {
			return nil, r.searchError(ctx, opCtx, "hash error logs", err)
		}
		if err != nil {
			return nil, err
		}
		approved := r.access != nil && r.access.IsApproved(tenantID, log.LogID, hash)
		// 批准调用也消耗同一预算；先处理取消/超时，避免把超时误报成外发拒绝。
		if err := opCtx.Err(); err != nil {
			return nil, r.searchError(ctx, opCtx, "approve error logs", err)
		}
		if !approved {
			// 任一条未批准就拒绝整批，未批准内容不进入成功结果或后续模型。
			return nil, ErrModelAccessNotApproved
		}
		entries = append(entries, Entry{Log: log, ContentHash: hash})
	}
	if err := opCtx.Err(); err != nil {
		return nil, r.searchError(ctx, opCtx, "read error logs", err)
	}
	return entries, nil
}

// searchError 优先识别父请求结束，再识别局部预算耗尽；各分支都保留底层原因。
// Join 只放在安全包装内部，避免数据库诊断随格式化文本泄露。
func (r *Reader) searchError(ctx, opCtx context.Context, op string, cause error) error {
	if err := ctx.Err(); err != nil {
		cause = errors.Join(err, cause)
	} else if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
		cause = errors.Join(ErrSearchTimeout, opCtx.Err(), cause)
	}
	return &errorLogReadError{op: op, cause: cause}
}

// errorLogReadError 保留 cause 供 errors.Is/As，但不输出 SQL、日志内容或数据库诊断。
type errorLogReadError struct {
	op    string
	cause error
}

func (e *errorLogReadError) Error() string { return fmt.Sprintf("errorlog: %s failed", e.op) }

func (e *errorLogReadError) Unwrap() error { return e.cause }
