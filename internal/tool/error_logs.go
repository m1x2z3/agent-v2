package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/errorlog"
	"agent-v2/internal/store"
)

const (
	maxErrorLogToolOutputBytes = 64 << 10
	errorLogDataSource         = "seed"
	defaultErrorLogLimit       = 10
	maxErrorLogToolLimit       = 20
)

// ErrErrorLogSearchFailed 表示查库、行校验或哈希失败；HTTP 层映射为内部错误。
var ErrErrorLogSearchFailed = errors.New("tool: error log search failed")

// errorLogArguments 保留可选字段的原始 JSON，以区分省略与显式 null。
type errorLogArguments struct {
	StartTime string          `json:"start_time"`
	EndTime   string          `json:"end_time"`
	Service   json.RawMessage `json:"service"`
	ErrorType json.RawMessage `json:"error_type"`
	Keyword   json.RawMessage `json:"keyword"`
	Limit     json.RawMessage `json:"limit"`
}

type errorLogOutput struct {
	LogID       string `json:"log_id"`
	OccurredAt  string `json:"occurred_at"`
	Service     string `json:"service"`
	ErrorType   string `json:"error_type"`
	Message     string `json:"message"`
	ContentHash string `json:"content_hash"`
}

type errorLogToolOutput struct {
	SchemaVersion int              `json:"schema_version"`
	DataSource    string           `json:"data_source"`
	Logs          []errorLogOutput `json:"logs"`
}

func (e *Executor) searchErrorLogs(ctx context.Context, raw json.RawMessage, tenantID string) (json.RawMessage, error) {
	var args errorLogArguments
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) || decodeArguments(raw, &args) != nil {
		return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
	}
	start, err := store.ParseErrorLogTime(args.StartTime)
	if err != nil {
		return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
	}
	end, err := store.ParseErrorLogTime(args.EndTime)
	if err != nil {
		return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
	}
	service, err := decodeOptionalErrorLogString(args.Service)
	if err != nil {
		return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
	}
	errorType, err := decodeOptionalErrorLogString(args.ErrorType)
	if err != nil {
		return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
	}
	keyword, err := decodeOptionalErrorLogString(args.Keyword)
	if err != nil {
		return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
	}
	limit := defaultErrorLogLimit
	if len(args.Limit) != 0 {
		if string(args.Limit) == "null" || json.Unmarshal(args.Limit, &limit) != nil ||
			limit < 1 || limit > maxErrorLogToolLimit {
			return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
		}
	}

	entries, err := e.errorLogs.Search(ctx, tenantID, store.SearchErrorLogsParams{
		StartTime: start, EndTime: end, Service: service, ErrorType: errorType,
		Keyword: keyword, Limit: limit,
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) || errors.Is(err, store.ErrInvalidErrorLogQuery) {
			return nil, fmt.Errorf("%w: error log parameters are invalid", ErrInvalidArguments)
		}
		return nil, &errorLogToolError{cause: err}
	}
	output := errorLogToolOutput{
		SchemaVersion: 1, DataSource: errorLogDataSource,
		Logs: make([]errorLogOutput, 0, len(entries)),
	}
	for _, entry := range entries {
		output.Logs = append(output.Logs, errorLogOutput{
			LogID: entry.Log.LogID, OccurredAt: store.FormatErrorLogTime(entry.Log.OccurredAt),
			Service: entry.Log.Service, ErrorType: entry.Log.ErrorType,
			Message: entry.Log.Message, ContentHash: entry.ContentHash,
		})
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return nil, fmt.Errorf("%w: error log result could not be encoded", ErrToolFailed)
	}
	if len(encoded) > maxErrorLogToolOutputBytes {
		return nil, fmt.Errorf("%w: error log result exceeds %d bytes", ErrToolFailed, maxErrorLogToolOutputBytes)
	}
	return encoded, nil
}

// decodeOptionalErrorLogString 区分省略与显式 null/空串/全空白。
func decodeOptionalErrorLogString(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	if string(raw) == "null" {
		return "", errors.New("explicit null")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	if strings.TrimSpace(value) == "" {
		return "", errors.New("blank")
	}
	return value, nil
}

// errorLogToolError 保留 Reader 分类；对外只输出固定文本。
type errorLogToolError struct {
	cause error
}

func (e *errorLogToolError) Error() string {
	switch {
	case errors.Is(e.cause, errorlog.ErrModelAccessNotApproved):
		return "tool: error log model access not approved"
	case errors.Is(e.cause, errorlog.ErrSearchTimeout):
		return "tool: error log search timed out"
	default:
		return "tool: error log search failed"
	}
}

func (e *errorLogToolError) Unwrap() error { return e.cause }

func (e *errorLogToolError) Is(target error) bool {
	switch {
	case errors.Is(e.cause, errorlog.ErrModelAccessNotApproved):
		return target == errorlog.ErrModelAccessNotApproved
	case errors.Is(e.cause, errorlog.ErrSearchTimeout):
		return target == errorlog.ErrSearchTimeout
	default:
		return target == ErrErrorLogSearchFailed
	}
}
