// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_sync_entries.go：条目同步状态列表与单条操作（T-41 P0 补齐）。
//
// 端点面（openapi `sync` tag）：
//
//	GET  /sync-entries                     条目列表 + 状态计数徽标
//	POST /sync-entries/{nodeId}/retry      单条重试
//	POST /sync-entries/{nodeId}/ignore     忽略该条目
//	POST /sync-entries/{nodeId}/unignore   取消忽略
//
// 与既有 `GET /sync-roots/{id}/states` 的关系（刻意并存，不合并）：
//   - `/sync-roots/{id}/states` 是**按盘**状态页（带 needsDownload/downloadDstPath
//     展示字段，游标是 rel_path），UI 的盘详情页在用；
//   - `/sync-entries` 是**跨盘 + 计数徽标**的视图（游标是 `rootID|relPath` 复合键，
//     因为跨盘分页时单靠 rel_path 会在盘边界处错位或死循环）。
//
// 写路径一律经 SyncStateStore.UpdateState（状态面的唯一落库入口），不直接改行，
// 保证"状态机是唯一写者"这条不变式不被 API 绕开。
package api

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"net/http"

	"github.com/cloudsync/drive/internal/model"
)

// syncEntryCursorSep 是跨盘游标的分隔符（`rootID|relPath`）。
//
// 用 `|` 而不是 `:` 是刻意的：Windows 路径里不可能出现 `|`（文件名非法字符），
// 因此第一次出现的位置就是字段边界，relPath 里不会误切。
const syncEntryCursorSep = "|"

// syncEntryItem 是 `GET /sync-entries` 的条目视图（openapi schema SyncEntry）。
//
// 不复用 model.SyncStateRow 直接序列化：契约字段名与行结构不同
// （行里叫 syncState，契约叫 state；且契约还要求 nodeId/syncRootId 这类
// 上下文键），硬凑会把两个口径绑死，任一侧改动都会误伤另一侧。
type syncEntryItem struct {
	NodeID        int64            `json:"nodeId"`
	SyncRootID    string           `json:"syncRootId"`
	RelPath       string           `json:"relPath"`
	IsDir         bool             `json:"isDir"`
	State         model.SyncState  `json:"state"`
	TransferState string           `json:"transferState"`
	Progress      int64            `json:"progress"`
	CacheState    model.CacheState `json:"cacheState"`
	// PinExpireAt：0 = 未钉住，-1 = 永久钉住（契约口径）。
	PinExpireAt int64 `json:"pinExpireAt"`
	VersionSeq  int64 `json:"versionSeq"`
	// ErrorCode 为 nullable（omitempty 等价：无错误时不出现该键）。
	ErrorCode  string `json:"errorCode,omitempty"`
	RetryCount int    `json:"retryCount"`
	// NextRetryAt 为 nullable；0 表示无排期（不出现该键）。
	NextRetryAt int64 `json:"nextRetryAt,omitempty"`
	// ExcludedBy 为 nullable（被排除规则/忽略命中的标签）。
	ExcludedBy string `json:"excludedBy,omitempty"`
	// LastActionAt 取状态行 updated_at（本表没有独立的"最近动作"列）。
	LastActionAt int64 `json:"lastActionAt"`
}

// newSyncEntryItem 把状态行投影成契约视图。
func newSyncEntryItem(row model.SyncStateRow) syncEntryItem {
	return syncEntryItem{
		NodeID:        row.NodeID,
		SyncRootID:    row.SyncRootID,
		RelPath:       row.RelPath,
		IsDir:         row.IsDir,
		State:         row.SyncState,
		TransferState: string(row.TransferState),
		Progress:      row.Progress,
		CacheState:    row.CacheState,
		PinExpireAt:   row.PinExpireAt,
		VersionSeq:    row.VersionSeq,
		ErrorCode:     row.ErrorCode,
		RetryCount:    row.RetryCount,
		NextRetryAt:   row.NextRetryAt,
		ExcludedBy:    row.ExcludedBy,
		LastActionAt:  row.UpdatedAt,
	}
}

// entryCounts 把分组计数摊平成 11 态全量徽标（缺的补 0）。
//
// 只输出 11 态：StateUnset（""）不在契约枚举里，输出会让 UI 渲染出一个
// 不存在的徽标（历史行里有它，但那是"尚未进入状态机"的内部态）。
func entryCounts(raw map[model.SyncState]int64) map[string]int64 {
	out := make(map[string]int64, 11)
	for _, st := range model.AllStates() {
		out[string(st)] = raw[st]
	}
	return out
}

// entryCursor 编码跨盘游标。
func entryCursor(rootID, relPath string) string {
	return rootID + syncEntryCursorSep + relPath
}

// parseEntryCursor 解析跨盘游标；空串视为"从头开始"。
func parseEntryCursor(raw string) (rootID, relPath string, err error) {
	if raw == "" {
		return "", "", nil
	}
	idx := strings.Index(raw, syncEntryCursorSep)
	if idx <= 0 {
		return "", "", model.E(model.CodeParamInvalid,
			"非法游标（应为 rootId|relPath）: %s", raw)
	}
	return raw[:idx], raw[idx+1:], nil
}

// handleListSyncEntries 实现 GET /sync-entries。
//
// 三种取数形态（互斥，按参数具体度）：
//  1. `path` 非空 → 单条精确取（必须同时给 `syncRootId`，否则无法定位）；
//  2. `syncRootId` 非空 → 该盘游标分页；
//  3. 都不给 → 全部盘，按 rootID 升序合并分页（复合游标）。
//
// counts 恒为"本次查询作用域内"的状态分布：单盘形态 = 该盘；跨盘形态 = 全库。
func (s *Server) handleListSyncEntries(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	ctx := r.Context()
	st := s.svc.Store()

	rootID := queryParam(r, "syncRootId")
	stateRaw := queryParam(r, "state")
	if stateRaw != "" && !model.SyncState(stateRaw).IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid, "非法状态筛选: %s", stateRaw))
		return
	}
	path := queryParam(r, "path")
	limit := queryInt(r, "limit", 100, 1000)
	cursor := queryParam(r, "cursor")

	// 形态 1：path 精确取（单条，无游标语义）。
	if path != "" {
		if rootID == "" {
			WriteError(w, r, model.E(model.CodeParamInvalid,
				"按 path 查询必须同时提供 syncRootId"))
			return
		}
		if _, err := st.SyncRoots().Get(ctx, rootID); err != nil {
			WriteError(w, r, err) // 404 STORE_NOT_FOUND
			return
		}
		row, err := st.SyncStates().Get(ctx, rootID, path)
		if err != nil {
			WriteError(w, r, err) // 404：该盘没有这条 relPath
			return
		}
		items := make([]syncEntryItem, 0, 1)
		// 状态不匹配 → 空列表（路径存在但状态不符不是 404，避免 UI 把
		// "筛选后为空"误解成"文件不存在"）。
		if stateRaw == "" || row.SyncState == model.SyncState(stateRaw) {
			items = append(items, newSyncEntryItem(*row))
		}
		counts, cerr := st.SyncStates().CountByState(ctx, rootID)
		if cerr != nil {
			WriteError(w, r, cerr)
			return
		}
		WriteOK(w, r, map[string]any{
			"items": items, "counts": entryCounts(counts),
			"nextCursor": "", "hasMore": false,
		})
		return
	}

	// 形态 2：单盘分页。
	if rootID != "" {
		if _, err := st.SyncRoots().Get(ctx, rootID); err != nil {
			WriteError(w, r, err)
			return
		}
		rows, next, err := st.SyncStates().ListPage(ctx, rootID, stateRaw, cursor, limit)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		counts, cerr := st.SyncStates().CountByState(ctx, rootID)
		if cerr != nil {
			WriteError(w, r, cerr)
			return
		}
		items := make([]syncEntryItem, 0, len(rows))
		for i := range rows {
			items = append(items, newSyncEntryItem(rows[i]))
		}
		WriteOK(w, r, map[string]any{
			"items": items, "counts": entryCounts(counts),
			"nextCursor": next, "hasMore": next != "",
		})
		return
	}

	// 形态 3：跨盘合并分页（复合游标）。
	items, next, counts, err := s.listAllRootEntries(ctx, model.SyncState(stateRaw), cursor, limit)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{
		"items": items, "counts": entryCounts(counts),
		"nextCursor": next, "hasMore": next != "",
	})
}

// listAllRootEntries 跨盘按 rootID 升序合并分页。
//
// 实现要点：
//   - 多取 1 行（limit+1）判断 hasMore，不用二次 COUNT（COUNT 与分页不同源，
//     并发写入时会给出自相矛盾的 hasMore）；
//   - 每个盘的 ListPage 只取"还缺多少"（remaining），避免取回后大面积丢弃；
//   - 游标落在"当前盘的某个 relPath"上，续读时从该盘该路径之后继续，
//     其余盘从各自头部开始——盘边界不会重复也不会跳盘。
func (s *Server) listAllRootEntries(ctx context.Context, st model.SyncState,
	cursor string, limit int) ([]syncEntryItem, string, map[model.SyncState]int64, error) {

	roots, err := s.svc.Store().SyncRoots().List(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].ID < roots[j].ID })

	curRoot, curPath, err := parseEntryCursor(cursor)
	if err != nil {
		return nil, "", nil, err
	}

	want := limit + 1 // 多取一行判 hasMore
	collected := make([]model.SyncStateRow, 0, want)
	for i := range roots {
		root := roots[i]
		// 游标之前的盘整盘跳过（跨盘续读的唯一依据）。
		if curRoot != "" && root.ID < curRoot {
			continue
		}
		pageCursor := ""
		if curRoot != "" && root.ID == curRoot {
			pageCursor = curPath
		}
		for len(collected) < want {
			remaining := want - len(collected)
			rows, next, lerr := s.svc.Store().SyncStates().ListPage(
				ctx, root.ID, string(st), pageCursor, remaining)
			if lerr != nil {
				return nil, "", nil, lerr
			}
			collected = append(collected, rows...)
			if next == "" || len(rows) == 0 {
				break
			}
			pageCursor = next
		}
		if len(collected) >= want {
			break
		}
	}

	hasMore := len(collected) > limit
	if hasMore {
		collected = collected[:limit]
	}
	next := ""
	if hasMore && len(collected) > 0 {
		last := collected[len(collected)-1]
		next = entryCursor(last.SyncRootID, last.RelPath)
	}
	items := make([]syncEntryItem, 0, len(collected))
	for i := range collected {
		items = append(items, newSyncEntryItem(collected[i]))
	}
	// 跨盘口径 = 全库计数（一次 GROUP BY，不逐盘累加）。
	counts, cerr := s.svc.Store().SyncStates().CountByState(ctx, "")
	if cerr != nil {
		return nil, "", nil, cerr
	}
	return items, next, counts, nil
}

// loadEntryByNodeID 按契约路径参数 nodeId 取状态行（不存在 → 404）。
//
// 返回 ok=false 表示响应已写出，调用方直接 return。
func (s *Server) loadEntryByNodeID(w http.ResponseWriter, r *http.Request) (*model.SyncStateRow, bool) {
	nodeID, err := pathInt64(r, "nodeId")
	if err != nil {
		WriteError(w, r, err)
		return nil, false
	}
	row, err := s.svc.Store().SyncStates().GetByNodeID(r.Context(), nodeID)
	if err != nil {
		WriteError(w, r, err)
		return nil, false
	}
	return row, true
}

// retryTargetState 推导"重试后该置成哪个状态"。
//
// 依据只有两个事实，不猜：**同步盘方向**（允许上传/下载）与**本地是否真的
// 有内容**（os.Stat 命中）。这样 failed/conflict/ignored/cloud_only/local_only
// 都能落到一个真实可执行的待办态，而不是把状态置成一个谎（比如直接 synced）。
//
// 已经在待办/在飞的行（pending_*/*ing）与 synced/pending_delete 不在本函数
// 的处理范围：它们"无需重试"，调用方按幂等处理（原样返回当前状态）。
func (s *Server) retryTargetState(ctx context.Context, row *model.SyncStateRow) (model.SyncState, error) {
	root, err := s.svc.Store().SyncRoots().Get(ctx, row.SyncRootID)
	if err != nil {
		return "", err
	}
	allowUp, allowDown := true, true
	if root.Direction.IsValid() {
		allowUp = root.Direction.AllowsUpload()
		allowDown = root.Direction.AllowsDownload()
	}
	localExists := false
	if root.LocalPath != "" {
		if _, statErr := os.Stat(filepath.Join(root.LocalPath, filepath.FromSlash(row.RelPath))); statErr == nil {
			localExists = true
		}
	}
	// 只有云端的条目，retry 的语义是"把内容拉下来"，与本地是否存在无关。
	if row.SyncState == model.StateCloudOnly && allowDown {
		return model.StatePendingDownload, nil
	}
	switch {
	case allowUp && localExists:
		return model.StatePendingUpload, nil
	case allowDown:
		return model.StatePendingDownload, nil
	case allowUp:
		return model.StatePendingUpload, nil
	}
	return model.StatePendingUpload, nil
}

// retryIdempotentStates 是"重试无意义"的状态集合：已在待办/在飞/已完成/
// 待删除决定。命中即原样返回当前状态（幂等，不报错、不重复置位）。
func retryIdempotentStates(st model.SyncState) bool {
	switch st {
	case model.StatePendingUpload, model.StatePendingDownload, model.StateUploading,
		model.StateDownloading, model.StateSynced, model.StatePendingDelete:
		return true
	}
	return false
}

// applyEntryState 落库状态面并回写响应（三个单条端点的公共尾巴）。
func (s *Server) applyEntryState(w http.ResponseWriter, r *http.Request,
	row *model.SyncStateRow, target model.SyncState) {

	// 错误面必须清：不清会让 UI 继续展示上一次的失败原因（用户点了"重试"
	// 却还看到"凭证过期"）。
	if err := s.svc.Store().SyncStates().UpdateState(r.Context(),
		row.SyncRootID, row.RelPath, target, model.SubIdle, "", "",
		time.Now().UnixMilli()); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{"state": string(target)})
}

// handleRetrySyncEntry 实现 POST /sync-entries/{nodeId}/retry。
func (s *Server) handleRetrySyncEntry(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	row, ok := s.loadEntryByNodeID(w, r)
	if !ok {
		return
	}
	if retryIdempotentStates(row.SyncState) {
		// 幂等：已在待办/在飞/已完成 → 原样返回，不制造第二次任务。
		WriteOK(w, r, map[string]any{"state": string(row.SyncState)})
		return
	}
	target, err := s.retryTargetState(r.Context(), row)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.applyEntryState(w, r, row, target)
}

// handleIgnoreSyncEntry 实现 POST /sync-entries/{nodeId}/ignore。
//
// 忽略是终态（直到用户 unignore）：置 ignored + 清错误面。
func (s *Server) handleIgnoreSyncEntry(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	row, ok := s.loadEntryByNodeID(w, r)
	if !ok {
		return
	}
	s.applyEntryState(w, r, row, model.StateIgnored)
}

// handleUnignoreSyncEntry 实现 POST /sync-entries/{nodeId}/unignore。
//
// 取消忽略不是"变成已同步"（那是谎报：文件还没同步），而是**按当前事实重新
// 排一次待办**——方向允许上传且本地有内容 → pending_upload，否则
// pending_download，随后由状态机/对账把它算到真实状态。
//
// 对非 ignored 的行本端点幂等：原样返回当前状态，不做任何写入
// （用户重复点"取消忽略"不该把一条 synced 行打回待办）。
func (s *Server) handleUnignoreSyncEntry(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	row, ok := s.loadEntryByNodeID(w, r)
	if !ok {
		return
	}
	if row.SyncState != model.StateIgnored {
		WriteOK(w, r, map[string]any{"state": string(row.SyncState)})
		return
	}
	target, err := s.retryTargetState(r.Context(), row)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.applyEntryState(w, r, row, target)
}
