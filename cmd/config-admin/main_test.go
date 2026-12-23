package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-v2/internal/config"
	"agent-v2/internal/testutil"
)

const configManifestDigest = "0000000000000000000000000000000000000000000000000000000000000000"

type configAdminBrokenOutput struct {
	short bool
}

func (w configAdminBrokenOutput) Write(value []byte) (int, error) {
	if w.short {
		return len(value) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

func validManifestJSON() string {
	return `{
		"schema_version": 1,
		"prompts": [{"name": "analysis", "version": "v1", "digest": "` + configManifestDigest + `"}],
		"schemas": [{"name": "search_project_docs", "version": "v1", "digest": "` + configManifestDigest + `"}],
		"model": {"name": "deepseek-chat", "config_ref": "llm-default-v1", "digest": "` + configManifestDigest + `"},
		"tools": [{"name": "create_issue", "version": "v1", "digest": "` + configManifestDigest + `"}],
		"policies": [{"name": "execution-policy", "version": "v1", "digest": "` + configManifestDigest + `"}]
	}`
}

func TestConfigAdminArgumentsAndOutput(t *testing.T) {
	t.Setenv("DATABASE_URL", "invalid-private-dsn")
	for _, args := range [][]string{
		nil,
		{"unknown"},
		{"create"},
		{"create", "-manifest-file", "private-path", "-manifest-file", "other"},
		{"get"},
		{"get", "-version-id", "private-id"},
		{"get", "-version-id", "cfg_private"},
		{"list", "-limit", "0"},
		{"list", "-limit", "101"},
		{"list", "-limit", "bad"},
		{"list", "-limit", "1", "-limit", "2"},
		{"list", "private-positional"},
		{"-" + "private-secret"},
	} {
		var out, diagnostics bytes.Buffer
		if execute(t.Context(), args, &out, &diagnostics) == 0 ||
			out.Len() != 0 || diagnostics.Len() == 0 ||
			strings.Contains(diagnostics.String(), "private-") {
			t.Fatalf("参数未拒绝或泄露: %v", args)
		}
	}
	var help bytes.Buffer
	if err := run(t.Context(), []string{"-help"}, &help); err != nil || !strings.Contains(help.String(), "config-admin create") {
		t.Fatal("帮助输出失败")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"list"}, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal("取消未保留")
	}
	if err := writeText(configAdminBrokenOutput{short: true}, "created\n"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("短写未被识别")
	}
	if err := writeText(configAdminBrokenOutput{}, "created\n"); err == nil || !strings.Contains(err.Error(), "write output failed") {
		t.Fatal("断管错误分类错误")
	}
	if err := run(t.Context(), []string{"create", "-manifest-file", "missing.json"}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "cannot read manifest file") {
		t.Fatal("创建命令未在数据库连接前拒绝缺失文件")
	}
}

func TestConfigAdminReadManifestFile(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("manifest.json", []byte(validManifestJSON()), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := readManifestFile(t.Context(), "manifest.json")
	if err != nil || string(raw) != validManifestJSON() {
		t.Fatalf("读取 Manifest 失败: %v", err)
	}
	if err := os.WriteFile("large.json", bytes.Repeat([]byte("x"), maxManifestBytes+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readManifestFile(t.Context(), "large.json"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatal("超大 Manifest 未拒绝")
	}
}

func TestIntegrationConfigAdminLifecycle(t *testing.T) {
	st, observer := testutil.Database(t)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(validManifestJSON()), 0600); err != nil {
		t.Fatal(err)
	}
	_, canonical, expectedHash, err := config.ParseConfigManifest([]byte(validManifestJSON()))
	if err != nil {
		t.Fatal(err)
	}
	createArgs := []string{"create", "-manifest-file", manifestPath}
	if err := run(t.Context(), createArgs, io.Discard); err == nil {
		t.Fatal("缺少迁移时命令自行成功")
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}

	var created bytes.Buffer
	if err := run(t.Context(), createArgs, &created); err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}
	var createdValue configVersionOutput
	if err := json.Unmarshal(created.Bytes(), &createdValue); err != nil {
		t.Fatal(err)
	}
	if !validConfigVersionID(createdValue.VersionID) ||
		createdValue.Scope != configScope ||
		createdValue.ManifestHash != expectedHash ||
		createdValue.Manifest == nil {
		t.Fatalf("创建输出不符合契约: %s", created.String())
	}
	if string(createdValue.Manifest) != string(canonical) {
		t.Fatal("创建输出不是规范 Manifest")
	}
	if err := run(t.Context(), createArgs, io.Discard); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("重复摘要未分类: %v", err)
	}

	var got bytes.Buffer
	if err := run(t.Context(), []string{"get", "-version-id", createdValue.VersionID}, &got); err != nil {
		t.Fatalf("查询配置版本失败: %v", err)
	}
	var gotValue configVersionOutput
	if err := json.Unmarshal(got.Bytes(), &gotValue); err != nil || gotValue.VersionID != createdValue.VersionID {
		t.Fatalf("查询输出错误: %s", got.String())
	}

	var listed []configVersionSummaryOutput
	var list bytes.Buffer
	if err := run(t.Context(), []string{"list", "-limit", "1"}, &list); err != nil {
		t.Fatalf("列表配置版本失败: %v", err)
	}
	if err := json.Unmarshal(list.Bytes(), &listed); err != nil || len(listed) != 1 || listed[0].VersionID != createdValue.VersionID {
		t.Fatalf("列表输出错误: %s", list.String())
	}

	if err := run(t.Context(), []string{"get", "-version-id", createdValue.VersionID}, configAdminBrokenOutput{}); err == nil || !strings.Contains(err.Error(), "output failed") {
		t.Fatalf("读取输出失败未分类: %v", err)
	}
	secondManifestPath := filepath.Join(t.TempDir(), "manifest-second.json")
	secondManifest := strings.Replace(validManifestJSON(), `"name": "analysis"`, `"name": "analysis-v2"`, 1)
	if err := os.WriteFile(secondManifestPath, []byte(secondManifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"create", "-manifest-file", secondManifestPath}, configAdminBrokenOutput{}); err == nil || !strings.Contains(err.Error(), "committed") {
		t.Fatalf("提交后输出失败未分类: %v", err)
	}
	var count int
	if err := observer.QueryRow(t.Context(), "select count(*) from config_versions").Scan(&count); err != nil || count != 2 {
		t.Fatalf("输出失败导致记录异常: count=%d err=%v", count, err)
	}
	if err := run(t.Context(), []string{"get", "-version-id", "cfg_00000000000000000000000000000000"}, io.Discard); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("不存在版本未分类: %v", err)
	}
}
