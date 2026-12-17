package auth

import (
	"context"
	"errors"
	"testing"

	"agent-v2/internal/store"
)

func TestAuthorizeRoleMatrix(t *testing.T) {
	cases := []struct {
		role store.MembershipRole
		op   Operation
		want bool
	}{
		{store.RoleViewer, OperationReadConversation, true},
		{store.RoleViewer, OperationReadMessages, true},
		{store.RoleViewer, OperationReadRun, true},
		{store.RoleViewer, OperationCreateConversation, false},
		{store.RoleDeveloper, OperationCreateConversation, true},
		{store.RoleDeveloper, OperationSearchDocuments, true},
		{store.RoleDeveloper, OperationCreateRun, true},
		{store.RoleDeveloper, OperationImportDocuments, false},
		{store.RoleMaintainer, OperationImportDocuments, true},
		{store.RoleAdmin, OperationImportDocuments, true},
		{store.RoleAdmin, OperationCreateRun, true},
		{store.RoleViewer, OperationGetIssue, false},
		{store.RoleDeveloper, OperationGetIssue, true},
		{store.RoleMaintainer, OperationGetIssue, true},
		{store.RoleAdmin, OperationGetIssue, true},
		{store.RoleViewer, OperationRequestCreateIssue, false},
		{store.RoleDeveloper, OperationRequestCreateIssue, true},
		{store.RoleMaintainer, OperationRequestCreateIssue, true},
		{store.RoleAdmin, OperationRequestCreateIssue, true},
		// 核对会写入失败终态，Viewer 虽能读取本人历史也不能核对。
		{store.RoleViewer, OperationReconcileIssueRun, false},
		{store.RoleDeveloper, OperationReconcileIssueRun, true},
		{store.RoleMaintainer, OperationReconcileIssueRun, true},
		{store.RoleAdmin, OperationReconcileIssueRun, true},
		{store.RoleViewer, OperationReadApproval, false},
		{store.RoleDeveloper, OperationReadApproval, true},
		{store.RoleMaintainer, OperationReadApproval, true},
		{store.RoleAdmin, OperationReadApproval, true},
		{store.RoleViewer, OperationDecideApproval, false},
		{store.RoleDeveloper, OperationDecideApproval, false},
		{store.RoleMaintainer, OperationDecideApproval, true},
		{store.RoleAdmin, OperationDecideApproval, true},
		{store.RoleViewer, OperationSeedIssues, false},
		{store.RoleDeveloper, OperationSeedIssues, false},
		{store.RoleMaintainer, OperationSeedIssues, false},
		{store.RoleAdmin, OperationSeedIssues, true},
		{store.RoleViewer, OperationListRecentCommits, false},
		{store.RoleDeveloper, OperationListRecentCommits, true},
		{store.RoleMaintainer, OperationListRecentCommits, true},
		{store.RoleAdmin, OperationListRecentCommits, true},
		{store.RoleViewer, OperationPreviewRecentCommits, false},
		{store.RoleDeveloper, OperationPreviewRecentCommits, false},
		{store.RoleMaintainer, OperationPreviewRecentCommits, false},
		{store.RoleAdmin, OperationPreviewRecentCommits, true},
		{store.RoleViewer, OperationSearchErrorLogs, false},
		{store.RoleDeveloper, OperationSearchErrorLogs, false},
		{store.RoleMaintainer, OperationSearchErrorLogs, true},
		{store.RoleAdmin, OperationSearchErrorLogs, true},
		{store.RoleViewer, OperationSeedErrorLogs, false},
		{store.RoleDeveloper, OperationSeedErrorLogs, false},
		{store.RoleMaintainer, OperationSeedErrorLogs, false},
		{store.RoleAdmin, OperationSeedErrorLogs, true},
	}
	for _, operation := range []Operation{OperationReadTeamMembers, OperationManageTeamMembers} {
		for _, role := range []store.MembershipRole{store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin} {
			cases = append(cases, struct {
				role store.MembershipRole
				op   Operation
				want bool
			}{role: role, op: operation, want: role == store.RoleAdmin})
		}
	}
	for _, tc := range cases {
		ctx, err := WithIdentity(context.Background(), CurrentIdentity{
			UserID: "user-1",
			Membership: store.Membership{
				TenantID: "team-1", Role: tc.role,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = Authorize(ctx, tc.op)
		if tc.want && err != nil {
			t.Fatalf("role=%s op=%s denied: %v", tc.role, tc.op, err)
		}
		if !tc.want && !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("role=%s op=%s error=%v, want permission denied", tc.role, tc.op, err)
		}
	}
}

func TestAuthorizeRequiresIdentity(t *testing.T) {
	if _, err := Authorize(context.Background(), OperationReadConversation); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("missing identity not rejected")
	}
	ctx, err := WithIdentity(context.Background(), CurrentIdentity{
		UserID:     "user-1",
		Membership: store.Membership{TenantID: "team-1", Role: "unknown"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Authorize(ctx, OperationReadConversation); !errors.Is(err, ErrPermissionDenied) {
		t.Fatal("unknown role was allowed")
	}
}
