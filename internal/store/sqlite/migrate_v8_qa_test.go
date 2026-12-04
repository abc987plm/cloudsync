// SPDX-License-Identifier: AGPL-3.0-or-later
// migrate_v8_qa_test.go —— QA 独立取证：工程师自报的"v8 只建 placeholder_pin、不重建 mounts"是否真的成立。
//
// 为什么需要这个用例：0001_init.sql:277 已经建了 mounts 表，若 0008 再 CREATE TABLE mounts
// 会让老库升级直接失败；反之若漏建 placeholder_pin，T-21 的双路径核对在老库上无表可查。
// 这里不用"空库全新迁移"糊弄，而是实打实构造一个 v7 老库并塞入真实数据，
// 升级后逐表核对旧数据、表/索引、版本号；再反向验证 v9 库仍被拒绝。
package sqlite

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// qaSeedV7DB 在裸连接上顺序应用 0001~0007，写入一份覆盖 5 张老表的真实数据，
// 返回库路径。刻意不调用 Open()：Open 会自动迁移，那就构造不出 v7 起点。
func qaSeedV7DB(t *testing.T, ctx context.Context) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v7-real.db")
	raw := openRawDB(t, path)
	files, err := migrationFiles()
	if err != nil {
		t.Fatalf("枚举迁移失败: %v", err)
	}
	for _, f := range files {
		v, ok := versionOf(f)
		if !ok || v > 7 {
			continue
		}
		if err := applyMigration(ctx, raw, f, v); err != nil {
			t.Fatalf("应用 %s 失败: %v", f, err)
		}
	}
	now := time.Now().UnixMilli()
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO drives (drive_id,name,impl_version,default_caps,created_at,updated_at)
			VALUES ('mock','Mock','1.0.0','{}',?,?)`, []any{now, now}},
		{`INSERT INTO accounts (id,drive_id,alias,alias_lower,secret_ref,quota_total,quota_used,created_at,updated_at)
			VALUES ('acc-v7','mock','v7alias','v7alias','secrets:v7',1000,100,?,?)`, []any{now, now}},
		{`INSERT INTO nodes (id,account_id,parent_id,rel_path,rel_path_hash,name,name_lower,name_sort,is_dir,size,origin,created_at,updated_at)
			VALUES (1,'acc-v7',NULL,'a.txt',1,'a.txt','a.txt','a.txt',0,17,'qa-seed',?,?)`, []any{now, now}},
		{`INSERT INTO nodes (id,account_id,parent_id,rel_path,rel_path_hash,name,name_lower,name_sort,is_dir,size,origin,created_at,updated_at)
			VALUES (2,'acc-v7',NULL,'b.txt',2,'b.txt','b.txt','b.txt',0,29,'qa-seed',?,?)`, []any{now, now}},
		{`INSERT INTO sync_roots (id,account_id,cloud_rel_path,local_path,local_path_lower,volume_id,root_frn,created_at,updated_at)
			VALUES ('root-v7','acc-v7','',?,?,1,100,?,?)`, []any{`C:\sync\v7`, `c:\sync\v7`, now, now}},
		{`INSERT INTO mounts (id,account_id,cloud_rel_path,drive_letter,volume_label,mode,auto_mount,
			fallback_letters,cache_limit,state,error_code,last_online_at,created_at,updated_at)
			VALUES ('mnt-v7','acc-v7','/photos','Y','V7卷','rw',1,'Z',-1,'unmounted',NULL,0,?,?)`, []any{now, now}},
	}
	for i, s := range stmts {
		if _, err := raw.ExecContext(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("写入 v7 老数据第 %d 条失败: %v", i+1, err)
		}
	}
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 7 {
		t.Fatalf("构造的起点必须是 user_version=7，实际 %d err=%v", v, err)
	}
	return path
}

// TestQA_MigrateV7ToV8PreservesOldData 是 V2 的主取证：老数据不丢、新表建成、mounts 不重建、版本推进。
func TestQA_MigrateV7ToV8PreservesOldData(t *testing.T) {
	ctx := context.Background()
	path := qaSeedV7DB(t, ctx)
	raw := openRawDB(t, path)

	from, err := Migrate(ctx, raw, path, slog.Default())
	if err != nil {
		t.Fatalf("v7→v8 迁移失败: %v", err)
	}
	if from != 7 {
		t.Fatalf("迁移起点 = %d，期望 7", from)
	}

	// ① 版本号推进到最新（v8 之后又加了 v9 verify_jobs，这里跟 SupportedUserVersion 走）。
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != SupportedUserVersion() {
		t.Fatalf("迁移后 user_version = %d，期望 %d err=%v", v, SupportedUserVersion(), err)
	}

	// ② 旧表数据全在：逐表断言具体值，而不是只数行数。
	checks := []struct {
		name  string
		query string
		want  string
	}{
		{"drives", `SELECT name FROM drives WHERE drive_id='mock'`, "Mock"},
		{"accounts", `SELECT secret_ref FROM accounts WHERE id='acc-v7'`, "secrets:v7"},
		{"nodes-a", `SELECT rel_path FROM nodes WHERE id=1`, "a.txt"},
		{"nodes-b", `SELECT rel_path FROM nodes WHERE id=2`, "b.txt"},
		{"sync_roots", `SELECT local_path FROM sync_roots WHERE id='root-v7'`, `C:\sync\v7`},
		{"mounts", `SELECT drive_letter FROM mounts WHERE id='mnt-v7'`, "Y"},
	}
	for _, c := range checks {
		var got string
		if err := raw.QueryRowContext(ctx, c.query).Scan(&got); err != nil {
			t.Fatalf("旧表 %s 数据丢失: %v", c.name, err)
		}
		if got != c.want {
			t.Fatalf("旧表 %s 数据被改写: got=%q want=%q", c.name, got, c.want)
		}
	}

	// ③ placeholder_pin 表 + 两个索引建成。
	var pinTables int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='placeholder_pin'`).Scan(&pinTables); err != nil || pinTables != 1 {
		t.Fatalf("placeholder_pin 表未建成: count=%d err=%v", pinTables, err)
	}
	var pinIdx int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index'
		 AND name IN ('idx_placeholder_pin_key','idx_placeholder_pin_expire')`).Scan(&pinIdx); err != nil || pinIdx != 2 {
		t.Fatalf("placeholder_pin 索引未建成: count=%d err=%v", pinIdx, err)
	}

	// ④ mounts 不重复建：表名恰好一个，行数不变，旧行的 mode/state 未被重置。
	var mountTables int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='mounts'`).Scan(&mountTables); err != nil || mountTables != 1 {
		t.Fatalf("mounts 表数 = %d，期望 1（不得重建）err=%v", mountTables, err)
	}
	var mountRows int
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM mounts`).Scan(&mountRows); err != nil || mountRows != 1 {
		t.Fatalf("mounts 行数 = %d，期望旧数据 1 行不变 err=%v", mountRows, err)
	}
	var mode, state string
	if err := raw.QueryRowContext(ctx,
		`SELECT mode,state FROM mounts WHERE id='mnt-v7'`).Scan(&mode, &state); err != nil || mode != "rw" || state != "unmounted" {
		t.Fatalf("mounts 旧行被改写: mode=%q state=%q err=%v", mode, state, err)
	}

	// ⑤ 迁移后经生产 Open() 可正常打开且幂等（不再触发第二次迁移）。
	db, err := Open(ctx, Options{Path: path, SkipQuickCheck: true})
	if err != nil {
		t.Fatalf("迁移后 Open 失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	gotV, err := db.SchemaVersion(ctx)
	if err != nil || gotV != SupportedUserVersion() {
		t.Fatalf("Open 后版本 = %d，期望 %d err=%v", gotV, SupportedUserVersion(), err)
	}
	// 顺带验证 PinStore 接线可用：老库升级后 placeholder_pin 真的可写可读。
	if err := db.PinRecords().Upsert(ctx, &model.PinRecord{
		FilePath: `D:\v7\legacy.txt`, KeyHash: "k-v7", PinExpireAt: -1, UpdatedAt: nowMs(),
	}); err != nil {
		t.Fatalf("升级后写 placeholder_pin 失败: %v", err)
	}
	pins, err := db.PinRecords().ListPinned(ctx, nowMs())
	if err != nil || len(pins) != 1 || pins[0].PinExpireAt != -1 {
		t.Fatalf("升级后读 pin 失败: pins=%+v err=%v", pins, err)
	}
}

// TestQA_OpenTooNewDBStillRejected 反向护栏：新程序打开更高版本库仍必须报 CodeSysDBVersionTooNew，
// 绝不能因为迁移落地就悄悄放宽版本检查（评审 P1-15）。
//
// 构造的版本号必须**比 SupportedUserVersion 大**：写死 9 在 v9 迁移落地后就会变成
// "拿当前版本的库去测拒绝"，必然失败。这里用 +1。
func TestQA_OpenTooNewDBStillRejected(t *testing.T) {
	ctx := context.Background()
	path := qaSeedV7DB(t, ctx)
	raw := openRawDB(t, path)
	if _, err := raw.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SupportedUserVersion()+1)); err != nil {
		t.Fatalf("构造高版本库失败: %v", err)
	}

	_, err := Open(ctx, Options{Path: path, SkipQuickCheck: true})
	if err == nil {
		t.Fatal("高版本库被错误放行")
	}
	if code := model.CodeOf(err); code != model.CodeSysDBVersionTooNew {
		t.Fatalf("错误码 = %s，期望 %s（原始 err=%v）", code, model.CodeSysDBVersionTooNew, err)
	}
}

// nowMs 用真实毫秒时钟，仅用于 pin 记录时间戳，不涉及断言值口径。
func nowMs() int64 { return time.Now().UnixMilli() }
