package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLoginGuardWindowsAndBounds(t *testing.T) {
	now := time.Unix(1800000000, 0)
	g := newLoginGuard(func() time.Time { return now })
	for range 5 {
		release, err := g.Acquire(t.Context(), " User ")
		if err != nil {
			t.Fatal(err)
		}
		release()
		release()
	}
	_, err := g.Acquire(t.Context(), "user")
	var limit *LoginLimitError
	if !errors.As(err, &limit) || limit.RetryAfter != 60 {
		t.Fatal("账号窗口未限制")
	}
	now = now.Add(59500 * time.Millisecond)
	if _, err = g.Acquire(t.Context(), "USER"); !errors.As(err, &limit) || limit.RetryAfter != 1 {
		t.Fatal("重试秒数未向上取整")
	}
	now = now.Add(500 * time.Millisecond)
	release, err := g.Acquire(t.Context(), "user")
	if err != nil {
		t.Fatal("60 秒边界未清理")
	}
	release()
	g = newLoginGuard(func() time.Time { return now })
	for i := range 60 {
		release, err := g.Acquire(t.Context(), fmt.Sprintf("user-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	for i := range 100 {
		if _, err := g.Acquire(t.Context(), fmt.Sprintf("extra-%d", i)); !errors.As(err, &limit) {
			t.Fatal("全局窗口未限制")
		}
	}
	if len(g.accounts) != 60 || len(g.global) != 60 || g.active != 0 {
		t.Fatal("状态超出上限或释放错误")
	}
	now = now.Add(time.Minute)
	release, err = g.Acquire(t.Context(), "fresh")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(g.accounts) != 1 || len(g.global) != 1 {
		t.Fatal("过期账号未清理")
	}
}

func TestLoginGuardParallelAndCancellation(t *testing.T) {
	g := NewLoginGuard()
	ctx, cancel := context.WithCancel(t.Context())
	a, err := g.Acquire(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.Acquire(t.Context(), "two")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	var limit *LoginLimitError
	if _, err := g.Acquire(t.Context(), "three"); !errors.As(err, &limit) || limit.RetryAfter != 1 {
		t.Fatal("取消不应自动释放计算名额")
	}
	if _, err := g.Acquire(ctx, "four"); !errors.Is(err, context.Canceled) {
		t.Fatal("取消请求被计数")
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(a)
	}
	wg.Wait()
	b()
	if g.active != 0 || len(g.global) != 3 || len(g.accounts["three"]) != 1 {
		t.Fatal("并发拒绝计数或重复释放错误")
	}
	g = NewLoginGuard()
	for i := range 60 {
		wg.Go(func() {
			release, err := g.Acquire(t.Context(), fmt.Sprintf("parallel-%d", i))
			if err == nil {
				release()
			} else {
				var limit *LoginLimitError
				if !errors.As(err, &limit) {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if g.active != 0 || len(g.global) != 60 {
		t.Fatal("并发结束状态错误")
	}
}
