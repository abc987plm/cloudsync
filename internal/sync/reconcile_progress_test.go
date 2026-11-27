package sync

// reconcile_progress_test.go：对账进度结构化上报（openapi ReconcileProgress）。
//
// 覆盖四条验收：
//  1. 相位序列按首次出现顺序覆盖 scan_cloud → scan_local → diff → done；
//  2. 同一相位内 scanned 单调不减（多 worker 并发上报不得让进度条回跳）；
//  3. ctx 取消（= 用户暂停 / 进程退出）时**不**上报 failed，判定权留给 API 层；
//  4. total 未知时是 -1（不是 0），且此时 ETA 为 nil。
//
// 复用 reconcile_test.go 的 fixture（真 sqlite + fakeCloud + 假时钟）。

import (
	"context"
	"fmt"
	stdsync "sync"
	"testing"
	"time"
)

// progressRecorder 线程安全地收集进度快照（回调可能来自多个并发 worker）。
type progressRecorder struct {
	mu     stdsync.Mutex
	events []ReconcileProgress
}

// record 实现 ReconcilerOptions.ProgressFn。
func (p *progressRecorder) record(pr ReconcileProgress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Errors 是共享切片的所有权拷贝：深拷一层，避免与对账器后续追加互扰。
	cp := pr
	if len(pr.Errors) > 0 {
		cp.Errors = append([]ReconcileError(nil), pr.Errors...)
	}
	p.events = append(p.events, cp)
}

// all 返回已收集事件的快照副本。
func (p *progressRecorder) all() []ReconcileProgress {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ReconcileProgress, len(p.events))
	copy(out, p.events)
	return out
}

// phases 返回相位名序列（按收集顺序）。
func (p *progressRecorder) phases() []string {
	evs := p.all()
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Phase)
	}
	return out
}

// firstIndex 返回相位首次出现的下标；不存在返回 -1。
func (p *progressRecorder) firstIndex(phase string) int {
	for i, e := range p.all() {
		if e.Phase == phase {
			return i
		}
	}
	return -1
}

// countPhase 返回某相位的上报次数。
func (p *progressRecorder) countPhase(phase string) int {
	n := 0
	for _, e := range p.all() {
		if e.Phase == phase {
			n++
		}
	}
	return n
}

// seedProgressTree 铺一棵"多目录 + 多文件"的树：云端 3 目录 6 文件、
// 本地 2 目录 3 文件。多目录是为了让 scan_cloud / scan_local 有多次上报
// （单目录树会让"单调"与"相位序列"断言退化成只看到一条记录）。
func seedProgressTree(t *testing.T, fc *fakeCloud, dir string) {
	t.Helper()
	const mtime = 1700000000000

	// 云端。
	fc.addFile("", "a.txt", 5, mtime)
	fc.addFile("", "c.txt", 3, mtime+20)
	fc.addDir("sub", mtime)
	fc.addFile("sub", "d.txt", 4, mtime+30)
	fc.addFile("sub", "e.txt", 7, mtime+40)
	fc.addDir("sub/deep", mtime+50)
	fc.addFile("sub/deep", "f.txt", 11, mtime+60)
	fc.addDir("other", mtime+70)
	fc.addFile("other", "g.txt", 13, mtime+80)

	// 本地：a.txt 与云端一致（synced）、x.txt 仅本地（pending_upload）、
	// sub/d.txt 内容不同（→ 冲突/差异路径都走一遍）。
	writeLocal(t, dir, "a.txt", "hello", mtime)
	writeLocal(t, dir, "x.txt", "local-only-content", mtime+100)
	writeLocal(t, dir, "sub/d.txt", "local-diff", mtime+30)
}

// TestReconcileProgressPhaseSequence 相位序列：按**首次出现顺序**依次包含
// scan_cloud → scan_local → diff → done（中间允许重复，也允许插其他相位）。
func TestReconcileProgressPhaseSequence(t *testing.T) {
	rec := &progressRecorder{}
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.ProgressFn = rec.record
	})
	seedProgressTree(t, fc, dir)

	if _, err := rc.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	got := rec.phases()
	t.Logf("phase 序列: %v", got)

	want := []string{"scan_cloud", "scan_local", "diff", "done"}
	prev := -1
	for _, phase := range want {
		idx := rec.firstIndex(phase)
		if idx < 0 {
			t.Fatalf("缺少相位 %q（实际序列: %v）", phase, got)
		}
		if idx <= prev {
			t.Fatalf("相位顺序错误：%q 首次出现于 %d，应晚于上一相位（%d）；实际序列: %v",
				phase, idx, prev, got)
		}
		prev = idx
	}
	// done 必须是最后一条（收尾语义：此后不再有进度）。
	if last := got[len(got)-1]; last != "done" {
		t.Fatalf("最后一条相位应为 done，实际 %q（序列: %v）", last, got)
	}
}

// TestReconcileProgressScannedMonotonic 同一相位内 scanned 单调不减。
func TestReconcileProgressScannedMonotonic(t *testing.T) {
	rec := &progressRecorder{}
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.ProgressFn = rec.record
	})
	seedProgressTree(t, fc, dir)
	// 本地铺量到 >progressReportEvery：否则 scan_local 只有起手那一条 0，
	// "同相位单调"就退化成对单条记录的空断言。
	const mtime = 1700000000000
	for i := 0; i < progressReportEvery+60; i++ {
		writeLocal(t, dir, fmt.Sprintf("bulk/f%03d.txt", i), "x", mtime)
	}

	if _, err := rc.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	last := map[string]int64{}
	seen := map[string]bool{}
	for _, ev := range rec.all() {
		if seen[ev.Phase] && ev.Scanned < last[ev.Phase] {
			t.Fatalf("相位 %q 的 scanned 回跳：%d → %d（序列: %v）",
				ev.Phase, last[ev.Phase], ev.Scanned, rec.phases())
		}
		seen[ev.Phase] = true
		last[ev.Phase] = ev.Scanned
	}
	// 守卫：多目录树必须让两个扫描相位都有多次上报，否则本用例形同虚设。
	if n := rec.countPhase("scan_cloud"); n < 2 {
		t.Fatalf("scan_cloud 上报次数 %d，期望 ≥2（树太小，断言无意义）", n)
	}
	if n := rec.countPhase("scan_local"); n < 2 {
		t.Fatalf("scan_local 上报次数 %d，期望 ≥2（树太小，断言无意义）", n)
	}
}

// TestReconcileProgressNoFailedOnCancel ctx 取消（暂停/进程退出）不报 failed。
//
// 对账器无权区分"用户暂停"与"进程退出"，两者都不是"对账失败"；paused/failed
// 的判定属 API 层。这条断言防止将来有人图省事把取消也当失败上报。
func TestReconcileProgressNoFailedOnCancel(t *testing.T) {
	rec := &progressRecorder{}
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.ProgressFn = rec.record
	})
	seedProgressTree(t, fc, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 首次 List 后立刻取消：模拟用户在云端扫描中途按下"暂停"。
	fc.mu.Lock()
	fc.rtt = 5 * time.Millisecond
	fc.onLst = func(string) { cancel() }
	fc.mu.Unlock()

	if _, err := rc.Run(ctx, "r1", ModeFull); err == nil {
		t.Fatal("ctx 取消后 Run 应返回错误（否则本用例没走到取消路径）")
	}
	evs := rec.all()
	if len(evs) == 0 {
		t.Fatal("取消场景下也应至少上报一条进度（scan_cloud 起手）")
	}
	for _, ev := range evs {
		if ev.Phase == "failed" {
			t.Fatalf("ctx 取消不得上报 failed（实际序列: %v）", rec.phases())
		}
	}
	t.Logf("取消场景 phase 序列: %v", rec.phases())
}

// TestReconcileProgressTotalsNeverZeroWhenUnknown 未知 total 必须是 -1（不是 0），
// 此时 ETAms 必须为 nil（无从外推），done 相位则 total == scanned。
func TestReconcileProgressTotalsNeverZeroWhenUnknown(t *testing.T) {
	rec := &progressRecorder{}
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.ProgressFn = rec.record
	})
	seedProgressTree(t, fc, dir)

	if _, err := rc.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	cloudEvents := 0
	var doneEv *ReconcileProgress
	for i, ev := range rec.all() {
		switch ev.Phase {
		case "scan_cloud":
			cloudEvents++
			if ev.Total != -1 {
				t.Fatalf("scan_cloud 阶段 total 应为 -1（未知），实际 %d", ev.Total)
			}
			if ev.ETAms != nil {
				t.Fatalf("total 未知时 ETA 应为 nil，实际 %d ms", *ev.ETAms)
			}
		case "done":
			e := rec.all()[i]
			doneEv = &e
		}
	}
	if cloudEvents == 0 {
		t.Fatal("没有 scan_cloud 事件，无法断言 total 未知口径")
	}
	if doneEv == nil {
		t.Fatal("缺少 done 事件")
	}
	if doneEv.Total != doneEv.Scanned {
		t.Fatalf("done 相位应 total == scanned，实际 total=%d scanned=%d",
			doneEv.Total, doneEv.Scanned)
	}

	// scan_local 的 total 已知（云端索引条目数下界）：必须 > 0，且不再谎报 -1。
	for _, ev := range rec.all() {
		if ev.Phase != "scan_local" {
			continue
		}
		if ev.Total <= 0 {
			t.Fatalf("scan_local 阶段 total 应 >0（云端索引条目数），实际 %d", ev.Total)
		}
	}
}
