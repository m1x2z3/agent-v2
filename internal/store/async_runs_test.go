package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAsyncExecutionValidation(t *testing.T) {
	valid := AsyncExecutionParams{
		ContractVersion:     asyncContractVersion,
		ProfileHash:         strings.Repeat("a", asyncProfileHashLength),
		TaskBudget:          time.Second,
		CredentialExpiresAt: time.Unix(1_800_000_000, 0),
	}
	// 逐项破坏可信执行参数，确认格式错误在访问数据库前被统一分类。
	cases := map[string]func(*AsyncExecutionParams){
		"version":    func(p *AsyncExecutionParams) { p.ContractVersion++ },
		"profile":    func(p *AsyncExecutionParams) { p.ProfileHash = strings.Repeat("A", asyncProfileHashLength) },
		"short hash": func(p *AsyncExecutionParams) { p.ProfileHash = "abc" },
		"budget":     func(p *AsyncExecutionParams) { p.TaskBudget = 0 },
		"expiry":     func(p *AsyncExecutionParams) { p.CredentialExpiresAt = time.Time{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			params := valid
			mutate(&params)
			if err := validateAsyncExecutionParams(params); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("validateAsyncExecutionParams() = %v, want ErrInvalidInput", err)
			}
		})
	}
	if err := validateAsyncExecutionParams(valid); err != nil {
		t.Fatalf("valid async execution params rejected: %v", err)
	}
}

func TestAsyncDeadlineUsesEarlierLimitAndUTCPrecision(t *testing.T) {
	now := time.Date(2026, time.December, 18, 10, 20, 30, 123456789, time.FixedZone("CST", 8*60*60))
	params := AsyncExecutionParams{
		TaskBudget:          2 * time.Second,
		CredentialExpiresAt: now.Add(10 * time.Second),
	}
	got, err := asyncDeadline(now, params)
	want := now.UTC().Add(2 * time.Second).Truncate(time.Microsecond)
	if err != nil || !got.Equal(want) {
		t.Fatalf("asyncDeadline() = %v, %v; want %v, nil", got, err, want)
	}

	// 凭证更早到期时，任务期限必须被凭证期限截断，不能延长授权。
	params.CredentialExpiresAt = now.Add(500 * time.Millisecond)
	got, err = asyncDeadline(now, params)
	want = params.CredentialExpiresAt.UTC().Truncate(time.Microsecond)
	if err != nil || !got.Equal(want) {
		t.Fatalf("credential limit = %v, %v; want %v, nil", got, err, want)
	}

	for _, expiry := range []time.Time{now, now.Add(-time.Nanosecond)} {
		params.CredentialExpiresAt = expiry
		if _, err := asyncDeadline(now, params); !errors.Is(err, ErrAsyncCredentialExpired) {
			t.Fatalf("expiry %v returned %v, want ErrAsyncCredentialExpired", expiry, err)
		}
	}
}

func TestAsyncInputHashVectorAndBinding(t *testing.T) {
	params := validStartRunParams()
	got, err := asyncInputHash(params)
	const want = "898590df71d92d2a8a71a8fe48ef576d5a6826d64959e8f91ad34d0df56c849c"
	if err != nil || got != want {
		t.Fatalf("asyncInputHash() = %q, %v; want %q, nil", got, err, want)
	}

	// 首尾空白和空模式先按公共规则规范化，因此只是表示差异不会改变绑定摘要。
	normalized := params
	normalized.Mode = ""
	normalized.Question = "  " + params.Question + "  "
	if same, err := asyncInputHash(normalized); err != nil || same != got {
		t.Fatalf("normalized input hash = %q, %v; want %q, nil", same, err, got)
	}

	// 任一绑定字段变化都必须改变摘要，防止错误地把不同任务当成同一输入。
	for name, mutate := range map[string]func(*StartRunParams){
		"tenant":       func(p *StartRunParams) { p.TenantID = "other-team" },
		"user":         func(p *StartRunParams) { p.UserID = "other-user" },
		"conversation": func(p *StartRunParams) { p.ConversationID = "conv_2" },
		"mode":         func(p *StartRunParams) { p.Mode = RunModeDocuments },
		"approver": func(p *StartRunParams) {
			p.Mode, p.RunID, p.ApproverUserID = RunModeCreateIssue,
				"run_00000000-0000-4000-8000-000000000001", "reviewer-1"
		},
		"question": func(p *StartRunParams) { p.Question = "另一个问题" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := params
			mutate(&changed)
			hash, err := asyncInputHash(changed)
			if err != nil || hash == got {
				t.Fatalf("changed input hash = %q, %v; want a different valid hash", hash, err)
			}
		})
	}
}

func TestAsyncSnapshotValidation(t *testing.T) {
	created := time.Date(2026, time.December, 18, 2, 0, 0, 0, time.UTC)
	deadline := created.Add(time.Minute)
	profile := strings.Repeat("b", asyncProfileHashLength)
	input := strings.Repeat("c", asyncProfileHashLength)
	contract := asyncContractVersion
	dispatch := string(AsyncDispatchStatusPending)

	// 先验证完整 v1 queued 快照能读回，再逐项验证缺失或不匹配会阻断读取。
	snapshot, err := asyncSnapshotFromColumns(RunStatusQueued, created, &contract, &deadline,
		&profile, &input, &dispatch)
	if err != nil || snapshot == nil || snapshot.DeadlineAt != deadline {
		t.Fatalf("valid snapshot = %+v, %v", snapshot, err)
	}
	if got := snapshot.String() + snapshot.GoString(); strings.Contains(got, profile) || strings.Contains(got, input) {
		t.Fatalf("snapshot formatting leaked digest: %s", got)
	}

	if got, err := asyncSnapshotFromColumns(RunStatusRunning, created, nil, nil, nil, nil, nil); err != nil || got != nil {
		t.Fatalf("sync columns = %+v, %v; want nil, nil", got, err)
	}
	if got, err := asyncSnapshotFromColumnsForRead(RunStatusRunning, created, &contract, &deadline,
		&profile, &input, &dispatch); err != nil || got == nil || got.DispatchStatus != AsyncDispatchStatusPending {
		t.Fatalf("running async snapshot = %+v, %v; want readable async snapshot", got, err)
	}
	for name, tc := range []struct {
		status   RunStatus
		version  *int
		deadline *time.Time
		profile  *string
		input    *string
		dispatch *string
	}{
		{RunStatusQueued, nil, &deadline, &profile, &input, &dispatch},
		{RunStatusQueued, &contract, &deadline, &profile, nil, &dispatch},
		{RunStatusQueued, &contract, &created, &profile, &input, &dispatch},
		{RunStatusQueued, &contract, &deadline, &profile, &input, func() *string { v := "published"; return &v }()},
		{RunStatusRunning, &contract, &deadline, &profile, &input, &dispatch},
	} {
		t.Run(fmt.Sprintf("invalid-%d", name), func(t *testing.T) {
			if got, err := asyncSnapshotFromColumns(tc.status, created, tc.version, tc.deadline,
				tc.profile, tc.input, tc.dispatch); !errors.Is(err, ErrInvalidAsyncRunData) || got != nil {
				t.Fatalf("snapshot = %+v, %v; want invalid async data", got, err)
			}
		})
	}
}

func TestStartAsyncRunValidatesBeforeDatabase(t *testing.T) {
	start := validStartRunParams()
	// 使用无 pool Store，确认合法输入只会得到固定数据库失败，不会泄露参数原值。
	params := StartAsyncRunParams{
		TenantID:       start.TenantID,
		UserID:         start.UserID,
		ConversationID: start.ConversationID,
		RunID:          start.RunID,
		UserMessageID:  start.UserMessageID,
		RequestID:      start.RequestID,
		IdempotencyKey: start.IdempotencyKey,
		Model:          start.Model,
		Question:       start.Question,
		Mode:           start.Mode,
		ApproverUserID: start.ApproverUserID,
		Execution: AsyncExecutionParams{
			ContractVersion:     asyncContractVersion,
			ProfileHash:         strings.Repeat("d", asyncProfileHashLength),
			TaskBudget:          time.Minute,
			CredentialExpiresAt: time.Now().Add(time.Hour),
		},
	}
	params.Question = "secret-question"
	params.IdempotencyKey = "secret-key"
	params.Execution.ProfileHash = strings.Repeat("e", asyncProfileHashLength)

	_, _, err := (&Store{timeout: time.Second}).StartAsyncRun(context.Background(), params)
	if err == nil || !strings.Contains(err.Error(), "start async run failed") {
		t.Fatalf("valid input without pool = %v, want fixed store failure", err)
	}

	params.Question = "\x00" + params.Question
	// 再用非法问题触发字段校验，验证错误文本不包含问题或幂等键。
	_, _, err = (&Store{timeout: time.Second}).StartAsyncRun(context.Background(), params)
	if !errors.Is(err, ErrInvalidInput) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("invalid input = %v, want safe ErrInvalidInput", err)
	}

	for _, value := range []any{params, params.Execution, AsyncExecutionSnapshot{
		ProfileHash: strings.Repeat("f", asyncProfileHashLength),
		InputHash:   strings.Repeat("0", asyncProfileHashLength),
	}} {
		formatted := fmt.Sprintf("%v %+v %#v", value, value, value)
		if strings.Contains(formatted, "secret-question") || strings.Contains(formatted, "secret-key") {
			t.Fatalf("async value formatting leaked sensitive input: %s", formatted)
		}
	}
}
