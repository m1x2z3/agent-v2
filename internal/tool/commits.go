package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"agent-v2/internal/gitrepo"
)

const (
	maxCommitToolOutputBytes = 64 << 10
	commitDataSource         = "local_git"
	defaultCommitLimit       = 5
	maxCommitLimit           = 20
)

// ErrCommitLookupFailed 表示查库/目录/Git 读取失败；HTTP 层映射为内部错误。
var ErrCommitLookupFailed = errors.New("tool: commit lookup failed")

// ListRecentCommitsDefinition 返回本地 Prompt 目录和 MCP 适配共用的 Git 工具定义。
func ListRecentCommitsDefinition() Definition {
	return Definition{
		Name:            NameListRecentCommits,
		Description:     "查询当前团队已登记的本地 Git 仓库 main 第一父链提交摘要。repository_id 必填；目标不明确时应请用户补充，不要猜测或默认选择。limit 可选，默认 5，最多 20。",
		ArgumentsSchema: `{"repository_id":"app-api","limit":5}`,
	}
}

// commitArguments 严格区分“省略 limit”和显式 null；仓库 ID 不接受空值。
type commitArguments struct {
	RepositoryID string          `json:"repository_id"`
	Limit        json.RawMessage `json:"limit"`
}

// commitOutput 只包含允许外发的三个提交字段，不输出作者、正文或文件列表。
type commitOutput struct {
	CommitID    string `json:"commit_id"`
	Subject     string `json:"subject"`
	CommittedAt string `json:"committed_at"`
}

type commitToolOutput struct {
	SchemaVersion int            `json:"schema_version"`
	DataSource    string         `json:"data_source"`
	RepositoryID  string         `json:"repository_id"`
	Branch        string         `json:"branch"`
	Commits       []commitOutput `json:"commits"`
}

// ParseListRecentCommitsArguments 复用 Git 工具的严格参数规则；只校验，不访问 Reader。
func ParseListRecentCommitsArguments(raw json.RawMessage) (string, int, error) {
	var args commitArguments
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) || decodeArguments(raw, &args) != nil {
		return "", 0, fmt.Errorf("%w: commit parameters are invalid", ErrInvalidArguments)
	}
	if !validGitRepositoryToolID(args.RepositoryID) {
		return "", 0, fmt.Errorf("%w: commit parameters are invalid", ErrInvalidArguments)
	}
	limit := defaultCommitLimit
	if len(args.Limit) != 0 {
		// 显式 null、浮点、字符串和越界值均拒绝，不进行隐式默认。
		if string(args.Limit) == "null" || json.Unmarshal(args.Limit, &limit) != nil ||
			limit < 1 || limit > maxCommitLimit {
			return "", 0, fmt.Errorf("%w: commit parameters are invalid", ErrInvalidArguments)
		}
	}
	return args.RepositoryID, limit, nil
}

func (e *Executor) listRecentCommits(ctx context.Context, raw json.RawMessage, tenantID string) (json.RawMessage, error) {
	repositoryID, limit, err := ParseListRecentCommitsArguments(raw)
	if err != nil {
		return nil, err
	}

	result, err := e.commits.ListRecentCommits(ctx, tenantID, repositoryID, limit)
	if err != nil {
		// 不可用/未批准保留原分类；其他失败统一为内部查询失败。
		return nil, &commitToolError{cause: err}
	}
	output := commitToolOutput{
		SchemaVersion: 1, DataSource: commitDataSource,
		RepositoryID: result.RepositoryID, Branch: "main",
		Commits: make([]commitOutput, 0, len(result.Commits)),
	}
	for _, commit := range result.Commits {
		output.Commits = append(output.Commits, commitOutput{
			CommitID: commit.ID, Subject: commit.Subject,
			CommittedAt: commit.CommittedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return nil, fmt.Errorf("%w: commit result could not be encoded", ErrToolFailed)
	}
	// 超限明确失败，不截断提交列表或标题。
	if len(encoded) > maxCommitToolOutputBytes {
		return nil, fmt.Errorf("%w: commit result exceeds %d bytes", ErrToolFailed, maxCommitToolOutputBytes)
	}
	return encoded, nil
}

// validGitRepositoryToolID 与仓库表/配置保持一致，只校验不修剪。
func validGitRepositoryToolID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	c := value[0]
	if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// commitToolError 保留 Reader 的分类；对外只输出固定文本。
type commitToolError struct {
	cause error
}

func (e *commitToolError) Error() string {
	switch {
	case errors.Is(e.cause, gitrepo.ErrRepositoryUnavailable):
		return "tool: repository unavailable"
	case errors.Is(e.cause, gitrepo.ErrModelAccessNotApproved):
		return "tool: commit model access not approved"
	default:
		return "tool: commit lookup failed"
	}
}

func (e *commitToolError) Unwrap() error { return e.cause }

func (e *commitToolError) Is(target error) bool {
	switch {
	case errors.Is(e.cause, gitrepo.ErrRepositoryUnavailable):
		return target == gitrepo.ErrRepositoryUnavailable
	case errors.Is(e.cause, gitrepo.ErrModelAccessNotApproved):
		return target == gitrepo.ErrModelAccessNotApproved
	default:
		return target == ErrCommitLookupFailed
	}
}
