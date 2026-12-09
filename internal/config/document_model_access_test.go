package config

import (
	"strings"
	"testing"
)

func allowlistEnv(t *testing.T, value string) *DocumentModelAccessAllowlist {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST", value)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return cfg.DocumentModelAccessAllowlist
}

func TestDocumentModelAccessAllowlistLoadsAndCopies(t *testing.T) {
	version := strings.Repeat("a", 64)
	list := allowlistEnv(t, `[{"tenant_id":"local","document_id":"doc-1","version_id":"`+version+`"}]`)
	if list == nil || len(list.ForTenant("local")) != 1 {
		t.Fatal("allowlist entry not loaded")
	}
	if got := list.ForTenant("other"); len(got) != 0 {
		t.Fatal("other tenant received entries")
	}
	entries := list.ForTenant("local")
	entries[0].DocumentID = "tampered"
	if list.ForTenant("local")[0].DocumentID != "doc-1" {
		t.Fatal("ForTenant returned internal slice")
	}
	if strings.Contains(list.String(), version) {
		t.Fatal("String leaked internal version ID")
	}
}

func TestDocumentModelAccessAllowlistRejectsInvalidInput(t *testing.T) {
	version := strings.Repeat("a", 64)
	cases := map[string]string{
		"invalid json":   `not-json`,
		"unknown field":  `[{"tenant_id":"local","document_id":"d","version_id":"` + version + `","extra":1}]`,
		"duplicate":      `[{"tenant_id":"local","document_id":"d","version_id":"` + version + `"},{"tenant_id":"local","document_id":"d","version_id":"` + version + `"}]`,
		"empty tenant":   `[{"tenant_id":" ","document_id":"d","version_id":"` + version + `"}]`,
		"empty document": `[{"tenant_id":"local","document_id":"","version_id":"` + version + `"}]`,
		"short version":  `[{"tenant_id":"local","document_id":"d","version_id":"abc"}]`,
		"uppercase vers": `[{"tenant_id":"local","document_id":"d","version_id":"` + strings.Repeat("A", 64) + `"}]`,
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("DOCUMENT_MODEL_ACCESS_ALLOWLIST", value)
			if _, err := Load(); err == nil {
				t.Fatal("invalid allowlist accepted")
			}
		})
	}
}
