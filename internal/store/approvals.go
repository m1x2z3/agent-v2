package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// approvalBindingDomain 进入摘要的第一项，避免与 Issue/其他能力的同形编码混淆。
// 域自身也按长度前缀编码，未来 Workflow 必须使用独立域，不能复用本域。
const (
	approvalBindingDomain    = "issue-approval-binding-v1"
	runApprovalBindingDomain = "issue-run-approval-binding-v1"
)

// ApprovalStatus 是持久化状态；expired 只由 pending + expires_at 派生，不落库。
type ApprovalStatus string

const (
	ApprovalStatusPending  ApprovalStatus = "pending"
	ApprovalStatusApproved ApprovalStatus = "approved"
	ApprovalStatusRejected ApprovalStatus = "rejected"
	ApprovalStatusExpired  ApprovalStatus = "expired"
)

var (
	// ErrInvalidApprovalData 表示审批行或绑定输入不满足当前 v1 契约。
	ErrInvalidApprovalData = errors.New("store: invalid approval data")
	// ErrApprovalBindingMismatch 仅表示客户端提交的摘要与完整有效的原单不一致。
	ErrApprovalBindingMismatch = errors.New("store: approval binding mismatch")
)

// ApprovalBinding 是 v1 绑定摘要的完整输入。
//
// 字段顺序就是摘要编码顺序，新增/重排字段会改变已有摘要，必须先升级绑定域。
// Assignee 使用指针区分 SQL NULL 与空字符串；当前 v1 只允许 nil（未指派）。
type ApprovalBinding struct {
	TenantID         string
	ApprovalID       string
	RequesterUserID  string
	ApproverUserID   string
	OperationID      string
	ToolName         string
	ToolVersion      int
	TargetKind       string
	RequireAbsent    bool
	IssueID          string
	Title            string
	Description      string
	Kind             IssueKind
	InitialStatus    IssueStatus
	Assignee         *string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	RunID            string
	ExecutionVersion int
}

func (ApprovalBinding) String() string   { return "store.ApprovalBinding{redacted}" }
func (ApprovalBinding) GoString() string { return "store.ApprovalBinding{redacted}" }

// Approval 是审批行的类型化投影。
//
// 业务字段与 ApprovalBinding 对齐；BindingHash 是创建时写入的不可变摘要。
// RequestKey 只用于创建幂等；它不属于绑定摘要，也不对外展示。
type Approval struct {
	ApprovalID       string
	TenantID         string
	RequesterUserID  string
	ApproverUserID   string
	RequestKey       string
	RunID            *string
	OperationID      string
	ToolName         string
	ToolVersion      int
	TargetKind       string
	RequireAbsent    bool
	IssueID          string
	Title            string
	Description      string
	Kind             IssueKind
	InitialStatus    IssueStatus
	Assignee         *string
	BindingHash      string
	ExecutionVersion int
	Status           ApprovalStatus
	CreatedAt        time.Time
	ExpiresAt        time.Time
	DecidedAt        *time.Time
	DecidedBy        *string
}

func (Approval) String() string   { return "store.Approval{redacted}" }
func (Approval) GoString() string { return "store.Approval{redacted}" }

var workflowRunID = regexp.MustCompile(`^run_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ApprovalBindingHash 按手工 18 项或 Workflow 20 项的固定顺序编码并做 SHA-256。
//
// 编码规则：
//   - 域和每个字段都先写 8 字节大端无符号长度，再写原始内容；
//   - 文本使用原始 UTF-8，不修剪、不归一化；
//   - 版本/时间为十进制 ASCII，时间统一转为 UTC Unix 微秒；
//   - 布尔使用 ASCII "true"/"false"；
//   - v1 的 assignee 只能为 SQL NULL，编码为长度 1 的单字节 0x00。
//
// 摘要只覆盖不可变提案，不包含状态、决定字段、幂等键或请求上下文。
// 编码是确定性的：同样字段必须得到同样摘要；任何字段变化都必须改变摘要。
func ApprovalBindingHash(binding ApprovalBinding) (string, error) {
	if err := validateApprovalBinding(binding); err != nil {
		return "", err
	}
	hasher := sha256.New()
	domain := approvalBindingDomain
	if binding.RunID != "" {
		domain = runApprovalBindingDomain
	}
	writeApprovalField(hasher, []byte(domain))
	writeApprovalField(hasher, []byte(binding.TenantID))
	writeApprovalField(hasher, []byte(binding.ApprovalID))
	writeApprovalField(hasher, []byte(binding.RequesterUserID))
	writeApprovalField(hasher, []byte(binding.ApproverUserID))
	writeApprovalField(hasher, []byte(binding.OperationID))
	writeApprovalField(hasher, []byte(binding.ToolName))
	writeApprovalField(hasher, []byte(strconv.Itoa(binding.ToolVersion)))
	writeApprovalField(hasher, []byte(binding.TargetKind))
	writeApprovalField(hasher, []byte(strconv.FormatBool(binding.RequireAbsent)))
	writeApprovalField(hasher, []byte(binding.IssueID))
	writeApprovalField(hasher, []byte(binding.Title))
	writeApprovalField(hasher, []byte(binding.Description))
	writeApprovalField(hasher, []byte(binding.Kind))
	writeApprovalField(hasher, []byte(binding.InitialStatus))
	// v1 已校验为未指派；NULL 编码为长度 1 的单字节 0x00。
	writeApprovalField(hasher, []byte{0})
	writeApprovalField(hasher, []byte(strconv.FormatInt(binding.CreatedAt.UTC().UnixMicro(), 10)))
	writeApprovalField(hasher, []byte(strconv.FormatInt(binding.ExpiresAt.UTC().UnixMicro(), 10)))
	if binding.RunID != "" {
		writeApprovalField(hasher, []byte(binding.RunID))
		writeApprovalField(hasher, []byte(strconv.Itoa(binding.ExecutionVersion)))
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// writeApprovalField 写入长度前缀和原始字节。
//
// 长度前缀固定 8 字节，避免不同字段拼接后在字节层面产生歧义；
// 这里只接受已校验的输入，写入错误由 hash.Hash 的实现保证不会发生。
func writeApprovalField(hasher interface{ Write([]byte) (int, error) }, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = hasher.Write(length[:])
	_, _ = hasher.Write(value)
}

// validateApprovalBinding 是摘要编码前的纯数据检查，不查库、不判断当前资格。
//
// 目的不是替代审批权限检查，而是保证写入摘要的输入已经是完整的 v1 契约：
// ID 格式、固定工具/目标、业务字段边界、未指派事实和 24 小时有效期。
// 只有通过这里，摘要才具有“合法审批绑定”的含义；非法字段不能借编码后
// 得到一个看似有效的摘要。
func validateApprovalBinding(binding ApprovalBinding) error {
	// 先核对双方身份和服务端编号，禁止同一人申请并批准。
	if !validIdentityID(binding.TenantID) || !validIdentityID(binding.RequesterUserID) || !validIdentityID(binding.ApproverUserID) {
		return ErrInvalidApprovalData
	}
	if binding.RequesterUserID == binding.ApproverUserID || !validApprovalID(binding.ApprovalID) ||
		!validCreateID(binding.OperationID, "op_") || !validCreateID(binding.IssueID, "NEW-") {
		return ErrInvalidApprovalData
	}
	// v1 只允许创建未占用、未指派、初始为 open 的本地 Issue。
	if binding.ToolName != "create_issue" || binding.ToolVersion != 1 ||
		binding.TargetKind != "local_issue" || !binding.RequireAbsent {
		return ErrInvalidApprovalData
	}
	if validateApprovalFields(binding.Title, binding.Description, binding.Kind) != nil {
		return ErrInvalidApprovalData
	}
	if binding.InitialStatus != IssueStatusOpen || binding.Assignee != nil {
		return ErrInvalidApprovalData
	}
	if binding.CreatedAt.IsZero() || binding.ExpiresAt.IsZero() ||
		!binding.ExpiresAt.Equal(binding.CreatedAt.Add(24*time.Hour)) {
		return ErrInvalidApprovalData
	}
	// 手工单没有执行版本；Workflow 单必须同时绑定合法 Run 和执行版本。
	if binding.RunID == "" {
		if binding.ExecutionVersion != 0 {
			return ErrInvalidApprovalData
		}
	} else if !workflowRunID.MatchString(binding.RunID) || binding.ExecutionVersion != 1 {
		return ErrInvalidApprovalData
	}
	return nil
}

// validApprovalID 精确校验 apr_ + 32 位小写十六进制，不修剪、不兼容大写。
func validApprovalID(value string) bool { return validCreateID(value, "apr_") }

func validateApprovalFields(title, description string, kind IssueKind) error {
	if !validText(title) || strings.TrimSpace(title) == "" || utf8.RuneCountInString(title) > maxIssueTitleChars {
		return invalidInput("title")
	}
	if !validText(description) || strings.TrimSpace(description) == "" || len(description) > maxIssueDescriptionBytes {
		return invalidInput("description")
	}
	if kind != IssueKindBug && kind != IssueKindRequirement {
		return invalidInput("kind")
	}
	return nil
}

// ValidateApproval 核对存量审批行的完整性。
//
// 它依次检查：
//  1. 绑定字段仍满足 v1 契约；
//  2. 从字段重建的摘要与 BindingHash 完全一致；
//  3. 持久化状态与决定字段组合一致，且决定人就是指定审批人。
//
// 它不判断当前是否过期、申请人/审批人是否仍有资格、目标编号是否被占用，
// 也不判断版本是否仍可执行；这些属于事务内的当前可执行性检查。
func ValidateApproval(approval Approval) error {
	if approval.RunID == nil {
		if !validIdempotencyKey(approval.RequestKey) {
			return ErrInvalidApprovalData
		}
	} else if approval.RequestKey != "" || *approval.RunID == "" {
		return ErrInvalidApprovalData
	}
	binding, err := ApprovalBindingHash(approval.BindingInput())
	if err != nil || binding != approval.BindingHash {
		return ErrInvalidApprovalData
	}
	switch approval.Status {
	case ApprovalStatusPending:
		if approval.DecidedAt != nil || approval.DecidedBy != nil {
			return ErrInvalidApprovalData
		}
	case ApprovalStatusApproved, ApprovalStatusRejected:
		if approval.DecidedAt == nil || approval.DecidedBy == nil || *approval.DecidedBy != approval.ApproverUserID ||
			approval.DecidedAt.Before(approval.CreatedAt) || !approval.DecidedAt.Before(approval.ExpiresAt) {
			return ErrInvalidApprovalData
		}
	default:
		// expired 是派生状态，不能作为持久化状态通过完整性校验。
		return ErrInvalidApprovalData
	}
	return nil
}

// BindingInput 从记录提取摘要输入。
//
// 只复制不可变提案字段；状态、决定时间/决定人和幂等键都不进入摘要，
// 否则同一份提案在状态变化后会产生不同摘要，破坏不可变绑定。
func (a Approval) BindingInput() ApprovalBinding {
	return ApprovalBinding{
		TenantID: a.TenantID, ApprovalID: a.ApprovalID,
		RequesterUserID: a.RequesterUserID, ApproverUserID: a.ApproverUserID,
		OperationID: a.OperationID, ToolName: a.ToolName, ToolVersion: a.ToolVersion,
		TargetKind: a.TargetKind, RequireAbsent: a.RequireAbsent,
		IssueID: a.IssueID, Title: a.Title, Description: a.Description,
		Kind: a.Kind, InitialStatus: a.InitialStatus, Assignee: a.Assignee,
		CreatedAt: a.CreatedAt, ExpiresAt: a.ExpiresAt,
		RunID: func() string {
			if a.RunID == nil {
				return ""
			}
			return *a.RunID
		}(),
		ExecutionVersion: a.ExecutionVersion,
	}
}

// ApprovalStatusAt 用给定时间派生对外状态。
//
// expired 不落库：只有 pending 且 now >= expires_at 时派生为 expired，
// 等于到期时点也拒绝。approved/rejected 保留原终态，不会因时间推移改变。
func ApprovalStatusAt(approval Approval, now time.Time) ApprovalStatus {
	if approval.Status != ApprovalStatusPending {
		return approval.Status
	}
	if !now.Before(approval.ExpiresAt) {
		return ApprovalStatusExpired
	}
	return ApprovalStatusPending
}
