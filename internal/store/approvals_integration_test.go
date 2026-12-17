package store

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIntegrationApprovals(t *testing.T) {
	integrationDSN(t)
	t.Run("upgrade", testApprovalUpgrade)
	t.Run("constraints", testApprovalConstraints)
	t.Run("creation and access", testApprovalAccess)
	t.Run("unique conflict", testApprovalUniqueConflict)
	t.Run("invalid binding", testApprovalInvalidBinding)
	t.Run("decision order", testApprovalDecisionOrder)
	t.Run("retired version", testApprovalRetiredVersion)
	t.Run("concurrency", testApprovalConcurrency)
	t.Run("locks", testApprovalLocks)
	t.Run("lost acknowledgement", testApprovalLostAcknowledgement)
	t.Run("database failures", testApprovalDatabaseFailures)
}

func approvalFixture(t *testing.T) (*Store, CreateApprovalRequest) {
	t.Helper()
	st, _ := newIssueCreationFixture(t)
	mustExec(t, st, `insert into users(id,username,password_hash) values
		('reviewer','reviewer','fixture'),('admin','admin','fixture'),('viewer','viewer','fixture');
		insert into memberships(user_id,tenant_id,role) values
		('reviewer','issue-team','maintainer'),('reviewer','other-team','admin'),
		('admin','issue-team','admin'),('viewer','issue-team','viewer')`)
	a := approvalVector()
	return st, CreateApprovalRequest{TenantID: a.TenantID, RequesterUserID: a.RequesterUserID, ApproverUserID: a.ApproverUserID,
		RequestKey: a.RequestKey, Title: a.Title, Description: a.Description, Kind: a.Kind}
}

func createPending(t *testing.T, st *Store, req CreateApprovalRequest) Approval {
	t.Helper()
	got, err := st.CreateApproval(t.Context(), req, rand.Reader)
	if err != nil || !got.Created || got.Approval.Status != ApprovalStatusPending || ValidateApproval(got.Approval) != nil {
		t.Fatal("创建待审夹具失败")
	}
	return got.Approval
}

func approvalDecision(a Approval, status ApprovalStatus) DecideApprovalRequest {
	return DecideApprovalRequest{TenantID: a.TenantID, ApprovalID: a.ApprovalID, ApproverUserID: a.ApproverUserID,
		BindingHash: a.BindingHash, Decision: status}
}

func requireDecisionError(t *testing.T, st *Store, req DecideApprovalRequest, want error) {
	t.Helper()
	if got, err := st.DecideApproval(t.Context(), req); !errors.Is(err, want) || got != (DecideApprovalResult{}) {
		t.Fatalf("决定未返回预期错误 %v 或交付了部分结果", want)
	}
}

func requireApprovalCount(t *testing.T, st *Store, want int) {
	t.Helper()
	var count int
	if st.pool.QueryRow(t.Context(), `select count(*) from approvals`).Scan(&count) != nil || count != want {
		t.Fatalf("审批数量为 %d，预期 %d", count, want)
	}
}

// 仅用于构造历史待审、竞争插入和损坏夹具；不更新已写入的不可变提案。
func insertApprovalFixture(t *testing.T, st *Store, a Approval) {
	t.Helper()
	_, err := st.pool.Exec(t.Context(), `insert into approvals
		(tenant_id,approval_id,requester_user_id,approver_user_id,idempotency_key,operation_id,tool_name,
		 tool_version,target_kind,require_absent,issue_id,title,description,kind,initial_status,binding_hash,
		 status,created_at,expires_at)
		values ($1,$2,$3,$4,$5,$6,'create_issue',1,'local_issue',true,$7,$8,$9,$10,'open',$11,'pending',$12,$13)`,
		a.TenantID, a.ApprovalID, a.RequesterUserID, a.ApproverUserID, a.RequestKey, a.OperationID,
		a.IssueID, a.Title, a.Description, a.Kind, a.BindingHash, a.CreatedAt, a.ExpiresAt)
	if err != nil {
		t.Fatal("插入审批夹具失败")
	}
}

func testApprovalUpgrade(t *testing.T) {
	st, _ := newIntegrationStore(t)
	ctx := t.Context()
	files, err := migrationFS()
	if err != nil {
		t.Fatal("读取迁移目录失败")
	}
	all, err := loadMigrations(files)
	if err != nil {
		t.Fatal("读取迁移清单失败")
	}
	history := map[string]string{}
	var next migration
	for _, m := range all {
		if m.version <= 10 {
			// checksum 按文件原字节计算，不能用执行时已去除空白的 m.sql。
			raw, err := fs.ReadFile(files, m.name)
			if err != nil {
				t.Fatal("读取历史迁移失败")
			}
			history[m.name] = string(raw)
		}
		if m.version == 11 {
			next = m
		}
	}
	if next.name != "0011_approvals.sql" || migrate(ctx, st.pool, st.timeout, mapFSOf(history)) != nil || countMigrations(t, st) != 10 {
		t.Fatal("0010 起点错误")
	}
	mustExec(t, st, `insert into users(id,username,password_hash) values('issue-user','issue-user','fixture');
		insert into tenants(id,name,created_by) values ('issue-team','Team','issue-user');
		insert into memberships(user_id,tenant_id,role) values ('issue-user','issue-team','developer')`)
	seed := issueFixture()
	if got, err := st.SeedIssues(ctx, seed.TenantID, []Issue{seed}); err != nil || got.Inserted != 1 {
		t.Fatal("种子夹具失败")
	}
	a := approvalVector()
	if got, err := createIssueInTx(t, st, createIssueFixtureRequest(a.OperationID, a.IssueID)); err != nil || !got.Inserted {
		t.Fatal("已创建记录夹具失败")
	}
	snapshot := func() string {
		var v string
		if st.pool.QueryRow(ctx, `select jsonb_build_array(
			(select jsonb_agg(i order by issue_id) from issues i),
			(select jsonb_agg(m order by version) from schema_migrations m where version<=10))::text`).Scan(&v) != nil {
			t.Fatal("历史快照读取失败")
		}
		return v
	}
	before := snapshot()
	history[next.name] = next.sql + "\nselect 1/0;"
	if err := migrate(ctx, st.pool, st.timeout, mapFSOf(history)); err == nil ||
		err.Error() != "store: migration 0011_approvals.sql failed" || countMigrations(t, st) != 10 ||
		tableExistsIn(t, st, "approvals") || snapshot() != before {
		t.Fatal("0011 故障后未完整回滚")
	}
	// 从同一份旧库并发升级，随后重跑一次，核对旧行和原校验和。
	done := make(chan error, 2)
	for range cap(done) {
		go func() { done <- st.Migrate(ctx) }()
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Errorf("并发升级失败：%v", err)
		}
	}
	if st.Migrate(ctx) != nil || countMigrations(t, st) != expectedMigrationCount || snapshot() != before {
		t.Fatal("升级改变历史数据或校验和")
	}
	requireApprovalCount(t, st, 0)
}

func testApprovalConstraints(t *testing.T) {
	st, req := approvalFixture(t)
	a := createPending(t, st, req)
	ctx := t.Context()
	// 必须是约束拒绝，不能把 SQL 拼写、参数类型等故障算作通过。
	reject := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		_, err := st.pool.Exec(ctx, sql, args...)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "23514" {
			t.Fatal("未命中预期的审批保护约束")
		}
	}
	reject(t, `insert into approvals select (jsonb_populate_record(null::approvals,to_jsonb(a)||
		jsonb_build_object('status','approved','decided_by',approver_user_id,'decided_at',created_at))).* from approvals a`)
	for _, key := range []string{"", "x y", "x\n", "中文", strings.Repeat("a", 129)} {
		reject(t, `insert into approvals select (jsonb_populate_record(null::approvals,to_jsonb(a)||
			jsonb_build_object('idempotency_key',$1::text))).* from approvals a`, key)
	}
	const decide = `update approvals set status='approved',decided_at=created_at,decided_by=approver_user_id`
	for column, expr := range map[string]string{
		"approval_id": "'apr_'||repeat('0',32)", "tenant_id": "'other-team'", "requester_user_id": "'admin'",
		"approver_user_id": "'admin'", "idempotency_key": "'other'", "operation_id": "'op_'||repeat('1',32)",
		"tool_name": "'other'", "tool_version": "2", "target_kind": "'other'", "require_absent": "false",
		"issue_id": "'NEW-'||repeat('2',32)", "title": "title||' '", "description": "description||' '",
		"kind": "'requirement'", "initial_status": "'closed'", "assignee": "''", "binding_hash": "repeat('0',64)",
		"created_at": "created_at-interval '1 second'", "expires_at": "expires_at+interval '1 second'",
	} {
		t.Run(column, func(t *testing.T) { reject(t, decide+`, `+column+`=`+expr) })
	}
	for _, change := range []string{
		"status='approved',decided_by=approver_user_id", "status='rejected',decided_at=created_at",
		"status='approved',decided_at=created_at,decided_by=requester_user_id",
		"status='approved',decided_at=expires_at,decided_by=approver_user_id",
		"status='approved',decided_at=created_at-interval '1 microsecond',decided_by=approver_user_id",
		"decided_by=approver_user_id", "decided_at=created_at",
	} {
		reject(t, "update approvals set "+change)
	}
	reject(t, "delete from approvals")
	if tag, err := st.pool.Exec(ctx, decide); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("合法下界决定失败")
	}
	reject(t, decide)
	reject(t, "update approvals set status='rejected'")
	reject(t, "update approvals set status='pending',decided_at=null,decided_by=null")
	reject(t, "delete from approvals")
	got, err := st.GetApproval(ctx, a.TenantID, a.ApprovalID, a.RequesterUserID)
	if err != nil || got.Status != ApprovalStatusApproved || got.BindingHash != a.BindingHash || !got.DecidedAt.Equal(a.CreatedAt) {
		t.Fatal("决定被改写")
	}
}

func testApprovalAccess(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	reads := 0
	noRandom := approvalReaderFunc(func([]byte) (int, error) {
		reads++
		return 0, io.EOF
	})
	reject := func(candidate CreateApprovalRequest, want error) {
		t.Helper()
		if got, err := st.CreateApproval(ctx, candidate, noRandom); !errors.Is(err, want) || got != (CreateApprovalResult{}) || reads != 0 {
			t.Fatal("申请错误分类不符或提前发号")
		}
	}
	for _, id := range []string{"viewer", "missing", req.RequesterUserID} {
		bad := req
		bad.ApproverUserID = id
		want := ErrApprovalApproverUnavailable
		if id == req.RequesterUserID {
			want = ErrApprovalSelfApproval
		}
		reject(bad, want)
	}
	for _, key := range []string{"", "a b", "a\n", "中", strings.Repeat("k", 129)} {
		bad := req
		bad.RequestKey = key
		reject(bad, ErrInvalidInput)
	}
	for _, n := range []int{0, 16, 32} {
		cause := errors.New("private-random")
		r := io.MultiReader(bytes.NewReader(make([]byte, n)), approvalReaderFunc(func([]byte) (int, error) { return 0, cause }))
		got, err := st.CreateApproval(ctx, req, r)
		if got != (CreateApprovalResult{}) || !errors.Is(err, ErrApprovalIDGeneration) || !errors.Is(err, cause) {
			t.Fatal("随机失败原因丢失或返回部分结果")
		}
		assertIssueRedacted(t, err, "private-")
	}
	requireApprovalCount(t, st, 0)
	a := createPending(t, st, req)
	for _, id := range []string{req.RequesterUserID, req.ApproverUserID} {
		if got, err := st.GetApproval(ctx, req.TenantID, a.ApprovalID, id); err != nil || got.BindingHash != a.BindingHash {
			t.Fatal("参与者无法核对审批")
		}
	}
	for _, tc := range []struct {
		team, user string
		want       error
	}{
		{req.TenantID, "admin", ErrApprovalNotFound}, {"other-team", "reviewer", ErrApprovalNotFound},
		{req.TenantID, "viewer", ErrTeamMemberPermissionDenied}, {"other-team", "admin", ErrTeamMemberTenantAccessDenied},
	} {
		if got, err := st.GetApproval(ctx, tc.team, a.ApprovalID, tc.user); !errors.Is(err, tc.want) || got != (Approval{}) {
			t.Fatal("越权读取或错误分类不符")
		}
	}
	for _, change := range []func(*CreateApprovalRequest){
		func(r *CreateApprovalRequest) { r.Title += " " }, func(r *CreateApprovalRequest) { r.Description += " " },
		func(r *CreateApprovalRequest) { r.Kind = IssueKindRequirement }, func(r *CreateApprovalRequest) { r.ApproverUserID = r.RequesterUserID },
		func(r *CreateApprovalRequest) { r.ApproverUserID = "missing" },
	} {
		bad := req
		change(&bad)
		reject(bad, ErrApprovalIdempotencyConflict)
	}
	other := req
	other.RequesterUserID = "admin"
	createPending(t, st, other)
	other = req
	other.TenantID = "other-team"
	createPending(t, st, other)
	requireApprovalCount(t, st, 3)
	if st.SetUserDisabled(ctx, req.ApproverUserID, true) != nil {
		t.Fatal("禁用夹具失败")
	}
	got, err := st.CreateApproval(ctx, req, noRandom)
	if err != nil || got.Created || got.Approval.BindingHash != a.BindingHash || reads != 0 {
		t.Fatal("审批人失权改变历史重放")
	}
	other = req
	other.RequestKey = "new"
	reject(other, ErrApprovalApproverUnavailable)
	if st.SetUserDisabled(ctx, req.RequesterUserID, true) != nil {
		t.Fatal("禁用申请人失败")
	}
	reject(req, ErrTeamMemberOperatorUnauthenticated)
}

type approvalReaderFunc func([]byte) (int, error)

func (f approvalReaderFunc) Read(b []byte) (int, error) { return f(b) }

func testApprovalUniqueConflict(t *testing.T) {
	t.Run("generated IDs", testApprovalIDCollisions)
	t.Run("hash collision", testApprovalHashCollision)
	for _, different := range []bool{false, true} {
		st, req := approvalFixture(t)
		a := approvalVector()
		if different {
			a.Title += " "
			var err error
			a.BindingHash, err = ApprovalBindingHash(a.BindingInput())
			if err != nil {
				t.Fatal("夹具绑定失败")
			}
		}
		// 第一次读取随机源位于预查和插入之间；独立连接在此时写入同键原单。
		reads := 0
		source := approvalReaderFunc(func(p []byte) (int, error) {
			reads++
			if reads == 1 {
				insertApprovalFixture(t, st, a)
			}
			return rand.Read(p)
		})
		got, err := st.CreateApproval(t.Context(), req, source)
		if got.Created || reads != 3 {
			t.Fatal("唯一键竞争时再次发号或插入")
		}
		if different {
			if !errors.Is(err, ErrApprovalIdempotencyConflict) || got != (CreateApprovalResult{}) {
				t.Fatal("竞争原单内容不同未冲突")
			}
		} else if err != nil || got.Approval.BindingHash != a.BindingHash || got.Approval.Status != ApprovalStatusExpired {
			t.Fatal("唯一键竞争后未取回原单")
		}
		requireApprovalCount(t, st, 1)
	}
}

func testApprovalHashCollision(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	// 用当前数据库的哈希函数找出不同键，避免把某一版本的哈希值写死在测试中。
	var left, right string
	if err := st.pool.QueryRow(ctx, `select min(i)::text, max(i)::text from generate_series(1,400000) i
		group by hash_array(array[$1::text,$2::text,i::text]) having count(*)>1 limit 1`,
		req.TenantID, req.RequesterUserID).Scan(&left, &right); err != nil || left == right {
		t.Fatal("无法构造申请键哈希碰撞")
	}
	req.RequestKey = left
	a := createPending(t, st, req)
	req.RequestKey = right
	b := createPending(t, st, req)
	requireApprovalCount(t, st, 2)
	for _, want := range []Approval{a, b} {
		req.RequestKey = want.RequestKey
		got, err := st.CreateApproval(ctx, req, bytes.NewReader(nil))
		if err != nil || got.Created || got.Approval.ApprovalID != want.ApprovalID || got.Approval.BindingHash != want.BindingHash {
			t.Fatal("哈希碰撞导致不同申请串单或重复发号")
		}
	}
}

func testApprovalIDCollisions(t *testing.T) {
	st, req := approvalFixture(t)
	ctx := t.Context()
	// 依次生成操作、目标、审批 ID。只复用其中一个，确保命中指定约束。
	source := func(op, issue, approval byte) io.Reader {
		return io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{op}, 16)),
			bytes.NewReader(bytes.Repeat([]byte{issue}, 16)), bytes.NewReader(bytes.Repeat([]byte{approval}, 16)))
	}
	for _, team := range []string{req.TenantID, "other-team"} {
		r := req
		r.TenantID = team
		if got, err := st.CreateApproval(ctx, r, source(1, 2, 3)); err != nil || !got.Created {
			t.Fatal("不同团队不能独立使用相同 ID")
		}
	}
	req.RequestKey = "different"
	for name, random := range map[string]io.Reader{
		"approvals_id_uq": source(4, 5, 3), "approvals_operation_uq": source(1, 5, 6),
	} {
		got, err := st.CreateApproval(ctx, req, random)
		var pg *pgconn.PgError
		if got != (CreateApprovalResult{}) || !errors.Is(err, ErrApprovalIDGeneration) || errors.Is(err, errApprovalKeyRace) ||
			!errors.As(err, &pg) || pg.Code != "23P01" || pg.ConstraintName != name {
			t.Fatalf("未按实际唯一约束分类：%s", name)
		}
	}
	seed := issueFixture()
	seed.IssueID = "NEW-" + strings.Repeat("05", 16)
	if _, err := st.SeedIssues(ctx, seed.TenantID, []Issue{seed}); err != nil {
		t.Fatal("占用新申请目标失败")
	}
	got, err := st.CreateApproval(ctx, req, source(4, 5, 6))
	if got != (CreateApprovalResult{}) || !errors.Is(err, ErrApprovalTargetOccupied) || errors.Is(err, ErrApprovalPreconditionFailed) {
		t.Fatal("新申请目标已占用被误判为首次同意前提失败")
	}
	requireApprovalCount(t, st, 2)
}

func testApprovalInvalidBinding(t *testing.T) {
	st, req := approvalFixture(t)
	a := approvalVector()
	a.Title += " "
	insertApprovalFixture(t, st, a)
	ctx := t.Context()
	if got, err := st.GetApproval(ctx, a.TenantID, a.ApprovalID, "admin"); got != (Approval{}) || !errors.Is(err, ErrApprovalNotFound) {
		t.Fatal("无关成员可探知损坏记录")
	}
	if got, err := st.GetApproval(ctx, a.TenantID, a.ApprovalID, "reviewer"); got != (Approval{}) || !errors.Is(err, ErrInvalidApprovalData) {
		t.Fatal("损坏正文被交付")
	}
	if got, err := st.CreateApproval(ctx, req, rand.Reader); got != (CreateApprovalResult{}) || !errors.Is(err, ErrInvalidApprovalData) {
		t.Fatal("存量异常被误判为客户端冲突")
	}
	for _, status := range []ApprovalStatus{ApprovalStatusApproved, ApprovalStatusRejected} {
		dec := approvalDecision(a, status)
		dec.BindingHash = strings.Repeat("0", 64)
		requireDecisionError(t, st, dec, ErrInvalidApprovalData)
	}
}
