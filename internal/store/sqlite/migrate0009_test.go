// SPDX-License-Identifier: AGPL-3.0-or-later
// migrate0009_test.go —— QA 独立取证：v8 → v9（verify_jobs 校验作业进度表）。
//
// 为什么单独取证：0009 是纯新增表 + 索引，风险集中在三点——
//  1. 版本号没推进（supportedUserVersion 忘了改）→ 迁移不跑、表不存在；
//  2. 老库升级失败（脚本里混入 ALTER 老表）→ 用户升级即崩；
//  3. 表结构缺列/索引没建 → 断点续传的 cursor 无处可存。
//
// 这里不拿"空库全新迁移"糊弄，而是构造 v8 老库塞入真实数据，升级后逐项核对。
package sqlite

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// qaSeedV8DB 在裸连接上顺序应用 0001~0008 并写一条 placeholder_pin，返回库路径。
func qaSeedV8DB(t *testing.T, ctx context.Context) string {
	t.Helper()
	path := qaSeedV7DB(t, ctx) // v7 起点 + 老数据
	raw := openRawDB(t, path)
	files, err := migrationFiles()
	if err != nil {
		t.Fatalf("枚举迁移失败: %v", err)
	}
	for _, f := range files {
		v, ok := versionOf(f)
		if !ok || v != 8 {
			continue
		}
		if err := applyMigration(ctx, raw, f, v); err != nil {
			t.Fatalf("应用 %s 失败: %v", f, err)
		}
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO placeholder_pin (file_path,key_hash,pin_expire_at,updated_at)
		 VALUES ('D:\v8\legacy.txt','k-v8',-1,?)`, nowMs()); err != nil {
		t.Fatalf("写入 v8 老数据失败: %v", err)
	}
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 8 {
		t.Fatalf("构造的起点必须是 user_version=8，实际 %d err=%v", v, err)
	}
	return path
}

// TestQA_MigrateV8ToV9CreatesVerifyJobs 主取证：老数据不丢、verify_jobs 建成、版本推进、接口可用。
func TestQA_MigrateV8ToV9CreatesVerifyJobs(t *testing.T) {
	ctx := context.Background()
	path := qaSeedV8DB(t, ctx)
	raw := openRawDB(t, path)

	from, err := Migrate(ctx, raw, path, nil)
	if err != nil {
		t.Fatalf("v8→v9 迁移失败: %v", err)
	}
	if from != 8 {
		t.Fatalf("迁移起点 = %d，期望 8", from)
	}

	// ① 版本号推进到 9，且与 supportedUserVersion 一致。
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 9 {
		t.Fatalf("迁移后 user_version = %d，期望 9 err=%v", v, err)
	}
	if v != SupportedUserVersion() {
		t.Fatalf("supportedUserVersion = %d，与实际迁移版本 9 不一致", SupportedUserVersion())
	}

	// ② verify_jobs 表 + 索引建成（列数必须 9，cursor 一列缺失就断不了点续不了传）。
	var tables int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='verify_jobs'`).Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("verify_jobs 表未建成: count=%d err=%v", tables, err)
	}
	var cols int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('verify_jobs')`).Scan(&cols); err != nil || cols != 9 {
		t.Fatalf("verify_jobs 列数 = %d，期望 9 err=%v", cols, err)
	}
	var idx int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_verify_jobs_phase'`).Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("idx_verify_jobs_phase 未建成: count=%d err=%v", idx, err)
	}

	// ③ 老数据完整：placeholder_pin 行还在、没被重建表清空。
	var keyHash string
	if err := raw.QueryRowContext(ctx,
		`SELECT key_hash FROM placeholder_pin WHERE file_path='D:\v8\legacy.txt'`).Scan(&keyHash); err != nil || keyHash != "k-v8" {
		t.Fatalf("v8 老数据丢失或被改写: key=%q err=%v", keyHash, err)
	}

	// ④ 经生产 Open() 打开可用，且 VerifyJobs 接线可写可读（表不是空的挂名）。
	db, err := Open(ctx, Options{Path: path, SkipQuickCheck: true})
	if err != nil {
		t.Fatalf("迁移后 Open 失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	if got, err := db.SchemaVersion(ctx); err != nil || got != 9 {
		t.Fatalf("Open 后版本 = %d，期望 9 err=%v", got, err)
	}
	job := &model.VerifyJob{JobID: "vf-qa-1", Mode: "quick", Phase: "running",
		Cursor: 0, Total: 7, StartedAt: nowMs()}
	if err := db.VerifyJobs().CreateVerifyJob(ctx, job); err != nil {
		t.Fatalf("升级后写 verify_jobs 失败: %v", err)
	}
	if err := db.VerifyJobs().UpdateVerifyJobProgress(ctx, "vf-qa-1", 42, 3, 1, 7, nowMs()); err != nil {
		t.Fatalf("升级后写进度失败: %v", err)
	}
	got, err := db.VerifyJobs().GetVerifyJob(ctx, "vf-qa-1")
	if err != nil || got.Cursor != 42 || got.Checked != 3 || got.Inconsistent != 1 {
		t.Fatalf("升级后读 verify_jobs 失败: %+v err=%v", got, err)
	}
}
