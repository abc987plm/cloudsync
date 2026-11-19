// SPDX-License-Identifier: AGPL-3.0-or-later
// placeholder_probe_test.go —— 占位控制器决策树（T-19 探测验收，假探测结果注入）。
package app

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/winfs/cfapi"
)

// recordingSink 记录通知事件（降级提示断言用）。
type recordingSink struct {
	mu     sync.Mutex
	events []notify.Event
}

func (r *recordingSink) Emit(_ context.Context, ev notify.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingSink) kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	for i, e := range r.events {
		out[i] = e.Kind
	}
	return out
}

// newPhFixture 构造控制器 + 记录 sink + 临时 config.json。
func newPhFixture(t *testing.T, mode string) (*PlaceholderController, *recordingSink, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.Placeholder.Mode = mode
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("保存配置: %v", err)
	}
	sink := &recordingSink{}
	nf := notify.New(sink).WithClock(func() time.Time { return time.Unix(1700000000, 0) })
	ctl := NewPlaceholderController(cfg.Placeholder, cfgPath, cfg.ProviderID, nf)
	return ctl, sink, cfgPath
}

// TestResolveAutoAvailable auto + 探测成功 → cfapi，探测结论持久化。
func TestResolveAutoAvailable(t *testing.T) {
	ctl, _, cfgPath := newPhFixture(t, config.PlaceholderModeAuto)
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: true, Reason: cfapi.ReasonAvailable}
	})
	eff := ctl.Resolve(context.Background())
	if eff != config.PlaceholderModeCFAPI {
		t.Fatalf("生效引擎应 cfapi: %s", eff)
	}
	if !ctl.Snapshot().Probe.Available {
		t.Fatal("探测快照应可用")
	}
	// 持久化：config.json 里 probe.available=true。
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Placeholder.Probe.Available || cfg.Placeholder.Probe.At == 0 {
		t.Fatalf("探测结论未持久化: %+v", cfg.Placeholder.Probe)
	}
}

// TestResolveAutoAccessDenied auto + E_ACCESSDENIED → l1 + 降级提示事件。
func TestResolveAutoAccessDenied(t *testing.T) {
	ctl, sink, _ := newPhFixture(t, config.PlaceholderModeAuto)
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: false,
			HResult: cfapi.HRCloudFileAccessDenied, Reason: cfapi.ReasonAccessDenied}
	})
	eff := ctl.Resolve(context.Background())
	if eff != config.PlaceholderModeL1 {
		t.Fatalf("生效引擎应 l1: %s", eff)
	}
	kinds := sink.kinds()
	if len(kinds) != 1 || kinds[0] != notify.KindPlaceholderDowngrade {
		t.Fatalf("降级提示事件缺失: %v", kinds)
	}
}

// TestForceL1SkipsProbe force_l1 跳过探测直接 L1（T-19 验收：不探测）。
func TestForceL1SkipsProbe(t *testing.T) {
	ctl, sink, _ := newPhFixture(t, config.PlaceholderModeL1)
	called := false
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		called = true
		return cfapi.ProbeResult{Available: true}
	})
	eff := ctl.Resolve(context.Background())
	if eff != config.PlaceholderModeL1 {
		t.Fatalf("生效引擎应 l1: %s", eff)
	}
	if called {
		t.Fatal("force_l1 不得探测")
	}
	if len(sink.kinds()) != 0 {
		t.Fatal("强制模式不发降级事件")
	}
}

// TestForcedCFAPIProbesForDiagnostics 强制 cfapi（P0 十轮改进 3 语义）：
// 探测可用 → 生效 cfapi；探测不可用 → 自动降级 l1 并告警（不再每文件刷错误）。
func TestForcedCFAPIProbesForDiagnostics(t *testing.T) {
	// 可用 → cfapi。
	ctl, _, _ := newPhFixture(t, config.PlaceholderModeCFAPI)
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: true, Reason: cfapi.ReasonAvailable}
	})
	if eff := ctl.Resolve(context.Background()); eff != config.PlaceholderModeCFAPI {
		t.Fatalf("探测可用应生效 cfapi: %s", eff)
	}

	// 不可用 → 降级 l1 + 降级事件。
	ctl2, sink, _ := newPhFixture(t, config.PlaceholderModeCFAPI)
	ctl2.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: false,
			HResult: cfapi.HRCloudFileAccessDenied, Reason: cfapi.ReasonAccessDenied}
	})
	eff := ctl2.Resolve(context.Background())
	if eff != config.PlaceholderModeL1 {
		t.Fatalf("配置强制但探测不可用必须自动降级 l1（否则文件静默缺失）: %s", eff)
	}
	kinds := sink.kinds()
	found := false
	for _, k := range kinds {
		if k == notify.KindPlaceholderDowngrade {
			found = true
		}
	}
	if !found {
		t.Fatalf("降级必须发告警事件: %v", kinds)
	}
	if ctl2.Snapshot().Probe.Available {
		t.Fatal("探测失败但快照应如实记录")
	}
}

// TestPatchMode 切换面：合法切换即时生效并持久化；非法值报 PARAM_INVALID。
func TestPatchMode(t *testing.T) {
	ctl, _, cfgPath := newPhFixture(t, config.PlaceholderModeL1)
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: true, Reason: cfapi.ReasonAvailable}
	})
	eff, err := ctl.PatchMode(context.Background(), config.PlaceholderModeAuto)
	if err != nil {
		t.Fatalf("切换 auto: %v", err)
	}
	if eff != config.PlaceholderModeCFAPI {
		t.Fatalf("auto 决策应 cfapi: %s", eff)
	}
	cfg, _ := config.Load(cfgPath)
	if cfg.Placeholder.Mode != config.PlaceholderModeAuto {
		t.Fatalf("模式未持久化: %s", cfg.Placeholder.Mode)
	}

	_, err = ctl.PatchMode(context.Background(), "bogus")
	if model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("非法模式应报 PARAM_INVALID: %v", err)
	}
}

// TestReprobeForceL1Skips 强制模式下重探按钮跳过探测（验收：force_l1 不探测）。
func TestReprobeForceL1Skips(t *testing.T) {
	ctl, _, _ := newPhFixture(t, config.PlaceholderModeL1)
	called := false
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		called = true
		return cfapi.ProbeResult{Available: true}
	})
	ctl.Reprobe(context.Background())
	if called {
		t.Fatal("force_l1 下 Reprobe 不得探测")
	}
}

// TestReprobeAutoRedecides auto 模式下重探按钮重决策（用户换机后切回原生）。
func TestReprobeAutoRedecides(t *testing.T) {
	ctl, _, _ := newPhFixture(t, config.PlaceholderModeAuto)
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: false,
			HResult: cfapi.HRCloudFileAccessDenied, Reason: cfapi.ReasonAccessDenied}
	})
	if eff := ctl.Resolve(context.Background()); eff != config.PlaceholderModeL1 {
		t.Fatalf("初始应 l1: %s", eff)
	}
	// 用户解除限制后重探：变可用 → 切回 cfapi（SDD：L1 不是终点）。
	ctl.SetProbeFunc(func() cfapi.ProbeResult {
		return cfapi.ProbeResult{Available: true, Reason: cfapi.ReasonAvailable}
	})
	probe := ctl.Reprobe(context.Background())
	if !probe.Available {
		t.Fatal("重探快照应可用")
	}
	if eff := ctl.Effective(); eff != config.PlaceholderModeCFAPI {
		t.Fatalf("重探后应切回 cfapi: %s", eff)
	}
}
