package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func validStoredConfigVersionParams() ConfigVersionParams {
	manifest := []byte(`{"model":{"name":"model","config_ref":"model-v1","digest":"` +
		strings.Repeat("0", 64) + `"},"policies":[{"name":"policy","version":"v1","digest":"` +
		strings.Repeat("0", 64) + `"}],"prompts":[{"name":"prompt","version":"v1","digest":"` +
		strings.Repeat("0", 64) + `"}],"schema_version":1,"schemas":[{"name":"schema","version":"v1","digest":"` +
		strings.Repeat("0", 64) + `"}],"tools":[{"name":"tool","version":"v1","digest":"` +
		strings.Repeat("0", 64) + `"}]}`)
	sum := sha256.Sum256(manifest)
	return ConfigVersionParams{
		Scope:        configVersionScopeGlobal,
		Manifest:     manifest,
		ManifestHash: hex.EncodeToString(sum[:]),
		CreatedBy:    configVersionCreatedBy,
	}
}

func TestValidateConfigVersionParams(t *testing.T) {
	valid := validStoredConfigVersionParams()
	if err := validateConfigVersionParams(valid); err != nil {
		t.Fatalf("valid params rejected: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*ConfigVersionParams)
	}{
		{"scope", func(p *ConfigVersionParams) { p.Scope = "tenant-a" }},
		{"creator", func(p *ConfigVersionParams) { p.CreatedBy = "operator" }},
		{"hash", func(p *ConfigVersionParams) { p.ManifestHash = strings.Repeat("a", 64) }},
		{"manifest syntax", func(p *ConfigVersionParams) { p.Manifest = []byte(`{"broken"`) }},
		{"manifest array", func(p *ConfigVersionParams) { p.Manifest = []byte(`[]`) }},
		{"manifest hash mismatch", func(p *ConfigVersionParams) { p.Manifest = append([]byte(nil), p.Manifest...); p.Manifest[0] = '[' }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := valid
			tc.mutate(&params)
			if err := validateConfigVersionParams(params); !errors.Is(err, ErrInvalidConfigVersion) {
				t.Fatalf("error = %v, want ErrInvalidConfigVersion", err)
			}
		})
	}
}

func TestConfigVersionValidationBoundaries(t *testing.T) {
	for _, value := range []string{
		"cfg_00000000000000000000000000000000",
		"cfg_abcdefabcdefabcdefabcdefabcdef12",
	} {
		if !validConfigVersionID(value) {
			t.Fatalf("valid version ID rejected: %q", value)
		}
	}
	for _, value := range []string{
		"cfg_0000000000000000000000000000000",
		"cfg_0000000000000000000000000000000G",
		"cfg_0000000000000000000000000000000A",
		"cfg-00000000000000000000000000000000",
	} {
		if validConfigVersionID(value) {
			t.Fatalf("invalid version ID accepted: %q", value)
		}
	}
	if !validConfigVersionHash(strings.Repeat("a", 64)) ||
		validConfigVersionHash(strings.Repeat("A", 64)) ||
		validConfigVersionHash(strings.Repeat("a", 63)) {
		t.Fatal("hash boundary validation is incorrect")
	}
}

func TestConfigVersionErrorClassification(t *testing.T) {
	for _, constraint := range []string{
		"config_versions_pkey",
		"config_versions_scope_hash_uq",
		"config_versions_revision_key",
	} {
		err := &pgconn.PgError{Code: "23505", ConstraintName: constraint}
		if !isConfigVersionUniqueConflict(err) {
			t.Fatalf("constraint %q was not classified as unique conflict", constraint)
		}
	}
	for _, err := range []error{
		&pgconn.PgError{Code: "23505", ConstraintName: "other_constraint"},
		&pgconn.PgError{Code: "23514", ConstraintName: "config_versions_scope_valid"},
		errors.New("database failed"),
	} {
		if isConfigVersionUniqueConflict(err) {
			t.Fatalf("non-unique error classified as conflict: %v", err)
		}
	}
}

func TestConfigVersionPreflightAndFormatting(t *testing.T) {
	var nilStore *Store
	if _, err := nilStore.CreateConfigVersion(context.Background(), validStoredConfigVersionParams()); err == nil {
		t.Fatal("nil Store accepted")
	}
	if _, err := nilStore.GetConfigVersion(context.Background(), "global", "cfg_00000000000000000000000000000000"); err == nil {
		t.Fatal("nil Store accepted for get")
	}
	if _, err := nilStore.ListConfigVersions(context.Background(), "global", 1); err == nil {
		t.Fatal("nil Store accepted for list")
	}
	if _, err := nilStore.GetConfigVersion(context.Background(), "tenant-a", "cfg_00000000000000000000000000000000"); !errors.Is(err, ErrInvalidConfigVersion) {
		t.Fatalf("invalid scope error = %v", err)
	}
	if _, err := nilStore.ListConfigVersions(context.Background(), "global", 0); !errors.Is(err, ErrInvalidConfigVersion) {
		t.Fatalf("invalid limit error = %v", err)
	}
	if _, err := nilStore.CreateConfigVersion(nil, validStoredConfigVersionParams()); err == nil {
		t.Fatal("nil context accepted")
	}
	if got := (ConfigVersionParams{}).String(); !strings.Contains(got, "redacted") {
		t.Fatalf("params formatting leaked data: %q", got)
	}
	if got := (ConfigVersion{}).GoString(); !strings.Contains(got, "redacted") {
		t.Fatalf("version formatting leaked data: %q", got)
	}
	if got := (ConfigVersionSummary{}).String(); !strings.Contains(got, "redacted") {
		t.Fatalf("summary formatting leaked data: %q", got)
	}
}

func TestValidateStoredConfigVersion(t *testing.T) {
	params := validStoredConfigVersionParams()
	value := ConfigVersion{
		VersionID:    "cfg_00000000000000000000000000000000",
		Revision:     1,
		Scope:        params.Scope,
		Manifest:     params.Manifest,
		ManifestHash: params.ManifestHash,
		CreatedAt:    time.Now(),
		CreatedBy:    params.CreatedBy,
	}
	if err := validateStoredConfigVersion(value); err != nil {
		t.Fatalf("valid stored value rejected: %v", err)
	}
	value.ManifestHash = strings.Repeat("f", 64)
	if !errors.Is(validateStoredConfigVersion(value), ErrInvalidConfigVersion) {
		t.Fatal("invalid stored hash accepted")
	}
}
