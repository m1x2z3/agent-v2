package gitrepo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-v2/internal/store"
	"agent-v2/internal/testutil"
)

type repositorySource func(context.Context, string, string) (store.GitRepository, error)

func (f repositorySource) GetEnabledGitRepository(ctx context.Context, tenant, id string) (store.GitRepository, error) {
	return f(ctx, tenant, id)
}

type commitApproval func(string, string, string) bool

func (f commitApproval) IsApproved(tenant, repo, commit string) bool { return f(tenant, repo, commit) }

func readerRecord(t *testing.T, tenant, id string) store.GitRepository {
	t.Helper()
	dir := testutil.Repository(t, "首条合成提交", "第二条合成提交")
	metadata, err := ResolveDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store.GitRepository{RepositoryID: id, TenantID: tenant, Name: "Fixture", LocalPath: dir,
		DirectoryIdentity: metadata.Identity, Enabled: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}
}

func TestReaderIsolationApprovalAndNoCache(t *testing.T) {
	a := readerRecord(t, "team-a", "repo-a")
	b := readerRecord(t, "team-a", "repo-b")
	c := readerRecord(t, "team-b", "repo-c")
	records := map[string]store.GitRepository{a.RepositoryID: a, b.RepositoryID: b, c.RepositoryID: c}
	var mu sync.Mutex
	disabled, calls := false, 0
	source := repositorySource(func(_ context.Context, tenant, id string) (store.GitRepository, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		r, ok := records[id]
		if !ok || r.TenantID != tenant || disabled {
			return store.GitRepository{}, store.ErrGitRepositoryNotFound
		}
		return r, nil
	})
	access := commitApproval(func(tenant, repo, hash string) bool { return tenant == "team-a" && repo == "repo-a" })
	reader, err := NewReader(source, realClient(t), access, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	result, err := reader.ListRecentCommits(t.Context(), "team-a", "repo-a", 5)
	if err != nil || len(result.Commits) != 2 {
		t.Fatalf("合法查询失败: %v", err)
	}
	for _, pair := range [][2]string{{"team-a", "missing"}, {"team-a", "repo-c"}, {"team-b", "repo-a"}} {
		if result, err := reader.ListRecentCommits(t.Context(), pair[0], pair[1], 5); !errors.Is(err, ErrRepositoryUnavailable) || result.Commits != nil {
			t.Fatal("不存在和跨团队未统一拒绝")
		}
	}
	// 两个同团队仓库具有相同提交哈希，批准仍不能复用。
	if result, err := reader.ListRecentCommits(t.Context(), "team-a", "repo-b", 5); !errors.Is(err, ErrModelAccessNotApproved) || result.Commits != nil {
		t.Fatal("其他仓库复用了批准")
	}
	preview, err := reader.PreviewRecentCommits(t.Context(), "team-a", "repo-b", 5)
	if err != nil || preview.Commits[0].ID != result.Commits[0].ID {
		t.Fatal("预览没有绕开外发批准或夹具哈希不同")
	}
	reader.access = commitApproval(func(_, _, hash string) bool { return hash == result.Commits[0].ID })
	if partial, err := reader.ListRecentCommits(t.Context(), "team-a", "repo-a", 5); !errors.Is(err, ErrModelAccessNotApproved) || partial.Commits != nil {
		t.Fatal("部分批准没有整次拒绝")
	}
	mu.Lock()
	disabled = true
	mu.Unlock()
	if _, err := reader.PreviewRecentCommits(t.Context(), "team-a", "repo-a", 5); !errors.Is(err, ErrRepositoryUnavailable) {
		t.Fatal("Reader 缓存了停用前的记录")
	}
	mu.Lock()
	disabled = false
	mu.Unlock()
	var wg sync.WaitGroup
	for _, record := range []store.GitRepository{a, b, c} {
		wg.Add(1)
		go func(r store.GitRepository) {
			defer wg.Done()
			result, err := reader.PreviewRecentCommits(t.Context(), r.TenantID, r.RepositoryID, 1)
			if err != nil || result.RepositoryID != r.RepositoryID || len(result.Commits) != 1 {
				t.Error("并发查询串库")
			}
		}(record)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if calls != 11 {
		t.Fatalf("查库次数=%d，预期每次调用独立查询，共 11 次", calls)
	}
}

func TestReaderFailureBudgets(t *testing.T) {
	cause := errors.New("private-database-detail")
	for _, tc := range []struct {
		name   string
		source repositorySource
		want   error
	}{
		{"database", func(context.Context, string, string) (store.GitRepository, error) {
			return store.GitRepository{}, cause
		}, cause},
		{"local budget", func(ctx context.Context, _, _ string) (store.GitRepository, error) {
			<-ctx.Done()
			return store.GitRepository{}, ctx.Err()
		}, ErrGitReadTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewReader(tc.source, realClient(t), nil, 20*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.ListRecentCommits(t.Context(), "team", "repo", 5)
			if !errors.Is(err, tc.want) || got.Commits != nil || strings.Contains(err.Error(), "private-database") {
				t.Fatalf("错误分类或脱敏失败: %v", err)
			}
		})
	}
}

func TestReaderApprovalHonorsCancellationAndBudget(t *testing.T) {
	record := readerRecord(t, "team", "repo")
	source := repositorySource(func(context.Context, string, string) (store.GitRepository, error) { return record, nil })
	for _, mode := range []string{"cancel", "budget", "cancel-denied", "budget-denied"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			budget := 2 * time.Second
			approvalReached := false
			access := commitApproval(func(string, string, string) bool {
				approvalReached = true
				if strings.HasPrefix(mode, "cancel") {
					cancel()
				} else {
					time.Sleep(budget)
				}
				return !strings.HasSuffix(mode, "-denied")
			})
			r, err := NewReader(source, realClient(t), access, budget)
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.ListRecentCommits(ctx, "team", "repo", 1)
			// 确认超时发生在批准阶段，避免慢机器提前耗尽 Git 预算造成假通过。
			if !approvalReached {
				t.Fatal("未进入批准阶段，不能验证批准阶段的取消与预算")
			}
			want := ErrGitReadTimeout
			if strings.HasPrefix(mode, "cancel") {
				want = context.Canceled
			}
			if !errors.Is(err, want) || got.Commits != nil {
				t.Fatalf("批准阶段绕过预算/取消: %v", err)
			}
		})
	}
}
