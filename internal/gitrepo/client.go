// Package gitrepo 封装本阶段需要的本地 Git 只读调用与仓库边界。
// 它不提供任意命令执行、不写 Git、不访问网络，也不把 stderr 或路径暴露给调用方。
package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	// maxStdoutBytes 与工具结果上限一致；超出即失败，不截断记录。
	maxStdoutBytes = 64 << 10
	// maxStderrBytes 只用于错误分类，不向调用方输出内容。
	maxStderrBytes = 4 << 10
	// waitDelay 限制取消后等待管道关闭的时间，避免子进程卡住回收。
	waitDelay = 2 * time.Second
)

var (
	// ErrGitUnavailable 表示无法启动 Git 可执行文件。
	ErrGitUnavailable = errors.New("gitrepo: git executable unavailable")
	// ErrGitOutputLimit 表示 stdout/stderr 超过本阶段上限。
	ErrGitOutputLimit = errors.New("gitrepo: git output limit exceeded")
	// ErrGitProcessFailed 表示 Git 非零退出或被信号终止；不暴露 stderr。
	ErrGitProcessFailed = errors.New("gitrepo: git process failed")
)

// Client 只持有已解析的可执行文件路径，可并发复用；每次调用独立进程。
type Client struct {
	binary string
}

// NewClient 解析 Git 可执行文件；空字符串使用 PATH 查找。
// 只接受绝对路径或 PATH 中找到的程序，不拼接 shell 命令。
func NewClient(binary string) (*Client, error) {
	if binary == "" {
		path, err := exec.LookPath("git")
		if err != nil {
			return nil, ErrGitUnavailable
		}
		return &Client{binary: path}, nil
	}
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, ErrGitUnavailable
	}
	if !filepath.IsAbs(path) {
		return nil, ErrGitUnavailable
	}
	return &Client{binary: path}, nil
}

// Run 在 dir 中执行一次固定参数 Git 命令，返回受限 stdout。
//
// ctx 必须已携带调用方统一的 Git 预算；本函数不再叠加新的完整预算，
// 以免查库后重置总时限。环境不继承父进程，禁止交互、传输和用户/系统配置。
func (c *Client) Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil || c == nil || c.binary == "" {
		return nil, ErrGitUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, errors.New("gitrepo: git arguments are required")
	}

	// 输出超限只让管道复制返回错误，不会自动结束进程。
	// 独立取消句柄负责主动终止子进程，不取消调用方 Context，也不重置其预算。
	processCtx, stop := context.WithCancel(ctx)
	defer stop()
	stdout := &limitedBuffer{limit: maxStdoutBytes, onLimit: stop}
	stderr := &limitedBuffer{limit: maxStderrBytes, onLimit: stop}
	cmd := exec.CommandContext(processCtx, c.binary, args...)
	cmd.Dir = dir
	cmd.Env = restrictedEnv()
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// 取消后只等待有限时间关闭管道；超时进程随后被强制回收。
	cmd.WaitDelay = waitDelay

	err := cmd.Run()
	if stdout.exceeded || stderr.exceeded {
		return nil, ErrGitOutputLimit
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// 父级取消/超时保留原生分类，由上层决定 504/内部错误。
		return nil, ctxErr
	}
	if err != nil {
		// 保留退出状态供上层区分缺少引用和执行故障，但不公开命令或 stderr。
		return nil, &gitReadError{op: "run git", cause: errors.Join(ErrGitProcessFailed, err)}
	}
	return stdout.bytes(), nil
}

// restrictedEnv 只保留运行 Git 所需的最小变量，并隔离配置与凭证。
// 不继承 GIT_*、SSH_AUTH_SOCK、代理或 trace 设置。
func restrictedEnv() []string {
	return []string{
		"PATH=/usr/bin:/bin",
		"LC_ALL=C",
		"LANG=C",
		"HOME=/nonexistent",
		"XDG_CONFIG_HOME=/nonexistent",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=",
		"GIT_PROTOCOL_FROM_USER=0",
	}
}

// limitedBuffer 在写入超过上限时立即返回错误，阻止继续累积内存。
type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
	onLimit  context.CancelFunc
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.exceeded = true
		if b.onLimit != nil {
			b.onLimit()
		}
		return 0, fmt.Errorf("gitrepo: output exceeds %d bytes", b.limit)
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) bytes() []byte {
	return append([]byte(nil), b.buf.Bytes()...)
}
