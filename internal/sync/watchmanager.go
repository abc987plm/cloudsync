// SPDX-License-Identifier: AGPL-3.0-or-later
// watchmanager.go —— USN 实时监听装配（P0 十一轮）。
//
// 根因：internal/sync/watcher.go（T-14）与 intake.go（T-12）早已实现，但
// **生产代码从未装配**（全仓 grep NewWatcher/NewIntake 在 app/service 零命中），
// 本地新建/修改/删除只能等 pollInterval（默认 300s）周期对账才发现——用户
// 体感"根本不同步"。本组件把 watcher + intake 按同步盘装配进进程生命周期：
//
//	USN 记录 ─► Intake（归一/抑制/去抖 800ms/稳定判定/配对）─► StateEngine(ChangeSink)
//	                                                              └─► 传输任务（≤2s）
//
// 生命周期：Server.Start 时对所有 active 盘起；新增盘 StartRoot；删除盘
// StopRoot；进程退出 StopAll。USN 打不开（非 NTFS/权限/卷不支持）→ 一次性
// WARN `sync.watch.unavailable` 并跳过该盘（周期对账兜底，不让同步停摆）。
//
// 生命周期所有权（P0 十六轮）：StartRoot 的入参 ctx **不是**运行期上下文。
// 该函数在生产中被 HTTP 请求路径调用（建盘/解绑重绑），请求一返回
// r.Context() 即取消；若监听挂在其上，intake 与 watcher 会在第一毫秒静默
// 退出——本地变更只能等 pollInterval 周期对账（用户实测"放很久不同步"）。
// 因此运行期 runCtx 恒定派生自 context.Background()，停止只由 StopRoot /
// StopAll 控制；非主动退出（reader 永久错误等）打 WARN
// `sync.watch.stopped_unexpectedly` 并摘除运行态，绝不静默。
// 单盘互斥：watcher 溢出对账与周期调度共享 RootLocks，同盘永不并发执行。
package sync

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	localpkg "github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// RootLocks 是同步盘级互斥（周期对账 / watcher 溢出自愈对账共享）。
type RootLocks struct {
	mu   sync.Mutex
	held map[string]bool
}

// NewRootLocks 构造互斥表。
func NewRootLocks() *RootLocks {
	return &RootLocks{held: make(map[string]bool, 4)}
}

// TryLock 尝试占住某同步盘；已被占返回 false（调用方跳过本轮）。
func (l *RootLocks) TryLock(rootID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[rootID] {
		return false
	}
	l.held[rootID] = true
	return true
}

// Unlock 释放占用。
func (l *RootLocks) Unlock(rootID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.held, rootID)
}

// WatchManagerOptions 是实时监听装配参数。
type WatchManagerOptions struct {
	// Store 提供同步盘清单与游标（必填）。
	Store store.Store
	// Sink 是管线出口（生产 = *StateEngine，必填）。
	Sink ChangeSink
	// ReconcileFactory 构造对账器（journal 溢出自愈用；可 nil = 仅靠周期对账）。
	ReconcileFactory func(ctx context.Context) (RootReconciler, error)
	// NewReader 打开目录所在卷的 USN 读取器（生产 = usn.NewReaderForDir）。
	NewReader func(dir string) (RecordSource, io.Closer, error)
	// Locks 与周期调度共享的单盘互斥（nil 则新建）。
	Locks *RootLocks
	// Logger 日志器（nil = slog.Default）。
	Logger *slog.Logger
	// Now 可注入时钟（测试用）。
	Now func() time.Time
	// Debounce / Stable 覆盖 intake 去抖与稳定判定参数（零值取 SDD 默认）。
	Debounce DebounceOptions
	Stable   StableOptions
}

// watchedRoot 是单个同步盘的运行态。
type watchedRoot struct {
	cancel  context.CancelFunc
	closer  io.Closer
	watcher *Watcher
	// stopRequested 标记"停止是 StopRoot/StopAll 主动发起的"（P0 十六轮）。
	// 读写在 WatchManager.mu 保护下：StopRoot 在 cancel 前置 true，运行
	// goroutine 退出时据此区分"正常停止"与"意外死亡"（后者必须告警）。
	stopRequested bool
}

// WatchManager 管理所有同步盘的 USN 监听。
type WatchManager struct {
	opts  WatchManagerOptions
	mu    sync.Mutex
	roots map[string]*watchedRoot
}

// NewWatchManager 构造管理器。
func NewWatchManager(opts WatchManagerOptions) *WatchManager {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Locks == nil {
		opts.Locks = NewRootLocks()
	}
	return &WatchManager{opts: opts, roots: make(map[string]*watchedRoot, 4)}
}

// Start 对全部 active 同步盘启动监听（进程启动时调用）。
func (m *WatchManager) Start(ctx context.Context) {
	if m.opts.Store == nil || m.opts.Sink == nil || m.opts.NewReader == nil {
		m.opts.Logger.Warn("sync.watch.disabled", "reason", "依赖未装配（Store/Sink/NewReader）")
		return
	}
	roots, err := m.opts.Store.SyncRoots().List(ctx)
	if err != nil {
		m.opts.Logger.Warn("sync.watch.list_failed", "err", err.Error())
		return
	}
	for i := range roots {
		m.StartRoot(ctx, &roots[i])
	}
}

// StartRoot 为单个同步盘启动监听（幂等；非 active 盘不监听）。
func (m *WatchManager) StartRoot(ctx context.Context, root *model.SyncRoot) {
	if root == nil || root.State != model.SyncRootActive {
		return
	}
	m.mu.Lock()
	if _, exists := m.roots[root.ID]; exists {
		m.mu.Unlock()
		return // 已在监听
	}
	m.mu.Unlock()

	// FRN 解析（P0 十一轮）：USN 归一化靠"FRN 上溯到同步盘根"，根的 FRN 必须
	// 真实；历史绑定数据 VolumeID/RootFRN 均为 0（绑定时未采集）→ 现算并填充。
	volID := root.VolumeID
	if volID == 0 {
		volID = 1 // Feed 自打卷号（仅要求与 Roots 一致），真实卷身份由 FRN 保证
	}
	rootFRN := root.RootFRN
	if rootFRN == 0 {
		rootFRN = frnOfPath(root.LocalPath)
	}
	if rootFRN == 0 {
		m.opts.Logger.Warn("sync.watch.unavailable",
			"root", root.ID, "path", root.LocalPath,
			"err", "无法获取根目录 FRN（非 NTFS 或权限不足）→ 降级依赖周期对账")
		return
	}
	// 生命周期所有权（P0 十六轮根因）：runCtx 派生自 Background，**不继承**
	// 调用方 ctx——StartRoot 常在 HTTP 请求路径里被调用（建盘/解绑重绑），
	// 请求一返回 r.Context() 即被取消；若监听挂在该 ctx 上，intake 与 watcher
	// 会在第一毫秒静默退出，本地变更只能等 pollInterval 周期对账。
	// 入参 ctx 降级为"启动前一次性 IO 用"；停止只由 StopRoot/StopAll 控制
	// （进程退出走 StopAll，已在 Server.Shutdown 中调用）。
	runCtx, cancel := context.WithCancel(context.Background())
	if ctx != nil && ctx.Err() != nil {
		// 调用方误传了请求/临时 ctx：留痕告警，但不阻止启动（同步不能停）。
		m.opts.Logger.Warn("sync.watch.caller_ctx_canceled",
			"root", root.ID, "msg", "调用方 ctx 已取消；监听改用服务级生命周期继续运行")
	}

	// 索引预热：把既有目录树的 FRN 写入 usn_frn_index（事件上溯需要祖先行；
	// 新建目录/文件的事件行由 intake 自己维护）。后台执行，不阻塞启动；
	// 跟随 runCtx：盘被停止时预热也应放弃（不写已解绑盘的索引）。
	// panic 兜底（P1 十八轮）：预热是后台单次任务，炸了不能带走进程；吞掉后
	// 盘照常监听（只是祖先行要等首条事件后的兜底路径补齐）。
	go logx.Guard("watch_prime_index", m.opts.Logger, func() {
		m.primeIndex(runCtx, root.ID, volID, rootFRN, root.LocalPath)
	})

	reader, closer, err := m.opts.NewReader(root.LocalPath)
	if err != nil {
		// 降级：USN 不可用不影响周期对账（不让同步停摆）。
		cancel()
		m.opts.Logger.Warn("sync.watch.unavailable",
			"root", root.ID, "path", root.LocalPath, "err", err.Error())
		return
	}

	intake, ierr := New(Options{
		Roots:    []RootInfo{{ID: root.ID, VolumeID: volID, RootFRN: rootFRN, LocalPath: root.LocalPath}},
		Sink:     m.opts.Sink,
		Store:    m.opts.Store,
		Now:      m.opts.Now,
		Debounce: m.opts.Debounce,
		Stable:   m.opts.Stable,
	})
	if ierr != nil {
		cancel()
		_ = closer.Close()
		m.opts.Logger.Warn("sync.watch.intake_failed", "root", root.ID, "err", ierr.Error())
		return
	}

	w, werr := NewWatcher(WatcherOptions{
		Reader: reader,
		Intake: intake,
		Reconcile: func(c context.Context) error {
			if m.opts.ReconcileFactory == nil {
				return nil
			}
			if !m.opts.Locks.TryLock(root.ID) {
				m.opts.Logger.Debug("sync.watch.reconcile_skip_busy", "root", root.ID)
				return nil
			}
			defer m.opts.Locks.Unlock(root.ID)
			rec, rerr := m.opts.ReconcileFactory(c)
			if rerr != nil {
				return rerr
			}
			_, rerr = rec.Run(c, root.ID, ModeFull)
			return rerr
		},
		Logger: m.opts.Logger,
	})
	if werr != nil {
		cancel()
		_ = closer.Close()
		m.opts.Logger.Warn("sync.watch.watcher_failed", "root", root.ID, "err", werr.Error())
		return
	}

	wr := &watchedRoot{cancel: cancel, closer: closer, watcher: w}
	m.mu.Lock()
	m.roots[root.ID] = wr
	m.mu.Unlock()

	// panic 兜底（P1 十八轮）：两条循环各自独立兜住——
	//   watch_root   外层：watcher 读卷循环（USN 解析 panic 的直接落点）；
	//   watch_intake 内层：intake 泵（去抖/稳定/配对）。intake 死掉而 watcher
	//   还活着，正是"实时通道已死"的一种（事件照读、但永不上抛），必须独立
	//   兜住并各自留一条 app.goroutine_panic，否则两者互相掩盖。
	go logx.Guard("watch_root", m.opts.Logger, func() {
		// 两条循环：intake 泵（把去抖/稳定后的变更冲给 Sink）+ watcher 读卷。
		go logx.Guard("watch_intake", m.opts.Logger, func() { intake.Run(runCtx, 0) })
		werr := w.Run(runCtx)
		// 退出归因（P0 十六轮）：只有 StopRoot/StopAll 主动取消才是正常停止；
		// 其余退出（reader 永久错误、intake 死亡后 watcher 仍跑等）意味着
		// "实时通道已死"，必须告警并摘除运行态——否则 StartRoot 幂等表里
		// 留一条僵尸记录，解绑重绑也起不来（本地变更只剩周期对账兜底）。
		if m.markStoppedUnexpectedly(root.ID, wr) {
			errText := "nil"
			if werr != nil {
				errText = werr.Error()
			}
			m.opts.Logger.Warn("sync.watch.stopped_unexpectedly",
				"root", root.ID, "path", root.LocalPath, "err", errText,
				"msg", "实时监听意外退出（非 StopRoot/StopAll），已摘除；本地变更改由周期对账兜底")
			cancel()
			if closer != nil {
				_ = closer.Close()
			}
			return
		}
	})
	m.opts.Logger.Info("sync.watch.started", "root", root.ID, "path", root.LocalPath)
}

// markStoppedUnexpectedly 判断本次退出是否为"非主动停止"，是则顺带摘除运行态。
//
// 返回 true 表示：不是 StopRoot/StopAll 发起的（stopRequested=false）且当前
// 表里仍是这条运行态（未被新的一次 StartRoot 覆盖）。整个判定在 m.mu 内完成，
// 与 StopRoot 的置位/删除互斥，不会重复摘除。
func (m *WatchManager) markStoppedUnexpectedly(rootID string, wr *watchedRoot) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if wr.stopRequested {
		return false
	}
	cur, ok := m.roots[rootID]
	if !ok || cur != wr {
		return false
	}
	delete(m.roots, rootID)
	return true
}

// StopRoot 停止单个同步盘的监听（幂等）。
func (m *WatchManager) StopRoot(rootID string) {
	m.mu.Lock()
	wr, ok := m.roots[rootID]
	if ok {
		wr.stopRequested = true // 先置位再 cancel：退出 goroutine 据此判正常停止
	}
	delete(m.roots, rootID)
	m.mu.Unlock()
	if !ok {
		return
	}
	wr.cancel()
	if wr.closer != nil {
		_ = wr.closer.Close()
	}
	m.opts.Logger.Info("sync.watch.stopped", "root", rootID)
}

// StopAll 停止全部监听（进程退出）。
func (m *WatchManager) StopAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.roots))
	for id := range m.roots {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.StopRoot(id)
	}
}

// Watching 返回当前监听的盘数（观测/测试断言）。
func (m *WatchManager) Watching() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.roots)
}

// primeIndex 预热 FRN 索引：遍历目录树（仅目录），写入 (volume, frn, parent, name)。
// 不阻塞监听启动；失败只告警（事件上溯在索引缺行时会丢弃该批，下一轮对账兜底）。
// ctx 跟随同步盘运行态（runCtx）：盘被停止时遍历即中止，不再写已解绑盘的索引。
func (m *WatchManager) primeIndex(ctx context.Context, rootID string, volID, rootFRN uint64,
	localPath string) {
	if m.opts.Store == nil || m.opts.Store.USNIndex() == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	frnByRel := map[string]uint64{"": rootFRN}
	entries := make([]model.USNFrnEntry, 0, 256)
	start := time.Now()
	err := localpkg.Walk(ctx, localPath, localpkg.WalkOptions{
		WithFRN: true,
		Exclude: func(rel string) bool {
			return rel == ".cloudsync-trash" // SDD §9.5 唯一定义点
		},
	}, func(e localpkg.Entry) error {
		if !e.IsDir || e.FRN == 0 {
			return nil
		}
		parentRel := ""
		if i := lastIndexByte(e.RelPath, '/'); i >= 0 {
			parentRel = e.RelPath[:i]
		}
		parentFRN, ok := frnByRel[parentRel]
		if !ok {
			parentFRN = rootFRN
		}
		frnByRel[e.RelPath] = e.FRN
		entries = append(entries, model.USNFrnEntry{
			FRN: e.FRN, VolumeID: volID, ParentFRN: parentFRN,
			Name: e.Name, IsDir: true,
		})
		if len(entries) >= 500 {
			_ = m.opts.Store.USNIndex().Upsert(context.Background(), entries)
			entries = entries[:0]
		}
		return nil
	})
	if len(entries) > 0 && ctx.Err() == nil {
		_ = m.opts.Store.USNIndex().Upsert(context.Background(), entries)
	}
	if err != nil {
		if ctx.Err() != nil {
			return // 盘已停止：预热被主动放弃，不是故障（不打 WARN）
		}
		m.opts.Logger.Warn("sync.watch.prime_index_failed", "root", rootID, "err", err.Error())
		return
	}
	m.opts.Logger.Info("sync.watch.index_primed",
		"root", rootID, "dirs", len(frnByRel)-1,
		"duration_ms", time.Since(start).Milliseconds())
}

// lastIndexByte 是 strings.LastIndexByte 的最小内联替代（避免额外 import 面）。
func lastIndexByte(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}
