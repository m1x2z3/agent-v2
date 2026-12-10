package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/store"
)

const logArguments = `{"start_time":"2026-12-01T00:00:00Z","end_time":"2026-12-07T00:00:00Z"}`

type toolLogStore struct {
	logs   []store.ErrorLog
	err    error
	calls  int
	params store.SearchErrorLogsParams
}

func (s *toolLogStore) SearchErrorLogs(_ context.Context, p store.SearchErrorLogsParams) ([]store.ErrorLog, error) {
	s.calls++
	s.params = p
	return s.logs, s.err
}

type toolLogApproval bool

func (a toolLogApproval) IsApproved(string, string, string) bool { return bool(a) }

type logRechecker struct{ role store.MembershipRole }

func (r logRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return auth.CurrentIdentity{UserID: "user-1", Membership: store.Membership{TenantID: "local", Role: r.role}}, nil
}
func logExecutor(t *testing.T, source *toolLogStore, approved bool, rechecker IdentityRechecker) *Executor {
	t.Helper()
	reader, err := errorlog.NewReader(source, toolLogApproval(approved), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return NewExecutor(nil, rechecker, nil, nil, reader)
}

func TestErrorLogToolStrictArguments(t *testing.T) {
	invalid := []string{`{}`, `null`, `[]`, logArguments + `{}`, string([]byte{'{', 255, '}'}), strings.Repeat(" ", 8193)}
	for _, field := range []string{
		`"tenant_id":"other"`, `"user_id":"other"`, `"path":"private-path"`, `"approved":true`,
		`"start_time":"2026-12-01T00:00:00Z"`, `"Start_Time":"2026-12-01T00:00:00Z"`,
		`"limit":null`, `"limit":0`, `"limit":21`, `"limit":1.5`, `"limit":"1"`,
		`"service":null`, `"service":""`, `"service":" "`, `"service":"Auth-api"`,
		`"error_type":null`, `"error_type":"../bad"`, `"keyword":null`, `"keyword":""`, `"keyword":"   "`,
		`"keyword":"x\u0000y"`, `"keyword":"x\ny"`, `"keyword":"x\ry"`, `"keyword":"x\ty"`,
		`"keyword":"x\u001by"`, `"keyword":"x\u007fy"`, `"keyword":"x\u0085y"`,
		`"keyword":"` + strings.Repeat("x", 129) + `"`,
	} {
		invalid = append(invalid, strings.TrimSuffix(logArguments, "}")+","+field+"}")
	}
	for _, value := range []string{"2026-12-01T0:00:00Z", "2026-12-01T00:00:00,123456Z", "2026-12-01T00:00:00+24:00", "2026-12-01T00:00:00.1234560Z", "2026-12-07T00:00:00Z", "2027-12-01T00:00:00Z"} {
		invalid = append(invalid, strings.Replace(logArguments, "2026-12-01T00:00:00Z", value, 1))
	}
	for i, raw := range invalid {
		source := &toolLogStore{}
		result, err := logExecutor(t, source, true, logRechecker{store.RoleMaintainer}).Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(raw))
		if !errors.Is(err, ErrInvalidArguments) || source.calls != 0 || result.Output != nil {
			t.Fatalf("invalid case %d reached query: %v", i, err)
		}
		if strings.Contains(err.Error(), "private-") {
			t.Fatal("input exposed")
		}
	}
	for _, size := range []int{len(logArguments), 8192} {
		source := &toolLogStore{}
		raw := logArguments + strings.Repeat(" ", size-len(logArguments))
		if _, err := logExecutor(t, source, false, logRechecker{store.RoleMaintainer}).Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(raw)); err != nil || source.calls != 1 || source.params.Limit != 10 {
			t.Fatal("valid input size/default rejected")
		}
	}
	for _, limit := range []int{1, 20} {
		source := &toolLogStore{}
		raw := strings.TrimSuffix(logArguments, "}") + fmt.Sprintf(`,"limit":%d,"keyword":" %%_\\' 中文 ","service":"auth-api","error_type":"timeout"}`, limit)
		if _, err := logExecutor(t, source, false, logRechecker{store.RoleMaintainer}).Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(raw)); err != nil || source.params.Keyword != " %_\\' 中文 " || source.params.Limit != limit {
			t.Fatal("literal filters rewritten")
		}
	}
}

func TestErrorLogToolAuthorizationAndResults(t *testing.T) {
	for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
		source := &toolLogStore{}
		_, err := logExecutor(t, source, false, logRechecker{role}).Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(logArguments))
		allowed := role == store.RoleMaintainer || role == store.RoleAdmin
		if allowed && (err != nil || source.calls != 1) || !allowed && (!errors.Is(err, auth.ErrPermissionDenied) || source.calls != 0) {
			t.Fatalf("role boundary: %s", role)
		}
	}
	for _, identity := range []IdentityRechecker{nil, deniedRechecker{}} {
		source := &toolLogStore{}
		if _, err := logExecutor(t, source, true, identity).Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(logArguments)); err == nil || source.calls != 0 {
			t.Fatal("invalid identity queried")
		}
	}
	without := NewExecutor(nil, logRechecker{store.RoleAdmin}, nil, nil, nil)
	for _, d := range without.Definitions() {
		if d.Name == NameSearchErrorLogs {
			t.Fatal("nil reader published")
		}
	}
	if _, err := without.Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(logArguments)); !errors.Is(err, ErrUnknownTool) {
		t.Fatal("nil reader callable")
	}
	for _, tc := range []struct {
		name     string
		logs     []store.ErrorLog
		cause    error
		approved bool
		want     error
	}{
		{"empty", nil, nil, false, nil},
		{"success", errorlog.DemoLogs("local")[:1], nil, true, nil},
		{"denied", errorlog.DemoLogs("local")[:1], nil, false, errorlog.ErrModelAccessNotApproved},
		{"database", nil, errors.New("private-diagnostic"), true, ErrErrorLogSearchFailed},
		{"timeout", nil, errorlog.ErrSearchTimeout, true, errorlog.ErrSearchTimeout},
		{"invalid row", nil, store.ErrInvalidErrorLogData, true, ErrErrorLogSearchFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &toolLogStore{logs: tc.logs, err: tc.cause}
			executor := logExecutor(t, source, tc.approved, logRechecker{store.RoleAdmin})
			defs := executor.Definitions()
			if len(defs) != 2 || defs[1].Name != NameSearchErrorLogs {
				t.Fatal("catalog incomplete")
			}
			defs[1].Name = "changed"
			if executor.Definitions()[1].Name != NameSearchErrorLogs {
				t.Fatal("catalog mutated")
			}
			result, err := executor.Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(logArguments))
			if !errors.Is(err, tc.want) || source.calls != 1 || source.params.TenantID != "local" {
				t.Fatal("wrong query or classification")
			}
			if err != nil {
				if result.Output != nil || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-") {
					t.Fatal("failed data exposed")
				}
				if tc.cause != nil && !errors.Is(err, tc.cause) {
					t.Fatal("cause lost")
				}
				return
			}
			var output errorLogToolOutput
			if json.Unmarshal(result.Output, &output) != nil || output.SchemaVersion != 1 || output.DataSource != "seed" || len(output.Logs) != len(tc.logs) {
				t.Fatal("wrong output")
			}
			if len(tc.logs) == 0 && string(result.Output) != `{"schema_version":1,"data_source":"seed","logs":[]}` {
				t.Fatal("empty shape changed")
			}
			if len(tc.logs) > 0 {
				var wire map[string]json.RawMessage
				var rows []map[string]json.RawMessage
				if json.Unmarshal(result.Output, &wire) != nil || len(wire) != 3 || json.Unmarshal(wire["logs"], &rows) != nil || len(rows[0]) != 6 {
					t.Fatal("extra/missing fields")
				}
			}
		})
	}
	rows := errorlog.DemoLogs("local")[:20]
	for i := range rows {
		rows[i].Message = strings.Repeat("<", 256)
	}
	result, err := logExecutor(t, &toolLogStore{logs: rows}, true, logRechecker{store.RoleAdmin}).Invoke(authedContext(), NameSearchErrorLogs, json.RawMessage(strings.TrimSuffix(logArguments, "}")+`,"limit":20}`))
	var output errorLogToolOutput
	if err != nil || len(result.Output) > 64<<10 || json.Unmarshal(result.Output, &output) != nil || len(output.Logs) != 20 {
		t.Fatal("worst escaped output rejected")
	}
	for _, row := range output.Logs {
		if row.Message != rows[0].Message {
			t.Fatal("message truncated")
		}
	}
}
