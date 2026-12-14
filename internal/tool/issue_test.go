package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/store"
)

type toolIssueStore struct {
	item   store.Issue
	err    error
	calls  int
	tenant string
}

func (s *toolIssueStore) GetIssue(_ context.Context, tenant, _ string) (store.Issue, error) {
	s.calls++
	s.tenant = tenant
	return s.item, s.err
}

type toolIssueApproval bool

func (a toolIssueApproval) IsApproved(string, string, string) bool { return bool(a) }

func TestValidateIssueToolOutput(t *testing.T) {
	const missing = `{"schema_version":1,"data_source":"seed","found":false,"issue":null}`
	item := issue.DemoIssues("local")[0]
	item.Assignee = ""
	raw, err := issueExecutor(t, &toolIssueStore{item: item}, true, nil).getIssue(t.Context(), []byte(`{"issue_id":"ISSUE-001"}`), "local")
	if err != nil {
		t.Fatal(err)
	}
	hit := string(raw)
	for _, valid := range []string{missing, hit, missing + strings.Repeat(" ", maxIssueToolOutputBytes-len(missing))} {
		if _, err := ValidateIssueToolOutput([]byte(valid), "local", item.IssueID); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{
		strings.Replace(missing, `"found":false,`, "", 1),
		strings.Replace(missing, `false`, `null`, 1),
		strings.Replace(missing, `false`, `false,"found":false`, 1),
		strings.Replace(missing, `"issue":null`, `"other":null`, 1),
		missing + strings.Repeat(" ", maxIssueToolOutputBytes-len(missing)+1),
		strings.Replace(hit, `"assignee":"",`, "", 1),
		strings.Replace(hit, `"assignee":""`, `"assignee":null`, 1),
		strings.Replace(hit, `"assignee"`, `"Assignee"`, 1),
		strings.Replace(hit, `"content_hash":"`, `"content_hash":"x`, 1),
	} {
		if _, err := ValidateIssueToolOutput([]byte(bad), "local", item.IssueID); !errors.Is(err, ErrInvalidIssueOutput) {
			t.Fatal("接受了非法业务结果")
		}
	}
	if _, err := ValidateIssueToolOutput(raw, "local", "ISSUE-002"); !errors.Is(err, ErrInvalidIssueOutput) {
		t.Fatal("返回了其他编号")
	}
}

func issueExecutor(t *testing.T, db *toolIssueStore, approved bool, identity IdentityRechecker) *Executor {
	t.Helper()
	reader, err := issue.NewReader(db, toolIssueApproval(approved), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return NewExecutor(nil, identity, reader, nil, nil)
}

func TestIssueToolArgumentsAndAuthorization(t *testing.T) {
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"issue_id":null}`, `{"issue_id":1}`,
		`{"Issue_ID":"ISSUE-001"}`, `{"issue_id":"ISSUE-001","issue_id":"ISSUE-002"}`,
		`{"issue_id":"ISSUE-001","tenant_id":"other"}`, `{"issue_id":"ISSUE-001","private-secret":true}`,
		`{"issue_id":"ISSUE-001"}{}`, `{"issue_id":"中文"}`, `{"issue_id":" ISSUE-001"}`,
		`{"issue_id":"../../secret"}`, `{"issue_id":"` + strings.Repeat("x", 65) + `"}`,
		string([]byte{'{', 255, '}'}), strings.Repeat(" ", 8193),
	} {
		db := &toolIssueStore{}
		result, err := issueExecutor(t, db, true, testRechecker{}).Invoke(authedContext(), NameGetIssue, json.RawMessage(raw))
		if !errors.Is(err, ErrInvalidArguments) || db.calls != 0 || result.Output != nil {
			t.Fatalf("invalid arguments executed: %v", err)
		}
		if strings.Contains(err.Error(), "private-secret") {
			t.Fatal("unknown field leaked")
		}
	}
	for _, tc := range []struct {
		name     string
		identity IdentityRechecker
		want     error
	}{
		{"viewer", viewerRechecker{}, auth.ErrPermissionDenied},
		{"removed", deniedRechecker{}, auth.ErrTenantAccessDenied},
		{"missing", nil, auth.ErrUnauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &toolIssueStore{}
			_, err := issueExecutor(t, db, true, tc.identity).Invoke(authedContext(), NameGetIssue, json.RawMessage(`{"issue_id":"ISSUE-001"}`))
			if !errors.Is(err, tc.want) || db.calls != 0 {
				t.Fatal("permission failure queried Issue")
			}
		})
	}
	without := NewExecutor(nil, testRechecker{}, nil, nil, nil)
	for _, definition := range without.Definitions() {
		if definition.Name == NameGetIssue {
			t.Fatal("missing dependency published")
		}
	}
	if _, err := without.Invoke(authedContext(), NameGetIssue, json.RawMessage(`{"issue_id":"ISSUE-001"}`)); !errors.Is(err, ErrUnknownTool) {
		t.Fatal("missing dependency callable")
	}
}

func TestIssueToolResultAndFailureClassification(t *testing.T) {
	item := issue.DemoIssues("local")[0]
	for _, tc := range []struct {
		name     string
		dbErr    error
		approved bool
		want     error
		found    bool
	}{
		{"success", nil, true, nil, true},
		{"missing", store.ErrIssueNotFound, false, nil, false},
		{"denied", nil, false, issue.ErrModelAccessNotApproved, false},
		{"fault", errors.New("private-database-secret"), true, ErrIssueLookupFailed, false},
		{"timeout", context.DeadlineExceeded, true, ErrIssueLookupFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &toolIssueStore{item: item, err: tc.dbErr}
			executor := issueExecutor(t, db, tc.approved, testRechecker{})
			defs := executor.Definitions()
			if len(defs) != 2 || defs[1].Name != NameGetIssue {
				t.Fatal("tool catalog incomplete")
			}
			defs[1].Name = "mutated"
			if executor.Definitions()[1].Name != NameGetIssue {
				t.Fatal("catalog shares mutable storage")
			}
			result, err := executor.Invoke(authedContext(), NameGetIssue, json.RawMessage(`{"issue_id":"ISSUE-001"}`))
			if !errors.Is(err, tc.want) || db.calls != 1 || db.tenant != "local" {
				t.Fatalf("wrong query/error: %v tenant=%s", err, db.tenant)
			}
			if err != nil {
				if result.Output != nil || result.ToolName != "" || strings.Contains(err.Error(), "private-") {
					t.Fatal("failed output leaked")
				}
				if tc.dbErr != nil && !errors.Is(err, tc.dbErr) {
					t.Fatal("cause lost")
				}
				return
			}
			var output issueToolOutput
			if err := json.Unmarshal(result.Output, &output); err != nil {
				t.Fatal(err)
			}
			if result.ToolName != NameGetIssue || output.SchemaVersion != 1 || output.DataSource != "seed" || output.Found != tc.found {
				t.Fatal("wrong result schema")
			}
			if !tc.found && string(result.Output) != `{"schema_version":1,"data_source":"seed","found":false,"issue":null}` {
				t.Fatal("missing shape changed")
			}
			if tc.found {
				if output.Issue == nil || output.Issue.Description != item.Description || len(output.Issue.ContentHash) != 64 {
					t.Fatal("incomplete output")
				}
				var wire map[string]json.RawMessage
				if err := json.Unmarshal(result.Output, &wire); err != nil {
					t.Fatal(err)
				}
				var fields map[string]any
				if err := json.Unmarshal(wire["issue"], &fields); err != nil || len(fields) != 7 {
					t.Fatal("unexpected issue fields")
				}
			}
		})
	}
	// 按最坏 JSON 转义膨胀构造合法上限输入，仍必须完整输出，不应截断。
	item.Title, item.Description, item.Assignee = strings.Repeat("<", 200), strings.Repeat("<", 4096), strings.Repeat("<", 64)
	result, err := issueExecutor(t, &toolIssueStore{item: item}, true, testRechecker{}).Invoke(authedContext(), NameGetIssue, json.RawMessage(`{"issue_id":"ISSUE-001"}`))
	if err != nil || len(result.Output) > maxIssueToolOutputBytes {
		t.Fatal("legal maximum output rejected or unbounded")
	}
	var output issueToolOutput
	if err := json.Unmarshal(result.Output, &output); err != nil || output.Issue == nil || output.Issue.Description != item.Description {
		t.Fatal("output was truncated")
	}
}
