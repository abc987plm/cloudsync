package sqlite

// conflicts_test.go：conflicts 表读写与 sync_state.ListByState 的 store 层测试
//（T-15）。

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// seedSyncRoot 写入一个同步盘行（conflicts 的外键目标）。
func seedSyncRoot(t *testing.T, db *DB, id, accID string) {
	t.Helper()
	if err := db.SyncRoots().Create(context.Background(), &model.SyncRoot{
		ID: id, AccountID: accID, LocalPath: "D:/tmp/" + id,
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("创建同步盘失败: %v", err)
	}
}

// TestConflictStoreCRUD 覆盖 Create/Get/GetOpenByPath/ListOpen/CountRecent/
// Resolve/DeleteByRoot 全接口。
func TestConflictStoreCRUD(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	seedSyncRoot(t, db, "r1", acc)
	ctx := context.Background()

	rec := &model.ConflictRecord{
		SyncRootID: "r1", RelPath: "docs/a.txt", GroupID: "g1",
		LocalMtime: 1000, LocalSize: 10, LocalHash: "lh",
		CloudMtime: 2000, CloudSize: 20, CloudHash: "ch",
		BaseHash: "bh", Strategy: model.ConflictKeepBoth,
		CreatedAt: 1700000000000,
	}
	if err := db.Conflicts().Create(ctx, rec); err != nil {
		t.Fatalf("写入冲突失败: %v", err)
	}
	if rec.ID == "" || rec.State != model.ConflictOpen {
		t.Fatalf("Create 应补 ID 与 open 态: %+v", rec)
	}

	// Get / GetOpenByPath。
	got, err := db.Conflicts().Get(ctx, rec.ID)
	if err != nil || got.RelPath != "docs/a.txt" || got.LocalHash != "lh" {
		t.Fatalf("Get 不一致: %+v err=%v", got, err)
	}
	byPath, err := db.Conflicts().GetOpenByPath(ctx, "r1", "docs/a.txt")
	if err != nil || byPath.ID != rec.ID {
		t.Fatalf("GetOpenByPath 失败: %+v err=%v", byPath, err)
	}
	// 不同路径无 open 记录。
	if _, err := db.Conflicts().GetOpenByPath(ctx, "r1", "docs/b.txt"); err == nil {
		t.Fatal("无冲突路径应返回 NotFound")
	}

	// ListOpen（按 created_at ASC）。
	rec2 := &model.ConflictRecord{SyncRootID: "r1", RelPath: "b.txt",
		GroupID: "g2", CreatedAt: 1700000001000}
	if err := db.Conflicts().Create(ctx, rec2); err != nil {
		t.Fatal(err)
	}
	open, err := db.Conflicts().ListOpen(ctx, "r1")
	if err != nil || len(open) != 2 || open[0].RelPath != "docs/a.txt" {
		t.Fatalf("ListOpen 顺序/数量错误: %d err=%v", len(open), err)
	}

	// CountRecent：窗口过滤。
	cnt, err := db.Conflicts().CountRecent(ctx, "r1", "b.txt",
		1700000000000, 1700000002000)
	if err != nil || cnt != 1 {
		t.Fatalf("CountRecent = %d err=%v", cnt, err)
	}
	cnt, _ = db.Conflicts().CountRecent(ctx, "r1", "b.txt",
		1700000002000, 1700000003000)
	if cnt != 0 {
		t.Fatalf("窗口外应为 0，got %d", cnt)
	}

	// Resolve：open → resolved；重复裁决 → SYS_CONFLICT_GONE。
	if err := db.Conflicts().Resolve(ctx, rec.ID, model.ResolveLocalWin, 1700000003000); err != nil {
		t.Fatalf("Resolve 失败: %v", err)
	}
	fixed, _ := db.Conflicts().Get(ctx, rec.ID)
	if fixed.State != model.ConflictResolved || fixed.Resolution != model.ResolveLocalWin ||
		fixed.ResolvedAt != 1700000003000 {
		t.Fatalf("裁决未落库: %+v", fixed)
	}
	if err := db.Conflicts().Resolve(ctx, rec.ID, model.ResolveCloudWin, 1700000004000); err == nil ||
		model.CodeOf(err) != model.CodeSysConflictGone {
		t.Fatalf("重复裁决应 SYS_CONFLICT_GONE，got %v", err)
	}

	// ignore 裁决 → ignored 态。
	if err := db.Conflicts().Resolve(ctx, rec2.ID, model.ResolveIgnore, 1700000004000); err != nil {
		t.Fatal(err)
	}
	if ig, _ := db.Conflicts().Get(ctx, rec2.ID); ig.State != model.ConflictIgnored {
		t.Fatalf("ignore 应置 ignored: %+v", ig)
	}

	// DeleteByRoot。
	n, err := db.Conflicts().DeleteByRoot(ctx, "r1")
	if err != nil || n != 2 {
		t.Fatalf("DeleteByRoot = %d err=%v", n, err)
	}
	open, _ = db.Conflicts().ListOpen(ctx, "r1")
	if len(open) != 0 {
		t.Fatalf("清空后应无记录: %d", len(open))
	}
}

// TestSyncStateListByState 校验删除传播消费面：按状态列举 + updated_at 排序。
func TestSyncStateListByState(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	seedSyncRoot(t, db, "r1", acc)
	ctx := context.Background()

	// 三条 pending_delete（不同 updated_at）+ 一条 synced（应被过滤）。
	for i, rel := range []string{"c.txt", "a.txt", "b.txt"} {
		if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
			SyncRootID: "r1", RelPath: rel,
			SyncState: model.StatePendingDelete, TransferState: model.SubIdle,
			UpdatedAt: int64(1700000000000 + i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "ok.txt",
		SyncState: model.StateSynced, UpdatedAt: 1700000000000,
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := db.SyncStates().ListByState(ctx, "r1", model.StatePendingDelete, 0)
	if err != nil {
		t.Fatalf("ListByState 失败: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("应 3 条 pending_delete，got %d", len(rows))
	}
	// updated_at ASC：a.txt 先于 b.txt 先于 c.txt（写入序与字母序相反，验证排序）。
	if rows[0].RelPath != "c.txt" || rows[2].RelPath != "b.txt" {
		t.Fatalf("应按 updated_at ASC: %s, %s, %s", rows[0].RelPath, rows[1].RelPath, rows[2].RelPath)
	}

	// limit 生效。
	rows, _ = db.SyncStates().ListByState(ctx, "r1", model.StatePendingDelete, 2)
	if len(rows) != 2 {
		t.Fatalf("limit=2 应截断，got %d", len(rows))
	}
}
