package store

import (
	"errors"
	"io/fs"
	"reflect"
	"sync"
	"testing"
)

// 同一用户在不同团队的角色/成员关系独立，团队 ID 必须精确匹配。
func TestIntegrationBusinessIdentityExactAndPrivate(t *testing.T) {
	st, _ := newIntegrationStore(t)
	mustMigrate(t, st)
	ensureTestUser(t, st)
	mustExec(t, st, `insert into users(id,username,password_hash) values ('other-user','other-user','fixture');
		insert into tenants(id,name,created_by) values ('team','Team','test-user'),(' team ','Padded','test-user');
		insert into memberships(user_id,tenant_id,role) values ('test-user',' team ','developer'),('other-user','team','admin')`)
	for _, tenant := range []string{"team", " team "} {
		_, err := st.CreateConversation(t.Context(), CreateConversationParams{TenantID: tenant, UserID: testUserID, ID: "own"})
		if err != nil {
			t.Fatal(err)
		}
		p := startRunParams("own", "run-"+tenant, "question")
		p.TenantID = tenant
		// Run ID 不是身份字段，使用不含首尾空白的稳定值。
		if tenant == " team " {
			p.RunID = "padded-run"
			p.UserMessageID = "padded-message"
		}
		p.IdempotencyKey = "shared-key"
		run, created, err := st.StartRun(t.Context(), p)
		if err != nil || !created {
			t.Fatalf("独立团队创建失败: %v", err)
		}
		_, err = st.FinishRun(t.Context(), FinishRunParams{
			TenantID: tenant, UserID: testUserID, RunID: run.ID,
			AssistantMessageID: "answer-" + run.ID, Answer: "answer", AnalysisSummary: "summary",
		})
		if err != nil {
			t.Fatal(err)
		}
		page, err := st.ListMessages(t.Context(), ListMessagesParams{TenantID: tenant, UserID: testUserID, ConversationID: "own", Limit: 20})
		if err != nil || len(page.Messages) != 2 {
			t.Fatalf("消息归属错误: %v", err)
		}
		list, err := st.ListRuns(t.Context(), ListRunsParams{TenantID: tenant, UserID: testUserID, ConversationID: "own", Limit: 20})
		if err != nil || len(list) != 1 || list[0].ID != run.ID {
			t.Fatalf("Run 归属错误: %v", err)
		}
		other := "team"
		if tenant == other {
			other = " team "
		}
		if _, err := st.GetRunResult(t.Context(), other, testUserID, run.ID); !errors.Is(err, ErrRunNotFound) {
			t.Fatal("跨团队读取成功")
		}
	}
	for _, tenant := range []string{"team", " team "} {
		if _, err := st.GetConversation(t.Context(), tenant, "other-user", "own"); !errors.Is(err, ErrConversationNotFound) {
			t.Fatal("Admin 读取了他人私有会话")
		}
		if _, err := st.AppendMessage(t.Context(), AppendMessageParams{TenantID: tenant, UserID: "other-user",
			ConversationID: "own", ID: "forged", Role: MessageRoleUser, Content: "forged"}); !errors.Is(err, ErrConversationNotFound) {
			t.Fatal("他人追加消息成功")
		}
	}
	// 不同用户同键成功，同一用户跨会话同键冲突；正常重放不创建第二条消息。
	_, err := st.CreateConversation(t.Context(), CreateConversationParams{TenantID: "team", UserID: "other-user", ID: "other"})
	if err != nil {
		t.Fatal(err)
	}
	p := startRunParams("other", "other-run", "question")
	p.TenantID, p.UserID, p.IdempotencyKey = "team", "other-user", "shared-key"
	run, created, err := st.StartRun(t.Context(), p)
	if err != nil || !created {
		t.Fatalf("不同用户同键冲突: %v", err)
	}
	again, created, err := st.StartRun(t.Context(), p)
	if err != nil || created || again.ID != run.ID {
		t.Fatal("用户范围内重放失败")
	}
	_, err = st.FailRun(t.Context(), FailRunParams{TenantID: "team", UserID: "other-user", RunID: run.ID,
		Status: RunStatusFailed, ErrorCode: "INTERNAL_ERROR"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateConversation(t.Context(), CreateConversationParams{TenantID: "team", UserID: "other-user", ID: "another"})
	if err != nil {
		t.Fatal(err)
	}
	p.ConversationID, p.RunID, p.UserMessageID = "another", "another-run", "another-message"
	if _, _, err := st.StartRun(t.Context(), p); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("同用户跨会话复用键未拒绝: %v", err)
	}
}

// 在升级前写真实旧表，避免通过移除新约束伪造正常迁移成功。
func claimHistoryFixture(t *testing.T) *Store {
	t.Helper()
	st, _ := newIntegrationStore(t)
	history := map[string]string{}
	for _, name := range []string{"0001_core.sql", "0002_documents.sql", "0003_document_answer.sql", "0004_identity.sql"} {
		data, err := fs.ReadFile(embeddedMigrations, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}
		history[name] = string(data)
	}
	if err := migrate(t.Context(), st.pool, st.timeout, mapFSOf(history)); err != nil {
		t.Fatal(err)
	}
	seedIdentitySchema(t, st)
	mustExec(t, st, `insert into conversations(tenant_id,id,title) values ('local','history','old'),('other','foreign','foreign');
		insert into messages(tenant_id,conversation_id,id,sequence,role,content) values ('local','history','old-message',1,'user','old')`)
	insertLegacyRunFixture(t, st, "history", "old-run", "running", "", "", "", "")
	mustMigrate(t, st)
	return st
}

func claimBusinessSnapshot(t *testing.T, st *Store, stripOwner bool) []string {
	t.Helper()
	var values []string
	for _, table := range []string{"conversations", "agent_runs", "messages", "tool_calls"} {
		expr := "to_jsonb(t)"
		if stripOwner {
			expr += "-'created_by'"
		}
		var value string
		if err := st.pool.QueryRow(t.Context(), "select coalesce(jsonb_agg("+expr+" order by t.id),'[]')::text from "+table+" t").Scan(&value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	return values
}

func TestIntegrationClaimLocalConversations(t *testing.T) {
	t.Run("concurrent claim", func(t *testing.T) {
		st := claimHistoryFixture(t)
		start := make(chan struct{})
		results := make([]ConversationClaimResult, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results[i], errs[i] = st.ClaimLocalConversations(t.Context())
			}()
		}
		close(start)
		wg.Wait()
		if errs[0] != nil || errs[1] != nil || results[0].Conversations+results[1].Conversations != 1 ||
			results[0].Runs+results[1].Runs != 1 {
			t.Fatal("并发认领失败或重复计数")
		}
	})
	t.Run("success and repeated", func(t *testing.T) {
		st := claimHistoryFixture(t)
		before := claimBusinessSnapshot(t, st, true)
		if _, err := st.GetConversation(t.Context(), "local", "owner", "history"); !errors.Is(err, ErrConversationNotFound) {
			t.Fatal("未认领历史可见")
		}
		got, err := st.ClaimLocalConversations(t.Context())
		if err != nil || got != (ConversationClaimResult{Conversations: 1, Runs: 1}) {
			t.Fatalf("认领失败: %v", err)
		}
		if !reflect.DeepEqual(before, claimBusinessSnapshot(t, st, true)) {
			t.Fatal("认领改写了业务数据")
		}
		if _, err := st.GetRunResult(t.Context(), "local", "owner", "old-run"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetConversation(t.Context(), "other", "owner", "foreign"); !errors.Is(err, ErrConversationNotFound) {
			t.Fatal("认领影响其他团队")
		}
		got, err = st.ClaimLocalConversations(t.Context())
		if err != nil || got != (ConversationClaimResult{}) {
			t.Fatal("重复认领不幂等")
		}
	})
	t.Run("idempotency conflict rolls back", func(t *testing.T) {
		st := claimHistoryFixture(t)
		_, err := st.CreateConversation(t.Context(), CreateConversationParams{TenantID: "local", UserID: "owner", ID: "new"})
		if err != nil {
			t.Fatal(err)
		}
		p := startRunParams("new", "new-run", "question")
		p.UserID, p.IdempotencyKey = "owner", "key_old-run"
		if _, _, err := st.StartRun(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		before := claimBusinessSnapshot(t, st, false)
		got, err := st.ClaimLocalConversations(t.Context())
		if !errors.Is(err, ErrConversationClaimIdempotencyConflict) || got != (ConversationClaimResult{}) {
			t.Fatalf("冲突分类错误: %v", err)
		}
		if !reflect.DeepEqual(before, claimBusinessSnapshot(t, st, false)) {
			t.Fatal("认领失败未整体回滚")
		}
	})
	t.Run("ownership conflict", func(t *testing.T) {
		st := claimHistoryFixture(t)
		mustExec(t, st, `update conversations set created_by='member' where id='history'`)
		before := claimBusinessSnapshot(t, st, false)
		_, err := st.ClaimLocalConversations(t.Context())
		if !errors.Is(err, ErrConversationOwnershipConflict) || !reflect.DeepEqual(before, claimBusinessSnapshot(t, st, false)) {
			t.Fatal("归属矛盾未拒绝或改写了数据")
		}
	})
	t.Run("missing owner", func(t *testing.T) {
		st, _ := newIntegrationStore(t)
		mustMigrate(t, st)
		_, err := st.ClaimLocalConversations(t.Context())
		if !errors.Is(err, ErrIdentityNotInitialized) {
			t.Fatal(err)
		}
	})
}
