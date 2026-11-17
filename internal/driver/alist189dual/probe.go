// SPDX-License-Identifier: AGPL-3.0-or-later
// probe.go —— 主动探测动作与风控预算（T-37 Y，SDD §5.3.4（8）/ FR-1I）。
//
// 探测间隔表（15 分钟预算的唯一实现点）：
//
//	有 ≥1 个 active 同步盘或 mounted 挂载 → 15min（可配 5–60min）
//	仅有浏览行为                          → 0（不探测；打开文件页时按需探测一次）
//	上次探测触发风控特征                  → 60min
//	1h 内 ≥3 次 AUTH_CAPTCHA_REQUIRED     → 0（停止探测；账号转「已暂停：频繁验证」，
//	                                        由 T-39 authprobe.Loop 的滑窗机制承接）
//	账号 status != normal                 → 0（停止定时探测，仅用户主动操作时探测一次）
//
// 与 T-39 authprobe 的关系：Loop 负责调度与记账（AppendProbe/8 态转移），
// 本文件负责「189 特有的间隔策略」与「最便宜的探测动作」——service 层经
// authprobe.WithIntervalOf 把 IntervalFor 接进账号级周期（探测预算接线）。
package alist189dual

import (
	"context"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// BudgetConfig 是探测预算的全部可调参数（验收⑥：预算可配 + 注入时钟贯穿）。
type BudgetConfig struct {
	// ActiveInterval 是活跃账号的探测间隔（默认 15min；可配 5–60min）。
	ActiveInterval time.Duration
	// MinInterval 是周期下限钳制（默认 5min——5 分钟以下的探测本身是风控诱因）。
	MinInterval time.Duration
	// MaxInterval 是周期上限钳制（默认 60min）。
	MaxInterval time.Duration
	// RiskBackoff 是「上次探测触发风控」后的拉长间隔（默认 60min）。
	RiskBackoff time.Duration
	// CaptchaLimit 是 1h 验证码暂停阈值（默认 3；与 authprobe.Policy.CaptchaLimit 对齐）。
	CaptchaLimit int
	// ProbeTimeout 是单次探测超时（§5.3.4（8）：≤2s）。
	ProbeTimeout time.Duration
}

// DefaultBudgetConfig 返回 SDD 默认预算。
func DefaultBudgetConfig() BudgetConfig {
	return BudgetConfig{
		ActiveInterval: 15 * time.Minute,
		MinInterval:    5 * time.Minute,
		MaxInterval:    60 * time.Minute,
		RiskBackoff:    60 * time.Minute,
		CaptchaLimit:   3,
		ProbeTimeout:   2 * time.Second,
	}
}

func (c BudgetConfig) withDefaults() BudgetConfig {
	if c.ActiveInterval <= 0 {
		c.ActiveInterval = 15 * time.Minute
	}
	if c.MinInterval <= 0 {
		c.MinInterval = 5 * time.Minute
	}
	if c.MaxInterval <= 0 {
		c.MaxInterval = 60 * time.Minute
	}
	if c.RiskBackoff <= 0 {
		c.RiskBackoff = 60 * time.Minute
	}
	if c.CaptchaLimit <= 0 {
		c.CaptchaLimit = 3
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = 2 * time.Second
	}
	return c
}

// IntervalFor 计算某账号的实际探测间隔（返回 0 = 本轮不探测）。
//
// 参数：
//   - activeSyncOrMount：账号有 ≥1 个 active 同步盘或 mounted 挂载（§5.3.4（8）表第 1 行）；
//   - status：账号 8 态（非 normal 停止定时探测）；
//   - lastRisk：上次探测触发风控特征（拉长到 60min）；
//   - captchaCount：1h 滑窗验证码计数（≥ CaptchaLimit → 停止探测；计数由 T-39 Loop 维护）。
func IntervalFor(cfg BudgetConfig, activeSyncOrMount bool, status model.AccountStatus, lastRisk bool, captchaCount int) time.Duration {
	cfg = cfg.withDefaults()
	// ① 1h 内 ≥3 次验证码 → 停止探测（「已暂停：频繁验证」由 Loop 落暂停态）。
	if captchaCount >= cfg.CaptchaLimit {
		return 0
	}
	// ② 非 normal 停止定时探测（need_reauth/captcha_required/temp_blocked/
	//    network_error/protocol_changed/disabled/restricted 都不主动打云端）。
	if status != model.AccountNormal {
		return 0
	}
	// ③ 仅有浏览行为 → 不探测。
	if !activeSyncOrMount {
		return 0
	}
	// ④ 上次探测触发风控 → 拉长到 60min。
	if lastRisk {
		return cfg.RiskBackoff
	}
	// ⑤ 活跃账号 → ActiveInterval，钳制 [Min, Max]（可配 5–60min 的语义）。
	iv := cfg.ActiveInterval
	if iv < cfg.MinInterval {
		iv = cfg.MinInterval
	}
	if iv > cfg.MaxInterval {
		iv = cfg.MaxInterval
	}
	return iv
}

// ProbeCheapest 执行最便宜的探测动作（§5.3.4（8）：≤1 个请求 / ≤2s / 无副作用）。
//
// 动作 = List(个人云根, Limit=1)：既验会话（401/captcha）也验权限（家庭云
// 角色变化会在写路径暴露，浏览面一次根列表足够）。返回值自带 verdict 分类
// （MapVerdict）与耗时；错误一律折叠成 *model.AppError（7 分类可判）。
func ProbeCheapest(ctx context.Context, drv driver.Driver, cfg BudgetConfig) (*model.AuthProbeResult, error) {
	cfg = cfg.withDefaults()
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, cfg.ProbeTimeout)
	defer cancel()

	_, err := drv.List(pctx, model.CloudPath{Drive: DriveID}, model.Page{Limit: 1})
	latency := time.Since(start)
	res := &model.AuthProbeResult{LatencyMs: int(latency.Milliseconds())}

	if err == nil {
		res.Verdict = model.ProbeOK
		res.HTTPStatus = 200
		return res, nil
	}
	ae, ok := model.AsAppError(err)
	if !ok {
		// 非 AppError：按网络类折叠（保守，不改账号状态）。
		res.Verdict = model.ProbeNetError
		res.ErrorCode = string(model.CodeNetReset)
		res.Suggest = "探测请求未返回可分类错误"
		return res, err
	}
	res.ErrorCode = string(ae.Code)
	res.HTTPStatus = ae.HTTPStatus
	res.Verdict = MapVerdict(ae.Code)
	switch res.Verdict {
	case model.ProbeCaptchaRequired, model.ProbeTempBlocked:
		res.RetryAfter = ae.RetryAfter
	}
	return res, err
}
