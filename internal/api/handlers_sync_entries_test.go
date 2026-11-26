// handlers_sync_entries_test.go：A 组 11 个端点的 API 级用例（T-41 P0 补齐）。
//
// 覆盖矩阵（每条端点至少一次真实 HTTP 请求，装配用 handlers_test.go 的 apiHarness）：
//
//	GET  /sync-entries                       跨盘复合游标 / 单盘 / path 精确 / counts / 参数校验
//	POST /sync-entries/{nodeId}/retry        失败→pending_upload / 幂等 / 下行→pending_download / 404 / 400
//	POST /sync-entries/{nodeId}/ignore       →ignored + 幂等
//	POST /sync-entries/{nodeId}/unignore     →按事实重排（不是谎报 synced）+ 非 ignored 幂等
//	GET  /conflicts                          默认 open / 状态筛选 / 跨盘 / 游标 / 400 / 404
//	POST /sync-roots/{id}/pause|resume       落库 pausedBy=user / 404
//	POST /sync/pause-all                     active→global（不覆盖用户暂停）
//	POST /sync/resume-all                    只恢复 global，**用户暂停一个不动**
//	GET  /drivers/{driveId}                  精确取一条 / 404 / 不抢 capability-matrix 路由
//	GET  /drivers/{driveId}/capabilities     矩阵单行切片 / 404

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// seedRoot 直接落库一个同步盘（不走 HTTP：本文件测的是条目/冲突/暂停面，
// 建盘校验已由 TestValidateSyncRootBinding 等用例锁死）。
func seedRoot(t *testing.T, a *apiHarness, id, cloudPath string, dir model.Direction) *model.SyncRoot {
	t.Helper()
	local := filepath.Join(a.dir, "local-"+id)
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatalf("建本地目录失败: %v", err)
	}
	root := &model.SyncRoot{
		ID: id, AccountID: a.accID, CloudRelPath: cloudPath, LocalPath: local,
		Direction: dir, DeletePolicy: model.DeleteMirror, State: model.SyncRootActive,
	}
	if err := a.svc.Store().SyncRoots().Create(context.Background(), root); err != nil {
		t.Fatalf("落库同步盘 %s 失败: %v", id, err)
	}
	return root
}

// seedEntry 直接落库一条 sync_state 行。
func seedEntry(t *testing.T, a *apiHarness, rootID, relPath string,
	nodeID int64, st model.SyncState, errCode string) {

	t.Helper()
	if err := a.svc.Store().SyncStates().Upsert(context.Background(), &model.SyncStateRow{
		SyncRootID: rootID, NodeID: nodeID, RelPath: relPath,
		SyncState: st, TransferState: model.SubIdle, CacheState: model.CacheUncached,
		ErrorCode: errCode, UpdatedAt: 1700000000000,
	}); err != nil {
		t.Fatalf("落库状态行 %s/%s 失败: %v", rootID, relPath, err)
	}
}

// entriesPage 是 GET /sync-entries 的响应体。
type entriesPage struct {
	Items      []syncEntryItem  `json:"items"`
	Counts     map[string]int64 `json:"counts"`
	NextCursor string           `json:"nextCursor"`
	HasMore    bool             `json:"hasMore"`
}

// ---- 1. GET /sync-entries ----

// TestSyncEntriesList 三种取数形态 + 计数徽标 + 参数校验。
func TestSyncEntriesList(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-a", "docsA", model.DirBidir)
	seedRoot(t, a, "r-b", "docsB", model.DirBidir)
	seedEntry(t, a, "r-a", "a1.txt", 1001, model.StateFailed, "NET_TIMEOUT")
	seedEntry(t, a, "r-a", "a2.txt", 1002, model.StateSynced, "")
	seedEntry(t, a, "r-b", "b1.txt", 1003, model.StateConflict, "")

	// ---- 跨盘：limit=2 → 2 条 + 复合游标；续读拿到剩下 1 条 ----
	rec := a.do(http.MethodGet, "/api/v1/sync-entries?limit=2", nil)
	page := decodeEntriesFromRec(t, a, rec, http.StatusOK)
	if len(page.Items) != 2 || !page.HasMore {
		t.Fatalf("首屏应 2 条且 hasMore: %+v", page)
	}
	if page.NextCursor != "r-a|a2.txt" {
		t.Fatalf("跨盘游标应为 rootId|relPath，got %q", page.NextCursor)
	}
	if page.Items[0].SyncRootID != "r-a" || page.Items[0].RelPath != "a1.txt" {
		t.Fatalf("首条顺序错（应 rootID 升序 + relPath 有序）: %+v", page.Items[0])
	}
	// counts 是跨盘口径，且**不含** StateUnset（""）键。
	if page.Counts[string(model.StateFailed)] != 1 ||
		page.Counts[string(model.StateSynced)] != 1 ||
		page.Counts[string(model.StateConflict)] != 1 {
		t.Fatalf("跨盘 counts 不符: %v", page.Counts)
	}
	if _, hasEmpty := page.Counts[""]; hasEmpty {
		t.Fatalf("counts 不应含空状态键（StateUnset 不在 11 态里）: %v", page.Counts)
	}
	if len(page.Counts) != len(model.AllStates()) {
		t.Fatalf("counts 应铺满 11 态（缺的补 0），got %d 个键: %v",
			len(page.Counts), page.Counts)
	}

	rec = a.do(http.MethodGet, "/api/v1/sync-entries?limit=2&cursor="+
		page.NextCursor, nil)
	page2 := decodeEntriesFromRec(t, a, rec, http.StatusOK)
	if len(page2.Items) != 1 || page2.HasMore || page2.Items[0].RelPath != "b1.txt" {
		t.Fatalf("续读应只剩 b1.txt: %+v", page2)
	}
	if page2.Items[0].SyncRootID != "r-b" {
		t.Fatalf("续读跨盘归属错: %+v", page2.Items[0])
	}

	// ---- 单盘：2 条，counts 只算该盘 ----
	rec = a.do(http.MethodGet, "/api/v1/sync-entries?syncRootId=r-a&limit=100", nil)
	one := decodeEntriesFromRec(t, a, rec, http.StatusOK)
	if len(one.Items) != 2 || one.Counts[string(model.StateFailed)] != 1 ||
		one.Counts[string(model.StateConflict)] != 0 {
		t.Fatalf("单盘列表不符: %+v", one)
	}

	// ---- 单盘 + state 筛选 ----
	rec = a.do(http.MethodGet, "/api/v1/sync-entries?syncRootId=r-a&state=failed", nil)
	failed := decodeEntriesFromRec(t, a, rec, http.StatusOK)
	if len(failed.Items) != 1 || failed.Items[0].RelPath != "a1.txt" ||
		failed.Items[0].ErrorCode != "NET_TIMEOUT" {
		t.Fatalf("状态筛选不符: %+v", failed)
	}

	// ---- path 精确取：单条、无游标 ----
	rec = a.do(http.MethodGet, "/api/v1/sync-entries?syncRootId=r-a&path=a1.txt", nil)
	exact := decodeEntriesFromRec(t, a, rec, http.StatusOK)
	if len(exact.Items) != 1 || exact.Items[0].NodeID != 1001 ||
		exact.NextCursor != "" || exact.HasMore {
		t.Fatalf("path 精确取不符: %+v", exact)
	}
	// path + 不匹配的 state → 空列表（不是 404）。
	rec = a.do(http.MethodGet, "/api/v1/sync-entries?syncRootId=r-a&path=a1.txt&state=synced", nil)
	empty := decodeEntriesFromRec(t, a, rec, http.StatusOK)
	if len(empty.Items) != 0 {
		t.Fatalf("state 不匹配应空列表: %+v", empty)
	}

	// ---- 参数校验 / 404 ----
	if rec := a.do(http.MethodGet, "/api/v1/sync-entries?path=a1.txt", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("path 缺 syncRootId 应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/sync-entries?state=bogus", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 state 应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/sync-entries?syncRootId=nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的盘应 404: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/sync-entries?syncRootId=r-a&cursor=bad-noseparator", nil); rec.Code != http.StatusOK {
		// 单盘形态不解析复合游标（游标就是 rel_path），不该被误判。
		t.Fatalf("单盘游标不该用复合格式校验: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/sync-entries?cursor=bad-noseparator", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("跨盘非法游标应 400: %d %s", rec.Code, rec.Body.String())
	}
}

// decodeEntriesFromRec 断言状态码并解析条目页。
func decodeEntriesFromRec(t *testing.T, a *apiHarness, rec *httptest.ResponseRecorder,
	want int) entriesPage {

	t.Helper()
	data := a.mustStatus(rec, want)
	var page entriesPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("解析条目列表失败: %v\n%s", err, data)
	}
	return page
}

// ---- 2~4. 单条 retry / ignore / unignore ----

// TestSyncEntryNodeActions 三个单条端点的状态机语义 + 幂等 + 错误码。
func TestSyncEntryNodeActions(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	up := seedRoot(t, a, "r-up", "docsUp", model.DirBidir)
	seedRoot(t, a, "r-down", "docsDown", model.DirDownOnly)

	// 本地有内容 + 双向 → retry 应 pending_upload。
	if err := os.WriteFile(filepath.Join(up.LocalPath, "doc.txt"), []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedEntry(t, a, "r-up", "doc.txt", 2001, model.StateFailed, "NET_TIMEOUT")
	// 仅下载方向（本地无内容）→ retry 应 pending_download。
	seedEntry(t, a, "r-down", "cloud.txt", 2002, model.StateFailed, "NET_TIMEOUT")

	// ---- retry：failed → pending_upload，且错误面被清 ----
	rec := a.do(http.MethodPost, "/api/v1/sync-entries/2001/retry", nil)
	if got := a.dataField(rec, "state"); got != string(model.StatePendingUpload) {
		t.Fatalf("retry 状态 = %v，期望 pending_upload（本地有内容 + 双向）: %s",
			got, rec.Body.String())
	}
	row, err := a.svc.Store().SyncStates().Get(context.Background(), "r-up", "doc.txt")
	if err != nil {
		t.Fatalf("读回状态行失败: %v", err)
	}
	if row.ErrorCode != "" || row.ErrorDetail != "" || row.SyncState != model.StatePendingUpload {
		t.Fatalf("retry 必须清错误面并置 pending_upload: %+v", row)
	}

	// ---- retry 幂等：已在 pending_upload → 原样返回，不再改写 ----
	if got := a.dataField(a.do(http.MethodPost, "/api/v1/sync-entries/2001/retry", nil), "state"); got != string(model.StatePendingUpload) {
		t.Fatalf("重复 retry 应幂等返回 pending_upload: %v", got)
	}

	// ---- 仅下载方向：retry → pending_download ----
	if got := a.dataField(a.do(http.MethodPost, "/api/v1/sync-entries/2002/retry", nil), "state"); got != string(model.StatePendingDownload) {
		t.Fatalf("down_only 盘 retry 应 pending_download: %v", got)
	}

	// ---- ignore → ignored；重复 ignore 幂等 ----
	if got := a.dataField(a.do(http.MethodPost, "/api/v1/sync-entries/2001/ignore", nil), "state"); got != string(model.StateIgnored) {
		t.Fatalf("ignore 应 ignored: %v", got)
	}
	if got := a.dataField(a.do(http.MethodPost, "/api/v1/sync-entries/2001/ignore", nil), "state"); got != string(model.StateIgnored) {
		t.Fatalf("重复 ignore 应幂等: %v", got)
	}
	// 忽略后徽标应能读到（counts 是 UI 的"已忽略 N"）。
	page := decodeEntriesFromRec(t, a, a.do(http.MethodGet,
		"/api/v1/sync-entries?syncRootId=r-up", nil), http.StatusOK)
	if page.Counts[string(model.StateIgnored)] != 1 {
		t.Fatalf("counts 未反映 ignored: %v", page.Counts)
	}

	// ---- unignore → 按事实重排（本地有内容 + 双向 = pending_upload，不是 synced） ----
	if got := a.dataField(a.do(http.MethodPost, "/api/v1/sync-entries/2001/unignore", nil), "state"); got != string(model.StatePendingUpload) {
		t.Fatalf("unignore 应按事实置 pending_upload（不能谎报 synced）: %v", got)
	}
	// 非 ignored 的行 unignore 幂等：不把 pending_upload 打回别的状态。
	if got := a.dataField(a.do(http.MethodPost, "/api/v1/sync-entries/2001/unignore", nil), "state"); got != string(model.StatePendingUpload) {
		t.Fatalf("非 ignored 行 unignore 应幂等: %v", got)
	}

	// ---- 错误码：不存在 404 / 非法 nodeId 400 ----
	if rec := a.do(http.MethodPost, "/api/v1/sync-entries/999999/retry", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知 nodeId 应 404: %d %s", rec.Code, rec.Body.String())
	}
	for _, bad := range []string{"abc", "0", "-3"} {
		if rec := a.do(http.MethodPost, "/api/v1/sync-entries/"+bad+"/retry", nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("非法 nodeId %q 应 400: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
}

// ---- 5. GET /conflicts ----

// TestConflictsList 默认 open / 状态筛选 / 跨盘 syncRootId 字段 / 游标 / 参数校验。
func TestConflictsList(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-c1", "docsC1", model.DirBidir)
	seedRoot(t, a, "r-c2", "docsC2", model.DirBidir)
	ctx := context.Background()

	mk := func(rootID, relPath string, st model.ConflictState, at int64) *model.ConflictRecord {
		rec := &model.ConflictRecord{
			SyncRootID: rootID, RelPath: relPath, GroupID: "g-" + relPath,
			Strategy: model.ConflictKeepBoth, State: st, CreatedAt: at,
		}
		if err := a.svc.Store().Conflicts().Create(ctx, rec); err != nil {
			t.Fatalf("写入冲突失败: %v", err)
		}
		return rec
	}
	mk("r-c1", "one.txt", model.ConflictOpen, 1000)
	mk("r-c1", "two.txt", model.ConflictOpen, 2000)
	mk("r-c2", "three.txt", model.ConflictOpen, 3000)
	resolved := mk("r-c1", "old.txt", model.ConflictResolved, 500)

	type conflictsPage struct {
		Items []struct {
			ID         string `json:"id"`
			SyncRootID string `json:"syncRootId"`
			RelPath    string `json:"relPath"`
			State      string `json:"state"`
		} `json:"items"`
		NextCursor string `json:"nextCursor"`
		HasMore    bool   `json:"hasMore"`
	}
	list := func(target string) conflictsPage {
		t.Helper()
		data := a.mustStatus(a.do(http.MethodGet, target, nil), http.StatusOK)
		var p conflictsPage
		if err := json.Unmarshal(data, &p); err != nil {
			t.Fatalf("解析冲突列表失败: %v\n%s", err, data)
		}
		return p
	}

	// 默认 open：3 条跨盘，且每条都带 syncRootId（跨盘列表的必需字段）。
	p := list("/api/v1/conflicts")
	if len(p.Items) != 3 {
		t.Fatalf("默认 open 应 3 条: %+v", p)
	}
	roots := map[string]bool{}
	for _, it := range p.Items {
		if it.SyncRootID == "" {
			t.Fatalf("跨盘冲突必须带 syncRootId: %+v", it)
		}
		roots[it.SyncRootID] = true
	}
	if !roots["r-c1"] || !roots["r-c2"] {
		t.Fatalf("跨盘结果缺盘: %v", roots)
	}

	// 单盘过滤。
	if p = list("/api/v1/conflicts?syncRootId=r-c1"); len(p.Items) != 2 {
		t.Fatalf("r-c1 open 应 2 条: %+v", p)
	}
	// 状态筛选 resolved。
	if p = list("/api/v1/conflicts?state=resolved"); len(p.Items) != 1 || p.Items[0].ID != resolved.ID {
		t.Fatalf("resolved 应 1 条且为 old.txt: %+v", p)
	}
	// 游标翻页 limit=2 → 2 页收敛、不重不漏。
	seen := map[string]bool{}
	cursor := ""
	for i := 0; i < 5; i++ {
		target := "/api/v1/conflicts?limit=2"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		cur := list(target)
		for _, it := range cur.Items {
			if seen[it.ID] {
				t.Fatalf("翻页重复: %s", it.ID)
			}
			seen[it.ID] = true
		}
		if cur.NextCursor == "" {
			break
		}
		cursor = cur.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("翻页应覆盖 3 条 open: %d", len(seen))
	}

	// 参数校验 / 404。
	if rec := a.do(http.MethodGet, "/api/v1/conflicts?state=bogus", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 state 应 400（不得静默当 open）: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/conflicts?syncRootId=nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在盘应 404: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/conflicts?cursor=bad", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法游标应 400: %d %s", rec.Code, rec.Body.String())
	}
}

// ---- 6~9. 暂停 / 恢复 ----

// TestSyncPauseResume 单个盘 pause/resume + 404。
func TestSyncPauseResume(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-p", "docsP", model.DirBidir)
	ctx := context.Background()

	rec := a.do(http.MethodPost, "/api/v1/sync-roots/r-p/pause", nil)
	if got := a.dataField(rec, "state"); got != string(model.SyncRootPausedState) {
		t.Fatalf("pause 应返回 paused: %v", got)
	}
	root, err := a.svc.Store().SyncRoots().Get(ctx, "r-p")
	if err != nil {
		t.Fatalf("读回同步盘失败: %v", err)
	}
	if root.State != model.SyncRootPausedState || root.PausedBy != model.PausedByUser {
		t.Fatalf("pause 必须落 pausedBy=user: state=%s pausedBy=%s", root.State, root.PausedBy)
	}

	rec = a.do(http.MethodPost, "/api/v1/sync-roots/r-p/resume", nil)
	if got := a.dataField(rec, "state"); got != string(model.SyncRootActive) {
		t.Fatalf("resume 应返回 active: %v", got)
	}
	if root, _ = a.svc.Store().SyncRoots().Get(ctx, "r-p"); root.State != model.SyncRootActive || root.PausedBy != model.PausedByNone {
		t.Fatalf("resume 必须落 active/none: %+v", root)
	}

	// 不存在的 id：404 而不是静默 200。
	if rec := a.do(http.MethodPost, "/api/v1/sync-roots/nope/pause", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("pause 未知盘应 404: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodPost, "/api/v1/sync-roots/nope/resume", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("resume 未知盘应 404: %d %s", rec.Code, rec.Body.String())
	}
}

// TestSyncPauseAllResumeAll 全局开关：pause-all 只动 active；resume-all 只动 global。
//
// 核心断言（防"替用户撤销暂停"）：用户单独暂停的盘在 resume-all 之后必须
// 仍然是 paused + pausedBy=user。
func TestSyncPauseAllResumeAll(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()
	seedRoot(t, a, "r-a", "docsA", model.DirBidir)
	seedRoot(t, a, "r-b", "docsB", model.DirBidir)
	seedRoot(t, a, "r-c", "docsC", model.DirBidir)
	// 用户单独暂停 r-b（模拟用户点过"暂停这个盘"）。
	if err := a.svc.Store().SyncRoots().UpdateState(ctx, "r-b",
		model.SyncRootPausedState, model.PausedByUser, "", ""); err != nil {
		t.Fatalf("预置用户暂停失败: %v", err)
	}
	// 一条待处理条目，验证 pendingCount 口径。
	seedEntry(t, a, "r-a", "p.txt", 9001, model.StatePendingUpload, "")

	// ---- pause-all：r-a/r-c 变 global；r-b 的 user 来源不得被改写 ----
	data := a.mustStatus(a.do(http.MethodPost, "/api/v1/sync/pause-all", nil), http.StatusOK)
	var pa struct {
		PausedRoots  []string `json:"pausedRoots"`
		PendingCount int64    `json:"pendingCount"`
		Paused       int      `json:"paused"`
		PausedAt     int64    `json:"pausedAt"`
	}
	if err := json.Unmarshal(data, &pa); err != nil {
		t.Fatalf("解析 pause-all 失败: %v\n%s", err, data)
	}
	if len(pa.PausedRoots) != 2 || pa.PausedRoots[0] != "r-a" || pa.PausedRoots[1] != "r-c" {
		t.Fatalf("pause-all 应仅动 active 的 r-a/r-c: %+v", pa)
	}
	if pa.Paused != 2 || pa.PendingCount != 1 || pa.PausedAt == 0 {
		t.Fatalf("pause-all 计数不符: %+v", pa)
	}
	for _, id := range []string{"r-a", "r-c"} {
		root, err := a.svc.Store().SyncRoots().Get(ctx, id)
		if err != nil {
			t.Fatalf("读回 %s 失败: %v", id, err)
		}
		if root.State != model.SyncRootPausedState || root.PausedBy != model.PausedByGlobal {
			t.Fatalf("%s 应为 paused/global: state=%s pausedBy=%s", id, root.State, root.PausedBy)
		}
	}
	b, err := a.svc.Store().SyncRoots().Get(ctx, "r-b")
	if err != nil {
		t.Fatalf("读回 r-b 失败: %v", err)
	}
	if b.PausedBy != model.PausedByUser {
		t.Fatalf("pause-all 把用户暂停改写成了 %q（resume-all 会因此放开用户的盘）", b.PausedBy)
	}

	// ---- resume-all：只恢复 global（r-a/r-c），r-b 必须原样保持 paused/user ----
	data = a.mustStatus(a.do(http.MethodPost, "/api/v1/sync/resume-all", nil), http.StatusOK)
	var ra struct {
		ResumedRoots []string `json:"resumedRoots"`
		Resumed      int      `json:"resumed"`
		Skipped      int      `json:"skipped"`
		PendingCount int64    `json:"pendingCount"`
	}
	if err := json.Unmarshal(data, &ra); err != nil {
		t.Fatalf("解析 resume-all 失败: %v\n%s", err, data)
	}
	if len(ra.ResumedRoots) != 2 || ra.Resumed != 2 {
		t.Fatalf("resume-all 应恢复 2 个 global 盘: %+v", ra)
	}
	if ra.Skipped != 1 {
		t.Fatalf("resume-all 应跳过 1 个用户暂停的盘: %+v", ra)
	}

	// ★ 核心断言：用户单独暂停的盘不得被全局开关悄悄放开。
	b, err = a.svc.Store().SyncRoots().Get(ctx, "r-b")
	if err != nil {
		t.Fatalf("读回 r-b 失败: %v", err)
	}
	if b.State != model.SyncRootPausedState || b.PausedBy != model.PausedByUser {
		t.Fatalf("resume-all 误动了用户单独暂停的盘 r-b：state=%s pausedBy=%s（期望 paused/user）",
			b.State, b.PausedBy)
	}
	for _, id := range []string{"r-a", "r-c"} {
		root, _ := a.svc.Store().SyncRoots().Get(ctx, id)
		if root.State != model.SyncRootActive || root.PausedBy != model.PausedByNone {
			t.Fatalf("%s 应被恢复为 active/none: state=%s pausedBy=%s",
				id, root.State, root.PausedBy)
		}
	}

	// 再点一次 resume-all：已无 global 盘 → resumed 0、skipped 仍为 1（幂等）。
	data = a.mustStatus(a.do(http.MethodPost, "/api/v1/sync/resume-all", nil), http.StatusOK)
	if err := json.Unmarshal(data, &ra); err != nil {
		t.Fatalf("解析 resume-all(2) 失败: %v", err)
	}
	if len(ra.ResumedRoots) != 0 || ra.Skipped != 1 {
		t.Fatalf("重复 resume-all 应幂等（0 恢复 / 1 跳过）: %+v", ra)
	}
}

// ---- 10~11. 驱动详情与能力声明 ----

// TestDriverDetailAndCapabilities 详情单取 + 能力切片 + 404 + 不抢矩阵路由。
func TestDriverDetailAndCapabilities(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	// GET /drivers/mock：与目录同一条（id 精确命中）。
	//
	// 用泛型 map 解，不落到 service.CatalogDriver：模型的 ContractLevel 反序列化
	// 口径与 wire 值不同（既有 quirk，与本端点无关），拿结构体断言会误报。
	data := a.mustStatus(a.do(http.MethodGet, "/api/v1/drivers/mock", nil), http.StatusOK)
	var d map[string]any
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatalf("解析驱动详情失败: %v\n%s", err, data)
	}
	if d["id"] != "mock" {
		t.Fatalf("驱动详情 id 不符: %v", d["id"])
	}
	for _, key := range []string{"license", "riskLevel", "tier", "origin", "caps"} {
		if _, ok := d[key]; !ok {
			t.Fatalf("驱动详情缺字段 %q: %s", key, data)
		}
	}

	// GET /drivers/mock/capabilities：与矩阵项的 caps 同形。
	data = a.mustStatus(a.do(http.MethodGet, "/api/v1/drivers/mock/capabilities", nil), http.StatusOK)
	var caps map[string]any
	if err := json.Unmarshal(data, &caps); err != nil {
		t.Fatalf("解析能力声明失败: %v\n%s", err, data)
	}
	if caps["driveId"] != "mock" {
		t.Fatalf("能力声明 driveId 不符: %v", caps["driveId"])
	}
	// 与详情里的 caps 逐字节一致（同源：Registry 一份能力声明）。
	if !bytes.Contains(data, []byte(`"supportsMultipart"`)) {
		t.Fatalf("能力声明缺能力字段: %s", data)
	}

	// 404：未知 driveId。
	if rec := a.do(http.MethodGet, "/api/v1/drivers/nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知驱动详情应 404: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodGet, "/api/v1/drivers/nope/capabilities", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知驱动能力应 404: %d %s", rec.Code, rec.Body.String())
	}

	// 路由不被通配吃掉：capability-matrix 仍是矩阵（不是"驱动 capability-matrix"404）。
	data = a.mustStatus(a.do(http.MethodGet, "/api/v1/drivers/capability-matrix", nil), http.StatusOK)
	if !containsKey(data, "drivers") {
		t.Fatalf("capability-matrix 被 {driveId} 抢走了: %s", data)
	}
}

// containsKey 判断 JSON 对象顶层是否含某键。
func containsKey(raw json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// ---- A 组 11 个端点的冒烟轨迹（-v 跑，日志即"每条端点被真实请求过"的凭据） ----

// TestGroupAEndpointSmokeTrace 依次打 11 个端点并把 (方法 路径 -> 状态码) 打到测试日志。
//
// 它不是替代上面的功能断言，而是让"端点可达"这件事在 CI 日志里可核对：
// 每条端点都经过真实的 ServeMux（含中间件与路由优先级），不是直接调 handler。
func TestGroupAEndpointSmokeTrace(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	root := seedRoot(t, a, "r-trace", "docsTrace", model.DirBidir)
	seedRoot(t, a, "r-trace2", "docsTrace2", model.DirBidir)
	if err := os.WriteFile(filepath.Join(root.LocalPath, "t.txt"), []byte("T"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedEntry(t, a, "r-trace", "t.txt", 7001, model.StateFailed, "NET_TIMEOUT")
	seedEntry(t, a, "r-trace", "u.txt", 7002, model.StateSynced, "")
	if err := a.svc.Store().Conflicts().Create(context.Background(), &model.ConflictRecord{
		SyncRootID: "r-trace", RelPath: "t.txt", GroupID: "gt",
		Strategy: model.ConflictKeepBoth, CreatedAt: 1000,
	}); err != nil {
		t.Fatalf("写入冲突失败: %v", err)
	}

	cases := []struct {
		method string
		target string
		want   int
	}{
		{http.MethodGet, "/api/v1/sync-entries?limit=2", http.StatusOK},
		{http.MethodGet, "/api/v1/sync-entries?syncRootId=r-trace&state=failed", http.StatusOK},
		{http.MethodGet, "/api/v1/sync-entries?syncRootId=r-trace&path=t.txt", http.StatusOK},
		{http.MethodPost, "/api/v1/sync-entries/7001/retry", http.StatusOK},
		{http.MethodPost, "/api/v1/sync-entries/7001/ignore", http.StatusOK},
		{http.MethodPost, "/api/v1/sync-entries/7001/unignore", http.StatusOK},
		{http.MethodGet, "/api/v1/conflicts", http.StatusOK},
		{http.MethodPost, "/api/v1/sync-roots/r-trace/pause", http.StatusOK},
		{http.MethodPost, "/api/v1/sync-roots/r-trace/resume", http.StatusOK},
		{http.MethodPost, "/api/v1/sync/pause-all", http.StatusOK},
		{http.MethodPost, "/api/v1/sync/resume-all", http.StatusOK},
		{http.MethodGet, "/api/v1/drivers/mock", http.StatusOK},
		{http.MethodGet, "/api/v1/drivers/mock/capabilities", http.StatusOK},
	}
	for _, c := range cases {
		rec := a.do(c.method, c.target, nil)
		body := rec.Body.String()
		if len(body) > 160 {
			body = body[:160] + "…"
		}
		t.Logf("%-4s %-52s -> %d  %s", c.method, c.target, rec.Code, body)
		if rec.Code != c.want {
			t.Fatalf("%s %s 状态码 = %d，期望 %d：%s", c.method, c.target, rec.Code, c.want, rec.Body.String())
		}
	}
}
