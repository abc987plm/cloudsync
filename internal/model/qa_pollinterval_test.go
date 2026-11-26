// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_pollinterval_test.go —— 独立回归验证：轮询周期边界（model 层）。
//
// 契约（P0 十七轮 cb7b210）：
//   - DefaultPollIntervalSec 保持 300（模型层"未设置"回落值，不得被改成 90）；
//   - MinPollIntervalSec = 10（原 60 下调，与 api.MinPollIntervalSec 对齐）；
//   - MaxPollIntervalSec = 3600；
//   - NormalizeIntervals：<10（含 0/负）→ 300；10~3600 原样；>3600 → 3600。
//
// 为什么必须钉住"30 不得变成 300"：API 侧接受 10~3600，若模型层下限仍是 60，
// 用户设的 30s 会在落库时被悄悄改写成 5min——接口契约与实际行为不一致。
package model

import "testing"

// TestQAPollIntervalConstants 锁死三个常量的取值（改动必须是有意识的裁决）。
func TestQAPollIntervalConstants(t *testing.T) {
	if DefaultPollIntervalSec != 300 {
		t.Fatalf("DefaultPollIntervalSec 必须保持 300（设置项默认 90 是另一层），got %d",
			DefaultPollIntervalSec)
	}
	if MinPollIntervalSec != 10 {
		t.Fatalf("MinPollIntervalSec 应为 10（原 60 已下调），got %d", MinPollIntervalSec)
	}
	if MaxPollIntervalSec != 3600 {
		t.Fatalf("MaxPollIntervalSec 应为 3600，got %d", MaxPollIntervalSec)
	}
}

// TestQANormalizeIntervalsNoSilentRewrite 合法值不得被静默改写（含 30s 这个
// 原下限时代的牺牲品）。
func TestQANormalizeIntervalsNoSilentRewrite(t *testing.T) {
	cases := []struct{ in, want int }{
		{10, 10}, {11, 11}, {30, 30}, {45, 45}, {59, 59}, {60, 60}, {90, 90},
		{120, 120}, {300, 300}, {3599, 3599}, {3600, 3600},
		{9, 300}, {5, 300}, {1, 300}, {0, 300}, {-1, 300}, {-3600, 300},
		{3601, 3600}, {5000, 3600}, {1 << 20, 3600},
	}
	for _, tc := range cases {
		r := &SyncRoot{PollInterval: tc.in}
		r.NormalizeIntervals()
		if r.PollInterval != tc.want {
			t.Fatalf("NormalizeIntervals(%d) = %d，期望 %d", tc.in, r.PollInterval, tc.want)
		}
	}
}
