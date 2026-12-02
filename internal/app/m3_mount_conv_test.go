// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_mount_conv_test.go —— mounts 的 wire↔存储转换点（M3 第三批）。
//
// 两条契约细节容易被"顺手改回去"：
//  1. `autoMount` 契约 default=true，而 Go bool 零值是 false —— 省略字段必须变成 true；
//  2. `fallbackLetters` 契约是 array，DB 列是逗号分隔串 —— 转换只允许在
//     fallbackLettersCSV 一处发生（Create 与 Patch 共用），否则两边格式迟早分叉。
package app

import (
	"testing"
)

// TestAutoMountOrTrue 省略 → true；显式 false → false；显式 true → true。
func TestAutoMountOrTrue(t *testing.T) {
	if !autoMountOrTrue(nil) {
		t.Fatal("autoMount 未提供时应归一为 true（契约 default: true）")
	}
	no := false
	if autoMountOrTrue(&no) {
		t.Fatal("显式 false 被改写成 true")
	}
	yes := true
	if !autoMountOrTrue(&yes) {
		t.Fatal("显式 true 被改写成 false")
	}
}

// TestFallbackLettersCSV 数组 ↔ 逗号串的唯一转换点。
func TestFallbackLettersCSV(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{}, ""},
		{[]string{"Y"}, "Y"},
		{[]string{"Y", "Z", "W"}, "Y,Z,W"},
	}
	for _, tc := range cases {
		if got := fallbackLettersCSV(tc.in); got != tc.want {
			t.Fatalf("fallbackLettersCSV(%v) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}
