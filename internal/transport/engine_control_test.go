// 任务级控制面（暂停 / 续跑 / 重试 / 批量重试）的单测。
//
// 六个用例覆盖两类风险：
//  1. **暂停 ≠ 取消**：在飞任务被暂停后必须落 paused，绝不能落 canceled
//     （落错就等于"暂停=丢弃断点"）；排队任务暂停后必须从内存队列里消失。
//  2. **状态机边界**：越界调用一律 SYNC_STATE_INVALID；Retry 必须把
//     attempt 归零、清掉 next_retry_at 与错误码，同时**保住分片位图**
//     （保住位图才是"续传"而不是"从头再传"）。
//
// 所有用例都用"一个大文件 + 慢速 PutPart"把 worker 钉住，让被测任务稳定停在
// 排队/暂停态——单 worker 引擎里这是唯一可靠的"制造空闲"手段。

package transport

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// blockSettle 是"钉住 worker"的注入延迟（够长，测试里的控制调用都在毫秒级完成）。
const blockSettle = 5 * time.Second

// newBlockedEnv 装配一个 worker 被大任务钉住的测试环境，返回环境与阻塞任务。
//
// 阻塞任务：9MB（mock 默认分片 → 2 片）× 每片睡 5s ≈ 10s 窗口，足够做完
// 若干个同步的控制调用。用 mock 的 Fault.Sleep（它接受 ctx）保证收尾很快。
func newBlockedEnv(t *testing.T) (*testEnv, *model.TransferTask) {
	t.Helper()
	env := newEnv(t, func(o *mock.Options) {
		o.Faults = []mock.Fault{{Method: "PutPart", Sleep: blockSettle}}
	})
	src, _ := env.writeFile(t, "blocker.bin", 9<<20)
	blocker := env.newTask(model.TransferUpload, src, "/mock/acc1/blocker.bin")
	if err := env.e.Submit(env.ctx, blocker); err != nil {
		t.Fatalf("提交阻塞任务失败: %v", err)
	}
	waitFor(t, 10*time.Second, func() bool {
		got, err := env.db.Transfers().Get(env.ctx, blocker.ID)
		return err == nil && got.State == model.TransferRunning && env.e.RunningCount() == 1
	}, "阻塞任务未在 10s 内进入 running（环境未就绪）")
	return env, blocker
}

// queueTask 提交一个排队任务（worker 被钉住，它不会被执行）。
func queueTask(t *testing.T, env *testEnv, name string) *model.TransferTask {
	t.Helper()
	src, _ := env.writeFile(t, name, 1<<20)
	task := env.newTask(model.TransferUpload, src, "/mock/acc1/"+name)
	if err := env.e.Submit(env.ctx, task); err != nil {
		t.Fatalf("提交排队任务 %s 失败: %v", name, err)
	}
	return task
}

// seedTask 直接往库里写一条指定状态的任务（跳过引擎，用于构造 failed 行）。
func seedTask(t *testing.T, env *testEnv, task *model.TransferTask) {
	t.Helper()
	if err := env.db.Transfers().Create(env.ctx, task); err != nil {
		t.Fatalf("写测试任务失败 id=%s: %v", task.ID, err)
	}
}

// seedFailedTask 构造一条"失败且带断点"的任务行。
func seedFailedTask(t *testing.T, env *testEnv, id, accountID string, code model.Code, bitmap []byte) *model.TransferTask {
	t.Helper()
	next := time.Now().Add(time.Minute).UnixMilli()
	task := &model.TransferTask{
		ID: id, Kind: model.TransferUpload, AccountID: accountID, DriveID: "mock",
		Priority: model.PriorityUser, FileKey: "/mock/" + accountID + "/" + id,
		SrcPath: "C:/nonexistent/" + id, DstPath: "/mock/" + accountID + "/" + id,
		Size: 8 << 20, ChunkCount: 2, ChunkSize: 4 << 20,
		UploadedBytes: 4 << 20, ChunkBitmap: bitmap, RemoteSession: `{"uploadId":"u-` + id + `"}`,
		State: model.TransferFailed, Attempt: 3, MaxAttempt: 5,
		NextRetryAt: &next, ErrorCode: string(code), ErrorDetail: "注入的失败",
	}
	seedTask(t, env, task)
	return task
}

// waitFor 轮询等待条件成立（超时即 Fatal）。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s", msg)
}

// waitState 等待任务落到指定状态，返回最后读到的行。
func waitState(t *testing.T, env *testEnv, id string, want model.TransferState, timeout time.Duration) *model.TransferTask {
	t.Helper()
	var last *model.TransferTask
	waitFor(t, timeout, func() bool {
		got, err := env.db.Transfers().Get(env.ctx, id)
		if err != nil {
			return false
		}
		last = got
		return got.State == want
	}, fmt.Sprintf("任务 %s 未在 %v 内落到 %s", id, timeout, want))
	return last
}

// mustGet 读一条任务行（失败即 Fatal）。
func mustGet(t *testing.T, env *testEnv, id string) *model.TransferTask {
	t.Helper()
	got, err := env.db.Transfers().Get(env.ctx, id)
	if err != nil {
		t.Fatalf("读取任务 %s 失败: %v", id, err)
	}
	return got
}

// TestPauseRunningLandsPaused 在飞任务暂停：落 paused（不是 canceled），不丢断点。
func TestPauseRunningLandsPaused(t *testing.T) {
	env := newEnv(t, func(o *mock.Options) {
		o.Faults = []mock.Fault{{Method: "PutPart", Sleep: 3 * time.Second}}
	})
	src, _ := env.writeFile(t, "pause-running.bin", 9<<20)
	upload := env.newTask(model.TransferUpload, src, "/mock/acc1/pause-running.bin")
	if err := env.e.Submit(env.ctx, upload); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	waitFor(t, 10*time.Second, func() bool {
		got, err := env.db.Transfers().Get(env.ctx, upload.ID)
		return err == nil && got.State == model.TransferRunning && env.e.RunningCount() == 1
	}, "任务未进入 running")

	state, err := env.e.Pause(env.ctx, upload.ID)
	if err != nil {
		t.Fatalf("暂停在飞任务失败: %v", err)
	}
	// 接口立即返回 paused（不等 worker 收尾）。
	if state != model.TransferPaused {
		t.Fatalf("Pause 返回值 = %s，期望 paused", state)
	}

	got := waitState(t, env, upload.ID, model.TransferPaused, 10*time.Second)
	if got.ErrorCode != "" {
		t.Fatalf("暂停态不该带错误码，实际 %q（疑似落成了取消）", got.ErrorCode)
	}
	// 再等一会儿，确认真实终态不是 canceled（worker 收尾是异步的）。
	time.Sleep(300 * time.Millisecond)
	if again := mustGet(t, env, upload.ID); again.State != model.TransferPaused {
		t.Fatalf("暂停态被 worker 覆盖成 %s（暂停被当作取消处理了）", again.State)
	}
	// 暂停后 worker 必须已经腾出：在飞表清空，队列里也不该再有它。
	waitFor(t, 5*time.Second, func() bool { return env.e.RunningCount() == 0 },
		"暂停后 worker 未退出执行（RunningCount 仍 > 0）")
}

// TestPauseQueuedRemovesFromQueue 排队中暂停：摘出内存队列 + 落 paused。
func TestPauseQueuedRemovesFromQueue(t *testing.T) {
	env, _ := newBlockedEnv(t)
	task := queueTask(t, env, "pause-queued.bin")
	waitFor(t, 5*time.Second, func() bool { return env.e.QueueDepth() == 1 },
		"排队任务未进入内存队列")
	depthBefore := env.e.QueueDepth()

	state, err := env.e.Pause(env.ctx, task.ID)
	if err != nil {
		t.Fatalf("暂停排队任务失败: %v", err)
	}
	if state != model.TransferPaused {
		t.Fatalf("Pause 返回值 = %s，期望 paused", state)
	}
	if got := env.e.QueueDepth(); got != depthBefore-1 {
		t.Fatalf("队列深度 = %d，期望 %d（排队任务未被摘出）", got, depthBefore-1)
	}
	if got := waitState(t, env, task.ID, model.TransferPaused, 5*time.Second); got.State != model.TransferPaused {
		t.Fatalf("暂停后状态 = %s", got.State)
	}
	if got := mustGet(t, env, task.ID); got.FinishedAt != 0 {
		t.Fatalf("暂停不该写 finished_at（暂停不是终态），实际 %d", got.FinishedAt)
	}
}

// TestPausePausedIsIdempotent 已暂停再暂停：幂等返回 paused，不报错、不改库。
func TestPausePausedIsIdempotent(t *testing.T) {
	env, _ := newBlockedEnv(t)
	task := queueTask(t, env, "pause-idem.bin")

	first, err := env.e.Pause(env.ctx, task.ID)
	if err != nil || first != model.TransferPaused {
		t.Fatalf("首次暂停 = (%s, %v)，期望 (paused, nil)", first, err)
	}
	second, err := env.e.Pause(env.ctx, task.ID)
	if err != nil {
		t.Fatalf("二次暂停不该报错: %v", err)
	}
	if second != model.TransferPaused {
		t.Fatalf("二次暂停返回值 = %s，期望 paused", second)
	}
	if got := mustGet(t, env, task.ID); got.State != model.TransferPaused {
		t.Fatalf("二次暂停后状态 = %s", got.State)
	}
}

// TestResumeOnlyFromPaused paused → queued 成功；非 paused 一律 SYNC_STATE_INVALID。
func TestResumeOnlyFromPaused(t *testing.T) {
	env, _ := newBlockedEnv(t)
	task := queueTask(t, env, "resume.bin")

	if _, err := env.e.Pause(env.ctx, task.ID); err != nil {
		t.Fatalf("暂停失败: %v", err)
	}
	depthPaused := env.e.QueueDepth()

	state, err := env.e.Resume(env.ctx, task.ID)
	if err != nil {
		t.Fatalf("续跑失败: %v", err)
	}
	if state != model.TransferQueued {
		t.Fatalf("Resume 返回值 = %s，期望 queued", state)
	}
	if got := mustGet(t, env, task.ID); got.State != model.TransferQueued {
		t.Fatalf("续跑后状态 = %s，期望 queued", got.State)
	}
	if got := env.e.QueueDepth(); got != depthPaused+1 {
		t.Fatalf("续跑后队列深度 = %d，期望 %d（未重新入队）", got, depthPaused+1)
	}

	// 已是 queued 再续跑 → 非法状态迁移。
	if _, err := env.e.Resume(env.ctx, task.ID); err == nil {
		t.Fatal("对 queued 任务 Resume 应返回错误")
	} else if code := model.CodeOf(err); code != model.CodeSyncStateInvalid {
		t.Fatalf("对 queued 任务 Resume 的错误码 = %s，期望 SYNC_STATE_INVALID", code)
	}
}

// TestRetryResetsAttemptAndKeepsBitmap Retry 重置 attempt / 清 next_retry_at 与错误码，
// 且分片位图原样保留（续传的前提）。
func TestRetryResetsAttemptAndKeepsBitmap(t *testing.T) {
	env, _ := newBlockedEnv(t)
	bitmap := []byte{0b0000_0011}
	failed := seedFailedTask(t, env, "retry-one", "acc1", model.CodeNetTimeout, bitmap)

	depthBefore := env.e.QueueDepth()
	state, err := env.e.Retry(env.ctx, failed.ID)
	if err != nil {
		t.Fatalf("重试失败: %v", err)
	}
	if state != model.TransferQueued {
		t.Fatalf("Retry 返回值 = %s，期望 queued", state)
	}
	if got := env.e.QueueDepth(); got != depthBefore+1 {
		t.Fatalf("重试后队列深度 = %d，期望 %d（未重新入队）", got, depthBefore+1)
	}

	got := mustGet(t, env, failed.ID)
	if got.State != model.TransferQueued {
		t.Fatalf("重试后状态 = %s，期望 queued", got.State)
	}
	if got.Attempt != 0 {
		t.Fatalf("重试后 attempt = %d，期望 0（retry_count 未重置）", got.Attempt)
	}
	if got.NextRetryAt != nil {
		t.Fatalf("重试后 next_retry_at 应清空，实际 %d", *got.NextRetryAt)
	}
	if got.ErrorCode != "" || got.ErrorDetail != "" {
		t.Fatalf("重试后错误信息应清空，实际 code=%q detail=%q", got.ErrorCode, got.ErrorDetail)
	}
	if !bytes.Equal(got.ChunkBitmap, bitmap) {
		t.Fatalf("重试后位图 = %v，期望 %v（位图丢了就不能续传）", got.ChunkBitmap, bitmap)
	}
	if got.UploadedBytes != failed.UploadedBytes {
		t.Fatalf("重试后 uploaded_bytes = %d，期望 %d", got.UploadedBytes, failed.UploadedBytes)
	}
	if got.RemoteSession != failed.RemoteSession {
		t.Fatalf("重试后远端会话 = %q，期望 %q", got.RemoteSession, failed.RemoteSession)
	}
}

// TestRetryAllFiltersByAccountAndCode 批量重试：账号 + 错误码双过滤，单条互不影响。
func TestRetryAllFiltersByAccountAndCode(t *testing.T) {
	env, _ := newBlockedEnv(t)
	if err := env.db.Accounts().Create(env.ctx,
		&model.Account{ID: "acc2", DriveID: "mock", Alias: "acc2"}); err != nil {
		t.Fatalf("创建第二账号失败: %v", err)
	}
	bitmap := []byte{0b0000_0001}
	seedFailedTask(t, env, "f-acc1-timeout", "acc1", model.CodeNetTimeout, bitmap)
	seedFailedTask(t, env, "f-acc1-auth", "acc1", model.CodeAuthFailed, bitmap)
	seedFailedTask(t, env, "f-acc2-timeout", "acc2", model.CodeNetTimeout, bitmap)

	// ① 账号 + 错误码：只命中 acc1 的 NET_TIMEOUT。
	n, err := env.e.RetryAll(env.ctx, "acc1", string(model.CodeNetTimeout))
	if err != nil {
		t.Fatalf("RetryAll 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("RetryAll(acc1, NET_TIMEOUT) 重试条数 = %d，期望 1", n)
	}
	if got := mustGet(t, env, "f-acc1-timeout"); got.State != model.TransferQueued || got.Attempt != 0 {
		t.Fatalf("命中任务未重试：state=%s attempt=%d", got.State, got.Attempt)
	}
	if got := mustGet(t, env, "f-acc1-auth"); got.State != model.TransferFailed {
		t.Fatalf("错误码不匹配的任务被误重试：state=%s", got.State)
	}
	if got := mustGet(t, env, "f-acc2-timeout"); got.State != model.TransferFailed {
		t.Fatalf("账号不匹配的任务被误重试：state=%s", got.State)
	}

	// ② 只按错误码（跨账号）：命中 acc2 的 NET_TIMEOUT。
	n, err = env.e.RetryAll(env.ctx, "", string(model.CodeNetTimeout))
	if err != nil {
		t.Fatalf("RetryAll 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("RetryAll(\"\", NET_TIMEOUT) 重试条数 = %d，期望 1", n)
	}
	if got := mustGet(t, env, "f-acc2-timeout"); got.State != model.TransferQueued {
		t.Fatalf("跨账号命中任务未重试：state=%s", got.State)
	}

	// ③ 只按账号：命中剩下的 acc1 AUTH_FAILED。
	n, err = env.e.RetryAll(env.ctx, "acc1", "")
	if err != nil {
		t.Fatalf("RetryAll 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("RetryAll(acc1, \"\") 重试条数 = %d，期望 1", n)
	}
	if got := mustGet(t, env, "f-acc1-auth"); got.State != model.TransferQueued {
		t.Fatalf("账号命中任务未重试：state=%s", got.State)
	}

	// ④ 无可重试任务：返回 0，不报错。
	if n, err := env.e.RetryAll(env.ctx, "acc1", ""); err != nil || n != 0 {
		t.Fatalf("无失败任务时 RetryAll = (%d, %v)，期望 (0, nil)", n, err)
	}
	// 队列里应有 3 条（三次成功重试），且没有重复入队。
	if got := env.e.QueueDepth(); got != 3 {
		t.Fatalf("批量重试后队列深度 = %d，期望 3（入队次数不符，疑似重复入队）", got)
	}
}

// TestRetryAllSkipsTerminalTasks 只捞 failed：扫描窗口内已变成终态的行不会被改坏。
func TestRetryAllSkipsTerminalTasks(t *testing.T) {
	env, _ := newBlockedEnv(t)
	bitmap := []byte{0b0000_0001}
	seedFailedTask(t, env, "race-done", "acc1", model.CodeNetTimeout, bitmap)
	seedFailedTask(t, env, "race-ok", "acc1", model.CodeNetTimeout, bitmap)

	// 先把 race-done 落成终态：模拟"用户在 RetryAll 之前刚点了取消/任务已完成"，
	// RetryAll 的 List(States=[failed]) 不应再捞到它。
	if err := env.db.Transfers().SetState(env.ctx, "race-done", model.TransferDone, "", "", time.Now().UnixMilli()); err != nil {
		t.Fatalf("造终态失败: %v", err)
	}

	n, err := env.e.RetryAll(env.ctx, "acc1", "")
	if err != nil {
		t.Fatalf("RetryAll 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("重试条数 = %d，期望 1（只应重试仍是 failed 的那条）", n)
	}
	if got := mustGet(t, env, "race-ok"); got.State != model.TransferQueued {
		t.Fatalf("可重试任务未重试：state=%s", got.State)
	}
	if got := mustGet(t, env, "race-done"); got.State != model.TransferDone {
		t.Fatalf("终态任务被改坏：state=%s", got.State)
	}
}

// TestRetryRejectsRunning Retry 只接受 failed/canceled；running 必须被拒。
func TestRetryRejectsRunning(t *testing.T) {
	env, blocker := newBlockedEnv(t)
	if _, err := env.e.Retry(env.ctx, blocker.ID); err == nil {
		t.Fatal("对 running 任务 Retry 应返回错误")
	} else if code := model.CodeOf(err); code != model.CodeSyncStateInvalid {
		t.Fatalf("对 running 任务 Retry 的错误码 = %s，期望 SYNC_STATE_INVALID", code)
	}
	if got := mustGet(t, env, blocker.ID); got.State != model.TransferRunning {
		t.Fatalf("被拒的 Retry 不得改状态，实际 %s", got.State)
	}
}

// TestPauseNotFound 任务不存在：错误原样上抛（调用方据 store.ErrTransferNotFound 回 404）。
func TestPauseNotFound(t *testing.T) {
	env, _ := newBlockedEnv(t)
	if _, err := env.e.Pause(env.ctx, "no-such-task"); !isNotFound(err) {
		t.Fatalf("暂停不存在的任务应返回 ErrTransferNotFound，实际 %v", err)
	}
	if _, err := env.e.Resume(env.ctx, "no-such-task"); !isNotFound(err) {
		t.Fatalf("续跑不存在的任务应返回 ErrTransferNotFound，实际 %v", err)
	}
	if _, err := env.e.Retry(env.ctx, "no-such-task"); !isNotFound(err) {
		t.Fatalf("重试不存在的任务应返回 ErrTransferNotFound，实际 %v", err)
	}
}

// TestEndedTaskPauseRejected 已结束（done/canceled）的任务不可暂停。
func TestEndedTaskPauseRejected(t *testing.T) {
	env, _ := newBlockedEnv(t)
	task := queueTask(t, env, "ended.bin")
	if err := env.db.Transfers().SetState(env.ctx, task.ID, model.TransferDone, "", "",
		time.Now().UnixMilli()); err != nil {
		t.Fatalf("造终态失败: %v", err)
	}
	if _, err := env.e.Pause(env.ctx, task.ID); err == nil {
		t.Fatal("对 done 任务暂停应返回错误")
	} else if code := model.CodeOf(err); code != model.CodeSyncStateInvalid {
		t.Fatalf("对 done 任务暂停的错误码 = %s，期望 SYNC_STATE_INVALID", code)
	}
}

// isNotFound 判断错误是否包裹了 store.ErrTransferNotFound。
func isNotFound(err error) bool {
	return errors.Is(err, store.ErrTransferNotFound)
}

// TestPauseDuringBackoffLandsPaused 暂停落在"失败退避等待"窗口里：
// 退避等待被打断时 applyDecision 是静默返回的，若不补收尾，行会永远停在
// running——接口说 paused、库里还是 running，用户看到的任务一直在转。
func TestPauseDuringBackoffLandsPaused(t *testing.T) {
	env := newEnv(t, func(o *mock.Options) {
		o.Faults = []mock.Fault{{
			Method: "PutPart", OnCall: 1, Code: model.CodeNetTimeout,
			RetryAfter: 3 * time.Second, // 让第 1 次失败后进入 3s 退避窗口
		}}
	})
	src, _ := env.writeFile(t, "pause-backoff.bin", 9<<20)
	upload := env.newTask(model.TransferUpload, src, "/mock/acc1/pause-backoff.bin")
	if err := env.e.Submit(env.ctx, upload); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	// 等"第 1 片失败已注入"（此后进入 3s 退避），此时任务仍是 running。
	waitFor(t, 10*time.Second, func() bool {
		got, err := env.db.Transfers().Get(env.ctx, upload.ID)
		return err == nil && got.State == model.TransferRunning && env.m.CallCount("PutPart") >= 1
	}, "任务未按预期进入退避窗口")
	time.Sleep(100 * time.Millisecond) // 确保已进入 sleepCtx

	if state, err := env.e.Pause(env.ctx, upload.ID); err != nil || state != model.TransferPaused {
		t.Fatalf("退避中暂停 = (%s, %v)，期望 (paused, nil)", state, err)
	}
	if got := waitState(t, env, upload.ID, model.TransferPaused, 5*time.Second); got.State != model.TransferPaused {
		t.Fatalf("退避中暂停后状态 = %s，期望 paused（幽灵 running 未修复）", got.State)
	}
	// 位图/会话必须保留（暂停 = 可续传）。
	if got := mustGet(t, env, upload.ID); got.FinishedAt != 0 {
		t.Fatalf("暂停不该写 finished_at，实际 %d", got.FinishedAt)
	}
}
