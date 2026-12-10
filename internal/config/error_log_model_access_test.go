package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func logApprovalJSON(tenant, id, hash string) string {
	raw, _ := json.Marshal([]ErrorLogModelAccessApproval{{TenantID: tenant, LogID: id, ContentHash: hash}})
	return string(raw)
}

func TestErrorLogConfigurationSourcesAndLimits(t *testing.T) {
	hash := strings.Repeat("a", 64)
	raw := logApprovalJSON(" team ", "LOG-1", hash)
	for _, source := range []string{"dotenv", "environment", "clear", "absent"} {
		t.Run(source, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			if source != "absent" {
				value := raw
				if source == "clear" || source == "environment" {
					value = "invalid-private"
				}
				writeDotenv(t, dir, fmt.Sprintf("ERROR_LOG_MODEL_ACCESS_ALLOWLIST=%q\nERROR_LOG_SEARCH_TIMEOUT=2s\n", value))
			}
			if source == "environment" {
				t.Setenv(envErrorLogModelAccess, raw)
				t.Setenv(envErrorLogSearchTimeout, "3s")
			}
			if source == "clear" {
				t.Setenv(envErrorLogModelAccess, "")
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			want := source == "dotenv" || source == "environment"
			if cfg.ErrorLogModelAccessAllowlist.IsApproved(" team ", "LOG-1", hash) != want {
				t.Fatal("precedence wrong")
			}
			budget := 2 * time.Second
			if source == "environment" {
				budget = 3 * time.Second
			}
			if source == "absent" {
				budget = 5 * time.Second
			}
			if cfg.ErrorLogSearchTimeout != budget {
				t.Fatal("budget precedence wrong")
			}
			for _, tenant := range []string{"team", "other"} {
				if cfg.ErrorLogModelAccessAllowlist.IsApproved(tenant, "LOG-1", hash) {
					t.Fatal("cross-team approval")
				}
			}
			if strings.Contains(fmt.Sprintf("%v %+v %#v", cfg.ErrorLogModelAccessAllowlist, cfg.ErrorLogModelAccessAllowlist, cfg.ErrorLogModelAccessAllowlist), hash) {
				t.Fatal("approval exposed")
			}
		})
	}
	useTempWorkdir(t)
	clearConfigEnv(t)
	entries := make([]ErrorLogModelAccessApproval, 2049)
	for i := range entries {
		entries[i] = ErrorLogModelAccessApproval{TenantID: fmt.Sprintf("t%d", i/500), LogID: fmt.Sprintf("L%d", i%500), ContentHash: hash}
	}
	for _, n := range []int{1000, 2048} {
		encoded, _ := json.Marshal(entries[:n])
		t.Setenv(envErrorLogModelAccess, string(encoded))
		list, err := errorLogModelAccessValue(nil)
		if err != nil || len(list.entries) != n {
			t.Fatalf("%d entries rejected", n)
		}
		var wg sync.WaitGroup
		for _, v := range entries[:n] {
			wg.Add(1)
			go func(v ErrorLogModelAccessApproval) {
				defer wg.Done()
				if !list.IsApproved(v.TenantID, v.LogID, v.ContentHash) {
					t.Error("missing approval")
				}
			}(v)
		}
		wg.Wait()
	}
	many, _ := json.Marshal(entries)
	for name, value := range map[string]string{
		"null": "null", "object": "{}", "null entry": "[null]", "trailing": raw + "[]",
		"unknown":         strings.Replace(raw, `"tenant_id"`, `"extra":"private-marker","tenant_id"`, 1),
		"duplicate field": strings.Replace(raw, `"tenant_id"`, `"tenant_id":"other","tenant_id"`, 1),
		"case":            strings.Replace(raw, `"tenant_id"`, `"Tenant_ID"`, 1),
		"duplicate pair":  raw[:len(raw)-1] + "," + raw[1:],
		"wildcard":        logApprovalJSON("*", "LOG-1", hash), "blank": logApprovalJSON(" ", "LOG-1", hash),
		"nul": logApprovalJSON("t\x00x", "LOG-1", hash), "id": logApprovalJSON("t", "../bad", hash),
		"missing": `[{"tenant_id":"private-marker"}]`, "type": strings.Replace(raw, `"LOG-1"`, `123`, 1),
		"upper hash": logApprovalJSON("t", "LOG-1", strings.Repeat("A", 64)),
		"short hash": logApprovalJSON("t", "LOG-1", "abc"),
		"utf8":       string([]byte{'[', 255, ']'}), "count": string(many),
		"bytes": strings.Repeat(" ", (256<<10)+1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envErrorLogModelAccess, value)
			cfg, err := Load()
			if err == nil || cfg != (Config{}) {
				t.Fatal("invalid configuration partially accepted")
			}
			if strings.Contains(err.Error(), "private-marker") {
				t.Fatal("raw configuration exposed")
			}
		})
	}
	// 空白也计入原始字节上限，恰好 256 KiB 的合法配置仍可加载。
	exact := raw + strings.Repeat(" ", (256<<10)-len(raw))
	t.Setenv(envErrorLogModelAccess, exact)
	if _, err := errorLogModelAccessValue(nil); err != nil {
		t.Fatal("exact byte limit rejected")
	}
	for _, value := range []string{"0s", "-1s", "nonsense"} {
		t.Setenv(envErrorLogSearchTimeout, value)
		if _, err := Load(); err == nil {
			t.Fatal("invalid budget accepted")
		}
	}
}

func TestErrorLogEnvExample(t *testing.T) {
	unsetEnv(t, envErrorLogSearchTimeout)
	unsetEnv(t, envErrorLogModelAccess)
	values, err := readDotenv("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	if values[envErrorLogSearchTimeout] != "5s" || values[envErrorLogModelAccess] != "[]" {
		t.Fatal("missing defaults")
	}
	timeout, err := errorLogSearchTimeoutValue(values)
	if err != nil || timeout != 5*time.Second {
		t.Fatal("example timeout invalid")
	}
	list, err := errorLogModelAccessValue(values)
	if err != nil || list.IsApproved("team", "LOG-1", "hash") {
		t.Fatal("example approved data")
	}
}
