package sqlite

// 本文件锁死 `MarkRunning` 的守卫语义：**只有 queued 能被标成 running**。
//
// 为什么这条值得单独一个文件：它是"任务级暂停"正确性的锚点。
// 守卫原本是 `state <> 'running'`，看起来只是"防重复标记"，实际含义宽得多——
// 它允许 paused → running。于是下面这个竞态会静默发生：
//
//	worker: Get(id) → 看到 queued（准备 MarkRunning）
//	用户:   pause → 行被写成 paused，接口回 200
//	worker: MarkRunning → 守卫只看"不是 running"，于是把 paused 抢回 running
//	结果:  用户看到"已暂停"，任务照旧在跑，而且库里查不到任何异常
//
// 收紧成 `state = 'queued'` 后，这里的场景会被守卫挡住（MarkRunning 报错、
// 影响 0 行），worker 下一次 Get 会看到 paused 并放弃——暂停才真的生效。
//
// 这条用例与 `internal/transport` 的 TestPauseQueuedRemovesFromQueue 互补：
// 那边测引擎行为，这边测**数据库层的最后一道防线**（即使调用方写错了，
// 非法迁移也落不了库）。

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// TestMarkRunningRejectsNonQueued 非 queued 状态一律拒绝标 running。
func TestMarkRunningRejectsNonQueued(t *testing.T) {
	db := openTestDB(t)
	// transfer_tasks.account_id 有外键，必须先有账号行（否则 Create 直接 STORE_IO）。
	acc := seedAccount(t, db, "acc-mk", "守卫用例账号")
	ctx := context.Background()

	cases := []model.TransferState{
		model.TransferPaused,   // 暂停：最要紧的一条（见文件头竞态）
		model.TransferDone,     // 已完成
		model.TransferFailed,   // 已失败（重试要走 Retry，它会先落 queued）
		model.TransferCanceled, // 已取消
	}
	for _, st := range cases {
		t.Run(string(st), func(t *testing.T) {
			id := "mk-" + string(st)
			if err := db.Transfers().Create(ctx, &model.TransferTask{
				ID: id, Kind: model.TransferDownload, State: st,
				AccountID: acc, DriveID: "mock",
			}); err != nil {
				t.Fatalf("落库任务失败: %v", err)
			}
			err := db.Transfers().MarkRunning(ctx, id, 1700000000000)
			if err == nil {
				t.Fatalf("%s 状态被 MarkRunning 改成 running 了（守卫失效）", st)
			}
			if !errors.Is(err, store.ErrConcurrentModified) {
				t.Fatalf("错误应可被 errors.Is(ErrConcurrentModified) 识别，实际: %v", err)
			}
			// 状态必须原样保留 —— 这是"守卫生效"的真正含义，报错只是手段。
			got, gerr := db.Transfers().Get(ctx, id)
			if gerr != nil {
				t.Fatalf("读回任务失败: %v", gerr)
			}
			if got.State != st {
				t.Fatalf("状态被改成 %s，期望保持 %s", got.State, st)
			}
		})
	}
}

// TestMarkRunningAcceptsQueued queued 是唯一合法入口（回归保护：别把守卫收过头）。
func TestMarkRunningAcceptsQueued(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-mk2", "守卫用例账号2")
	ctx := context.Background()
	if err := db.Transfers().Create(ctx, &model.TransferTask{
		ID: "mk-q", Kind: model.TransferUpload, State: model.TransferQueued,
		AccountID: acc, DriveID: "mock",
	}); err != nil {
		t.Fatalf("落库任务失败: %v", err)
	}
	if err := db.Transfers().MarkRunning(ctx, "mk-q", 1700000000000); err != nil {
		t.Fatalf("queued → running 应被允许: %v", err)
	}
	got, err := db.Transfers().Get(ctx, "mk-q")
	if err != nil {
		t.Fatalf("读回任务失败: %v", err)
	}
	if got.State != model.TransferRunning || got.StartedAt != 1700000000000 {
		t.Fatalf("未写入 running/started_at: %+v", got)
	}
	// 重复标记：单线程引擎不会重入，但"取消后立即重跑"可能触发两次，
	// 第二次必须静默失败且不覆盖 started_at。
	if err := db.Transfers().MarkRunning(ctx, "mk-q", 1800000000000); err == nil {
		t.Fatal("重复 MarkRunning 应当失败（防 started_at 被覆盖）")
	}
	got, _ = db.Transfers().Get(ctx, "mk-q")
	if got.StartedAt != 1700000000000 {
		t.Fatalf("started_at 被第二次 MarkRunning 覆盖成 %d", got.StartedAt)
	}
}
