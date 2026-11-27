package sqlite

// 本文件覆盖第二批新增的 accessor：GetByCloudID / 软删恢复 / FRN 索引 / 传输任务与分片。

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// mkNode 写入一个节点并返回 ID。
func mkNode(t *testing.T, db *DB, accID string, parent *int64, relPath string, isDir bool, cloudID string) int64 {
	t.Helper()
	id, err := db.Nodes().Upsert(context.Background(), &model.Node{
		AccountID: accID, ParentID: parent, RelPath: relPath,
		Name: baseNameOf(relPath), IsDir: isDir, CloudID: cloudID,
		Size: 10, SizeKnown: true, ChildCount: -1,
	})
	if err != nil {
		t.Fatalf("写入节点 %s 失败: %v", relPath, err)
	}
	return id
}

// baseNameOf 取路径最后一段。
func baseNameOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}

// TestGetByCloudID 覆盖三种返回约定：命中 / 不存在 / 已软删。
func TestGetByCloudID(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	ctx := context.Background()

	id := mkNode(t, db, acc, nil, "docs/a.txt", false, "cid-1")

	got, err := db.Nodes().GetByCloudID(ctx, acc, "cid-1")
	if err != nil {
		t.Fatalf("命中时不应报错: %v", err)
	}
	if got.ID != id || got.RelPath != "docs/a.txt" {
		t.Fatalf("读错节点: %+v", got)
	}

	// 不存在：必须能 errors.Is(ErrNodeNotFound)。
	if _, err := db.Nodes().GetByCloudID(ctx, acc, "cid-missing"); !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("不存在应返回 ErrNodeNotFound，实际 %v", err)
	}
	// 空参数直接判定不存在，不能拿空串去查（会误命中 cloud_id 为 NULL 的行）。
	if _, err := db.Nodes().GetByCloudID(ctx, acc, ""); !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("空 cloudID 应返回 ErrNodeNotFound，实际 %v", err)
	}

	// 软删后：必须"同时"拿到节点与 ErrNodeTrashed（上层要读 size/hash 做墓碑比对）。
	if err := db.Nodes().SoftDelete(ctx, id, nowMillis()); err != nil {
		t.Fatalf("软删失败: %v", err)
	}
	node, err := db.Nodes().GetByCloudID(ctx, acc, "cid-1")
	if !errors.Is(err, store.ErrNodeTrashed) {
		t.Fatalf("软删后应返回 ErrNodeTrashed，实际 %v", err)
	}
	if node == nil || !node.IsTrashed || node.Size != 10 {
		t.Fatalf("软删后仍应返回节点本体（IsTrashed=true），实际 %+v", node)
	}
	// 恢复后重新可用。
	if err := db.Nodes().RestoreSoftDeleted(ctx, id); err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if _, err := db.Nodes().GetByCloudID(ctx, acc, "cid-1"); err != nil {
		t.Fatalf("恢复后应命中: %v", err)
	}
}

// TestSoftDeleteCascadesSubtree 目录软删必须连带子树，且不误伤同前缀的其他目录。
func TestSoftDeleteCascadesSubtree(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	ctx := context.Background()

	dirID := mkNode(t, db, acc, nil, "a", true, "cid-dir")
	mkNode(t, db, acc, &dirID, "a/1.txt", false, "cid-1")
	mkNode(t, db, acc, &dirID, "a/sub/2.txt", false, "cid-2")
	// 陷阱：同前缀的兄弟目录 "ab" 不能被连带删除。
	mkNode(t, db, acc, nil, "ab/3.txt", false, "cid-3")
	// 陷阱：名字里带下划线（LIKE 的通配符）不能影响匹配。
	mkNode(t, db, acc, nil, "a_b/x.txt", false, "cid-4")

	if err := db.Nodes().SoftDelete(ctx, dirID, nowMillis()); err != nil {
		t.Fatalf("软删目录失败: %v", err)
	}
	for _, cid := range []string{"cid-dir", "cid-1", "cid-2"} {
		if _, err := db.Nodes().GetByCloudID(ctx, acc, cid); !errors.Is(err, store.ErrNodeTrashed) {
			t.Fatalf("%s 应已被连带软删，实际 %v", cid, err)
		}
	}
	for _, cid := range []string{"cid-3", "cid-4"} {
		if _, err := db.Nodes().GetByCloudID(ctx, acc, cid); err != nil {
			t.Fatalf("%s 不应被连带删除，实际 %v", cid, err)
		}
	}
	// 软删是幂等的。
	if err := db.Nodes().SoftDelete(ctx, dirID, nowMillis()); err != nil {
		t.Fatalf("重复软删应幂等: %v", err)
	}
	// 对不存在的 ID 软删要给出可判别的错误。
	if err := db.Nodes().SoftDelete(ctx, 999999, nowMillis()); !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("不存在的节点应返回 ErrNodeNotFound，实际 %v", err)
	}
}

// TestUpdateChildCount 校验目录摘要写入（child_count=-1 表示未完全枚举）。
func TestUpdateChildCount(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	ctx := context.Background()
	id := mkNode(t, db, acc, nil, "d", true, "cid-d")

	if err := db.Nodes().UpdateChildCount(ctx, id, 42, 1700000000000, "etag-1"); err != nil {
		t.Fatalf("写入目录摘要失败: %v", err)
	}
	n, err := db.Nodes().GetByID(ctx, id)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if n.ChildCount != 42 || n.DirLoadedAt != 1700000000000 || n.DirEtag != "etag-1" {
		t.Fatalf("目录摘要不一致: %+v", n)
	}
	// etag 置空（枚举失效时清空）。
	if err := db.Nodes().UpdateChildCount(ctx, id, -1, 0, ""); err != nil {
		t.Fatalf("清空目录摘要失败: %v", err)
	}
	n, _ = db.Nodes().GetByID(ctx, id)
	if n.ChildCount != -1 || n.DirEtag != "" {
		t.Fatalf("清空后不一致: %+v", n)
	}
}

// TestUpdateChildCountByPath 校验对账批量目录摘要写入与子项延迟挂父（T-14）。
func TestUpdateChildCountByPath(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	ctx := context.Background()

	// 模拟对账扫描期的落库形态：根行 + 目录行 + 子项行，parent_id 全部留空。
	batch := []model.Node{
		{AccountID: acc, RelPath: "", Name: ".", IsDir: true, Origin: model.OriginCloudScan},
		{AccountID: acc, RelPath: "d", Name: "d", IsDir: true, Origin: model.OriginCloudScan},
		{AccountID: acc, RelPath: "d/a.txt", Name: "a.txt", Origin: model.OriginCloudScan},
		{AccountID: acc, RelPath: "d/b.txt", Name: "b.txt", Origin: model.OriginCloudScan},
		{AccountID: acc, RelPath: "d/sub", Name: "sub", IsDir: true, Origin: model.OriginCloudScan},
		{AccountID: acc, RelPath: "top.txt", Name: "top.txt", Origin: model.OriginCloudScan},
	}
	if err := db.Nodes().UpsertBatch(ctx, batch); err != nil {
		t.Fatalf("批量落库失败: %v", err)
	}

	// 一个批量调用同时完成：目录摘要（d）+ 子项挂父 + 根摘要与根子项挂父。
	markers := []store.DirMarker{
		{RelPath: "d", ChildCount: 3, LoadedAt: 1700000000000, Etag: "reconcile",
			ChildRelPaths: []string{"d/a.txt", "d/b.txt", "d/sub"}},
		{RelPath: "", ChildCount: 2, LoadedAt: 1700000000000, Etag: "reconcile",
			ChildRelPaths: []string{"d", "top.txt"}},
	}
	if err := db.Nodes().UpdateChildCountByPath(ctx, acc, markers); err != nil {
		t.Fatalf("批量目录摘要失败: %v", err)
	}

	dir, err := db.Nodes().GetByPath(ctx, acc, "d")
	if err != nil {
		t.Fatalf("读目录行失败: %v", err)
	}
	if dir.ChildCount != 3 || dir.DirLoadedAt != 1700000000000 || dir.DirEtag != "reconcile" {
		t.Fatalf("目录摘要不一致: %+v", dir)
	}
	root, err := db.Nodes().GetByPath(ctx, acc, "")
	if err != nil {
		t.Fatalf("读根行失败: %v", err)
	}
	if root.ChildCount != 2 || root.DirLoadedAt != 1700000000000 {
		t.Fatalf("根摘要不一致: %+v", root)
	}

	// 子项挂父：三个子项 + 根的两个子项。
	for _, rel := range []string{"d/a.txt", "d/b.txt", "d/sub"} {
		n, gerr := db.Nodes().GetByPath(ctx, acc, rel)
		if gerr != nil {
			t.Fatalf("读子项 %s 失败: %v", rel, gerr)
		}
		if n.ParentID == nil || *n.ParentID != dir.ID {
			t.Fatalf("子项 %s 未挂到正确父级: %+v", rel, n.ParentID)
		}
	}
	for _, rel := range []string{"d", "top.txt"} {
		n, gerr := db.Nodes().GetByPath(ctx, acc, rel)
		if gerr != nil {
			t.Fatalf("读子项 %s 失败: %v", rel, gerr)
		}
		if n.ParentID == nil || *n.ParentID != root.ID {
			t.Fatalf("根子项 %s 未挂到根: %+v", rel, n.ParentID)
		}
	}

	// 幂等重放：已有 parent_id 不被改写（不应报错、父级不变）。
	if err := db.Nodes().UpdateChildCountByPath(ctx, acc, markers); err != nil {
		t.Fatalf("重放应幂等: %v", err)
	}
	n, _ := db.Nodes().GetByPath(ctx, acc, "d/a.txt")
	if n.ParentID == nil || *n.ParentID != dir.ID {
		t.Fatalf("重放后父级被破坏: %+v", n)
	}

	// 边界：空 marker 不做事；缺 accountID 报参数错误。
	if err := db.Nodes().UpdateChildCountByPath(ctx, acc, nil); err != nil {
		t.Fatalf("空 marker 应为 no-op: %v", err)
	}
	if err := db.Nodes().UpdateChildCountByPath(ctx, "", markers); err == nil {
		t.Fatal("缺 accountID 应报参数错误")
	}
}

// TestUSNIndex 覆盖 FRN 索引的写入、乱序保护与整卷清理。
func TestUSNIndex(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const vol uint64 = 0x1234

	entries := []model.USNFrnEntry{
		{FRN: 100, VolumeID: vol, ParentFRN: 5, Name: "a.txt", UpdatedUSN: 10},
		{FRN: 101, VolumeID: vol, ParentFRN: 5, Name: "b.txt", UpdatedUSN: 11},
		{FRN: 5, VolumeID: vol, ParentFRN: 5, Name: "docs", IsDir: true, UpdatedUSN: 9},
	}
	if err := db.USNIndex().Upsert(ctx, entries); err != nil {
		t.Fatalf("写入 FRN 索引失败: %v", err)
	}
	if n, err := db.USNIndex().Count(ctx); err != nil || n != 3 {
		t.Fatalf("Count = %d, %v", n, err)
	}

	got, err := db.USNIndex().LookupByFRN(ctx, vol, 100)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got.Name != "a.txt" || got.ParentFRN != 5 {
		t.Fatalf("查询结果错误: %+v", got)
	}

	// 更新的 USN 覆盖（重命名 a.txt → c.txt）。
	if err := db.USNIndex().Upsert(ctx, []model.USNFrnEntry{
		{FRN: 100, VolumeID: vol, ParentFRN: 5, Name: "c.txt", UpdatedUSN: 20},
	}); err != nil {
		t.Fatalf("更新 FRN 失败: %v", err)
	}
	got, _ = db.USNIndex().LookupByFRN(ctx, vol, 100)
	if got.Name != "c.txt" {
		t.Fatalf("新事件未生效: %+v", got)
	}

	// 更旧的事件必须被忽略（乱序保护）。
	if err := db.USNIndex().Upsert(ctx, []model.USNFrnEntry{
		{FRN: 100, VolumeID: vol, ParentFRN: 5, Name: "old.txt", UpdatedUSN: 15},
	}); err != nil {
		t.Fatalf("旧事件写入应成功但被忽略: %v", err)
	}
	got, _ = db.USNIndex().LookupByFRN(ctx, vol, 100)
	if got.Name != "c.txt" {
		t.Fatalf("旧事件覆盖了新事件（乱序保护失效）: %+v", got)
	}

	// 子项查询。
	kids, err := db.USNIndex().LookupChildren(ctx, vol, 5)
	if err != nil {
		t.Fatalf("查询子项失败: %v", err)
	}
	if len(kids) != 3 {
		t.Fatalf("子项数 = %d，期望 3", len(kids))
	}

	// 不存在的 FRN。
	if _, err := db.USNIndex().LookupByFRN(ctx, vol, 999); !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("不存在应返回 ErrNodeNotFound，实际 %v", err)
	}

	// 整卷清理（换盘/卷卸载）。
	n, err := db.USNIndex().DeleteByVolume(ctx, vol)
	if err != nil || n != 3 {
		t.Fatalf("DeleteByVolume = %d, %v", n, err)
	}
	if c, _ := db.USNIndex().Count(ctx); c != 0 {
		t.Fatalf("清理后应为 0，实际 %d", c)
	}
}

// TestTransferTaskLifecycle 覆盖任务入队 → 运行 → 进度 → 终态 → 重启降级。
func TestTransferTaskLifecycle(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	ctx := context.Background()
	now := nowMillis()

	task := &model.TransferTask{
		ID: "t-1", Kind: model.TransferUpload, Priority: 100,
		AccountID: acc, DriveID: "mock",
		SrcPath: "/local/a.bin", DstPath: "/mock/acc-1/a.bin", FileKey: "fk-1",
		Size: 1000, PlanJSON: `{"chunkSize":500,"chunkCount":2}`, ChunkCount: 2, ChunkSize: 500,
	}
	if err := db.Transfers().Create(ctx, task); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	// 重复 ID 必须报错（便于发现重复入队）。
	if err := db.Transfers().Create(ctx, task); err == nil {
		t.Fatal("重复创建应报错")
	}

	got, err := db.Transfers().Get(ctx, "t-1")
	if err != nil {
		t.Fatalf("读取任务失败: %v", err)
	}
	if got.State != model.TransferQueued || got.MaxAttempt != 5 {
		t.Fatalf("默认值未填充: %+v", got)
	}

	// 队列取任务。
	next, err := db.Transfers().NextQueued(ctx, now)
	if err != nil || next == nil {
		t.Fatalf("取队首失败: %v %v", next, err)
	}
	if next.ID != "t-1" {
		t.Fatalf("队首 = %s", next.ID)
	}

	// 标记运行 → 再标记必须失败（守卫防 started_at 被覆盖）。
	if err := db.Transfers().MarkRunning(ctx, "t-1", now); err != nil {
		t.Fatalf("MarkRunning 失败: %v", err)
	}
	if err := db.Transfers().MarkRunning(ctx, "t-1", now+1); !errors.Is(err, store.ErrConcurrentModified) {
		t.Fatalf("重复 MarkRunning 应返回 ErrConcurrentModified，实际 %v", err)
	}

	// 进度与位图。
	bm := []byte{0b0000_0001}
	if err := db.Transfers().SaveProgress(ctx, "t-1", 500, bm, "sess-1", 1, nil); err != nil {
		t.Fatalf("保存进度失败: %v", err)
	}
	got, _ = db.Transfers().Get(ctx, "t-1")
	if got.UploadedBytes != 500 || got.RemoteSession != "sess-1" || len(got.ChunkBitmap) != 1 || got.Attempt != 1 {
		t.Fatalf("进度未落库: %+v", got)
	}

	// 计数。
	counts, err := db.Transfers().CountByState(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts[model.TransferRunning] != 1 {
		t.Fatalf("running 计数 = %d", counts[model.TransferRunning])
	}

	// 列表（按状态过滤）。
	list, err := db.Transfers().List(ctx, store.TransferQuery{States: []model.TransferState{model.TransferRunning}})
	if err != nil || len(list) != 1 {
		t.Fatalf("按状态过滤失败: %d %v", len(list), err)
	}
	list, _ = db.Transfers().List(ctx, store.TransferQuery{States: []model.TransferState{model.TransferQueued}})
	if len(list) != 0 {
		t.Fatalf("queued 应为空，实际 %d", len(list))
	}

	// 终态。
	if err := db.Transfers().SetState(ctx, "t-1", model.TransferDone, "", "", now+10); err != nil {
		t.Fatalf("写终态失败: %v", err)
	}
	got, _ = db.Transfers().Get(ctx, "t-1")
	if got.State != model.TransferDone || got.FinishedAt != now+10 {
		t.Fatalf("终态未写入: %+v", got)
	}

	// 重启降级：running → queued。
	//
	// 注意：`MarkRunning` 的守卫已收紧为 `state = 'queued'`（任务级暂停需要，
	// 见 internal/transport/control.go）。真实重启时任务本就在 queued，或
	// 由 ResetRunningToQueued 把幽灵 running 降级；**不存在"从 done 直接标
	// running"这条路径**（引擎的 runTask 在调 MarkRunning 之前就断言了
	// state==queued）。旧守卫 `state <> 'running'` 让这个非法迁移静默成功，
	// 本用例因此长期"绿"着——先拉回 queued 才是它真正想测的场景。
	if err := db.Transfers().SetState(ctx, "t-1", model.TransferQueued, "", "", 0); err != nil {
		t.Fatalf("重置为排队失败: %v", err)
	}
	if err := db.Transfers().MarkRunning(ctx, "t-1", now+20); err != nil {
		t.Fatalf("重新标记运行失败: %v", err)
	}
	n, err := db.Transfers().ResetRunningToQueued(ctx)
	if err != nil || n != 1 {
		t.Fatalf("ResetRunningToQueued = %d, %v", n, err)
	}
	got, _ = db.Transfers().Get(ctx, "t-1")
	if got.State != model.TransferQueued {
		t.Fatalf("降级后状态 = %s", got.State)
	}

	// 删除。
	if err := db.Transfers().Delete(ctx, "t-1"); err != nil {
		t.Fatalf("删除任务失败: %v", err)
	}
	if _, err := db.Transfers().Get(ctx, "t-1"); !errors.Is(err, store.ErrTransferNotFound) {
		t.Fatalf("删除后应返回 ErrTransferNotFound，实际 %v", err)
	}
}

// TestTransferChunks 覆盖分片明细的批量写入、单条更新与状态统计。
func TestTransferChunks(t *testing.T) {
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-1", "主账号")
	ctx := context.Background()
	now := nowMillis()

	if err := db.Transfers().Create(ctx, &model.TransferTask{
		ID: "t-2", Kind: model.TransferUpload, AccountID: acc, DriveID: "mock",
		SrcPath: "/l", DstPath: "/r", FileKey: "fk-2", Size: 1000,
		PlanJSON: "{}", ChunkCount: 3, ChunkSize: 400,
	}); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}

	chunks := []model.Chunk{
		{TaskID: "t-2", PartNo: 0, Offset: 0, Length: 400, State: "pending"},
		{TaskID: "t-2", PartNo: 1, Offset: 400, Length: 400, State: "pending"},
		{TaskID: "t-2", PartNo: 2, Offset: 800, Length: 200, State: "pending"},
	}
	if err := db.Chunks().PutChunks(ctx, chunks); err != nil {
		t.Fatalf("写入分片失败: %v", err)
	}
	got, err := db.Chunks().ListChunks(ctx, "t-2")
	if err != nil {
		t.Fatalf("读取分片失败: %v", err)
	}
	if len(got) != 3 || got[2].Length != 200 {
		t.Fatalf("分片内容错误: %+v", got)
	}

	// 更新单个分片为 done（带 etag、尝试次数）。
	if err := db.Chunks().UpdateChunk(ctx, "t-2", 1, "done", "etag-1", 2, now); err != nil {
		t.Fatalf("更新分片失败: %v", err)
	}
	counts, err := db.Chunks().CountByState(ctx, "t-2")
	if err != nil {
		t.Fatalf("统计分片失败: %v", err)
	}
	if counts["done"] != 1 || counts["pending"] != 2 {
		t.Fatalf("分片统计错误: %+v", counts)
	}

	// 幂等重写（同一 part_no 覆盖）。
	if err := db.Chunks().PutChunks(ctx, []model.Chunk{
		{TaskID: "t-2", PartNo: 0, Offset: 0, Length: 400, State: "done", ETag: "etag-0"},
	}); err != nil {
		t.Fatalf("覆盖写分片失败: %v", err)
	}
	got, _ = db.Chunks().ListChunks(ctx, "t-2")
	if got[0].State != "done" || got[0].ETag != "etag-0" {
		t.Fatalf("覆盖写未生效: %+v", got[0])
	}

	// 删除任务必须级联删除分片（外键 ON DELETE CASCADE + foreign_keys=ON）。
	if err := db.Transfers().Delete(ctx, "t-2"); err != nil {
		t.Fatalf("删除任务失败: %v", err)
	}
	left, err := db.Chunks().ListChunks(ctx, "t-2")
	if err != nil {
		t.Fatalf("删除后查询失败: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("分片未被级联删除，残留 %d 条", len(left))
	}
}
