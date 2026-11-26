// SPDX-License-Identifier: AGPL-3.0-or-later
// probe.go —— authprobe 包与 service 的适配面（T-39）。
//
// authprobe 独立包不 import driver 具体实现（任务书架构约束），因此：
//   - Prober 由本层适配：s.Driver(accountID) → driver.AuthProbe(ctx)；
//   - Sink 由本层适配：auth_probes 表 + accounts 探测记账列（store 单写者）；
//   - AccountGate 由本层持有并共享：TokenSource（刷新）与 Loop（探测）
//     共用同一把每账号锁（§8.2 正交共存语义，验收②）。
//
// 装配：Service.New 惰性构造 Loop；app.Start 用 StartProbeLoop 起后台循环。
package service

import (
	"context"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/authprobe"
	"github.com/cloudsync/drive/internal/driver/httpclient"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// probeGate 是进程级共享的每账号闸门（探测与刷新共用，§8.2）。
var (
	probeGateOnce sync.Once
	probeGate     = httpclient.NewAccountGate()
)

// SharedAccountGate 返回进程级共享闸门（TokenSource 构造时传入同一实例）。
func SharedAccountGate() *httpclient.AccountGate {
	probeGateOnce.Do(func() {})
	return probeGate
}

// probeProber 实现 authprobe.Prober：驱动 AuthProbe 的适配。
type probeProber struct{ s *Service }

// AuthProbe 实现 authprobe.Prober。
func (p probeProber) AuthProbe(ctx context.Context, accountID string) (*model.AuthProbeResult, error) {
	d, err := p.s.Driver(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return d.AuthProbe(ctx)
}

// probeSink 实现 authprobe.Sink：store 单写者适配。
type probeSink struct{ s *Service }

// AppendProbe 实现 authprobe.Sink。
func (p probeSink) AppendProbe(ctx context.Context, rec *model.AuthProbeRecord) error {
	return p.s.opt.Store.AuthProbes().Append(ctx, rec)
}

// LoadAccounts 实现 authprobe.Sink。
func (p probeSink) LoadAccounts(ctx context.Context) ([]model.Account, error) {
	return p.s.opt.Store.Accounts().List(ctx)
}

// GetAccount 实现 authprobe.Sink。
func (p probeSink) GetAccount(ctx context.Context, accountID string) (*model.Account, error) {
	return p.s.opt.Store.Accounts().Get(ctx, accountID)
}

// Apply 实现 authprobe.Sink：状态转移 + 记账列落库。
//
// Status 为空串 = 不改状态（net_error 未达阈值 / ok 路径由 Outcome 显式给出）。
func (p probeSink) Apply(ctx context.Context, accountID string, oc authprobe.Outcome) error {
	return p.s.opt.Store.Accounts().UpdateProbeState(ctx, accountID, probeStateUpdate(oc))
}

// probeStateUpdate 把 authprobe.Outcome 折算成 store 的部分更新
// （指针字段 = 该列要写；authprobe 侧的空值语义在此折算）。
func probeStateUpdate(oc authprobe.Outcome) store.ProbeStateUpdate {
	up := store.ProbeStateUpdate{}
	if oc.Status != "" {
		st := oc.Status
		up.Status = &st
		d := oc.StatusDetail
		up.Detail = &d
	}
	pfs := oc.Next.ProbeFailStreak
	up.ProbeFailStreak = &pfs
	nfs := oc.Next.NetFailStreak
	up.NetFailStreak = &nfs
	cc := oc.Next.CaptchaChallenges1h
	up.CaptchaChallenges1h = &cc
	cw := oc.Next.CaptchaWindowStartAt.UnixMilli()
	up.CaptchaWindowStartAt = &cw
	lp := oc.Next.LastProbeAt.UnixMilli()
	up.LastProbeAt = &lp
	lpo := oc.Next.LastProbeOKAt.UnixMilli()
	up.LastProbeOKAt = &lpo
	return up
}

// ProbeAccountView 是探测状态端点的返回（openapi AccountProbe）。
type ProbeAccountView struct {
	AccountID           string               `json:"accountId"`
	CredKind            model.CredentialKind `json:"credKind"`
	Status              model.AccountStatus  `json:"status"`
	StatusDetail        string               `json:"statusDetail,omitempty"`
	LastProbeAt         int64                `json:"lastProbeAt"`
	LastProbeOKAt       int64                `json:"lastProbeOkAt"`
	ProbeFailStreak     int                  `json:"probeFailStreak"`
	NetFailStreak       int                  `json:"netFailStreak"`
	CaptchaChallenges1h int                  `json:"captchaChallenges1h"`
	Paused              bool                 `json:"paused"`
	PauseReason         string               `json:"pauseReason,omitempty"`
	// Result 仅手动触发响应携带（trigger=user 的单次结论）。
	Result *model.AuthProbeResult `json:"result,omitempty"`
}

// ProbeAccountView 组装某账号的探测状态视图。
func (s *Service) ProbeAccountView(ctx context.Context, id string) (*ProbeAccountView, error) {
	acc, err := s.opt.Store.Accounts().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	paused, reason := s.ProbeLoop().Paused(id)
	return &ProbeAccountView{
		AccountID:           acc.ID,
		CredKind:            acc.CredKind,
		Status:              acc.Status,
		StatusDetail:        acc.StatusDetail,
		LastProbeAt:         acc.LastProbeAt,
		LastProbeOKAt:       acc.LastProbeOKAt,
		ProbeFailStreak:     acc.ProbeFailStreak,
		NetFailStreak:       acc.NetFailStreak,
		CaptchaChallenges1h: acc.CaptchaChallenges1h,
		Paused:              paused,
		PauseReason:         reason,
	}, nil
}

// ProbeAccount 手动触发一次探测（trigger=user；走 singleflight 与记账）。
func (s *Service) ProbeAccount(ctx context.Context, id string) (*ProbeAccountView, error) {
	if _, err := s.opt.Store.Accounts().Get(ctx, id); err != nil {
		return nil, err
	}
	verdict, res, err := s.ProbeLoop().ProbeNow(ctx, id, model.ProbeTriggerUser)
	if err != nil {
		return nil, err
	}
	_ = verdict
	view, err := s.ProbeAccountView(ctx, id)
	if err != nil {
		return nil, err
	}
	view.Result = res
	return view, nil
}

// ResumeProbe 手动解除探测暂停（用户完成验证/重新授权后调用）。
func (s *Service) ResumeProbe(id string) {
	s.ProbeLoop().Resume(id)
}

// StartProbeLoop 启动后台探测循环（app.Start 调用；ctx 取消即退出）。
//
// 经 guardGoroutine 启动（P1 十七轮）：探测循环里的 panic 若无人 recover 会
// 直接终止整个客户端进程（用户侧表现"客户端莫名消失"）。这里兜住并记
// ERROR（goroutine=probe_loop + panic 值 + 栈），进程存活。
func (s *Service) StartProbeLoop(ctx context.Context) {
	if s.ProbeLoop() == nil {
		return
	}
	go guardGoroutine("probe_loop", nil, func() {
		s.ProbeLoop().Run(ctx)
	})
}

// probeLoopOnce 惰性构造探测循环（单次）。
func (s *Service) ProbeLoop() *authprobe.Loop {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probeLoop != nil {
		return s.probeLoop
	}
	opts := []authprobe.LoopOption{
		authprobe.WithClock(func() time.Time { return time.UnixMilli(nowFn()) }),
	}
	if s.opt.Notifier != nil {
		opts = append(opts, authprobe.WithNotifier(s.opt.Notifier))
	}
	if s.opt.ProbePolicy != nil {
		opts = append(opts, authprobe.WithPolicy(*s.opt.ProbePolicy))
	}
	l := authprobe.NewLoop(probeProber{s: s}, probeSink{s: s}, SharedAccountGate(), opts...)
	s.probeLoop = l
	return l
}
