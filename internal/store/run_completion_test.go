package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func noPoolCompletionStore() *Store {
	return &Store{timeout: time.Second}
}

func validFinishParams() FinishRunParams {
	return FinishRunParams{
		TenantID:           "local",
		UserID:             "user-1",
		RunID:              "run_1",
		AssistantMessageID: "msg_assistant",
		Answer:             "最终答案",
		AnalysisSummary:    "任务摘要",
		ToolCalls: []FinishToolCallParams{
			{ToolName: "get_current_time", Arguments: []byte(`{"timezone":"UTC"}`), Output: []byte(`{"time":"12:00"}`)},
		},
		TokenUsage: &TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
}

func validFailParams() FailRunParams {
	return FailRunParams{
		TenantID:   "local",
		UserID:     "user-1",
		RunID:      "run_1",
		Status:     RunStatusFailed,
		ErrorCode:  "AGENT_FAILED",
		ErrorStage: "analysis",
		ErrorOp:    "model",
	}
}

func TestFinishRunRejectsInvalidInput(t *testing.T) {
	cases := map[string]func(*FinishRunParams){
		"empty tenant":       func(p *FinishRunParams) { p.TenantID = "  " },
		"nul tenant":         func(p *FinishRunParams) { p.TenantID = "a\x00b" },
		"empty run":          func(p *FinishRunParams) { p.RunID = "" },
		"nul run":            func(p *FinishRunParams) { p.RunID = "run\x001" },
		"empty assistant id": func(p *FinishRunParams) { p.AssistantMessageID = " " },
		"empty answer":       func(p *FinishRunParams) { p.Answer = "   " },
		"nul answer":         func(p *FinishRunParams) { p.Answer = "a\x00b" },
		"empty summary":      func(p *FinishRunParams) { p.AnalysisSummary = "" },
		"nul summary":        func(p *FinishRunParams) { p.AnalysisSummary = "a\x00b" },
		"too many tools": func(p *FinishRunParams) {
			p.ToolCalls = nil
			for i := 0; i < maxFinishToolCalls+1; i++ {
				p.ToolCalls = append(p.ToolCalls, FinishToolCallParams{
					ToolName: "t", Arguments: []byte(`{}`), Output: []byte(`{}`),
				})
			}
		},
		"empty tool name": func(p *FinishRunParams) { p.ToolCalls[0].ToolName = " " },
		"tool args not object": func(p *FinishRunParams) {
			p.ToolCalls[0].Arguments = []byte(`[1,2]`)
		},
		"tool args duplicate key": func(p *FinishRunParams) {
			p.ToolCalls[0].Arguments = []byte(`{"a":1,"a":2}`)
		},
		"tool args nested duplicate": func(p *FinishRunParams) {
			p.ToolCalls[0].Arguments = []byte(`{"a":{"b":1,"b":2}}`)
		},
		"tool args nul": func(p *FinishRunParams) {
			p.ToolCalls[0].Arguments = []byte(`{"a":"x\u0000y"}`)
		},
		"tool output nul key": func(p *FinishRunParams) {
			p.ToolCalls[0].Output = []byte(`{"a\u0000b":1}`)
		},
		"tool output invalid utf8": func(p *FinishRunParams) {
			p.ToolCalls[0].Output = []byte("{\"a\":\"\xff\"}")
		},
		"tool output oversized": func(p *FinishRunParams) {
			p.ToolCalls[0].Output = []byte(`{"a":"` + strings.Repeat("x", maxToolJSONBytes) + `"}`)
		},
		"negative tokens": func(p *FinishRunParams) {
			p.TokenUsage = &TokenUsage{PromptTokens: -1, CompletionTokens: 1, TotalTokens: 0}
		},
		"token total mismatch": func(p *FinishRunParams) {
			p.TokenUsage = &TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 20}
		},
		"token overflow": func(p *FinishRunParams) {
			p.TokenUsage = &TokenUsage{PromptTokens: math.MaxInt64, CompletionTokens: 1, TotalTokens: math.MaxInt64}
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			params := validFinishParams()
			mutate(&params)

			_, err := noPoolCompletionStore().FinishRun(context.Background(), params)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestFailRunRejectsInvalidInput(t *testing.T) {
	cases := map[string]func(*FailRunParams){
		"empty tenant": func(p *FailRunParams) { p.TenantID = "" },
		"nul run":      func(p *FailRunParams) { p.RunID = "run\x001" },
		"status running": func(p *FailRunParams) {
			p.Status = RunStatusRunning
		},
		"status succeeded": func(p *FailRunParams) {
			p.Status = RunStatusSucceeded
		},
		"empty code": func(p *FailRunParams) { p.ErrorCode = "  " },
		"nul code":   func(p *FailRunParams) { p.ErrorCode = "a\x00b" },
		"long code":  func(p *FailRunParams) { p.ErrorCode = strings.Repeat("a", maxErrorFieldBytes+1) },
		"nul stage":  func(p *FailRunParams) { p.ErrorStage = "a\x00b" },
		"nul op":     func(p *FailRunParams) { p.ErrorOp = "a\x00b" },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			params := validFailParams()
			mutate(&params)

			_, err := noPoolCompletionStore().FailRun(context.Background(), params)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestCompletionRequiresPool(t *testing.T) {
	if _, err := noPoolCompletionStore().FinishRun(context.Background(), validFinishParams()); err == nil {
		t.Fatal("FinishRun() error = nil, want a closed-pool error")
	}
	if _, err := noPoolCompletionStore().FailRun(context.Background(), validFailParams()); err == nil {
		t.Fatal("FailRun() error = nil, want a closed-pool error")
	}
}

func TestCompletionHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := noPoolCompletionStore().FinishRun(ctx, validFinishParams()); !errors.Is(err, context.Canceled) {
		t.Fatalf("FinishRun error = %v, want context.Canceled", err)
	}
	if _, err := noPoolCompletionStore().FailRun(ctx, validFailParams()); !errors.Is(err, context.Canceled) {
		t.Fatalf("FailRun error = %v, want context.Canceled", err)
	}
}

func TestCompletionErrorsDoNotLeakValues(t *testing.T) {
	const secret = "secret-answer"
	params := validFinishParams()
	params.Answer = secret + "\x00"

	_, err := noPoolCompletionStore().FinishRun(context.Background(), params)
	if err == nil {
		t.Fatal("FinishRun() error = nil, want ErrInvalidInput")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the answer: %v", err)
	}
}

func TestValidToolJSON(t *testing.T) {
	valid := []string{
		`{}`,
		`{"timezone":"UTC"}`,
		`{"a":{"b":[1,2,{"c":"d"}]},"e":null}`,
		`{"n":1.5,"b":true}`,
		"  {\"a\":1}  ",
	}
	for _, raw := range valid {
		if !validToolJSON([]byte(raw)) {
			t.Fatalf("validToolJSON(%q) = false, want true", raw)
		}
	}

	invalid := []string{
		``,
		`null`,
		`[]`,
		`"string"`,
		`123`,
		`{"a":1,"a":2}`,
		`{"a":{"b":1,"b":2}}`,
		`{"a":[{"b":1,"b":2}]}`,
		`{"a":"x\u0000y"}`,
		`{"a\u0000b":1}`,
		`{"a":1} {"b":2}`,
		`{"a":`,
		`not-json`,
		`{"a":[1,`,
		"{\"a\":\"\xff\"}",
	}
	for _, raw := range invalid {
		if validToolJSON([]byte(raw)) {
			t.Fatalf("validToolJSON(%q) = true, want false", raw)
		}
	}
}
