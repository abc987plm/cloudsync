package sqlite

// conflicts_page_test.go：ConflictStore.ListPage 的游标分页（T-41 `GET /conflicts`）。
//
// 重点锁死三件事：
//  1. 排序键 (created_at, id)：同一毫秒建档的多行不重不漏（同批对账建档是常态）；
//  2. 状态筛选与跨盘：state 空串 = 全部、syncRootID 空串 = 全部盘；
//  3. 非法游标 → PARAM_INVALID（不静默当"从头开始"，否则前端翻页会死循环）。

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestConflictListPageCursor 覆盖：按 (created_at,id) 翻页 + 状态筛选 + 跨盘 + 非法游标。
func TestConflictListPageCursor(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-cf", "冲突分页")
	seedSyncRoot(t, db, "r1", acc)
	ctx := context.Background()
	if err := db.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: "r2", AccountID: acc, CloudRelPath: "docs", LocalPath: "D:/tmp/r2",
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("创建第二个同步盘失败: %v", err)
	}

	// 5 行 open（r1 三行、r2 两行）+ 2 行 resolved；其中三行共享同一 created_at，
	// 用于验证 id 作为二级排序键能把它们稳定拆开。
	recs := []*model.ConflictRecord{
		{SyncRootID: "r1", RelPath: "a.txt", GroupID: "g1", CreatedAt: 1000},
		{SyncRootID: "r1", RelPath: "b.txt", GroupID: "g2", CreatedAt: 1000},
		{SyncRootID: "r1", RelPath: "c.txt", GroupID: "g3", CreatedAt: 1000},
		{SyncRootID: "r2", RelPath: "d.txt", GroupID: "g4", CreatedAt: 2000},
		{SyncRootID: "r2", RelPath: "e.txt", GroupID: "g5", CreatedAt: 3000},
	}
	for _, rec := range recs {
		if err := db.Conflicts().Create(ctx, rec); err != nil {
			t.Fatalf("写入冲突失败: %v", err)
		}
	}
	resolved := &model.ConflictRecord{SyncRootID: "r1", RelPath: "old.txt",
		Strategy: model.ConflictKeepBoth, State: model.ConflictResolved, CreatedAt: 500}
	if err := db.Conflicts().Create(ctx, resolved); err != nil {
		t.Fatalf("写入已裁决冲突失败: %v", err)
	}

	// ---- 跨盘 + open：limit=2 逐页走完，5 行不重不漏、顺序 (created_at, id) 递增 ----
	var seen []string
	cursor := ""
	for page := 0; ; page++ {
		rows, next, err := db.Conflicts().ListPage(ctx, "", model.ConflictOpen, cursor, 2)
		if err != nil {
			t.Fatalf("第 %d 页失败: %v", page, err)
		}
		if len(rows) > 2 {
			t.Fatalf("单页超限: %d", len(rows))
		}
		for i := range rows {
			if rows[i].State != model.ConflictOpen {
				t.Fatalf("状态筛选泄漏: %+v", rows[i])
			}
			seen = append(seen, rows[i].ID)
		}
		if next == "" {
			if len(rows) == 0 && page == 0 {
				t.Fatal("不该是空页")
			}
			break
		}
		cursor = next
		if page > 10 {
			t.Fatal("分页未收敛（游标可能没推进）")
		}
	}
	if len(seen) != len(recs) {
		t.Fatalf("翻页行数 = %d，期望 %d（重复或漏行）", len(seen), len(recs))
	}
	uniq := map[string]bool{}
	for _, id := range seen {
		if uniq[id] {
			t.Fatalf("翻页重复行: %s", id)
		}
		uniq[id] = true
	}
	// 首行必须是 created_at 最小的那条（1000 组里 id 最小的），末行是 3000 那条。
	first, _ := db.Conflicts().Get(ctx, seen[0])
	last, _ := db.Conflicts().Get(ctx, seen[len(seen)-1])
	if first.CreatedAt != 1000 || last.CreatedAt != 3000 {
		t.Fatalf("跨盘顺序错: first=%d last=%d", first.CreatedAt, last.CreatedAt)
	}

	// ---- 单盘过滤 ----
	rows, next, err := db.Conflicts().ListPage(ctx, "r2", model.ConflictOpen, "", 10)
	if err != nil {
		t.Fatalf("单盘查询失败: %v", err)
	}
	if len(rows) != 2 || next != "" {
		t.Fatalf("r2 open 应 2 行无下一页: %d next=%q", len(rows), next)
	}
	for i := range rows {
		if rows[i].SyncRootID != "r2" {
			t.Fatalf("跨盘泄漏: %+v", rows[i])
		}
	}

	// ---- 状态筛选：resolved ----
	rows, _, err = db.Conflicts().ListPage(ctx, "", model.ConflictResolved, "", 10)
	if err != nil {
		t.Fatalf("resolved 查询失败: %v", err)
	}
	if len(rows) != 1 || rows[0].RelPath != "old.txt" {
		t.Fatalf("resolved 应 1 行: %+v", rows)
	}

	// ---- 空串状态 = 全部（open 5 + resolved 1） ----
	rows, _, err = db.Conflicts().ListPage(ctx, "", "", "", 100)
	if err != nil {
		t.Fatalf("全状态查询失败: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("全状态应 6 行: %d", len(rows))
	}

	// ---- 不存在的盘：空结果不是错误（API 层自行决定是否 404） ----
	rows, next, err = db.Conflicts().ListPage(ctx, "r-none", model.ConflictOpen, "", 10)
	if err != nil || len(rows) != 0 || next != "" {
		t.Fatalf("不存在盘应空结果: rows=%d next=%q err=%v", len(rows), next, err)
	}

	// ---- 非法游标：PARAM_INVALID，绝不静默从头开始 ----
	for _, bad := range []string{"no-sep", "|id", "abc|id", "123|"} {
		if _, _, err := db.Conflicts().ListPage(ctx, "", model.ConflictOpen, bad, 10); model.CodeOf(err) != model.CodeParamInvalid {
			t.Fatalf("非法游标 %q 应 PARAM_INVALID，got %v", bad, err)
		}
	}
}

// TestConflictListPageLimitClamp limit 的默认/上限钳制（防止一次拉全表）。
func TestConflictListPageLimitClamp(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-cf2", "冲突钳制")
	seedSyncRoot(t, db, "rc", acc)
	ctx := context.Background()

	if err := db.Conflicts().Create(ctx, &model.ConflictRecord{
		SyncRootID: "rc", RelPath: "x.txt", Strategy: model.ConflictKeepBoth, CreatedAt: 1,
	}); err != nil {
		t.Fatalf("写入冲突失败: %v", err)
	}
	// limit=0 → 默认 100（不报错、有结果）；limit 超大 → 钳到 1000（不报错）。
	if rows, _, err := db.Conflicts().ListPage(ctx, "rc", model.ConflictOpen, "", 0); err != nil || len(rows) != 1 {
		t.Fatalf("limit=0 应为默认页: rows=%d err=%v", len(rows), err)
	}
	if rows, _, err := db.Conflicts().ListPage(ctx, "rc", model.ConflictOpen, "", 99999); err != nil || len(rows) != 1 {
		t.Fatalf("超大 limit 应被钳制: rows=%d err=%v", len(rows), err)
	}
}
