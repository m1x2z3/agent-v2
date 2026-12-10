package tool

import (
	"context"
	"encoding/json"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
	"errors"
	"strings"
	"testing"
	"time"
)

func newFixedExecutor(t *testing.T) *Executor {
	t.Helper()
	executor := NewExecutor(nil, testRechecker{}, nil, nil, nil)
	executor.now = func() time.Time {
		return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	}
	return executor
}

func requireToolError(t *testing.T, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestDefinitionsAreCopies(t *testing.T) {
	for _, configured := range []bool{false, true} {
		executor := NewExecutor(nil, testRechecker{}, nil, nil, nil)
		want := 1
		if configured {
			executor = searchTestExecutor(t, nil, newSearchFake(t, nil), time.Minute)
			want = 2
		}
		first := executor.Definitions()
		if len(first) != want || first[0].Name != NameGetCurrentTime {
			t.Fatal("unexpected tool catalog")
		}
		if configured && first[1].Name != NameSearchProjectDocs {
			t.Fatal("configured search tool missing")
		}
		first[0].Name = "tampered"
		if configured {
			first[1].ArgumentsSchema = "tampered"
		}
		first = append(first, Definition{Name: "injected"})
		second := executor.Definitions()
		if len(second) != want || second[0].Name != NameGetCurrentTime ||
			(configured && second[1].ArgumentsSchema == "tampered") {
			t.Fatal("catalog mutation changed executor")
		}
	}
}

func TestInvokeUnknownTool(t *testing.T) {
	for _, name := range []string{"rm_rf", strings.Repeat("n", 200), NameSearchProjectDocs} {
		result, err := NewExecutor(nil, testRechecker{}, nil, nil, nil).Invoke(authedContext(), name, json.RawMessage(`{}`))
		requireToolError(t, err, ErrUnknownTool)
		if result.Output != nil || result.ToolName != "" || len([]rune(err.Error())) > 200 {
			t.Fatal("unknown tool returned output or an unbounded error")
		}
	}
}

func TestConfiguredClockDoesNotUseSearcher(t *testing.T) {
	f := newSearchFake(t, nil)
	executor := searchTestExecutor(t, nil, f, time.Minute)
	_, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	if err != nil || f.tags.Load() != 0 || f.embeds.Load() != 0 {
		t.Fatal("time tool unexpectedly used document search")
	}
}

func TestInvokeRejectsInvalidArguments(t *testing.T) {
	executor := newFixedExecutor(t)
	for _, raw := range []string{
		"null", "[]", `"query"`, "42", "", "   ", "{} {}",
		`{"timezone":"UTC","timezone":"UTC"}`, `{"zone":"UTC"}`,
		`{"timezone":` + strings.Repeat("q", maxArgumentBytes) + `}`,
		`{"timezone":"UTC"} extra`, `{"timezone":}`,
		strings.Repeat(`{"a":`, 40) + "1" + strings.Repeat("}", 40),
		`{"timezone":"UTC","TIMEZONE":"Asia/Shanghai"}`, `{"Timezone":"UTC"}`,
	} {
		_, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(raw))
		requireToolError(t, err, ErrInvalidArguments)
	}
}

func TestGetCurrentTime(t *testing.T) {
	executor := newFixedExecutor(t)
	for _, tc := range []struct {
		args, zone, instant string
	}{
		{`{}`, "UTC", "2026-11-30T10:00:00Z"},
		{`{"timezone":"Asia/Shanghai"}`, "Asia/Shanghai", "2026-11-30T18:00:00+08:00"},
	} {
		result, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(tc.args))
		if err != nil {
			t.Fatal(err)
		}
		var out currentTimeOutput
		if json.Unmarshal(result.Output, &out) != nil || out.Timezone != tc.zone || out.CurrentTime != tc.instant {
			t.Fatal("time output changed")
		}
		if len(result.Output) > maxOutputBytes {
			t.Fatal("time output exceeds its budget")
		}
	}
	for _, args := range []string{
		`{"timezone":""}`, `{"timezone":"   "}`, `{"timezone":"Mars/Olympus"}`,
		`{"timezone":"Local"}`, `{"timezone":"local"}`, `{"timezone":1}`,
		`{"timezone":"` + strings.Repeat("a", 200) + `"}`,
		`{"timezone":"UTC","timezone":"UTC"}`,
	} {
		_, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(args))
		requireToolError(t, err, ErrInvalidArguments)
	}
}

func TestResultOutputIsCopy(t *testing.T) {
	executor := newFixedExecutor(t)
	first, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	original := string(first.Output)
	for i := range first.Output {
		first.Output[i] = 'x'
	}
	second, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	if err != nil || string(second.Output) != original {
		t.Fatal("caller changed subsequent tool output")
	}
}

func TestInvokeRespectsCanceledContext(t *testing.T) {
	executor := newFixedExecutor(t)
	ctx, cancel := context.WithCancel(authedContext())
	cancel()
	_, err := executor.Invoke(ctx, NameGetCurrentTime, json.RawMessage(`{}`))
	requireToolError(t, err, context.Canceled)
}

func TestTimeToolKeepsOwnBudget(t *testing.T) {
	executor := newFixedExecutor(t)
	executor.now = func() time.Time {
		time.Sleep(toolTimeout + 50*time.Millisecond)
		return time.Now()
	}
	result, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	requireToolError(t, err, context.DeadlineExceeded)
	if result.Output != nil {
		t.Fatal("expired time tool returned a result")
	}
}

type viewerRechecker struct{}

func (viewerRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	identity := testIdentity()
	identity.Membership.Role = store.RoleViewer
	return identity, nil
}

type deniedRechecker struct{}

func (deniedRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return auth.CurrentIdentity{}, auth.ErrTenantAccessDenied
}

func TestInvokeRequiresCurrentPermission(t *testing.T) {
	executor := NewExecutor(nil, viewerRechecker{}, nil, nil, nil)
	_, err := executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	if !errors.Is(err, auth.ErrPermissionDenied) {
		t.Fatalf("viewer time tool error = %v, want permission denied", err)
	}

	executor = NewExecutor(nil, deniedRechecker{}, nil, nil, nil)
	_, err = executor.Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	if !errors.Is(err, auth.ErrTenantAccessDenied) {
		t.Fatalf("denied recheck error = %v, want tenant access denied", err)
	}

	// 缺少复查依赖时默认拒绝，不提供匿名兜底。
	_, err = NewExecutor(nil, nil, nil, nil, nil).Invoke(authedContext(), NameGetCurrentTime, json.RawMessage(`{}`))
	if !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("missing rechecker error = %v, want unauthenticated", err)
	}
}
