// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_conflicts.go：冲突列表（T-41 P0 补齐）。
//
// 端点面：
//
//	GET /conflicts?syncRootId=&state=&cursor=&limit=
//
// 与既有 `POST /sync-roots/{id}/conflicts/resolve` 的关系：本端点只读列表
// （用户能看到"有哪些冲突待裁决"），裁决仍走既有那条带确认语义的写路径。
//
// 与 store.ListOpen 的关系：ListOpen 是 Reconciler 的内部查询（硬编码 open、
// 必须给 rootID、LIMIT 1000 且无游标），本端点走 ListPage（任意状态、
// 可跨盘、有游标）。两者并存，互不替代。
package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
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
