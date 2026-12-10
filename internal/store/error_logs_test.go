package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func errorLogFixture() ErrorLog {
	return ErrorLog{TenantID: "issue-team", LogID: "LOG-0001",
		OccurredAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Service:    "auth-api", ErrorType: "timeout", Message: "Synthetic timeout"}
}

func TestErrorLogTimeContract(t *testing.T) {
	for _, value := range []string{
		"", "infinity", "2026-12-01T0:00:00Z", "2026-12-01T00:00:00,123456Z",
		"2026-12-01T00:00:00,123456000Z", "2026-12-01T00:00:00.1234560Z",
		"2026-12-01T00:00:00+24:00", "2026-12-01T00:00:00+00:60",
		"2026-12-01T00:00:00-24:00", "2026-12-01T00:00:00-00:60",
		"2026-12-01T00:00:00.Z", "2026-12-01T24:00:00Z", "2026-02-29T00:00:00Z",
		"2026-12-01T00:00:60Z", "2026-12-01T00:00:00Z\n", "2026-12-01t00:00:00z",
		"0000-12-31T23:00:00-01:00", "0001-01-01T00:00:00+00:01", "9999-12-31T23:59:59-00:01",
	} {
		if _, err := ParseErrorLogTime(value); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("invalid time accepted: %q", value)
		}
	}
	for value, want := range map[string]string{
		"0001-01-01T00:00:00Z":             "0001-01-01T00:00:00Z",
		"0001-01-01T01:00:00+01:00":        "0001-01-01T00:00:00Z",
		"9999-12-31T23:59:59.999999Z":      "9999-12-31T23:59:59.999999Z",
		"2026-12-01T08:00:00.123456+08:00": "2026-12-01T00:00:00.123456Z",
		"2026-12-01T23:59:00+23:59":        "2026-12-01T00:00:00Z",
		"2024-02-29T00:00:00Z":             "2024-02-29T00:00:00Z",
	} {
		got, err := ParseErrorLogTime(value)
		if err != nil || got.Location() != time.UTC || FormatErrorLogTime(got) != want || validateErrorLogTime(got) != nil {
			t.Fatalf("valid time normalization failed: %q", value)
		}
	}
	p := SearchErrorLogsParams{TenantID: "team", StartTime: time.Time{}, EndTime: time.Time{}.Add(time.Hour), Limit: 1}
	if err := ValidateSearchErrorLogsParams(p); err != nil {
		t.Fatal("legal year-one range rejected")
	}
}

func TestErrorLogValidationAndHash(t *testing.T) {
	item := errorLogFixture()
	hash, err := ErrorLogContentHash(item)
	if err != nil {
		t.Fatal(err)
	}
	// 独立构造固定字段与大端长度，不调用生产格式化/编码函数计算期望值。
	raw := []byte("error-log-model-content-v1")
	for _, field := range []string{"LOG-0001", "2026-12-01T00:00:00Z", "auth-api", "timeout", "Synthetic timeout"} {
		raw = append(raw, 0, 0, 0, 0, 0, 0, 0, byte(len(field)))
		raw = append(raw, field...)
	}
	digest := sha256.Sum256(raw)
	if hash != hex.EncodeToString(digest[:]) {
		t.Fatal("hash protocol changed")
	}
	for name, change := range map[string]func(*ErrorLog){
		"id":      func(v *ErrorLog) { v.LogID += "2" },
		"time":    func(v *ErrorLog) { v.OccurredAt = v.OccurredAt.Add(time.Microsecond) },
		"service": func(v *ErrorLog) { v.Service += "-new" },
		"type":    func(v *ErrorLog) { v.ErrorType += "-new" },
		"message": func(v *ErrorLog) { v.Message += " " },
	} {
		t.Run(name, func(t *testing.T) {
			v := item
			change(&v)
			got, err := ErrorLogContentHash(v)
			if err != nil || got == hash {
				t.Fatal("business field missing from hash")
			}
		})
	}
	equivalent := item
	equivalent.TenantID, equivalent.CreatedAt = "other", time.Now()
	equivalent.OccurredAt = item.OccurredAt.In(time.FixedZone("east", 8*3600))
	if got, err := ErrorLogContentHash(equivalent); err != nil || got != hash {
		t.Fatal("non-content metadata or timezone entered hash")
	}
	for name, change := range map[string]func(*ErrorLog){
		"tenant":         func(v *ErrorLog) { v.TenantID = "" },
		"id":             func(v *ErrorLog) { v.LogID = "../private" },
		"id length":      func(v *ErrorLog) { v.LogID = strings.Repeat("a", 65) },
		"service":        func(v *ErrorLog) { v.Service = "Auth-api" },
		"type":           func(v *ErrorLog) { v.ErrorType = "_timeout" },
		"blank":          func(v *ErrorLog) { v.Message = " \u3000 " },
		"utf8":           func(v *ErrorLog) { v.Message = string([]byte{255}) },
		"message length": func(v *ErrorLog) { v.Message = strings.Repeat("x", 257) },
		"precision":      func(v *ErrorLog) { v.OccurredAt = v.OccurredAt.Add(time.Nanosecond) },
		"UTC underflow":  func(v *ErrorLog) { v.OccurredAt = time.Date(1, 1, 1, 0, 0, 0, 0, time.FixedZone("east", 60)) },
		"UTC overflow":   func(v *ErrorLog) { v.OccurredAt = time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("west", -60)) },
	} {
		t.Run(name, func(t *testing.T) {
			v := item
			change(&v)
			if _, err := ErrorLogContentHash(v); !errors.Is(err, ErrInvalidInput) {
				t.Fatal("invalid log accepted")
			}
		})
	}
	item.LogID, item.Service, item.ErrorType, item.Message = strings.Repeat("a", 64), strings.Repeat("a", 64), strings.Repeat("a", 64), strings.Repeat("<", 256)
	if err := ValidateErrorLog(item); err != nil {
		t.Fatal("exact field limits rejected")
	}
	p := SearchErrorLogsParams{TenantID: "team", StartTime: item.OccurredAt, EndTime: item.OccurredAt.Add(31 * 24 * time.Hour), Limit: 20}
	if err := ValidateSearchErrorLogsParams(p); err != nil {
		t.Fatal("exact query limits rejected")
	}
	p.Keyword = strings.Repeat("x", 128)
	if err := ValidateSearchErrorLogsParams(p); err != nil {
		t.Fatal("exact keyword limit rejected")
	}
	p.Keyword += "x"
	if ValidateSearchErrorLogsParams(p) == nil {
		t.Fatal("oversized keyword accepted")
	}
	for _, keyword := range []string{"x\x00y", "x\ny", "x\ry", "x\ty", "x\x1by", "x\x7fy", "x\u0085y"} {
		p.Keyword = keyword
		// 未装配 Store 可证明非法入参在触碰数据库前被拒绝。
		if _, err := (&Store{}).SearchErrorLogs(t.Context(), p); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("control keyword reached database")
		}
		item.Message = keyword
		if ValidateErrorLog(item) == nil {
			t.Fatal("control message accepted")
		}
	}
	for _, keyword := range []string{" a ", "中文", "%_\\'"} {
		p.Keyword = keyword
		if ValidateSearchErrorLogsParams(p) != nil {
			t.Fatal("literal keyword rejected")
		}
	}
	p.Keyword = ""
	for _, delta := range []time.Duration{0, -time.Hour, 31*24*time.Hour + time.Microsecond} {
		p.EndTime = p.StartTime.Add(delta)
		if !errors.Is(ValidateSearchErrorLogsParams(p), ErrInvalidErrorLogQuery) {
			t.Fatal("invalid range accepted")
		}
	}
}

func TestErrorLogErrorChainsAndCommit(t *testing.T) {
	cause := errors.New("private-diagnostic")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Time{})
	defer stop()
	for _, ctx := range []context.Context{t.Context(), canceled, expired} {
		err := errorLogQueryError(ctx, cause)
		if !errors.Is(err, cause) || (ctx.Err() != nil && !errors.Is(err, ctx.Err())) {
			t.Fatal("cause or context lost")
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
			t.Fatal("diagnostic exposed")
		}
	}
	for _, tc := range []struct {
		cause   error
		unknown bool
	}{
		{nil, false}, {pgx.ErrTxCommitRollback, false},
		{&pgconn.PgError{Severity: "ERROR", Code: "23503", Detail: "private-detail"}, false},
		{&pgconn.PgError{Severity: "ERROR", Code: "40003"}, true},
		{&pgconn.PgError{Severity: "ERROR", Code: "08006"}, true},
		{context.DeadlineExceeded, true}, {cause, true},
	} {
		tx := &issueCommitTx{err: tc.cause}
		err := commitErrorLogSeed(t.Context(), tx)
		if tx.calls != 1 || errors.Is(err, ErrErrorLogSeedCommitUnknown) != tc.unknown || !errors.Is(err, tc.cause) {
			t.Fatal("commit classification wrong")
		}
		if err != nil && strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
			t.Fatal("commit diagnostic exposed")
		}
	}
	tx := &issueCommitTx{}
	if err := commitErrorLogSeed(canceled, tx); !errors.Is(err, context.Canceled) || tx.calls != 0 || errors.Is(err, ErrErrorLogSeedCommitUnknown) {
		t.Fatal("canceled commit sent")
	}
}

// 嵌入未实现的方法保持不可意外调用；只替换本流程真正用到的 Query/Rows。
type errorLogRows struct {
	pgx.Rows
	scanErr, rowsErr error
	next, closed     bool
}

func (r *errorLogRows) Next() bool {
	if r.scanErr != nil && !r.next {
		r.next = true
		return true
	}
	return false
}
func (r *errorLogRows) Scan(...any) error { return r.scanErr }
func (r *errorLogRows) Err() error        { return r.rowsErr }
func (r *errorLogRows) Close()            { r.closed = true }

type errorLogReadTx struct {
	pgx.Tx
	rows *errorLogRows
	err  error
}

type errorLogRollbackTx struct {
	pgx.Tx
	err          error
	calls        int
	validContext bool
}

func (tx *errorLogRollbackTx) Rollback(ctx context.Context) error {
	tx.calls++
	deadline, ok := ctx.Deadline()
	tx.validContext = ctx.Err() == nil && ok && time.Until(deadline) > 0 && time.Until(deadline) <= 5*time.Second
	return tx.err
}

func TestErrorLogRollbackRetainsFailure(t *testing.T) {
	cause := errors.New("private-rollback-diagnostic")
	for _, failure := range []error{nil, pgx.ErrTxClosed, cause} {
		tx := &errorLogRollbackTx{err: failure}
		err := rollbackErrorLogSeed(tx)
		if tx.calls != 1 || !tx.validContext {
			t.Fatal("rollback did not use independent bounded context")
		}
		if failure == cause {
			if !errors.Is(err, cause) || strings.Contains(err.Error(), "private-") {
				t.Fatal("rollback error lost or exposed")
			}
			combined := errors.Join(ErrErrorLogSeedConflict, err)
			if !errors.Is(combined, ErrErrorLogSeedConflict) || !errors.Is(combined, cause) {
				t.Fatal("cleanup replaced primary error")
			}
		} else if err != nil {
			t.Fatal("successful/closed transaction cleanup failed")
		}
	}
}

func (tx *errorLogReadTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return tx.rows, tx.err
}

func TestErrorLogSeedReadFailures(t *testing.T) {
	cause := errors.New("private-query-diagnostic")
	for _, mode := range []string{"query", "scan", "rows"} {
		rows := &errorLogRows{}
		tx := &errorLogReadTx{rows: rows}
		switch mode {
		case "query":
			tx.err = cause
		case "scan":
			rows.scanErr = cause
		case "rows":
			rows.rowsErr = cause
		}
		result, err := readErrorLogSeedState(t.Context(), tx, "issue-team", []ErrorLog{errorLogFixture()})
		if result != nil || !errors.Is(err, cause) || strings.Contains(err.Error(), "private-") {
			t.Fatal("query failure lost or exposed")
		}
		if rows.closed != (mode != "query") {
			t.Fatal("rows not closed")
		}
	}
}
