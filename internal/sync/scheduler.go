// SPDX-License-Identifier: AGPL-3.0-or-later
// scheduler.go —— 同步盘周期对账（P0 十轮 Bug 2 修复）。
//
// 此前 PollIntervalSec 只是配置字段：没有任何组件起 ticker 调 Reconcile，
// 云端新建目录永远不会被本地感知（用户实测"云盘新建文件夹本地不出现"）。
// 本组件按每个同步盘自己的 PollInterval 周期跑全树对账（云端变化收敛的
// 唯一通道；本地变化另有 USN 实时通道），失败不静默（WARN）、成功打周期
// 记录（sync.reconcile.periodic，含耗时/条目数/任务数）。
package sync

import (
	"context"
	"log/slog"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// RootReconciler 是周期调度的对账执行面（*Reconciler 满足；测试注入 fake）。
type RootReconciler interface {
	Run(ctx context.Context, rootID string, mode Mode) (*Report, error)
}

// SchedulerOptions 是周期对账调度参数。
type SchedulerOptions struct {
	// Store 提供同步盘清单（必填，仅消费 SyncRoots）。
	Store store.Store
	// Factory 每次 tick 构造对账器（复用请求路径的装配：驱动 List/提交器/占位）。
	Factory func(ctx context.Context) (RootReconciler, error)
	// Logger 日志器（nil = slog.Default）。
	Logger *slog.Logger
	// Now 可注入时钟（测试用）。
	Now func() time.Time
	// Tick 是调度检查间隔（0 = 1s）。
	Tick time.Duration
}

// Scheduler 是周期对账调度器（单 goroutine，进程生命周期内常驻）。
type Scheduler struct {
	opts    SchedulerOptions
	lastRun map[string]time.Time
}

// NewScheduler 构造调度器。
func NewScheduler(opts SchedulerOptions) *Scheduler {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Tick <= 0 {
		opts.Tick = time.Second
	}
	return &Scheduler{opts: opts, lastRun: map[string]time.Time{}}
}

// Run 阻塞运行直到 ctx 取消（app Start 内起 goroutine 调用）。
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.opts.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.TickOnce(ctx)
		}
	}
}

// TickOnce 执行一次到期检查（导出供测试驱动）。
func (s *Scheduler) TickOnce(ctx context.Context) {
	if s.opts.Store == nil || s.opts.Factory == nil {
		return
	}
	roots, err := s.opts.Store.SyncRoots().List(ctx)
	if err != nil {
		s.opts.Logger.WarnContext(ctx, "sync.reconcile.periodic_list_failed", "err", err.Error())
		return
	}
	now := s.opts.Now()
	for i := range roots {
		root := &roots[i]
		// 仅活跃同步盘参与（暂停/错误/禁用由用户或状态机决定）。
		if root.State != model.SyncRootActive {
			continue
		}
		interval := time.Duration(root.PollInterval) * time.Second
		if root.PollInterval <= 0 {
			interval = time.Duration(model.DefaultPollIntervalSec) * time.Second
		}
		if last, ok := s.lastRun[root.ID]; ok && now.Sub(last) < interval {
			continue
		}
		s.lastRun[root.ID] = now
		s.reconcileOne(ctx, root, now)
	}
}

// reconcileOne 跑一个同步盘的全树对账（云端变化收敛通道）。
func (s *Scheduler) reconcileOne(ctx context.Context, root *model.SyncRoot, now time.Time) {
	rec, err := s.opts.Factory(ctx)
	if err != nil {
		s.opts.Logger.WarnContext(ctx, "sync.reconcile.periodic_init_failed",
			"root", root.ID, "err", err.Error())
		return
	}
	start := now
	rep, rerr := rec.Run(ctx, root.ID, ModeFull)
	if rerr != nil {
		// 失败不静默：周期对账失败 = 云端变化不再收敛，必须可见。
		s.opts.Logger.WarnContext(ctx, "sync.reconcile.periodic_failed",
			"root", root.ID, "err", rerr.Error())
		return
	}
	if rep == nil {
		return
	}
	s.opts.Logger.InfoContext(ctx, "sync.reconcile.periodic",
		"root", root.ID,
		"duration_ms", s.opts.Now().Sub(start).Milliseconds(),
		"only_local", rep.OnlyLocal,
		"only_cloud", rep.OnlyCloud,
		"both_differ", rep.BothDiffer,
		"both_same", rep.BothSame,
		"conflict", rep.Conflict,
		"tasks", rep.TasksSubmitted,
		"errors", rep.Errors,
		"list_requests", rep.ListRequests)
}

// Interval 返回调度检查间隔（诊断用）。
func (s *Scheduler) Interval() time.Duration { return s.opts.Tick }
