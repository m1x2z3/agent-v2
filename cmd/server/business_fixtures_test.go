package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/store"
)

// 每个隔离 schema 通过真实密码/JWT 登录；重启后继续使用同一账号，不绕过业务认证。
func newAuthorizedRestartAPI(t *testing.T, address string, fixtures *store.Store) *restartAPI {
	t.Helper()
	if _, err := fixtures.GetUserByUsername(t.Context(), "business-owner"); errors.Is(err, store.ErrUserNotFound) {
		hash, err := auth.HashPassword(authenticationTestPassword)
		if err != nil {
			t.Fatal(err)
		}
		if err := fixtures.BootstrapOwner(t.Context(), store.BootstrapOwnerParams{
			UserID: "user-1", Username: "business-owner", PasswordHash: hash, TenantName: "Fixture team",
		}); err != nil {
			t.Fatal("初始化业务验收身份失败")
		}
	} else if err != nil {
		t.Fatal("读取业务验收身份失败")
	}
	result := authenticationRequest(t, address, http.MethodPost, "/auth/login", "", map[string]string{
		"username": "business-owner", "password": authenticationTestPassword, "tenant_id": "local",
	}, 200)
	token, ok := result["access_token"].(string)
	if !ok || token == "" {
		t.Fatal("业务验收登录未返回 Token")
	}
	api := newRestartAPI(t, address)
	api.token = token
	return api
}

type approvedFixture struct {
	TenantID   string `json:"tenant_id"`
	DocumentID string `json:"document_id"`
	VersionID  string `json:"version_id"`
}

// 在启动前精确批准合成夹具的版本，允许先测空库，再导入相同版本。
// 不读取实际配置、不使用通配符，也不批准所有数据库记录。
func fixtureModelAccess(t *testing.T, cfg embedding.Config, sources map[string]string) string {
	t.Helper()
	approved := make([]approvedFixture, 0, len(sources))
	for id, source := range sources {
		sum := sha256.Sum256([]byte(source))
		version, err := (store.DocumentVersionKey{
			FileHash: hex.EncodeToString(sum[:]), Format: document.FormatMarkdown, ChunkingStrategy: document.ChunkingStrategy,
			EmbeddingModel: cfg.Model, EmbeddingDigest: cfg.Digest, EmbeddingDimensions: cfg.Dimensions,
		}).ID()
		if err != nil {
			t.Fatal(err)
		}
		approved = append(approved, approvedFixture{"local", id, version})
	}
	return fixtureModelAccessEntries(t, approved)
}

func fixtureModelAccessEntries(t *testing.T, approved []approvedFixture) string {
	t.Helper()
	raw, err := json.Marshal(approved)
	if err != nil {
		t.Fatal(err)
	}
	return "DOCUMENT_MODEL_ACCESS_ALLOWLIST=" + string(raw)
}

func qualityModelAccess(t *testing.T, data qualityDataset) string {
	t.Helper()
	approved := make([]approvedFixture, 0, len(data.Manifest.Documents))
	for _, doc := range data.Manifest.Documents {
		approved = append(approved, approvedFixture{"local", doc.ID, doc.VersionID})
	}
	return fixtureModelAccessEntries(t, approved)
}
