// SPDX-License-Identifier: AGPL-3.0-or-later
// mtime_ms_qa_test.go：QA **独立取证**的"驱动吐出毫秒"用例（V1 / V2）。
//
// 与 engineer 的 mtime_unit_test.go 的分工（不是重复，是交叉验证）：
//   - 他的用例主要打私有函数 msOrZero / objToEntry；
//   - 本文件只走 **Adapter 的公开方法**（List / Stat），即真实上层调用路径。
//     为什么必须这样：缺陷"驱动吐秒"在函数内部是自洽的（秒进秒出、类型都对），
//     只有从公开出口测量**数值量级**才抓得到；而且上层（reconcile）拿到的就是
//     这条路返回的值，测这条路才算测到契约边界。
//   - 期望值一律用标准库 `time.Time.UnixMilli()` 独立计算，**不复用**被测的
//     msOrZero —— 否则被测函数算错时测试会跟着错（自证陷阱）。
//
// V2 为什么要在这里一起验：`alist` 的 Obj.ModTime() / CreateTime() 都可能返回
// time.Time{}（见 third_party/alist/core/model/object.go:60；CreateTime 在 Ctime
// 为零值时回落 ModTime）。若零值直接 UnixMilli 会得到 -6795364578871 这样的巨大
// 负数，而本项目以 **0 = 时间未知**（reconcile.go:1511 的 `it.dirMtime != 0` 守卫），
// 因此零值必须归一为 0，且不得为负。
package alistadapter

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
)

// msMagnitudeFloor 是"毫秒时间戳"的量级下限（2001-09-09 之后的所有毫秒值都 > 1e12）。
//
// 为什么用 1e12 而不是"看起来像毫秒"：秒值在 2026 年是 1.7e9 量级，与 1e12 差三个
// 数量级，这个断言能一眼分开"秒"和"毫秒"，且不依赖任何具体日期。
const msMagnitudeFloor = int64(1e12)

// qaRefTime 是被测条目的修改时间：刻意带亚秒部分（123ms），
// 用来验证"毫秒保留"而不是"整秒截断后凑巧对上"。
var qaRefTime = time.Date(2024, 3, 4, 5, 6, 7, 123*int(time.Millisecond), time.UTC)

// qaRefCreate 是创建时间（同样带亚秒，且与修改时间不同）。
var qaRefCreate = time.Date(2024, 2, 1, 0, 0, 0, 456*int(time.Millisecond), time.UTC)

// qaSeedObj 构造一条"时间已知"的 alist 条目。
func qaSeedObj(name string) *alistmodel.Object {
	return &alistmodel.Object{
		ID:       "id-" + name,
		Path:     name,
		Name:     name,
		Size:     7,
		Modified: qaRefTime,
		Ctime:    qaRefCreate,
	}
}

// TestQAListMtimeIsUnixMilli 走 Adapter.List（真实上层路径）验证时间单位为 Unix 毫秒。
//
// 红了的含义：驱动把秒吐给了上层。后果不是报错，而是 reconcile 用 2000ms 容差
// 比较"云端毫秒 vs 本地毫秒"时差值恒超容差 → 永远判"云端已变更" → 反复重传。
func TestQAListMtimeIsUnixMilli(t *testing.T) {
	d := newFakeDriver()
	d.files[""] = []alistmodel.Obj{qaSeedObj("a.txt")}
	a := newAdapterWith(t, d)

	res, err := a.List(context.Background(), cpath(""), model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("条目数 = %d，期望 1", len(res.Entries))
	}
	e := res.Entries[0]

	// 期望值用标准库独立计算（不复用 msOrZero）。
	wantMtime := qaRefTime.UnixMilli()
	wantCreate := qaRefCreate.UnixMilli()
	if e.Mtime != wantMtime {
		t.Fatalf("List 条目 Mtime = %d，期望 %d（Unix 毫秒）；若得到 %d 说明驱动又吐了秒",
			e.Mtime, wantMtime, qaRefTime.Unix())
	}
	if e.CreatedAt != wantCreate {
		t.Fatalf("List 条目 CreatedAt = %d，期望 %d（Unix 毫秒）", e.CreatedAt, wantCreate)
	}
	// 亚秒部分必须保留（123ms 不能被抹成 0）。
	if e.Mtime%1000 != 123 {
		t.Fatalf("Mtime = %d 的毫秒部分应为 123（亚秒精度丢失）", e.Mtime)
	}
	// 量级断言：毫秒值必须 > 1e12，秒值必然远小于它。
	if e.Mtime < msMagnitudeFloor || e.CreatedAt < msMagnitudeFloor {
		t.Fatalf("时间量级不对（Mtime=%d CreatedAt=%d），毫秒值应 > %d",
			e.Mtime, e.CreatedAt, msMagnitudeFloor)
	}
	t.Logf("List 实测 Mtime=%d CreatedAt=%d（本地同一时刻 UnixMilli=%d，差值 %dms）",
		e.Mtime, e.CreatedAt, wantMtime, e.Mtime-wantMtime)
}

// TestQAStatMtimeIsUnixMilli 走 Adapter.Stat（Getter 分支）验证同一单位。
//
// 为什么 Stat 也要测：markSyncedWithBase（service/events.go）写基线时用的是
// **Stat** 的返回值，不是 List 的。若只有 List 修好、Stat 漏改，故障依旧。
func TestQAStatMtimeIsUnixMilli(t *testing.T) {
	d := newFakeDriver()
	d.seed("a.txt", qaSeedObj("a.txt"))
	a := newAdapterWith(t, d)

	e, err := a.Stat(context.Background(), cpath("a.txt"))
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if want := qaRefTime.UnixMilli(); e.Mtime != want {
		t.Fatalf("Stat 条目 Mtime = %d，期望 %d（Unix 毫秒）", e.Mtime, want)
	}
	if want := qaRefCreate.UnixMilli(); e.CreatedAt != want {
		t.Fatalf("Stat 条目 CreatedAt = %d，期望 %d（Unix 毫秒）", e.CreatedAt, want)
	}
}

// TestQAZeroTimeMapsToZeroNotNegative 覆盖 V2：上游没下发时间时必须是 0（未知），
// 不能是零值时间的 UnixMilli（-6795364578871）。
//
// 为什么要单独锁"负数"：reconcile 的目录跳过守卫写的是 `it.dirMtime != 0`，
// 意思是"0 才算未知"。一个巨大负数不等于 0 → 守卫认为"这是已知时间"，
// 于是拿它和本地真实 mtime 比较，差值必然超容差 → 每轮都判已变更。
func TestQAZeroTimeMapsToZeroNotNegative(t *testing.T) {
	d := newFakeDriver()
	// Modified / Ctime 全零（alist 上游没下发时间）。
	d.files[""] = []alistmodel.Obj{&alistmodel.Object{
		ID: "id-zero", Path: "zero.txt", Name: "zero.txt", Size: 3,
	}}
	a := newAdapterWith(t, d)

	res, err := a.List(context.Background(), cpath(""), model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("条目数 = %d，期望 1", len(res.Entries))
	}
	e := res.Entries[0]
	if e.Mtime != 0 {
		t.Fatalf("零值时间的 Mtime = %d，必须归一为 0（0 = 时间未知）", e.Mtime)
	}
	if e.CreatedAt != 0 {
		t.Fatalf("零值时间的 CreatedAt = %d，必须归一为 0", e.CreatedAt)
	}
	if e.Mtime < 0 || e.CreatedAt < 0 {
		t.Fatalf("零值时间不得映射成负数：Mtime=%d CreatedAt=%d", e.Mtime, e.CreatedAt)
	}

	// 对照：只有 Ctime 缺失时，CreateTime() 回落到 ModTime()，两者应相等且为毫秒。
	d2 := newFakeDriver()
	d2.files[""] = []alistmodel.Obj{&alistmodel.Object{
		ID: "id-ctime-missing", Path: "c.txt", Name: "c.txt", Size: 1,
		Modified: qaRefTime, // Ctime 保持零值
	}}
	a2 := newAdapterWith(t, d2)
	res2, err := a2.List(context.Background(), cpath(""), model.Page{})
	if err != nil {
		t.Fatalf("List（Ctime 缺失）失败: %v", err)
	}
	e2 := res2.Entries[0]
	if e2.CreatedAt != qaRefTime.UnixMilli() || e2.Mtime != qaRefTime.UnixMilli() {
		t.Fatalf("Ctime 缺失应回落 ModTime：Mtime=%d CreatedAt=%d，期望都是 %d",
			e2.Mtime, e2.CreatedAt, qaRefTime.UnixMilli())
	}
}
