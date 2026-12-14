package tool

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/store"
)

func TestValidateMCPToolOutputs(t *testing.T) {
	version := strings.Repeat("a", 64)
	documents := json.RawMessage(`{"documents":[{"document_id":"doc-1","version_id":"` + version + `","sequence":1,"heading_path":[],"start_byte":0,"end_byte":5,"start_line":1,"end_line":1,"content":"hello","distance":0}],"truncated":false}`)
	if out, err := ValidateSearchProjectDocsToolOutput(documents); err != nil || !strings.Contains(string(out), "hello") {
		t.Fatalf("document output = %s, %v", out, err)
	}
	badDocs := []json.RawMessage{
		json.RawMessage(`{}`),
		json.RawMessage(`{"documents":null,"truncated":false}`),
		json.RawMessage(`{"documents":[],"truncated":true}`),
		json.RawMessage(`{"documents":[],"truncated":false,"extra":1}`),
		json.RawMessage(`{"documents":[{"document_id":"doc-1","version_id":"short","sequence":1,"heading_path":[],"start_byte":0,"end_byte":10,"start_line":1,"end_line":1,"content":"hello","distance":0}],"truncated":false}`),
	}
	for _, raw := range badDocs {
		if _, err := ValidateSearchProjectDocsToolOutput(raw); !errors.Is(err, ErrInvalidDocumentOutput) {
			t.Fatalf("invalid document accepted: %s", raw)
		}
	}

	commitID := strings.Repeat("b", 40)
	commits := json.RawMessage(`{"schema_version":1,"data_source":"local_git","repository_id":"app-api","branch":"main","commits":[{"commit_id":"` + commitID + `","subject":"fix: x","committed_at":"2026-12-01T00:00:00Z"}]}`)
	if _, err := ValidateListRecentCommitsToolOutput(commits, "app-api", 5); err != nil {
		t.Fatalf("commit output: %v", err)
	}
	if _, err := ValidateListRecentCommitsToolOutput(commits, "other", 5); !errors.Is(err, ErrInvalidCommitOutput) {
		t.Fatal("wrong repository accepted")
	}
	for _, subject := range []string{strings.Repeat("a", 513), `line\nbreak`, `line\tbreak`} {
		raw := strings.Replace(string(commits), "fix: x", subject, 1)
		if _, err := ValidateListRecentCommitsToolOutput([]byte(raw), "app-api", 5); !errors.Is(err, ErrInvalidCommitOutput) {
			t.Fatal("invalid subject accepted")
		}
	}
	tooMany := strings.Replace(string(commits), `"commits":[`, `"commits":[`+`{"commit_id":"`+commitID+`","subject":"dup","committed_at":"2026-12-01T00:00:00Z"},`, 1)
	if _, err := ValidateListRecentCommitsToolOutput(json.RawMessage(tooMany), "app-api", 1); !errors.Is(err, ErrInvalidCommitOutput) {
		t.Fatal("over-limit commits accepted")
	}

	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	params := storeSearchParams(start, end)
	entry := func(id string, minute int) errorLogOutput {
		row := store.ErrorLog{TenantID: params.TenantID, LogID: id, OccurredAt: start.Add(time.Duration(minute) * time.Minute), Service: "auth", ErrorType: "timeout", Message: "timed out"}
		hash, err := store.ErrorLogContentHash(row)
		if err != nil {
			t.Fatal(err)
		}
		return errorLogOutput{LogID: id, OccurredAt: store.FormatErrorLogTime(row.OccurredAt), Service: row.Service, ErrorType: row.ErrorType, Message: row.Message, ContentHash: hash}
	}
	batch := func(entries ...errorLogOutput) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "data_source": "seed", "logs": entries})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	logs := batch(entry("log-2", 10), entry("log-1", 10))
	if _, err := ValidateSearchErrorLogsToolOutput(logs, params); err != nil {
		t.Fatalf("log output: %v", err)
	}
	if _, err := ValidateSearchErrorLogsToolOutput(logs, storeSearchParams(start.Add(2*time.Hour), end.Add(3*time.Hour))); !errors.Is(err, ErrInvalidErrorLogOutput) {
		t.Fatal("out-of-range log accepted")
	}
	for _, raw := range []json.RawMessage{batch(entry("log-1", 10), entry("log-2", 10)), batch(entry("log-2", 9), entry("log-1", 10)), []byte(strings.Replace(string(logs), "timed out", "changed", 1))} {
		if _, err := ValidateSearchErrorLogsToolOutput(raw, params); !errors.Is(err, ErrInvalidErrorLogOutput) {
			t.Fatal("wrong order or hash accepted")
		}
	}
	// 团队属于批准键而非内容摘要；Client 必须持有可信团队，隔离由 Server 验证。
	params.TenantID = ""
	if _, err := ValidateSearchErrorLogsToolOutput(logs, params); !errors.Is(err, ErrInvalidErrorLogOutput) {
		t.Fatal("missing team accepted")
	}
}

func storeSearchParams(start, end time.Time) store.SearchErrorLogsParams {
	return store.SearchErrorLogsParams{TenantID: "team", StartTime: start, EndTime: end, Limit: 10}
}

func TestDocumentWireEvidence(t *testing.T) {
	hit := `{"document_id":"doc","version_id":"` + strings.Repeat("a", 64) + `","sequence":1,"heading_path":null,"start_byte":0,"end_byte":6,"start_line":1,"end_line":2,"content":"中\nx\n","distance":0}`
	check := func(item string, valid bool) {
		t.Helper()
		raw := `{"documents":[` + item + `],"truncated":false}`
		out, err := ValidateSearchProjectDocsToolOutput([]byte(raw))
		if valid && (err != nil || string(out) != raw) || !valid && (!errors.Is(err, ErrInvalidDocumentOutput) || len(out) > 0) {
			t.Fatalf("valid=%v err=%v", valid, err)
		}
	}
	check("", true)
	check(hit, true)
	for _, n := range []int{65, 128} {
		check(strings.Replace(hit, "doc\"", strings.Repeat("b", n)+`"`, 1), true)
	}
	check(strings.Replace(hit, "null", `["","`+strings.Repeat("a", 513)+`"]`, 1), true)
	for _, tc := range [][2]string{
		{`"doc"`, `"bad/id"`}, {`"doc"`, `"` + strings.Repeat("a", 129) + `"`},
		{`"start_byte":0,`, ""}, {`"start_byte":0`, `"start_byte":null`}, {`"start_byte":0`, `"Start_byte":0`},
		{`"end_byte":6`, `"end_byte":5`}, {`"end_byte":6`, `"end_byte":7`}, {`"end_line":2`, `"end_line":3`},
		{`,"distance":0`, ""}, {`"distance":0`, `"distance":0,"distance":0`}, {`"distance":0`, `"distance":null`},
		{`"distance":0`, `"distance":1e400`}, {`"distance":0`, `"distance":0,"extra":1`}, {"null", "[null]"},
	} {
		check(strings.Replace(hit, tc[0], tc[1], 1), false)
	}
	check(hit+","+strings.NewReplacer(`"start_byte":0`, `"start_byte":10`, `"end_byte":6`, `"end_byte":16`).Replace(hit), false)
}
