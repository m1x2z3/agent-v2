package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func configDigest(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func validConfigManifest() ConfigManifest {
	return ConfigManifest{
		SchemaVersion: ConfigManifestSchemaVersion,
		Prompts: []ConfigReference{
			{Name: "answer", Version: "v1", Digest: configDigest("answer")},
			{Name: "analysis", Version: "v1", Digest: configDigest("analysis")},
		},
		Schemas: []ConfigReference{
			{Name: "search_project_docs", Version: "v1", Digest: configDigest("schema")},
		},
		Model: ConfigModelReference{
			Name: "deepseek-chat", ConfigRef: "llm-default-v1", Digest: configDigest("model"),
		},
		Tools: []ConfigReference{
			{Name: "search_project_docs", Version: "v1", Digest: configDigest("tool")},
		},
		Policies: []ConfigReference{
			{Name: "execution-policy", Version: "v1", Digest: configDigest("policy")},
		},
	}
}

func TestParseConfigManifestCanonicalizesReferences(t *testing.T) {
	raw := `{
		"schema_version":1,
		"prompts":[
			{"name":"answer","version":"v1","digest":"` + configDigest("answer") + `"},
			{"name":"analysis","version":"v1","digest":"` + configDigest("analysis") + `"}
		],
		"schemas":[{"name":"search_project_docs","version":"v1","digest":"` + configDigest("schema") + `"}],
		"model":{"name":"deepseek-chat","config_ref":"llm-default-v1","digest":"` + configDigest("model") + `"},
		"tools":[{"name":"search_project_docs","version":"v1","digest":"` + configDigest("tool") + `"}],
		"policies":[{"name":"execution-policy","version":"v1","digest":"` + configDigest("policy") + `"}]
	}`

	manifest, canonical, digest, err := ParseConfigManifest([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfigManifest() error = %v", err)
	}
	if manifest.Prompts[0].Name != "analysis" || manifest.Prompts[1].Name != "answer" {
		t.Fatalf("prompts were not sorted: %+v", manifest.Prompts)
	}
	if string(canonical) != `{"schema_version":1,"prompts":[{"name":"analysis","version":"v1","digest":"`+
		configDigest("analysis")+`"},{"name":"answer","version":"v1","digest":"`+
		configDigest("answer")+`"}],"schemas":[{"name":"search_project_docs","version":"v1","digest":"`+
		configDigest("schema")+`"}],"model":{"name":"deepseek-chat","config_ref":"llm-default-v1","digest":"`+
		configDigest("model")+`"},"tools":[{"name":"search_project_docs","version":"v1","digest":"`+
		configDigest("tool")+`"}],"policies":[{"name":"execution-policy","version":"v1","digest":"`+
		configDigest("policy")+`"}]}` {
		t.Fatalf("canonical manifest = %s", canonical)
	}
	if digest != configDigest(string(canonical)) {
		t.Fatalf("manifest digest = %q, want digest of canonical bytes", digest)
	}
}

func TestParseConfigManifestRejectsInvalidInput(t *testing.T) {
	valid := validConfigManifest()
	validJSON, err := jsonMarshalConfigManifest(valid)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		raw  string
	}{
		{name: "unknown field", raw: strings.TrimSuffix(string(validJSON), "}") + `,"secret":"private"}`},
		{name: "trailing value", raw: string(validJSON) + `{}`},
		{name: "duplicate field", raw: strings.Replace(string(validJSON), `"schema_version":1`, `"schema_version":1,"schema_version":1`, 1)},
		{name: "unsupported version", raw: strings.Replace(string(validJSON), `"schema_version":1`, `"schema_version":2`, 1)},
		{name: "duplicate prompt", raw: strings.Replace(string(validJSON), `],"schemas"`, `,{"name":"answer","version":"v2","digest":"`+configDigest("other")+`"}],"schemas"`, 1)},
		{name: "invalid digest", raw: strings.Replace(string(validJSON), configDigest("model"), strings.Repeat("A", 64), 1)},
		{name: "prompt body as name", raw: strings.Replace(string(validJSON), `"answer"`, `"private prompt body"`, 1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := ParseConfigManifest([]byte(tc.raw)); err == nil {
				t.Fatal("ParseConfigManifest() error = nil, want validation error")
			}
		})
	}
}

func TestNormalizeConfigManifestCopiesAndHashesStably(t *testing.T) {
	original := validConfigManifest()
	first, canonical, digest, err := ParseConfigManifest(mustJSONConfigManifest(t, original))
	if err != nil {
		t.Fatal(err)
	}
	original.Prompts[0].Name = "changed"
	if first.Prompts[0].Name == "changed" {
		t.Fatal("normalized manifest aliases input slices")
	}

	reordered := validConfigManifest()
	reordered.Prompts[0], reordered.Prompts[1] = reordered.Prompts[1], reordered.Prompts[0]
	_, otherCanonical, otherDigest, err := ParseConfigManifest(mustJSONConfigManifest(t, reordered))
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != string(otherCanonical) || digest != otherDigest {
		t.Fatal("reference order changed canonical bytes or digest")
	}
}

func TestConfigManifestFormattingIsRedacted(t *testing.T) {
	manifest := validConfigManifest()
	formatted := manifest.String() + manifest.GoString()
	if strings.Contains(formatted, "deepseek-chat") || strings.Contains(formatted, "execution-policy") {
		t.Fatalf("manifest formatting leaked configuration references: %s", formatted)
	}
}

func jsonMarshalConfigManifest(manifest ConfigManifest) ([]byte, error) {
	return json.Marshal(manifest)
}

func mustJSONConfigManifest(t *testing.T, manifest ConfigManifest) []byte {
	t.Helper()
	raw, err := jsonMarshalConfigManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
