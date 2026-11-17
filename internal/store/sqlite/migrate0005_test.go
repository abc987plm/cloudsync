package sqlite

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// openRawDB 打开一个不经 Open() 的裸连接（构造"历史版本库"的底座）。
// DSN 与生产一致（WAL + foreign_keys），但跳过写者 goroutine 与自检。
func openRawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driverName, buildDSN(path, false))
	if err != nil {
		t.Fatalf("打开裸连接失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// seedV4DB 在裸连接上执行 0001~0004 迁移并插入一份小规模 v4 数据：
// 2 个驱动、3 个账号、每个账号 5 个节点 + 1 条同步盘 + 1 条传输任务。
// 返回库路径，供后续 Open() 验证升级与回填。
func seedV4DB(t *testing.T, ctx context.Context) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "v4.db")
	raw := openRawDB(t, path)

	files, err := migrationFiles()
	if err != nil {
		t.Fatalf("枚举迁移失败: %v", err)
	}
	for _, f := range files {
		v, ok := versionOf(f)
		if !ok || v > 4 {
			continue
		}
		if err := applyMigration(ctx, raw, f, v); err != nil {
			t.Fatalf("应用迁移 %s 失败: %v", f, err)
		}
	}

	now := time.Now().UnixMilli()
	for _, drv := range []string{"mock", "webdav"} {
		if _, err := raw.Exec(`INSERT INTO drives (drive_id, name, impl_version, default_caps, created_at, updated_at)
			VALUES (?,?,?,?,?,?)`, drv, drv, "1.0.0", "{}", now, now); err != nil {
			t.Fatalf("插入 drives 失败: %v", err)
		}
	}
	for _, acc := range []string{"acc-a", "acc-b", "acc-c"} {
		if _, err := raw.Exec(`INSERT INTO accounts (id, drive_id, alias, alias_lower, secret_ref, quota_total, quota_used, quota_fetched_at, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?)`,
			acc, "mock", acc, acc, "secrets:"+acc, 100<<30, 10<<30, now, now, now); err != nil {
			t.Fatalf("插入 accounts 失败: %v", err)
		}
		for i := 0; i < 5; i++ {
			rel := "dir/file" + string(rune('0'+i)) + ".txt"
			if _, err := raw.Exec(`INSERT INTO nodes
				(account_id, rel_path, rel_path_hash, name, name_lower, name_sort, is_dir, size, origin, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				acc, rel, i+1, "file"+string(rune('0'+i))+".txt", "file"+string(rune('0'+i))+".txt", "file", 0, 123, "seed", now, now); err != nil {
				t.Fatalf("插入 nodes 失败: %v", err)
			}
		}
		if _, err := raw.Exec(`INSERT INTO sync_roots (id, account_id, cloud_rel_path, local_path, local_path_lower, volume_id, root_frn, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?)`, "root-"+acc, acc, "", `C:\sync\`+acc, `c:\sync\`+acc, 1, 100, now, now); err != nil {
			t.Fatalf("插入 sync_roots 失败: %v", err)
		}
	}
	if _, err := raw.Exec(`INSERT INTO transfer_tasks (id, kind, priority, account_id, drive_id, src_path, dst_path, file_key, size, plan_json, created_at, updated_at)
		VALUES ('tt-1','upload',1,'acc-a','mock','C:\\a.txt','a.txt','a.txt',123,'{}',?,?)`, now, now); err != nil {
		t.Fatalf("插入 transfer_tasks 失败: %v", err)
	}

	// 断言底座确实是 v4。
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 4 {
		t.Fatalf("底座应为 user_version=4，实际 %d (err=%v)", v, err)
	}
	return path
}

// TestMigrationEmptyToV5 验收③的一半：全新 0 行库直接建到 v5。
func TestMigrationEmptyToV5(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "empty.db"), SkipQuickCheck: true})
	if err != nil {
		t.Fatalf("打开空库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	v, err := db.SchemaVersion(ctx)
	if err != nil || v != supportedUserVersion {
		t.Fatalf("空库应迁移到 v%d，实际 v=%d err=%v", supportedUserVersion, v, err)
	}
	// 三张新表必须存在且为空（通过访问器顺带验证接线）。
	if n, err := db.Spaces().Count(ctx); err != nil || n != 0 {
		t.Fatalf("account_spaces 应为空: n=%d err=%v", n, err)
	}
	if n, err := db.AuthProbes().Count(ctx); err != nil || n != 0 {
		t.Fatalf("auth_probes 应为空: n=%d err=%v", n, err)
	}
	if n, err := db.DriverSources().Count(ctx); err != nil || n != 0 {
		t.Fatalf("driver_sources 应为空: n=%d err=%v", n, err)
	}
}

// seedMatrixAccount 为三表读写回路测试创建外键底座（drives + accounts）。
// account_spaces / auth_probes 对 accounts 有外键，写入前必须先有账号行。
func seedMatrixAccount(ctx context.Context, t *testing.T, db *DB, id string) {
	t.Helper()
	caps := model.Capability{DriveID: "mock"}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", caps); err != nil {
		t.Fatalf("UpsertDrive 失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{ID: id, DriveID: "mock", Alias: id, SecretRef: "secrets:" + id}); err != nil {
		t.Fatalf("Create account 失败: %v", err)
	}
}

// TestMigrationBackfillFromV4 验收③的另一半：v4 带数据库升级到 v5，
// 回填语义逐项断言（space_id='root'、root 空间记录、driver_sources 镜像）。
func TestMigrationBackfillFromV4(t *testing.T) {
	ctx := context.Background()
	path := seedV4DB(t, ctx)
	raw := openRawDB(t, path)

	from, err := Migrate(ctx, raw, path, slog.Default())
	if err != nil {
		t.Fatalf("v4→v5 迁移失败: %v", err)
	}
	if from != 4 {
		t.Fatalf("迁移起点应为 4，实际 %d", from)
	}
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != SupportedUserVersion() {
		t.Fatalf("迁移后应为 user_version=%d，实际 %d err=%v", SupportedUserVersion(), v, err)
	}

	// ① 四表 space_id 全部回填为 'root'。
	for _, tbl := range []string{"nodes", "sync_roots", "mounts", "transfer_tasks"} {
		var bad int64
		if err := raw.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM `+tbl+` WHERE space_id <> 'root'`).Scan(&bad); err != nil {
			t.Fatalf("检查 %s.space_id 失败: %v", tbl, err)
		}
		if bad != 0 {
			t.Fatalf("%s 有 %d 行 space_id 未回填", tbl, bad)
		}
	}

	// ② 每个账号补一条 root 空间记录，配额从账号行继承、path_segment='root'。
	var spaces int64
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_spaces`).Scan(&spaces); err != nil {
		t.Fatalf("统计 account_spaces 失败: %v", err)
	}
	if spaces != 3 {
		t.Fatalf("应有 3 条 root 空间记录（每账号 1 条），实际 %d", spaces)
	}
	var quotaTotal, quotaUsed int64
	if err := raw.QueryRowContext(ctx,
		`SELECT quota_total, quota_used FROM account_spaces WHERE account_id='acc-a' AND space_id='root'`).
		Scan(&quotaTotal, &quotaUsed); err != nil {
		t.Fatalf("root 空间记录不存在: %v", err)
	}
	if quotaTotal != 100<<30 || quotaUsed != 10<<30 {
		t.Fatalf("root 空间配额应继承账号行，实际 total=%d used=%d", quotaTotal, quotaUsed)
	}

	// ③ driver_sources 镜像：2 个驱动各 1 行，全部 AGPL-3.0-or-later / self / core。
	var srcs int64
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM driver_sources`).Scan(&srcs); err != nil {
		t.Fatalf("统计 driver_sources 失败: %v", err)
	}
	if srcs != 2 {
		t.Fatalf("应有 2 条 driver_sources，实际 %d", srcs)
	}
	var license string
	if err := raw.QueryRowContext(ctx,
		`SELECT license FROM driver_sources WHERE drive_id='mock'`).Scan(&license); err != nil || license != "AGPL-3.0-or-later" {
		t.Fatalf("自研驱动许可证应为 AGPL-3.0-or-later，实际 %q err=%v", license, err)
	}

	// ④ 迁移后经 Open() 正常打开（幂等：不再触发迁移），三表访问器可用。
	db, err := Open(ctx, Options{Path: path, SkipQuickCheck: true})
	if err != nil {
		t.Fatalf("迁移后 Open 失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	sp, err := db.Spaces().GetBySegment(ctx, "acc-a", "root")
	if err != nil || sp.SpaceID != "root" {
		t.Fatalf("GetBySegment(root) 失败: %+v err=%v", sp, err)
	}
	src, err := db.DriverSources().Get(ctx, "webdav")
	if err != nil || src.Origin != model.DriverOriginSelf || !src.AdmissionPassed {
		t.Fatalf("DriverSources.Get(webdav) 失败: %+v err=%v", src, err)
	}
}

// TestDriverMatrixStores 三张新表的读写回路（含唯一索引兜底与 7 天滚动清理）。
func TestDriverMatrixStores(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "matrix.db"), SkipQuickCheck: true})
	if err != nil {
		t.Fatalf("打开失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	now := time.Now().UnixMilli()
	seedMatrixAccount(ctx, t, db, "acc-1")

	// ---- account_spaces ----
	sp := &model.AccountSpace{
		AccountID: "acc-1", SpaceID: "personal", Kind: model.SpacePersonal,
		DisplayName: "我的云盘", PathSegment: "个人云",
		QuotaScoped: true, QuotaTotal: 2048, QuotaUsed: 100, QuotaFetchedAt: now,
		State: model.SpaceStateOK, LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Spaces().Upsert(ctx, sp); err != nil {
		t.Fatalf("Upsert personal 失败: %v", err)
	}
	family := &model.AccountSpace{
		AccountID: "acc-1", SpaceID: "family", Kind: model.SpaceFamily,
		DisplayName: "幸福家庭", PathSegment: "家庭云",
		Readonly: true, State: model.SpaceStateReadonly, StateDetail: "家庭云只读",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Spaces().Upsert(ctx, family); err != nil {
		t.Fatalf("Upsert family 失败: %v", err)
	}
	// 幂等覆盖：同 (account_id, space_id) 再写，不新增行。
	sp.DisplayName = "我的云盘（改名）"
	sp.UpdatedAt = now + 1
	if err := db.Spaces().Upsert(ctx, sp); err != nil {
		t.Fatalf("二次 Upsert 失败: %v", err)
	}
	if n, _ := db.Spaces().Count(ctx); n != 2 {
		t.Fatalf("Upsert 幂等破坏：应有 2 行，实际 %d", n)
	}
	got, err := db.Spaces().Get(ctx, "acc-1", "personal")
	if err != nil || got.DisplayName != "我的云盘（改名）" || got.QuotaTotal != 2048 {
		t.Fatalf("Get 回读不一致: %+v err=%v", got, err)
	}
	// 段唯一索引兜底：换 space_id 但同 path_segment 必须被拒。
	dup := &model.AccountSpace{
		AccountID: "acc-1", SpaceID: "personal2", Kind: model.SpacePersonal,
		DisplayName: "冒名", PathSegment: "个人云", UpdatedAt: now,
	}
	if err := db.Spaces().Upsert(ctx, dup); err == nil {
		t.Fatal("同账号重复 path_segment 必须被唯一索引拒绝")
	}
	if _, err := db.Spaces().GetBySegment(ctx, "acc-1", "家庭云"); err != nil {
		t.Fatalf("GetBySegment 失败: %v", err)
	}
	if ls, err := db.Spaces().List(ctx, "acc-1"); err != nil || len(ls) != 2 || ls[0].SpaceID != "family" {
		t.Fatalf("List 结果异常: %d 项 err=%v", len(ls), err)
	}
	// 必填校验。
	if err := db.Spaces().Upsert(ctx, &model.AccountSpace{AccountID: "acc-1", SpaceID: "x", UpdatedAt: now}); err == nil {
		t.Fatal("path_segment 为空必须被拒")
	}

	// ---- auth_probes ----
	rec := model.ProbeRecordOf("acc-1", now, model.ProbeTriggerSchedule, &model.AuthProbeResult{
		Verdict: model.ProbeTempBlocked, HTTPStatus: 429, BizCode: "SL-429",
		LatencyMs: 120, RetryAfter: 5 * time.Minute,
	})
	if err := db.AuthProbes().Append(ctx, &rec); err != nil {
		t.Fatalf("Append 探测记录失败: %v", err)
	}
	if rec.ID == 0 {
		t.Fatal("Append 后 ID 必须回填")
	}
	okRec := model.ProbeRecordOf("acc-1", now+1000, model.ProbeTriggerStartup, &model.AuthProbeResult{Verdict: model.ProbeOK})
	if err := db.AuthProbes().Append(ctx, &okRec); err != nil {
		t.Fatalf("Append ok 记录失败: %v", err)
	}
	rs, err := db.AuthProbes().ListRecent(ctx, "acc-1", now-1, 10)
	if err != nil || len(rs) != 2 {
		t.Fatalf("ListRecent 应 2 条: %d err=%v", len(rs), err)
	}
	if rs[0].At != now+1000 || rs[0].Verdict != "ok" {
		t.Fatalf("ListRecent 应按 at DESC: %+v", rs[0])
	}
	if rs[1].Verdict != "temp_blocked" || rs[1].OK {
		t.Fatalf("temp_blocked 记录不一致: %+v", rs[1])
	}
	if n, err := db.AuthProbes().PruneBefore(ctx, now+500); err != nil || n != 1 {
		t.Fatalf("PruneBefore 应删 1 条: n=%d err=%v", n, err)
	}
	if n, _ := db.AuthProbes().Count(ctx); n != 1 {
		t.Fatalf("清理后应剩 1 条，实际 %d", n)
	}
	// trigger 非法值拒绝。
	bad := model.AuthProbeRecord{AccountID: "acc-1", At: now, Trigger: "bogus"}
	if err := db.AuthProbes().Append(ctx, &bad); err == nil {
		t.Fatal("非法 trigger 必须被拒")
	}

	// ---- driver_sources ----
	src := &model.DriverSource{
		DriveID: "tianyi", Origin: model.DriverOriginSelf, License: "AGPL-3.0-or-later",
		Tier: "core", Host: "main", CleanroomRecord: "docs/cleanroom/tianyi.md",
		AdmissionPassed: true, UpdatedAt: now,
	}
	if err := db.DriverSources().Upsert(ctx, src); err != nil {
		t.Fatalf("Upsert driver_source 失败: %v", err)
	}
	third := &model.DriverSource{
		DriveID: "aliyun", Origin: model.DriverOriginThirdParty, License: "MIT",
		Derived: true, Tier: "core", Host: "main",
		UpstreamURL: "https://example.com/upstream", UpstreamCommit: "abc123",
		SourceOffer: "https://example.com/source", UpdatedAt: now,
	}
	if err := db.DriverSources().Upsert(ctx, third); err != nil {
		t.Fatalf("Upsert third_party 失败: %v", err)
	}
	got2, err := db.DriverSources().Get(ctx, "aliyun")
	if err != nil || !got2.Derived || got2.UpstreamCommit != "abc123" {
		t.Fatalf("Get(aliyun) 回读不一致: %+v err=%v", got2, err)
	}
	cores, err := db.DriverSources().ListByTier(ctx, "core")
	if err != nil || len(cores) != 2 || cores[0].DriveID != "aliyun" {
		t.Fatalf("ListByTier(core) 异常: %d 项 err=%v", len(cores), err)
	}
	if _, err := db.DriverSources().Get(ctx, "nope"); err == nil {
		t.Fatal("未存在的驱动来源应返回 NotFound")
	}
	// origin 非法拒绝。
	if err := db.DriverSources().Upsert(ctx, &model.DriverSource{DriveID: "x", Origin: "proprietary", License: "MIT", UpdatedAt: now}); err == nil {
		t.Fatal("非法 origin 必须被拒")
	}
}
