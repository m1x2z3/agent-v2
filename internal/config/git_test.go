package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func gitApprovalJSON(tenant, repo, hash string) string {
	raw, _ := json.Marshal([]GitModelAccessApproval{{TenantID: tenant, RepositoryID: repo, CommitID: hash}})
	return string(raw)
}

func TestGitRuntimeConfig(t *testing.T) {
	useTempWorkdir(t)
	clearConfigEnv(t)
	for _, key := range legacyGitRepositoryKeys {
		t.Setenv(key, "")
	}
	t.Setenv(envGitReadTimeout, "")
	if got, err := gitReadTimeoutValue(nil); err != nil || got != 5*time.Second {
		t.Fatalf("默认预算: %v %v", got, err)
	}
	for _, raw := range []string{"0s", "-1s", "private-invalid"} {
		t.Setenv(envGitReadTimeout, raw)
		if _, err := gitReadTimeoutValue(nil); err == nil {
			t.Fatal("非法预算未拒绝")
		}
	}
	t.Setenv(envGitReadTimeout, "3s")
	if got, err := gitReadTimeoutValue(map[string]string{envGitReadTimeout: "9s"}); err != nil || got != 3*time.Second {
		t.Fatal("环境覆盖失败")
	}
	for _, key := range legacyGitRepositoryKeys {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "private-path-value")
			_, err := gitReadTimeoutValue(nil)
			if err == nil || !strings.Contains(err.Error(), "git-repositories-admin") || strings.Contains(err.Error(), "private-path-value") {
				t.Fatal("旧键未拒绝或原值泄露")
			}
			t.Setenv(key, "")
			if _, err := gitReadTimeoutValue(map[string]string{key: "private-dotenv"}); err != nil {
				t.Fatal("显式清空未覆盖文件")
			}
		})
	}
}

func TestGitAllowlistSourcesAndIsolation(t *testing.T) {
	hash := strings.Repeat("a", 40)
	for _, source := range []string{"file", "env", "clear", "absent"} {
		t.Run(source, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			t.Setenv(envGitModelAccessAllowlist, "")
			if err := os.Unsetenv(envGitModelAccessAllowlist); err != nil {
				t.Fatal(err)
			}
			raw := gitApprovalJSON(" team ", "app-api", hash)
			if source != "absent" {
				writeDotenv(t, dir, fmt.Sprintf("GIT_MODEL_ACCESS_ALLOWLIST=%q\n", raw))
			}
			if source == "env" {
				t.Setenv(envGitModelAccessAllowlist, raw)
			} else if source == "clear" {
				t.Setenv(envGitModelAccessAllowlist, "")
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			list := cfg.GitModelAccessAllowlist
			if list.IsApproved(" team ", "app-api", hash) != (source == "file" || source == "env") {
				t.Fatal("批准来源错误")
			}
			if list == nil {
				return
			}
			for _, tuple := range [][3]string{{"team", "app-api", hash}, {"other", "app-api", hash}, {" team ", "app-web", hash}, {" team ", "app-api", strings.Repeat("b", 40)}} {
				if list.IsApproved(tuple[0], tuple[1], tuple[2]) {
					t.Fatal("三元组隔离失效")
				}
			}
			copy := list.ForRepository(" team ", "app-api")
			copy[0].CommitID = "changed"
			if !list.IsApproved(" team ", "app-api", hash) {
				t.Fatal("返回值修改了内部批准")
			}
			if strings.Contains(fmt.Sprintf("%v %+v %#v", list, list, copy[0]), hash) {
				t.Fatal("格式化泄露批准数据")
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 100 {
						if !list.IsApproved(" team ", "app-api", hash) {
							t.Error("并发读取丢失批准")
						}
						list.ForRepository(" team ", "app-api")
					}
				}()
			}
			wg.Wait()
		})
	}
}

func TestGitAllowlistRejectsMalformedConfig(t *testing.T) {
	valid := gitApprovalJSON("team", "app-api", strings.Repeat("a", 40))
	entries := make([]GitModelAccessApproval, 257)
	for i := range entries {
		entries[i] = GitModelAccessApproval{"team", fmt.Sprintf("repo-%d", i), strings.Repeat("a", 40)}
	}
	many, _ := json.Marshal(entries)
	for name, raw := range map[string]string{
		"null": "null", "object": "{}", "null item": "[null]", "trailing": valid + "{}",
		"duplicate":       valid[:len(valid)-1] + "," + valid[1:],
		"duplicate field": strings.Replace(valid, `"tenant_id"`, `"tenant_id":"other","tenant_id"`, 1),
		"unknown":         strings.Replace(valid, `"tenant_id"`, `"private-extra":0,"tenant_id"`, 1),
		"wrong case":      strings.Replace(valid, `"tenant_id"`, `"Tenant_ID"`, 1),
		"missing":         `[{"tenant_id":"team"}]`, "type": `[{"tenant_id":1}]`,
		"repo case":  gitApprovalJSON("team", "APP", strings.Repeat("a", 40)),
		"repo long":  gitApprovalJSON("team", strings.Repeat("a", 65), strings.Repeat("a", 40)),
		"tenant nul": gitApprovalJSON("team\x00", "app", strings.Repeat("a", 40)),
		"wildcard":   gitApprovalJSON("*", "app", strings.Repeat("a", 40)),
		"hash":       gitApprovalJSON("team", "app", strings.Repeat("A", 40)),
		"utf8":       string([]byte{'[', 255, ']'}), "bytes": strings.Repeat(" ", 65537),
		"entries": string(many), "partial": valid[:len(valid)-1] + `,{}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envGitModelAccessAllowlist, raw)
			list, err := gitModelAccessAllowlistValue(nil)
			if err == nil || list != nil || strings.Contains(err.Error(), "private-extra") {
				t.Fatal("非法配置部分通过或泄露值")
			}
		})
	}
	raw, _ := json.Marshal(entries[:256])
	t.Setenv(envGitModelAccessAllowlist, string(raw))
	list, err := gitModelAccessAllowlistValue(nil)
	if err != nil || !list.IsApproved("team", "repo-255", strings.Repeat("a", 40)) {
		t.Fatal("合法上限被拒绝")
	}
}
