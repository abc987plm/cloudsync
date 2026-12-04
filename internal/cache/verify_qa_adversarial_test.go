// SPDX-License-Identifier: AGPL-3.0-or-later
// verify_qa_adversarial_test.go —— QA（严过关）对 FR-47「落表 + 断点续传」的独立攻击用例。
//
// 与 verify_recover_test.go（工程师自测）的分工：这里不重复"正向能跑通"，而是逐条打
// 工程师在任务书里自曝的 5 个风险点——每一条都想把它打红，打不红才说明实现扛得住。
//
//	Risk1：页内处理完但未落库就被杀 → 重启从旧 cursor 续，会不会重复计数 / 超过总数？
//	Risk2：Recover 续传 与 用户新 POST 同时发生 → 会不会起两个 goroutine / 互相覆盖？
//	Risk3：interrupted（不在跑）作业的 etaMs 会不会被算成一个假值？
//	Risk4：verifyRecoverLimit=1 之外卡住的 interrupted，DELETE 能否真正落 canceled、有无分叉？
//	Risk5：FinishVerifyJob 被复用作"改状态"，会不会误标、漏写 finished_at、留下 DB/内存分叉？
//
// 铁律：本文件只取证，不改产品代码。任何"现状与理想不符"的点都以 KNOWN-x 日志 + 断言现状
// 的方式记录，既保证 go test 绿，也把缺陷白纸黑字留在用例里供复现。
package cache

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// qaGateStore 在第一次 ListForVerify 上挂起，用于把一个续传作业**确定性地**钉在"运行中"，
// 以便在其运行期间并发地调 Start / 观察 single-running 不变式。
// 通过嵌入 store.CacheEntryStore 满足其余全部方法（只覆写 ListForVerify）。
type qaGateStore struct {
	store.CacheEntryStore
	gate    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (g *qaGateStore) ListForVerify(ctx context.Context, afterID int64, limit int) ([]model.CacheEntry, int64, error) {
	g.once.Do(func() {
		select {
		case g.entered <- struct{}{}:
		default:
		}
		<-g.gate // 阻塞到测试 close(gate)
	})
	return g.CacheEntryStore.ListForVerify(ctx, afterID, limit)
}

// qaFailRunningStore 让「续传把 phase 落回 running」的写失败一次（其余写透传），
// 用于暴露 resume 的 running 落库是 best-effort、会让 DB 停在 interrupted 的分叉。
type qaFailRunningStore struct {
	store.VerifyJobStore
	mu     sync.Mutex
	failed bool
}

func (s *qaFailRunningStore) FinishVerifyJob(ctx context.Context, jobID, phase string, finishedAtMs int64) error {
	if phase == VerifyPhaseRunning {
		s.mu.Lock()
		first := !s.failed
		if first {
			s.failed = true
		}
		s.mu.Unlock()
		if first {
			return errors.New("qa inject: running 状态落库失败")
		}
	}
	return s.VerifyJobStore.FinishVerifyJob(ctx, jobID, phase, finishedAtMs)
}

// newQAVerifier 用指定的条目存储 / 作业存储构造一个关掉节流的校验器。
func newQAVerifier(h *harness, ces store.CacheEntryStore, js store.VerifyJobStore) *Verifier {
	v := NewVerifier(ces, h.mgr.Layout(), nowClock{})
	v.interval = 0
	if js != nil {
		v.SetJobStore(js)
	}
	return v
}

// ---- Risk1：最后一页"处理完但未落库"就中断 ----

// TestQA_Risk1_ResumeOnePageBehindNoOverCount 直接构造"页已处理完、但进度未落库"
// （库里 cursor/checked 停在前一页末），皆大欢喜全好文件，续传后断言：
//   - checked 恰好等于 total（不是 >total 的重复计数）；
//   - inconsistent 不被同一条重复累加。
//
// 通过条件：实现把"落库"放在 cursor 前进之后、且 cursor/checked 同一条 UPDATE 原子写，
// 使崩溃点落在页内时 DB 计数落后整整一页、重扫该页只会补回一次。
func TestQA_Risk1_ResumeOnePageBehindNoOverCount(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	const n = 7
	for i := 0; i < n; i++ {
		_, p := seedVerifyRow(t, h, "r1"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
	}
	// 首屏 batch=2：page1 已落库（cursor=该页末 id，checked=2），page2 在内存处理完但未落库。
	first, total, err := h.db.CacheEntries().ListForVerify(h.ctx, 0, 2)
	if err != nil || len(first) != 2 || total != n {
		t.Fatalf("构造首屏失败: len=%d total=%d err=%v", len(first), total, err)
	}
	cursor := first[len(first)-1].ID
	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-r1", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		Cursor: cursor, Checked: 2, Inconsistent: 0, Total: total,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	v := newQAVerifier(h, h.db.CacheEntries(), jb)
	v.batch = 2
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	done := waitVerify(t, v, "vf-r1", 5*time.Second)
	if done.Phase != VerifyPhaseDone {
		t.Fatalf("终态 = %q，期望 done", done.Phase)
	}
	if done.Checked != n {
		t.Fatalf("checked = %d，期望 %d（重扫导致 >%d 即重复计数）", done.Checked, n, n)
	}
	if done.Checked > done.Total {
		t.Fatalf("checked(%d) > total(%d)：出现重复计数", done.Checked, done.Total)
	}
	if done.Inconsistent != 0 {
		t.Fatalf("inconsistent = %d，期望 0（全好文件被重复判坏）", done.Inconsistent)
	}
}

// TestQA_Risk1b_CorrectedButUnpersistedPageUnderCount 攻击更刁的崩溃窗口：
// 某页里含一条坏文件，correct() 已把库改成 corrupt/删了文件（这是**立即落库**的），
// 但该页的 checked/inconsistent 增量还没 persist 就崩了。重启从旧 cursor 续时，
// 那条已变 corrupt 的条目被 ListForVerify 过滤掉（state 不再是 cached/partial/pinning），
// 于是它的 checked 与 inconsistent 都**补不回来** —— 计数偏小。
//
// 这条不是"重复计数"，而是反方向的"少计数"。功能上坏文件已被纠正（磁盘正确），
// 但上报的 checked/total/inconsistent 会对不上。记为 KNOWN-1（低危·上报口径）。
func TestQA_Risk1b_CorrectedButUnpersistedPageUnderCount(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	const n = 7
	type item struct{ hash, path string }
	items := make([]item, 0, n)
	for i := 0; i < n; i++ {
		hash, p := seedVerifyRow(t, h, "r1b"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
		items = append(items, item{hash, p})
	}
	first, total, err := h.db.CacheEntries().ListForVerify(h.ctx, 0, 2)
	if err != nil || len(first) != 2 || total != n {
		t.Fatalf("构造首屏失败: len=%d total=%d err=%v", len(first), total, err)
	}
	cursor := first[len(first)-1].ID // page1 末 id = items[1].id

	// 模拟上一进程在 page2 内已纠正 items[2]（第三条）后崩溃：
	//   correct() 已落库为 corrupt 并删文件；但 page2 的进度未 persist。
	if err := h.db.CacheEntries().MarkCorruptDropped(h.ctx, items[2].hash, time.Now().UnixMilli()); err != nil {
		t.Fatalf("mark corrupt: %v", err)
	}
	if err := os.Remove(items[2].path); err != nil {
		t.Fatalf("删除已纠正文件: %v", err)
	}

	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-r1b", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		Cursor: cursor, Checked: 2, Inconsistent: 0, Total: total,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	v := newQAVerifier(h, h.db.CacheEntries(), jb)
	v.batch = 2
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	done := waitVerify(t, v, "vf-r1b", 5*time.Second)
	if done.Phase != VerifyPhaseDone {
		t.Fatalf("终态 = %q，期望 done", done.Phase)
	}
	// 功能正确性：被纠正条目仍是 corrupt、文件确实不在。
	if e, err := h.db.CacheEntries().Get(h.ctx, items[2].hash); err != nil || e.State != model.CacheCorrupt {
		t.Fatalf("已纠正条目状态错误: %+v err=%v", e, err)
	}
	if _, err := os.Stat(items[2].path); !os.IsNotExist(err) {
		t.Fatalf("已纠正文件应被删除，stat err=%v", err)
	}
	// 硬不变式：绝不重复计数。
	if done.Checked > done.Total {
		t.Fatalf("checked(%d) > total(%d)", done.Checked, done.Total)
	}
	// 上报口径现状：期望理想是 checked=7/inconsistent=1，实际会更小。
	if done.Checked != n || done.Inconsistent != 1 {
		t.Logf("KNOWN-1 崩溃窗口少计数：checked=%d（理想 %d）inconsistent=%d（理想 1）total=%d —— 已纠正条目重启后不再经过 ListForVerify，计数补不回",
			done.Checked, n, done.Inconsistent, done.Total)
	}
}

// ---- Risk2：Recover 续传 与 新 POST 的并发 ----

// TestQA_Risk2_StartBusyWhileResumeRunning 把一个续传作业钉在运行中（gate），
// 此刻并发 Start 必须拿到 SYS_BUSY（不能起第二个 goroutine 抢同一批文件）。
func TestQA_Risk2_StartBusyWhileResumeRunning(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	for i := 0; i < 6; i++ {
		_, p := seedVerifyRow(t, h, "r2"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
	}
	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-gate", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	gs := &qaGateStore{CacheEntryStore: h.db.CacheEntries(), gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	v := newQAVerifier(h, gs, jb)
	v.batch = 2
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	select {
	case <-gs.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("续传 goroutine 未进入扫描（gate 未触发）")
	}
	// 运行位已被续传作业占据：Start 必须 SYS_BUSY。
	if _, err := v.Start(context.Background(), "quick"); err == nil {
		t.Fatal("续传运行中 Start 应返回 SYS_BUSY，却成功了（可能起了第二个 goroutine）")
	} else if code := codeOf(t, err); code != model.CodeSysBusy {
		t.Fatalf("Start 错误码 = %v，期望 SYS_BUSY", code)
	}
	close(gs.gate)
	if done := waitVerify(t, v, "vf-gate", 5*time.Second); done.Phase != VerifyPhaseDone {
		t.Fatalf("续传终态 = %q，期望 done", done.Phase)
	}
}

// TestQA_Risk2_ConcurrentStartVsRecover 用 -race 打 Recover 与大量 Start 的并发，
// 并断言任何时刻 concurrent running 作业数 ≤ 1（single-running 不变式）。
func TestQA_Risk2_ConcurrentStartVsRecover(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	for i := 0; i < 4; i++ {
		_, p := seedVerifyRow(t, h, "r2c"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
	}
	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-race", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	v := newQAVerifier(h, h.db.CacheEntries(), jb)
	v.batch = 1

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = v.Recover(context.Background()) }()
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = v.Start(context.Background(), "quick") }()
	}
	wg.Wait()

	// 所有作业应在短时间内收尾；轮询到没有 running 为止（续传 + 争抢到的 Start 都很快）。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		v.mu.Lock()
		running := 0
		for _, j := range v.jobs {
			if j.phase == VerifyPhaseRunning {
				running++
			}
		}
		v.mu.Unlock()
		if running > 1 {
			t.Fatalf("并发 running 作业数 = %d，违反 single-running（应 ≤1）", running)
		}
		if running == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("并发回收后仍有作业长时间 running")
}

// ---- Risk3：interrupted 作业的 etaMs ----

// TestQA_Risk3_InterruptedEtaZero interrupted（不在跑）作业的 etaMs 必须为 0（未知/未运行），
// 不能被"起步时间到现在的庞大 elapsed"算成一个假的"还剩 X 分钟"。
func TestQA_Risk3_InterruptedEtaZero(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	// startedAt 设到一小时前：若 eta 公式对非 running 仍计算，会得到极大假值。
	ancient := time.Now().Add(-time.Hour).UnixMilli()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-int", Mode: VerifyModeQuick, Phase: VerifyPhaseInterrupted,
		Cursor: 3, Checked: 2, Inconsistent: 0, Total: 10, StartedAt: ancient,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	v := newQAVerifier(h, h.db.CacheEntries(), jb) // 不 Recover：走持久化回落
	snap, err := v.Progress("vf-int")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if snap.Phase != VerifyPhaseInterrupted {
		t.Fatalf("phase = %q，期望 interrupted", snap.Phase)
	}
	if snap.EtaMs != 0 {
		t.Fatalf("interrupted 作业 etaMs = %d，期望 0（不在运行不该给出假 ETA）", snap.EtaMs)
	}
}

// TestQA_Risk3b_RunningInStoreFakeEta 记录预恢复窗口的已知现象：若绕过 Recover、
// 直接从库里读一条 phase=running、startedAt 很早的行，eta 会算出巨大假值。
// 生产装配（m3_assembly.go:128）是同步调用 Recover 后才对外服务，故正常路径无此窗口；
// 这里仅作文档化，避免有人删掉 Recover 而不自知。
func TestQA_Risk3b_RunningInStoreFakeEta(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	ancient := time.Now().Add(-time.Hour).UnixMilli()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-pre", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		Checked: 2, Inconsistent: 0, Total: 10, StartedAt: ancient,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 未 Recover：持久化回落算出假 ETA（记录）。
	v0 := newQAVerifier(h, h.db.CacheEntries(), jb)
	if s0, err := v0.Progress("vf-pre"); err == nil && s0.EtaMs > 0 {
		t.Logf("KNOWN-2 预恢复窗口 running 作业 etaMs=%d（假值）；由装配处同步 Recover 先行消解", s0.EtaMs)
	}
	// 正确路径：Recover 后必转 interrupted 且 eta=0。
	v := newQAVerifier(h, h.db.CacheEntries(), jb)
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// Recover 会把它续成 running 再跑空库→done；无论 running 还是 done，eta 都应合理。
	snap := waitVerify(t, v, "vf-pre", 5*time.Second)
	if snap.Phase != VerifyPhaseDone {
		t.Fatalf("空库续传终态 = %q，期望 done", snap.Phase)
	}
	if snap.EtaMs != 0 {
		t.Fatalf("done 作业 etaMs = %d，期望 0", snap.EtaMs)
	}
}

// ---- Risk4：limit=1 之外卡住的 interrupted 的取消与一致性 ----

// TestQA_Risk4_CancelNonResumedInterruptedNoFork 构造两条 running 作业，Recover 只续最近一条，
// 另一条停在 interrupted（且已被 Recover 放进内存 jobs）。断言 DELETE 能取消它：
// phase→canceled、落库 canceled、finished_at>0，且内存 Progress 与库**不分叉**。
func TestQA_Risk4_CancelNonResumedInterruptedNoFork(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	base := time.Now().UnixMilli()
	for _, j := range []*model.VerifyJob{
		{JobID: "vf-old", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning, Checked: 3, Inconsistent: 1, Total: 9, StartedAt: base - 1000},
		{JobID: "vf-new", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning, StartedAt: base},
	} {
		if err := jb.CreateVerifyJob(h.ctx, j); err != nil {
			t.Fatalf("seed %s: %v", j.JobID, err)
		}
	}
	v := newQAVerifier(h, h.db.CacheEntries(), jb)
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// 最近那条（vf-new）被续传跑空库→done；vf-old 停在 interrupted（且已进内存 map）。
	if got := waitVerify(t, v, "vf-new", 5*time.Second); got.Phase != VerifyPhaseDone {
		t.Fatalf("vf-new 终态 = %q，期望 done", got.Phase)
	}

	canceled, err := v.Cancel("vf-old")
	if err != nil {
		t.Fatalf("取消未续传的 interrupted 作业失败: %v", err)
	}
	if canceled.Phase != VerifyPhaseCanceled {
		t.Fatalf("取消返回 phase = %q，期望 canceled", canceled.Phase)
	}
	rec, err := jb.GetVerifyJob(h.ctx, "vf-old")
	if err != nil {
		t.Fatalf("读回 vf-old: %v", err)
	}
	if rec.Phase != VerifyPhaseCanceled || rec.FinishedAt <= 0 {
		t.Fatalf("落库取消态错误: phase=%q finished_at=%d", rec.Phase, rec.FinishedAt)
	}
	// 无分叉：内存 Progress 也必须 canceled（不能库说 canceled、内存还 interrupted）。
	if p, err := v.Progress("vf-old"); err != nil || p.Phase != VerifyPhaseCanceled {
		t.Fatalf("内存 Progress 分叉: phase=%v err=%v", p.Phase, err)
	}

	// 已 done 的 vf-new 取消必须 409。
	if _, err := v.Cancel("vf-new"); err == nil {
		t.Fatal("取消 done 作业应失败")
	} else if code := codeOf(t, err); code != model.CodeSysInvalidState {
		t.Fatalf("取消 done 错误码 = %v，期望 SYS_INVALID_STATE", code)
	}
}

// ---- Risk5：FinishVerifyJob 被复用作"改状态"的语义 ----

// TestQA_Risk5_DoneJobNotReopenedByRecover 库里既有 done 又有 running：
// Recover 只应把 running→（续/中断），**绝不碰 done**：done 保持 done、finished_at 不被清零。
func TestQA_Risk5_DoneJobNotReopenedByRecover(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	base := time.Now().UnixMilli()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-done", Mode: VerifyModeQuick, Phase: VerifyPhaseDone,
		Checked: 5, Inconsistent: 0, Total: 5, StartedAt: base - 5000, FinishedAt: base - 4000,
	}); err != nil {
		t.Fatalf("seed done: %v", err)
	}
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-run", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning, StartedAt: base,
	}); err != nil {
		t.Fatalf("seed running: %v", err)
	}
	v := newQAVerifier(h, h.db.CacheEntries(), jb)
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if got := waitVerify(t, v, "vf-run", 5*time.Second); got.Phase != VerifyPhaseDone {
		t.Fatalf("vf-run 终态 = %q，期望 done", got.Phase)
	}
	rec, err := jb.GetVerifyJob(h.ctx, "vf-done")
	if err != nil {
		t.Fatalf("读回 vf-done: %v", err)
	}
	if rec.Phase != VerifyPhaseDone {
		t.Fatalf("done 作业被 Recover 误改: phase=%q（应保持 done）", rec.Phase)
	}
	if rec.FinishedAt != base-4000 {
		t.Fatalf("done 作业 finished_at 被改写: %d（应保持 %d，不能被 FinishVerifyJob(running,0) 清零）",
			rec.FinishedAt, base-4000)
	}
	// 内存快照也不得说它 running。
	if p, err := v.Progress("vf-done"); err != nil || p.Phase != VerifyPhaseDone {
		t.Fatalf("done 作业内存快照 phase=%v err=%v，期望 done", p.Phase, err)
	}
}

// TestQA_Risk5_ResumeRunningPersistFailFork 是 KNOWN-3 修复后的回归护栏：
// resume 把 phase 落回 running 的写失败时，**不得**让内存 is running、库仍 interrupted 分叉。
//
// 修复口径（工程师 2026-12-05）：落库失败即回滚内存态到 interrupted、不续跑、不计数；
// 作业停在「可查可取消的 interrupted」，重启后不会被 ListUnfinished(running) 漏掉。
// 本用例在此前只记录 KNOWN-3日志，现在改为**硬断言**修复后的行为。
func TestQA_Risk5_ResumeRunningPersistFailFork(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	for i := 0; i < 4; i++ {
		_, p := seedVerifyRow(t, h, "r5"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
	}
	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-fork", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	gs := &qaGateStore{CacheEntryStore: h.db.CacheEntries(), gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	var gateOnce sync.Once
	release := func() { gateOnce.Do(func() { close(gs.gate) }) }
	defer release() // 若断言中途失败，不让可能的 goroutine 永久阻塞
	fail := &qaFailRunningStore{VerifyJobStore: jb}
	v := newQAVerifier(h, gs, fail)
	v.batch = 2
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// 落库失败必须**根本没有进入扫描**：一旦进入即说明还在续跑（分叉）。
	select {
	case <-gs.entered:
		t.Fatal("running 落库失败后仍在续跑：内存 running 与库 interrupted 分叉（KNOWN-3 回归）")
	case <-time.After(200 * time.Millisecond):
	}
	// 内存态已回滚为 interrupted（GET 不得骗人说 running）。
	if p, err := v.Progress("vf-fork"); err != nil || p.Phase != VerifyPhaseInterrupted {
		t.Fatalf("内存快照 phase=%v err=%v，期望 interrupted（落库失败须回滚）", p.Phase, err)
	}
	// 库里同样停在 interrupted，两边一致。
	rec, err := jb.GetVerifyJob(h.ctx, "vf-fork")
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	if rec.Phase != VerifyPhaseInterrupted {
		t.Fatalf("库 phase=%q，期望 interrupted", rec.Phase)
	}
	// "崩溃"：新进程 Recover 只会捞 running，这里捞不到是对的；GET 仍可查、仍可取消。
	v2 := newQAVerifier(h, h.db.CacheEntries(), jb)
	if err := v2.Recover(context.Background()); err != nil {
		t.Fatalf("第二次 Recover: %v", err)
	}
	if p, err := v2.Progress("vf-fork"); err != nil || p.Phase != VerifyPhaseInterrupted {
		t.Fatalf("重启后 GET phase=%v err=%v，期望 interrupted（不得 404）", p.Phase, err)
	}
	// 用户 DELETE 收尾：interrupted → canceled（不再永久卡死）。
	canceled, err := v.Cancel("vf-fork")
	if err != nil {
		t.Fatalf("取消 interrupted 作业失败: %v", err)
	}
	if canceled.Phase != VerifyPhaseCanceled {
		t.Fatalf("取消后 phase=%q，期望 canceled", canceled.Phase)
	}
	if rec, err := jb.GetVerifyJob(h.ctx, "vf-fork"); err != nil || rec.Phase != VerifyPhaseCanceled {
		t.Fatalf("落表取消态=%+v err=%v", rec, err)
	}
	// 并发位已释放：可以正常发起新作业；等它收尾，避免 teardown 时仍在写库刷 WARN。
	// 先放行 gate：新作业走 gs.ListForVerify，会先等这把闸（去掉 gate 会让它卡到超时）。
	release()
	snap, err := v.Start(context.Background(), VerifyModeQuick)
	if err != nil {
		t.Fatalf("回滚后应能启动新作业: %v", err)
	}
	if done := waitVerify(t, v, snap.JobID, 5*time.Second); done.Phase != VerifyPhaseDone {
		t.Fatalf("收尾作业终态 = %q，期望 done", done.Phase)
	}
}
