// SPDX-License-Identifier: AGPL-3.0-or-later
// mtime_unit_test.go：**时间单位契约锁**——alist 适配层产出的 CloudEntry.Mtime /
// CloudEntry.CreatedAt 必须是 Unix **毫秒**，且零值时间必须归一为 0。
//
// 为什么需要这个文件（本轮病根）：alist 适配层曾用 `.Unix()`（秒）填这两个字段，
// 而契约（model/selfwrite.go、model/syncstate.go）与对账侧（sync.reconcile 的
// mtimeEqual，容差 2000ms）都按**毫秒**比较。秒值比毫秒小 1000 倍，任何真实文件的
// 差值都恒超 2000ms 容差，于是 reconcile 永远判定"云端已变更"，对账持续重复传输。
// 这类缺陷不会让任何接口报错，只表现为"同步盘一直重传"——没有量级断言就抓不到。
//
// 断言口径（刻意如此，不要改成"约等于"）：
//   - 精确等值：定点时间（time.Unix）转换后必须是精确的毫秒整数；
//   - 量级断言：`时间未知` 必须精确是 0，而不是零值时间直接 UnixMilli 得到的
//     -6795364578871 这类巨大负数（reconcile 用 `dirMtime != 0` 判断"未知"）。
package alistadapter

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
)

// msOf 是测试侧独立的"期望毫秒"计算（刻意不复用被测的 msOrZero，
// 否则被测函数算错了测试会跟着错）。
func msOf(sec int64, nsec int64) int64 { return sec*1000 + nsec/1e6 }

// ---- ① msOrZero：单位与零值口径 ----

func TestMsOrZero(t *testing.T) {
	cases := []struct {
		name string
		in   time.Time
		want int64
	}{
		{"整秒时间转毫秒", time.Unix(1700000000, 0), 1700000000000},
		{"毫秒精度保留", time.Unix(1700000000, 123*int64(time.Millisecond)), 1700000000123},
		{"亚毫秒截断（不四舍五入）", time.Unix(1700000000, 999999), 1700000000000},
		{"零值时间必须是 0（表示未知）", time.Time{}, 0},
		{"1970 纪元零点", time.Unix(0, 0), 0},
		{"纪元前真实时间不得被吞成 0", time.Unix(-1, 0), -1000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := msOrZero(c.in); got != c.want {
				t.Fatalf("msOrZero(%v) = %d，期望 %d（单位必须是 Unix 毫秒）", c.in, got, c.want)
			}
		})
	}

	// 回归护栏：零值绝不能再输出 -6795364578871 这类"零值 UnixMilli"。
	if got := msOrZero(time.Time{}); got < 0 {
		t.Fatalf("零值时间输出负数 %d，必须归一为 0（0 = 时间未知）", got)
	}
}

// ---- ② objToEntry：Mtime / CreatedAt 必须是毫秒 ----

// TestObjToEntryMtimeIsMilli 锁住 objToEntry 的时间单位。
//
// Modified = time.Unix(1700000000, 0) 时，正确产出是 1700000000000；
// 若有人改回 `.Unix()`，得到 1700000000，与期望差 1000 倍，本用例必红。
func TestObjToEntryMtimeIsMilli(t *testing.T) {
	const modSec, createSec = int64(1700000000), int64(1690000000)

	e := objToEntry(&alistmodel.Object{
		ID:       "id-1",
		Path:     "docs/a.txt",
		Name:     "a.txt",
		Size:     42,
		Modified: time.Unix(modSec, 0),
		Ctime:    time.Unix(createSec, 0),
	})

	if want := msOf(modSec, 0); e.Mtime != want {
		t.Fatalf("Mtime = %d，期望 %d（Unix 毫秒）；若得到 %d 说明又用回了秒",
			e.Mtime, want, modSec)
	}
	if want := msOf(createSec, 0); e.CreatedAt != want {
		t.Fatalf("CreatedAt = %d，期望 %d（Unix 毫秒）；若得到 %d 说明又用回了秒",
			e.CreatedAt, want, createSec)
	}
	// 量级护栏：毫秒时间戳在 2001 年后必然 > 1e12；秒值必然 < 1e11。
	if e.Mtime <= 1e12 || e.CreatedAt <= 1e12 {
		t.Fatalf("时间量级不对（Mtime=%d CreatedAt=%d），毫秒值应 > 1e12", e.Mtime, e.CreatedAt)
	}
}

// TestObjToEntryZeroTimeMapsToZero 覆盖"Ctime 缺失 → 回落 ModTime"与
// "ModTime 也是零值 → 0"两条分支。
func TestObjToEntryZeroTimeMapsToZero(t *testing.T) {
	// a) Ctime 零值：上游 CreateTime() 会回落到 ModTime()。
	e := objToEntry(&alistmodel.Object{
		Name:     "a.txt",
		Modified: time.Unix(1700000000, 0),
	})
	if want := int64(1700000000000); e.Mtime != want || e.CreatedAt != want {
		t.Fatalf("Ctime 缺失应回落 ModTime：Mtime=%d CreatedAt=%d，期望都是 %d",
			e.Mtime, e.CreatedAt, want)
	}

	// b) ModTime 与 Ctime 全零：两个字段都必须是 0（未知），绝不能是巨大负数。
	z := objToEntry(&alistmodel.Object{Name: "a.txt"})
	if z.Mtime != 0 || z.CreatedAt != 0 {
		t.Fatalf("全零值时间必须归一为 0：Mtime=%d CreatedAt=%d", z.Mtime, z.CreatedAt)
	}

	// c) nil 对象：整体零值条目，时间同样为 0。
	n := objToEntry(nil)
	if n.Mtime != 0 || n.CreatedAt != 0 {
		t.Fatalf("nil 对象的 Mtime=%d CreatedAt=%d，期望都是 0", n.Mtime, n.CreatedAt)
	}
}

// ---- ③ Adapter 内部合成条目（Mkdir / Upload 的非 Result 分支）----

// legacyWriteDriver 用**方法遮蔽**造出"只实现老式 Mkdir / Put（不返回 Obj）"的驱动。
//
// 为什么要它：adapter.Mkdir 与 adapter.Upload 各有两条分支，返回 Obj 的驱动走
// objToEntry（已被上面覆盖），不返回 Obj 的驱动则由 adapter 自己用 a.now() 合成条目
// ——那两处的单位同样必须断言，否则同类回归会从后门溜回来。
type legacyWriteDriver struct {
	*fakeAlistDriver
}

// MakeDir 遮蔽内嵌的同名方法：签名是 error-only，故类型断言命中 alistdriver.Mkdir。
func (d *legacyWriteDriver) MakeDir(ctx context.Context, parent alistmodel.Obj, name string) error {
	d.events = append(d.events, "MakeDir:"+parent.GetPath()+"/"+name)
	return d.errOn["MakeDir"]
}

// Put 同理：error-only，命中 alistdriver.Put（而非 PutResult）。
func (d *legacyWriteDriver) Put(_ context.Context, dstDir alistmodel.Obj,
	file alistmodel.FileStreamer, up alistdriver.UpdateProgress) error {
	d.events = append(d.events, "Put:"+dstDir.GetPath()+"/"+file.GetName())
	if up != nil {
		up(1.0)
	}
	return d.errOn["Put"]
}

// fixedNow 是注入给 adapter 的确定性时钟（带 500ms 亚秒部分，顺带验证毫秒精度不丢）。
var fixedNow = time.Unix(1700000000, 500*int64(time.Millisecond))

func TestAdapterMkdirPlainBranchMtimeIsMilli(t *testing.T) {
	d := &legacyWriteDriver{fakeAlistDriver: newFakeDriver()}
	a := newAdapterWith(t, d)
	a.now = func() time.Time { return fixedNow }

	e, err := a.Mkdir(context.Background(), cpath("docs"), "newdir")
	if err != nil {
		t.Fatalf("Mkdir 失败: %v", err)
	}
	want := msOf(1700000000, 500*int64(time.Millisecond))
	if e.Mtime != want || e.CreatedAt != want {
		t.Fatalf("Mkdir 合成条目时间单位错误：Mtime=%d CreatedAt=%d，期望 %d（Unix 毫秒）",
			e.Mtime, e.CreatedAt, want)
	}
}

func TestAdapterUploadPlainBranchMtimeIsMilli(t *testing.T) {
	d := &legacyWriteDriver{fakeAlistDriver: newFakeDriver()}
	a := newAdapterWith(t, d)
	a.now = func() time.Time { return fixedNow }

	payload := []byte("hello cloudsync")
	sess := driver.UploadSession{
		Path: cpath("docs/a.txt"),
		Size: int64(len(payload)),
		Plan: model.Plan{Mode: model.PlanSingleShot},
	}
	e, err := a.Upload(context.Background(), sess, &fakeReaderAt{data: payload})
	if err != nil {
		t.Fatalf("Upload 失败: %v", err)
	}
	want := msOf(1700000000, 500*int64(time.Millisecond))
	if e.Mtime != want || e.CreatedAt != want {
		t.Fatalf("Upload 合成条目时间单位错误：Mtime=%d CreatedAt=%d，期望 %d（Unix 毫秒）",
			e.Mtime, e.CreatedAt, want)
	}
	if e.Size != int64(len(payload)) || !e.SizeKnown {
		t.Fatalf("Upload 结果大小错误: %+v", e)
	}
}

// ---- ④ 与对账侧的口径对齐：毫秒差值必须落在 2000ms 容差内 ----

// TestEntryMtimeMatchesLocalMilliWithinTolerance 复刻 reconcile 的比较方式：
// 云端产出的毫秒值与本地（同文件）毫秒值应完全相等、差值 0，远小于 2000ms 容差。
// 修复前（秒）此处差值为 -1698300000000 量级，必然超容差。
func TestEntryMtimeMatchesLocalMilliWithinTolerance(t *testing.T) {
	const tolMs = int64(2000)
	localMod := time.Unix(1700000000, 0)

	e := objToEntry(&alistmodel.Object{Name: "a.txt", Modified: localMod})

	diff := e.Mtime - localMod.UnixMilli()
	if diff < 0 {
		diff = -diff
	}
	if diff > tolMs {
		t.Fatalf("云端 Mtime 与本地毫秒值差 %dms，超出容差 %dms —— 对账将永远判定已变更（重复传输）",
			diff, tolMs)
	}
}
