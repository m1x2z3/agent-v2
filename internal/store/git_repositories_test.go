package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func gitRegistrationFixture() GitRepositoryRegistration {
	return GitRepositoryRegistration{"repo-a", "team-a", "合成仓库", "/synthetic/repo-a", "1:2"}
}

func TestGitRepositoryValidationAndErrorSafety(t *testing.T) {
	valid := gitRegistrationFixture()
	if err := ValidateGitRepositoryRegistration(valid); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*GitRepositoryRegistration){
		"empty id":              func(p *GitRepositoryRegistration) { p.RepositoryID = "" },
		"uppercase":             func(p *GitRepositoryRegistration) { p.RepositoryID = "Repo" },
		"id length":             func(p *GitRepositoryRegistration) { p.RepositoryID = strings.Repeat("a", 65) },
		"tenant blank":          func(p *GitRepositoryRegistration) { p.TenantID = " \t" },
		"tenant wildcard":       func(p *GitRepositoryRegistration) { p.TenantID = "*" },
		"name control":          func(p *GitRepositoryRegistration) { p.Name = "private\nname" },
		"name length":           func(p *GitRepositoryRegistration) { p.Name = strings.Repeat("文", 201) },
		"path relative":         func(p *GitRepositoryRegistration) { p.LocalPath = "private/repo" },
		"path length":           func(p *GitRepositoryRegistration) { p.LocalPath = "/" + strings.Repeat("x", 2048) },
		"path utf8":             func(p *GitRepositoryRegistration) { p.LocalPath = "/" + string([]byte{255}) },
		"identity leading zero": func(p *GitRepositoryRegistration) { p.DirectoryIdentity = "01:2" },
		"identity overflow":     func(p *GitRepositoryRegistration) { p.DirectoryIdentity = "18446744073709551616:2" },
	} {
		t.Run(name, func(t *testing.T) {
			p := valid
			mutate(&p)
			err := ValidateGitRepositoryRegistration(p)
			if !errors.Is(err, ErrInvalidInput) || strings.Contains(err.Error(), "private") {
				t.Fatal("非法字段未拒绝或值泄露")
			}
		})
	}
	cause := errors.New("private-sql-detail")
	err := gitRepositoryOpError("query", cause)
	if !errors.Is(err, cause) || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "private-sql-detail") {
		t.Fatal("错误链或脱敏不正确")
	}
	st := &Store{timeout: time.Second}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := st.RegisterGitRepository(ctx, valid); !errors.Is(err, context.Canceled) {
		t.Fatal("登记取消丢失")
	}
	if err := st.SetGitRepositoryEnabled(ctx, "team-a", "repo-a", false); !errors.Is(err, context.Canceled) {
		t.Fatal("更新取消丢失")
	}
	if _, err := st.GetEnabledGitRepository(ctx, "team-a", "repo-a"); !errors.Is(err, context.Canceled) {
		t.Fatal("读取取消丢失")
	}
	if _, err := st.GetEnabledGitRepository(t.Context(), "team-a", "repo-a"); err == nil || errors.Is(err, ErrGitRepositoryNotFound) {
		t.Fatal("缺连接错误分类")
	}
}
