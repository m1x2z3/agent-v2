package errorlog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-v2/internal/store"
)

type logSource func(context.Context, store.SearchErrorLogsParams) ([]store.ErrorLog, error)

func (f logSource) SearchErrorLogs(ctx context.Context, p store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
	return f(ctx, p)
}

type logApproval func(string, string, string) bool

func (f logApproval) IsApproved(tenant, id, hash string) bool { return f(tenant, id, hash) }

type diagnosticError struct{}

func (*diagnosticError) Error() string { return "private-diagnostic" }

func TestReaderBudgetAndErrors(t *testing.T) {
	for _, mode := range []string{"approved", "denied", "empty", "invalid-row", "late-success", "late-empty", "query-error", "query-timeout", "parent-query-canceled", "parent-query-deadline", "approval-timeout-denied", "approval-timeout-approved", "parent-approval-canceled", "parent-approval-deadline"} {
		t.Run(mode, func(t *testing.T) {
			// 虚拟时钟只在所有 goroutine 阻塞后推进；不用 Sleep 猜测批准是否超时。
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if strings.HasSuffix(mode, "deadline") {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, time.Millisecond)
					defer stop()
				}
				log := DemoLogs("team")[0]
				cause := &diagnosticError{}
				var queryCtx context.Context
				accessCalls := 0
				source := logSource(func(opCtx context.Context, p store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
					queryCtx = opCtx
					if p.TenantID != "team" {
						t.Fatal("trusted tenant not injected")
					}
					switch mode {
					case "empty":
						return nil, nil
					case "invalid-row":
						log.Message = ""
					case "late-success":
						<-opCtx.Done()
					case "late-empty":
						<-opCtx.Done()
						return nil, nil
					case "query-error":
						return nil, cause
					case "query-timeout", "parent-query-deadline":
						<-opCtx.Done()
						return nil, cause
					case "parent-query-canceled":
						cancel()
						return nil, cause
					}
					return []store.ErrorLog{log}, nil
				})
				access := logApproval(func(tenant, id, hash string) bool {
					accessCalls++
					if tenant != "team" || id != log.LogID || len(hash) != 64 {
						t.Fatal("approval identity incorrect")
					}
					switch mode {
					case "approval-timeout-denied", "approval-timeout-approved", "parent-approval-deadline":
						<-queryCtx.Done()
					case "parent-approval-canceled":
						cancel()
					}
					return mode == "approved" || mode == "approval-timeout-approved"
				})
				reader, err := NewReader(source, access, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				entries, err := reader.Search(ctx, "team", store.SearchErrorLogsParams{TenantID: "untrusted", StartTime: DemoStartTime(), EndTime: DemoEndTime(), Limit: 1})
				switch mode {
				case "approved":
					if err != nil || len(entries) != 1 || accessCalls != 1 {
						t.Fatal("approved flow failed")
					}
					return
				case "empty":
					if err != nil || entries == nil || len(entries) != 0 || accessCalls != 0 {
						t.Fatal("empty flow failed")
					}
					return
				case "denied":
					if !errors.Is(err, ErrModelAccessNotApproved) {
						t.Fatal("denial lost")
					}
				case "invalid-row":
					if !errors.Is(err, store.ErrInvalidErrorLogData) || errors.Is(err, store.ErrInvalidInput) || accessCalls != 0 {
						t.Fatal("invalid row misclassified")
					}
				case "query-error":
					if errors.Is(err, ErrSearchTimeout) {
						t.Fatal("ordinary error became timeout")
					}
				default:
					if strings.HasPrefix(mode, "parent-") {
						if !errors.Is(err, ctx.Err()) || errors.Is(err, ErrSearchTimeout) {
							t.Fatal("parent priority lost")
						}
					} else if !errors.Is(err, ErrSearchTimeout) || !errors.Is(err, context.DeadlineExceeded) {
						t.Fatal("local timeout lost")
					}
					if errors.Is(err, ErrModelAccessNotApproved) {
						t.Fatal("timeout became denial")
					}
				}
				if err == nil || entries != nil {
					t.Fatal("failure returned partial success")
				}
				switch mode {
				case "query-error", "query-timeout", "parent-query-canceled", "parent-query-deadline":
					var original *diagnosticError
					if !errors.Is(err, cause) || !errors.As(err, &original) || original != cause {
						t.Fatal("cause lost")
					}
				}
				if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
					t.Fatal("diagnostic exposed")
				}
			})
		})
	}
}

func TestReaderApprovalIsolationAndConcurrency(t *testing.T) {
	logs := DemoLogs("team")[:2]
	hash, err := store.ErrorLogContentHash(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	approval := logApproval(func(tenant, id, digest string) bool { return tenant == "team" && id == logs[0].LogID && digest == hash })
	source := logSource(func(_ context.Context, p store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
		result := append([]store.ErrorLog(nil), logs[:p.Limit]...)
		for i := range result {
			result[i].TenantID = p.TenantID
		}
		if p.Keyword == "changed" {
			result[0].Message += " changed"
		}
		if p.Keyword == "time" {
			result[0].OccurredAt = result[0].OccurredAt.Add(time.Microsecond)
		}
		return result, nil
	})
	reader, err := NewReader(source, approval, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	p := store.SearchErrorLogsParams{StartTime: DemoStartTime(), EndTime: DemoEndTime(), Limit: 1}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tenant := "team"
			query := p
			switch i % 5 {
			case 1:
				tenant = "other"
			case 2:
				query.Limit = 2
			case 3:
				query.Keyword = "changed"
			case 4:
				query.Keyword = "time"
			}
			got, err := reader.Search(t.Context(), tenant, query)
			if i%5 == 0 {
				if err != nil || len(got) != 1 {
					t.Error("approved query failed")
				}
			} else if !errors.Is(err, ErrModelAccessNotApproved) || got != nil {
				t.Error("approval crossed content/team boundary")
			}
		}(i)
	}
	wg.Wait()
	if _, err := NewReader(nil, nil, time.Second); !errors.Is(err, ErrInvalidReaderConfig) {
		t.Fatal("nil store accepted")
	}
	if _, err := NewReader(source, nil, 0); !errors.Is(err, ErrInvalidReaderConfig) {
		t.Fatal("zero timeout accepted")
	}
	reader, err = NewReader(source, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reader.Search(t.Context(), "team", p); !errors.Is(err, ErrModelAccessNotApproved) || got != nil {
		t.Fatal("nil policy approved content")
	}
	if _, err := reader.Search(nil, "team", p); !errors.Is(err, ErrInvalidReaderConfig) {
		t.Fatal("nil context accepted")
	}
}

func TestDemoLogsDeterministic(t *testing.T) {
	a, b := DemoLogs("team"), DemoLogs("team")
	if len(a) != 500 || !reflect.DeepEqual(a, b) || DemoDatasetVersion != "error-log-demo-v1" {
		t.Fatal("dataset drift")
	}
	services, kinds := map[string]bool{}, map[string]bool{}
	for i, v := range a {
		if v.LogID != fmt.Sprintf("LOG-%04d", i+1) || !v.OccurredAt.Equal(DemoStartTime().Add(time.Duration(i/2)*30*time.Minute)) || !v.CreatedAt.IsZero() || store.ValidateErrorLog(v) != nil {
			t.Fatal("invalid fixed row")
		}
		services[v.Service], kinds[v.ErrorType] = true, true
		if i%2 == 1 {
			left, right := a[i-1], v
			left.LogID = right.LogID
			if left != right {
				t.Fatal("duplicate event disappeared")
			}
		}
	}
	if len(services) != 4 || len(kinds) != 5 || !a[499].OccurredAt.Add(30*time.Minute).Equal(DemoEndTime()) {
		t.Fatal("dataset coverage changed")
	}
	a[0].Message = "mutated"
	if DemoLogs("team")[0] != b[0] {
		t.Fatal("dataset shares mutable storage")
	}
}
