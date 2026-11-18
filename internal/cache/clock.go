package cache

import (
	"sync"
	"time"
)

// Clock 是可注入时钟（SDD §8.3 要求用压缩时钟验证 24h/30min 级行为）。
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// FixedClock 是测试用固定/可推进时钟（并发安全）。
type FixedClock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewFixedClock 以 t0 构造固定时钟。
func NewFixedClock(t0 time.Time) *FixedClock { return &FixedClock{now: t0} }

// Now 实现 Clock。
func (c *FixedClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Advance 把时钟推进 d（压缩时间用）。
func (c *FixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// Set 直接设置时钟。
func (c *FixedClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}
