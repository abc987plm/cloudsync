// SPDX-License-Identifier: AGPL-3.0-or-later
// loop.go —— 探测循环：周期调度 + 手动触发 + singleflight 共享（T-39）。
//
// 并发模型（验收②的实现）：
//   - 所有探测（周期/手动）都经过 AccountGate.Do("probe:"+accountID)；
//   - 同一账号并发 N 次探测 → 底层 HTTP 只发 1 次（singleflight 共享结果）；
//   - 刷新与探测共用同一个 gate 实例（由装配层注入），同一时刻同账号
//     只有一次网络操作（§8.2 的正交共存语义）。
//
// 调度模型：
//   - Run 起一个扫描 ticker（默认 30s 粒度），对每个 SessionCookie 型账号
//     判断"距上次探测 ≥ 该账号自适应间隔"才发探测；
//   - 暂停（验证码窗口超限 / 连续失败 / 协议变更）的账号跳过 → 网络请求数 0；
//   - ctx 取消即退出（任务书要求）。
package authprobe

import (
	"context"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/driver/httpclient"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
)

// Prober 是探测执行抽象（由 service 层适配：driver.AuthProbe）。
type Prober interface {
	// AuthProbe 执行一次凭证存活探测。
	AuthProbe(ctx context.Context, accountID string) (*model.AuthProbeResult, error)
}

// Sink 是探测记账与状态落点的抽象（由 service 层适配 store 单写者）。
type Sink interface {
	// AppendProbe 追加 auth_probes 记录（保留策略由 store 侧 PruneBefore 承担）。
	AppendProbe(ctx context.Context, rec *model.AuthProbeRecord) error
	// LoadAccounts 返回全部账号行（循环只探测 CredKind=SessionCookie 的）。
	LoadAccounts(ctx context.Context) ([]model.Account, error)
	// GetAccount 取单账号（手动触发时读当前记账）。
	GetAccount(ctx context.Context, accountID string) (*model.Account, error)
	// Apply 应用一次探测的转移结果（状态 + 记账列）。
	Apply(ctx context.Context, accountID string, oc Outcome) error
}

// Loop 是探测循环。
type Loop struct {
	prober Prober
	sink   Sink
	gate   *httpclient.AccountGate
	policy Policy
	notify *notify.Notifier
	// intervalOf 可按账号覆盖周期（account.ProbeIntervalSec）；nil 用 policy.Interval。
	intervalOf func(a *model.Account, p Policy) time.Duration

	now func() time.Time

	mu     sync.Mutex
	paused map[string]string // accountID → 暂停原因
	// states 是运行期记账快照（首次探测时从 sink 读入，之后自持）。
	states map[string]State
	stop   chan struct{}
}

// LoopOption 是 Loop 的可选参数。
type LoopOption func(*Loop)

// WithPolicy 覆盖默认策略。
func WithPolicy(p Policy) LoopOption { return func(l *Loop) { l.policy = p } }

// WithNotifier 注入通知器（验证码暂停 / 需重新授权事件）。
func WithNotifier(n *notify.Notifier) LoopOption { return func(l *Loop) { l.notify = n } }

// WithClock 注入时钟（测试用）。
func WithClock(now func() time.Time) LoopOption { return func(l *Loop) { l.now = now } }

// WithIntervalOf 覆盖账号级周期函数。
func WithIntervalOf(f func(a *model.Account, p Policy) time.Duration) LoopOption {
	return func(l *Loop) { l.intervalOf = f }
}

// NewLoop 构造探测循环。gate 传入 nil 时内部新建；
// 需要"探测与刷新共用锁"的装配方必须显式传入共享的 AccountGate。
func NewLoop(prober Prober, sink Sink, gate *httpclient.AccountGate, opts ...LoopOption) *Loop {
	if gate == nil {
		gate = httpclient.NewAccountGate()
	}
	l := &Loop{
		prober: prober,
		sink:   sink,
		gate:   gate,
		policy: DefaultPolicy(),
		notify: notify.New(),
		now:    time.Now,
		paused: map[string]string{},
		states: map[string]State{},
		stop:   make(chan struct{}),
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Paused 返回账号是否被暂停调度及原因。
func (l *Loop) Paused(accountID string) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	reason, ok := l.paused[accountID]
	return ok, reason
}

// ScanTick 是调度扫描的粒度（≤10s 让手动暂停/恢复在秒级生效，同时避免空转）。
const ScanTick = 30 * time.Second

// Run 运行周期循环（阻塞；ctx 取消或 Stop 后返回）。
func (l *Loop) Run(ctx context.Context) {
	ticker := time.NewTicker(ScanTick)
	defer ticker.Stop()
	// 启动后先扫一轮（延迟 5s，避开启动风暴 —— §6.5「启动时零探测」的宽松版）。
	select {
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		return
	case <-l.stop:
		return
	}
	l.scanRound(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.stop:
			return
		case <-ticker.C:
			l.scanRound(ctx)
		}
	}
}

// Stop 请求停止循环（幂等）。
func (l *Loop) Stop() {
	select {
	case <-l.stop:
	default:
		close(l.stop)
	}
}

// scanRound 扫描全部探测目标，对到期的账号各发一次探测（各自 singleflight）。
func (l *Loop) scanRound(ctx context.Context) {
	accs, err := l.sink.LoadAccounts(ctx)
	if err != nil {
		return // 读库失败：本轮跳过（下轮重试），不打断循环
	}
	now := l.now()
	for i := range accs {
		a := accs[i]
		if a.CredKind != model.CredSessionCookie {
			continue // 只有 Cookie 型需要探测循环（§8.1 表）
		}
		if isPaused, _ := l.Paused(a.ID); isPaused {
			// 已暂停：跳过 → 网络请求数 0（验收⑤后半）
			continue
		}
		interval := l.accountInterval(&a)
		last := a.LastProbeAt
		if now.UnixMilli()-last < interval.Milliseconds() {
			continue // 未到期
		}
		// 各账号独立 goroutine：单账号慢不拖累其他账号的周期（探测池面由
		// Prober 实现控制并发；M1 账号数小，不加全局池）。
		// panic 兜底（P1 十八轮）：单账号探测会解云端响应/凭证结构，panic
		// 不能带走进程（否则一个坏凭证就让整个客户端消失）。兜住后本账号
		// 本轮无结果，扫描循环下一轮照常推进。本包不持有 logger，传 nil
		// 回落默认日志器。
		accountID := a.ID // 显式捕获，避免闭包与循环变量耦合
		go logx.Guard("auth_probe", nil, func() {
			_, _, _ = l.ProbeNow(ctx, accountID, model.ProbeTriggerSchedule)
		})
	}
}

// accountInterval 返回账号级有效周期。
func (l *Loop) accountInterval(a *model.Account) time.Duration {
	if l.intervalOf != nil {
		return l.intervalOf(a, l.policy)
	}
	if a.ProbeIntervalSec > 0 {
		return time.Duration(a.ProbeIntervalSec) * time.Second
	}
	return l.policy.Interval
}

// ProbeNow 手动/周期触发一次探测（singleflight 共享；记账 + 状态转移 + 通知）。
//
// 返回值：verdict（探测结论）、result（驱动原始结果，可 nil）、error（仅
// 基础设施错误——探测本身的"失败"不算 error，用 verdict 表达）。
func (l *Loop) ProbeNow(ctx context.Context, accountID string, trigger model.AuthProbeTrigger) (model.ProbeVerdict, *model.AuthProbeResult, error) {
	v, err, _ := l.gate.Do("probe:"+accountID, func() (any, error) {
		return l.probeOnce(ctx, accountID, trigger)
	})
	if err != nil {
		return "", nil, err
	}
	pr, _ := v.(*probeOnceResult)
	if pr == nil {
		return "", nil, nil
	}
	return pr.verdict, pr.result, nil
}

// probeOnceResult 是 singleflight 回调的返回载体。
type probeOnceResult struct {
	verdict model.ProbeVerdict
	result  *model.AuthProbeResult
}

// probeOnce 是单次探测的完整回路：读状态 → 探测 → 分类 → 转移 → 落库 → 通知。
func (l *Loop) probeOnce(ctx context.Context, accountID string, trigger model.AuthProbeTrigger) (any, error) {
	// 已暂停：直接短路（手动触发也遵守暂停——恢复须用户重新授权或点恢复）。
	if isPaused, _ := l.Paused(accountID); isPaused {
		return &probeOnceResult{verdict: model.ProbeNetError}, nil
	}
	acc, err := l.sink.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	start := l.now()
	res, perr := l.prober.AuthProbe(ctx, accountID)
	latency := int(l.now().Sub(start).Milliseconds())
	if res == nil {
		res = &model.AuthProbeResult{}
	}
	res.LatencyMs = latency

	// ① 分类（7 分类唯一入口）。
	verdict := VerdictOf(perr)
	if perr != nil && res.Verdict != "" {
		// 驱动已给出结论（如 webdav 的 AuthProbe 自填 verdict），以分类器为准 ——
		// 分类器是唯一事实源，避免两处逻辑漂移。
		verdict = VerdictOf(perr)
	}
	res.Verdict = verdict

	// ② 记账 + 转移（纯函数）。
	prev := l.stateOf(accountID, acc)
	retryAfter := RetryAfterOf(perr)
	oc := ApplyOutcome(prev, verdict, retryAfter, l.now(), l.policy)

	// ③ 落库：auth_probes 记录 + 账号记账/状态。
	rec := model.ProbeRecordOf(accountID, l.now().UnixMilli(), trigger, res)
	if aerr := l.sink.AppendProbe(ctx, &rec); aerr != nil {
		return nil, aerr
	}
	if aerr := l.sink.Apply(ctx, accountID, oc); aerr != nil {
		return nil, aerr
	}

	// ④ 运行态更新（暂停判定 + 快照）。
	l.mu.Lock()
	l.states[accountID] = oc.Next
	if oc.StopScheduled {
		l.paused[accountID] = oc.PauseReason
	} else if _, was := l.paused[accountID]; was && verdict == model.ProbeOK {
		// 恢复：只有 OK 解除暂停（手动恢复走 Resume）。
		delete(l.paused, accountID)
	}
	l.mu.Unlock()

	// ⑤ 通知（聚合语义：暂停只发一条）。
	if oc.PauseReason != "" {
		l.emit(ctx, notify.KindCredentialProbePaused, accountID, oc.PauseReason)
	} else if verdict == model.ProbeCaptchaRequired {
		l.emit(ctx, notify.KindCredentialCaptcha, accountID, "云端要求人工验证")
	} else if verdict == model.ProbeExpired || verdict == model.ProbeInvalidGrant {
		l.emit(ctx, notify.KindCredentialNeedReauth, accountID, "凭证已失效，需重新授权")
	}
	return &probeOnceResult{verdict: verdict, result: res}, nil
}

// Resume 手动解除暂停（用户完成验证/重新授权后调用）。
func (l *Loop) Resume(accountID string) {
	l.mu.Lock()
	delete(l.paused, accountID)
	l.mu.Unlock()
}

// stateOf 读运行期快照；首次探测从 sink 账号行初始化。
func (l *Loop) stateOf(accountID string, acc *model.Account) State {
	l.mu.Lock()
	if s, ok := l.states[accountID]; ok {
		l.mu.Unlock()
		return s
	}
	l.mu.Unlock()
	return State{
		Status:               acc.Status,
		StatusDetail:         acc.StatusDetail,
		ProbeFailStreak:      acc.ProbeFailStreak,
		NetFailStreak:        acc.NetFailStreak,
		CaptchaChallenges1h:  acc.CaptchaChallenges1h,
		CaptchaWindowStartAt: time.UnixMilli(acc.CaptchaWindowStartAt),
		LastProbeAt:          time.UnixMilli(acc.LastProbeAt),
		LastProbeOKAt:        time.UnixMilli(acc.LastProbeOKAt),
	}
}

// emit 发通知（永不阻塞业务）。
func (l *Loop) emit(ctx context.Context, kind, accountID, body string) {
	if l.notify == nil {
		return
	}
	l.notify.Emit(ctx, notify.Event{
		Kind:  kind,
		Title: "账号凭证状态变化",
		Body:  body,
		Data:  map[string]any{"accountId": accountID},
	})
}
