// SPDX-License-Identifier: AGPL-3.0-or-later
// placeholder_probe.go —— 占位引擎运行时自适应控制器（SDD §4.1 五项）：
//
//	① 启动探测：auto 模式冷启动调 internal/winfs/cfapi.Probe（可注入假结果驱动测试）；
//	② 结果持久化：探测结论写 config.json → placeholder.probe；冷启动自动重探；
//	   「重新探测」按钮经 Reprobe()（PATCH /settings placeholder.probe.reprobe）；
//	③ 切换互斥：同一进程同一时刻只走一条路径（全局生效引擎，切换仅影响新会话，
//	   不改动已存在的同步盘文件与索引 —— SDD ②约束）；
//	④ 降级提示：auto 探测失败落 L1 时发 placeholder_downgrade 事件（托盘/黄条）；
//	⑤ spike 定位：探测绑定复用 cmd/spike-cfapi 的校正实现（internal/winfs/cfapi）。
package app

import (
	"context"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	cloudsync "github.com/cloudsync/drive/internal/sync"
	"github.com/cloudsync/drive/internal/winfs/cfapi"
	"github.com/cloudsync/drive/internal/winfs/l1"
)

// PlaceholderController 是占位引擎决策与探测的单一入口。
type PlaceholderController struct {
	mu         stdsync.Mutex
	ph         config.Placeholder // 当前占位配置（含最近探测快照）
	effective  string             // 当前生效引擎（cfapi|l1|winfsp_junction）
	cfgPath    string
	probe      func() cfapi.ProbeResult // 注入点；nil = cfapi.Probe
	notifier   *notify.Notifier
	providerID string
}

// NewPlaceholderController 构造控制器。
func NewPlaceholderController(ph config.Placeholder, cfgPath, providerID string,
	notifier *notify.Notifier) *PlaceholderController {

	return &PlaceholderController{
		ph:         config.MigratePlaceholder(ph),
		cfgPath:    cfgPath,
		providerID: providerID,
		notifier:   notifier,
		probe:      cfapi.Probe,
	}
}

// SetProbeFunc 注入假探测（测试决策树用；生产勿用）。
func (c *PlaceholderController) SetProbeFunc(f func() cfapi.ProbeResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probe = f
}

// runProbe 执行一次探测（当前注入实现）。
func (c *PlaceholderController) runProbe() cfapi.ProbeResult {
	c.mu.Lock()
	f := c.probe
	c.mu.Unlock()
	if f == nil {
		f = cfapi.Probe
	}
	return f()
}

// Resolve 执行决策（启动/模式变更后调用），返回生效引擎。
// force_l1 / winfsp_junction 跳过探测直接生效；cfapi 强制生效但仍探测供诊断；
// auto 按探测结果决定并持久化（SDD ①②）。
func (c *PlaceholderController) Resolve(ctx context.Context) string {
	c.mu.Lock()
	mode := c.ph.Mode
	c.mu.Unlock()

	switch mode {
	case config.PlaceholderModeL1:
		return c.apply(config.PlaceholderModeL1)
	case config.PlaceholderModeWinFspJunction:
		return c.apply(config.PlaceholderModeWinFspJunction)
	case config.PlaceholderModeCFAPI:
		// 强制 cfapi：仍探测确认可用性——不可用则自动降级 L1 并告警（P0 十轮改进 3）。
		// 不再"配置即信任"：强制一个被系统拒绝的引擎只会让每个文件 ph_file_failed
		// 刷屏、用户看到"文件夹有、文件没有"却无解释。降级让功能可用且可见。
		res := c.probeAndPersist(ctx)
		if res.Available {
			return c.apply(config.PlaceholderModeCFAPI)
		}
		slog.Default().Warn("placeholder.forced_cfapi_unavailable",
			"reason", res.Reason, "hresult", res.HResult)
		c.emitDowngrade(ctx, res)
		return c.apply(config.PlaceholderModeL1)
	default: // auto
		res := c.probeAndPersist(ctx)
		if res.Available {
			return c.apply(config.PlaceholderModeCFAPI)
		}
		c.emitDowngrade(ctx, res)
		return c.apply(config.PlaceholderModeL1)
	}
}

// probeAndPersist 探测并把结论持久化到 config.json（失败仅日志，不阻断启动）。
func (c *PlaceholderController) probeAndPersist(ctx context.Context) cfapi.ProbeResult {
	res := c.runProbe()
	c.mu.Lock()
	c.ph.Probe = config.ProbeState{
		Available: res.Available,
		At:        time.Now().UnixMilli(),
		HResult:   res.HResult,
		Mode:      probeModeOf(res),
		Reason:    res.Reason,
	}
	ph := c.ph
	c.mu.Unlock()

	cfg, err := config.Load(c.cfgPath)
	if err != nil {
		return res // 读失败不阻断：内存快照仍是本次探测结果
	}
	cfg.Placeholder.Mode = ph.Mode
	cfg.Placeholder.Probe = ph.Probe
	if err := cfg.Save(c.cfgPath); err != nil {
		return res
	}
	return res
}

// probeModeOf 把探测结论映射为持久化判定值。
func probeModeOf(res cfapi.ProbeResult) string {
	if res.Available {
		return config.PlaceholderModeCFAPI
	}
	if res.Reason == cfapi.ReasonNonWindows {
		return config.PlaceholderModeL1
	}
	return config.PlaceholderModeL1
}

// apply 设定生效引擎并缓存。
func (c *PlaceholderController) apply(mode string) string {
	c.mu.Lock()
	c.effective = mode
	c.mu.Unlock()
	return mode
}

// emitDowngrade 发降级提示事件（SDD ④：托盘通知 + 高级设置黄条文案）。
func (c *PlaceholderController) emitDowngrade(ctx context.Context, res cfapi.ProbeResult) {
	if c.notifier == nil {
		return
	}
	c.notifier.Emit(ctx, notify.Event{
		Kind:  notify.KindPlaceholderDowngrade,
		Title: "当前系统未开放云文件占位",
		Body: "已切换为下载后打开模式（打开前会提示下载）；" +
			"可在高级设置重新探测。判定：" + res.Reason,
		Data: map[string]any{"hresult": res.HResult, "reason": res.Reason},
	})
}

// PatchMode 修改占位模式（切换面；值校验 + 持久化 + 立即重决策）。
func (c *PlaceholderController) PatchMode(ctx context.Context, mode string) (string, error) {
	switch mode {
	case config.PlaceholderModeAuto, config.PlaceholderModeCFAPI,
		config.PlaceholderModeL1, config.PlaceholderModeWinFspJunction:
	default:
		return "", model.E(model.CodeParamInvalid,
			"占位模式 %q 非法（仅 auto/cfapi/l1/winfsp_junction）", mode)
	}
	c.mu.Lock()
	c.ph.Mode = mode
	c.mu.Unlock()

	cfg, err := config.Load(c.cfgPath)
	if err == nil {
		cfg.Placeholder.Mode = mode
		_ = cfg.Save(c.cfgPath) // 持久化失败仅日志：内存态已生效
	}
	return c.Resolve(ctx), nil
}

// Reprobe 手动重新探测（用户换机/系统更新/解除组策略后；SDD ②）。
// auto 模式重决策；强制模式仅刷新探测展示、不改变决策。
func (c *PlaceholderController) Reprobe(ctx context.Context) config.ProbeState {
	c.mu.Lock()
	mode := c.ph.Mode
	c.mu.Unlock()

	switch mode {
	case config.PlaceholderModeL1, config.PlaceholderModeWinFspJunction:
		// force_l1 跳过探测（T-19 验收：force_l1 不探测直接 L1）。
	case config.PlaceholderModeCFAPI:
		res := c.probeAndPersist(ctx)
		if res.Available {
			c.apply(config.PlaceholderModeCFAPI)
		} else {
			slog.Default().Warn("placeholder.forced_cfapi_unavailable",
				"reason", res.Reason, "hresult", res.HResult)
			c.emitDowngrade(ctx, res)
			c.apply(config.PlaceholderModeL1)
		}
	default: // auto
		res := c.probeAndPersist(ctx)
		if res.Available {
			c.apply(config.PlaceholderModeCFAPI)
		} else {
			c.emitDowngrade(ctx, res)
			c.apply(config.PlaceholderModeL1)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ph.Probe
}

// Snapshot 返回当前占位配置（含探测快照；settings GET 用）。
func (c *PlaceholderController) Snapshot() config.Placeholder {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ph
}

// Effective 返回当前生效引擎（Resolve 后有意义）。
func (c *PlaceholderController) Effective() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.effective
}

// Decider 返回注入 api 的决策函数：生效引擎 + 占位创建器。
// 同步盘互斥由此保证：同一进程同一时刻只返回一条路径（SDD ③）。
func (c *PlaceholderController) Decider() func() (model.PlaceholderEngine, cloudsync.PlaceholderCreator) {
	return func() (model.PlaceholderEngine, cloudsync.PlaceholderCreator) {
		c.mu.Lock()
		eff := c.effective
		c.mu.Unlock()
		switch eff {
		case config.PlaceholderModeCFAPI:
			return model.EngineCFAPI, cfapi.NewCreator(c.providerID, nil)
		case config.PlaceholderModeWinFspJunction:
			return model.EngineWinFspJunction, nil // L2 junction 兜底（T-22 落地）
		default: // l1（含未 Resolve 时的保守默认）
			return model.EngineHydrateOnOpen, l1.NewCreator()
		}
	}
}
