// SPDX-License-Identifier: AGPL-3.0-or-later
// syncroot_test.go —— 同步盘参数钳制（NormalizeIntervals，P0 十七轮）。
//
// 焦点：轮询周期下限从 60 下调到 10 之后，"接口接受的值必须原样落库"。
// 低于 10（含 0/负数）仍视为"未设置"→ 回落 300；10~59 是合法值。
package model

import "testing"

// TestNormalizeIntervalsPollBounds 轮询周期边界：
// 10~3600 原样保留；<10（含 0/负）回落 300；>3600 钳到 3600。
func TestNormalizeIntervalsPollBounds(t *testing.T) {
	cases := []struct {
		in   int
		want int
		why  string
	}{
		{0, DefaultPollIntervalSec, "0 = 未设置 → 回落 300"},
		{-5, DefaultPollIntervalSec, "负数 = 非法 → 回落 300"},
		{9, DefaultPollIntervalSec, "9 低于下限 10 → 回落 300"},
		{10, 10, "下限本身合法"},
		{30, 30, "10~59 合法（原 60 下限时代会被钳成 300）"},
		{59, 59, "旧下限边界内仍合法"},
		{60, 60, "旧下限值仍合法"},
		{90, 90, "设置项默认值合法"},
		{DefaultPollIntervalSec, DefaultPollIntervalSec, "默认值合法"},
		{MaxPollIntervalSec, MaxPollIntervalSec, "上限本身合法"},
		{3601, MaxPollIntervalSec, "超上限 → 钳到 3600"},
		{99999, MaxPollIntervalSec, "远超上限 → 钳到 3600"},
	}
	for _, tc := range cases {
		r := &SyncRoot{PollInterval: tc.in}
		r.NormalizeIntervals()
		if r.PollInterval != tc.want {
			t.Fatalf("PollInterval=%d 归一后应为 %d（%s），got %d",
				tc.in, tc.want, tc.why, r.PollInterval)
		}
	}
}

// TestNormalizeIntervalsDebounce 去抖窗口：≤0 取默认，正数原样保留。
func TestNormalizeIntervalsDebounce(t *testing.T) {
	r := &SyncRoot{}
	r.NormalizeIntervals()
	if r.DebounceMs != DefaultDebounceMs {
		t.Fatalf("DebounceMs=0 应回落 %d，got %d", DefaultDebounceMs, r.DebounceMs)
	}
	r2 := &SyncRoot{DebounceMs: 150}
	r2.NormalizeIntervals()
	if r2.DebounceMs != 150 {
		t.Fatalf("DebounceMs=150 应保留，got %d", r2.DebounceMs)
	}
}

// TestPollIntervalBoundsAlignedWithAPI 锁死"模型下限 = API 下限 = 10"：
// 否则又会出现"接口接受、落库改写"的隐性契约违背（P0 十七轮根因）。
func TestPollIntervalBoundsAlignedWithAPI(t *testing.T) {
	if MinPollIntervalSec != 10 {
		t.Fatalf("模型下限应为 10（与 API 对齐），got %d", MinPollIntervalSec)
	}
	if MaxPollIntervalSec != 3600 {
		t.Fatalf("模型上限应保持 3600，got %d", MaxPollIntervalSec)
	}
	if DefaultPollIntervalSec != 300 {
		t.Fatalf("模型默认值应保持 300，got %d", DefaultPollIntervalSec)
	}
}
