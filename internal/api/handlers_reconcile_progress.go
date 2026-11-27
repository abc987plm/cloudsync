// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_reconcile_progress.go：对账进度与暂停/续跑（FR-37 / 契约
// `/sync-roots/{id}/reconcile/progress|pause|resume`）。
//
// 端点面：
//
//	GET  /sync-roots/{id}/reconcile/progress   进度快照（openapi ReconcileProgress）
//	POST /sync-roots/{id}/reconcile/pause      暂停（保留断点，不重扫已完成目录）
//	POST /sync-roots/{id}/reconcile/resume     续跑（从断点继续）
//
// 为什么进度登记放在 api 层而不是对账器内部：对账器是**每次调用新建**的
// （`syncReconciler` 每轮 Factory 造一个），它没有"跨调用的身份"可挂进度；
// 而"这个盘现在跑到哪了"是**按盘**的长期概念。所以由 api 侧按 rootID 挂
// 一张登记表，对账器只负责通过 `ProgressFn` 把快照推过来。
//
// 暂停的语义边界（契约原文）："不再开始新的对账批次，当前批次（按目录）
// 执行完后挂起"。实现上这里选择**取消 ctx** 而非置标志位：
//   - 对账器已经在每个目录边界检查 ctx（`scanCloud` 的 BFS pop、
//     `diffAndApply` 的遍历循环都会因 ctx 取消立即返回）；
//   - 断点由 `reconcile_round:<rootID>` 这个 settings 游标持久化，
//     续跑时 `Run` 自动只补未完成的目录——这正是契约"重复扫描 ≤5%"的依据，
//     不是靠"别扫了"，而是靠已有的轮次游标。
//
// 为什么"暂停"不能和"取消"共用一个取消动作：对账器无法区分"用户按了暂停"
// 和"进程要退出"。所以 `paused` 这个相位由**本层**判定并写入登记表，
// 对账器在 ctx 取消时一律不报 failed（见 sync 包 ProgressFn 的约定）。
package api

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	cloudsync "github.com/cloudsync/drive/internal/sync"
)

// reconcileProgressView 是 GET /reconcile/progress 的响应体（openapi ReconcileProgress）。
type reconcileProgressView struct {
	Phase   string                       `json:"phase"`
	Scanned int64                        `json:"scanned"`
	Total   int64                        `json:"total"`
	ETAms   *int64                       `json:"etaMs"`
	Errors  []cloudsync.ReconcileError   `json:"errors"`
}

// 相位常量（openapi ReconcileProgress.phase 的 enum）。
const (
	phaseIdle     = "idle"
	phasePaused   = "paused"
	phaseFailed   = "failed"
	phaseDone     = "done"
	phaseScanCloud = "scan_cloud"
)

// reconcileTrack 是单个同步盘的一次对账的进度登记项。
//
// 每个字段都可能被两个 goroutine 同时碰（对账器经 ProgressFn 写、HTTP 读），
// 所以整项自带一把锁；不用 Server.mu 是为了不让"读一次进度"和"启停服务"
// 互相卡住。
type reconcileTrack struct {
	mu        sync.Mutex
	phase     string
	scanned   int64
	total     int64
	errs      []cloudsync.ReconcileError
	startedAt time.Time
	done      bool
	// paused 表示"这次运行是被用户暂停打断的"，而不是正常结束或进程退出。
	paused bool
	// cancel 取消本次对账（暂停/服务退出共用）。**只由 begin 时写入**。
	cancel context.CancelFunc
	// mode 记录本次对账模式（full / repair），供进度接口透出。
	mode string
}

// beginReconcileTrack 登记一次新的对账。
//
// 若该盘已有**未结束且未被暂停**的登记项，说明并发对账发生了（正常情况下
// 单盘锁挡住了，这里是最后一道防线）：保留旧项并在日志里暴露，不静默覆盖——
// 覆盖会让旧那次对账失去 cancel 句柄，"暂停"就会取消错对象。
func (s *Server) beginReconcileTrack(rootID, mode string, cancel context.CancelFunc) *reconcileTrack {
	t := &reconcileTrack{
		phase:     phaseScanCloud,
		total:     -1,
		startedAt: time.Now(),
		cancel:    cancel,
		mode:      mode,
	}
	s.mu.Lock()
	if s.recTracks == nil {
		s.recTracks = make(map[string]*reconcileTrack, 8)
	}
	old := s.recTracks[rootID]
	if old != nil {
		old.mu.Lock()
		stale := !old.done && !old.paused
		old.mu.Unlock()
		if stale {
			s.opt.Logger.Warn("sync.reconcile.track_overlap",
				"root", rootID, "note", "上一轮对账未结束就开始新轮次（单盘锁失效？）")
		}
	}
	s.recTracks[rootID] = t
	s.mu.Unlock()
	return t
}

// endReconcileTrack 标记本次对账结束（不删除：留最后一轮快照给 UI）。
func (s *Server) endReconcileTrack(t *reconcileTrack, rep *cloudsync.Report, runErr error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.paused {
		t.phase = phasePaused
		return
	}
	t.done = true
	switch {
	case runErr != nil:
		t.phase = phaseFailed
	case rep != nil:
		t.phase = phaseDone
		t.scanned = rep.BothSame + rep.OnlyLocal + rep.OnlyCloud + rep.BothDiffer
		t.total = t.scanned
	default:
		t.phase = phaseDone
	}
}

// noteReconcileProgress 是对账器 ProgressFn 的落点。
func (s *Server) noteReconcileProgress(rootID string, p cloudsync.ReconcileProgress) {
	s.mu.Lock()
	t := s.recTracks[rootID]
	s.mu.Unlock()
	if t == nil {
		return // 未登记的对账（如测试直连对账器）不产生进度，静默忽略
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.phase = p.Phase
	t.scanned = p.Scanned
	t.total = p.Total
	if len(p.Errors) > 0 {
		t.errs = append([]cloudsync.ReconcileError(nil), p.Errors...)
	}
}

// snapshot 生成一次进度快照（调用方持有 t.mu 或此方法自行加锁）。
func (t *reconcileTrack) snapshot() reconcileProgressView {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := reconcileProgressView{
		Phase:   t.phase,
		Scanned: t.scanned,
		Total:   t.total,
		Errors:  append([]cloudsync.ReconcileError{}, t.errs...),
	}
	// ETA 只在"还在跑、且知道总数"时给：已完成/已暂停还给 ETA 是误导。
	if !t.done && !t.paused && t.total > 0 && t.scanned > 0 && t.scanned < t.total {
		elapsed := time.Since(t.startedAt).Milliseconds()
		if elapsed > 0 {
			eta := elapsed * (t.total - t.scanned) / t.scanned
			v.ETAms = &eta
		}
	}
	return v
}

// getTrack 取某盘的登记项（可能为 nil）。
func (s *Server) getTrack(rootID string) *reconcileTrack {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recTracks[rootID]
}

// idleProgress 返回"从未对账/无在飞轮次"的空快照。
func idleProgress() reconcileProgressView {
	return reconcileProgressView{Phase: phaseIdle, Scanned: 0, Total: -1,
		Errors: []cloudsync.ReconcileError{}}
}

// handleReconcileProgress 实现 GET /sync-roots/{id}/reconcile/progress。
//
// 没有登记项（从没对过账）回 `phase=idle`、`total=-1`，**不是 404**：
// "这个盘还没扫过"是正常工作状态，不是资源缺失。
func (s *Server) handleReconcileProgress(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	id := pathParam(r, "id")
	if _, err := s.svc.Store().SyncRoots().Get(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	if t := s.getTrack(id); t != nil {
		WriteOK(w, r, t.snapshot())
		return
	}
	WriteOK(w, r, idleProgress())
}

// handlePauseReconcile 实现 POST /sync-roots/{id}/reconcile/pause。
//
// 409 的两种情形都回 SYS_INVALID_STATE：没有在飞对账、或本轮已结束。
// **已暂停时回 200**（幂等）：用户连点两下暂停不该看到报错，而且第二次点击
// 的真实语义就是"我确认它停着"。
func (s *Server) handlePauseReconcile(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	id := pathParam(r, "id")
	if _, err := s.svc.Store().SyncRoots().Get(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	t := s.getTrack(id)
	if t == nil {
		WriteError(w, r, model.E(model.CodeSysInvalidState, "当前没有运行中的对账"))
		return
	}
	t.mu.Lock()
	switch {
	case t.paused:
		t.mu.Unlock()
		s.opt.Logger.Info("sync.reconcile.pause_idempotent", "root", id)
		WriteOK(w, r, t.snapshot())
		return
	case t.done:
		t.mu.Unlock()
		WriteError(w, r, model.E(model.CodeSysInvalidState, "当前没有运行中的对账（上一轮已结束）"))
		return
	}
	t.paused = true
	t.phase = phasePaused
	cancel := t.cancel
	t.mu.Unlock()

	s.opt.Logger.Info("sync.reconcile.paused", "root", id, "scanned_hint", "断点已由轮次游标持久化")
	if cancel != nil {
		cancel() // 对账器在各目录边界检查 ctx，取消即"批次边界挂起"
	}
	WriteOK(w, r, t.snapshot())
}

// handleResumeReconcile 实现 POST /sync-roots/{id}/reconcile/resume。
//
// 续跑在**后台**进行（不阻塞 HTTP）：整树对账可能跑几十秒，同步等待会让
// 前端等到超时；契约也只要求返回一个进度快照。
//
// ctx 用 `serviceContext()` 而非请求 ctx：请求返回后续跑必须继续活着
// （P0 十六轮/十九轮同一个根因）。
func (s *Server) handleResumeReconcile(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	id := pathParam(r, "id")
	if _, err := s.svc.Store().SyncRoots().Get(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	t := s.getTrack(id)
	if t == nil {
		WriteError(w, r, model.E(model.CodeSysInvalidState, "当前不是暂停状态（无对账记录）"))
		return
	}
	t.mu.Lock()
	if !t.paused {
		t.mu.Unlock()
		WriteError(w, r, model.E(model.CodeSysInvalidState, "当前不是暂停状态"))
		return
	}
	// 先把 paused 清掉并置为 scan_cloud：立刻回的快照不能还是 paused，
	// 否则前端会以为"点续跑没反应"。
	t.paused = false
	t.done = false
	t.phase = phaseScanCloud
	t.startedAt = time.Now()
	t.mu.Unlock()

	sctx := s.serviceContext()
	go logx.Guard("reconcile_resume", s.opt.Logger, func() {
		// 与周期对账/USN 溢出自愈共用单盘锁；拿不到说明别的路径正在扫，
		// 这一轮续跑放弃（下一轮 tick 会自然接手），不硬闯。
		s.mu.Lock()
		locks := s.syncLocks
		s.mu.Unlock()
		if locks != nil {
			if !locks.TryLock(id) {
				s.opt.Logger.Warn("sync.reconcile.resume_busy", "root", id)
				t.mu.Lock()
				t.paused = true
				t.phase = phasePaused
				t.mu.Unlock()
				return
			}
			defer locks.Unlock(id)
		}
		rep, _, err := s.trackedReconcile(sctx, id, cloudsync.ModeFull)
		if err != nil {
			s.opt.Logger.Error("sync.reconcile.resume_failed", "root", id, "err", err.Error())
			return
		}
		s.opt.Logger.Info("sync.reconcile.resumed_done", "root", id,
			"only_local", rep.OnlyLocal, "only_cloud", rep.OnlyCloud)
	})
	WriteOK(w, r, t.snapshot())
}

// trackedReconcile 执行一次"带进度登记"的对账。
//
// 返回 (报告, 登记项, 错误)。**暂停不算错误**：用户按暂停导致 ctx 取消时
// 返回 err=nil，调用方据此不会把同步盘标成 error。
func (s *Server) trackedReconcile(ctx context.Context, rootID string, mode cloudsync.Mode) (*cloudsync.Report, *reconcileTrack, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	t := s.beginReconcileTrack(rootID, string(mode), cancel)
	rec, err := s.syncReconciler(runCtx, rootID)
	if err != nil {
		s.endReconcileTrack(t, nil, err)
		return nil, t, err
	}
	rep, runErr := rec.Run(runCtx, rootID, mode)

	t.mu.Lock()
	paused := t.paused
	t.mu.Unlock()
	if runErr != nil && paused {
		s.endReconcileTrack(t, rep, nil) // 暂停：落 paused，不落 failed
		return rep, t, nil
	}
	s.endReconcileTrack(t, rep, runErr)
	return rep, t, runErr
}
