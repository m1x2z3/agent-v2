package auth

import (
	"context"
	"errors"

	"agent-v2/internal/store"
)

var ErrPermissionDenied = errors.New("auth: operation not permitted")

// Operation 只列出本阶段已有业务操作，不接收任意资源名或动态注册策略。
type Operation string

const (
	OperationReadConversation     Operation = "read_conversation"
	OperationReadMessages         Operation = "read_messages"
	OperationReadRun              Operation = "read_run"
	OperationCreateConversation   Operation = "create_conversation"
	OperationAppendMessage        Operation = "append_message"
	OperationCreateRun            Operation = "create_run"
	OperationRunAgent             Operation = "run_agent"
	OperationSearchDocuments      Operation = "search_documents"
	OperationImportDocuments      Operation = "import_documents"
	OperationGetIssue             Operation = "get_issue"
	OperationRequestCreateIssue   Operation = "request_create_issue"
	OperationReadApproval         Operation = "read_approval"
	OperationDecideApproval       Operation = "decide_approval"
	OperationReconcileIssueRun    Operation = "reconcile_issue_run"
	OperationCancelRun            Operation = "cancel_run"
	OperationSeedIssues           Operation = "seed_issues"
	OperationListRecentCommits    Operation = "list_recent_commits"
	OperationPreviewRecentCommits Operation = "preview_recent_commits"
	OperationSearchErrorLogs      Operation = "search_error_logs"
	OperationSeedErrorLogs        Operation = "seed_error_logs"
	OperationReadTeamMembers      Operation = "read_team_members"
	OperationManageTeamMembers    Operation = "manage_team_members"
)

// Authorize 检查可信 Context 中的身份快照是否具有该操作所需的角色。
// 它不查数据库；工具执行前仍须复查当前账号及成员，不能把此快照当权限缓存。
// 角色允许不等于资源可访问：私有归属和模型访问白名单仍由各自业务边界检查。
func Authorize(ctx context.Context, operation Operation) (CurrentIdentity, error) {
	if ctx == nil {
		return CurrentIdentity{}, ErrIdentityContext
	}
	if err := ctx.Err(); err != nil {
		return CurrentIdentity{}, err
	}
	identity, ok := IdentityFromContext(ctx)
	if !ok {
		return CurrentIdentity{}, ErrUnauthenticated
	}
	if !roleAllows(identity.Membership.Role, operation) {
		// 未知角色、未知操作和角色不足均拒绝；错误不拼接身份或调用方提供的操作值。
		return CurrentIdentity{}, ErrPermissionDenied
	}
	return identity, nil
}

func roleAllows(role store.MembershipRole, operation Operation) bool {
	// 显式列举允许组合，避免角色字符串排序、默认等级或可变全局 map 意外放行。
	switch operation {
	case OperationReadConversation, OperationReadMessages, OperationReadRun:
		switch role {
		case store.RoleViewer, store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationCreateConversation, OperationAppendMessage, OperationCreateRun,
		OperationRunAgent, OperationSearchDocuments:
		// POST 重放仍属于创建 Run；时间工具使用 Agent 执行权限，Viewer 均不能绕过。
		switch role {
		case store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationImportDocuments:
		// 更新文档与导入使用同一权限；Admin 不因角色较高而获得他人的私有资源。
		switch role {
		case store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationGetIssue:
		// Viewer 不能执行 Issue 工具；团队内查询不区分项目或逐条授权。
		switch role {
		case store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationRequestCreateIssue, OperationReconcileIssueRun, OperationCancelRun:
		// 核对要求仍有申请资格，Store 另查本人归属；两种操作都不授予审批权限。
		switch role {
		case store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationReadApproval:
		// 审批详情仍由 Store 限制为实际参与者；这里只做入口角色门槛。
		switch role {
		case store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationDecideApproval:
		// 只有 Maintainer/Admin 可决定；指定审批人和禁止自审由事务内检查。
		switch role {
		case store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationSeedIssues:
		// 种子导入只允许当前团队 Admin，不是全平台初始化权限。
		switch role {
		case store.RoleAdmin:
			return true
		}
	case OperationListRecentCommits:
		// 提交摘要只读查询；Viewer 不能执行任何新工具。
		switch role {
		case store.RoleDeveloper, store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationPreviewRecentCommits:
		// 本机预览会读取当前团队的未批准提交候选，只允许该团队 Admin。
		// 仓库登记/启停是可信 Owner 的数据库运维入口，不使用业务 Token 角色。
		switch role {
		case store.RoleAdmin:
			return true
		}
	case OperationSearchErrorLogs:
		// 日志是团队级资源；Developer/Viewer 不能通过工具读取。
		switch role {
		case store.RoleMaintainer, store.RoleAdmin:
			return true
		}
	case OperationSeedErrorLogs:
		// 固定日志种子只允许当前团队 Admin，不是全平台初始化权限。
		switch role {
		case store.RoleAdmin:
			return true
		}
	case OperationReadTeamMembers, OperationManageTeamMembers:
		// 团队成员列表与成员管理都只允许当前团队 Admin；可信 Owner 命令不走这里。
		switch role {
		case store.RoleAdmin:
			return true
		}
	}
	return false
}
