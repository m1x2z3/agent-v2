package store

import (
	"errors"
	"sync/atomic"
)

var (
	// ErrApprovalResumeInvalid 表示恢复引用缺失、字段不完整或不是由 Store 构造。
	ErrApprovalResumeInvalid = errors.New("store: approval resume reference is invalid")
	// ErrApprovalResumeConsumed 表示一次性恢复引用已经使用过。
	ErrApprovalResumeConsumed = errors.New("store: approval resume reference already consumed")
	// ErrApprovalResumeState 表示 Run 或审批状态已不允许执行。
	ErrApprovalResumeState = errors.New("store: approval resume state is invalid")
	// ErrApprovalExecutionUnconfirmed 表示 A 已提交，但 B 未确认完成。
	ErrApprovalExecutionUnconfirmed = errors.New("store: approval execution unconfirmed")
)

// ApprovalResume 是审批同意事务明确提交后才生成的内部一次性引用。
// 字段私有；副本共享同一个消费标记，不能由外部伪造或按任意 ID 重建。
type ApprovalResume struct {
	tenantID       string
	approvalID     string
	runID          string
	approverUserID string
	consumed       *atomic.Bool
}

func (ApprovalResume) String() string   { return "store.ApprovalResume{redacted}" }
func (ApprovalResume) GoString() string { return "store.ApprovalResume{redacted}" }

func (r *ApprovalResume) consume() bool {
	if r == nil || r.consumed == nil {
		return false
	}
	return r.consumed.CompareAndSwap(false, true)
}

func newApprovalResume(tenantID, approvalID, runID, approverUserID string) *ApprovalResume {
	return &ApprovalResume{
		tenantID: tenantID, approvalID: approvalID, runID: runID,
		approverUserID: approverUserID, consumed: &atomic.Bool{},
	}
}
