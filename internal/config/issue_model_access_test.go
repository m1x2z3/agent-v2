package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func issueApprovalJSON(tenant, id, hash string) string {
	raw, _ := json.Marshal([]IssueModelAccessVersion{{TenantID: tenant, IssueID: id, ContentHash: hash}})
	return string(raw)
}

func TestIssueAllowlistSourcesAndIsolation(t *testing.T) {
	hash := strings.Repeat("a", 64)
	raw := issueApprovalJSON(" team ", "ISSUE-001", hash)
	for _, source := range []string{"dotenv", "environment", "clear", "absent"} {
		t.Run(source, func(t *testing.T) {
			dir := useTempWorkdir(t)
			clearConfigEnv(t)
			if source != "absent" {
				dotenv := raw
				if source == "environment" || source == "clear" {
					dotenv = "invalid-private-dotenv"
				}
				writeDotenv(t, dir, fmt.Sprintf("ISSUE_MODEL_ACCESS_ALLOWLIST=%q\n", dotenv))
			}
			switch source {
			case "environment":
				t.Setenv(envIssueModelAccessAllowlist, raw)
			case "clear":
				t.Setenv(envIssueModelAccessAllowlist, "")
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			list := cfg.IssueModelAccessAllowlist
			want := source == "dotenv" || source == "environment"
			if list.IsApproved(" team ", "ISSUE-001", hash) != want {
				t.Fatal("configuration precedence wrong")
			}
			if !want {
				return
			}
			for _, triple := range [][3]string{{"team", "ISSUE-001", hash}, {"other", "ISSUE-001", hash}, {" team ", "issue-001", hash}, {" team ", "ISSUE-001", strings.Repeat("b", 64)}} {
				if list.IsApproved(triple[0], triple[1], triple[2]) {
					t.Fatal("approval boundary crossed")
				}
			}
			copy := list.ForTenant(" team ")
			copy[0].ContentHash = strings.Repeat("b", 64)
			if !list.IsApproved(" team ", "ISSUE-001", hash) || len(list.ForTenant("other")) != 0 {
				t.Fatal("mutable or cross-team entries")
			}
			for _, v := range []any{list, list.ForTenant(" team ")[0]} {
				if strings.Contains(fmt.Sprintf("%v %+v %#v", v, v, v), hash) {
					t.Fatal("formatting leaked approval data")
				}
			}
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < 100; j++ {
						list.IsApproved(" team ", "ISSUE-001", hash)
						list.ForTenant(" team ")
					}
				}()
			}
			wg.Wait()
		})
	}
}

func TestIssueAllowlistRejectsWholeInvalidConfig(t *testing.T) {
	hash := strings.Repeat("a", 64)
	valid := issueApprovalJSON("team", "ISSUE-001", hash)
	entries := make([]IssueModelAccessVersion, 257)
	for i := range entries {
		entries[i] = IssueModelAccessVersion{TenantID: "team", IssueID: fmt.Sprintf("ISSUE-%03d", i), ContentHash: hash}
	}
	many, _ := json.Marshal(entries)
	for name, raw := range map[string]string{
		"invalid": "private-invalid-json", "null": "null", "object": "{}", "scalar entry": "[null]", "trailing": valid + "[]",
		"unknown":        strings.Replace(valid, `"tenant_id"`, `"extra":"private-marker","tenant_id"`, 1),
		"case":           strings.Replace(valid, `"tenant_id"`, `"Tenant_ID"`, 1),
		"duplicate key":  strings.Replace(valid, `"tenant_id"`, `"tenant_id":"other","tenant_id"`, 1),
		"duplicate pair": valid[:len(valid)-1] + "," + valid[1:],
		"wildcard":       issueApprovalJSON("*", "ISSUE-001", hash),
		"blank":          issueApprovalJSON(" \t", "ISSUE-001", hash),
		"nul":            issueApprovalJSON("team\x00private", "ISSUE-001", hash),
		"id slash":       issueApprovalJSON("team", "private/id", hash),
		"id long":        issueApprovalJSON("team", strings.Repeat("x", 65), hash),
		"id missing":     issueApprovalJSON("team", "", hash),
		"hash upper":     issueApprovalJSON("team", "ISSUE-001", strings.Repeat("A", 64)),
		"hash short":     issueApprovalJSON("team", "ISSUE-001", "abc"),
		"invalid utf8":   string([]byte{'[', 255, ']'}),
		"oversized":      strings.Repeat(" ", 65537),
		"too many":       string(many),
		"wrong type":     strings.Replace(valid, `"ISSUE-001"`, `123`, 1),
		"partial valid":  valid[:len(valid)-1] + `,{"tenant_id":"private-marker"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			useTempWorkdir(t)
			clearConfigEnv(t)
			t.Setenv(envIssueModelAccessAllowlist, raw)
			cfg, err := Load()
			if err == nil || cfg != (Config{}) {
				t.Fatal("invalid input partially accepted")
			}
			if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-marker") {
				t.Fatal("raw input leaked")
			}
		})
	}
	// 数量边界必须可用，不能仅证明超限会失败。
	raw, _ := json.Marshal(entries[:256])
	t.Setenv(envIssueModelAccessAllowlist, string(raw))
	list, err := issueModelAccessAllowlistValue(nil)
	if err != nil || len(list.ForTenant("team")) != 256 {
		t.Fatal("256-entry limit rejected")
	}
}
