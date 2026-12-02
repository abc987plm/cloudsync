// SPDX-License-Identifier: AGPL-3.0-or-later
// task.go —— 回源任务的公共类型（M3 T-20，SDD §4.1 时序）。
package hydrate

import (
	"context"
	"sync"

	"github.com/cloudsync/drive/internal/model"
)

// Mode 是水合路径标识（探测唯一入口 PlaceholderController.Effective 注入）。
type Mode string

const (
	ModeNative Mode = "native_cfapi"
	ModeL1     Mode = "l1_intercept"
)

// TaskState 是任务状态机。
type TaskState string

const (
	TaskQueued   TaskState = "queued"
	TaskRunning  TaskState = "running"
	TaskDone     TaskState = "done"
	TaskFailed   TaskState = "failed"
	TaskCanceled TaskState = "canceled"
)

// ByteRange 是区间水合的半开区间 [Start, Start+Length)。
type ByteRange = model.ByteRange

// Task 是一次回源任务的运行态；并发安全，Wait 可被多个读者同时调用。
type Task struct {
	KeyHash      string
	Path         string
	State        TaskState
	Mode         Mode
	Size         int64
	Progress     int64
	Err          error
	StartedAtMs  int64
	FinishedAtMs int64

	mu   sync.RWMutex
	done chan struct{}
}

// newTask 构造排队中任务。
func newTask(keyHash, path string, size int64, mode Mode, nowMs int64) *Task {
	return &Task{
		KeyHash: keyHash, Path: path, Size: size, Mode: mode,
		State: TaskQueued, StartedAtMs: nowMs, done: make(chan struct{}),
	}
}

// TaskSnapshot 是不含锁的任务状态副本（供 handler/UI 序列化）。
type TaskSnapshot struct {
	KeyHash      string
	Path         string
	State        TaskState
	Mode         Mode
	Size         int64
	Progress     int64
	Err          error
	StartedAtMs  int64
	FinishedAtMs int64
}

// Snapshot 返回任务状态副本（避免调用方读到写入中的字段）。
func (t *Task) Snapshot() TaskSnapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return TaskSnapshot{
		KeyHash: t.KeyHash, Path: t.Path, State: t.State, Mode: t.Mode,
		Size: t.Size, Progress: t.Progress, Err: t.Err,
		StartedAtMs: t.StartedAtMs, FinishedAtMs: t.FinishedAtMs,
	}
}

func (t *Task) markRunning(nowMs int64) {
	t.mu.Lock()
	t.State = TaskRunning
	t.StartedAtMs = nowMs
	t.mu.Unlock()
}

func (t *Task) setProgress(done int64) {
	t.mu.Lock()
	if done > t.Progress {
		t.Progress = done
	}
	t.mu.Unlock()
}

func (t *Task) finish(state TaskState, err error, nowMs int64) {
	t.mu.Lock()
	t.State = state
	t.Err = err
	t.FinishedAtMs = nowMs
	t.mu.Unlock()
	close(t.done)
}

// Wait 等待任务完成；ctx 取消时提前返回 ctx.Err()。
func (t *Task) Wait(ctx context.Context) error {
	select {
	case <-t.done:
		t.mu.RLock()
		defer t.mu.RUnlock()
		return t.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EngineResolver 由 app.PlaceholderController 实现；hydrate 绝不自行探测 CfAPI。
type EngineResolver interface {
	Effective() string // "cfapi" | "l1" | "winfsp_junction"
}

// HydrateRequest 是一次回源请求；Path 由调用方统一为虚拟路径或本地绝对路径。
type HydrateRequest struct {
	Path        string
	AccountID   string
	CloudID     string
	Version     string
	Size        int64
	Range       *ByteRange // 原生渐进水合；L1 忽略（整文件）
	ProcessID   uint32
	ProcessName string
	Critical    bool // 用户显式打开 → cache.ReserveOpts.Critical
	// CloudPath 是下载用的云端路径；零值时按 Path/AccountID 兜底构造。
	CloudPath model.CloudPath
}
