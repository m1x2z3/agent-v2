package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/gitrepo"
	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

type commitSource func(context.Context, string, string) (store.GitRepository, error)

func (f commitSource) GetEnabledGitRepository(ctx context.Context, tenant, id string) (store.GitRepository, error) {
	return f(ctx, tenant, id)
}

type commitAccess bool

func (a commitAccess) IsApproved(string, string, string) bool { return bool(a) }

func commitExecutor(t *testing.T, source commitSource, approved bool, identity IdentityRechecker) *Executor {
	t.Helper()
	c, err := gitrepo.NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gitrepo.NewReader(source, c, commitAccess(approved), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return NewExecutor(nil, identity, nil, reader, nil)
}

func TestCommitToolArgumentsAndRecheck(t *testing.T) {
	queries := 0
	source := commitSource(func(context.Context, string, string) (store.GitRepository, error) {
		queries++
		return store.GitRepository{}, store.ErrGitRepositoryNotFound
	})
	executor := commitExecutor(t, source, true, testRechecker{})
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"repository_id":null}`, `{"repository_id":1}`,
		`{"repository_id":"Repo"}`, `{"repository_id":"../private"}`, `{"repository_id":"repo","limit":null}`,
		`{"repository_id":"repo","limit":0}`, `{"repository_id":"repo","limit":21}`, `{"repository_id":"repo","limit":1.5}`,
		`{"repository_id":"repo","limit":"5"}`, `{"repository_id":"repo","tenant_id":"other"}`,
		`{"repository_id":"repo","path":"private-path"}`, `{"repository_id":"repo","repository_id":"other"}`,
		`{"Repository_ID":"repo"}`, `{"repository_id":"repo"}{}`, strings.Repeat(" ", 8193), string([]byte{'{', 255, '}'}),
	} {
		result, err := executor.Invoke(authedContext(), NameListRecentCommits, json.RawMessage(raw))
		if !errors.Is(err, ErrInvalidArguments) || result.Output != nil || queries != 0 {
			t.Fatalf("非法参数触发读取: %v", err)
		}
		if strings.Contains(err.Error(), "private-path") {
			t.Fatal("参数泄露")
		}
	}
	for _, tc := range []struct {
		identity IdentityRechecker
		want     error
	}{
		{viewerRechecker{}, auth.ErrPermissionDenied}, {deniedRechecker{}, auth.ErrTenantAccessDenied}, {nil, auth.ErrUnauthenticated},
	} {
		_, err := commitExecutor(t, source, true, tc.identity).Invoke(authedContext(), NameListRecentCommits, json.RawMessage(`{"repository_id":"repo"}`))
		if !errors.Is(err, tc.want) || queries != 0 {
			t.Fatal("拒绝身份仍读仓库")
		}
	}
	without := NewExecutor(nil, testRechecker{}, nil, nil, nil)
	if _, err := without.Invoke(authedContext(), NameListRecentCommits, json.RawMessage(`{}`)); !errors.Is(err, ErrUnknownTool) {
		t.Fatal("未装配工具可调用")
	}
	defs := executor.Definitions()
	if len(defs) != 2 || defs[1].Name != NameListRecentCommits {
		t.Fatal("目录未公布 Git 工具")
	}
	defs[1].Name = "mutated"
	if executor.Definitions()[1].Name != NameListRecentCommits {
		t.Fatal("工具目录可被外部修改")
	}
}

func TestCommitToolOutputAndFailures(t *testing.T) {
	// 20 条各 512 字节的标题触发最坏 JSON 转义膨胀，仍必须完整且有界。
	subjects := make([]string, 20)
	for i := range subjects {
		subjects[i] = strings.Repeat("<", 512)
	}
	dir := testutil.Repository(t, subjects...)
	meta, err := gitrepo.ResolveDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := store.GitRepository{RepositoryID: "repo", TenantID: "local", LocalPath: dir, DirectoryIdentity: meta.Identity, Enabled: true}
	for _, tc := range []struct {
		name        string
		approved    bool
		dbErr, want error
	}{
		{"success", true, nil, nil}, {"unapproved", false, nil, gitrepo.ErrModelAccessNotApproved},
		{"unavailable", true, store.ErrGitRepositoryNotFound, gitrepo.ErrRepositoryUnavailable},
		{"database", true, errors.New("private-db-detail"), ErrCommitLookupFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			source := commitSource(func(_ context.Context, tenant, id string) (store.GitRepository, error) {
				calls++
				if tenant != "local" || id != "repo" {
					t.Fatal("非可信仓库参数")
				}
				return record, tc.dbErr
			})
			ex := commitExecutor(t, source, tc.approved, testRechecker{})
			result, err := ex.Invoke(authedContext(), NameListRecentCommits, json.RawMessage(`{"repository_id":"repo","limit":20}`))
			if !errors.Is(err, tc.want) || calls != 1 {
				t.Fatalf("错误分类: %v", err)
			}
			if err != nil {
				if result.Output != nil || strings.Contains(err.Error(), "private-db-detail") {
					t.Fatal("错误结果泄露")
				}
				// 无记录按契约转换为统一权限拒绝；只有真实故障需要保留底层诊断链。
				if tc.dbErr != nil && !errors.Is(tc.dbErr, store.ErrGitRepositoryNotFound) && !errors.Is(err, tc.dbErr) {
					t.Fatal("底层错误链丢失")
				}
				return
			}
			var out commitToolOutput
			if err := json.Unmarshal(result.Output, &out); err != nil || out.RepositoryID != "repo" || out.SchemaVersion != 1 || out.DataSource != "local_git" || out.Branch != "main" || len(out.Commits) != 20 {
				t.Fatal("输出契约错误")
			}
			if len(result.Output) > maxCommitToolOutputBytes || out.Commits[0].Subject != subjects[0] {
				t.Fatal("输出被截断或超限")
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(result.Output, &fields); err != nil || len(fields) != 5 {
				t.Fatal("结果含额外字段")
			}
			result, err = ex.Invoke(authedContext(), NameListRecentCommits, json.RawMessage(`{"repository_id":"repo"}`))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(result.Output, &out); err != nil || len(out.Commits) != 5 {
				t.Fatal("默认数量错误")
			}
		})
	}
}
