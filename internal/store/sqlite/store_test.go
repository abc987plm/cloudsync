package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// openTestDB 在临时目录打开一个全新的索引库。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(context.Background(), Options{Path: path})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// seedAccount 写入一个驱动镜像与账号，返回账号 ID。
func seedAccount(t *testing.T, db *DB, id, alias string) string {
	t.Helper()
	ctx := context.Background()
	caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock 驱动", "1.0.0", caps); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	acc := &model.Account{ID: id, DriveID: "mock", Alias: alias}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	return acc.ID
}

// TestMigrateFromZero 对应 T-03 验收点①：迁移从 0 到最高版本成功。
// v2 起版本随迁移文件单调递增（T-13 的 sync_state 重建为 v2），断言改为
// 追平 SupportedUserVersion()，避免每次加迁移都改测试。
func TestMigrateFromZero(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	v, err := db.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("读取 user_version 失败: %v", err)
	}
	if want := SupportedUserVersion(); v != want {
		t.Fatalf("user_version = %d，期望 %d", v, want)
	}
	// 17 张表必须全部存在（16 张业务表 + idempotency_keys）。
	want := []string{
		"drives", "accounts", "nodes", "sync_roots", "sync_state", "cache_entries",
		"transfer_tasks", "transfer_chunks", "conflicts", "mounts", "self_writes",
		"usn_frn_index", "sync_actions", "audit_log", "settings", "metrics_daily",
		"idempotency_keys",
	}
	for _, name := range want {
		var got string
		err := db.read.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&got)
		if err != nil {
			t.Fatalf("表 %s 不存在: %v", name, err)
		}
	}
	// 幂等迁移：再调一次不应报错，也不应重复执行。
	if _, err := Migrate(ctx, db.write, db.path, nil); err != nil {
		t.Fatalf("重复迁移应当幂等，实际报错: %v", err)
	}
}

// TestNodesUpsertAndGet 校验幂等写入与按路径读取。
func TestNodesUpsertAndGet(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	accID := seedAccount(t, db, "acc-1", "个人盘")

	n := &model.Node{
		AccountID: accID, RelPath: "a.txt", Name: "a.txt", IsDir: false,
		Size: 10, SizeKnown: true, MtimeCloud: 1000,
	}
	id, err := db.Nodes().Upsert(ctx, n)
	if err != nil {
		t.Fatalf("写入节点失败: %v", err)
	}
	if id == 0 {
		t.Fatal("写入节点未返回 ID")
	}
	// 同路径重复写入必须更新而不是插入新行（唯一键 account_id+rel_path_hash）。
	n.Size = 20
	id2, err := db.Nodes().Upsert(ctx, n)
	if err != nil {
		t.Fatalf("二次写入节点失败: %v", err)
	}
	if id2 != id {
		t.Fatalf("幂等写入返回了不同的 ID: %d != %d", id2, id)
	}
	got, err := db.Nodes().GetByPath(ctx, accID, "a.txt")
	if err != nil {
		t.Fatalf("按路径读取失败: %v", err)
	}
	if got.Size != 20 {
		t.Fatalf("幂等写入未更新 size: %d", got.Size)
	}
	if _, err := db.Nodes().GetByPath(ctx, accID, "not-exist.txt"); err == nil {
		t.Fatal("读取不存在的节点应当报错")
	}
}

// TestNodesKeysetPagination 校验游标分页无重复、无遗漏、顺序稳定。
func TestNodesKeysetPagination(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	accID := seedAccount(t, db, "acc-2", "分页盘")

	root := &model.Node{AccountID: accID, RelPath: "", Name: "root", IsDir: true, ChildCount: -1}
	rootID, err := db.Nodes().Upsert(ctx, root)
	if err != nil {
		t.Fatalf("写入根节点失败: %v", err)
	}

	const total = 137
	batch := make([]model.Node, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("file%03d.txt", i)
		if i%10 == 0 {
			name = fmt.Sprintf("dir%03d", i)
		}
		batch = append(batch, model.Node{
			AccountID: accID, ParentID: &rootID, RelPath: name, Name: name,
			IsDir: i%10 == 0, Size: int64(i), SizeKnown: true, MtimeCloud: 1000,
		})
	}
	if err := db.Nodes().UpsertBatch(ctx, batch); err != nil {
		t.Fatalf("批量写入失败: %v", err)
	}

	seen := make(map[string]int, total)
	cursor := ""
	pages := 0
	for {
		page, err := db.Nodes().List(ctx, store.ListQuery{
			AccountID: accID, ParentID: &rootID, Cursor: cursor, Limit: 20,
		})
		if err != nil {
			t.Fatalf("分页查询失败: %v", err)
		}
		pages++
		for _, item := range page.Items {
			seen[item.Name]++
		}
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatal("最后一页不应返回 nextCursor")
			}
			break
		}
		if page.NextCursor == "" {
			t.Fatal("hasMore=true 时必须返回 nextCursor")
		}
		cursor = page.NextCursor
		if pages > 100 {
			t.Fatal("分页未收敛（可能游标条件写错）")
		}
	}
	if len(seen) != total {
		t.Fatalf("分页结果条数 = %d，期望 %d", len(seen), total)
	}
	for name, c := range seen {
		if c != 1 {
			t.Fatalf("条目 %s 出现 %d 次（游标分页重复）", name, c)
		}
	}
}

// TestConcurrentWritesNoBusy 对应 T-03 验收点②：单写者下 1000 并发写无 SQLITE_BUSY。
func TestConcurrentWritesNoBusy(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	accID := seedAccount(t, db, "acc-3", "并发盘")

	const workers = 50
	const perWorker = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				n := &model.Node{
					AccountID: accID,
					RelPath:   fmt.Sprintf("w%d/f%d.txt", w, i),
					Name:      fmt.Sprintf("f%d.txt", i),
					Size:      int64(i),
					SizeKnown: true,
				}
				if _, err := db.Nodes().Upsert(ctx, n); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if isBusy(err) {
			t.Fatalf("出现 SQLITE_BUSY: %v", err)
		}
		t.Fatalf("并发写失败: %v", err)
	}
	var count int64
	if err := db.read.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM nodes WHERE account_id = ?", accID).Scan(&count); err != nil {
		t.Fatalf("统计节点数失败: %v", err)
	}
	if count != workers*perWorker {
		t.Fatalf("节点数 = %d，期望 %d", count, workers*perWorker)
	}
}

// TestSettingsAndAudit 覆盖 KV 设置与审计日志。
func TestSettingsAndAudit(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if err := db.Settings().Set(ctx, "log.level", "global", "DEBUG"); err != nil {
		t.Fatalf("写入设置失败: %v", err)
	}
	v, err := db.Settings().Get(ctx, "log.level", "global")
	if err != nil || v != "DEBUG" {
		t.Fatalf("读取设置失败: v=%q err=%v", v, err)
	}
	all, err := db.Settings().List(ctx, "global")
	if err != nil || all["log.level"] != "DEBUG" {
		t.Fatalf("列出设置失败: %v %v", all, err)
	}
	if _, err := db.Settings().Get(ctx, "missing", "global"); err == nil {
		t.Fatal("读取不存在的设置应当报错")
	}

	entry := &model.AuditEntry{Action: model.AuditAccountCreate, Target: "个人盘"}
	if err := db.AuditLog().Append(ctx, entry); err != nil {
		t.Fatalf("写入审计失败: %v", err)
	}
	list, next, err := db.AuditLog().List(ctx, model.AuditFilter{Limit: 10})
	if err != nil || len(list) != 1 || next != "" {
		t.Fatalf("查询审计失败: %v len=%d next=%q", err, len(list), next)
	}
	if list[0].Actor != model.DefaultAuditActor {
		t.Fatalf("审计默认 actor 错误: %s", list[0].Actor)
	}
}

// TestSyncRootCRUD 覆盖同步盘的创建/读取/状态更新。
func TestSyncRootCRUD(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	accID := seedAccount(t, db, "acc-4", "同步盘")

	r := &model.SyncRoot{
		ID: "sr-1", AccountID: accID, CloudRelPath: "个人盘/项目",
		LocalPath: `D:\素材`, VolumeID: 1, RootFRN: 2,
	}
	if err := db.SyncRoots().Create(ctx, r); err != nil {
		t.Fatalf("创建同步盘失败: %v", err)
	}
	got, err := db.SyncRoots().Get(ctx, "sr-1")
	if err != nil {
		t.Fatalf("读取同步盘失败: %v", err)
	}
	if got.Direction != model.DirBidir || got.DeletePolicy != model.DeleteMirror {
		t.Fatalf("默认策略未生效: %+v", got)
	}
	if err := db.SyncRoots().UpdateState(ctx, "sr-1", model.SyncRootPausedState, model.PausedByUser, "", ""); err != nil {
		t.Fatalf("更新状态失败: %v", err)
	}
	got, err = db.SyncRoots().Get(ctx, "sr-1")
	if err != nil {
		t.Fatalf("再次读取同步盘失败: %v", err)
	}
	if got.State != model.SyncRootPausedState || got.PausedBy != model.PausedByUser {
		t.Fatalf("状态更新未生效: state=%s pausedBy=%s", got.State, got.PausedBy)
	}
	list, err := db.SyncRoots().ListByAccount(ctx, accID)
	if err != nil || len(list) != 1 {
		t.Fatalf("按账号列同步盘失败: %v len=%d", err, len(list))
	}
}

// TestHashNodePathStable 校验索引键的稳定性（同输入必须同输出，跨进程一致）。
func TestHashNodePathStable(t *testing.T) {
	a := HashNodePath("acc", "a/b.txt")
	b := HashNodePath("acc", "a/b.txt")
	if a != b {
		t.Fatalf("同输入哈希不一致: %d != %d", a, b)
	}
	if a == HashNodePath("acc2", "a/b.txt") {
		t.Fatal("不同账号的同名路径不应同哈希")
	}
	if a == HashNodePath("acc", "a/c.txt") {
		t.Fatal("同账号不同路径不应同哈希")
	}
	// 固定值断言：防止未来无意改动导致全量索引失效。
	if got := HashNodePath("", ""); got != -5808590958014384161 {
		t.Fatalf("FNV-1a 基准值漂移: %d", got)
	}
}
