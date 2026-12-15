package issue

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
)

type issueStoreFunc func(context.Context, string, string) (store.Issue, error)

func (f issueStoreFunc) GetIssue(ctx context.Context, tenant, id string) (store.Issue, error) {
	return f(ctx, tenant, id)
}

type issueAccessFunc func(string, string, string) bool

func (f issueAccessFunc) IsApproved(tenant, id, hash string) bool { return f(tenant, id, hash) }

func TestReaderRejectsCreatedBeforeApproval(t *testing.T) {
	calls := 0
	reader, err := NewReader(issueStoreFunc(func(context.Context, string, string) (store.Issue, error) {
		return store.Issue{}, store.ErrIssueNotSeed
	}), issueAccessFunc(func(string, string, string) bool {
		calls++
		return true
	}), time.Second)
	if err != nil {
		t.Fatal("reader setup failed")
	}
	got, err := reader.LookupApprovedIssue(t.Context(), "team", "NEW-"+strings.Repeat("a", 32))
	if !errors.Is(err, ErrModelAccessNotApproved) || calls != 0 || got != (ApprovedIssue{}) {
		t.Fatal("created issue must be denied before checking the allowlist")
	}
}

func TestReaderApprovalAndFailures(t *testing.T) {
	item := DemoIssues("team")[0]
	hash, err := store.IssueContentHash(item)
	if err != nil {
		t.Fatal(err)
	}
	dbFailure := errors.New("private-database-diagnostic")
	for _, tc := range []struct {
		name          string
		item          store.Issue
		dbErr         error
		access        ModelAccess
		want          error
		found         bool
		approvalCalls int
	}{
		{name: "approved", item: item, found: true, approvalCalls: 1},
		{name: "not found", dbErr: store.ErrIssueNotFound},
		{name: "database fault", dbErr: dbFailure, want: dbFailure},
		{name: "invalid stored data", item: store.Issue{}, want: store.ErrInvalidIssueData},
		{name: "no approval", item: item, access: issueAccessFunc(func(string, string, string) bool { return false }), want: ErrModelAccessNotApproved},
		{name: "changed content", item: func() store.Issue { v := item; v.Description += "changed"; return v }(), want: ErrModelAccessNotApproved, approvalCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries, approvals := 0, 0
			access := tc.access
			if access == nil {
				access = issueAccessFunc(func(tenant, id, digest string) bool {
					approvals++
					return tenant == "team" && id == item.IssueID && digest == hash
				})
			}
			reader, err := NewReader(issueStoreFunc(func(ctx context.Context, tenant, id string) (store.Issue, error) {
				queries++
				if tenant != "team" || id != item.IssueID {
					t.Fatal("query identity was changed")
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("query has no budget")
				}
				return tc.item, tc.dbErr
			}), access, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			got, err := reader.LookupApprovedIssue(t.Context(), "team", item.IssueID)
			if !errors.Is(err, tc.want) || got.Found != tc.found || queries != 1 || approvals != tc.approvalCalls {
				t.Fatalf("found=%t queries=%d approvals=%d err=%v", got.Found, queries, approvals, err)
			}
			if tc.found {
				if got.Issue != item || got.ContentHash != hash {
					t.Fatal("approved record changed")
				}
			} else if got != (ApprovedIssue{}) {
				t.Fatal("failure or missing result leaked a record")
			}
			if err != nil && strings.Contains(fmt.Sprintf("%v %+v", err, err), dbFailure.Error()) {
				t.Fatal("error exposed database diagnostics")
			}
		})
	}
	reader, _ := NewReader(issueStoreFunc(func(context.Context, string, string) (store.Issue, error) { return item, nil }), nil, time.Second)
	if got, err := reader.LookupApprovedIssue(t.Context(), "team", item.IssueID); !errors.Is(err, ErrModelAccessNotApproved) || got != (ApprovedIssue{}) {
		t.Fatal("nil approval must deny existing content")
	}
}

func TestReaderBudgetCoversQueryAndApproval(t *testing.T) {
	// 通过等待真实子 Context 的 Done 确定预算已耗尽，不靠 Sleep 猜测调度时机。
	for _, phase := range []string{"found", "not found", "query error", "approved", "denied"} {
		t.Run(phase, func(t *testing.T) {
			var queryCtx context.Context
			approvalCalls := 0
			item := DemoIssues("team")[0]
			dbFailure := errors.New("private-query-error")
			reader, err := NewReader(issueStoreFunc(func(ctx context.Context, _, _ string) (store.Issue, error) {
				queryCtx = ctx
				if phase != "approved" && phase != "denied" {
					<-ctx.Done()
				}
				switch phase {
				case "not found":
					return store.Issue{}, store.ErrIssueNotFound
				case "query error":
					return store.Issue{}, dbFailure
				default:
					return item, nil
				}
			}), issueAccessFunc(func(string, string, string) bool {
				approvalCalls++
				<-queryCtx.Done()
				return phase != "denied"
			}), 100*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			got, err := reader.LookupApprovedIssue(t.Context(), "team", "ISSUE-001")
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrModelAccessNotApproved) || got != (ApprovedIssue{}) {
				t.Fatalf("expired %s returned result or wrong error: %v", phase, err)
			}
			if phase == "query error" && !errors.Is(err, dbFailure) {
				t.Fatal("query cause lost")
			}
			wantCalls := 0
			if phase == "approved" || phase == "denied" {
				wantCalls = 1
			}
			if approvalCalls != wantCalls {
				t.Fatal("deadline test did not reach its intended phase")
			}
		})
	}
}

func TestReaderParentCancellationAndConstruction(t *testing.T) {
	source := issueStoreFunc(func(ctx context.Context, _, _ string) (store.Issue, error) {
		<-ctx.Done()
		return DemoIssues("team")[0], nil
	})
	for _, timeout := range []time.Duration{0, -time.Second} {
		if _, err := NewReader(source, nil, timeout); !errors.Is(err, ErrReaderConfig) {
			t.Fatal("invalid timeout accepted")
		}
	}
	if _, err := NewReader(nil, nil, time.Second); !errors.Is(err, ErrReaderConfig) {
		t.Fatal("missing store accepted")
	}
	reader, _ := NewReader(source, nil, time.Hour)
	if _, err := reader.LookupApprovedIssue(nil, "team", "ISSUE-001"); err == nil {
		t.Fatal("nil context accepted")
	}
	var absent *Reader
	if _, err := absent.LookupApprovedIssue(t.Context(), "team", "ISSUE-001"); !errors.Is(err, ErrReaderConfig) {
		t.Fatal("nil reader accepted")
	}
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		want := context.DeadlineExceeded
		if canceled {
			cancel()
			want = context.Canceled
		}
		got, err := reader.LookupApprovedIssue(ctx, "team", "ISSUE-001")
		cancel()
		if !errors.Is(err, want) || got != (ApprovedIssue{}) {
			t.Fatalf("parent context lost: %v", err)
		}
	}
}

func TestDemoIssuesAreFixedCopies(t *testing.T) {
	items := DemoIssues("team")
	if DemoDatasetVersion != "issue-demo-v1" || len(items) != 50 {
		t.Fatal("dataset contract changed")
	}
	kinds, statuses, assignees := map[store.IssueKind]bool{}, map[store.IssueStatus]bool{}, map[string]bool{}
	for i, item := range items {
		if err := store.ValidateIssue(item); err != nil {
			t.Fatal(err)
		}
		if item.TenantID != "team" || item.IssueID != fmt.Sprintf("ISSUE-%03d", i+1) {
			t.Fatal("wrong tenant or numbering")
		}
		kinds[item.Kind], statuses[item.Status], assignees[item.Assignee] = true, true, true
	}
	if len(kinds) != 2 || len(statuses) != 4 || !assignees[""] || len(assignees) < 2 {
		t.Fatal("dataset coverage incomplete")
	}
	if !reflect.DeepEqual(items, DemoIssues("team")) {
		t.Fatal("dataset is not deterministic")
	}
	items[0].Title = "mutated"
	if DemoIssues("team")[0].Title == "mutated" {
		t.Fatal("dataset shares mutable slice")
	}
}
