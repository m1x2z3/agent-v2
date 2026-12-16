package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

type proposalRechecker struct {
	identity auth.CurrentIdentity
	err      error
	calls    int
}

func (r *proposalRechecker) Recheck(context.Context) (auth.CurrentIdentity, error) {
	r.calls++
	return r.identity, r.err
}

func assertProposalRedacted(t *testing.T, value any, markers ...string) {
	t.Helper()
	formatted := fmt.Sprintf("%v %+v %#v", value, value, value)
	for _, marker := range markers {
		if strings.Contains(formatted, marker) {
			t.Fatal("proposal or diagnostic exposed private data")
		}
	}
}

func TestPrepareCreateIssue(t *testing.T) {
	raw := json.RawMessage(`{"title":"Synthetic","description":"Body","kind":"bug"}`)
	proposal, err := PrepareCreateIssue(t.Context(), testRechecker{}, raw)
	if err != nil {
		t.Fatal("valid proposal rejected")
	}
	if !regexp.MustCompile(`^op_[0-9a-f]{32}$`).MatchString(proposal.OperationID) ||
		!regexp.MustCompile(`^NEW-[0-9a-f]{32}$`).MatchString(proposal.IssueID) ||
		proposal.Status != store.IssueStatusOpen || proposal.Risk != "high" || proposal.ToolVersion != 1 ||
		proposal.Description != "Body" || proposal.Kind != store.IssueKindBug ||
		proposal.TenantID != "local" || proposal.CreatedBy != "user-1" || proposal.Title != "Synthetic" {
		t.Fatal("unexpected proposal binding")
	}
	assertProposalRedacted(t, proposal, proposal.OperationID, proposal.IssueID, proposal.Title, proposal.Description, proposal.CreatedBy)

	executor := newFixedExecutor(t)
	for _, def := range executor.Definitions() {
		if def.Name == "create_issue" {
			t.Fatal("proposal published in the executor catalog")
		}
	}
	for _, input := range []json.RawMessage{raw, json.RawMessage(`{"approved":true}`)} {
		got, err := executor.Invoke(authedContext(), "create_issue", input)
		if !errors.Is(err, ErrUnknownTool) || got.Output != nil {
			t.Fatal("proposal exposed as a callable tool")
		}
	}
}

func TestPrepareCreateIssueBounds(t *testing.T) {
	encode := func(title, body string) string {
		raw, err := json.Marshal(map[string]string{"title": title, "description": body, "kind": "requirement"})
		if err != nil {
			t.Fatal("fixture encoding failed")
		}
		return string(raw)
	}
	title, body := " "+strings.Repeat("中", 199), strings.Repeat("界", 1365)+" "
	raw := encode(title, body)
	raw += strings.Repeat(" ", 8192-len(raw))
	p, err := PrepareCreateIssue(t.Context(), testRechecker{}, json.RawMessage(raw))
	if err != nil || p.Title != title || p.Description != body || p.Kind != store.IssueKindRequirement {
		t.Fatal("exact limits rejected or input changed")
	}
	args, err := ParseCreateIssueArguments(json.RawMessage(raw))
	if err != nil || args != (CreateIssueArguments{Title: p.Title, Description: p.Description, Kind: p.Kind}) {
		t.Fatal("纯解析与提案入口对中文、空白或边界长度的处理不一致")
	}
	assertProposalRedacted(t, args, title, body)
	invalid := []string{
		`{}`, `{"title":"Synthetic","description":"Body","kind":"other"}`,
		`{"title":" ","description":"Body","kind":"bug"}`,
		`{"title":"Synthetic","description":" ","kind":"bug"}`,
		`{"title":"Synthetic","description":"Body","kind":"bug","extra":1}`,
		`{"title":"Synthetic","description":"Body","kind":"bug"} trailing`,
		`{"title":"Synthetic","description":"Body","kind":"bug","title":"dup"}`,
		`{"private-key":1,"private-key":2}`, `{"private-key":"private-value"}`,
		`{"Title":"x","description":"y","kind":"bug"}`, `{"title":null,"description":"y","kind":"bug"}`,
		`{"title":"x","description":null,"kind":"bug"}`, `{"title":"x","description":"y","kind":null}`,
		`{"title":42,"description":"y","kind":"bug"}`, `{"title":"x","kind":"bug"}`,
		`{"title":"x","description":"y"}`, `{"description":"y","kind":"bug"}`, `null`, `[]`, "",
		raw + " ", encode(title+"x", body), encode(title, body+"x"), encode("a\x00b", "y"), encode("x", "y\x00z"),
		encode("x", "y") + " {}", "{\"title\":\"\xff\",\"description\":\"y\",\"kind\":\"bug\"}",
	}
	for _, field := range []string{"tenant_id", "user_id", "created_by", "issue_id", "operation_id", "tool_version", "status", "assignee", "risk", "approved", "target"} {
		invalid = append(invalid, `{"title":"x","description":"y","kind":"bug","`+field+`":true}`)
	}
	rechecker := &proposalRechecker{identity: testIdentity()}
	for i, input := range invalid {
		args, parseErr := ParseCreateIssueArguments(json.RawMessage(input))
		if args != (CreateIssueArguments{}) || !errors.Is(parseErr, ErrInvalidArguments) {
			t.Fatalf("纯解析未拒绝非法输入 %d", i)
		}
		assertProposalRedacted(t, parseErr, "private-", "Synthetic", "Body")
		got, err := PrepareCreateIssue(t.Context(), rechecker, json.RawMessage(input))
		if got != (CreateIssueProposal{}) || !errors.Is(err, ErrInvalidArguments) || rechecker.calls != 0 {
			t.Fatalf("invalid case %d was not rejected before identity lookup", i)
		}
		assertProposalRedacted(t, err, "private-", "Synthetic", "Body")
	}
}

func TestPrepareCreateIssueIdentityAndRandomness(t *testing.T) {
	raw := json.RawMessage(`{"kind":"bug","description":"Body","title":"Synthetic"}`)
	identity := testIdentity()
	identity.Membership.TenantID = "other-team"
	ctx, err := auth.WithIdentity(t.Context(), identity)
	if err != nil {
		t.Fatal("identity setup failed")
	}
	for _, role := range []store.MembershipRole{store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin, store.RoleViewer} {
		identity.Membership.Role = role
		rechecker := &proposalRechecker{identity: identity}
		source := bytes.NewReader(append(bytes.Repeat([]byte{0xaa}, 16), bytes.Repeat([]byte{0x01}, 16)...))
		got, err := prepareCreateIssue(ctx, rechecker, raw, source)
		if rechecker.calls != 1 {
			t.Fatal("current identity not checked exactly once")
		}
		if role == store.RoleViewer {
			if !errors.Is(err, auth.ErrPermissionDenied) || got != (CreateIssueProposal{}) || source.Len() != 32 {
				t.Fatal("downgraded identity reused stale permission")
			}
			continue
		}
		if err != nil || got.TenantID != "other-team" || got.CreatedBy != identity.UserID ||
			got.OperationID != "op_"+strings.Repeat("a", 32) || got.IssueID != "NEW-"+strings.Repeat("01", 16) {
			t.Fatal("current team or independent random values not bound")
		}
	}
	for _, cause := range []error{auth.ErrUnauthenticated, auth.ErrTenantAccessDenied, errors.New("private-identity-fault")} {
		got, err := PrepareCreateIssue(ctx, &proposalRechecker{err: cause}, raw)
		if !errors.Is(err, cause) || got != (CreateIssueProposal{}) {
			t.Fatal("identity failure lost or proposal returned")
		}
		assertProposalRedacted(t, err, "private-")
	}
	cause := errors.New("private-random-failure")
	for _, n := range []int{0, 16, 31} {
		source := io.MultiReader(bytes.NewReader(make([]byte, n)), failingReader{cause})
		got, err := prepareCreateIssue(authedContext(), testRechecker{}, raw, source)
		if !errors.Is(err, ErrCreateIssueProposal) || !errors.Is(err, cause) || got != (CreateIssueProposal{}) {
			t.Fatal("random failure lost or partial proposal returned")
		}
		assertProposalRedacted(t, err, "private-")
	}
}
