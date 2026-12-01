// SPDX-License-Identifier: AGPL-3.0-or-later
// settle_test.go —— 任务 done 回写"已同步 + 基线"（P0 十轮）。
package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// statDriver 是只实现 Stat 的最小 driver（回写基线测试用）。
type statDriver struct {
	driver.Driver
	entry model.CloudEntry
}

func (d *statDriver) Stat(context.Context, model.CloudPath) (*model.CloudEntry, error) {
	e := d.entry
	return &e, nil
}

// TestSettleSyncRowWritesBase done 事件后：行置 synced + 基线（本地/云端 mtime）。
func TestSettleSyncRowWritesBase(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.UpsertDrive(ctx, "mock", "Mock", "v1", model.Capability{}); err != nil {
		t.Fatal(err)
	}
	acc := &model.Account{ID: "acc1", DriveID: "mock", Alias: "a1", Status: model.AccountNormal}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatal(err)
	}
	localRoot := t.TempDir()
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", LocalPath: localRoot,
		Direction: model.DirBidir, State: model.SyncRootActive}
	if err := db.SyncRoots().Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	// 本地文件（真实 mtime）+ 待上传状态行。
	localFile := filepath.Join(localRoot, "up.txt")
	if werr := os.WriteFile(localFile, []byte("hi"), 0o600); werr != nil {
		t.Fatal(werr)
	}
	fi, _ := os.Stat(localFile)
	if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "up.txt", SyncState: model.StatePendingUpload,
		TransferState: model.SubQueued, CacheState: model.CacheCached,
		MtimeLocal: fi.ModTime().UnixMilli(), UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// 任务行（done 回调按 TaskID 查）。
	cloudMtime := time.Unix(1700000100, 0)
	syncRootID := "r1"
	task := &model.TransferTask{
		ID: "t1", Kind: model.TransferUpload, AccountID: "acc1",
		SyncRootID: &syncRootID, FileKey: "r1:up.txt",
		SrcPath: localFile, DstPath: "/mock/a1/up.txt",
		State: model.TransferDone,
	}
	if err := db.Transfers().Create(ctx, task); err != nil {
		t.Fatal(err)
	}

	sec, serr := secret.Open(filepath.Join(dir, "secrets.dat"))
	if serr != nil {
		t.Fatal(serr)
	}
	svc, err := New(Options{Store: db, Secrets: sec, SpoolDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	// 单位口径：CloudEntry.Mtime 是 Unix **毫秒**（契约见 model/node.go），
	// 与下面断言的 Base.MtimeCloud 同单位。此前这里写的是 cloudMtime.Unix()
	// （秒），恰好与 markSyncedWithBase 里的 `e.Mtime * 1000` 互相抵消，
	// 把"驱动返回秒"这个错误契约锁进了测试 —— 两处同轮一并更正。
	svc.drivers["acc1"] = &statDriver{entry: model.CloudEntry{
		Name: "up.txt", Size: 2, SizeKnown: true, Mtime: cloudMtime.UnixMilli(), Hash: "h1",
	}}
	svc.mu.Unlock()

	svc.settleSyncRow(ctx, "t1", true)

	row, gerr := db.SyncStates().Get(ctx, "r1", "up.txt")
	if gerr != nil || row == nil {
		t.Fatalf("读状态行: %v", gerr)
	}
	if row.SyncState != model.StateSynced || row.TransferState != model.SubIdle {
		t.Fatalf("done 后应 synced+idle: %s/%s", row.SyncState, row.TransferState)
	}
	if row.Base.MtimeCloud != cloudMtime.UnixMilli() {
		t.Fatalf("基线云端 mtime 错误: %d", row.Base.MtimeCloud)
	}
	if row.Base.MtimeLocal != fi.ModTime().UnixMilli() {
		t.Fatalf("基线本地 mtime 错误: %d vs %d", row.Base.MtimeLocal, fi.ModTime().UnixMilli())
	}
	if row.Base.Hash != "h1" {
		t.Fatalf("基线 hash 错误: %q", row.Base.Hash)
	}
}

// TestSettleSyncRowFailedToIdle failed/canceled → 活动态复位 idle（可重试）。
func TestSettleSyncRowFailedToIdle(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	_ = db.UpsertDrive(ctx, "mock", "Mock", "v1", model.Capability{})
	_ = db.Accounts().Create(ctx, &model.Account{ID: "acc1", DriveID: "mock", Alias: "a1", Status: model.AccountNormal})
	_ = db.SyncRoots().Create(ctx, &model.SyncRoot{ID: "r1", AccountID: "acc1",
		LocalPath: t.TempDir(), Direction: model.DirBidir, State: model.SyncRootActive})
	_ = db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "x.txt", SyncState: model.StatePendingUpload,
		TransferState: model.SubQueued, CacheState: model.CacheCached, UpdatedAt: 1,
	})
	syncRootID := "r1"
	_ = db.Transfers().Create(ctx, &model.TransferTask{
		ID: "t2", Kind: model.TransferUpload, AccountID: "acc1",
		SyncRootID: &syncRootID, FileKey: "r1:x.txt",
		SrcPath: "x", DstPath: "/mock/a1/x.txt", State: model.TransferFailed,
	})
	sec2, serr2 := secret.Open(filepath.Join(dir, "secrets2.dat"))
	if serr2 != nil {
		t.Fatal(serr2)
	}
	svc, err := New(Options{Store: db, Secrets: sec2, SpoolDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	svc.settleSyncRow(ctx, "t2", false)
	row, _ := db.SyncStates().Get(ctx, "r1", "x.txt")
	if row == nil || row.TransferState != model.SubIdle {
		t.Fatalf("失败后应复位 idle: %+v", row)
	}
}
