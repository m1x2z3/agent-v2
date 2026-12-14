package mcpclient_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/issue"
	"agent-v2/internal/mcpclient"
	"agent-v2/internal/mcpserver"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

type identityStore struct{}

func (identityStore) GetUserIdentity(_ context.Context, userID, tenantID string) (store.UserIdentity, error) {
	return store.UserIdentity{
		UserID: userID, Username: "synthetic-user",
		Membership: &store.Membership{TenantID: tenantID, Role: store.RoleDeveloper},
	}, nil
}

type scopedIssues struct{}

func (scopedIssues) GetIssue(ctx context.Context, tenant, id string) (store.Issue, error) {
	current, ok := auth.IdentityFromContext(ctx)
	if !ok || current.Membership.TenantID != tenant {
		return store.Issue{}, errors.New("身份与查询范围不一致")
	}
	return store.Issue{TenantID: tenant, IssueID: id, Title: "Synthetic",
		Description: current.UserID + "/" + tenant + "/" + id, Kind: store.IssueKindBug, Status: store.IssueStatusOpen}, nil
}

func TestConcurrentMCPDelegations(t *testing.T) {
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32)))
	manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: secret, Issuer: "mcp", Audience: "mcp"})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := auth.NewIdentityService(identityStore{}, manager)
	if err != nil {
		t.Fatal(err)
	}
	d, err := auth.NewMCPDelegation(ids, manager)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := issue.NewReader(scopedIssues{}, approved(true), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := mcpserver.NewHandler(ids, tool.NewExecutor(nil, ids, reader, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") == "tools/call" {
			calls.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer s.Close()
	client, err := mcpclient.NewClient(s.URL+"/mcp", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 同一团队不同用户、同一用户不同团队共用同一个 Client，服务端按实际身份生成标记。
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 12 {
		wg.Go(func() {
			user, tenant, id := fmt.Sprintf("user-%d", i%2), fmt.Sprintf("team-%d", i%3), fmt.Sprintf("ISSUE-%03d", i)
			ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{UserID: user, Membership: store.Membership{TenantID: tenant, Role: store.RoleDeveloper}, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Error(err)
				return
			}
			<-start
			result, err := client.InvokeGetIssue(ctx, d, []byte(fmt.Sprintf(`{"issue_id":%q}`, id)))
			if err != nil || !strings.Contains(string(result.Output), user+"/"+tenant+"/"+id) {
				t.Errorf("并发调用 %d 身份或结果不匹配: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if calls.Load() != 12 {
		t.Fatalf("实际工具调用次数=%d", calls.Load())
	}
}

type budgetIdentityStore struct {
	reads    int
	deadline time.Time
}

func (s *budgetIdentityStore) GetUserIdentity(ctx context.Context, _, _ string) (store.UserIdentity, error) {
	s.reads++
	s.deadline, _ = ctx.Deadline()
	<-ctx.Done()
	return store.UserIdentity{}, ctx.Err()
}

func TestMCPBudgetStartsBeforeDelegation(t *testing.T) {
	db := &budgetIdentityStore{}
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32)))
	manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: secret, Issuer: "mcp", Audience: "mcp"})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := auth.NewIdentityService(db, manager)
	if err != nil {
		t.Fatal(err)
	}
	d, err := auth.NewMCPDelegation(ids, manager)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(500) }))
	defer s.Close()
	client, err := mcpclient.NewClient(s.URL+"/mcp", 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := auth.WithIdentity(t.Context(), auth.CurrentIdentity{UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleDeveloper}, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.InvokeGetIssue(ctx, d, []byte(`{"extra":true}`)); !errors.Is(err, tool.ErrInvalidArguments) || db.reads != 0 {
		t.Fatal("非法参数触发了身份查询")
	}
	before := time.Now()
	_, err = client.InvokeGetIssue(ctx, d, []byte(`{"issue_id":"ISSUE-001"}`))
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || db.reads != 1 || db.deadline.Before(before) || db.deadline.After(before.Add(time.Second)) || requests.Load() != 0 {
		t.Fatalf("身份复查没有使用 MCP 总预算: %v", err)
	}
}

type rechecker struct{}

func (rechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	return auth.CurrentIdentity{
		UserID: "user", Membership: store.Membership{TenantID: "team", Role: store.RoleDeveloper},
	}, nil
}

type issueStore struct{ item store.Issue }

func (s issueStore) GetIssue(context.Context, string, string) (store.Issue, error) {
	return s.item, nil
}

type approved bool

func (a approved) IsApproved(string, string, string) bool { return bool(a) }

func TestClientCallGetIssue(t *testing.T) {
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", 32)))
	manager, err := auth.NewMCPTokenManager(auth.MCPJWTConfig{Secret: secret, Issuer: "client-test", Audience: "client-test-aud"})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewIdentityService(identityStore{}, manager)
	if err != nil {
		t.Fatal(err)
	}
	item := store.Issue{
		TenantID: "team", IssueID: "ISSUE-001", Title: "Synthetic",
		Description: "Synthetic body", Kind: store.IssueKindBug, Status: store.IssueStatusOpen,
	}
	reader, err := issue.NewReader(issueStore{item: item}, approved(true), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	executor := tool.NewExecutor(nil, rechecker{}, reader, nil, nil)
	handler, err := mcpserver.NewHandler(identity, executor)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	token, err := manager.Sign("user", "team", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	client, err := mcpclient.NewClient(server.URL+"/mcp", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.CallGetIssue(context.Background(), "team", token, time.Now().Add(time.Minute), []byte(`{"issue_id":"ISSUE-001"}`))
	if err != nil || result.ToolName != tool.NameGetIssue || !strings.Contains(string(result.Output), `"found":true`) {
		t.Fatalf("call = %+v, %v", result, err)
	}
	if _, err := client.CallGetIssue(context.Background(), "team", token, time.Now().Add(-time.Second), []byte(`{"issue_id":"ISSUE-001"}`)); !errors.Is(err, mcpclient.ErrExpiredCredential) {
		t.Fatalf("expired = %v", err)
	}
	if _, err := client.CallGetIssue(context.Background(), "team", token, time.Now().Add(time.Minute), []byte(`{"issue_id":"ISSUE-001","extra":1}`)); !errors.Is(err, tool.ErrInvalidArguments) {
		t.Fatalf("invalid args = %v", err)
	}
}
