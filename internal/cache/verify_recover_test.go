// SPDX-License-Identifier: AGPL-3.0-or-later
// verify_recover_test.go —— FR-47「落表 + 断点续传」的 QA 取证。
//
// 覆盖四件事（都是"重启"这一条线上最容易撒谎的地方）：
//  1. 续传**不是重扫**：把跑到一半的作业做出来（库里 running + 非零 cursor），
//     新建 Verifier 调 Recover —— 终态 done 且 checked 恰好等于全量，无重复计数；
//  2. running 一律转 interrupted，且只自动续传最近一个（旧的保持 interrupted 可查）；
//  3. DELETE 对 interrupted → canceled、对 done → 409；
//  4. GET 在重启后不 404，未知 jobId 仍是 CLOUD_NOT_FOUND。
package cache

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// TestVerifyRecoverResumesWithoutRescan 是本轮的主用例。
//
// 关键断言"不重扫"的做法：把第一页（已扫过的 2 条）的**磁盘文件删掉**再续传——
// 若续传从 cursor 之后开始，这 2 条不会再被看到，inconsistent 保持 0；
// 若实现成了"重扫整库"，它们会被判成 corrupt，inconsistent 立刻变 2，用例就红。
func TestVerifyRecoverResumesWithoutRescan(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	const n = 7
	paths := make([]string, 0, n)
	for i := 0; i < n; i++ {
		_, p := seedVerifyRow(t, h, "rv"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
		paths = append(paths, p)
	}
	// 构造"跑到一半"：第一页 batch=2 已处理完，cursor = 该页最大 id。
	first, total, err := h.db.CacheEntries().ListForVerify(h.ctx, 0, 2)
	if err != nil || len(first) != 2 || total != n {
		t.Fatalf("构造首屏失败: len=%d total=%d err=%v", len(first), total, err)
	}
	cursor := first[len(first)-1].ID

	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-crash", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		Cursor: cursor, Checked: 2, Inconsistent: 0, Total: total,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed verify job: %v", err)
	}

	// 已扫过的两条文件删掉：续传若重扫一定会发现它们"缺失"。
	for _, p := range paths[:2] {
		if err := os.Remove(p); err != nil {
			t.Fatalf("删除首屏文件失败: %v", err)
		}
	}

	v := newTestVerifier(h)
	v.SetJobStore(jb)
	v.batch = 2
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	done := waitVerify(t, v, "vf-crash", 5*time.Second)
	if done.Phase != VerifyPhaseDone {
		t.Fatalf("终态 = %q，期望 done", done.Phase)
	}
	if done.Checked != n {
		t.Fatalf("checked = %d，期望 %d（重扫会导致 >%d 或重复计数）", done.Checked, n, n)
	}
	if done.Inconsistent != 0 {
		t.Fatalf("inconsistent = %d，期望 0（首屏已被跳到，不该再判它们损坏）", done.Inconsistent)
	}

	// 落表终态与内存一致，cursor 走到最后一页。
	rec, err := jb.GetVerifyJob(h.ctx, "vf-crash")
	if err != nil {
		t.Fatalf("读回作业失败: %v", err)
	}
	if rec.Phase != VerifyPhaseDone || rec.Checked != n || rec.Inconsistent != 0 {
		t.Fatalf("落表终态 = %+v，期望 done/%d/0", rec, n)
	}
	if rec.FinishedAt <= 0 {
		t.Fatalf("done 作业的 finished_at 应 >0，得到 %d", rec.FinishedAt)
	}
}

// TestVerifyRecoverMarksStaleInterrupted 锁两条口径：
//   - 库里遗留的 running **一律**先转 interrupted（不能有"永远 running"的僵尸作业）；
//   - 只自动续传最近一个（verifyRecoverLimit），其余保持 interrupted 但仍可查（GET 不 404）。
func TestVerifyRecoverMarksStaleInterrupted(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	base := time.Now().UnixMilli()
	// 旧作业（更早 started_at）与新作业（最新）：空库，续传会立刻 done。
	for _, j := range []*model.VerifyJob{
		{JobID: "vf-old", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning, StartedAt: base - 1000},
		{JobID: "vf-new", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning, StartedAt: base},
	} {
		if err := jb.CreateVerifyJob(h.ctx, j); err != nil {
			t.Fatalf("seed %s: %v", j.JobID, err)
		}
	}

	v := newTestVerifier(h)
	v.SetJobStore(jb)
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// 最新的那个应被续跑到 done。
	if got := waitVerify(t, v, "vf-new", 5*time.Second); got.Phase != VerifyPhaseDone {
		t.Fatalf("最新作业终态 = %q，期望 done", got.Phase)
	}
	// 旧的必须转 interrupted 且不再继续（N=1 只续传最近一个）。
	old, err := jb.GetVerifyJob(h.ctx, "vf-old")
	if err != nil {
		t.Fatalf("读回旧作业失败: %v", err)
	}
	if old.Phase != VerifyPhaseInterrupted {
		t.Fatalf("旧作业 phase = %q，期望 interrupted", old.Phase)
	}
	// 重启后 GET 不 404（走持久化回落）。
	snap, err := v.Progress("vf-old")
	if err != nil {
		t.Fatalf("重启后 GET interrupted 作业不应 404: %v", err)
	}
	if snap.Phase != VerifyPhaseInterrupted {
		t.Fatalf("GET 旧作业 phase = %q，期望 interrupted", snap.Phase)
	}
}

// TestVerifyCancelInterruptedAndDone 锁 DELETE 的两条分支：
// interrupted 可取消（→ canceled，保留计数）；done 等终态一律 409。
func TestVerifyCancelInterruptedAndDone(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	base := time.Now().UnixMilli()
	for _, j := range []*model.VerifyJob{
		{JobID: "vf-int", Mode: VerifyModeQuick, Phase: VerifyPhaseInterrupted,
			Checked: 3, Inconsistent: 1, StartedAt: base},
		{JobID: "vf-done", Mode: VerifyModeQuick, Phase: VerifyPhaseDone,
			Checked: 9, StartedAt: base, FinishedAt: base + 500},
	} {
		if err := jb.CreateVerifyJob(h.ctx, j); err != nil {
			t.Fatalf("seed %s: %v", j.JobID, err)
		}
	}
	v := newTestVerifier(h)
	v.SetJobStore(jb)

	canceled, err := v.Cancel("vf-int")
	if err != nil {
		t.Fatalf("取消 interrupted 作业失败: %v", err)
	}
	if canceled.Phase != VerifyPhaseCanceled || canceled.Checked != 3 || canceled.Inconsistent != 1 {
		t.Fatalf("取消结果 = %+v，期望 canceled 且保留 3/1", canceled)
	}
	rec, err := jb.GetVerifyJob(h.ctx, "vf-int")
	if err != nil || rec.Phase != VerifyPhaseCanceled || rec.FinishedAt <= 0 {
		t.Fatalf("落表取消态错误: %+v err=%v", rec, err)
	}

	if _, err := v.Cancel("vf-done"); err == nil {
		t.Fatal("取消 done 作业应失败")
	} else if code := codeOf(t, err); code != model.CodeSysInvalidState {
		t.Fatalf("取消 done 错误码 = %v，期望 SYS_INVALID_STATE", code)
	}
}

// TestVerifyProgressAfterRestart 锁 GET：重启后（内存空）仍能查到库里的作业；
// 未知 jobId 必须 404 CLOUD_NOT_FOUND（不是 STORE_NOT_FOUND）。
func TestVerifyProgressAfterRestart(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-restart", Mode: VerifyModeFull, Phase: VerifyPhaseRunning,
		Cursor: 17, Checked: 2, Inconsistent: 0, Total: 10,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	v := newTestVerifier(h) // 新实例 = 重启后的进程
	v.SetJobStore(jb)
	snap, err := v.Progress("vf-restart")
	if err != nil {
		t.Fatalf("重启后 GET 不应 404: %v", err)
	}
	if snap.Phase != VerifyPhaseRunning || snap.Checked != 2 || snap.Mode != VerifyModeFull {
		t.Fatalf("快照 = %+v，期望 running/2/full", snap)
	}

	if _, err := v.Progress("vf-nope"); err == nil {
		t.Fatal("未知 jobId 应 404")
	} else if code := codeOf(t, err); code != model.CodeCloudNotFound {
		t.Fatalf("未知 jobId 错误码 = %v，期望 CLOUD_NOT_FOUND", code)
	}
}

// TestVerifyCancelTerminalFailedAndCanceled 补契约「作业已结束（done/failed/canceled）
// → 409 SYS_INVALID_STATE」的测试盲区：原用例只覆盖了 done。
//
// 选 cache 层而非 API 层的理由：409 的判定点在 Verifier.Cancel（适配器只透传错误码），
// 在这一层测最直接，不用起 HTTP server、不依赖 handler 的其它装配；API 层已有的
// 404/202 用例已经验证了「适配器不改错误码」这条透传关系。
func TestVerifyCancelTerminalFailedAndCanceled(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	base := time.Now().UnixMilli()
	for _, phase := range []string{VerifyPhaseFailed, VerifyPhaseCanceled} {
		if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
			JobID: "vf-t-" + phase, Mode: VerifyModeQuick, Phase: phase,
			Checked: 4, StartedAt: base, FinishedAt: base + 100,
		}); err != nil {
			t.Fatalf("seed %s: %v", phase, err)
		}
	}
	v := newTestVerifier(h)
	v.SetJobStore(jb)

	for _, phase := range []string{VerifyPhaseFailed, VerifyPhaseCanceled} {
		if _, err := v.Cancel("vf-t-" + phase); err == nil {
			t.Fatalf("%s 终态不应可取消", phase)
		} else if code := codeOf(t, err); code != model.CodeSysInvalidState {
			t.Fatalf("%s 终态取消错误码 = %v，期望 SYS_INVALID_STATE", phase, code)
		}
		// 终态不被改写：409 只是拒绝，不是"顺手改成 canceled"。
		rec, err := jb.GetVerifyJob(h.ctx, "vf-t-"+phase)
		if err != nil || rec.Phase != phase {
			t.Fatalf("%s 终态被改写: %+v err=%v", phase, rec, err)
		}
	}
}

// failRunningJobStore 模拟「续传回 running 时落库失败」，用于 KNOWN-3 的回归：
// 其余阶段（interrupted/canceled）正常落库，只让 phase=running 的写入失败。
type failRunningJobStore struct {
	store.VerifyJobStore
}

func (s failRunningJobStore) FinishVerifyJob(ctx context.Context, jobID, phase string, finishedAtMs int64) error {
	if phase == VerifyPhaseRunning {
		return model.E(model.CodeStoreIO, "模拟 verify_jobs 写失败（测试注入）")
	}
	return s.VerifyJobStore.FinishVerifyJob(ctx, jobID, phase, finishedAtMs)
}

// TestVerifyResumeRollsBackWhenPersistFails 是 KNOWN-3 的回归护栏：
// 落库 running 失败时不得「库里 interrupted、内存 running」分叉——
// 必须停在可查可取消的 interrupted，且不再起协程。
func TestVerifyResumeRollsBackWhenPersistFails(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	jb := h.db.VerifyJobs()
	if err := jb.CreateVerifyJob(h.ctx, &model.VerifyJob{
		JobID: "vf-persist-fail", Mode: VerifyModeQuick, Phase: VerifyPhaseRunning,
		Cursor: 3, Checked: 1, Total: 5, StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	v := newTestVerifier(h)
	v.SetJobStore(failRunningJobStore{VerifyJobStore: jb})
	if err := v.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// 内存态必须回滚为 interrupted（否则 GET 会骗人）。
	snap, err := v.Progress("vf-persist-fail")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if snap.Phase != VerifyPhaseInterrupted {
		t.Fatalf("内存 phase = %q，期望 interrupted（落库失败不得续跑）", snap.Phase)
	}
	// 库里也还是 interrupted，两边一致。
	rec, err := jb.GetVerifyJob(h.ctx, "vf-persist-fail")
	if err != nil || rec.Phase != VerifyPhaseInterrupted {
		t.Fatalf("落库 phase = %q err=%v，期望 interrupted", rec.Phase, err)
	}
	// 停住的作业仍可取消（证明并发位已释放、没有后台协程在跑）。
	canceled, err := v.Cancel("vf-persist-fail")
	if err != nil {
		t.Fatalf("取消 interrupted 作业失败: %v", err)
	}
	if canceled.Phase != VerifyPhaseCanceled {
		t.Fatalf("取消后 phase = %q，期望 canceled", canceled.Phase)
	}
	// 并发位已释放：可以正常发起新作业；等它收尾，避免 teardown 时仍在写库刷 WARN。
	snapNew, err := v.Start(context.Background(), VerifyModeQuick)
	if err != nil {
		t.Fatalf("回滚后应能启动新作业: %v", err)
	}
	if done := waitVerify(t, v, snapNew.JobID, 5*time.Second); done.Phase != VerifyPhaseDone {
		t.Fatalf("收尾作业终态 = %q，期望 done", done.Phase)
	}
}
