package store

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestIntegrationIdentityReads(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	mustExec(t, st, `insert into users(id,username,password_hash) values ('alone','alone','fixture-hash')`)
	before := documentSearchSnapshot(t, st)
	ctx := t.Context()
	user, err := st.GetUserByUsername(ctx, "member")
	if err != nil || user != (UserCredentials{ID: "member", Username: "member", PasswordHash: "fixture-hash"}) {
		t.Fatal("credential read differs from stored values")
	}
	memberships, err := st.ListUserMemberships(ctx, "member")
	want := []Membership{{"local", "本地团队", RoleViewer}, {"other", "另一个团队", RoleDeveloper}}
	if err != nil || !reflect.DeepEqual(memberships, want) {
		t.Fatal("membership list has wrong order, role or team")
	}
	for _, member := range want {
		got, err := st.GetUserIdentity(ctx, "member", member.TenantID)
		if err != nil || got.UserID != user.ID || got.Username != user.Username ||
			got.Disabled || got.Membership == nil || *got.Membership != member {
			t.Fatal("identity does not match requested membership")
		}
	}
	for _, id := range []string{"missing", " member ", "' or true --"} {
		if _, err := st.ListUserMemberships(ctx, id); !errors.Is(err, ErrUserNotFound) {
			t.Fatal("absent/exact-match user must not return another user's teams")
		}
		if got, err := st.GetUserIdentity(ctx, id, "local"); !errors.Is(err, ErrUserNotFound) || got != (UserIdentity{}) {
			t.Fatal("absent user must not return an identity")
		}
	}
	for _, username := range []string{"missing", "a'or'1'='1"} {
		if got, err := st.GetUserByUsername(ctx, username); !errors.Is(err, ErrUserNotFound) || got != (UserCredentials{}) {
			t.Fatal("exact username lookup must not interpolate SQL")
		}
	}
	empty, err := st.ListUserMemberships(ctx, "alone")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatal("existing user without teams must return a non-nil empty list")
	}
	for _, tenant := range []string{"other", "missing", " local ", "' or true --"} {
		got, err := st.GetUserIdentity(ctx, "owner", tenant)
		if err != nil || got.UserID != "owner" || got.Membership != nil {
			t.Fatal("non-member must retain account but not acquire a team")
		}
	}
	if !reflect.DeepEqual(before, documentSearchSnapshot(t, st)) {
		t.Fatal("identity reads changed stored data")
	}
	// 不缓存权限；已提交的角色、禁用和成员变化在下一次读取立即可见。
	for _, role := range []MembershipRole{RoleAdmin, RoleMaintainer, RoleDeveloper, RoleViewer} {
		if _, err := st.pool.Exec(ctx, `update memberships set role=$1 where user_id='member' and tenant_id='local'`, string(role)); err != nil {
			t.Fatal("cannot update role fixture")
		}
		got, err := st.GetUserIdentity(ctx, "member", "local")
		if err != nil || got.Membership == nil || got.Membership.Role != role {
			t.Fatal("identity reused stale role")
		}
	}
	mustExec(t, st, `update users set disabled=true where id='member'`)
	user, err = st.GetUserByUsername(ctx, "member")
	if err != nil || !user.Disabled || user.PasswordHash != "fixture-hash" {
		t.Fatal("disabled user must remain distinguishable from absent user")
	}
	mustExec(t, st, `delete from memberships where user_id='member' and tenant_id='local'`)
	got, err := st.GetUserIdentity(ctx, "member", "local")
	if err != nil || !got.Disabled || got.Membership != nil {
		t.Fatal("disabled status was lost when membership was removed")
	}
	mustExec(t, st, `update users set disabled=false where id='member'`)
	mustExec(t, st, `insert into memberships(user_id,tenant_id,role) values ('member','local','maintainer')`)
	got, err = st.GetUserIdentity(ctx, "member", "local")
	if err != nil || got.Disabled || got.Membership == nil || got.Membership.Role != RoleMaintainer {
		t.Fatal("restored state was not read from database")
	}
}

func TestIntegrationIdentityReadFailures(t *testing.T) {
	for op, read := range identityReadChecks() {
		t.Run(op, func(t *testing.T) {
			st, _ := newIntegrationStore(t)
			// 未迁移、缺列与已关闭连接池都是数据库失败，不应伪装成用户不存在。
			requireQueryFailure(t, read(t.Context(), st), "store: "+op+" failed")
			mustMigrate(t, st)
			seedIdentitySchema(t, st)
			column := "username"
			if op == "list user memberships" {
				column = "name"
			}
			table := "users"
			if column == "name" {
				table = "tenants"
			}
			mustExec(t, st, "alter table "+table+" rename column "+column+" to private_identity_column")
			requireQueryFailure(t, read(t.Context(), st), "store: "+op+" failed")
			mustExec(t, st, "alter table "+table+" rename column private_identity_column to "+column)
			if err := read(t.Context(), st); err != nil {
				t.Fatal("identity read failed after schema repair")
			}
			st.Close()
			requireQueryFailure(t, read(t.Context(), st), "store: "+op+" failed")
		})
	}
}

func TestIntegrationIdentityReadsRejectCorruptData(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	// 只改变隔离 schema，模拟外部误改约束；列表先读到合法行也不能返回部分成功。
	mustExec(t, st, `alter table memberships drop constraint memberships_role_valid`)
	mustExec(t, st, `update memberships set role='private-invalid-role' where user_id='member' and tenant_id='other'`)
	list, err := st.ListUserMemberships(t.Context(), "member")
	if !errors.Is(err, ErrInvalidIdentityData) || list != nil {
		t.Fatal("corrupt list returned partial or successful identity data")
	}
	got, err := st.GetUserIdentity(t.Context(), "member", "other")
	if !errors.Is(err, ErrInvalidIdentityData) || got != (UserIdentity{}) {
		t.Fatal("corrupt role was accepted")
	}
	mustExec(t, st, `update memberships set role='viewer'`)
	mustExec(t, st, `alter table tenants alter column name drop not null`)
	mustExec(t, st, `update tenants set name=null where id='local'`)
	for op, read := range identityReadChecks() {
		if op != "get user by username" && !errors.Is(read(t.Context(), st), ErrInvalidIdentityData) {
			t.Fatal("incomplete membership was accepted")
		}
	}
	mustExec(t, st, `alter table users drop constraint users_username_valid`)
	mustExec(t, st, `update users set username='private-INVALID' where id='member'`)
	if got, err := st.GetUserIdentity(t.Context(), "member", "missing"); !errors.Is(err, ErrInvalidIdentityData) || got != (UserIdentity{}) {
		t.Fatal("corrupt account was accepted")
	}
}

func TestIntegrationIdentityReadsKeepCredentialsSeparate(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	// 故意让凭据列不可查询：列表和身份读取仍应成功，证明没有顺带 SELECT 密码哈希。
	mustExec(t, st, `alter table users rename column password_hash to private_hash_column`)
	for op, read := range identityReadChecks() {
		err := read(t.Context(), st)
		if op == "get user by username" {
			requireQueryFailure(t, err, "store: "+op+" failed")
		} else if err != nil {
			t.Fatal("identity metadata read unexpectedly depends on password hash")
		}
	}
	mustExec(t, st, `alter table users rename column private_hash_column to password_hash`)
	mustExec(t, st, `alter table users drop constraint users_password_hash_not_blank`)
	mustExec(t, st, `update users set password_hash='' where id='member'`)
	if got, err := st.GetUserByUsername(t.Context(), "member"); !errors.Is(err, ErrInvalidIdentityData) || got != (UserCredentials{}) {
		t.Fatal("empty stored credential was accepted")
	}
	// 扫描前几列已成功、最后的 bool 列损坏时，也不得把已读哈希作为部分结果返回。
	mustExec(t, st, `update users set password_hash='private-hash' where id='member'`)
	mustExec(t, st, `alter table users alter column disabled drop default`)
	mustExec(t, st, `alter table users alter column disabled type text using 'private-invalid-bool'`)
	for op, read := range identityReadChecks() {
		if op != "list user memberships" {
			requireQueryFailure(t, read(t.Context(), st), "store: "+op+" failed")
		}
	}
}

func TestIntegrationIdentityReadsCommittedSnapshot(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	ctx := t.Context()
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal("cannot begin identity state change")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `update users set disabled=true where id='member'`); err != nil {
		t.Fatal("cannot stage disabled state")
	}
	if _, err := tx.Exec(ctx, `update memberships set role='admin' where user_id='member' and tenant_id='local'`); err != nil {
		t.Fatal("cannot stage membership role")
	}
	got, err := st.GetUserIdentity(ctx, "member", "local")
	if err != nil || got.Disabled || got.Membership == nil || got.Membership.Role != RoleViewer {
		t.Fatal("identity included uncommitted state")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("cannot commit identity state change")
	}
	got, err = st.GetUserIdentity(ctx, "member", "local")
	if err != nil || !got.Disabled || got.Membership == nil || got.Membership.Role != RoleAdmin {
		t.Fatal("identity did not read the new committed state")
	}
}

func TestIntegrationIdentityReadsCancelAndTimeout(t *testing.T) {
	for op, read := range identityReadChecks() {
		for _, mode := range []string{"cancel", "store_timeout", "request_timeout"} {
			t.Run(op+"/"+mode, func(t *testing.T) {
				st, _ := newIntegrationStore(t)
				mustMigrate(t, st)
				seedIdentitySchema(t, st)
				ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
				defer stop()
				holder, err := st.pool.Acquire(ctx)
				if err != nil {
					t.Fatal("cannot acquire identity lock fixture")
				}
				defer holder.Release()
				tx, err := holder.Begin(ctx)
				if err != nil {
					t.Fatal("cannot begin identity lock fixture")
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, "lock table users in access exclusive mode"); err != nil {
					t.Fatal("cannot lock identity fixture")
				}
				reader := &Store{pool: st.pool, timeout: 5 * time.Second}
				budget := 5 * time.Second
				if mode == "store_timeout" {
					reader.timeout = time.Second
				} else if mode == "request_timeout" {
					budget = time.Second
				}
				requestCtx, cancel := context.WithTimeout(ctx, budget)
				done, completed := make(chan error, 1), make(chan struct{})
				go func() {
					defer close(completed)
					done <- read(requestCtx, reader)
				}()
				defer func() {
					cancel()
					select {
					case <-completed:
					case <-time.After(5 * time.Second):
						t.Error("identity reader did not exit")
					}
				}()
				// 观察到实际锁等待后再取消，不用 sleep 猜测查询是否已开始。
				waitForQueryLock(t, ctx, holder.Conn(), "users", done)
				want := context.DeadlineExceeded
				if mode == "cancel" {
					cancel()
					want = context.Canceled
				}
				select {
				case err := <-done:
					if !errors.Is(err, want) {
						t.Fatal("identity query lost timeout/cancellation classification")
					}
				case <-ctx.Done():
					t.Fatal("identity query did not finish")
				}
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal("cannot release identity fixture")
				}
				if err := read(ctx, reader); err != nil {
					t.Fatal("identity reader failed after unlocking")
				}
			})
		}
	}
}

func TestIntegrationIdentityReadsConcurrent(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	seedIdentitySchema(t, st)
	before := documentSearchSnapshot(t, st)
	var wg sync.WaitGroup
	results := make(chan error, 24)
	for i := 0; i < 8; i++ {
		for _, read := range identityReadChecks() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results <- read(t.Context(), st)
			}()
		}
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal("concurrent identity query failed")
		}
	}
	if !reflect.DeepEqual(before, documentSearchSnapshot(t, st)) {
		t.Fatal("concurrent identity reads changed data")
	}
}
