// SPDX-License-Identifier: AGPL-3.0-or-later
// selector_test.go —— 降级状态机测试（验收③④：1min 内降级 + 绑定稳定）。
package alist189dual

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// newDual 构造一个 Init 完成的门面（PC 面可注入故障脚本）。
func newDual(t *testing.T, clk *clockMut, pcDrv driver.Driver, hooks func(*Options)) *DualDriver {
	t.Helper()
	opts := Options{
		PCFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			if pcDrv == nil {
				return nil, model.E(model.CodeDriverProtocolChange, "pc 握手失败")
			}
			return pcDrv, nil
		},
		WebFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return &okFace{}, nil
		},
		Now: clk.Now,
	}
	if hooks != nil {
		hooks(&opts)
	}
	dd := New(opts)
	cfg := model.AccountConfig{AccountID: "acc-dg", DriveID: DriveID, Alias: "降级号"}
	if err := dd.Init(context.Background(), cfg); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	return dd
}

// TestDegradeWithinOneMinute 验收③：189pc 连续 3 次解析失败 → 同一调用内完成降级
// （注入时钟推进 ≈0，远小于 1min）→ 聚合通知恰 1 次 → 降级后落到 web 面。
func TestDegradeWithinOneMinute(t *testing.T) {
	clk := newClock()
	var events []model.ProtocolEvent
	var notices []string
	dd := newDual(t, clk, &parseFailFace{}, func(o *Options) {
		o.EmitEvent = func(_ context.Context, ev *model.ProtocolEvent) error {
			events = append(events, *ev)
			return nil
		}
		o.Notify = func(kind, title, _ string) { notices = append(notices, kind) }
	})
	if dd.CurrentProtocol() != model.Proto189PC {
		t.Fatalf("初始协议 = %s, 期望 189pc", dd.CurrentProtocol())
	}

	// 前两次解析失败：不降级。
	for i := 0; i < 2; i++ {
		clk.Add(10 * time.Second)
		if _, err := dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1}); err == nil {
			t.Fatalf("第 %d 次失败应上抛错误", i+1)
		}
		if dd.CurrentProtocol() != model.Proto189PC {
			t.Fatalf("第 %d 次失败不应降级", i+1)
		}
	}
	// 第 3 次：迁移 + 新区重试（新区 OK → 调用方拿到成功结果）。
	clk.Add(10 * time.Second)
	res, err := dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1})
	if err != nil || res == nil {
		t.Fatalf("第 3 次调用应完成降级并在 web 面重试成功: %v", err)
	}
	// 降级时延：注入时钟只推进了 30s（真实墙钟 ≈0），远小于 1min（UAT-23）。
	if elapsed := clk.cur.Sub(baseTime); elapsed > time.Minute {
		t.Fatalf("降级时延 %s 应 < 1min（验收③）", elapsed)
	}
	if dd.CurrentProtocol() != model.Proto189 {
		t.Fatalf("降级后协议 = %s, 期望 189", dd.CurrentProtocol())
	}
	// 聚合通知：降级提示恰 1 次（重复失败不再提示）。
	_, _ = dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1})
	if len(notices) != 1 || notices[0] != "credential_protocol_degraded" {
		t.Fatalf("降级通知 = %v, 期望恰 1 次 credential_protocol_degraded", notices)
	}
}

// TestDegradeKeepsAccountIdentity 验收④：降级不改变账号 ID 与绑定。
// 全部审计行 account_id 一致；迁移链 "" → 189pc → 189 原因码正确。
func TestDegradeKeepsAccountIdentity(t *testing.T) {
	clk := newClock()
	var events []model.ProtocolEvent
	dd := newDual(t, clk, &parseFailFace{}, func(o *Options) {
		o.EmitEvent = func(_ context.Context, ev *model.ProtocolEvent) error {
			events = append(events, *ev)
			return nil
		}
	})
	for i := 0; i < 3; i++ {
		_, _ = dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1})
	}
	// 审计行：接入落定 + 降级 = 2 行；account_id 全部一致（验收④）。
	if len(events) != 2 {
		t.Fatalf("审计行 = %d, 期望 2（init + degrade）", len(events))
	}
	for i, ev := range events {
		if ev.AccountID != "acc-dg" {
			t.Fatalf("审计行 %d account_id = %q, 期望 acc-dg（降级不改变账号 ID）", i, ev.AccountID)
		}
	}
	if events[0].ToProtocol != model.Proto189PC || events[0].ReasonCode != model.ReasonProtocolInit {
		t.Fatalf("接入审计 = %s→%s/%s", events[0].FromProtocol, events[0].ToProtocol, events[0].ReasonCode)
	}
	if events[1].FromProtocol != model.Proto189PC || events[1].ToProtocol != model.Proto189 ||
		events[1].ReasonCode != model.ReasonParseFailLimit || !events[1].Auto {
		t.Fatalf("降级审计不符: %+v", events[1])
	}
}

// TestFailureRateDegrade 1h 窗口失败率 >50% → 降级（混合成功样本）。
func TestFailureRateDegrade(t *testing.T) {
	clk := newClock()
	mixed := &flipFace{failAfter: 4}
	dd := newDual(t, clk, mixed, nil)
	// 4 次成功（样本 4/4）+ 1 次失败（4/5 失败率 20%… 继续失败爬升过 50%）。
	for i := 0; i < 4; i++ {
		clk.Add(5 * time.Minute)
		if _, err := dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1}); err != nil {
			t.Fatalf("成功样本 %d 不应报错: %v", i, err)
		}
	}
	// 失败 1 次（1/5）+ 2 次（3/6=50%）+ 1 次（4/7≈57% > 50% → 降级）。
	for i := 0; i < 4; i++ {
		clk.Add(5 * time.Minute)
		_, err := dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1})
		if dd.CurrentProtocol() == model.Proto189 {
			// 降级后重试成功 → err == nil。
			if err != nil {
				t.Fatalf("降级重试应成功: %v", err)
			}
			return
		}
		_ = err
	}
	t.Fatalf("失败率超阈应触发降级")
}

// flipFace 前 N 次成功、之后失败（JSON 解析错误）。
type flipFace struct {
	dualFakeBase
	n         int
	failAfter int
}

func (f *flipFace) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	f.n++
	if f.n <= f.failAfter {
		return &model.ListResult{}, nil
	}
	return nil, jsonSyntaxErr()
}

// TestUserLockPreventsAutoDegrade 用户锁定（protocol_locked）→ 不自动切换。
func TestUserLockPreventsAutoDegrade(t *testing.T) {
	clk := newClock()
	dd := newDual(t, clk, &parseFailFace{}, nil)
	dd.LockProtocol(true)
	if !dd.sel.Locked() {
		t.Fatalf("锁定后 sel.locked 应为 true")
	}
	// 连续 5 次解析失败：锁定 → 不降级。
	for i := 0; i < 5; i++ {
		_, _ = dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1})
	}
	if dd.CurrentProtocol() != model.Proto189PC {
		t.Fatalf("锁定时不应自动降级, 当前 = %s", dd.CurrentProtocol())
	}
	// 解锁后第 6 次：降级照常。
	dd.LockProtocol(false)
	_, _ = dd.List(context.Background(), model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal}, model.Page{Limit: 1})
	if dd.CurrentProtocol() != model.Proto189 {
		t.Fatalf("解锁累计 6 次失败后应降级, 当前 = %s", dd.CurrentProtocol())
	}
}

// TestUpgradeAfterRetryOk 恢复边：24h 静默重试成功 → PC_Ready + 恢复通知。
func TestUpgradeAfterRetryOk(t *testing.T) {
	clk := newClock()
	var notices []string
	// PC 面暂不可用 → Init 落 Web_Ready。
	dd := New(Options{
		PCFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return nil, model.E(model.CodeDriverProtocolChange, "pc 暂不可用")
		},
		WebFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return &okFace{}, nil
		},
		Now:    clk.Now,
		Notify: func(kind, _, _ string) { notices = append(notices, kind) },
	})
	cfg := model.AccountConfig{AccountID: "acc-up", DriveID: DriveID}
	if err := dd.Init(context.Background(), cfg); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if dd.CurrentProtocol() != model.Proto189 {
		t.Fatalf("PC 不可用时应落 Web: %s", dd.CurrentProtocol())
	}
	// 24h 内静默重试被节流：pc 面存在但探测失败也不升级。
	var pcHits int32
	failPC := &probeFailPC{hits: &pcHits}
	dd.pc = &protocolFace{id: model.Proto189PC, drv: failPC, caps: capsPC()}
	if switched, _ := dd.TryUpgradeSilent(context.Background()); switched {
		t.Fatalf("24h 节流窗口内不应升级")
	}
	// 注入时钟 +24h → 静默重试（pc 面探测仍失败）→ 留在 Web。
	clk.Add(24 * time.Hour)
	if switched, _ := dd.TryUpgradeSilent(context.Background()); switched {
		t.Fatalf("pc 面仍解析失败时不应升级")
	}
	// pc 面修好 → 升级成功 + 恢复通知（第三次尝试需再过 24h 节流窗）。
	dd.pc.drv = &okFace{}
	clk.Add(24 * time.Hour)
	switched, err := dd.TryUpgradeSilent(context.Background())
	if err != nil || !switched {
		t.Fatalf("pc 修复后应升级: switched=%v err=%v", switched, err)
	}
	if dd.CurrentProtocol() != model.Proto189PC {
		t.Fatalf("升级后协议 = %s", dd.CurrentProtocol())
	}
	found := false
	for _, k := range notices {
		if k == "credential_protocol_upgraded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("恢复增强模式应通知: %v", notices)
	}
}

// probeFailPC 是探测必失败的 pc 面（升级路径的反例输入）。
type probeFailPC struct {
	dualFakeBase
	hits *int32
}

func (f *probeFailPC) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	atomic.AddInt32(f.hits, 1)
	return nil, model.E(model.CodeDriverProtocolChange, "pc 探测失败")
}
