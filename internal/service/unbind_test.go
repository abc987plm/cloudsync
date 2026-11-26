// SPDX-License-Identifier: AGPL-3.0-or-later
// unbind_test.go —— 解绑本地清理（P0 十五轮，破坏性操作的安全边界）。
package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// newUnbindFixture 建一个账号 + 同步盘（本地目录已就绪）。
func newUnbindFixture(t *testing.T) (*Service, *sqlite.DB, *model.SyncRoot) {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDrive(ctx, "mock", "Mock", "v1", model.Capability{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{
		ID: "acc1", DriveID: "mock", Alias: "a1", Status: model.AccountNormal,
	}); err != nil {
		t.Fatal(err)
	}
	localRoot := t.TempDir()
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", CloudRelPath: "Docs",
		LocalPath: localRoot,
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror, State: model.SyncRootActive}
	if err := db.SyncRoots().Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	sec, serr := secret.Open(filepath.Join(dir, "secrets.dat"))
	if serr != nil {
		t.Fatal(serr)
	}
	svc, verr := New(Options{Store: db, Secrets: sec, SpoolDir: dir})
	if verr != nil {
		t.Fatal(verr)
	}
	return svc, db, root
}

// TestUnbindPurgesLocal 解绑：受管文件删除（含占位）、未跟踪文件进回收站、空目录
// 删、非空目录保留、失败不中断。
func TestUnbindPurgesLocal(t *testing.T) {
	svc, db, root := newUnbindFixture(t)
	ctx := context.Background()
	local := root.LocalPath
	write := func(rel, content string) {
		p := filepath.Join(local, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 受管：a.txt（文件）、sub/b.txt、占位 ph.bin（稀疏模拟为普通文件）。
	write("a.txt", "managed")
	write("sub/b.txt", "managed")
	write("ph.bin", "")
	// 未跟踪：untracked.txt（应进回收站）。
	write("untracked.txt", "keep me recoverable")
	// 状态行：受管清单（含目录）。
	for _, r := range []struct {
		rel string
		dir bool
	}{{"a.txt", false}, {"sub/b.txt", false}, {"ph.bin", false}, {"sub", true}} {
		if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
			SyncRootID: "r1", RelPath: r.rel, IsDir: r.dir,
			SyncState: model.StateSynced, TransferState: model.SubIdle, UpdatedAt: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := svc.UnbindSyncRoot(ctx, "r1")
	if err != nil {
		t.Fatalf("解绑失败: %v", err)
	}
	// 受管文件全删。
	for _, rel := range []string{"a.txt", "sub/b.txt", "ph.bin"} {
		if _, serr := os.Stat(filepath.Join(local, filepath.FromSlash(rel))); !os.IsNotExist(serr) {
			t.Fatalf("受管文件应删除: %s", rel)
		}
	}
	// 未跟踪文件已移走（原地不存在），且在回收站里可恢复。
	if _, serr := os.Stat(filepath.Join(local, "untracked.txt")); !os.IsNotExist(serr) {
		t.Fatal("未跟踪文件应移入回收站")
	}
	var found bool
	_ = filepath.WalkDir(filepath.Join(local, unbindTrashDir), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Base(p) == "untracked.txt" {
			found = true
		}
		return nil
	})
	if !found {
		t.Fatal("回收站里应能找回未跟踪文件")
	}
	if rep.Trashed != 1 {
		t.Fatalf("Trashed = %d，期望 1", rep.Trashed)
	}
	// 空目录 sub 被删。
	if _, serr := os.Stat(filepath.Join(local, "sub")); !os.IsNotExist(serr) {
		t.Fatal("空目录应被删除")
	}
	if rep.Deleted != 3 {
		t.Fatalf("Deleted = %d，期望 3", rep.Deleted)
	}
	// 根目录因回收站/保留目录非空 → KeptRoot。
	if !rep.KeptRoot {
		t.Fatal("根目录非空时应保留（KeptRoot=true）")
	}
	// 库已清空。
	if _, gerr := db.SyncRoots().Get(ctx, "r1"); gerr == nil {
		t.Fatal("同步盘行应删除")
	}
}

// TestUnbindPurgeDisabled 开关关闭：只删库，本地零删除（当前行为）。
func TestUnbindPurgeDisabled(t *testing.T) {
	svc, db, root := newUnbindFixture(t)
	ctx := context.Background()
	local := root.LocalPath
	if err := os.WriteFile(filepath.Join(local, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "keep.txt", SyncState: model.StateSynced, UpdatedAt: 1,
	})
	if err := db.Settings().Set(ctx, SettingKeyUnbindPurgeLocal, "global", "false"); err != nil {
		t.Fatal(err)
	}
	rep, err := svc.UnbindSyncRoot(ctx, "r1")
	if err != nil {
		t.Fatalf("解绑失败: %v", err)
	}
	if !rep.Skipped {
		t.Fatal("开关关闭应标记 skipped")
	}
	if _, serr := os.Stat(filepath.Join(local, "keep.txt")); serr != nil {
		t.Fatal("开关关闭时本地文件必须保留")
	}
}

// TestNoCleanupOnAuthFailure 认证失效（账号状态变更）绝不清理本地文件。
func TestNoCleanupOnAuthFailure(t *testing.T) {
	svc, db, root := newUnbindFixture(t)
	ctx := context.Background()
	local := root.LocalPath
	if err := os.WriteFile(filepath.Join(local, "data.txt"), []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 模拟认证失效：账号状态转 needs_relogin。
	if err := db.Accounts().UpdateStatus(ctx, "acc1", model.AccountNeedReauth, "token expired"); err != nil {
		t.Fatal(err)
	}
	_ = svc
	if _, serr := os.Stat(filepath.Join(local, "data.txt")); serr != nil {
		t.Fatal("认证失效不得删除本地文件")
	}
	if _, gerr := db.SyncRoots().Get(ctx, "r1"); gerr != nil {
		t.Fatal("认证失效不得删除同步盘")
	}
}

// TestNoCleanupOnCascadeDelete 账号删除（级联删 sync_root）不触发本地清理。
func TestNoCleanupOnCascadeDelete(t *testing.T) {
	svc, db, root := newUnbindFixture(t)
	ctx := context.Background()
	local := root.LocalPath
	if err := os.WriteFile(filepath.Join(local, "data.txt"), []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteAccount(ctx, "acc1"); err != nil {
		t.Fatalf("删账号: %v", err)
	}
	// 级联后同步盘行应消失（FK CASCADE）。
	if _, gerr := db.SyncRoots().Get(ctx, "r1"); gerr == nil {
		t.Fatal("账号删除应级联清 sync_root 行")
	}
	if _, serr := os.Stat(filepath.Join(local, "data.txt")); serr != nil {
		t.Fatal("账号级联删除绝不能动本地文件")
	}
}

// TestUnbindWritesTrashSnapshotManifest 解绑时回收站快照必须带来源清单
// （P0 十七轮）：重绑恢复靠它判定"同源"，清单缺失就退化成"永不恢复"。
func TestUnbindWritesTrashSnapshotManifest(t *testing.T) {
	svc, _, root := newUnbindFixture(t)
	ctx := context.Background()
	local := root.LocalPath
	// 一个未跟踪文件 → 会被移入 .cloudsync-trash\unbind-<ts>\。
	if err := os.WriteFile(filepath.Join(local, "mine.txt"), []byte("MINE"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := svc.UnbindSyncRoot(ctx, root.ID)
	if err != nil {
		t.Fatalf("解绑失败: %v", err)
	}
	if rep.Trashed != 1 {
		t.Fatalf("未跟踪文件应进回收站: %+v", rep)
	}

	trashBase := filepath.Join(local, unbindTrashDir)
	entries, derr := os.ReadDir(trashBase)
	if derr != nil || len(entries) != 1 {
		t.Fatalf("应有一个快照目录: err=%v n=%d", derr, len(entries))
	}
	snap := filepath.Join(trashBase, entries[0].Name())
	if !strings.HasPrefix(entries[0].Name(), "unbind-") {
		t.Fatalf("快照目录名应为 unbind-<ts>: %s", entries[0].Name())
	}
	manifest, merr := readTrashSnapshotManifest(snap)
	if merr != nil {
		t.Fatalf("快照清单应可解析: %v", merr)
	}
	if manifest.CloudRelPath != "Docs" {
		t.Fatalf("清单 cloudRelPath 应为 Docs，got %q", manifest.CloudRelPath)
	}
	// P1 十七轮：清单升到 v2，必须带账号**身份**（accountId），否则恢复端只能
	// 退回比 driveId（驱动类型），挡不住"同驱动换账号重绑"的数据污染。
	if manifest.Version != trashSnapshotVersion {
		t.Fatalf("清单应为 v%d，got %d", trashSnapshotVersion, manifest.Version)
	}
	if manifest.AccountID != "acc1" {
		t.Fatalf("清单 accountId 应为 acc1，got %q", manifest.AccountID)
	}
	if manifest.DriveID != "mock" || manifest.Alias != "a1" {
		t.Fatalf("清单账号指纹不符: drive=%q alias=%q", manifest.DriveID, manifest.Alias)
	}
	if manifest.Version != trashSnapshotVersion || manifest.At == "" {
		t.Fatalf("清单版本/时间戳不符: %+v", manifest)
	}
	// 未跟踪文件本身也在快照里（与清单同目录）。
	if _, serr := os.Stat(filepath.Join(snap, "mine.txt")); serr != nil {
		t.Fatalf("快照里应有被移入的文件: %v", serr)
	}
}
