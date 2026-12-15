package tool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"
)

const (
	createIssueToolVersion = 1
	createIssueRisk        = "high"
	createOperationPrefix  = "op_"
	createIssueIDPrefix    = "NEW-"
)

// ErrCreateIssueProposal 表示提案无法在本地安全生成，不能作为参数错误或权限拒绝。
var ErrCreateIssueProposal = errors.New("tool: create issue proposal unavailable")

// 依赖错误只允许解包分类，不能把随机源或身份查询的诊断带入日志。
type createIssueDependencyError struct{ cause error }

func (*createIssueDependencyError) Error() string      { return "tool: create issue dependency failed" }
func (e *createIssueDependencyError) GoString() string { return e.Error() }
func (e *createIssueDependencyError) Unwrap() error    { return e.cause }

// CreateIssueProposal 是写入前的类型化提案；它不是授权凭据，也不持久化原 JWT。
type CreateIssueProposal struct {
	OperationID string
	IssueID     string
	TenantID    string
	CreatedBy   string
	Title       string
	Description string
	Kind        store.IssueKind
	Status      store.IssueStatus
	ToolVersion int
	Risk        string
}

func (CreateIssueProposal) String() string   { return "tool.CreateIssueProposal{redacted}" }
func (CreateIssueProposal) GoString() string { return "tool.CreateIssueProposal{redacted}" }

type createIssueArguments struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
}

// PrepareCreateIssue 只校验参数、复查身份并生成需要审批的提案，不写数据库。
func PrepareCreateIssue(ctx context.Context, rechecker IdentityRechecker, raw json.RawMessage) (CreateIssueProposal, error) {
	return prepareCreateIssue(ctx, rechecker, raw, rand.Reader)
}

func prepareCreateIssue(ctx context.Context, rechecker IdentityRechecker, raw json.RawMessage, random io.Reader) (CreateIssueProposal, error) {
	if ctx == nil || rechecker == nil {
		return CreateIssueProposal{}, auth.ErrUnauthenticated
	}
	if err := ctx.Err(); err != nil {
		return CreateIssueProposal{}, err
	}
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) {
		return CreateIssueProposal{}, ErrInvalidArguments
	}
	var args createIssueArguments
	if err := decodeArguments(raw, &args); err != nil {
		// 通用解析器可能带有未知或重复的键名，写提案不回显任何输入。
		return CreateIssueProposal{}, ErrInvalidArguments
	}
	if strings.ContainsRune(args.Title, '\x00') || strings.ContainsRune(args.Description, '\x00') {
		return CreateIssueProposal{}, ErrInvalidArguments
	}
	if strings.TrimSpace(args.Title) == "" || utf8.RuneCountInString(args.Title) > 200 {
		return CreateIssueProposal{}, ErrInvalidArguments
	}
	if strings.TrimSpace(args.Description) == "" || len(args.Description) > 4096 {
		return CreateIssueProposal{}, ErrInvalidArguments
	}
	kind := store.IssueKind(args.Kind)
	if kind != store.IssueKindBug && kind != store.IssueKindRequirement {
		return CreateIssueProposal{}, ErrInvalidArguments
	}

	identity, err := rechecker.Recheck(ctx)
	if err != nil {
		return CreateIssueProposal{}, &createIssueDependencyError{cause: err}
	}
	rechecked, err := auth.WithIdentity(ctx, identity)
	if err != nil {
		return CreateIssueProposal{}, err
	}
	authorized, err := auth.Authorize(rechecked, auth.OperationRequestCreateIssue)
	if err != nil {
		return CreateIssueProposal{}, err
	}

	operationID, err := generateCreateID(random, createOperationPrefix)
	if err != nil {
		return CreateIssueProposal{}, err
	}
	issueID, err := generateCreateID(random, createIssueIDPrefix)
	if err != nil {
		return CreateIssueProposal{}, err
	}
	proposal := CreateIssueProposal{
		OperationID: operationID, IssueID: issueID,
		TenantID: authorized.Membership.TenantID, CreatedBy: authorized.UserID,
		Title: args.Title, Description: args.Description,
		Kind: kind, Status: store.IssueStatusOpen,
		ToolVersion: createIssueToolVersion, Risk: createIssueRisk,
	}
	// 提交前仍用完整记录约束复核；生成 ID 后不能绕过 Store 的字段规则。
	if err := store.ValidateIssue(store.Issue{
		TenantID: proposal.TenantID, IssueID: proposal.IssueID,
		Title: proposal.Title, Description: proposal.Description,
		Kind: proposal.Kind, Status: proposal.Status,
	}); err != nil {
		return CreateIssueProposal{}, errors.Join(ErrCreateIssueProposal, err)
	}
	if ctx.Err() != nil {
		return CreateIssueProposal{}, ctx.Err()
	}
	return proposal, nil
}

func generateCreateID(random io.Reader, prefix string) (string, error) {
	var raw [16]byte
	if _, err := io.ReadFull(random, raw[:]); err != nil {
		return "", errors.Join(ErrCreateIssueProposal, &createIssueDependencyError{cause: err})
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}
