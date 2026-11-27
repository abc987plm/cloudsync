// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_sync_edit.go：修改同步盘（openapi PATCH /sync-roots/{syncRootId}）。
//
// 端点面：
//
//	PATCH /sync-roots/{id}   部分更新同步盘的**配置**属性
//
// 与"换绑"的边界（契约明确）：请求体 `SyncRootUpdate` **不含**
// `cloudPath` / `localPath`。改路径等于换绑——影响面、删除传播、占位文件
// 全都变，必须走独立端点并复用确认流。这里连字段都不接受，避免"以为是改
// 排除规则，其实把整个盘换了个地方"。
//
// 与方向切换的关系（**本实现的取舍，需注意**）：契约把 `direction` 放进了
// `SyncRootUpdate`，但 FR-32 要求方向切换必须先估算影响面并二次确认
// （`ConfirmChallenge` 确认流，见 handlers_sync.go 的 handleSetDirection）。
// 而 PATCH 的请求体里**没有** confirmToken 字段——在这里直接接受 direction，
// 等于给确认流开了一个静默旁路：前端只要改用 PATCH 就能绕过"将有 N 个本地
// 独有文件失去上传机会"的确认。
//
// 所以本端点对 `direction` 的处理是：**与当前值相同 → 静默忽略（无害）；
// 不同 → 400 并指明去 `POST /sync-roots/{id}/direction`**。宁可让契约多一条
// 待回写（从 SyncRootUpdate 摘掉 direction，或给它加 confirmToken），也不
// 让一个已修好的安全缺陷从后门重新长出来。
package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// handleUpdateSyncRoot 实现 PATCH /sync-roots/{id}。
//
// 状态码：
//   - 404：盘不存在（与 GET /sync-roots/{id} 同口径）
//   - 400：字段非法（PARAM_INVALID / PARAM_OUT_OF_RANGE，见 model.SyncRootUpdate.Validate）
//   - 400：试图改 direction（见文件头说明）
//   - 200：返回**更新后的整行**（与契约 `data: SyncRoot` 一致，前端不用再 GET 一次）
func (s *Server) handleUpdateSyncRoot(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	var body model.SyncRootUpdate
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := body.Validate(); err != nil {
		WriteError(w, r, err)
		return
	}
	// cacheLimit 契约没给区间，但负数一定没意义（缓存上限 -1 会算出
	// 负数水位，UI 的"剩余空间"直接变成负值）。0 = 不限，允许。
	if body.CacheLimit != nil && *body.CacheLimit < 0 {
		WriteError(w, r, model.E(model.CodeParamOutOfRange,
			"cacheLimit 不得为负（0 = 不限制，当前 %d）", *body.CacheLimit))
		return
	}

	ctx := r.Context()
	id := pathParam(r, "id")
	root, err := s.svc.Store().SyncRoots().Get(ctx, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	if body.Direction != nil && *body.Direction != root.Direction {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"方向变更请用 POST /sync-roots/%s/direction（需先确认影响面：%s → %s）",
			id, root.Direction, *body.Direction))
		return
	}
	// 与当前值相同：从更新里摘掉，避免"看起来改成功了"的假象，也避免
	// 在 Update 的 SET 子句里写一个同值的 direction（无谓写盘）。
	body.Direction = nil

	updated, err := s.svc.Store().SyncRoots().Update(ctx, id, body)
	if err != nil {
		if err == store.ErrNodeNotFound {
			WriteError(w, r, model.E(model.CodeStoreNotFound, "同步盘不存在: %s", id))
			return
		}
		WriteError(w, r, err)
		return
	}
	s.opt.Logger.Info("sync.root.updated", "root", id,
		"conflict_policy", string(updated.ConflictPolicy),
		"delete_policy", string(updated.DeletePolicy),
		"poll_interval", updated.PollInterval,
		"debounce_ms", updated.DebounceMs,
		"auto_start", updated.AutoStart)
	WriteOK(w, r, updated)
}
