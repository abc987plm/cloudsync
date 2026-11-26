// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_scheduler_test.go —— 独立回归验证：周期调度的"取哪个数字"优先级。
//
// P0 十七轮（73b6430）的契约：同步盘显式 pollInterval>0 → 用自身；=0 → 用
// 注入闭包（生产 = 设置项 sync.poll_interval_sec，默认 90）；闭包未注入或
// 返回 ≤0 → 回落 model.DefaultPollIntervalSec（300）。
//
// 实现方的 scheduler_test.go 只覆盖了"不注入闭包"的情况（r3 用 300s），
// 注入闭包这条**生产实际路径**此前无用例 —— 本文件补齐，并额外锁死
// "显式值优先于全局设置"（否则用户单独调过的盘会被全局设置悄悄改写）。
package sync

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestQASchedulerPollIntervalPriority 逐 tick 验证三个来源的优先级。
func TestQASchedulerPollIntervalPriority(t *testing.T) {
	roots := []model.SyncRoot{
		{ID: "r-self", State: model.SyncRootActive, PollInterval: 120}, // 显式 120s
		{ID: "r-zero", State: model.SyncRootActive, PollInterval: 0},   // 未指定 → 闭包
	}
	fake := &fakeRootReconciler{}
	now := time.Unix(1700000000, 0)
	closureCalls := 0
	sched := NewScheduler(SchedulerOptions{
		Store:   &schedStore{roots: roots},
		Now:     func() time.Time { return now },
		Locks:   nil,
		Factory: func(context.Context) (RootReconciler, error) { return fake, nil },
		DefaultPollInterval: func() int {
			closureCalls++
			return 30 // 生产里是"读设置项"，默认 90
		},
	})

	// t0：两个盘都没跑过 → 都跑。
	sched.TickOnce(context.Background())
	if len(fake.ran) != 2 || fake.ran[0] != "r-self" || fake.ran[1] != "r-zero" {
		t.Fatalf("首轮两个活跃盘都应调度: %v", fake.ran)
	}

	// t0+30s：只有 r-zero（闭包 30s）到期；r-self（120s）未到期。
	now = now.Add(30 * time.Second)
	fake.ran = nil
	sched.TickOnce(context.Background())
	if len(fake.ran) != 1 || fake.ran[0] != "r-zero" {
		t.Fatalf("30s 后应仅 r-zero 到期（闭包值生效）: %v", fake.ran)
	}

	// t0+61s：r-zero 再次到期（30s 周期）；r-self 仍未到 120s。
	now = now.Add(31 * time.Second)
	fake.ran = nil
	sched.TickOnce(context.Background())
	if len(fake.ran) != 1 || fake.ran[0] != "r-zero" {
		t.Fatalf("61s 后仍应仅 r-zero: %v", fake.ran)
	}

	// t0+121s：r-self 的 120s 到期（自身值优先于闭包的 30s——若被闭包覆盖
	// 则 r-self 在 t0+30/60/90/120 各跑一次，此断言会失败）。
	now = now.Add(60 * time.Second)
	fake.ran = nil
	sched.TickOnce(context.Background())
	if len(fake.ran) != 2 {
		t.Fatalf("121s 时 r-self（120s）与 r-zero 都应到期: %v", fake.ran)
	}
	if closureCalls == 0 {
		t.Fatal("存在 pollInterval=0 的盘时必须调用注入闭包")
	}
}

// TestQASchedulerNoInjectionFallsBackToModelDefault 未注入闭包 → 用 300s。
func TestQASchedulerNoInjectionFallsBackToModelDefault(t *testing.T) {
	fake := &fakeRootReconciler{}
	now := time.Unix(1700000000, 0)
	sched := NewScheduler(SchedulerOptions{
		Store:   &schedStore{roots: []model.SyncRoot{{ID: "r0", State: model.SyncRootActive}}},
		Now:     func() time.Time { return now },
		Factory: func(context.Context) (RootReconciler, error) { return fake, nil },
	})
	sched.TickOnce(context.Background())
	if len(fake.ran) != 1 {
		t.Fatalf("首轮应调度 1 次: %v", fake.ran)
	}
	now = now.Add(299 * time.Second)
	sched.TickOnce(context.Background())
	if len(fake.ran) != 1 {
		t.Fatalf("299s 时不应重新调度（默认 300s）: %v", fake.ran)
	}
	now = now.Add(2 * time.Second)
	sched.TickOnce(context.Background())
	if len(fake.ran) != 2 {
		t.Fatalf("301s 时应到期重跑: %v", fake.ran)
	}
}

// TestQASchedulerDefaultPollIntervalIgnoresNonPositive 闭包返回 0/负数 →
// 回落 model 默认（调度间隔不能为 0，否则变忙等）。
func TestQASchedulerDefaultPollIntervalIgnoresNonPositive(t *testing.T) {
	for _, v := range []int{0, -1, -3600} {
		sched := NewScheduler(SchedulerOptions{DefaultPollInterval: func() int { return v }})
		if got := sched.defaultPollInterval(); got != model.DefaultPollIntervalSec {
			t.Fatalf("闭包返回 %d 时应回落 %d，got %d", v, model.DefaultPollIntervalSec, got)
		}
	}
	// 注入合法值 → 原样使用（不二次钳制）。
	sched := NewScheduler(SchedulerOptions{DefaultPollInterval: func() int { return 30 }})
	if got := sched.defaultPollInterval(); got != 30 {
		t.Fatalf("闭包返回 30 应原样使用，got %d", got)
	}
	if model.DefaultPollIntervalSec != 300 {
		t.Fatalf("model.DefaultPollIntervalSec 必须保持 300，got %d", model.DefaultPollIntervalSec)
	}
}
