package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIntegrationTeamMemberContractAndIsolation(t *testing.T) {
	st, _ := newIntegrationStore(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.pool.Exec(ctx, `
		insert into users(id,username,password_hash,disabled) values
			('admin','admin','hash',false),('viewer','viewer','hash',false),
			('developer','developer','hash',false),('maintainer','maintainer','hash',false),
			('cross','cross','hash',false),('target','target','hash',false),
			('disabled','disabled','hash',true),('disabled-admin','disabled-admin','hash',true),
			('outsider','outsider','hash',false),
			('A','upper-a','hash',false),('a','lower-a','hash',false),('b','bee','hash',false);
		insert into tenants(id,name,created_by) values
			('t1','T1','admin'),('t2','T2','admin'),('local','Local','admin'),('page-team','Page','admin');
		insert into memberships(user_id,tenant_id,role) values
			('admin','t1','admin'),('viewer','t1','viewer'),('developer','t1','developer'),
			('maintainer','t1','maintainer'),('cross','t1','viewer'),('cross','t2','admin'),
			('target','t2','developer'),('disabled','t1','viewer'),('disabled-admin','t1','admin'),
			('outsider','t2','viewer'),
			('admin','page-team','admin'),('A','page-team','viewer'),
			('a','page-team','viewer'),('b','page-team','viewer')`); err != nil {
		t.Fatal(err)
	}

	// 同一账号在不同团队使用不同角色；三种非 Admin 角色都不能读取成员列表。
	for _, operator := range []string{"viewer", "developer", "maintainer", "cross"} {
		if _, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: operator, TenantID: "t1", Limit: 20}); !errors.Is(err, ErrTeamMemberPermissionDenied) {
			t.Fatalf("%s list: %v", operator, err)
		}
	}
	if page, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "cross", TenantID: "t2", Limit: 20}); err != nil || len(page.Members) != 3 {
		t.Fatalf("cross-team admin list: %+v %v", page, err)
	}
	if _, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "outsider", TenantID: "t1", Limit: 20}); !errors.Is(err, ErrTeamMemberTenantAccessDenied) {
		t.Fatalf("nonmember list: %v", err)
	}
	if _, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "disabled-admin", TenantID: "t1", Limit: 20}); !errors.Is(err, ErrTeamMemberOperatorUnauthenticated) {
		t.Fatalf("disabled operator list: %v", err)
	}

	// C 排序按字节而不是数据库默认 locale；恰好满页和末页都不伪造下一页。
	memberIDs := func(page TeamMemberPage) []string {
		ids := make([]string, 0, len(page.Members))
		for _, member := range page.Members {
			ids = append(ids, member.UserID)
		}
		return ids
	}
	page, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "page-team", Limit: 4})
	if err != nil || !slices.Equal(memberIDs(page), []string{"A", "a", "admin", "b"}) || page.NextAfterUserID != "" {
		t.Fatalf("exact full page: %+v %v", page, err)
	}
	page, err = st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "page-team", Limit: 2})
	if err != nil || !slices.Equal(memberIDs(page), []string{"A", "a"}) || page.NextAfterUserID != "a" {
		t.Fatalf("first page: %+v %v", page, err)
	}
	page, err = st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "page-team", AfterUserID: page.NextAfterUserID, Limit: 2})
	if err != nil || !slices.Equal(memberIDs(page), []string{"admin", "b"}) || page.NextAfterUserID != "" {
		t.Fatalf("last page: %+v %v", page, err)
	}
	page, err = st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "page-team", AfterUserID: "b", Limit: 2})
	if err != nil || page.Members == nil || len(page.Members) != 0 || page.NextAfterUserID != "" {
		t.Fatalf("empty page: %+v %v", page, err)
	}
	var indexDef string
	if err := st.pool.QueryRow(ctx, `
		select indexdef from pg_indexes
		where schemaname = current_schema() and indexname = 'memberships_tenant_user_c_idx'`).Scan(&indexDef); err != nil ||
		!strings.Contains(strings.ToLower(indexDef), `user_id collate "c"`) {
		t.Fatalf("team member index = %q, %v", indexDef, err)
	}

	// 添加已有启用账号只影响当前团队；重复添加不能暗中改角色。
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "missing", Role: RoleViewer}); !errors.Is(err, ErrTeamMemberUserUnavailable) {
		t.Fatalf("missing target: %v", err)
	}
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "disabled", Role: RoleViewer}); !errors.Is(err, ErrTeamMemberUserUnavailable) {
		t.Fatalf("disabled target: %v", err)
	}
	member, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleMaintainer})
	if err != nil || member.Username != "target" || member.Role != RoleMaintainer || member.Disabled {
		t.Fatalf("add cross-team account: %+v %v", member, err)
	}
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleAdmin}); !errors.Is(err, ErrTeamMemberMembershipExists) {
		t.Fatalf("duplicate add: %v", err)
	}
	var targetRole string
	if err := st.pool.QueryRow(ctx, `select role from memberships where user_id='target' and tenant_id='t1'`).Scan(&targetRole); err != nil || targetRole != string(RoleMaintainer) {
		t.Fatalf("duplicate add changed role: %q %v", targetRole, err)
	}
	if err := st.pool.QueryRow(ctx, `select role from memberships where user_id='target' and tenant_id='t2'`).Scan(&targetRole); err != nil || targetRole != string(RoleDeveloper) {
		t.Fatalf("other team changed: %q %v", targetRole, err)
	}

	// Admin 自设 Admin 属于成功的无变化操作，不触发自降级限制，也不刷新更新时间。
	var before, after time.Time
	if err := st.pool.QueryRow(ctx, `select updated_at from memberships where user_id='admin' and tenant_id='t1'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	member, err = st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "admin", Role: RoleAdmin})
	if err != nil || member.UserID != "admin" || member.Role != RoleAdmin || member.Disabled {
		t.Fatalf("self admin idempotency: %+v %v", member, err)
	}
	if err := st.pool.QueryRow(ctx, `select updated_at from memberships where user_id='admin' and tenant_id='t1'`).Scan(&after); err != nil || !after.Equal(before) {
		t.Fatalf("self admin refreshed timestamp: before=%s after=%s err=%v", before, after, err)
	}

	// 其他成员的相同角色修改同样幂等；禁用成员可改角色但不会因此恢复账号。
	if err := st.pool.QueryRow(ctx, `select updated_at from memberships where user_id='target' and tenant_id='t1'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleMaintainer}); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `select updated_at from memberships where user_id='target' and tenant_id='t1'`).Scan(&after); err != nil || !after.Equal(before) {
		t.Fatalf("idempotent role refresh: before=%s after=%s err=%v", before, after, err)
	}
	member, err = st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "disabled", Role: RoleDeveloper})
	if err != nil || !member.Disabled || member.Role != RoleDeveloper {
		t.Fatalf("disabled member role: %+v %v", member, err)
	}
	var disabled bool
	if err := st.pool.QueryRow(ctx, `select disabled from users where id='disabled'`).Scan(&disabled); err != nil || !disabled {
		t.Fatalf("role change reenabled account: %v %v", disabled, err)
	}
	// 禁用状态不阻止 Admin 移除成员关系；账号本身仍保留且保持禁用。
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "disabled"}); err != nil {
		t.Fatalf("remove disabled member: %v", err)
	}
	var disabledMemberships, retainedDisabledUsers int
	if err := st.pool.QueryRow(ctx, `
		select
			(select count(*) from memberships where user_id='disabled' and tenant_id='t1'),
			(select count(*) from users where id='disabled' and disabled)`).
		Scan(&disabledMemberships, &retainedDisabledUsers); err != nil || disabledMemberships != 0 || retainedDisabledUsers != 1 {
		t.Fatalf("disabled member removal: memberships=%d users=%d err=%v", disabledMemberships, retainedDisabledUsers, err)
	}
	if _, err := st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "viewer", TenantID: "t1", TargetUserID: "target", Role: RoleViewer}); !errors.Is(err, ErrTeamMemberPermissionDenied) {
		t.Fatalf("nonadmin set role: %v", err)
	}
	if _, err := st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "outsider", Role: RoleAdmin}); !errors.Is(err, ErrTeamMemberMembershipNotFound) {
		t.Fatalf("foreign membership set role: %v", err)
	}
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "outsider"}); !errors.Is(err, ErrTeamMemberMembershipNotFound) {
		t.Fatalf("foreign membership remove: %v", err)
	}

	// 移除只删除当前团队成员关系，账号、其他团队、会话和 Run 均保留。
	if _, err := st.CreateConversation(ctx, CreateConversationParams{TenantID: "t1", UserID: "target", ID: "target-private", Title: "private"}); err != nil {
		t.Fatal(err)
	}
	runParams := startRunParams("target-private", "target-key", "private question")
	runParams.TenantID = "t1"
	runParams.UserID = "target"
	if _, created, err := st.StartRun(ctx, runParams); err != nil || !created {
		t.Fatalf("create target run: created=%v err=%v", created, err)
	}
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target"}); err != nil {
		t.Fatal(err)
	}
	var users, otherMembership, conversations, runs int
	if err := st.pool.QueryRow(ctx, `
		select
			(select count(*) from users where id='target'),
			(select count(*) from memberships where user_id='target' and tenant_id='t2'),
			(select count(*) from conversations where id='target-private' and tenant_id='t1' and created_by='target'),
			(select count(*) from agent_runs where conversation_id='target-private' and tenant_id='t1' and created_by='target')`).
		Scan(&users, &otherMembership, &conversations, &runs); err != nil || users != 1 || otherMembership != 1 || conversations != 1 || runs != 1 {
		t.Fatalf("remove deleted history: users=%d other=%d conversations=%d runs=%d err=%v", users, otherMembership, conversations, runs, err)
	}
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target"}); !errors.Is(err, ErrTeamMemberMembershipNotFound) {
		t.Fatalf("repeat remove: %v", err)
	}
}

func TestIntegrationTeamMemberLockBudgetAndCoordination(t *testing.T) {
	st, _ := newIntegrationStore(t)
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.pool.Exec(ctx, `
		insert into users(id,username,password_hash) values ('admin','admin','hash'),('target','target','hash');
		insert into tenants(id,name,created_by) values ('t1','T1','admin'),('local','Local','admin');
		insert into memberships(user_id,tenant_id,role) values ('admin','t1','admin')`); err != nil {
		t.Fatal(err)
	}

	// 持有同一把团队写锁时，普通 Admin 和 Owner 都必须等待并在各自预算内失败。
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := holder.QueryRow(ctx, `select id from tenants where id='t1' for no key update`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	short := &Store{pool: st.pool, timeout: 150 * time.Millisecond}
	if _, err := short.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleDeveloper}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTeamMemberCommitUnknown) {
		t.Fatalf("HTTP lock timeout: %v", err)
	}
	if err := short.SetMembership(ctx, "target", "t1", RoleAdmin); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrIdentityCommitUnknown) {
		t.Fatalf("Owner lock timeout: %v", err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var memberships int
	if err := st.pool.QueryRow(ctx, `select count(*) from memberships where user_id='target' and tenant_id='t1'`).Scan(&memberships); err != nil || memberships != 0 {
		t.Fatalf("lock timeout wrote membership: %d %v", memberships, err)
	}
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleDeveloper}); err != nil {
		t.Fatalf("add after lock release: %v", err)
	}

	// 未提交的降级不能放出成员页；锁释放后再次读取必须看到最新权限。
	holder, err = st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `select id from tenants where id='t1' for no key update`); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `update memberships set role='viewer' where user_id='admin' and tenant_id='t1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := short.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "t1", Limit: 20}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("list did not wait for team lock: %v", err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "t1", Limit: 20}); !errors.Is(err, ErrTeamMemberPermissionDenied) {
		t.Fatalf("list used stale admin role: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.RemoveTeamMember(canceled, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled remove: %v", err)
	}
	if err := st.pool.QueryRow(ctx, `select count(*) from memberships where user_id='target' and tenant_id='t1'`).Scan(&memberships); err != nil || memberships != 1 {
		t.Fatalf("canceled remove wrote data: %d %v", memberships, err)
	}
}
