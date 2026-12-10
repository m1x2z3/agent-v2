package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 使用当前测试二进制模拟子进程，不依赖 shell 或真实 Git 的错误时序。
func TestGitChildProcess(t *testing.T) {
	index := -1
	for i, arg := range os.Args {
		if arg == "--git-child" {
			index = i + 1
			break
		}
	}
	if index < 0 {
		return
	}
	switch os.Args[index] {
	case "env":
		fmt.Print(strings.Join(os.Environ(), "\n"))
	case "stdout":
		_, _ = os.Stdout.Write([]byte(strings.Repeat("x", maxStdoutBytes+1)))
	case "stderr":
		_, _ = os.Stderr.Write([]byte(strings.Repeat("private", maxStderrBytes)))
	case "exit":
		fmt.Fprint(os.Stderr, "private-process-diagnostic")
		os.Exit(7)
	case "wait":
		time.Sleep(30 * time.Second)
	case "overflow-wait":
		_, _ = os.Stdout.Write([]byte(strings.Repeat("x", maxStdoutBytes+1)))
		// 写满之后不再写管道，模拟等待其他工作且未自行退出的进程。
		time.Sleep(30 * time.Second)
	case "stderr-overflow-wait":
		_, _ = os.Stderr.Write([]byte(strings.Repeat("x", maxStderrBytes+1)))
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func childClient(t *testing.T) *Client {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientIsolationAndFailures(t *testing.T) {
	t.Setenv("GIT_DIR", "private-git-path")
	t.Setenv("SSH_AUTH_SOCK", "private-credential")
	t.Setenv("HTTPS_PROXY", "private-proxy")
	c := childClient(t)
	run := func(ctx context.Context, mode string) ([]byte, error) {
		return c.Run(ctx, t.TempDir(), "-test.run=^TestGitChildProcess$", "--", "--git-child", mode)
	}
	out, err := run(t.Context(), "env")
	if err != nil || strings.Contains(string(out), "private-") || !strings.Contains(string(out), "GIT_ALLOW_PROTOCOL=\n") {
		t.Fatal("子进程环境隔离失败")
	}
	for _, tc := range []struct {
		mode string
		want error
	}{{"stdout", ErrGitOutputLimit}, {"stderr", ErrGitOutputLimit}, {"exit", ErrGitProcessFailed}} {
		out, err := run(t.Context(), tc.mode)
		if !errors.Is(err, tc.want) || out != nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("%s: %v", tc.mode, err)
		}
		if tc.mode == "exit" {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 7 {
				t.Fatal("安全错误链丢失实际退出状态")
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := run(ctx, "wait"); !errors.Is(err, context.Canceled) {
		t.Fatal("取消分类丢失")
	}
	ctx, cancel = context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if _, err := run(ctx, "wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("父期限丢失")
	}
	if _, err := NewClient("/nonexistent/private-git"); !errors.Is(err, ErrGitUnavailable) {
		t.Fatal("缺失程序未拒绝")
	}
}

func TestClientOutputLimitStopsProcess(t *testing.T) {
	c := childClient(t)
	for _, mode := range []string{"overflow-wait", "stderr-overflow-wait"} {
		t.Run(mode, func(t *testing.T) {
			// 期限只兜底防止测试挂住；正确实现必须在期限到达前主动回收超限进程。
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := c.Run(ctx, t.TempDir(), "-test.run=^TestGitChildProcess$", "--", "--git-child", mode)
			if !errors.Is(err, ErrGitOutputLimit) || errors.Is(err, context.Canceled) {
				t.Fatalf("输出上限分类丢失: %v", err)
			}
			if ctx.Err() != nil {
				t.Fatal("输出超限未立即停止进程，直到父期限耗尽才回收")
			}
		})
	}
}

func TestLimitedBufferBoundaries(t *testing.T) {
	b := &limitedBuffer{limit: 4}
	if n, err := b.Write([]byte("1234")); n != 4 || err != nil {
		t.Fatal("合法上限未通过")
	}
	copy := b.bytes()
	copy[0] = 'x'
	if string(b.bytes()) != "1234" {
		t.Fatal("返回切片共享内部状态")
	}
	if n, err := b.Write([]byte("5")); n != 0 || err == nil || !b.exceeded || len(b.bytes()) != 4 {
		t.Fatal("超限写入没有整次拒绝")
	}
}
