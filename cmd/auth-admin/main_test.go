package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"

	"agent-v2/internal/store"
)

func TestParseArguments(t *testing.T) {
	for _, args := range [][]string{
		{"bootstrap", "-username", " Tester ", "-tenant-name", "Local"},
		{"create-user", "-username", "tester"},
		{"create-tenant", "-tenant-id", "team", "-tenant-name", "Team", "-created-by", "user"},
		{"set-membership", "-user-id", "user", "-tenant-id", "team", "-role", "admin"},
		{"remove-membership", "-user-id", "user", "-tenant-id", "team"},
		{"set-user-status", "-user-id", "user", "-status", "disabled"},
	} {
		p, err := parseArguments(args)
		if err != nil {
			t.Fatal(err)
		}
		if p.isUserCreationCommand() && p.username != "tester" {
			t.Fatal("用户名未规范化")
		}
	}
	for _, args := range [][]string{
		nil, {"unknown"}, {"create-user"}, {"create-user", "-username", "tester", "-username", "another"},
		{"create-user", "-username", "tester", "-password", "private-password"},
		{"create-user", "-username", "tester", "extra"}, {"create-tenant", "-tenant-id", "team"},
		{"set-membership", "-user-id", "user", "-tenant-id", "team", "-role", "owner"},
		{"set-user-status", "-user-id", "user", "-status", "yes"}, {"remove-membership", "-user-id", "user"},
	} {
		if _, err := parseArguments(args); err == nil || strings.Contains(err.Error(), "private-password") {
			t.Fatal("无效参数未安全拒绝")
		}
	}
	if _, err := parseArguments([]string{"-help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatal(err)
	}
}

type shortOutput struct{}

func (shortOutput) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestCommandEarlyFailureAndOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DATABASE_URL", "invalid-private-dsn")
	t.Setenv("AUTH_ADMIN_PASSWORD", "short")
	var output, diagnostics bytes.Buffer
	if code := execute(t.Context(), []string{"create-user", "-username", "tester"}, &output, &diagnostics); code != 1 || output.Len() != 0 || !strings.Contains(diagnostics.String(), "invalid password") {
		t.Fatal("未在连接前校验密码")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"create-user", "-username", "tester"}, &output); !errors.Is(err, context.Canceled) {
		t.Fatal("取消未保留")
	}
	if err := run(nil, []string{"-help"}, &output); err == nil {
		t.Fatal("空 Context 未拒绝")
	}
	if err := run(t.Context(), []string{"-help"}, &output); err != nil || !strings.Contains(output.String(), "usage:") {
		t.Fatal("帮助失败")
	}
	if err := writeText(shortOutput{}, "output"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("短写未报告")
	}
	if err := run(t.Context(), []string{"-help"}, shortOutput{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("帮助短写未保留")
	}
	if strings.Contains(diagnostics.String(), "invalid-private-dsn") {
		t.Fatal("诊断泄露 DSN")
	}
}

func TestCommandErrorClassification(t *testing.T) {
	for _, target := range []error{store.ErrIdentityAlreadyInitialized, store.ErrIdentityNotInitialized, store.ErrIdentityConflict, store.ErrUserNotFound, store.ErrTenantNotFound, store.ErrMembershipNotFound, context.Canceled, context.DeadlineExceeded} {
		err := commandError("operation", errors.Join(target, errors.New("private-cause")))
		if !errors.Is(err, target) || strings.Contains(err.Error(), "private-cause") || strings.Contains(err.Error(), "operation failed") {
			t.Fatal("错误分类或脱敏错误")
		}
	}
	err := commandError("operation", errors.Join(store.ErrIdentityCommitUnknown, context.DeadlineExceeded))
	if !strings.Contains(err.Error(), "verify database state") {
		t.Fatal("未知提交结果必须优先报告")
	}
}
