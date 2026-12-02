// SPDX-License-Identifier: AGPL-3.0-or-later
// open_gate.go —— L1 稀疏占位文件的打开拦截与手动下载（M3 T-20 ② / FR-43-L1）。
//
// 已知边界（SDD:547/513、§9-Q5 主理人裁决）：本实现是 Shell/托盘可触达的
// 打开路径 + 短暂独占句柄，纯 Go 无法拦截任意进程的 CreateFile；非 Shell 直读
// 不受此闸门控制，不能宣称"全覆盖"。闸门拒绝时返回明确错误，绝不返回全 0 数据。
package l1

import (
	"context"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/winapi"
)

// GateEvent 是一次拦截的可观测打点（测试断言提示时序、P95 用）。
type GateEvent struct {
	Kind       string // prompt | suppressed | hydrate_started | ready | failed
	Path       string
	Process    string
	AtMs       int64
	DurationMs int64
}

// Hydrator 是 OpenGate 所需的最小回源面（生产 = *hydrate.Manager）。
type Hydrator interface {
	Hydrate(ctx context.Context, req hydrate.HydrateRequest) (*hydrate.Task, error)
}

// OpenGate 配置与运行态。
type OpenGate struct {
	Hydrator Hydrator
	Gate     *hydrate.Gate
	Notifier *notify.Notifier

	// HydrationWait 是等待回源完成的预算；0 用 30s。
	// 注："1GB ≤5s 可读"是原生渐进水合的真机判据，L1 整文件回源不做此承诺。
	HydrationWait time.Duration

	// 注入点（生产保持 nil）：ProcessName 替进程名查询，Exclusive 替独占句柄，Now 用于打点。
	ProcessName func(pid uint32) (string, error)
	Exclusive   func(path string) (func() error, error)
	Now         func() int64

	mu     sync.Mutex
	events []GateEvent
}

// Events 返回事件打点副本（空时返回空切片而非 nil）。
func (g *OpenGate) Events() []GateEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]GateEvent, 0, len(g.events))
	return append(out, g.events...)
}

func (g *OpenGate) nowMs() int64 {
	if g != nil && g.Now != nil {
		return g.Now()
	}
	return time.Now().UnixMilli()
}

func (g *OpenGate) record(kind, path, process string, startMs int64) {
	g.mu.Lock()
	at := g.nowMs()
	g.events = append(g.events, GateEvent{
		Kind: kind, Path: path, Process: process, AtMs: at, DurationMs: at - startMs,
	})
	g.mu.Unlock()
}

func (g *OpenGate) notify(kind, path string, err error) {
	if g.Notifier == nil {
		return
	}
	body := "文件 " + path
	if err != nil {
		body += "：" + err.Error()
	}
	g.Notifier.Emit(context.Background(), notify.Event{
		Kind: kind, Title: map[string]string{
			"hydrate_prompt": "正在下载云文件",
			"hydrate_ready":  "文件已就绪，请重新打开",
			"hydrate_failed": "文件打开失败",
		}[kind],
		Body: body, Data: map[string]any{"path": path}, At: g.nowMs(),
	})
}

// Open 处理一次打开请求：判进程 → 闸门 → 独占 → 立即提示 → 回源 → 释放 → 可重开。
// 返回 nil 表示回源完成，调用方应重新打开读取真实内容；错误时绝不产生全 0 数据。
func (g *OpenGate) Open(ctx context.Context, path string, pid uint32, req hydrate.HydrateRequest) error {
	startMs := g.nowMs()
	if g.Hydrator == nil {
		return model.E(model.CodeSysInvalidState, "回源管理器未装配")
	}
	nameOf := g.ProcessName
	if nameOf == nil {
		nameOf = winapi.ProcessNameOf
	}
	process, pErr := nameOf(pid)
	if pErr != nil {
		process = "" // 未知进程按非白名单处理
	}
	req.Path = path
	req.ProcessID = pid
	req.ProcessName = process
	req.Critical = true // 用户显式打开

	// ① 闸门：命中黑名单/超限时明确失败，绝不返回全 0。
	if g.Gate != nil {
		if err := g.Gate.Allow(req); err != nil {
			g.record("suppressed", path, process, startMs)
			g.notify("hydrate_failed", path, err)
			return err
		}
	}

	// ② 短暂独占句柄：阻止他人在水合完成前读到未填充内容。
	release, err := g.acquire(path)
	if err != nil {
		g.record("failed", path, process, startMs)
		g.notify("hydrate_failed", path, err)
		return err
	}
	defer func() { _ = release() }()

	// ③ 先提示再回源：双击 → 托盘提示 ≤2s（FR-43-L1 打点口径）。
	g.record("prompt", path, process, startMs)
	g.notify("hydrate_prompt", path, nil)

	wait := g.HydrationWait
	if wait <= 0 {
		wait = 30 * time.Second
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	task, err := g.Hydrator.Hydrate(waitCtx, req)
	if err == nil && task != nil {
		g.record("hydrate_started", path, process, startMs)
		err = task.Wait(waitCtx)
	}
	if err != nil {
		g.record("failed", path, process, startMs)
		g.notify("hydrate_failed", path, err)
		return err
	}

	// ④ 独占句柄由 defer 在返回前释放；随后提示用户可重开读真实内容。
	g.record("ready", path, process, startMs)
	g.notify("hydrate_ready", path, nil)
	return nil
}

// acquire 返回注入的独占实现或 winapi 默认实现。
func (g *OpenGate) acquire(path string) (func() error, error) {
	if g.Exclusive != nil {
		return g.Exclusive(path)
	}
	return winapi.AcquireExclusive(path)
}
