// SPDX-License-Identifier: AGPL-3.0-or-later
// policy.go —— 探测结论 → 账号 8 态转移与记账（纯函数层，表驱动测试的目标）。
//
// 全部规则来自增量设计 §8.1/§8.2 与 §9.2 的 UI 引导文案映射表（P2-04）：
//   - net_error 只累加计数不改状态，连续 NetFailStreakStop 次（默认 3）才转
//     network_error —— 网络抖动 ≠ 会话失效（验收④）；
//   - captcha_required 立即转状态，且 1h 窗口内累计 CaptchaLimit 次（默认 3）
//     即暂停调度（验收⑤：此后网络请求数 0）；
//   - expired / invalid_grant → need_reauth；temp_blocked → temp_blocked；
//     protocol_changed → protocol_changed；OK → 回 normal 并清全部计数；
//   - 间隔自适应（验收⑥）：失败翻倍至 MaxInterval；temp_blocked 用服务端
//     Retry-After 钳制到 [5min, MaxInterval]。
package authprobe

import (
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// Policy 是探测策略（对齐增量设计 §8.1 的 AuthProbePolicy 裁决）。
type Policy struct {
	// Interval 是默认探测周期（15min）。
	Interval time.Duration
	// MaxInterval 是失败退避后的上限（60min）。
	MaxInterval time.Duration
	// Timeout 是单次探测的预算（由 Prober 实现承担；本层仅透传）。
	Timeout time.Duration
	// NetFailStreakToError 是连续 net_error 转 network_error 的阈值（3）。
	NetFailStreakToError int
	// FailStreakStop 是连续探测失败即停止调度的阈值（3）。
	FailStreakStop int
	// CaptchaWindow 是验证码计数窗口（1h）。
	CaptchaWindow time.Duration
	// CaptchaLimit 是窗口内的暂停阈值（3）。
	CaptchaLimit int
	// MinBackoff 是 temp_blocked 无 Retry-After 时的保底退避（5min）。
	MinBackoff time.Duration
}

// DefaultPolicy 返回默认策略（§7.9 / §8.1 裁决值）。
func DefaultPolicy() Policy {
	return Policy{
		Interval:             15 * time.Minute,
		MaxInterval:          60 * time.Minute,
		Timeout:              2 * time.Second,
		NetFailStreakToError: 3,
		FailStreakStop:       3,
		CaptchaWindow:        time.Hour,
		CaptchaLimit:         3,
		MinBackoff:           5 * time.Minute,
	}
}

// normalize 补齐零值字段（测试可只填关心的维度）。
func (p Policy) normalize() Policy {
	def := DefaultPolicy()
	if p.Interval <= 0 {
		p.Interval = def.Interval
	}
	if p.MaxInterval <= 0 {
		p.MaxInterval = def.MaxInterval
	}
	if p.NetFailStreakToError <= 0 {
		p.NetFailStreakToError = def.NetFailStreakToError
	}
	if p.FailStreakStop <= 0 {
		p.FailStreakStop = def.FailStreakStop
	}
	if p.CaptchaWindow <= 0 {
		p.CaptchaWindow = def.CaptchaWindow
	}
	if p.CaptchaLimit <= 0 {
		p.CaptchaLimit = def.CaptchaLimit
	}
	if p.MinBackoff <= 0 {
		p.MinBackoff = def.MinBackoff
	}
	return p
}

// State 是一次探测前的账号记账快照（循环从 store 读出，Apply 后写回）。
type State struct {
	Status               model.AccountStatus
	StatusDetail         string
	ProbeFailStreak      int
	NetFailStreak        int
	CaptchaChallenges1h  int
	CaptchaWindowStartAt time.Time
	LastProbeAt          time.Time
	LastProbeOKAt        time.Time
}

// Outcome 是探测后的转移结果（loop 落库与调度决策的唯一输入）。
type Outcome struct {
	// Status 为空串语义 = 状态不变（net_error 未达阈值时）。
	Status       model.AccountStatus
	StatusDetail string
	Next         State
	// Interval 是建议的下次探测间隔（自适应，验收⑥）。
	Interval time.Duration
	// StopScheduled 为 true 表示停止周期调度（验证码暂停 / 连续失败熔断）。
	StopScheduled bool
	// PauseReason 是暂停原因（诊断/UI 展示；未暂停为空）。
	PauseReason string
}

// ApplyOutcome 是 8 态转移的唯一事实源（纯函数）。
//
// verdict 已由 classify.VerdictOf 折算；retryAfter 是 temp_blocked 的服务端
// 建议等待（0 = 无）；now 由调用方注入时钟。
func ApplyOutcome(prev State, verdict model.ProbeVerdict, retryAfter time.Duration, now time.Time, p Policy) Outcome {
	p = p.normalize()
	out := Outcome{Next: prev, Status: prev.Status, StatusDetail: prev.StatusDetail}
	out.Next.LastProbeAt = now

	switch verdict {
	case model.ProbeOK:
		// 存活：状态回 normal，全部失败计数清零（§8.2）。
		out.Status = model.AccountNormal
		out.StatusDetail = ""
		out.Next.Status = out.Status
		out.Next.StatusDetail = ""
		out.Next.ProbeFailStreak = 0
		out.Next.NetFailStreak = 0
		out.Next.CaptchaChallenges1h = 0
		out.Next.CaptchaWindowStartAt = time.Time{}
		out.Next.LastProbeOKAt = now
		out.Interval = p.Interval
		out.StopScheduled = false

	case model.ProbeNetError:
		// 网络抖动：只累加计数；连续 NetFailStreakToError 次才转 network_error（验收④）。
		out.Next.NetFailStreak = prev.NetFailStreak + 1
		if out.Next.NetFailStreak >= p.NetFailStreakToError {
			out.Status = model.AccountNetworkError
			out.StatusDetail = "连续网络错误（探测不可达）"
			out.Next.Status = out.Status
			out.Next.StatusDetail = out.StatusDetail
		}
		out.Interval = nextInterval(p.Interval, prev.ProbeFailStreak+1, 0, p)
		out.StopScheduled = out.Next.NetFailStreak >= p.FailStreakStop
		if out.StopScheduled {
			out.PauseReason = "连续网络失败，暂停周期探测"
		}

	case model.ProbeExpired, model.ProbeInvalidGrant:
		// 会话失效：立即 need_reauth（9.2 表），连续失败计数累加。
		out.Status = model.AccountNeedReauth
		out.StatusDetail = "凭证已失效，需重新授权"
		out.Next.Status = out.Status
		out.Next.StatusDetail = out.StatusDetail
		out.Next.ProbeFailStreak = prev.ProbeFailStreak + 1
		out.Next.NetFailStreak = 0
		out.Interval = nextInterval(p.Interval, out.Next.ProbeFailStreak, 0, p)
		out.StopScheduled = out.Next.ProbeFailStreak >= p.FailStreakStop
		if out.StopScheduled {
			out.PauseReason = "连续探测失败（需重新授权），暂停周期探测"
		}

	case model.ProbeCaptchaRequired:
		// 验证码：立即转状态 + 滑动窗口计数；窗口内达到 CaptchaLimit 即暂停（验收⑤）。
		out.Status = model.AccountCaptchaRequired
		out.StatusDetail = "云端要求人工验证（验证码/滑块）"
		out.Next.Status = out.Status
		out.Next.StatusDetail = out.StatusDetail
		// 窗口过期则重开。
		if prev.CaptchaWindowStartAt.IsZero() || now.Sub(prev.CaptchaWindowStartAt) > p.CaptchaWindow {
			out.Next.CaptchaWindowStartAt = now
			out.Next.CaptchaChallenges1h = 1
		} else {
			out.Next.CaptchaWindowStartAt = prev.CaptchaWindowStartAt
			out.Next.CaptchaChallenges1h = prev.CaptchaChallenges1h + 1
		}
		out.Next.ProbeFailStreak = prev.ProbeFailStreak + 1
		out.Next.NetFailStreak = 0
		out.Interval = nextInterval(p.Interval, out.Next.ProbeFailStreak, 0, p)
		if out.Next.CaptchaChallenges1h >= p.CaptchaLimit {
			out.StopScheduled = true
			out.PauseReason = "1 小时内连续多次要求验证码，已暂停自动探测"
		}

	case model.ProbeTempBlocked:
		// 短时封禁：temp_blocked 状态 + Retry-After 自适应退避（§9.1）。
		out.Status = model.AccountTempBlocked
		if retryAfter > 0 {
			out.StatusDetail = "触发临时限制，建议稍后重试"
		} else {
			out.StatusDetail = "触发临时限制"
		}
		out.Next.Status = out.Status
		out.Next.StatusDetail = out.StatusDetail
		out.Next.ProbeFailStreak = prev.ProbeFailStreak + 1
		out.Next.NetFailStreak = 0
		out.Interval = nextInterval(p.Interval, out.Next.ProbeFailStreak, retryAfter, p)
		out.StopScheduled = out.Next.ProbeFailStreak >= p.FailStreakStop
		if out.StopScheduled {
			out.PauseReason = "连续探测失败（临时封禁），暂停周期探测"
		}

	case model.ProbeProtocolChanged:
		// 协议变更：唯一不自动恢复的态（需程序升级），状态转移后即停调度。
		out.Status = model.AccountProtocolChanged
		out.StatusDetail = "云端接口已变更，当前版本暂不支持"
		out.Next.Status = out.Status
		out.Next.StatusDetail = out.StatusDetail
		out.Next.ProbeFailStreak = prev.ProbeFailStreak + 1
		out.Interval = p.MaxInterval
		out.StopScheduled = true
		out.PauseReason = "云端协议变更，停止探测等待程序升级"

	default:
		// 未分类：不改状态，仅计数（与 net_error 同等待遇，保守）。
		out.Next.NetFailStreak = prev.NetFailStreak + 1
		out.Interval = nextInterval(p.Interval, prev.ProbeFailStreak+1, 0, p)
	}
	return out
}

// nextInterval 计算自适应间隔（验收⑥）：
//   - temp_blocked 有 Retry-After → 钳制到 [MinBackoff, MaxInterval]；
//   - 其余失败 → base × 2^streak，封顶 MaxInterval；
//   - 成功路径不走本函数（ApplyOutcome 直接给 p.Interval）。
func nextInterval(base time.Duration, failStreak int, retryAfter time.Duration, p Policy) time.Duration {
	if retryAfter > 0 {
		if retryAfter < p.MinBackoff {
			retryAfter = p.MinBackoff
		}
		if retryAfter > p.MaxInterval {
			retryAfter = p.MaxInterval
		}
		return retryAfter
	}
	d := base
	for i := 1; i < failStreak && d < p.MaxInterval; i++ {
		d *= 2
	}
	if d > p.MaxInterval {
		d = p.MaxInterval
	}
	return d
}

// StatusForVerdict 是"7 分类 → 8 态"的直接映射（UI 侧复用；loop 走 ApplyOutcome）。
//
// 注意 net_error 映射为空串（不改状态）——这是它与其余 6 类的本质区别。
func StatusForVerdict(verdict model.ProbeVerdict) model.AccountStatus {
	switch verdict {
	case model.ProbeExpired, model.ProbeInvalidGrant:
		return model.AccountNeedReauth
	case model.ProbeCaptchaRequired:
		return model.AccountCaptchaRequired
	case model.ProbeTempBlocked:
		return model.AccountTempBlocked
	case model.ProbeProtocolChanged:
		return model.AccountProtocolChanged
	default:
		return "" // ok 由 ApplyOutcome 回 normal；net_error 不改状态
	}
}
