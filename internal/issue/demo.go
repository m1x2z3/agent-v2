// Package issue 承载 Issue 查询与外发编排；演示数据只用于本机合成种子。
package issue

import (
	"fmt"

	"agent-v2/internal/store"
)

// DemoDatasetVersion 标识固定的 50 条演示数据；内容变化时必须升级版本，
// 不能沿用同一标识下的旧白名单候选。
const DemoDatasetVersion = "issue-demo-v1"

// DemoIssueCount 固定演示数据条数，避免调用方假设“差不多 50 条”。
const DemoIssueCount = 50

// demoTopics 提供 10 个可检查的非敏感主题；每个主题重复 5 次并带序号，
// 形成相似标题，覆盖人工检查相似内容时的场景。
var demoTopics = []struct {
	title       string
	description string
}{
	{"登录页验证码不刷新", "用户反馈登录页验证码过期后无法刷新，需要确认前端计时器与服务端会话的交互。"},
	{"导出报表偶发空白页", "导出较大报表时偶发出现空白页，需核对分页参数与下载超时设置。"},
	{"批量导入提示重复编号", "批量导入相同模板时提示编号重复，需要确认导入前的去重规则。"},
	{"通知邮件延迟发送", "部分通知邮件延迟数分钟才发送，需检查队列重试与退避配置。"},
	{"移动端列表滚动卡顿", "长列表滚动时出现卡顿，需要确认是否存在重复渲染。"},
	{"权限变更后页面未刷新", "成员角色调整后页面仍显示旧入口，需要确认前端缓存策略。"},
	{"搜索结果排序不稳定", "相同关键词多次搜索顺序不同，需要确认排序键是否唯一。"},
	{"上传大文件进度停滞", "上传接近上限的文件时进度条停滞，需要检查分片重试逻辑。"},
	{"时区显示与配置不一致", "部分页面显示的时区与团队配置不一致，需要核对默认时区来源。"},
	{"重复提交产生两条记录", "网络较慢时重复点击提交会产生两条记录，需要确认幂等键。"},
}

// DemoIssues 返回当前团队的固定演示数据副本；每次调用返回新切片，
// 调用方修改不会影响后续导入或候选输出。
func DemoIssues(tenantID string) []store.Issue {
	issues := make([]store.Issue, 0, DemoIssueCount)
	statuses := []store.IssueStatus{
		store.IssueStatusOpen,
		store.IssueStatusInProgress,
		store.IssueStatusResolved,
		store.IssueStatusClosed,
	}
	assignees := []string{"alice", "bob", "carol", "dave", ""}
	for i := 0; i < DemoIssueCount; i++ {
		topic := demoTopics[i%len(demoTopics)]
		round := i/len(demoTopics) + 1
		kind := store.IssueKindBug
		if i%2 == 1 {
			kind = store.IssueKindRequirement
		}
		issues = append(issues, store.Issue{
			TenantID:    tenantID,
			IssueID:     fmt.Sprintf("ISSUE-%03d", i+1),
			Title:       fmt.Sprintf("%s（场景 %d）", topic.title, round),
			Description: fmt.Sprintf("%s这是 issue-demo-v1 的合成演示内容，编号 ISSUE-%03d。", topic.description, i+1),
			Kind:        kind,
			Status:      statuses[i%len(statuses)],
			Assignee:    assignees[i%len(assignees)],
		})
	}
	return issues
}
