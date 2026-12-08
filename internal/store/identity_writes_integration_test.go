package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func bootstrapIdentityFixture(t *testing.T, st *Store) {
	t.Helper()
	if err := st.BootstrapOwner(t.Context(), BootstrapOwnerParams{UserID: "owner", Username: "owner", PasswordHash: "synthetic-hash", TenantName: "Local"}); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationIdentityMaintenance(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	ctx := t.Context()
	if err := st.CreateUser(ctx, CreateUserParams{UserID: "early", Username: "early", PasswordHash: "hash"}); !errors.Is(err, ErrIdentityNotInitialized) {
		t.Fatal("初始化前维护未拒绝")
	}
	bootstrapIdentityFixture(t, st)
	if err := st.BootstrapOwner(ctx, BootstrapOwnerParams{UserID: "other", Username: "other", PasswordHash: "hash", TenantName: "Other"}); !errors.Is(err, ErrIdentityAlreadyInitialized) {
		t.Fatal("重复初始化未拒绝")
	}
	if _, err := st.GetUserByUsername(ctx, "other"); !errors.Is(err, ErrUserNotFound) {
		t.Fatal("重复初始化留下用户")
	}
	if err := st.CreateUser(ctx, CreateUserParams{UserID: "user", Username: "tester", PasswordHash: "hash"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser(ctx, CreateUserParams{UserID: "different", Username: "tester", PasswordHash: "hash"}); !errors.Is(err, ErrIdentityConflict) {
		t.Fatal("用户名冲突未分类")
	}
	if err := st.CreateTenant(ctx, CreateTenantParams{TenantID: "team", Name: "Team", CreatedBy: "owner"}); err != nil {
		t.Fatal(err)
	}
	members, err := st.ListUserMemberships(ctx, "owner")
	if err != nil || len(members) != 1 {
		t.Fatal("创建团队隐式添加了成员")
	}
	for _, role := range []MembershipRole{RoleViewer, RoleDeveloper, RoleMaintainer, RoleAdmin} {
		if err := st.SetMembership(ctx, "user", "team", role); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetUserIdentity(ctx, "user", "team")
		if err != nil || got.Membership == nil || got.Membership.Role != role {
			t.Fatal("角色没有生效")
		}
		var before, after time.Time
		if err := st.pool.QueryRow(ctx, `select updated_at from memberships where user_id='user' and tenant_id='team'`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if err := st.SetMembership(ctx, "user", "team", role); err != nil {
			t.Fatal(err)
		}
		if err := st.pool.QueryRow(ctx, `select updated_at from memberships where user_id='user' and tenant_id='team'`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if !before.Equal(after) {
			t.Fatal("重复角色更新了时间")
		}
	}
	for _, disabled := range []bool{true, false} {
		if err := st.SetUserDisabled(ctx, "user", disabled); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetUserIdentity(ctx, "user", "team")
		if err != nil || got.Disabled != disabled || got.Membership == nil {
			t.Fatal("状态更新破坏成员关系")
		}
		var before, after time.Time
		if err := st.pool.QueryRow(ctx, `select updated_at from users where id='user'`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if err := st.SetUserDisabled(ctx, "user", disabled); err != nil {
			t.Fatal(err)
		}
		if err := st.pool.QueryRow(ctx, `select updated_at from users where id='user'`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if !before.Equal(after) {
			t.Fatal("重复状态更新了时间")
		}
	}
	if err := st.RemoveMembership(ctx, "user", "team"); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveMembership(ctx, "user", "team"); !errors.Is(err, ErrMembershipNotFound) {
		t.Fatal("成员缺失未分类")
	}
	if err := st.RemoveMembership(ctx, "missing", "team"); !errors.Is(err, ErrUserNotFound) {
		t.Fatal("用户缺失未分类")
	}
	if err := st.SetMembership(ctx, "user", "missing", RoleAdmin); !errors.Is(err, ErrTenantNotFound) {
		t.Fatal("团队缺失未分类")
	}
	if err := st.SetUserDisabled(ctx, "missing", true); !errors.Is(err, ErrUserNotFound) {
		t.Fatal("状态维护用户缺失未分类")
	}
	if err := st.CreateTenant(ctx, CreateTenantParams{TenantID: "other", Name: "Other", CreatedBy: "missing"}); !errors.Is(err, ErrUserNotFound) {
		t.Fatal("创建者缺失未分类")
	}
	if err := st.CreateTenant(ctx, CreateTenantParams{TenantID: "team", Name: "Other", CreatedBy: "user"}); !errors.Is(err, ErrIdentityConflict) {
		t.Fatal("团队冲突未分类")
	}
	// 本阶段不设最后一个管理员保护，也不能因角色变更改写不可变创建者。
	if err := st.RemoveMembership(ctx, "owner", "local"); err != nil {
		t.Fatal(err)
	}
	var creator string
	if err := st.pool.QueryRow(ctx, `select created_by from tenants where id='local'`).Scan(&creator); err != nil || creator != "owner" {
		t.Fatal("创建者被改写")
	}
}

func TestIntegrationBootstrapConcurrentAndRollback(t *testing.T) {
	t.Run("concurrent", func(t *testing.T) {
		st, _ := newIntegrationStore(t)
		mustMigrate(t, st)
		start := make(chan struct{})
		results := make(chan error, 8)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				<-start
				results <- st.BootstrapOwner(t.Context(), BootstrapOwnerParams{UserID: fmt.Sprintf("owner-%d", i), Username: fmt.Sprintf("owner-%d", i), PasswordHash: "hash", TenantName: "Local"})
			})
		}
		close(start)
		wg.Wait()
		close(results)
		success := 0
		for err := range results {
			if err == nil {
				success++
			} else if !errors.Is(err, ErrIdentityAlreadyInitialized) {
				t.Fatal(err)
			}
		}
		if success != 1 {
			t.Fatal("初始化不止一个获胜者")
		}
		for _, table := range []string{"users", "tenants", "memberships"} {
			var count int
			if err := st.pool.QueryRow(t.Context(), "select count(*) from "+table).Scan(&count); err != nil || count != 1 {
				t.Fatal("初始化遗留多余行")
			}
		}
	})
	t.Run("rollback", func(t *testing.T) {
		st, _ := newIntegrationStore(t)
		mustMigrate(t, st)
		mustExec(t, st, `alter table memberships add constraint reject_fixture check (role <> 'admin')`)
		err := st.BootstrapOwner(t.Context(), BootstrapOwnerParams{UserID: "owner", Username: "owner", PasswordHash: "hash", TenantName: "Local"})
		if err == nil || errors.Is(err, ErrIdentityCommitUnknown) {
			t.Fatal("确定的写入失败错误分类不符")
		}
		for _, table := range []string{"users", "tenants", "memberships"} {
			var count int
			if err := st.pool.QueryRow(t.Context(), "select count(*) from "+table).Scan(&count); err != nil || count != 0 {
				t.Fatal("事务未完整回滚")
			}
		}
		mustExec(t, st, `alter table memberships drop constraint reject_fixture`)
		bootstrapIdentityFixture(t, st)
	})
}

func TestIntegrationIdentityWriteCancellationAndConcurrency(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	bootstrapIdentityFixture(t, st)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := st.SetUserDisabled(ctx, "owner", true); !errors.Is(err, context.Canceled) {
		t.Fatal("取消未保留")
	}
	holder, err := st.pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	tx, err := holder.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `lock table users in access exclusive mode`); err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	err = st.SetUserDisabled(waitCtx, "owner", true)
	waitCancel()
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrIdentityCommitUnknown) {
		t.Fatal("锁等待超时分类错误")
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			role := RoleViewer
			if i%2 == 0 {
				role = RoleDeveloper
			}
			if err := st.SetMembership(t.Context(), "owner", "local", role); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	got, err := st.GetUserIdentity(t.Context(), "owner", "local")
	if err != nil || got.Disabled || got.Membership == nil {
		t.Fatal("并发结束状态或回滚错误")
	}
}
