// Package notify 是通知的最小实现（T-15，M2 事件面）。
//
// SRS FR-35 / §7.1 补充规则要求"冲突副本爆炸时产生一条聚合通知"；
// T-15 只负责在正确的时机发出事件（事件面），推送渠道（系统通知中心 /
// 托盘气泡 / WebSocket）由后续里程碑接入 —— 本包只定义事件结构、
// Sink 抽象与两个即时可用实现（日志 + 内存环，测试断言用）。
//
// 设计约束：
//   - Emit 永不阻塞业务（Sink 出错只记录，不上抛）；
//   - 不做去重/限流（聚合语义由调用方保证 —— 冲突降级在计数首次达到
//     阈值时恰好发一条，见 sync/conflict.go 的 Detect）。
package notify

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Event 是一条待推送的通知事件（M2 事件面）。
type Event struct {
	// Kind 是事件类型；包内约束本文件登记的枚举（T-39 起收敛，防 typo）。
	Kind string
	// Title 是通知标题（单行摘要）。
	Title string
	// Body 是通知正文（可含聚合明细）。
	Body string
	// Data 是结构化附加数据（如 rootID、冲突文件数、accountId）。
	Data map[string]any
	// At 是事件时刻（Unix ms）；0 表示 Emit 时补齐。
	At int64
}

// 事件类型（T-15 冲突面 + T-39 凭证面；UI/推送渠道按 Kind 分支）。
const (
	// KindConflictBurst 是冲突副本爆炸的聚合通知（T-15）。
	KindConflictBurst = "conflict_burst"
	// KindCredentialCaptcha 是云端要求人工验证（单次）。
	KindCredentialCaptcha = "credential_captcha"
	// KindCredentialProbePaused 是探测暂停（验证码窗口超限/连续失败/协议变更）。
	KindCredentialProbePaused = "credential_probe_paused"
	// KindCredentialNeedReauth 是凭证失效需重新授权。
	KindCredentialNeedReauth = "credential_need_reauth"
	// KindPlaceholderDowngrade 是 CfAPI 探测失败落 L1 的降级提示（T-19，
	// SDD §4.1 ④：托盘通知 + 高级设置黄条「当前系统未开放云文件占位…」）。
	KindPlaceholderDowngrade = "placeholder_downgrade"
)

// Sink 是通知的出口（系统通知 / WebSocket / 内存环……）。
type Sink interface {
	// Emit 投递一条事件；返回错误仅用于日志，不阻断业务。
	Emit(ctx context.Context, ev Event) error
}

// Notifier 是多路通知器：Emit 把事件广播给全部 Sink。
type Notifier struct {
	sinks []Sink
	now   func() time.Time
}

// New 构造通知器；sinks 为空时事件仅写日志（slog）。
func New(sinks ...Sink) *Notifier {
	return &Notifier{sinks: sinks, now: time.Now}
}

// WithClock 注入时钟（测试用）。
func (n *Notifier) WithClock(now func() time.Time) *Notifier {
	n.now = now
	return n
}

// Emit 广播事件；任一 Sink 失败不影响其它 Sink，也不返回错误
// （通知失败绝不能阻断同步主流程）。
func (n *Notifier) Emit(ctx context.Context, ev Event) {
	if ev.At == 0 && n.now != nil {
		ev.At = n.now().UnixMilli()
	}
	slog.Info("notify.event", "kind", ev.Kind, "title", ev.Title, "body", ev.Body)
	for _, s := range n.sinks {
		if err := s.Emit(ctx, ev); err != nil {
			slog.Warn("notify.sink_failed", "kind", ev.Kind, "err", err.Error())
		}
	}
}

// ---- 即用实现 ----

// MemorySink 是内存环缓冲（测试断言 + UI 轮询的兜底数据源）。
// 容量满后丢弃最旧事件。
type MemorySink struct {
	mu   sync.Mutex
	ring []Event
	cap  int
}

// NewMemorySink 构造容量 cap 的内存环（cap <= 0 用 128）。
func NewMemorySink(cap int) *MemorySink {
	if cap <= 0 {
		cap = 128
	}
	return &MemorySink{cap: cap}
}

// Emit 实现 Sink。
func (m *MemorySink) Emit(_ context.Context, ev Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.ring) >= m.cap {
		m.ring = m.ring[1:]
	}
	m.ring = append(m.ring, ev)
	return nil
}

// Snapshot 返回当前事件的副本（时间序）。
func (m *MemorySink) Snapshot() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Event, len(m.ring))
	copy(out, m.ring)
	return out
}

// Count 按事件类型计数（测试断言用）。
func (m *MemorySink) Count(kind string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, ev := range m.ring {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}
