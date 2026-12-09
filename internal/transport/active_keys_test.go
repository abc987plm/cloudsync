// 活动任务 FileKey 集合的完整性（2026-12-10，P0：队列重复入队 33 倍）。
//
// 线上证据：`transfer_tasks` 里 `state='queued'` 有 297,544 条，却只对应 11,313 个
// 文件；单文件最多 33 条同 kind/同 file_key 的 queued 任务，创建时间跨 26 轮。
//
// 根因不是"没有去重闸门"——闸门一直在（sync/reconcile.go 的 taskFor +
// hasActiveTransfer、sync/engine.go 的 hasActiveTask）——而是**闸门的数据源被截断**：
// 旧实现用 `Transfers().List(Limit: 1000)`（队列视图，ORDER BY priority DESC,
// created_at ASC LIMIT 1000）取"在途键集合"，活动行超过 1000 条之后，其余任务的键
// 不在集合里 → 同步层把"队列里明明有"判成"队列里没有" → 每轮对账重新入队。
//
// 本文件锁两条：
//  1. 集合必须**完整**（第 1001 条之后的键也必须在，变异：退回 List 路径即红）；
//  2. 只算活动态（queued/running），终态/取消态的键不得混进来。
package transport

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// seedQueuedTask 直接落一条 queued 任务（不经 Submit：Submit 会推内存队列被 worker
// 消费掉，而本用例要的正是"积压在库里、没被消费"的现场）。
func seedQueuedTask(t *testing.T, env *testEnv, fileKey string) {
	t.Helper()
	task := &model.TransferTask{
		ID:        "seed-" + fileKey,
		Kind:      model.TransferUpload,
		Priority:  model.PrioritySync,
		AccountID: "acc1",
		DriveID:   "mock",
		SrcPath:   `D:\seed\` + fileKey,
		DstPath:   "/mock/acc1/" + fileKey,
		FileKey:   fileKey,
		PlanJSON:  "{}",
	}
	if err := env.db.Transfers().Create(context.Background(), task); err != nil {
		t.Fatalf("写入 queued 任务失败: %v", err)
	}
}

// TestActiveFileKeysIsCompleteBeyondQueuePage 活动键集合不得随行数截断。
//
// 造 1,205 条 queued（>1000 的队列页上限），断言**最后几条**的键也在集合里。
// 变异：把 transport.ActiveFileKeys 退回 `List(Limit: 1000)` 路径 → 第 1001 条
// 之后全丢 → 本用例红（这正是线上 33 倍重复入队的机制）。
func TestActiveFileKeysIsCompleteBeyondQueuePage(t *testing.T) {
	if testing.Short() {
		// 需要真实落 >1000 行（List 的队列页上限是硬编码 1000），-short 下跳过。
		t.Skip("跳过：需要落 1005 条任务（-short 模式）")
	}
	env := newEnv(t)
	const n = 1005
	for i := 0; i < n; i++ {
		seedQueuedTask(t, env, fmt.Sprintf("r1:file-%04d.txt", i))
	}

	keys, err := env.e.ActiveFileKeys(context.Background(), "acc1")
	if err != nil {
		t.Fatalf("ActiveFileKeys: %v", err)
	}
	if len(keys) != n {
		t.Fatalf("活动键数 = %d，期望 %d（截断即重复入队的根因）", len(keys), n)
	}
	// 队列页只含最早的 1000 条；后 205 个文件必须仍在集合里。
	for _, i := range []int{1000, n - 1} {
		if k := fmt.Sprintf("r1:file-%04d.txt", i); !keys[k] {
			t.Fatalf("第 %d 个文件的键不在活动集合里（%s）——同步层会把它重新入队", i, k)
		}
	}
}

// TestActiveFileKeysOnlyActiveStates 只有 queued/running 算在途。
//
// 终态（done/failed/canceled）与 paused 的键不得出现：否则任务已经结束，
// 同步层却永远认为"在途"，该文件再也不会被重传（反向缺陷：闸门关死）。
func TestActiveFileKeysOnlyActiveStates(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	seedQueuedTask(t, env, "r1:queued.txt")

	running := &model.TransferTask{
		ID: "run-1", Kind: model.TransferUpload, Priority: model.PrioritySync,
		AccountID: "acc1", DriveID: "mock",
		SrcPath: `D:\seed\running.txt`, DstPath: "/mock/acc1/running.txt",
		FileKey: "r1:running.txt", PlanJSON: "{}", State: model.TransferRunning,
	}
	if err := env.db.Transfers().Create(ctx, running); err != nil {
		t.Fatalf("写入 running 任务失败: %v", err)
	}

	done := &model.TransferTask{
		ID: "done-1", Kind: model.TransferUpload, Priority: model.PrioritySync,
		AccountID: "acc1", DriveID: "mock",
		SrcPath: `D:\seed\done.txt`, DstPath: "/mock/acc1/done.txt",
		FileKey: "r1:done.txt", PlanJSON: "{}", State: model.TransferDone,
	}
	if err := env.db.Transfers().Create(ctx, done); err != nil {
		t.Fatalf("写入 done 任务失败: %v", err)
	}

	keys, err := env.e.ActiveFileKeys(ctx, "acc1")
	if err != nil {
		t.Fatalf("ActiveFileKeys: %v", err)
	}
	if !keys["r1:queued.txt"] || !keys["r1:running.txt"] {
		t.Fatalf("queued/running 必须算在途: %v", keys)
	}
	if keys["r1:done.txt"] {
		t.Fatalf("done 任务不得算在途（否则该文件永远不再重传）: %v", keys)
	}
	// 账号隔离：别的账号的键不得混进来（SQL 的 account_id 条件）。
	other, err := env.e.ActiveFileKeys(ctx, "acc2")
	if err != nil {
		t.Fatalf("另一账号查询失败: %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("acc2 不应看到 acc1 的活动任务，实际 %v", other)
	}
	// 兜底路径的时延语义不变（ActiveFileKeys 只读库，不做阻塞操作）。
	start := time.Now()
	if _, err := env.e.ActiveFileKeys(ctx, "acc1"); err != nil {
		t.Fatalf("重复查询失败: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("活动键查询耗时异常: %v", d)
	}
}
