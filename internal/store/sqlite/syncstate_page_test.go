package sqlite

// syncstate_page_test.go：ListPage 游标分页 + 状态筛选的功能面（T-16 验收⑤）。
// 性能面（10 万行 P95）见 states_heavy_test.go（heavy tag 单跑）。

import (
	"context"
	"fmt"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestSyncStateListPage 覆盖：状态筛选 / 游标续读 / 边界（空结果、
// limit 截断、非法 root）。
func TestSyncStateListPage(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-page", "页测试")
	seedSyncRoot(t, db, "r-page", acc)
	ctx := context.Background()

	states := []model.SyncState{model.StateConflict, model.StateSynced, model.StatePendingDownload}
	for k, st := range states {
		for i := 0; i < 10; i++ {
			if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
				SyncRootID: "r-page", RelPath: fmt.Sprintf("dir%02d/f%02d.txt", k, i),
				SyncState: st, TransferState: model.SubIdle, CacheState: model.CacheCached,
				UpdatedAt: int64(1700000000000 + k*10 + i),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 筛选 conflict：10 行，limit=4 → 3 页收敛，rel_path 有序。
	var got []string
	cursor := ""
	for page := 0; ; page++ {
		rows, next, err := db.SyncStates().ListPage(ctx, "r-page",
			string(model.StateConflict), cursor, 4)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) > 4 {
			t.Fatalf("单页超限: %d", len(rows))
		}
		for i := range rows {
			if rows[i].SyncState != model.StateConflict {
				t.Fatalf("筛选泄漏: %+v", rows[i])
			}
			got = append(got, rows[i].RelPath)
		}
		if next == "" {
			break
		}
		cursor = next
		if page > 10 {
			t.Fatal("分页未收敛")
		}
	}
	if len(got) != 10 {
		t.Fatalf("筛选结果应 10 行: %d", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("rel_path 应有序: %v", got)
		}
	}

	// 全量：30 行一页拿完（limit=100），nextCursor 空。
	rows, next, err := db.SyncStates().ListPage(ctx, "r-page", "", "", 100)
	if err != nil || len(rows) != 30 || next != "" {
		t.Fatalf("全量分页: n=%d next=%q err=%v", len(rows), next, err)
	}

	// 空结果：不存在的筛选值。
	rows, next, err = db.SyncStates().ListPage(ctx, "r-page",
		string(model.StatePendingUpload), "", 10)
	if err != nil || len(rows) != 0 || next != "" {
		t.Fatalf("空筛选应 0 行: n=%d next=%q err=%v", len(rows), next, err)
	}

	// 缺 rootID → PARAM_INVALID。
	if _, _, err := db.SyncStates().ListPage(ctx, "", "", "", 10); err == nil {
		t.Fatal("缺 syncRootID 应报错")
	}
}

// TestSyncRootUpdateDirection 方向切换落库。
func TestSyncRootUpdateDirection(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-dir", "方向测试")
	seedSyncRoot(t, db, "r-dir", acc)
	ctx := context.Background()

	if err := db.SyncRoots().UpdateDirection(ctx, "r-dir", model.DirDownOnly); err != nil {
		t.Fatalf("UpdateDirection 失败: %v", err)
	}
	r, err := db.SyncRoots().Get(ctx, "r-dir")
	if err != nil || r.Direction != model.DirDownOnly {
		t.Fatalf("方向未落库: %+v err=%v", r, err)
	}

	// 非法方向 → PARAM_INVALID。
	if err := db.SyncRoots().UpdateDirection(ctx, "r-dir", "sideways"); err == nil {
		t.Fatal("非法方向应报错")
	}
}
