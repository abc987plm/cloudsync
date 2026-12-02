// SPDX-License-Identifier: AGPL-3.0-or-later
// gate.go —— 回源抑制闸门（M3 T-20 ③：杀软扫描/后台遍历不触发全量回源）。
//
// 口径：白名单进程不受限；黑名单进程**直接失败**（绝不返回全 0 假数据）；
// 非白名单默认 2 QPS + 200MB/小时。用户显式打开（Critical）绕过频率/流量限制，
// 但不绕过黑名单——被策略禁止的进程即使用户触发也必须失败。
package hydrate

import (
	"path"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// GatePolicy 是闸门策略（零值字段用默认值填充）。
type GatePolicy struct {
	// AllowList 是白名单进程名（glob，大小写不敏感；命中后完全跳过限流）。
	AllowList []string
	// DenyList 是黑名单进程名（glob，大小写不敏感；命中即失败）。
	DenyList []string
	// QPS 是非白名单进程的每秒回源上限（默认 2）。
	QPS int
	// BytesPerHour 是非白名单进程的每小时回源字节上限（默认 200MB）。
	BytesPerHour int64
}

// DefaultGatePolicy 返回默认策略。
func DefaultGatePolicy() GatePolicy {
	return GatePolicy{QPS: 2, BytesPerHour: 200 << 20}
}

// Gate 并发安全；时间和策略均可注入，便于压缩时钟验证 1h 窗口。
type Gate struct {
	mu     sync.Mutex
	policy GatePolicy
	now    func() time.Time

	// 最近 1s 内的回源时刻（滑动窗口，仅保留窗口内的打点）。
	hits []time.Time
	// 最近 1h 内的回源字节（按时间分桶累计，避免保存每条记录）。
	windowStart time.Time
	bytesUsed   int64
}

// NewGate 构造闸门；policy 零值字段填默认，now 为 nil 用 time.Now。
func NewGate(policy GatePolicy, now func() time.Time) *Gate {
	def := DefaultGatePolicy()
	if policy.QPS <= 0 {
		policy.QPS = def.QPS
	}
	if policy.BytesPerHour <= 0 {
		policy.BytesPerHour = def.BytesPerHour
	}
	if now == nil {
		now = time.Now
	}
	return &Gate{policy: policy, now: now, windowStart: now()}
}

// SetPolicy 热更新策略（测试/高级设置用）。
func (g *Gate) SetPolicy(p GatePolicy) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.policy = p
	if g.policy.QPS <= 0 {
		g.policy.QPS = DefaultGatePolicy().QPS
	}
	if g.policy.BytesPerHour <= 0 {
		g.policy.BytesPerHour = DefaultGatePolicy().BytesPerHour
	}
}

// Allow 检查一次请求；允许返回 nil，拒绝返回 *model.AppError。
func (g *Gate) Allow(req HydrateRequest) error {
	// Windows 路径用反斜杠；POSIX path.Base 不认它，必须先统一分隔符。
	name := strings.ToLower(path.Base(strings.ReplaceAll(req.ProcessName, "\\", "/")))
	g.mu.Lock()
	defer g.mu.Unlock()

	// ① 黑名单优先：即使 Critical 也不放行，且必须返回明确失败而非全 0。
	if matchAny(name, g.policy.DenyList) {
		return model.E(model.CodePermDenied, "进程 %s 不允许触发回源", req.ProcessName)
	}
	if matchAny(name, g.policy.AllowList) {
		return nil
	}
	if req.Critical {
		return nil
	}

	now := g.now()
	cutoff := now.Add(-time.Second)
	fresh := g.hits[:0]
	for _, at := range g.hits {
		if at.After(cutoff) {
			fresh = append(fresh, at)
		}
	}
	g.hits = fresh
	if len(g.hits) >= g.policy.QPS {
		return model.E(model.CodeSysBusy, "回源请求过于频繁，请稍后重试")
	}

	// 小时窗口滚动：超过 1h 直接重置计数（简单、无后台 goroutine）。
	if now.Sub(g.windowStart) >= time.Hour || now.Before(g.windowStart) {
		g.windowStart = now
		g.bytesUsed = 0
	}
	if g.bytesUsed+req.Size > g.policy.BytesPerHour {
		return model.E(model.CodeSysBusy, "本机回源流量已超过每小时上限，请稍后重试")
	}
	g.hits = append(g.hits, now)
	g.bytesUsed += req.Size
	return nil
}

// matchAny 用 path.Match 做 glob 匹配；空模式忽略，大小写由调用方折叠。
func matchAny(name string, patterns []string) bool {
	if name == "" {
		return false
	}
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if ok, err := path.Match(p, name); err == nil && ok {
			return true
		}
	}
	return false
}
