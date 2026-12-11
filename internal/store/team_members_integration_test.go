package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestIntegrationTeamMembers(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, sql := range []string{
		`insert into users(id,username,password_hash,disabled) values
			('admin','admin','hash',false),('admin2','admin2','hash',false),('viewer','viewer','hash',false),
			('target','target','hash',false),('disabled','disabled','hash',true),('outsider','outsider','hash',false)`,
		`insert into tenants(id,name,created_by) values ('t1','T1','admin'),('t2','T2','admin'),('local','Local','admin')`,
		`insert into memberships(user_id,tenant_id,role) values
			('admin','t1','admin'),('admin2','t1','admin'),('viewer','t1','viewer'),
			('disabled','t1','viewer'),('outsider','t2','admin')`,
	} {
		if _, err := st.pool.Exec(ctx, sql); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	params := ListTeamMembersParams{OperatorUserID: "admin", TenantID: "t1", Limit: 2}
	page, err := st.ListTeamMembers(ctx, params)
	if err != nil || len(page.Members) != 2 || page.NextAfterUserID == "" {
		t.Fatalf("list: %+v %v", page, err)
	}
	page, err = st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "admin", TenantID: "t1", AfterUserID: page.NextAfterUserID, Limit: 10})
	if err != nil || len(page.Members) != 2 || page.NextAfterUserID != "" {
		t.Fatalf("list page2: %+v %v", page, err)
	}
	if _, err := st.ListTeamMembers(ctx, ListTeamMembersParams{OperatorUserID: "viewer", TenantID: "t1", Limit: 2}); !errors.Is(err, ErrTeamMemberPermissionDenied) {
		t.Fatalf("viewer list: %v", err)
	}

	member, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleDeveloper})
	if err != nil || member.Role != RoleDeveloper {
		t.Fatalf("add: %+v %v", member, err)
	}
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleAdmin}); !errors.Is(err, ErrTeamMemberMembershipExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "disabled", Role: RoleViewer}); !errors.Is(err, ErrTeamMemberUserUnavailable) {
		t.Fatalf("disabled target: %v", err)
	}
	if _, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "viewer", TenantID: "t1", TargetUserID: "missing", Role: RoleViewer}); !errors.Is(err, ErrTeamMemberPermissionDenied) {
		t.Fatalf("nonadmin probe: %v", err)
	}

	if _, err := st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "admin", Role: RoleViewer}); !errors.Is(err, ErrTeamMemberSelfChangeForbidden) {
		t.Fatalf("self demote: %v", err)
	}
	if _, err := st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target", Role: RoleMaintainer}); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target"}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "target"}); !errors.Is(err, ErrTeamMemberMembershipNotFound) {
		t.Fatalf("repeat remove: %v", err)
	}
	if err := st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "admin"}); !errors.Is(err, ErrTeamMemberSelfChangeForbidden) {
		t.Fatalf("self remove: %v", err)
	}

	// 并发添加同一目标：团队锁串行化，仅一次成功。
	if _, err := st.pool.Exec(ctx, `insert into users(id,username,password_hash) values ('concurrent','concurrent','hash')`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "admin", TenantID: "t1", TargetUserID: "concurrent", Role: RoleDeveloper})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success, exists := 0, 0
	for err := range results {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrTeamMemberMembershipExists):
			exists++
		default:
			t.Fatalf("concurrent: %v", err)
		}
	}
	if success != 1 || exists != 1 {
		t.Fatalf("concurrent = success %d exists %d", success, exists)
	}

	// 两个 Admin 互相降级：无论谁先获得团队锁，后手都必须按最新角色失去管理权限。
	if _, err := st.pool.Exec(ctx, `
		insert into users(id,username,password_hash) values ('demote-a','demote-a','hash'),('demote-b','demote-b','hash');
		insert into memberships(user_id,tenant_id,role) values ('demote-a','t1','admin'),('demote-b','t1','admin')`); err != nil {
		t.Fatal(err)
	}
	demoteStart := make(chan struct{})
	var demoteReady, demoteWG sync.WaitGroup
	demoteReady.Add(2)
	demoteResults := make(chan error, 2)
	for _, pair := range [][2]string{{"demote-a", "demote-b"}, {"demote-b", "demote-a"}} {
		demoteWG.Add(1)
		go func(operator, target string) {
			defer demoteWG.Done()
			demoteReady.Done()
			<-demoteStart
			_, err := st.SetTeamMemberRole(ctx, SetTeamMemberRoleParams{
				OperatorUserID: operator, TenantID: "t1", TargetUserID: target, Role: RoleMaintainer,
			})
			demoteResults <- err
		}(pair[0], pair[1])
	}
	demoteReady.Wait()
	close(demoteStart)
	demoteWG.Wait()
	close(demoteResults)
	demoted, demoteDenied := 0, 0
	for err := range demoteResults {
		switch {
		case err == nil:
			demoted++
		case errors.Is(err, ErrTeamMemberPermissionDenied):
			demoteDenied++
		default:
			t.Fatalf("mutual demote: %v", err)
		}
	}
	if demoted != 1 || demoteDenied != 1 {
		t.Fatalf("mutual demote = demoted %d denied %d", demoted, demoteDenied)
	}
	var remainingAdmins, remainingMaintainers int
	if err := st.pool.QueryRow(ctx, `
		select
			count(*) filter (where role='admin'),
			count(*) filter (where role='maintainer')
		from memberships
		where tenant_id='t1' and user_id in ('demote-a','demote-b')`).Scan(&remainingAdmins, &remainingMaintainers); err != nil ||
		remainingAdmins != 1 || remainingMaintainers != 1 {
		t.Fatalf("mutual demote roles = admin %d maintainer %d, %v", remainingAdmins, remainingMaintainers, err)
	}

	// 两个 Admin 互相移除：团队锁串行化，后手失去成员关系后不能继续。
	var mutual sync.WaitGroup
	mutualResults := make(chan error, 2)
	for _, pair := range [][2]string{{"admin", "admin2"}, {"admin2", "admin"}} {
		mutual.Add(1)
		go func(operator, target string) {
			defer mutual.Done()
			mutualResults <- st.RemoveTeamMember(ctx, RemoveTeamMemberParams{OperatorUserID: operator, TenantID: "t1", TargetUserID: target})
		}(pair[0], pair[1])
	}
	mutual.Wait()
	close(mutualResults)
	removed, denied := 0, 0
	for err := range mutualResults {
		switch {
		case err == nil:
			removed++
		case errors.Is(err, ErrTeamMemberTenantAccessDenied), errors.Is(err, ErrTeamMemberPermissionDenied):
			denied++
		default:
			t.Fatalf("mutual remove: %v", err)
		}
	}
	if removed != 1 || denied != 1 {
		t.Fatalf("mutual remove = removed %d denied %d", removed, denied)
	}

	// Owner 维护命令与 HTTP 添加并发写同一目标：共享团队锁，最终角色为 Owner 设置值。
	// 使用未参与上方互删的独立 Admin，避免把随机幸存的操作者带入后续场景。
	if _, err := st.pool.Exec(ctx, `
		insert into users(id,username,password_hash) values
			('owner-race','owner-race','hash'),('owner-operator','owner-operator','hash');
		insert into memberships(user_id,tenant_id,role) values ('owner-operator','t1','admin')`); err != nil {
		t.Fatal(err)
	}
	var ownerWG sync.WaitGroup
	ownerWG.Add(2)
	var ownerErr, addRaceErr error
	go func() {
		defer ownerWG.Done()
		ownerErr = st.SetMembership(ctx, "owner-race", "t1", RoleAdmin)
	}()
	go func() {
		defer ownerWG.Done()
		_, addRaceErr = st.AddTeamMember(ctx, AddTeamMemberParams{OperatorUserID: "owner-operator", TenantID: "t1", TargetUserID: "owner-race", Role: RoleDeveloper})
	}()
	ownerWG.Wait()
	if ownerErr != nil || (addRaceErr != nil && !errors.Is(addRaceErr, ErrTeamMemberMembershipExists)) {
		t.Fatalf("owner/http race: owner=%v add=%v", ownerErr, addRaceErr)
	}
	var finalRole string
	if err := st.pool.QueryRow(ctx, `select role from memberships where user_id='owner-race' and tenant_id='t1'`).Scan(&finalRole); err != nil || finalRole != string(RoleAdmin) {
		t.Fatalf("owner/http final role = %q, %v", finalRole, err)
	}
}
