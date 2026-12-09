package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"agent-v2/internal/store"
)

type failedOutput struct{}

func (failedOutput) Write([]byte) (int, error) { return 0, errors.New("private-output-error") }

func TestSeedCommandPreflight(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AGENT_ACCESS_TOKEN", "")
	// 临时 .env 中即便包含 Token，也不能补齐进程环境中缺失的凭据。
	if err := os.WriteFile(".env", []byte("AGENT_ACCESS_TOKEN=private-dotenv-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--tenant", "private-team"}, {"--token", "private-token"}, {"private-positional"}} {
		var out, diag bytes.Buffer
		if execute(t.Context(), args, &out, &diag) != 1 || out.Len() != 0 || diag.Len() == 0 {
			t.Fatal("invalid command accepted")
		}
		if strings.Contains(diag.String(), "private-") || strings.Contains(diag.String(), "open database") {
			t.Fatal("preflight loaded credentials or leaked arguments")
		}
	}
	for _, flag := range []string{"-h", "--help"} {
		var out, diag bytes.Buffer
		if execute(t.Context(), []string{flag}, &out, &diag) != 0 || out.String() != usage || diag.Len() != 0 {
			t.Fatal("help requires authentication")
		}
	}
	if err := run(nil, nil, io.Discard); err == nil {
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, nil, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost")
	}
	var diag bytes.Buffer
	if execute(t.Context(), []string{"--help"}, failedOutput{}, &diag) != 1 || strings.Contains(diag.String(), "private-output-error") {
		t.Fatal("output error mishandled")
	}
	if execute(t.Context(), nil, io.Discard, failedOutput{}) != 1 {
		t.Fatal("stderr failure ignored")
	}
}

func TestSeedErrorCategories(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{errors.Join(store.ErrIssueSeedCommitUnknown, context.DeadlineExceeded), "outcome is unknown"},
		{store.ErrIssueSeedConflict, "no rows were changed"},
		{store.ErrIssueSeedTenantNotFound, "current team does not exist"},
		{store.ErrInvalidIssueData, "stored issue data is invalid"},
		{store.ErrInvalidInput, "demo dataset or current identity is invalid"},
		{context.Canceled, "context canceled"}, {context.DeadlineExceeded, "context deadline exceeded"},
		{errors.New("private-db-detail"), "import issues failed"},
	} {
		err := classifySeedError(tc.cause)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-") {
			t.Fatal("unsafe or incorrect seed failure category")
		}
	}
}
