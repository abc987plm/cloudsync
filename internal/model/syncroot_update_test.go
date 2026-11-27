// SPDX-License-Identifier: AGPL-3.0-or-later
// syncroot_update_test.go —— PATCH /sync-roots/{id} 请求体（SyncRootUpdate）的校验。
//
// 契约要点（openapi components.schemas.SyncRootUpdate）：
//   - 全部字段可选，nil = 本次不修改；
//   - 不含 cloudPath / localPath（改路径等于换绑，走独立端点）；
//   - direction / conflictPolicy / deletePolicy 枚举非法 → PARAM_INVALID；
//   - pollInterval：<=0 = 未设置（允许），[10,3600] 允许，**区间外的正数报错**
//     （不静默钳制：用户设 5s 得到 300s 是隐性契约违背）；
//   - debounceMs：必须落在 [200,5000]，<=0 也报错（无"回落"语义出口，避免歧义）。
package model

import "testing"

// TestSyncRootUpdateIsEmpty 空判断：只有全部字段为 nil 才算"空更新"。
func TestSyncRootUpdateIsEmpty(t *testing.T) {
	if !(SyncRootUpdate{}).IsEmpty() {
		t.Fatal("零值 SyncRootUpdate 应为空更新（不得写库、不得动 updated_at）")
	}
	cases := map[string]SyncRootUpdate{
		"direction":      {Direction: ptrDir(DirUpOnly)},
		"conflictPolicy": {ConflictPolicy: ptrConflict(ConflictLocalWin)},
		"deletePolicy":   {DeletePolicy: ptrDelete(DeleteSafe)},
		"excludeRules":   {ExcludeRules: ptrStr("*.tmp")},
		"cacheLimit":     {CacheLimit: ptrI64(1 << 30)},
		"autoStart":      {AutoStart: ptrBool(true)},
		"pollInterval":   {PollInterval: ptrInt(30)},
		"debounceMs":     {DebounceMs: ptrInt(500)},
	}
	for name, u := range cases {
		if u.IsEmpty() {
			t.Fatalf("只设置 %s 时应判定为非空更新", name)
		}
	}
	// 哪怕指到零值也必须算"提供了字段"（指针非 nil 即修改意图）。
	if (SyncRootUpdate{PollInterval: ptrInt(0)}).IsEmpty() {
		t.Fatal("PollInterval 指向 0 属于显式提供（清空覆盖），不是空更新")
	}
	if (SyncRootUpdate{AutoStart: ptrBool(false)}).IsEmpty() {
		t.Fatal("AutoStart 指向 false 属于显式提供，不是空更新")
	}
}

// TestSyncRootUpdateValidateOK 合法取值（含 nil 与"未设置"语义）不得报错。
func TestSyncRootUpdateValidateOK(t *testing.T) {
	cases := map[string]SyncRootUpdate{
		"全 nil":             {},
		"合法枚举全给":            {Direction: ptrDir(DirBidir), ConflictPolicy: ptrConflict(ConflictManual), DeletePolicy: ptrDelete(DeleteNever)},
		"pollInterval=0":    {PollInterval: ptrInt(0)},
		"pollInterval=-3":   {PollInterval: ptrInt(-3)},
		"pollInterval=10":   {PollInterval: ptrInt(MinPollIntervalSec)},
		"pollInterval=3600": {PollInterval: ptrInt(MaxPollIntervalSec)},
		"debounceMs=200":    {DebounceMs: ptrInt(MinDebounceMs)},
		"debounceMs=5000":   {DebounceMs: ptrInt(MaxDebounceMs)},
		"debounceMs=800":    {DebounceMs: ptrInt(DefaultDebounceMs)},
		"cacheLimit=-1":     {CacheLimit: ptrI64(-1)},
		"excludeRules 空串":   {ExcludeRules: ptrStr("")},
	}
	for name, u := range cases {
		if err := u.Validate(); err != nil {
			t.Fatalf("%s：合法更新不应报错，got %v", name, err)
		}
	}
}

// TestSyncRootUpdateValidateDirection 非法枚举 → PARAM_INVALID。
func TestSyncRootUpdateValidateDirection(t *testing.T) {
	cases := map[string]SyncRootUpdate{
		"direction 空串":      {Direction: ptrDir(Direction(""))},
		"direction 未知":      {Direction: ptrDir(Direction("both_ways"))},
		"conflictPolicy 未知": {ConflictPolicy: ptrConflict(ConflictPolicy("keep_newest"))},
		"deletePolicy 未知":   {DeletePolicy: ptrDelete(DeletePolicy("trash"))},
	}
	for name, u := range cases {
		err := u.Validate()
		if err == nil {
			t.Fatalf("%s：应报错", name)
		}
		if code := CodeOf(err); code != CodeParamInvalid {
			t.Fatalf("%s：错误码应为 %s，got %s", name, CodeParamInvalid, code)
		}
	}
}

// TestSyncRootUpdateValidateRanges 数值越界 → PARAM_OUT_OF_RANGE，且绝不钳制。
func TestSyncRootUpdateValidateRanges(t *testing.T) {
	cases := []struct {
		name string
		u    SyncRootUpdate
		why  string
	}{
		{"pollInterval=5", SyncRootUpdate{PollInterval: ptrInt(5)},
			"5<10 且为正数：报错而不是悄悄改成 300"},
		{"pollInterval=9", SyncRootUpdate{PollInterval: ptrInt(9)},
			"紧邻下限之下同属越界"},
		{"pollInterval=3601", SyncRootUpdate{PollInterval: ptrInt(3601)},
			"超上限报错，不静默钳到 3600"},
		{"pollInterval=4000", SyncRootUpdate{PollInterval: ptrInt(4000)},
			"远超上限报错"},
		{"debounceMs=100", SyncRootUpdate{DebounceMs: ptrInt(100)},
			"低于 200ms 下限"},
		{"debounceMs=5001", SyncRootUpdate{DebounceMs: ptrInt(5001)},
			"超 5000ms 上限"},
		{"debounceMs=0", SyncRootUpdate{DebounceMs: ptrInt(0)},
			"0 不接受：无法区分'改成 0'与'不修改'，也不许回落 800"},
		{"debounceMs=-1", SyncRootUpdate{DebounceMs: ptrInt(-1)},
			"负数同属非法"},
	}
	for _, tc := range cases {
		err := tc.u.Validate()
		if err == nil {
			t.Fatalf("%s：应报错（%s）", tc.name, tc.why)
		}
		if code := CodeOf(err); code != CodeParamOutOfRange {
			t.Fatalf("%s：错误码应为 %s，got %s（%s）",
				tc.name, CodeParamOutOfRange, code, tc.why)
		}
	}
}

// TestDebounceBoundsMatchSyncPackage 锁死去抖边界数值。
//
// model 不能 import internal/sync（会成环），故两边各有一份常量；
// 这里把数值钉住，改动必须是"有意识的裁决"而不是某处手滑。
func TestDebounceBoundsMatchSyncPackage(t *testing.T) {
	if MinDebounceMs != 200 {
		t.Fatalf("MinDebounceMs 应为 200（SRS FR-33），got %d", MinDebounceMs)
	}
	if MaxDebounceMs != 5000 {
		t.Fatalf("MaxDebounceMs 应为 5000（SRS FR-33），got %d", MaxDebounceMs)
	}
	if DefaultDebounceMs < MinDebounceMs || DefaultDebounceMs > MaxDebounceMs {
		t.Fatalf("DefaultDebounceMs=%d 必须落在 [%d,%d] 内",
			DefaultDebounceMs, MinDebounceMs, MaxDebounceMs)
	}
}

// ---- 测试内小工具：避免引入公共指针库 ----

func ptrDir(d Direction) *Direction { return &d }

func ptrConflict(p ConflictPolicy) *ConflictPolicy { return &p }

func ptrDelete(p DeletePolicy) *DeletePolicy { return &p }

func ptrStr(s string) *string { return &s }

func ptrI64(v int64) *int64 { return &v }

func ptrBool(b bool) *bool { return &b }

func ptrInt(v int) *int { return &v }
