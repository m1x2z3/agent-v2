package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	loginWindow        = time.Minute
	loginGlobalLimit   = 60
	loginAccountLimit  = 5
	loginParallelLimit = 2
)

var ErrLoginGuard = errors.New("auth: login guard is not initialized")

// LoginLimitError 只携带重试秒数，不暴露账号及其是否存在或命中了哪一种额度。
type LoginLimitError struct {
	RetryAfter int
}

func (*LoginLimitError) Error() string { return "auth: login rate limited" }

// LoginGuard 在同一进程的登录请求间共享；构造后不可复制或更换时钟。
// 状态只在请求到来时清理，不创建清理协程；重启后额度重新计算。
type LoginGuard struct {
	mu       sync.Mutex
	now      func() time.Time
	global   []time.Time
	accounts map[string][]time.Time
	active   int
}

func (*LoginGuard) String() string   { return "auth.LoginGuard{redacted}" }
func (*LoginGuard) GoString() string { return "auth.LoginGuard{redacted}" }

func NewLoginGuard() *LoginGuard {
	return newLoginGuard(time.Now)
}

func newLoginGuard(now func() time.Time) *LoginGuard {
	return &LoginGuard{
		now:      now,
		global:   make([]time.Time, 0, loginGlobalLimit),
		accounts: make(map[string][]time.Time),
	}
}

// Acquire 不等待计算名额；成功后调用方必须立即 defer release()。
// 调用方同步完成密码计算并检查取消后才能释放，不能靠取消监听提前归还名额。
func (g *LoginGuard) Acquire(ctx context.Context, username string) (release func(), err error) {
	if g == nil || g.now == nil || g.accounts == nil {
		return nil, ErrLoginGuard
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	account, err := NormalizeUsername(username)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// 等待短临界区期间也可能取消；未登记尝试前直接返回，不占窗口或计算额度。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := g.now()
	cutoff := now.Add(-loginWindow)
	g.global = pruneLoginAttempts(g.global, cutoff)
	for key, attempts := range g.accounts {
		attempts = pruneLoginAttempts(attempts, cutoff)
		if len(attempts) == 0 {
			delete(g.accounts, key)
		} else {
			g.accounts[key] = attempts
		}
	}

	// 全局检查在任何新账号状态登记之前。每个存活账号都对应至少一个
	// 当前窗口内的全局尝试，所以即使不断更换账号，条目也不会超过 60 个。
	if len(g.global) >= loginGlobalLimit {
		return nil, loginWindowError(g.global[0], now)
	}
	g.global = append(g.global, now)
	attempts := g.accounts[account]
	if len(attempts) >= loginAccountLimit {
		return nil, loginWindowError(attempts[0], now)
	}
	if attempts == nil {
		attempts = make([]time.Time, 0, loginAccountLimit)
	}
	// 修剪后的用户名可能仍引用较大的请求字符串；包括更新已有条目时，
	// 都只保存独立的有界账号键，避免 map 保留原始请求字符串。
	g.accounts[strings.Clone(account)] = append(attempts, now)

	// 窗口计数不因并发拒绝、验证失败或取消而回滚；重复成功也消耗尝试。
	// 锁只保护计数，不覆盖调用方的数据库查询或密码计算。
	if g.active >= loginParallelLimit {
		return nil, &LoginLimitError{RetryAfter: 1}
	}
	g.active++
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.active--
	}), nil
}

// 原地压缩并清空尾部，复用固定上限的切片；刚满 60 秒的记录不再计数。
func pruneLoginAttempts(attempts []time.Time, cutoff time.Time) []time.Time {
	n := 0
	for _, at := range attempts {
		if at.After(cutoff) {
			attempts[n] = at
			n++
		}
	}
	clear(attempts[n:])
	return attempts[:n]
}

func loginWindowError(oldest, now time.Time) *LoginLimitError {
	wait := oldest.Add(loginWindow).Sub(now)
	// 剩余不足一秒仍返回 1，而不是截断成 0 让客户端立即重试。
	seconds := int(wait / time.Second)
	if wait%time.Second != 0 {
		seconds++
	}
	return &LoginLimitError{RetryAfter: seconds}
}
