package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxErrorLogIDBytes        = 64
	maxErrorLogServiceBytes   = 64
	maxErrorLogTypeBytes      = 64
	maxErrorLogMessageBytes   = 256
	maxErrorLogKeywordBytes   = 128
	minErrorLogLimit          = 1
	maxErrorLogLimit          = 20
	maxErrorLogRange          = 31 * 24 * time.Hour
	errorLogTimeLayout        = time.RFC3339
	errorLogContentHashDomain = "error-log-model-content-v1"
	maxErrorLogYear           = 9999
	minErrorLogYear           = 1
)

var (
	// 标准解析器会接受逗号小数、单数字小时及越界偏移；先收紧文本格式，
	// 日期是否合法仍交给 time.Parse 判断，不自行实现日历计算。
	errorLogTimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,6})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])$`)

	// ErrInvalidErrorLogData 表示日志行不满足字段、时间或哈希前置约束。
	ErrInvalidErrorLogData = errors.New("store: invalid error log data")
	// ErrInvalidErrorLogQuery 表示查询时间、过滤条件或上限非法。
	ErrInvalidErrorLogQuery = errors.New("store: invalid error log query")
)

// ErrorLog 是团队内的合成错误日志记录；created_at 不参与内容身份。
type ErrorLog struct {
	TenantID   string
	LogID      string
	OccurredAt time.Time
	Service    string
	ErrorType  string
	Message    string
	CreatedAt  time.Time
}

// SearchErrorLogsParams 的团队由可信调用方注入，其余过滤条件必须已校验。
// Service/ErrorType/Keyword 为空表示不限制；Keyword 为字面子串。
type SearchErrorLogsParams struct {
	TenantID  string
	StartTime time.Time
	EndTime   time.Time
	Service   string
	ErrorType string
	Keyword   string
	Limit     int
}

// ParseErrorLogTime 严格解析 RFC3339，最多 6 位小数秒，并转为 UTC。
// 不使用宽松布局，避免接受非 RFC3339 文本或依赖数据库隐式舍入。
func ParseErrorLogTime(value string) (time.Time, error) {
	if !errorLogTimePattern.MatchString(value) {
		return time.Time{}, invalidInput("occurred_at")
	}
	parsed, err := time.Parse(errorLogTimeLayout, value)
	if err != nil {
		return time.Time{}, invalidInput("occurred_at")
	}
	if parsed.Year() < minErrorLogYear || parsed.Year() > maxErrorLogYear {
		return time.Time{}, invalidInput("occurred_at")
	}
	// 偏移换算可能跨到公元 0 年或 10000 年；持久化和哈希都使用 UTC，
	// 因而必须在归一化后再次检查范围，不能只验证输入的四位年份。
	normalized := parsed.UTC()
	if err := validateErrorLogTime(normalized); err != nil {
		return time.Time{}, err
	}
	return normalized, nil
}

// FormatErrorLogTime 返回 UTC RFC3339Nano，作为输出和哈希的唯一时间表示。
func FormatErrorLogTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

// ValidateErrorLog 按表约束校验日志字段；created_at 允许为零值。
func ValidateErrorLog(log ErrorLog) error {
	if log.TenantID == "" || !validText(log.TenantID) {
		return invalidInput("tenant_id")
	}
	if !validErrorLogID(log.LogID) {
		return invalidInput("log_id")
	}
	if err := validateErrorLogTime(log.OccurredAt); err != nil {
		return err
	}
	if !validErrorLogAlias(log.Service) {
		return invalidInput("service")
	}
	if !validErrorLogAlias(log.ErrorType) {
		return invalidInput("error_type")
	}
	if !validErrorLogMessage(log.Message) {
		return invalidInput("message")
	}
	return nil
}

// validateErrorLogTime 校验 UTC 年份范围与微秒精度。
// time.Time 零值对应合法的公元 1 年起点；必填文本由解析入口拒绝，不能在此误拒年份下界。
func validateErrorLogTime(value time.Time) error {
	value = value.UTC()
	if value.Nanosecond()%1000 != 0 ||
		value.Year() < minErrorLogYear || value.Year() > maxErrorLogYear {
		return invalidInput("occurred_at")
	}
	return nil
}

// ValidateSearchErrorLogsParams 校验时间范围、可选过滤、关键词和上限。
// 团队只校验非空/文本合法性；它应由可信调用方注入，不能来自模型参数。
func ValidateSearchErrorLogsParams(params SearchErrorLogsParams) error {
	if params.TenantID == "" || !validText(params.TenantID) {
		return invalidInput("tenant_id")
	}
	return ValidateErrorLogFilters(params)
}

// ValidateErrorLogFilters 在委派前即可校验模型提供的筛选项。查库仍须校验可信团队。
func ValidateErrorLogFilters(params SearchErrorLogsParams) error {
	if err := validateErrorLogTime(params.StartTime); err != nil {
		return err
	}
	if err := validateErrorLogTime(params.EndTime); err != nil {
		return err
	}
	if !params.StartTime.Before(params.EndTime) {
		return ErrInvalidErrorLogQuery
	}
	if params.EndTime.Sub(params.StartTime) > maxErrorLogRange {
		return ErrInvalidErrorLogQuery
	}
	if params.Service != "" && !validErrorLogAlias(params.Service) {
		return invalidInput("service")
	}
	if params.ErrorType != "" && !validErrorLogAlias(params.ErrorType) {
		return invalidInput("error_type")
	}
	if params.Keyword != "" && !validErrorLogKeyword(params.Keyword) {
		return invalidInput("keyword")
	}
	if params.Limit < minErrorLogLimit || params.Limit > maxErrorLogLimit {
		return invalidInput("limit")
	}
	return nil
}

func validErrorLogID(value string) bool {
	if len(value) == 0 || len(value) > maxErrorLogIDBytes {
		return false
	}
	return strings.Trim(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func validErrorLogAlias(value string) bool {
	if len(value) == 0 || len(value) > maxErrorLogServiceBytes {
		return false
	}
	c := value[0]
	if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
		return false
	}
	return strings.Trim(value, "abcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func validErrorLogMessage(value string) bool {
	if strings.TrimSpace(value) == "" || len(value) > maxErrorLogMessageBytes ||
		!utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validErrorLogKeyword(value string) bool {
	if strings.TrimSpace(value) == "" || len(value) > maxErrorLogKeywordBytes ||
		!utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ErrorLogContentHash 从实际业务字段计算模型外发内容哈希。
//
// 域标记后按固定顺序编码 log_id、UTC 时间、service、error_type、message；
// 每个字段先写大端 uint64 长度，再写原始 UTF-8 字节。tenant_id 由批准键单独绑定，
// created_at 不参与；内容或时间变化后旧批准自动失效。
func ErrorLogContentHash(log ErrorLog) (string, error) {
	if err := ValidateErrorLog(log); err != nil {
		return "", err
	}
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(errorLogContentHashDomain))
	writeErrorLogHashField(hasher, log.LogID)
	writeErrorLogHashField(hasher, FormatErrorLogTime(log.OccurredAt))
	writeErrorLogHashField(hasher, log.Service)
	writeErrorLogHashField(hasher, log.ErrorType)
	writeErrorLogHashField(hasher, log.Message)
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func writeErrorLogHashField(hasher interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = hasher.Write(length[:])
	_, _ = hasher.Write([]byte(value))
}

// SearchErrorLogs 按可信团队、半开时间范围和可选过滤查询日志。
// 一次参数化 SQL 完成过滤、稳定排序和 LIMIT；不加载团队全量记录。
func (s *Store) SearchErrorLogs(ctx context.Context, params SearchErrorLogsParams) ([]ErrorLog, error) {
	if err := ValidateSearchErrorLogsParams(params); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: search error logs: %w", err)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.pool == nil {
		return nil, errors.New("store: search error logs failed")
	}

	// 空字符串表示不限制；空值不可能是合法服务/类别/关键词，因此不会误过滤。
	rows, err := s.pool.Query(opCtx, `
		select tenant_id, log_id, occurred_at, service, error_type, message, created_at
		from error_logs
		where tenant_id = $1
		  and occurred_at >= $2 and occurred_at < $3
		  and ($4 = '' or service = $4)
		  and ($5 = '' or error_type = $5)
		  and ($6 = '' or strpos(message, $6) > 0)
		order by occurred_at desc, log_id collate "C" desc
		limit $7`,
		params.TenantID, params.StartTime.UTC(), params.EndTime.UTC(),
		params.Service, params.ErrorType, params.Keyword, params.Limit)
	if err != nil {
		return nil, errorLogQueryError(opCtx, err)
	}
	defer rows.Close()

	logs := make([]ErrorLog, 0)
	for rows.Next() {
		var log ErrorLog
		if err := rows.Scan(&log.TenantID, &log.LogID, &log.OccurredAt,
			&log.Service, &log.ErrorType, &log.Message, &log.CreatedAt); err != nil {
			return nil, errorLogQueryError(opCtx, err)
		}
		// 不仅依赖表约束：跨团队或非法存量行必须失败，不能混入结果。
		if log.TenantID != params.TenantID || ValidateErrorLog(log) != nil ||
			log.CreatedAt.IsZero() {
			return nil, ErrInvalidErrorLogData
		}
		logs = append(logs, log)
	}
	if err := rows.Err(); err != nil {
		return nil, errorLogQueryError(opCtx, err)
	}
	if err := opCtx.Err(); err != nil {
		return nil, fmt.Errorf("store: search error logs: %w", err)
	}
	return logs, nil
}

// errorLogQueryError 只暴露固定操作名，保留 cause 供错误分类，不输出 SQL 或行内容。
type errorLogQueryErrorType struct {
	cause error
}

func (e *errorLogQueryErrorType) Error() string { return "store: search error logs failed" }

func (e *errorLogQueryErrorType) Unwrap() error { return e.cause }

func errorLogQueryError(ctx context.Context, cause error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		// 同时保留取消分类和数据库原因；外层固定文本不会打印 Join 的诊断内容。
		cause = errors.Join(ctxErr, cause)
	}
	return &errorLogQueryErrorType{cause: cause}
}
