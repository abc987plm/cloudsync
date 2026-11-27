// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_conflicts.go：冲突列表（T-41 P0 补齐）。
//
// 端点面：
//
//	GET  /conflicts?syncRootId=&state=&cursor=&limit=
//	POST /conflicts/{conflictId}/resolve
//
// 与既有 `POST /sync-roots/{id}/conflicts/resolve` 的关系：**两条写路径并存，
// 语义与枚举完全同源**（都落到 `sync.ConflictService.Resolve`，裁决取值都是
// `local_win` / `cloud_win` / `keep_both` / `ignore`）。差别只在寻址方式：
// 前者按"盘内相对路径"，本端点按"冲突 id"（来自 GET /conflicts 的列表项）。
//
// 为什么不做成"按 id 查路径再转调按路径那条"：那样要先 Get 出 relPath 再
// 走一遍 GetOpenByPath，多一次可失败的查库、还会在"记录存在但状态行缺失"
// 时走进悬空自愈分支，把一次正常的按 id 裁决变成"自愈成功"。直接调
// ConflictService.Resolve 最短、也最不容易在某条分支上语义跑偏。
//
// 与 store.ListOpen 的关系：ListOpen 是 Reconciler 的内部查询（硬编码 open、
// 必须给 rootID、LIMIT 1000 且无游标），本端点走 ListPage（任意状态、
// 可跨盘、有游标）。两者并存，互不替代。
package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/sync"
)

// conflictItem 是冲突列表的元素视图。
//
// model.ConflictRecord 的 SyncRootID 标了 `json:"-"`（单盘视图不需要它），
// 但跨盘列表必须带上——否则前端拿到一行 open 冲突却不知道属于哪个盘，
// 裁决请求也就无从发起。外层同名字段会遮蔽内嵌字段的 tag，故直接覆盖即可。
type conflictItem struct {
	model.ConflictRecord
	SyncRootID string `json:"syncRootId"`
}

// handleListConflicts 实现 GET /conflicts。
//
// state 缺省 = open（契约 default: open）；非法值 400 PARAM_INVALID，
// 绝不静默降级成 open（那会让"筛 resolved 却看到 open 行"这种
// 数据错乱变得无从发现）。
func (s *Server) handleListConflicts(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	ctx := r.Context()

	stateRaw := queryParam(r, "state")
	if stateRaw == "" {
		stateRaw = string(model.ConflictOpen)
	}
	st := model.ConflictState(stateRaw)
	switch st {
	case model.ConflictOpen, model.ConflictResolved, model.ConflictIgnored:
	default:
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"非法冲突状态: %s（合法值 open/resolved/ignored）", stateRaw))
		return
	}

	rootID := queryParam(r, "syncRootId")
	if rootID != "" {
		// 盘不存在 → 404：与其余同步盘端点同口径（静默空列表会把
		// "ID 打错字"包装成"没有冲突"，排查成本远高于一次 404）。
		if _, err := s.svc.Store().SyncRoots().Get(ctx, rootID); err != nil {
			WriteError(w, r, err)
			return
		}
	}

	rows, next, err := s.svc.Store().Conflicts().ListPage(ctx, rootID, st,
		queryParam(r, "cursor"), queryInt(r, "limit", 100, 1000))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	items := make([]conflictItem, 0, len(rows))
	for i := range rows {
		items = append(items, conflictItem{
			ConflictRecord: rows[i],
			SyncRootID:     rows[i].SyncRootID,
		})
	}
	WriteOK(w, r, map[string]any{
		"items": items, "nextCursor": next, "hasMore": next != "",
	})
}

// conflictResolveByIDBody 是 POST /conflicts/{conflictId}/resolve 的请求体。
//
// 只有 resolution 一个字段（openapi：required: [resolution]）。刻意不接受
// relPath / groupId 之类的"补充寻址"：按 id 裁决的前提就是 id 足够定位，
// 多给一个路径反而会让"id 与路径指向不同冲突"时产生歧义。
type conflictResolveByIDBody struct {
	Resolution model.ConflictResolution `json:"resolution"`
}

// handleResolveConflictByID 实现 POST /conflicts/{conflictId}/resolve。
//
// 状态码口径：
//   - 400 PARAM_INVALID：resolution 缺失/非法（**先校验再查库**，不为一个
//     拼错的枚举值去读数据库）；
//   - 409 SYS_CONFLICT_GONE：记录不存在，或已不是 open（被其他操作消除）。
//     ⚠️ 契约此处写的是 **410**，而 `model.CodeSysConflictGone` 的全局映射是
//     **409**（与既有的按路径裁决端点一致）。这里沿用 409：同一个业务码在
//     两条端点上一个 409 一个 410，前端要写两套分支，收益为零。契约侧待回写。
//   - 200：`{state}`，`ignore` → `ignored`，其余 → `resolved`。
func (s *Server) handleResolveConflictByID(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	var body conflictResolveByIDBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if !body.Resolution.IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"非法裁决: %q（合法值 local_win/cloud_win/keep_both/ignore）", body.Resolution))
		return
	}
	id := pathParam(r, "conflictId")
	ctx := r.Context()

	// 先取记录：一是把"记录不存在"稳定地映射成 CONFLICT_GONE（而不是
	// 交给 ConflictService 后与"root 不存在"混淆）；二是拿到 syncRootId
	// 才能判断该账号的驱动支不支持云端回收站（裁决动作会用到）。
	rec, err := s.svc.Store().Conflicts().Get(ctx, id)
	if err != nil {
		if model.CodeOf(err) == model.CodeStoreNotFound {
			WriteError(w, r, model.E(model.CodeSysConflictGone, "冲突不存在: %s", id))
			return
		}
		WriteError(w, r, err)
		return
	}

	// CloudTrash 只在 root 读得到时才判；读不到就按"不支持回收站"处理，
	// 让 Resolve 自己去报 root 缺失的错误（那是它更清楚的上下文）。
	supportsTrash := false
	if root, rerr := s.svc.Store().SyncRoots().Get(ctx, rec.SyncRootID); rerr == nil {
		supportsTrash = cloudSupportsTrash(ctx, s.svc, root.AccountID)
	}

	svc, serr := sync.NewConflictService(sync.ConflictServiceOptions{
		Store:      s.svc.Store(),
		Transfers:  s.svc.SyncTransfers(),
		CloudTrash: supportsTrash,
		Logger:     s.opt.Logger,
	})
	if serr != nil {
		WriteError(w, r, serr)
		return
	}
	if rerr := svc.Resolve(ctx, id, body.Resolution); rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	state := model.ConflictResolved
	if body.Resolution == model.ResolveIgnore {
		state = model.ConflictIgnored
	}
	WriteOK(w, r, map[string]any{
		"state":      string(state),
		"id":         id,
		"resolution": body.Resolution,
		"relPath":    rec.RelPath,
	})
}
