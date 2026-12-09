// qa38_active_keys_test.go —— QA 独立验收（2026-12-10，#38 队列重复入队 33 倍）。
//
// engineer 的 active_keys_test.go 造 1,005 条、只验 queued、acc2 只验"没有行"。
// 本文件换规模与形状，且把三件事**分开**断言（他的混在一条里，红的时候看不出哪条坏）：
//  1. 规模换 1,200 条（>1000 的硬截断页 1.2 倍，与 engineer 的 1005 不同）：第 1199 条之后的键必须在集合里；
//     顺手断言集合大小 == 去重后的键数（DISTINCT 语义：同键多行不重复计数）；
//  2. 终态三态（done/failed/canceled）+ paused **各自**都不得混入
//     （变异：SQL 把 `IN (queued, running)` 改成 `IN (queued)` 时，
//     running 侧必须**有**用例红——他的用例里 running 只有 1 条、且和 queued
//     混在执行路径里，容易被"集合非空"掩盖）；
//  3. 账号隔离要"两侧都有行"才叫隔离（他的 acc2 是空的：一个永远返回空的实现
//     也能过，属弱断言）。
package transport

import (
	"context"
	"fmt"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// qa38SeedTask 落一条指定状态的任务（绕过 Submit，制造"积压在库"的现场）。
func qa38SeedTask(t *testing.T, env *testEnv, id, accountID, fileKey string, state model.TransferState) {
	t.Helper()
	task := &model.TransferTask{
		ID: id, Kind: model.TransferUpload, Priority: model.PrioritySync,
		AccountID: accountID, DriveID: "mock",
		SrcPath: `D:\seed\` + fileKey, DstPath: "/mock/" + accountID + "/" + fileKey,
		FileKey: fileKey, PlanJSON: "{}", State: state,
	}
	if err := env.db.Transfers().Create(context.Background(), task); err != nil {
		t.Fatalf("写入任务失败(%s,%s): %v", accountID, fileKey, err)
	}
}

// qa38EnsureAccount 建一个宿主账号行（transfer_tasks.account_id 有外键）。
func qa38EnsureAccount(t *testing.T, env *testEnv, accountID string) {
	t.Helper()
	if err := env.db.Accounts().Create(context.Background(),
		&model.Account{ID: accountID, DriveID: "mock", Alias: accountID}); err != nil {
		t.Fatalf("创建账号 %s 失败: %v", accountID, err)
	}
}

// TestQA38_ActiveKeysCompleteBeyondQueuePage 规模换 1,200（>1000 的硬截断页）：
// 键必须全部在集合里。
//
// 判据取尾部若干条 + 集合大小，避免"只对了前 1000 条"这种假绿。
func TestQA38_ActiveKeysCompleteBeyondQueuePage(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过：需要落 1200 条任务（-short 模式）")
	}
	env := newEnv(t)
	const n = 1200
	for i := 0; i < n; i++ {
		qa38SeedTask(t, env, fmt.Sprintf("qa38-%04d", i), "acc1",
			fmt.Sprintf("r1:qa38-%04d.txt", i), model.TransferQueued)
	}
	keys, err := env.e.ActiveFileKeys(context.Background(), "acc1")
	if err != nil {
		t.Fatalf("ActiveFileKeys: %v", err)
	}
	if len(keys) != n {
		t.Fatalf("活动键数 = %d，期望 %d（截断/多算都会让同步层判错在途）", len(keys), n)
	}
	// 队列页只装得下 1000 行：后一半的键最容易被漏掉。
	for _, i := range []int{1000, 1100, n - 2, n - 1} {
		if k := fmt.Sprintf("r1:qa38-%04d.txt", i); !keys[k] {
			t.Fatalf("第 %d 个文件的键不在集合里（%s）——该文件会被每轮重新入队", i, k)
		}
	}
}

// TestQA38_ActiveKeysExcludeTerminalAndPaused 终态与 paused 逐态排除。
func TestQA38_ActiveKeysExcludeTerminalAndPaused(t *testing.T) {
	env := newEnv(t)
	qa38SeedTask(t, env, "q1", "acc1", "r1:queued.txt", model.TransferQueued)
	qa38SeedTask(t, env, "r1", "acc1", "r1:running.txt", model.TransferRunning)
	qa38SeedTask(t, env, "d1", "acc1", "r1:done.txt", model.TransferDone)
	qa38SeedTask(t, env, "f1", "acc1", "r1:failed.txt", model.TransferFailed)
	qa38SeedTask(t, env, "c1", "acc1", "r1:canceled.txt", model.TransferCanceled)
	qa38SeedTask(t, env, "p1", "acc1", "r1:paused.txt", model.TransferPaused)

	keys, err := env.e.ActiveFileKeys(context.Background(), "acc1")
	if err != nil {
		t.Fatalf("ActiveFileKeys: %v", err)
	}
	if !keys["r1:queued.txt"] {
		t.Fatalf("queued 必须算在途: %v", keys)
	}
	// 关键：running 单列断言。SQL 若把 `IN ('queued','running')` 写成只剩 queued，
	// 只有这一条会红——engineer 的用例把 running 与 queued 混在一起验，抓不到。
	if !keys["r1:running.txt"] {
		t.Fatalf("running 必须算在途（否则正在跑的文件会被重复入队）: %v", keys)
	}
	for _, k := range []string{"r1:done.txt", "r1:failed.txt", "r1:canceled.txt", "r1:paused.txt"} {
		if keys[k] {
			t.Fatalf("终态/暂停 %s 不得算在途（否则该文件永远不再重传）: %v", k, keys)
		}
	}
	if len(keys) != 2 {
		t.Fatalf("活动键数 = %d，期望 2: %v", len(keys), keys)
	}
}

// TestQA38_ActiveKeysAccountIsolation 两侧都有行的账号隔离（他的 acc2 是空集）。
func TestQA38_ActiveKeysAccountIsolation(t *testing.T) {
	env := newEnv(t)
	qa38EnsureAccount(t, env, "acc2")
	qa38SeedTask(t, env, "a1-q", "acc1", "r1:acc1.txt", model.TransferQueued)
	qa38SeedTask(t, env, "a2-q", "acc2", "r2:acc2.txt", model.TransferQueued)
	qa38SeedTask(t, env, "a2-r", "acc2", "r2:acc2-run.txt", model.TransferRunning)

	ctx := context.Background()
	k1, err := env.e.ActiveFileKeys(ctx, "acc1")
	if err != nil {
		t.Fatalf("acc1 查询失败: %v", err)
	}
	if len(k1) != 1 || !k1["r1:acc1.txt"] {
		t.Fatalf("acc1 的活动集合应恰为 {r1:acc1.txt}，实际 %v", k1)
	}
	k2, err := env.e.ActiveFileKeys(ctx, "acc2")
	if err != nil {
		t.Fatalf("acc2 查询失败: %v", err)
	}
	if len(k2) != 2 || !k2["r2:acc2.txt"] || !k2["r2:acc2-run.txt"] {
		t.Fatalf("acc2 的活动集合应恰为它的 2 个键，实际 %v（跨账号污染会让两边互相冒充在途）", k2)
	}
}

// TestQA38_ActiveKeysDedupAndEmptyKey DISTINCT 语义与空键剔除。
//
// 同一 file_key 有多条活动行（线上单文件最多 33 条）只应出现一次；
// file_key 为空串的行（尚未算出键）不得产生一个空键（否则 sync 侧会把空串当成
// "有一个在途任务"，闸门口径被污染）。
func TestQA38_ActiveKeysDedupAndEmptyKey(t *testing.T) {
	env := newEnv(t)
	for i := 0; i < 5; i++ {
		qa38SeedTask(t, env, fmt.Sprintf("dup-%d", i), "acc1", "r1:dup.txt", model.TransferQueued)
	}
	qa38SeedTask(t, env, "empty-1", "acc1", "", model.TransferQueued)

	keys, err := env.e.ActiveFileKeys(context.Background(), "acc1")
	if err != nil {
		t.Fatalf("ActiveFileKeys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("5 条同键活动行应去重成 1 个键，实际 %v", keys)
	}
	if !keys["r1:dup.txt"] {
		t.Fatalf("缺少 r1:dup.txt: %v", keys)
	}
	if keys[""] {
		t.Fatalf("空 file_key 不得进入集合（同步层会把它当成一个匿名在途任务）: %v", keys)
	}
}
