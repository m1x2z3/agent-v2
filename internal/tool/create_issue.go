package tool

import (
	"context"
	"crypto/rand"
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

// CreateIssueArguments 是纯解析后的业务参数；不包含身份、编号或审批信息。
type CreateIssueArguments struct {
	Title       string
	Description string
	Kind        store.IssueKind
}

func (CreateIssueArguments) String() string   { return "tool.CreateIssueArguments{redacted}" }
func (CreateIssueArguments) GoString() string { return "tool.CreateIssueArguments{redacted}" }

// ParseCreateIssueArguments 只做参数解析与校验，不查身份、随机源或数据库。
func ParseCreateIssueArguments(raw json.RawMessage) (CreateIssueArguments, error) {
	// 先限制原始参数大小及编码，严格解码时只允许三项业务字段。
	if len(raw) > maxArgumentBytes || !utf8.Valid(raw) {
		return CreateIssueArguments{}, ErrInvalidArguments
	}
	var wire struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Kind        string `json:"kind"`
	}
	if err := decodeArguments(raw, &wire); err != nil {
		return CreateIssueArguments{}, ErrInvalidArguments
	}
	// 标题按字符、描述按字节计量；只判断是否全空白，不改写待审批原文。
	if strings.ContainsRune(wire.Title, '\x00') || strings.ContainsRune(wire.Description, '\x00') {
		return CreateIssueArguments{}, ErrInvalidArguments
	}
	if strings.TrimSpace(wire.Title) == "" || utf8.RuneCountInString(wire.Title) > 200 {
		return CreateIssueArguments{}, ErrInvalidArguments
	}
	if strings.TrimSpace(wire.Description) == "" || len(wire.Description) > 4096 {
		return CreateIssueArguments{}, ErrInvalidArguments
	}
	kind := store.IssueKind(wire.Kind)
	if kind != store.IssueKindBug && kind != store.IssueKindRequirement {
		return CreateIssueArguments{}, ErrInvalidArguments
	}
	return CreateIssueArguments{Title: wire.Title, Description: wire.Description, Kind: kind}, nil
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
	args, err := ParseCreateIssueArguments(raw)
	if err != nil {
		return CreateIssueProposal{}, err
	}
	// 用复查后的身份重新授权，申请人与团队不能来自工具参数。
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
	// 只为提案生成操作和目标编号；此处既不记录批准，也不写入 Issue。
	request, err := store.NewCreateIssueRequest(
		authorized.Membership.TenantID, authorized.UserID,
		args.Title, args.Description, args.Kind, random)
	if err != nil {
		if errors.Is(err, store.ErrCreateIssueIDGeneration) {
			return CreateIssueProposal{}, errors.Join(ErrCreateIssueProposal, &createIssueDependencyError{cause: err})
		}
		return CreateIssueProposal{}, err
	}
	if ctx.Err() != nil {
		return CreateIssueProposal{}, ctx.Err()
	}
	return CreateIssueProposal{
		OperationID: request.OperationID, IssueID: request.IssueID,
		TenantID: request.TenantID, CreatedBy: request.CreatedBy,
		Title: request.Title, Description: request.Description,
		Kind: request.Kind, Status: request.Status,
		ToolVersion: createIssueToolVersion, Risk: createIssueRisk,
	}, nil
}
