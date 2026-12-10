package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/errorlog"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

type brokenOutput struct{ short bool }

func (w brokenOutput) Write(p []byte) (int, error) {
	if w.short {
		return len(p) - 1, nil
	}
	return 0, syscall.EPIPE
}

func TestSeedPreflightAndErrorCategories(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AGENT_ACCESS_TOKEN", "")
	if err := os.WriteFile(".env", []byte("AGENT_ACCESS_TOKEN=private-dotenv-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--tenant", "private-team"}, {"--token", "private-token"}, {"private-position"}} {
		var out, diag bytes.Buffer
		if execute(t.Context(), args, &out, &diag) != 1 || out.Len() != 0 || diag.Len() == 0 || strings.Contains(diag.String(), "private-") || strings.Contains(diag.String(), "open database") {
			t.Fatal("preflight failed or leaked")
		}
	}
	for _, flag := range []string{"-h", "-help", "--help"} {
		var out, diag bytes.Buffer
		if execute(t.Context(), []string{flag}, &out, &diag) != 0 || out.String() != usage || diag.Len() != 0 {
			t.Fatal("help requires config")
		}
	}
	for _, w := range []io.Writer{brokenOutput{}, brokenOutput{short: true}} {
		var diag bytes.Buffer
		if execute(t.Context(), []string{"--help"}, w, &diag) != 1 {
			t.Error("help short write ignored")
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
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{errors.Join(store.ErrErrorLogSeedCommitUnknown, context.DeadlineExceeded), "outcome is unknown"},
		{errors.Join(store.ErrErrorLogSeedCommitUnknown, context.Canceled), "outcome is unknown"},
		{store.ErrErrorLogSeedConflict, "no rows were changed"},
		{store.ErrErrorLogSeedTenantNotFound, "current team does not exist"},
		{store.ErrInvalidInput, "invalid"},
		{errors.Join(context.Canceled, errors.New("private-diagnostic")), "context canceled"},
		{errors.Join(context.DeadlineExceeded, errors.New("private-diagnostic")), "context deadline exceeded"},
	} {
		err := classifySeedError(tc.cause)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-") {
			t.Errorf("classification failed for %s", tc.want)
		}
	}
}

func TestSeedOutputBudget(t *testing.T) {
	// 通过简单 ASCII 字段精确填满编码对象，末尾换行也必须占一个字节。
	value := seedOutput{Candidates: []seedCandidate{}}
	base, err := encodeSeedOutput(value)
	if err != nil {
		t.Fatal(err)
	}
	value.DatasetVersion = strings.Repeat("a", maxSeedOutputBytes-len(base))
	exact, err := encodeSeedOutput(value)
	if err != nil || len(exact) != maxSeedOutputBytes || exact[len(exact)-1] != '\n' {
		t.Fatal("exact output limit rejected")
	}
	value.DatasetVersion += "a"
	if _, err := encodeSeedOutput(value); err == nil {
		t.Fatal("output limit plus one accepted")
	}
}

func TestIntegrationErrorLogSeedCLI(t *testing.T) {
	st, observer := testutil.Database(t)
	jwt := auth.JWTConfig{Secret: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), Issuer: "test", Audience: "test"}
	t.Setenv("AUTH_JWT_SECRET", jwt.Secret)
	t.Setenv("AUTH_JWT_ISSUER", jwt.Issuer)
	t.Setenv("AUTH_JWT_AUDIENCE", jwt.Audience)
	t.Setenv("ERROR_LOG_SEARCH_TIMEOUT", "5s")
	t.Setenv("ERROR_LOG_MODEL_ACCESS_ALLOWLIST", "[]")
	tokens, err := auth.NewTokenManager(jwt)
	if err != nil {
		t.Fatal(err)
	}
	token, err := tokens.Sign("owner", "local")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_ACCESS_TOKEN", token)
	if err := run(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("unmigrated database accepted")
	}
	var exists bool
	if err := observer.QueryRow(t.Context(), `select to_regclass('schema_migrations') is not null`).Scan(&exists); err != nil || exists {
		t.Fatal("CLI migrated implicitly")
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("synthetic-seed-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BootstrapOwner(t.Context(), store.BootstrapOwnerParams{UserID: "owner", Username: "owner", PasswordHash: hash, TenantName: "Local"}); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var value string
		if err := observer.QueryRow(t.Context(), `select coalesce(jsonb_agg(to_jsonb(e) order by tenant_id,log_id),'[]')::text from error_logs e`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, tenant := range []string{"local", "01234567-89ab-cdef-0123-456789abcdef", "long-" + strings.Repeat("x", 200), strings.Repeat("<", 100)} {
		if tenant != "local" {
			if err := st.CreateTenant(t.Context(), store.CreateTenantParams{TenantID: tenant, Name: "Fixture", CreatedBy: "owner"}); err != nil {
				t.Fatal(err)
			}
			if err := st.SetMembership(t.Context(), "owner", tenant, store.RoleAdmin); err != nil {
				t.Fatal(err)
			}
		}
		token, err := tokens.Sign("owner", tenant)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("AGENT_ACCESS_TOKEN", token)
		for round := 0; round < 2; round++ {
			before := snapshot()
			var out, diag bytes.Buffer
			code := execute(t.Context(), nil, &out, &diag)
			oversized := strings.Contains(tenant, "<")
			if oversized {
				if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "exceeds 256 KiB") || snapshot() != before {
					t.Fatal("precheck wrote records or partial output")
				}
				break
			}
			var result seedOutput
			if code != 0 || diag.Len() != 0 || out.Len() > maxSeedOutputBytes || json.Unmarshal(out.Bytes(), &result) != nil || len(result.Candidates) != 500 || result.DatasetVersion != errorlog.DemoDatasetVersion {
				t.Fatal("CLI output invalid")
			}
			if result.Inserted+result.Skipped != 500 || round == 0 && result.Inserted != 500 || round == 1 && (result.Skipped != 500 || snapshot() != before) {
				t.Fatal("idempotent counts wrong")
			}
			if strings.Contains(out.String(), "Synthetic") || strings.Contains(out.String(), token) {
				t.Fatal("summary leaked")
			}
			for i, candidate := range result.Candidates {
				expected := errorlog.DemoLogs(tenant)[i]
				digest, err := store.ErrorLogContentHash(expected)
				if err != nil || candidate.TenantID != tenant || candidate.LogID != expected.LogID || candidate.ContentHash != digest {
					t.Fatal("candidate differs from stored content")
				}
			}
		}
	}
	t.Setenv("AGENT_ACCESS_TOKEN", token)
	before := snapshot()
	for _, w := range []io.Writer{brokenOutput{}, brokenOutput{short: true}} {
		if err := run(t.Context(), nil, w); err == nil || !strings.Contains(err.Error(), "seed committed but output failed") {
			t.Fatal("committed output failure misreported")
		}
		if snapshot() != before {
			t.Fatal("repeat output failure changed rows")
		}
	}
	for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer} {
		if err := st.SetMembership(t.Context(), "owner", "local", role); err != nil {
			t.Fatal(err)
		}
		if err := run(t.Context(), nil, io.Discard); err == nil || snapshot() != before {
			t.Fatal("non-admin seeded")
		}
	}
	if err := st.SetMembership(t.Context(), "owner", "local", store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := observer.Exec(t.Context(), `update error_logs set message='changed' where tenant_id='local' and log_id='LOG-0001'`); err != nil {
		t.Fatal(err)
	}
	before = snapshot()
	if err := run(t.Context(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "no rows were changed") || snapshot() != before {
		t.Fatal("conflict overwritten")
	}
}
