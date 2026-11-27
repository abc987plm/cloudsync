// 本文件实现任务级控制面：暂停 / 续跑 / 重试 / 批量重试。
//
// 四个方法都是"状态机 + 内存队列 + 在飞任务"三者的协同，且都必须返回
// **落库后的状态**（openapi 的 `POST /transfers/{taskId}/{pause|resume|retry}`
// 回 `data = {state}`），所以返回值一律取自本次写库的目标态，而不是再查一次库：
// 单线程引擎里"刚写进去的值"就是答案，多读一次只会引入"读到的已被别人改"的歧义。
//
// 状态机（越界一律 SYNC_STATE_INVALID → API 层 409）：
//
//	Pause    queued、running（paused 幂等） → paused
//	Resume   paused                          → queued
//	Retry    failed、canceled                → queued
//	RetryAll failed（可按账号/错误码过滤）   → queued
//
// 暂停与取消的差别：取消落终态 canceled 并写 finished_at（任务结束，位图不再有意义）；
// 暂停落 paused、finished_at 置 0，并**保留分片位图、已传字节与远端会话**——
// 这三样就是"续传"的全部依据，续跑时 runUpload/runDownload 照旧走断点续传。
//
// 一致性边界（写进契约注释用）：Pause 对**在飞任务**是"先返回、worker 后落库"。
// 返回值 paused 是引擎的执行意图，落库由 worker 在中断后完成，正常情况下
// 在毫秒级内一致；极端情况下（worker 恰在最后一个分片的收尾指令里）可能先落成
// done/failed，此时以库里状态为准（UI 轮询会立刻纠正）。队列中的任务则是
// Pause 自己写库，返回时已一致。

package transport

import (
	"context"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// retryAllLimit 是 RetryAll 单次扫描上限（与 Start 装载队列的上限一致）。
const retryAllLimit = 1000

// Pause 暂停任务：在飞任务取消执行但落 paused 态（保留分片位图/远端会话）；
// 排队任务直接摘出队列并落 paused。已暂停幂等返回；已结束返回 SYS_INVALID_STATE。
//
// 对在飞任务**不等待 worker 收尾**：接口立刻返回 paused，落库由 worker 在中断后
// 完成（见 finishInterrupted）。等 worker 会把接口拖到"当前分片传完"（可能几十秒），
// 而用户点暂停后看到的第一个反馈不该是转圈。
func (e *Engine) Pause(ctx context.Context, id string) (model.TransferState, error) {
	// ① 在飞任务：登记暂停意图 → 取消 ctx → 立即返回。
	if e.interruptForPause(id) {
		return model.TransferPaused, nil
	}

	// ② 排队中 / 尚未开始：先摘队列（幂等），再校验状态，最后落库。
	e.q.remove(id)
	task, err := e.opts.Store.Transfers().Get(ctx, id)
	if err != nil {
		// 不存在原样返回（API 层按 store.ErrTransferNotFound 映射 404）。
		return "", err
	}
	switch task.State {
	case model.TransferPaused:
		// 幂等：重复暂停不报错，也不重写库。
		return model.TransferPaused, nil
	case model.TransferQueued, model.TransferRunning:
		// 允许的来源态（running 落到这里只可能是库里是 running 但内存无在飞
		// 条目——重启前的幽灵行或别的进程留下的行，按暂停处理比留 running 安全）。
	default:
		return "", model.E(model.CodeSyncStateInvalid,
			"任务已结束（%s），无法暂停", task.State)
	}

	if err := e.opts.Store.Transfers().SetState(ctx, id, model.TransferPaused,
		"", "", 0); err != nil {
		return "", err
	}

	// ③ 写库期间任务可能刚好被 worker 取走（q.pop 之后、MarkRunning 之前）：
	// 再查一次在飞表，命中就补一次"暂停意图 + 取消"，让它的收尾落 paused。
	// （MarkRunning 的守卫已收紧为 state='queued'，所以它抢不回 running。）
	if e.interruptForPause(id) {
		return model.TransferPaused, nil
	}

	e.emit(Event{Kind: EventPaused, TaskID: id})
	return model.TransferPaused, nil
}

// interruptForPause 若任务正在执行，则登记暂停意图并取消其 ctx；返回是否命中。
//
// 关键顺序：**先登记意图、再 cancel**（且"查在飞表 + 登记"在同一次加锁内完成）。
// 反过来会给 worker 一个"ctx 已结束、意图还没写"的窗口，那一瞬间的收尾会落成
// canceled。cancel 本身在锁外调用，避免持锁执行外部函数。
func (e *Engine) interruptForPause(id string) bool {
	e.mu.Lock()
	cancel, ok := e.running[id]
	if !ok || cancel == nil {
		e.mu.Unlock()
		return false
	}
	e.pausing[id] = true
	e.mu.Unlock()
	cancel()
	return true
}

// Resume 续跑：仅 paused → queued 并重新入队。
//
// 不动进度字段（位图/已传字节/会话）：它们正是"从哪儿接着传"的依据。
func (e *Engine) Resume(ctx context.Context, id string) (model.TransferState, error) {
	task, err := e.opts.Store.Transfers().Get(ctx, id)
	if err != nil {
		return "", err
	}
	if task.State != model.TransferPaused {
		return "", model.E(model.CodeSyncStateInvalid,
			"任务当前状态为 %s，只有已暂停的任务可以续跑", task.State)
	}
	// 先摘掉可能残留的队列 ID（暂停是从队列里摘出去的，这里只是防御），
	// 再落库、再入队——顺序保证"库里是 queued"时队列里一定已经有它。
	e.q.remove(id)
	if err := e.opts.Store.Transfers().SetState(ctx, id, model.TransferQueued,
		"", "", 0); err != nil {
		return "", err
	}
	e.q.push(id)
	e.emit(Event{Kind: EventQueued, TaskID: id, Total: task.Size})
	return model.TransferQueued, nil
}

// Retry 重试：仅 failed → 重置 attempt=0、清 next_retry_at 与 error_code/detail，
// 落 queued 并重新入队（分片位图保留，续传生效）。
//
// canceled 也允许重试：用户"取消错了"不该逼用户重新拖一次文件，
// 而取消时位图与会话同样没被清掉，重试即续传。
func (e *Engine) Retry(ctx context.Context, id string) (model.TransferState, error) {
	task, err := e.opts.Store.Transfers().Get(ctx, id)
	if err != nil {
		return "", err
	}
	switch task.State {
	case model.TransferFailed, model.TransferCanceled:
		// 允许的来源态。
	default:
		return "", model.E(model.CodeSyncStateInvalid,
			"任务当前状态为 %s，只有失败或已取消的任务可以重试", task.State)
	}

	// 顺序不能反：SaveProgress 写 attempt/next_retry_at，SetState 不动这两列。
	// 若先 SetState(queued) 再 SaveProgress(attempt=0)，这段时间里别的读者
	// （如 RetryAll 的扫描、UI 轮询）可能看到"queued 但 attempt 还是旧值"；
	// 更糟的是若 SaveProgress 传旧 attempt 会把重置结果写回去。
	if err := e.opts.Store.Transfers().SaveProgress(ctx, id, task.UploadedBytes,
		task.ChunkBitmap, task.RemoteSession, 0, nil); err != nil {
		return "", err
	}
	e.q.remove(id)
	if err := e.opts.Store.Transfers().SetState(ctx, id, model.TransferQueued,
		"", "", 0); err != nil {
		return "", err
	}
	e.q.push(id)
	e.addStat(func(s *Stats) { s.Retried++ })
	e.emit(Event{Kind: EventQueued, TaskID: id, Total: task.Size})
	return model.TransferQueued, nil
}

// RetryAll 批量重试失败任务（accountID/errorCode 空串 = 不过滤），返回成功重试条数。
//
// 单条失败不中断：批量操作的价值在于"能成的都成"，一条坏行不该让其余 999 条
// 白等一次用户点击。失败原因记 Warn 日志，条数由返回值体现（成功数 ≤ 命中数）。
func (e *Engine) RetryAll(ctx context.Context, accountID, errorCode string) (int, error) {
	tasks, err := e.opts.Store.Transfers().List(ctx, store.TransferQuery{
		AccountID: accountID,
		States:    []model.TransferState{model.TransferFailed},
		Limit:     retryAllLimit,
	})
	if err != nil {
		return 0, err
	}
	retried := 0
	for i := range tasks {
		// store 只有账号/状态过滤，错误码在内存里筛（失败任务通常不多，
		// 为它加一个索引列不值得）。
		if errorCode != "" && tasks[i].ErrorCode != errorCode {
			continue
		}
		if _, rerr := e.Retry(ctx, tasks[i].ID); rerr != nil {
			e.opts.Logger.Warn("transport.retry_all_item_failed",
				"id", tasks[i].ID, "err", rerr.Error())
			continue
		}
		retried++
	}
	return retried, nil
}
