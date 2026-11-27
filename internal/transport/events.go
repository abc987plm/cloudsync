// 本文件定义引擎对外的事件模型（T-08 events.go，SDD §11.4 任务队列的事件面）。
//
// 事件是"通知"不是"真相"：通道满时进度事件会被丢弃，任务的真实状态
// 始终以 transfer_tasks 表为准（UI 轮询兜底，事件只做加速）。这个取舍
// 换来的是 emit 永不阻塞 worker——引擎宁可少报进度也不停摆。

package transport

import (
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// EventKind 是事件种类。
type EventKind string

// 事件种类枚举（与 openapi TransferEvent.kind 对齐）。
const (
	// EventQueued 任务已入队。
	EventQueued EventKind = "queued"
	// EventStarted 任务开始执行。
	EventStarted EventKind = "started"
	// EventProgress 进度更新（≥500ms 节流）。
	EventProgress EventKind = "progress"
	// EventRetry 一次失败后将重试。
	EventRetry EventKind = "retry"
	// EventDone 任务成功完成。
	EventDone EventKind = "done"
	// EventFailed 任务终态失败。
	EventFailed EventKind = "failed"
	// EventCanceled 任务被取消。
	EventCanceled EventKind = "canceled"
	// EventPaused 任务被暂停（保留断点，可续跑）。
	//
	// 与 EventCanceled 的区别：paused 之后任务还可以回到 queued（Resume/Retry），
	// canceled 是"用户不想再要这个任务了"。载荷 shape 与其它事件一致
	// （openapi `/events` 的 kind 是开放取值，新增种类不需要改契约结构）。
	EventPaused EventKind = "paused"
)

// Event 是引擎发出的一条事件。
type Event struct {
	// Kind 是事件种类（必填）。
	Kind EventKind `json:"kind"`
	// TaskID 是任务 ID。
	TaskID string `json:"taskId"`
	// Attempt 是第几次尝试（1 基）。
	Attempt int `json:"attempt,omitempty"`
	// Total 是文件总字节数（进度条分母）。
	Total int64 `json:"total,omitempty"`
	// Bytes 是已完成字节数（进度条分子；EventDone 时等于 Total）。
	Bytes int64 `json:"bytes,omitempty"`
	// Code 是失败/取消时的错误码。
	Code model.Code `json:"code,omitempty"`
	// Detail 是失败/取消时的可读说明。
	Detail string `json:"detail,omitempty"`
	// Delay 是 EventRetry 的建议等待时长（不进 JSON，序列化无意义）。
	Delay time.Duration `json:"-"`
	// At 是事件时间（emit 时补零值）。
	At time.Time `json:"at"`
}

// progressTracker 是进度节流器：保证同一任务的进度事件间隔不小于 ProgressTick。
//
// 上传与下载共用；驱动侧回调不保证频率（可能每 4MB 一次，也可能每 32KB 一次），
// 节流必须在引擎侧做，否则 500MB 文件会产生上万条事件把通道打满。
type progressTracker struct {
	e        *Engine
	taskID   string
	total    int64
	lastAt   time.Time
	lastSent int64
}

// progressTracker 创建节流器。
func (e *Engine) progressTracker(taskID string, total int64) *progressTracker {
	return &progressTracker{e: e, taskID: taskID, total: total, lastAt: time.Time{}}
}

// update 上报当前完成字节数（不足节流间隔时静默丢弃）。
func (p *progressTracker) update(done int64) {
	now := p.e.now()
	if !now.After(p.lastAt.Add(p.e.opts.ProgressTick - 1)) {
		return
	}
	p.lastAt = now
	p.lastSent = done
	p.e.emit(Event{Kind: EventProgress, TaskID: p.taskID, Bytes: done, Total: p.total})
}

// flush 强制发一条最终进度（完成/失败时调用，保证 UI 收尾数字不缺）。
func (p *progressTracker) flush(done int64) {
	p.e.emit(Event{Kind: EventProgress, TaskID: p.taskID, Bytes: done, Total: p.total})
}
