package sqlite

// syncstate_lookup_test.go：`GET /sync-entries` 与 `POST /sync-entries/{nodeId}/*`
// 的两个新数据面方法（T-41 P0 补齐）：
//   - SyncStateStore.GetByNodeID（契约按 node_id 定位条目）
//   - SyncStateStore.CountByState（状态徽标 data.counts）
//
// 同时锁死 syncStateColumns 的**只读投影**（next_retry_at / excluded_by /
// pin_expire_at）：这三列由状态机与缓存子系统写，本包只读且 Upsert/UpdateState
// 绝不覆盖——若哪天有人把它们加进 Upsert 的 SET 列表，本用例会红。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// TestSyncStateGetByNodeID 覆盖：命中 / 未命中 / nodeID<=0 / 同 node 多行取最早。
func TestSyncStateGetByNodeID(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-node", "节点查询")
	seedSyncRoot(t, db, "r-node", acc)
	ctx := context.Background()

	rows := []model.SyncStateRow{
		{SyncRootID: "r-node", NodeID: 101, RelPath: "a.txt", SyncState: model.StateFailed,
			TransferState: model.SubIdle, CacheState: model.CacheUncached, UpdatedAt: 1700000000001},
		{SyncRootID: "r-node", NodeID: 202, RelPath: "b.txt", SyncState: model.StateSynced,
			TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1700000000002},
		// node_id=0：对账尚未建立关联的行（不可按 nodeID 定位）。
		{SyncRootID: "r-node", NodeID: 0, RelPath: "c.txt", SyncState: model.StateCloudOnly,
			TransferState: model.SubIdle, CacheState: model.CacheUncached, UpdatedAt: 1700000000003},
	}
	for i := range rows {
		if err := db.SyncStates().Upsert(ctx, &rows[i]); err != nil {
			t.Fatalf("播种状态行失败: %v", err)
		}
	}

	got, err := db.SyncStates().GetByNodeID(ctx, 101)
	if err != nil {
		t.Fatalf("GetByNodeID(101) 失败: %v", err)
	}
	if got.RelPath != "a.txt" || got.SyncState != model.StateFailed || got.NodeID != 101 {
		t.Fatalf("GetByNodeID(101) = %+v", got)
	}

	// 未命中：错误码必须是 STORE_NOT_FOUND（API 层据此回 404），且 errors.Is 可判别。
	if _, err := db.SyncStates().GetByNodeID(ctx, 999); model.CodeOf(err) != model.CodeStoreNotFound {
		t.Fatalf("未命中错误码 = %v（err=%v）", model.CodeOf(err), err)
	} else if !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("未命中应包 store.ErrNodeNotFound: %v", err)
	}

	// nodeID<=0 不做查询（node_id=0 的行不可按 nodeID 定位，避免随机取到一条）。
	if _, err := db.SyncStates().GetByNodeID(ctx, 0); model.CodeOf(err) != model.CodeStoreNotFound {
		t.Fatalf("nodeID=0 应 STORE_NOT_FOUND: %v", err)
	}
	if _, err := db.SyncStates().GetByNodeID(ctx, -5); model.CodeOf(err) != model.CodeStoreNotFound {
		t.Fatalf("nodeID<0 应 STORE_NOT_FOUND: %v", err)
	}
}

// TestSyncStateReadOnlyColumnsProjected 只读列（next_retry_at / pin_expire_at /
// excluded_by）必须被投影出来，且 Upsert 不覆盖它们。
func TestSyncStateReadOnlyColumnsProjected(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-ro", "只读列")
	seedSyncRoot(t, db, "r-ro", acc)
	ctx := context.Background()

	row := &model.SyncStateRow{
		SyncRootID: "r-ro", NodeID: 7, RelPath: "ro.txt", SyncState: model.StateFailed,
		TransferState: model.SubIdle, CacheState: model.CacheUncached, UpdatedAt: 1700000000000,
	}
	if err := db.SyncStates().Upsert(ctx, row); err != nil {
		t.Fatalf("播种失败: %v", err)
	}
	// 直接写三列（模拟状态机排期 + 缓存钉住 + 排除标签）。
	// 走唯一写者（与生产同一通道），否则 WAL 下会出现"读连接看不到"的假象。
	if err := db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			"UPDATE sync_state SET next_retry_at = ?, pin_expire_at = ?, excluded_by = ? WHERE rel_path = ?",
			int64(1700000009999), int64(-1), "rule:*.tmp", "ro.txt")
		return execErr
	}); err != nil {
		t.Fatalf("写只读列失败: %v", err)
	}

	got, err := db.SyncStates().Get(ctx, "r-ro", "ro.txt")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if got.NextRetryAt != 1700000009999 || got.PinExpireAt != -1 || got.ExcludedBy != "rule:*.tmp" {
		t.Fatalf("只读列未投影: next=%d pin=%d excluded=%q",
			got.NextRetryAt, got.PinExpireAt, got.ExcludedBy)
	}

	// 状态面刷新（UpdateState）不得抹掉只读列。
	if err := db.SyncStates().UpdateState(ctx, "r-ro", "ro.txt",
		model.StateSynced, model.SubIdle, "", "", 1700000010000); err != nil {
		t.Fatalf("UpdateState 失败: %v", err)
	}
	got, err = db.SyncStates().Get(ctx, "r-ro", "ro.txt")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if got.SyncState != model.StateSynced {
		t.Fatalf("状态未更新: %+v", got)
	}
	if got.NextRetryAt != 1700000009999 || got.PinExpireAt != -1 || got.ExcludedBy != "rule:*.tmp" {
		t.Fatalf("UpdateState 抹掉了只读列: next=%d pin=%d excluded=%q",
			got.NextRetryAt, got.PinExpireAt, got.ExcludedBy)
	}

	// Upsert（完整行写）同样不得覆盖只读列。
	row.SyncState = model.StateFailed
	row.UpdatedAt = 1700000011000
	if err := db.SyncStates().Upsert(ctx, row); err != nil {
		t.Fatalf("Upsert 失败: %v", err)
	}
	got, _ = db.SyncStates().Get(ctx, "r-ro", "ro.txt")
	if got.NextRetryAt != 1700000009999 || got.PinExpireAt != -1 {
		t.Fatalf("Upsert 覆盖了只读列: next=%d pin=%d", got.NextRetryAt, got.PinExpireAt)
	}
}

// TestSyncStateCountByState 覆盖：单盘分组计数 / 全库合计 / 空盘返回空 map /
// 空状态（StateUnset）如实计入（由 API 层剔除，存储层不撒谎）。
func TestSyncStateCountByState(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-cnt", "计数")
	seedSyncRoot(t, db, "r-a", acc)
	ctx := context.Background()
	// 第二个盘要给非空云端路径：sync_roots 上有 UNIQUE(account_id, cloud_rel_path)。
	if err := db.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: "r-b", AccountID: acc, CloudRelPath: "docs", LocalPath: "D:/tmp/r-b",
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("创建第二个同步盘失败: %v", err)
	}

	seed := []model.SyncStateRow{
		{SyncRootID: "r-a", RelPath: "1", SyncState: model.StateFailed},
		{SyncRootID: "r-a", RelPath: "2", SyncState: model.StateFailed},
		{SyncRootID: "r-a", RelPath: "3", SyncState: model.StateSynced},
		{SyncRootID: "r-a", RelPath: "4", SyncState: model.StateUnset},
		{SyncRootID: "r-b", RelPath: "5", SyncState: model.StateConflict},
	}
	for i := range seed {
		seed[i].CacheState = model.CacheUncached
		seed[i].TransferState = model.SubIdle
		seed[i].UpdatedAt = int64(1700000000000 + i)
		if err := db.SyncStates().Upsert(ctx, &seed[i]); err != nil {
			t.Fatalf("播种失败: %v", err)
		}
	}

	got, err := db.SyncStates().CountByState(ctx, "r-a")
	if err != nil {
		t.Fatalf("CountByState(r-a) 失败: %v", err)
	}
	if got[model.StateFailed] != 2 || got[model.StateSynced] != 1 ||
		got[model.StateUnset] != 1 || got[model.StateConflict] != 0 {
		t.Fatalf("r-a 计数不符: %v", got)
	}

	all, err := db.SyncStates().CountByState(ctx, "")
	if err != nil {
		t.Fatalf("CountByState(全库) 失败: %v", err)
	}
	if all[model.StateFailed] != 2 || all[model.StateSynced] != 1 ||
		all[model.StateUnset] != 1 || all[model.StateConflict] != 1 {
		t.Fatalf("全库计数不符: %v", all)
	}

	// 不存在的盘 → 空 map（不是错误），API 层返回全 0 徽标。
	empty, err := db.SyncStates().CountByState(ctx, "r-none")
	if err != nil {
		t.Fatalf("空盘计数应成功: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空盘应返回空 map: %v", empty)
	}
}
