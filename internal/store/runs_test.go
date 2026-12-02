package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func noPoolRunStore() *Store {
	return &Store{timeout: time.Second}
}

func validStartRunParams() StartRunParams {
	return StartRunParams{
		TenantID:       "local",
		ConversationID: "conv_1",
		RunID:          "run_1",
		UserMessageID:  "msg_1",
		RequestID:      "req_1",
		IdempotencyKey: "run-key-1",
		Model:          "deepseek-chat",
		Question:       "请分析构建失败",
	}
}

func TestStartRunRejectsInvalidInput(t *testing.T) {
	cases := map[string]func(*StartRunParams){
		"empty tenant":        func(p *StartRunParams) { p.TenantID = "  " },
		"empty conversation":  func(p *StartRunParams) { p.ConversationID = "" },
		"empty run id":        func(p *StartRunParams) { p.RunID = " " },
		"empty message id":    func(p *StartRunParams) { p.UserMessageID = "" },
		"empty request id":    func(p *StartRunParams) { p.RequestID = "" },
		"empty model":         func(p *StartRunParams) { p.Model = "  " },
		"empty question":      func(p *StartRunParams) { p.Question = "   " },
		"nul question":        func(p *StartRunParams) { p.Question = "a\x00b" },
		"invalid utf8 tenant": func(p *StartRunParams) { p.TenantID = "\xff" },
		"empty key":           func(p *StartRunParams) { p.IdempotencyKey = "" },
		"space key":           func(p *StartRunParams) { p.IdempotencyKey = "run key" },
		"tab key":             func(p *StartRunParams) { p.IdempotencyKey = "run\tkey" },
		"nul key":             func(p *StartRunParams) { p.IdempotencyKey = "run\x00key" },
		"non ascii key":       func(p *StartRunParams) { p.IdempotencyKey = "run-key-中文" },
		"long key":            func(p *StartRunParams) { p.IdempotencyKey = strings.Repeat("a", 129) },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			params := validStartRunParams()
			mutate(&params)

			_, _, err := noPoolRunStore().StartRun(context.Background(), params)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestStartRunAcceptsBoundaryKeys(t *testing.T) {
	// 1 字节与 128 字节可见 ASCII 都必须通过参数校验；
	// 无 pool 时进入固定失败，而不是 ErrInvalidInput。
	for name, key := range map[string]string{
		"single byte": "a",
		"128 bytes":   strings.Repeat("~", 128),
	} {
		t.Run(name, func(t *testing.T) {
			params := validStartRunParams()
			params.IdempotencyKey = key

			_, _, err := noPoolRunStore().StartRun(context.Background(), params)
			if errors.Is(err, ErrInvalidInput) {
				t.Fatalf("key %q was rejected, want it to pass validation", key)
			}
		})
	}
}

func TestStartRunHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := noPoolRunStore().StartRun(ctx, validStartRunParams())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestStartRunErrorsDoNotLeakValues(t *testing.T) {
	const secret = "sk-should-not-leak"
	params := validStartRunParams()
	params.Question = secret + "\x00"

	_, _, err := noPoolRunStore().StartRun(context.Background(), params)
	if err == nil {
		t.Fatal("StartRun() error = nil, want ErrInvalidInput")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the question: %v", err)
	}
}

func TestIsIdempotencyConflict(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "idempotency constraint",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: idempotencyUniqueConstraint},
			want: true,
		},
		{
			name: "wrapped idempotency constraint",
			err:  fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505", ConstraintName: idempotencyUniqueConstraint}),
			want: true,
		},
		{
			name: "request id constraint",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: "agent_runs_request_unique"},
			want: false,
		},
		{
			name: "primary key conflict",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: "agent_runs_pkey"},
			want: false,
		},
		{
			name: "other sqlstate",
			err:  &pgconn.PgError{Code: "23503", ConstraintName: idempotencyUniqueConstraint},
			want: false,
		},
		{
			name: "plain error",
			err:  errors.New("boom"),
			want: false,
		},
		{
			name: "nil",
			err:  nil,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIdempotencyConflict(tc.err); got != tc.want {
				t.Fatalf("isIdempotencyConflict(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
