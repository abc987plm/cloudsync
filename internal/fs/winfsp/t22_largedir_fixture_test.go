//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// t22_largedir_fixture_test.go —— T-22 ②「10 万条目目录 dir P95 < 800ms」的自动化验收。
//
// 背景（为什么这条此前一直挂着）：
//
//	provider.Readdir 是「每页 1000 条 + cursor 循环」，10 万条目必然触发 100 次
//	driver.List（model.PageMaxLimit = 1000）。而 internal/driver/mock 的 List 每页
//	都全表重扫：遍历整个 entries map（O(N)）→ 收集子项 → sort.Slice 整个 children
//	（O(N log N)）→ 才截前 limit 条。于是 100 页 × O(N log N) ≈ O(N² log N)，
//	用 mock 测 10 万条目，测到的是**夹具开销**，不是产品性能。这种测法只会得出
//	"产品很慢"的假结论，所以该验收点长期停在 🔧。
//
// 本文件的做法：造一个**真正 O(1) 分页**的人工夹具 bulkDirDriver。
//
//	用「嵌入 *mock.Driver + 只覆盖 List」的方式避免实现 driver.Driver 的 26 个方法；
//	10 万条名字由夹具自己一次性生成（定宽 f%06d.dat，生成序即字典序，构造后不排序），
//	**绝不**塞进 mock.Options.InitialFiles——那会让 mock 的 map 撑到 10 万条、构造就
//	要几秒，夹具开销重新混进被测路径。
//	List 被覆盖成「索引游标 + 切片」，每页成本只与 limit 有关，与目录规模无关。
//
// 覆盖的验收点（SDD §15 T-22 ②）：
//
//	A1 正确性：10 万条一个不少、名字唯一且严格升序、Size/Mtime 正确透传；
//	A2 主判据：产品侧 Readdir 全量枚举 P95 < 800ms（预热 3 次后取样）；
//	A3 线性性：t_100k / t_10k < 20——证明夹具是 O(N) 总成本而非 O(N²)；
//	A4 每页平坦：第 99 页不比第 0 页慢 3 倍——直接证明分页是 O(1) 的；
//	A5 真实挂载：挂上盘符后对 dir 做 os.ReadDir，条目数正确 + 记录端到端耗时
//	   （含 WinFsp 自身开销，只做 < 30s 的防挂死兜底断言，不当成 800ms 判据）。
//
// 不覆盖（不充数）：
//   - 真实云盘的分页实现是否也 O(1)：那是各驱动的责任，本文件只把「产品侧
//     Readdir 的拼页开销」与「驱动侧每页开销」解耦后单独度量；
//   - WinFsp 自身的目录缓冲命中率/Explorer 首屏渲染（目视项，无法自动化）。
package winfsp

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
)

const (
	// t22LargeDirN 是验收要求的目录规模（10 万条目）。
	t22LargeDirN = 100000
	// t22SmallDirN 是 A3 线性性对照规模（1 万条目）。
	t22SmallDirN = 10000
	// bulkEntrySize 是夹具里每个文件的固定大小（用于验证 Size 透传）。
	bulkEntrySize = int64(4096)
	// bulkEntryMtime 是夹具里每个文件的固定 mtime（Unix 毫秒，必须 > 0）。
	bulkEntryMtime = int64(1700000000000)
	// bulkNameLimit 是定宽名字格式能无歧义排序的规模上限（f%06d）。
	bulkNameLimit = 1000000
)

// bulkDirDriver 是「大目录」人工夹具：除 bulkPath 之外的路径一律交回 mock。
//
// 为什么嵌入而不是重新实现：driver.Driver 有 26 个方法，本用例只关心 List；
// 嵌入 *mock.Driver 让其余方法原样继承，覆盖面最小、最容易审。
type bulkDirDriver struct {
	*mock.Driver
	// bulkPath 是被夹具接管的大目录（RelPath 形如 "big"）。
	bulkPath model.CloudPath
	// names 是已按字典序排好的全量条目名（构造时一次性生成）。
	names []string
	// size 是每个条目的字节数。
	size int64
	// mtimeMs 是每个条目的 mtime（Unix 毫秒）。
	mtimeMs int64
	// listCalls 记录 List 被调用的次数（断言"100 页 = 100 次调用"）。
	listCalls atomic.Int64
}

// 编译期断言：夹具仍满足 driver.Driver（嵌入 + 单方法覆盖没有破坏契约）。
var _ driver.Driver = (*bulkDirDriver)(nil)

// newBulkDirDriver 构造 n 条目的夹具。
//
// 名字用定宽格式 f%06d.dat：定宽保证「生成顺序 == 字典序」，构造后无需排序，
// 从而把排序成本彻底移出被测路径。
func newBulkDirDriver(t *testing.T, n int) *bulkDirDriver {
	t.Helper()
	if n < 0 || n > bulkNameLimit {
		t.Fatalf("条目数 %d 超出夹具支持范围 [0, %d]", n, bulkNameLimit)
	}
	names := make([]string, n)
	for i := 0; i < n; i++ {
		names[i] = fmt.Sprintf("f%06d.dat", i)
	}
	return &bulkDirDriver{
		// mock 只 seed 一个空目录 big：让挂载时根目录的 Getattr/List 正常工作，
		// 同时保证 mock 的 entries map 里没有 10 万条（拒绝把夹具开销算进产品性能）。
		Driver:   mock.New(mock.Options{InitialFiles: []mock.SeedFile{{Path: "big/"}}}),
		bulkPath: model.CloudPath{RelPath: "big"},
		names:    names,
		size:     bulkEntrySize,
		mtimeMs:  bulkEntryMtime,
	}
}

// List 是唯一的覆盖点：索引游标 + 切片，每页成本只与 limit 有关（O(limit)）。
func (d *bulkDirDriver) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	d.listCalls.Add(1)
	if dir.RelPath != d.bulkPath.RelPath {
		return d.Driver.List(ctx, dir, page) // 其它路径交回 mock
	}
	start := 0
	if page.Cursor != "" {
		// Cursor 的内容对上层不透明（model.Page 注释），驱动可自定义编码；
		// 这里用「下一页的起始下标」——正是 O(1) 分页的关键。
		n, err := strconv.Atoi(page.Cursor)
		if err != nil || n < 0 || n > len(d.names) {
			return nil, model.E(model.CodeParamInvalid, "bad cursor: %q", page.Cursor)
		}
		start = n
	}
	limit := page.NormalizeLimit()
	end := start + limit
	if end > len(d.names) {
		end = len(d.names)
	}
	out := make([]model.CloudEntry, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, model.CloudEntry{
			Name: d.names[i], IsDir: false,
			Size: d.size, SizeKnown: true,
			Mtime:   d.mtimeMs,
			CloudID: "bulk:" + d.names[i],
		})
	}
	res := &model.ListResult{Entries: out, Total: int64(len(d.names))}
	if end < len(d.names) {
		res.NextCursor = strconv.Itoa(end)
		res.HasMore = true
	}
	return res, nil
}

// newBulkProvider 用结构体字面量装配 Provider。
//
// 刻意不走 NewProvider：它要求 Cache/Store 非 nil，而 Readdir 只用到 Driver
// （与 t22_mount_integration_test.go / qa_readdir_evidence_test.go 同一做法）。
// Base 留空，因此 Readdir(ctx, "/big") 经 resolve 得到 RelPath == "big"。
func newBulkProvider(t *testing.T, n int) (fsapi.FsProvider, *bulkDirDriver) {
	t.Helper()
	f := newBulkDirDriver(t, n)
	return &Provider{opt: ProviderOptions{Driver: f, ReadOnly: true}}, f
}

// percentile 返回已升序切片在分位点 p（0<p≤1）处的值。
//
// 取位方式：索引 = ceil(p·n) - 1。n=20, p=0.95 → ceil(19)-1 = 18，即第 19 个（0 基 18），
// 与 SDD §15 的 P95 口径一致。
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// median 返回样本中位数（偶数个取上半中位数，够用且无歧义）。
func median(durs []time.Duration) time.Duration {
	if len(durs) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), durs...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

// maxOf 返回样本最大值。
func maxOf(durs []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range durs {
		if d > m {
			m = d
		}
	}
	return m
}

// TestT22_LargeDirA1_Content 断言「一条不少、顺序正确、属性透传」。
//
// 这条是 A2 的守门人：没有它，把 limit 调小或提前 break 就能让 P95 变得很好看。
func TestT22_LargeDirA1_Content(t *testing.T) {
	const n = t22LargeDirN
	p, f := newBulkProvider(t, n)
	wantPages := n / model.PageMaxLimit // 100000 / 1000 = 100 页

	attrs, err := p.Readdir(context.Background(), "/big")
	if err != nil {
		t.Fatalf("Readdir(/big) 失败: %v", err)
	}
	if len(attrs) != n {
		t.Fatalf("条目数 = %d，期望 %d（少返回条目会让性能指标失真）", len(attrs), n)
	}
	if got := int(f.listCalls.Load()); got != wantPages {
		t.Errorf("List 调用 %d 次，期望 %d 次（每页 %d 条 → cursor 循环必须恰好翻满）",
			got, wantPages, model.PageMaxLimit)
	}

	// 严格升序 ⇒ 名字唯一。顺带验证每条属性都对得上夹具。
	var (
		orderBad string
		attrBad  int
		firstBad string
	)
	for i := range attrs {
		a := &attrs[i]
		want := fmt.Sprintf("f%06d.dat", i)
		if a.Name != want && orderBad == "" {
			orderBad = fmt.Sprintf("第 %d 条名字 = %q，期望 %q", i, a.Name, want)
		}
		if a.IsDir || !a.SizeKnown || a.Size != f.size || a.MtimeMs != f.mtimeMs || !a.Readonly {
			attrBad++
			if firstBad == "" {
				firstBad = fmt.Sprintf("第 %d 条（%q）属性不对: %+v", i, a.Name, *a)
			}
		}
	}
	if orderBad != "" {
		t.Fatalf("条目顺序/名字不对: %s", orderBad)
	}
	if attrBad != 0 {
		t.Fatalf("%d 条属性不对，首条: %s", attrBad, firstBad)
	}
	if attrs[0].Name != "f000000.dat" || attrs[n-1].Name != fmt.Sprintf("f%06d.dat", n-1) {
		t.Fatalf("首尾条目不对: %q .. %q", attrs[0].Name, attrs[n-1].Name)
	}
	t.Logf("A1 通过：%d 条全部返回，List 调用 %d 次（%d 页），顺序与属性均正确",
		len(attrs), f.listCalls.Load(), wantPages)
}

// TestT22_LargeDirA2_P95 是 T-22 ② 的主判据：产品侧全量 Readdir 的 P95 < 800ms。
func TestT22_LargeDirA2_P95(t *testing.T) {
	const n = t22LargeDirN
	p, f := newBulkProvider(t, n)
	ctx := context.Background()

	// 预热 3 次（不计时）：首次调用要付 100 万级内存页的首次触碰与 GC 预热代价。
	for i := 1; i <= 3; i++ {
		if _, err := p.Readdir(ctx, "/big"); err != nil {
			t.Fatalf("预热第 %d 次失败: %v", i, err)
		}
	}

	const (
		planRuns = 20
		minRuns  = 10
		budget   = 60 * time.Second
	)
	callsBefore := f.listCalls.Load()
	durs := make([]time.Duration, 0, planRuns)
	start := time.Now()
	truncated := false
	for i := 0; i < planRuns; i++ {
		t0 := time.Now()
		attrs, err := p.Readdir(ctx, "/big")
		d := time.Since(t0)
		if err != nil {
			t.Fatalf("第 %d 次 Readdir 失败: %v", i+1, err)
		}
		if len(attrs) != n {
			t.Fatalf("第 %d 次 Readdir 返回 %d 条，期望 %d", i+1, len(attrs), n)
		}
		durs = append(durs, d)
		// 单次 10 万条目代价不低：累计超预算就提前收尾，但样本数不少于 minRuns。
		if len(durs) >= minRuns && time.Since(start) > budget {
			truncated = true
			t.Logf("累计耗时 %v 超过 %v 预算，样本数由 %d 降为 %d（已在报告中写明）",
				time.Since(start).Round(time.Millisecond), budget, planRuns, len(durs))
			break
		}
	}
	totalElapsed := time.Since(start)
	calls := f.listCalls.Load() - callsBefore

	sorted := append([]time.Duration(nil), durs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p50 := percentile(sorted, 0.50)
	p95 := percentile(sorted, 0.95)
	worst := maxOf(sorted)
	pages := int(calls) / len(durs)

	t.Logf("A2 实测：样本 %d 次（预热 3 次不计），总耗时 %v（截断=%v）",
		len(durs), totalElapsed.Round(time.Millisecond), truncated)
	t.Logf("A2 实测：P50 = %v，P95 = %v，max = %v；每次 Readdir 调 List %d 次，"+
		"本次每页均耗时 ≈ %v",
		p50.Round(time.Microsecond), p95.Round(time.Microsecond), worst.Round(time.Microsecond),
		pages, (p95 / time.Duration(pages)).Round(time.Microsecond))

	const limit = 800 * time.Millisecond
	if p95 >= limit {
		t.Fatalf("10 万条目目录 dir 的 P95 = %v，超标（判据 < %v）", p95.Round(time.Microsecond), limit)
	}
	t.Logf("A2 通过：P95 = %v < %v", p95.Round(time.Microsecond), limit)
}

// measureReaddirSizes 交替测量多种目录规模的全量 Readdir 耗时，
// 返回各规模「单次 Readdir 耗时」样本的中位数。
//
// 为什么要按批计时：本机 Windows 的单调时钟粒度实测约 0.5ms（连续两次 time.Now
// 的最小非零差 515.8µs），而 1 万条目的一次 Readdir 只有 ~2ms、单页 List 只有
// 几十 µs——直接单次计时会被量化误差吞掉（A4 第一版就被这个问题卡成 0s）。
// 每轮取 batch 次连续调用求均值，使样本时长 ≫ 时钟粒度。
//
// 为什么要交替采样：本机后台噪声能造成 5 倍级抖动（实测同一 10k 测量在两次运行里
// 分别是 2.1ms 与 11.4ms）。串行测「先 10k 后 100k」会把噪声漂移算进比值；
// 逐轮交替（奇偶轮翻转顺序）让各规模共享同一段噪声分布。
func measureReaddirSizes(t *testing.T, sizes []int, samples, batch int) []time.Duration {
	t.Helper()
	if len(sizes) == 0 {
		t.Fatalf("measureReaddirSizes 需要至少一个规模")
	}
	ctx := context.Background()
	providers := make([]fsapi.FsProvider, len(sizes))
	for i, n := range sizes {
		p, _ := newBulkProvider(t, n)
		// 预热一次，避免把首次内存触碰算进测量。
		if _, err := p.Readdir(ctx, "/big"); err != nil {
			t.Fatalf("%d 条目预热失败: %v", n, err)
		}
		providers[i] = p
	}
	durs := make([][]time.Duration, len(sizes))
	for i := range durs {
		durs[i] = make([]time.Duration, 0, samples)
	}
	for s := 0; s < samples; s++ {
		for k := 0; k < len(providers); k++ {
			i := k
			if s%2 == 1 {
				i = len(providers) - 1 - k
			}
			t0 := time.Now()
			for j := 0; j < batch; j++ {
				attrs, err := providers[i].Readdir(ctx, "/big")
				if err != nil {
					t.Fatalf("%d 条目第 %d 轮第 %d 次 Readdir 失败: %v", sizes[i], s+1, j+1, err)
				}
				if len(attrs) != sizes[i] {
					t.Fatalf("%d 条目第 %d 轮第 %d 次 Readdir 返回 %d 条", sizes[i], s+1, j+1, len(attrs))
				}
			}
			durs[i] = append(durs[i], time.Since(t0)/time.Duration(batch))
		}
	}
	out := make([]time.Duration, len(sizes))
	for i := range durs {
		out[i] = median(durs[i])
	}
	return out
}

// TestT22_LargeDirA3_Linearity 是「夹具真的是 O(1) 分页」的证明。
//
// 线性（总成本 O(N)）时 t_100k / t_10k 应 ≈ 10；若夹具退回 mock 那种每页全表
// 重扫 + 全量排序（O(N² log N)），比值会接近 100。上限取 20，留一倍余量。
func TestT22_LargeDirA3_Linearity(t *testing.T) {
	const (
		samples = 7
		batch   = 3 // 每轮 3 次连续 Readdir，压掉 ~0.5ms 的时钟量化误差
	)
	got := measureReaddirSizes(t, []int{t22SmallDirN, t22LargeDirN}, samples, batch)
	tSmall, tLarge := got[0], got[1]
	if tSmall <= 0 {
		t.Skip("1 万条目耗时小到无法测量（计时精度不足），跳过线性性断言")
	}
	ratio := float64(tLarge) / float64(tSmall)

	t.Logf("A3 实测：10k 中位数 = %v，100k 中位数 = %v，比值 = %.2f"+
		"（线性预期 ≈ 10，二次预期 ≈ 100；每轮 %d 次连续调用，共 %d 轮，交替采样）",
		tSmall.Round(time.Microsecond), tLarge.Round(time.Microsecond), ratio, batch, samples)

	const maxRatio = 20.0
	if ratio >= maxRatio {
		t.Fatalf("t_100k / t_10k = %.2f ≥ %.0f：分页每页仍在全表重扫（O(N²) 夹具）", ratio, maxRatio)
	}
	t.Logf("A3 通过：比值 %.2f < %.0f，夹具为 O(1) 分页", ratio, maxRatio)
}

// measurePages 交替测量多个 cursor 的单页 List 耗时，返回各自的「单次 List 耗时」中位数。
//
// 两处刻意的设计：
//   - 按批计时：本机 Windows 单调时钟粒度实测约 0.5ms，而单次 List 只有 ~100µs，
//     单次计时会被量化成 0（A4 第一版就卡在这里）。每轮取 batch 次连续调用求均值。
//   - 交替采样：本机 CPU 睿频/后台噪声有秒级漂移，"先测完第 0 页再测第 99 页"
//     会把漂移算成两页的差异（实测这种串行法让 page99 恒定慢 1.3~2 倍）。这里每轮
//     轮流测所有 cursor，且轮次奇偶翻转顺序，让各页共享同一段噪声分布。
func measurePages(t *testing.T, f *bulkDirDriver, cursors []string, samples, batch int) []time.Duration {
	t.Helper()
	if len(cursors) == 0 {
		t.Fatalf("measurePages 需要至少一个 cursor")
	}
	ctx := context.Background()
	pages := make([]model.Page, len(cursors))
	for i, c := range cursors {
		pages[i] = model.Page{Cursor: c, Limit: model.PageMaxLimit}
	}
	// 预热两轮（不计入样本）：让分配器的 size class 先热起来。
	for w := 0; w < 2; w++ {
		for i := range pages {
			if _, err := f.List(ctx, f.bulkPath, pages[i]); err != nil {
				t.Fatalf("cursor=%q 预热失败: %v", cursors[i], err)
			}
		}
	}
	durs := make([][]time.Duration, len(cursors))
	for i := range durs {
		durs[i] = make([]time.Duration, 0, samples)
	}
	for s := 0; s < samples; s++ {
		// 奇数轮倒序遍历，抵消"同一轮里总有一个 cursor 先跑"的系统性偏置。
		for k := 0; k < len(pages); k++ {
			i := k
			if s%2 == 1 {
				i = len(pages) - 1 - k
			}
			t0 := time.Now()
			for j := 0; j < batch; j++ {
				res, err := f.List(ctx, f.bulkPath, pages[i])
				if err != nil {
					t.Fatalf("cursor=%q 第 %d 轮第 %d 次 List 失败: %v", cursors[i], s+1, j+1, err)
				}
				if len(res.Entries) == 0 {
					t.Fatalf("cursor=%q 第 %d 轮第 %d 次 List 返回空页", cursors[i], s+1, j+1)
				}
			}
			durs[i] = append(durs[i], time.Since(t0)/time.Duration(batch))
		}
	}
	out := make([]time.Duration, len(cursors))
	for i := range durs {
		out[i] = median(durs[i])
	}
	return out
}

// TestT22_LargeDirA4_PerPageFlat 直接对着夹具 List 断言「翻到最后一页不比第一页慢」。
//
// 这是对 A3 的补强：A3 量的是总和，A4 量的是单页——如果游标实现退化成
// "每次都从头扫到 cursor"，总和可能仍在阈值内，但最后一页会明显变慢。
func TestT22_LargeDirA4_PerPageFlat(t *testing.T) {
	const runs = 200
	_, f := newBulkProvider(t, t22LargeDirN)
	ctx := context.Background()

	// 先验证两页内容本身正确（防止夹具"为了快而少给"）。
	first, err := f.List(ctx, f.bulkPath, model.Page{Limit: model.PageMaxLimit})
	if err != nil {
		t.Fatalf("第 0 页 List 失败: %v", err)
	}
	if len(first.Entries) != model.PageMaxLimit || !first.HasMore || first.NextCursor != "1000" {
		t.Fatalf("第 0 页不对: 条目 %d，HasMore=%v，NextCursor=%q",
			len(first.Entries), first.HasMore, first.NextCursor)
	}
	lastCursor := strconv.Itoa((t22LargeDirN/model.PageMaxLimit - 1) * model.PageMaxLimit) // "99000"
	last, err := f.List(ctx, f.bulkPath, model.Page{Cursor: lastCursor, Limit: model.PageMaxLimit})
	if err != nil {
		t.Fatalf("最后一页 List 失败: %v", err)
	}
	wantLast := fmt.Sprintf("f%06d.dat", t22LargeDirN-model.PageMaxLimit)
	if len(last.Entries) != model.PageMaxLimit || last.HasMore ||
		last.Entries[0].Name != wantLast || last.Total != int64(t22LargeDirN) {
		t.Fatalf("最后一页不对: 条目 %d，HasMore=%v，首条 %q（期望 %q），Total=%d",
			len(last.Entries), last.HasMore, last.Entries[0].Name, wantLast, last.Total)
	}

	const (
		samples = 200 // 采样轮数（每轮各测一次两页，每页合计 1 万次 List）
		batch   = 50  // 每轮 50 次连续调用：单轮 ~5ms，远高于 ~0.5ms 的时钟粒度
	)
	got := measurePages(t, f, []string{"", lastCursor}, samples, batch)
	t0, t99 := got[0], got[1]
	if t0 <= 0 {
		t.Skip("首页耗时小到无法测量（计时精度不足），跳过平坦性断言")
	}
	ratio := float64(t99) / float64(t0)
	t.Logf("A4 实测：第 0 页单次中位数 = %v，第 99 页（cursor=%s）单次中位数 = %v，比值 = %.2f"+
		"（每页 %d 轮 × %d 次 = %d 次调用，交替采样）",
		t0.Round(time.Nanosecond), lastCursor, t99.Round(time.Nanosecond), ratio,
		samples, batch, samples*batch)

	const maxRatio = 3.0
	if ratio >= maxRatio {
		t.Fatalf("t_p99 / t_p0 = %.2f ≥ %.0f：翻到最后一页明显变慢，游标不是 O(1)", ratio, maxRatio)
	}
	t.Logf("A4 通过：比值 %.2f < %.0f，每页成本平坦", ratio, maxRatio)
}

// TestT22_LargeDirA5_MountedReaddir 真实挂载后的端到端 dir 列举。
//
// 这条含 WinFsp 自身的目录缓冲与协议往返开销，**不归产品侧控制**，
// 因此只断内容正确 + < 30s 防挂死兜底；800ms 判据在 A2（产品侧 P95）。
func TestT22_LargeDirA5_MountedReaddir(t *testing.T) {
	if !IsAvailable() {
		t.Skip("当前平台不含挂载能力")
	}
	letter := freeDriveLetter(t)
	p, f := newBulkProvider(t, t22LargeDirN)

	host, err := NewHost(HostOptions{
		DriveLetter: letter, VolumeLabel: "cloudsync-t22-big",
		ReadOnly: true, Provider: p,
	})
	if err != nil {
		t.Fatalf("NewHost 失败: %v", err)
	}

	mountErr := make(chan error, 1)
	go func() { mountErr <- host.Mount(context.Background()) }()

	live := false
	defer func() {
		if !live {
			return
		}
		// 断言中途失败也要卸卷，否则测试机上会留一个悬挂盘符。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if uErr := host.Unmount(ctx); uErr != nil {
			t.Logf("清理卸载失败（盘符 %s 可能残留，需手工 fsptool unmount）: %v", letter, uErr)
		}
		<-mountErr
	}()

	root := letter + ":\\"
	// WinFsp 挂载是异步的：轮询而不是盲等。
	deadline := time.Now().Add(25 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("25s 内 %s 未就绪（盘符可能已被占用/是网络盘，或 WinFsp 服务异常）", root)
		}
		select {
		case mErr := <-mountErr:
			t.Fatalf("挂载循环在就绪前退出（盘符 %s 可能已被占用/是网络盘，或 WinFsp 服务异常）: %v", letter, mErr)
		default:
		}
		if _, rErr := os.ReadDir(root); rErr == nil {
			live = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	bigDir := root + "big"
	callsBefore := f.listCalls.Load() // 就绪探测已经让根目录 List 过一次，这里只算 dir 本身
	t0 := time.Now()
	ents, err := os.ReadDir(bigDir)
	e2e := time.Since(t0)
	if err != nil {
		t.Fatalf("os.ReadDir(%s) 失败: %v", bigDir, err)
	}
	listCalls := f.listCalls.Load() - callsBefore

	if len(ents) != t22LargeDirN {
		t.Fatalf("挂载目录条目数 = %d，期望 %d", len(ents), t22LargeDirN)
	}
	// 抽查两端，确认不是"数量对、内容错"。
	if ents[0].Name() != "f000000.dat" || ents[len(ents)-1].Name() != fmt.Sprintf("f%06d.dat", t22LargeDirN-1) {
		t.Fatalf("挂载目录首尾条目不对: %q .. %q", ents[0].Name(), ents[len(ents)-1].Name())
	}
	if ents[0].IsDir() {
		t.Error("挂载目录里的条目被报成目录")
	}

	t.Logf("A5 实测：挂载盘 %s 列举 dir 端到端耗时 = %v（%d 条，期间驱动 List 共 %d 次 = %d 页）；"+
		"产品侧 P95 见 A2，本条为含 WinFsp 开销的端到端参考值",
		letter, e2e.Round(time.Millisecond), len(ents), listCalls, t22LargeDirN/model.PageMaxLimit)

	// 只做防挂死兜底：WinFsp 的目录缓冲不归产品控制，硬断 800ms 会变 flaky。
	if e2e > 30*time.Second {
		t.Fatalf("端到端 dir 列举 %v 超过 30s 兜底线（疑似挂死或逐条回源）", e2e.Round(time.Millisecond))
	}

	// 清理：卸载 → 盘符消失 → FUSE 循环退出。
	uctx, ucancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ucancel()
	if uErr := host.Unmount(uctx); uErr != nil {
		t.Fatalf("卸载失败: %v", uErr)
	}
	live = false
	select {
	case mErr := <-mountErr:
		if mErr != nil {
			t.Fatalf("挂载循环异常退出: %v", mErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("卸载后 FUSE 循环未退出（悬挂卷）")
	}
	if _, sErr := os.Stat(root); sErr == nil {
		t.Fatalf("卸载后盘符 %s 仍可访问", letter)
	}
}
