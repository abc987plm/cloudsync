// SPDX-License-Identifier: AGPL-3.0-or-later
// selector.go —— 双协议降级/恢复状态机（T-37 M3，SDD §5.3.4（3））。
//
// 状态机（Probing → PC_Ready/Web_Ready/Unavailable → …）与迁移表全部在本文件；
// 账号 ID 与同步盘绑定在迁移中不变（验收④）——本状态机不触碰账号身份，
// 只改 protocol 列 + 写一行 protocol_events 审计（经 EventSink 回调）。
//
// 可注入性：时钟经 SelectorConfig.Now 注入（验收③ 的降级时延断言、
// 24h 静默重试、1h 失败率窗口全部走注入时钟，测试零 sleep）。
package alist189dual

import (
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// ProtocolState 是双协议状态机的稳定态。
type ProtocolState string

// 状态枚举（SDD §5.3.4（3）状态图）。
const (
	// StateProbing 账号接入 / 每 24h 静默重试。
	StateProbing ProtocolState = "probing"
	// StatePCReady 189pc 握手成功且能力探测完成（增强模式）。
	StatePCReady ProtocolState = "pc_ready"
	// StateWebReady 189pc 握手失败或已降级（网页协议）。
	StateWebReady ProtocolState = "web_ready"
	// StateUnavailable 两套协议均失败。
	StateUnavailable ProtocolState = "unavailable"
)

// SelectorConfig 是状态机的全部可调参数（验收⑥「降级参数全部可配」）。
type SelectorConfig struct {
	// ParseFailLimit 是连续解析失败的降级阈值（默认 3）。
	ParseFailLimit int
	// FailureWindow 是失败率滑动窗口（默认 1h）。
	FailureWindow time.Duration
	// FailureRateThreshold 是窗口内失败率阈值（默认 0.5；样本数 ≥ MinRateSamples 才判定）。
	FailureRateThreshold float64
	// MinRateSamples 是失败率判定的最小样本数（防止 1/2 = 50% 的噪声触发降级）。
	MinRateSamples int
	// UpgradeRetryAfter 是 Web_Ready → 静默重试增强模式的等待（默认 24h）。
	UpgradeRetryAfter time.Duration
	// Now 注入时钟；nil = time.Now。
	Now func() time.Time
}

// DefaultSelectorConfig 返回 SDD 默认参数。
func DefaultSelectorConfig() SelectorConfig {
	return SelectorConfig{
		ParseFailLimit:       3,
		FailureWindow:        time.Hour,
		FailureRateThreshold: 0.5,
		MinRateSamples:       4,
		UpgradeRetryAfter:    24 * time.Hour,
		Now:                  time.Now,
	}
}

func (c SelectorConfig) withDefaults() SelectorConfig {
	if c.ParseFailLimit <= 0 {
		c.ParseFailLimit = 3
	}
	if c.FailureWindow <= 0 {
		c.FailureWindow = time.Hour
	}
	if c.FailureRateThreshold <= 0 {
		c.FailureRateThreshold = 0.5
	}
	if c.MinRateSamples <= 0 {
		c.MinRateSamples = 4
	}
	if c.UpgradeRetryAfter <= 0 {
		c.UpgradeRetryAfter = 24 * time.Hour
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// SelectorOutcome 是一次迁移决策的结果。
type SelectorOutcome struct {
	// Switched 为 true 表示发生协议迁移（调用方应换面重试 + 审计 + 通知）。
	Switched bool
	// From / To 是迁移前后协议。
	From, To model.ProtocolID
	// Reason 是迁移原因码。
	Reason model.ProtocolEventReason
	// Auto 为 true 表示自动迁移（用户动作 = false）。
	Auto bool
}

// Selector 是状态机本体（每账号一个实例，DualDriver 持有）。
type Selector struct {
	cfg SelectorConfig

	mu           sync.Mutex
	state        ProtocolState
	locked       bool
	pcFailStreak int
	events       []faceEvent // 滑窗样本（成功+失败，判定小时失败率）
	// degradeNotified 是「一次性提示」去重位：一个降级段只提示一次，
	// 恢复增强模式后复位（§5.3.4（3）迁移表最后一列）。
	degradeNotified bool
	// lastUpgradeTry 是上次静默重试时刻（24h 节流）。
	lastUpgradeTry time.Time
}

// faceEvent 是滑窗里的一个采样点。
type faceEvent struct {
	at time.Time
	ok bool
}

// NewSelector 构造状态机（初始 Probing）。
func NewSelector(cfg SelectorConfig) *Selector {
	return &Selector{cfg: cfg.withDefaults(), state: StateProbing}
}

// SetInitial 落定首次握手结果（Probing → PC_Ready / Web_Ready / Unavailable）。
// 返回迁移决策（调用方据此写接入审计行）。
func (s *Selector) SetInitial(ready ProtocolState) SelectorOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = ready
	if ready == StatePCReady {
		return SelectorOutcome{Switched: true, From: "", To: model.Proto189PC,
			Reason: model.ReasonProtocolInit, Auto: true}
	}
	if ready == StateWebReady {
		return SelectorOutcome{Switched: true, From: "", To: model.Proto189,
			Reason: model.ReasonProtocolInit, Auto: true}
	}
	return SelectorOutcome{}
}

// State 返回当前状态（账号页只读展示）。
func (s *Selector) State() ProtocolState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Active 返回当前生效协议（Unavailable 态返回 Web——保守可用）。
func (s *Selector) Active() model.ProtocolID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked()
}

func (s *Selector) activeLocked() model.ProtocolID {
	if s.state == StatePCReady {
		return model.Proto189PC
	}
	return model.Proto189
}

// Locked 返回用户锁定位。
func (s *Selector) Locked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locked
}

// RecordFailure 记录一次当前协议失败。
//
// parseFailure = true 表示这是协议解析失败（IsParseFailure 判定）；
// 连续 ParseFailLimit 次 → 自动降级；滑窗失败率超阈值 → 自动降级。
// 用户锁定（protocol_locked）时不自动切换（§5.3.4（3）迁移表倒数第 2 行）。
func (s *Selector) RecordFailure(parseFailure bool) SelectorOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	s.events = appendEvent(s.events, faceEvent{at: now, ok: false}, now, s.cfg.FailureWindow)
	if s.state != StatePCReady {
		return SelectorOutcome{} // Web 态没有可降级的更弱面
	}
	if parseFailure {
		s.pcFailStreak++
	}
	// ① 连续解析失败 → 降级（验收③ 的主路径：第 3 次失败即刻切换，时延 ≈0）。
	if s.pcFailStreak >= s.cfg.ParseFailLimit && !s.locked {
		return s.degradeLocked(model.ReasonParseFailLimit)
	}
	// ② 1h 失败率 > 阈值 → 降级。
	if !s.locked && s.windowFailureRateLocked(now) > s.cfg.FailureRateThreshold &&
		len(s.events) >= s.cfg.MinRateSamples {
		return s.degradeLocked(model.ReasonFailureRateHour)
	}
	return SelectorOutcome{}
}

// RecordSuccess 记录一次成功（清连续失败计数）。
func (s *Selector) RecordSuccess() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	s.pcFailStreak = 0
	s.events = appendEvent(s.events, faceEvent{at: now, ok: true}, now, s.cfg.FailureWindow)
}

// TryUpgrade 尝试恢复增强模式（24h 静默重试 / 用户手动）。
//
// pcOK 是调用方对 189pc 面做了一次轻量握手的结论；成功 → Web_Ready → PC_Ready
// （ReasonUpgradeRetryOK / ReasonManualUpgrade）；失败留在 Web（顺延下次重试）。
func (s *Selector) TryUpgrade(pcOK bool, manual bool) SelectorOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	if s.state != StateWebReady || s.locked {
		return SelectorOutcome{}
	}
	if !manual {
		// 24h 节流：距上次尝试不足 UpgradeRetryAfter 直接跳过。
		if !s.lastUpgradeTry.IsZero() && now.Sub(s.lastUpgradeTry) < s.cfg.UpgradeRetryAfter {
			return SelectorOutcome{}
		}
	}
	s.lastUpgradeTry = now
	if !pcOK {
		return SelectorOutcome{}
	}
	from := s.activeLocked()
	s.state = StatePCReady
	s.pcFailStreak = 0
	s.degradeNotified = false // 恢复增强模式后重置一次性提示
	reason := model.ReasonUpgradeRetryOK
	if manual {
		reason = model.ReasonManualUpgrade
	}
	return SelectorOutcome{Switched: true, From: from, To: model.Proto189PC,
		Reason: reason, Auto: !manual}
}

// UpgradeDue 返回是否到了 24h 静默重试时刻（调度器轮询用）。
func (s *Selector) UpgradeDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateWebReady || s.locked {
		return false
	}
	if s.lastUpgradeTry.IsZero() {
		return true
	}
	return s.cfg.Now().Sub(s.lastUpgradeTry) >= s.cfg.UpgradeRetryAfter
}

// LockProtocol 设置用户锁定位（锁定后状态机不再自动切换）。
//
// 返回的 Outcome 仅在锁定状态变化时非空（审计 user_locked）。
func (s *Selector) LockProtocol(lock bool) SelectorOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked == lock {
		return SelectorOutcome{}
	}
	s.locked = lock
	return SelectorOutcome{Switched: false, To: s.activeLocked(),
		Reason: model.ReasonUserLocked, Auto: false}
}

// SelectProtocol 用户手动指定协议（账号页「锁定为网页协议」路径）。
//
// 与 LockProtocol 的区别：本方法会执行迁移（PC → Web）并加锁。
func (s *Selector) SelectProtocol(target model.ProtocolID, lock bool) SelectorOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.activeLocked()
	if cur == target {
		if s.locked == lock {
			return SelectorOutcome{}
		}
		s.locked = lock
		return SelectorOutcome{To: target, Reason: model.ReasonUserLocked, Auto: false}
	}
	// PC → Web 手动锁定切换；Web → PC 手动切换走 TryUpgrade(manual=true)。
	if target == model.Proto189 && s.state == StatePCReady {
		s.state = StateWebReady
		s.pcFailStreak = 0
		s.locked = lock
		return SelectorOutcome{Switched: true, From: model.Proto189PC, To: model.Proto189,
			Reason: model.ReasonUserLocked, Auto: false}
	}
	return SelectorOutcome{}
}

// DegradeNotified 返回「一次性提示」是否已发（DualDriver 通知去重用）。
func (s *Selector) DegradeNotified() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.degradeNotified
}

// MarkDegradeNotified 标记「降级提示已发」（通知回调实际发送后调用；
// 一个降级段只提示一次，TryUpgrade 成功时复位）。
func (s *Selector) MarkDegradeNotified() {
	s.mu.Lock()
	s.degradeNotified = true
	s.mu.Unlock()
}

// degradeLocked 执行降级（调用方持锁）。
func (s *Selector) degradeLocked(reason model.ProtocolEventReason) SelectorOutcome {
	oc := SelectorOutcome{Switched: true, From: model.Proto189PC, To: model.Proto189,
		Reason: reason, Auto: true}
	s.state = StateWebReady
	s.pcFailStreak = 0
	return oc
}

// windowFailureRateLocked 计算滑窗失败率（调用方持锁；空窗返回 0）。
func (s *Selector) windowFailureRateLocked(now time.Time) float64 {
	if len(s.events) == 0 {
		return 0
	}
	var fail, total int
	for _, e := range s.events {
		if now.Sub(e.at) > s.cfg.FailureWindow {
			continue
		}
		total++
		if !e.ok {
			fail++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(fail) / float64(total)
}

// appendEvent 追加采样并裁剪滑窗（旧于窗口的样本直接丢弃）。
func appendEvent(evts []faceEvent, e faceEvent, now time.Time, window time.Duration) []faceEvent {
	evts = append(evts, e)
	// 裁剪：保留窗口内的样本（时间有序，找第一个仍在窗口内的下标）。
	cut := 0
	for cut < len(evts) && now.Sub(evts[cut].at) > window {
		cut++
	}
	if cut > 0 {
		evts = evts[:copy(evts, evts[cut:])]
	}
	return evts
}
