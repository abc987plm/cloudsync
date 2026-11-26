// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_sync_control.go：同步的暂停/恢复（T-41 P0 补齐）。
//
// 端点面：
//
//	POST /sync-roots/{id}/pause    单个盘暂停（pausedBy=user）
//	POST /sync-roots/{id}/resume   单个盘恢复
//	POST /sync/pause-all           全部暂停（pausedBy=global）
//	POST /sync/resume-all          只恢复"被全局暂停"的盘
//
// 为什么暂停立即生效、不需要额外通知调度器：`internal/sync/scheduler.go`
// 每轮 tick 都重读 sync_roots，遇到 `state != active` 直接 continue；
// 所以这里只要把状态落库，下一个 tick 就不再派发动作。
//
// pausedBy 的承载：sync_roots 没有独立列，由 `UpdateState` 的实现把来源写进
// `error_detail`（state=paused 时），读回时由 scanSyncRoot 还原成 PausedBy。
// 因此**全局暂停与用户暂停在库里是可区分的**——resume-all 只碰 global，
// 用户单独暂停的盘一个都不会被悄悄放开（见 handleResumeAllSync）。
package api

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// pendingStates 是"尚未处理完"的状态集合（契约 pendingCount 的口径）。
func pendingStates() []model.SyncState {
	return []model.SyncState{
		model.StatePendingUpload, model.StatePendingDownload,
		model.StateUploading, model.StateDownloading,
	}
}

// pendingSyncCount 统计全库"尚未处理"的条目数（UI-4 横幅「剩余待处理 N 项」）。
//
// COUNT 失败不阻断暂停/恢复（这是个展示数字，不是业务前置条件）：
// 返回 0 并把错误交给调用方记日志，比让"暂停"这种用户急迫操作失败更合理。
func (s *Server) pendingSyncCount(ctx context.Context) (int64, error) {
	byState, err := s.svc.Store().SyncStates().CountByState(ctx, "")
	if err != nil {
		return 0, err
	}
	var n int64
	for _, st := range pendingStates() {
		n += byState[st]
	}
	return n, nil
}

// handlePauseSyncRoot 实现 POST /sync-roots/{id}/pause（pausedBy=user）。
func (s *Server) handlePauseSyncRoot(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	ctx := r.Context()
	id := pathParam(r, "id")
	// 先 Get：不存在的 id 必须 404，不能静默 200（前端会据此认为暂停成功）。
	if _, err := s.svc.Store().SyncRoots().Get(ctx, id); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.svc.Store().SyncRoots().UpdateState(ctx, id,
		model.SyncRootPausedState, model.PausedByUser, "", ""); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{"state": string(model.SyncRootPausedState)})
}

// handleResumeSyncRoot 实现 POST /sync-roots/{id}/resume。
//
// 恢复只清暂停态（active + pausedBy=none）；错误面由对账/传输重新填充，
// 这里不越权猜"上一条错误是否已消失"。
func (s *Server) handleResumeSyncRoot(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	ctx := r.Context()
	id := pathParam(r, "id")
	if _, err := s.svc.Store().SyncRoots().Get(ctx, id); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.svc.Store().SyncRoots().UpdateState(ctx, id,
		model.SyncRootActive, model.PausedByNone, "", ""); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{"state": string(model.SyncRootActive)})
}

// handlePauseAllSync 实现 POST /sync/pause-all（全局开关）。
//
// 只动 `active` 的盘：已因**其他原因**暂停的盘（用户单停 / 驱动降级）保持
// 原有 pausedBy 不变。把用户暂停改写成 global 的后果是 resume-all 会把用户
// 明确要停的盘放开——这类"覆盖用户意图"的错，事后从库里也看不出来。
func (s *Server) handlePauseAllSync(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	ctx := r.Context()
	roots, err := s.svc.Store().SyncRoots().List(ctx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].ID < roots[j].ID })

	paused := make([]string, 0, len(roots))
	for i := range roots {
		if roots[i].State != model.SyncRootActive {
			continue
		}
		if err := s.svc.Store().SyncRoots().UpdateState(ctx, roots[i].ID,
			model.SyncRootPausedState, model.PausedByGlobal, "", ""); err != nil {
			WriteError(w, r, err)
			return
		}
		paused = append(paused, roots[i].ID)
	}
	pending, _ := s.pendingSyncCount(ctx) // 展示数字：失败按 0 处理，不阻断暂停
	WriteOK(w, r, map[string]any{
		"pausedRoots":  paused,
		"pendingCount": pending,
		"pausedAt":     time.Now().UnixMilli(),
		// paused 是契约外的便捷别名（UI 横幅直接显示"已暂停 N 个盘"）。
		"paused": len(paused),
	})
}

// handleResumeAllSync 实现 POST /sync/resume-all。
//
// **只恢复 pausedBy=global 的盘**。用户单独暂停（pausedBy=user）与驱动降级
// 暂停（pausedBy=driver）的一个都不动——这是数据取舍级的硬约束：
// 全局开关是"临时歇一下"，不能变成"替用户撤销他自己的暂停"。
func (s *Server) handleResumeAllSync(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	ctx := r.Context()
	roots, err := s.svc.Store().SyncRoots().List(ctx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].ID < roots[j].ID })

	resumed := make([]string, 0, len(roots))
	skipped := 0
	for i := range roots {
		if roots[i].State != model.SyncRootPausedState {
			continue // active / error 盘不参与批量恢复
		}
		if roots[i].PausedBy != model.PausedByGlobal {
			// 用户单停（user）/驱动降级（driver）/来源不明：一律跳过。
			skipped++
			continue
		}
		if err := s.svc.Store().SyncRoots().UpdateState(ctx, roots[i].ID,
			model.SyncRootActive, model.PausedByNone, "", ""); err != nil {
			WriteError(w, r, err)
			return
		}
		resumed = append(resumed, roots[i].ID)
	}
	pending, _ := s.pendingSyncCount(ctx)
	WriteOK(w, r, map[string]any{
		"resumedRoots": resumed,
		"pendingCount": pending,
		"pausedAt":     int64(0), // 未持久化"本次暂停时刻"，按契约回 0
		// 计数字段（契约外的便捷别名）。
		"resumed": len(resumed),
		"skipped": skipped,
	})
}
