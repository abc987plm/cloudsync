// SPDX-License-Identifier: AGPL-3.0-or-later
// trashrestore_test.go —— 重绑自动恢复回收站快照（P0 十七轮）。
//
// 验收口径（用户裁决）：只在"同一云盘路径 + 同一账号"时恢复；任何不确定
// （清单缺失/路径不符/账号读不到）一律不动文件（第 11 轮数据污染事故的护栏）。
package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// seedTrashSnapshot 在本地根下造一个解绑快照目录（用生产写盘函数，保证格式
// 与 unbind.go 完全一致），返回快照目录绝对路径。
func seedTrashSnapshot(t *testing.T, localRoot, snapshotName, cloudRel, driveID string,
	files map[string]string) string {
	t.Helper()
	snap := filepath.Join(localRoot, unbindTrashDir, snapshotName)
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatalf("建快照目录失败: %v", err)
	}
	oldRoot := &model.SyncRoot{ID: "old-root", CloudRelPath: cloudRel, LocalPath: localRoot}
	oldAcc := &model.Account{ID: "acc1", DriveID: driveID, Alias: "a1"}
	if err := writeTrashSnapshotManifest(snap, oldRoot, oldAcc); err != nil {
		t.Fatalf("写快照清单失败: %v", err)
	}
	for rel, content := range files {
		p := filepath.Join(snap, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("建快照子目录失败: %v", err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("写快照文件失败: %v", err)
		}
	}
	return snap
}

// readAt 读文件内容（失败即 Fatal）。
func readAt(t *testing.T, abs string) string {
	t.Helper()
	b, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("读文件失败 %s: %v", abs, err)
	}
	return string(b)
}

// newRestoreFixture 复用解绑夹具（真 sqlite + 账号 acc1/mock/a1 + Service）。
func newRestoreFixture(t *testing.T) (*Service, *model.SyncRoot, string) {
	t.Helper()
	svc, _, fixtureRoot := newUnbindFixture(t)
	local := t.TempDir()
	// 待重绑的**新**同步盘：云端路径与夹具账号（mock）一致 → 同源。
	root := &model.SyncRoot{
		ID: "rebind-root", AccountID: "acc1", CloudRelPath: fixtureRoot.CloudRelPath,
		LocalPath: local,
	}
	return svc, root, local
}

// TestRestoreTrashOnRebind 同源重绑：2 个文件恢复、1 个同名同尺寸丢弃、
// 1 个同名不同尺寸改名落地，快照与空回收站目录被清理（只删空目录）。
func TestRestoreTrashOnRebind(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()

	// 快照内容：a.txt、sub/b.txt（新文件）；same.txt（与本地同名同尺寸）；
	// diff.txt（与本地同名不同尺寸）。
	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101", root.CloudRelPath, "mock",
		map[string]string{
			"a.txt":     strings.Repeat("A", 10),
			"sub/b.txt": strings.Repeat("B", 20),
			"same.txt":  "SAME",
			"diff.txt":  strings.Repeat("D", 100),
		})
	// 本地既有文件：同名同尺寸 / 同名不同尺寸。
	if err := os.WriteFile(filepath.Join(local, "same.txt"), []byte("SAME"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "diff.txt"), []byte("DIFF"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.Skipped {
		t.Fatalf("同源重绑不应跳过: reason=%s", rep.Reason)
	}
	if rep.Restored != 2 || rep.SkippedSame != 1 || rep.Renamed != 1 || len(rep.Failed) != 0 {
		t.Fatalf("恢复计数不符: %+v", rep)
	}
	// 恢复的文件真的回到本地根（含子目录）。
	if got := readAt(t, filepath.Join(local, "a.txt")); got != strings.Repeat("A", 10) {
		t.Fatalf("a.txt 内容不符: %q", got)
	}
	if got := readAt(t, filepath.Join(local, "sub", "b.txt")); got != strings.Repeat("B", 20) {
		t.Fatalf("sub/b.txt 内容不符: %q", got)
	}
	// 同名同尺寸：本地保留、快照副本丢弃（不重复上传）。
	if got := readAt(t, filepath.Join(local, "same.txt")); got != "SAME" {
		t.Fatalf("same.txt 应保留本地既有内容: %q", got)
	}
	if _, serr := os.Stat(filepath.Join(snap, "same.txt")); !os.IsNotExist(serr) {
		t.Fatal("同名同尺寸的快照副本应被删除")
	}
	// 同名不同尺寸：既有文件保留 + (restored) 落地，两份都在。
	if got := readAt(t, filepath.Join(local, "diff.txt")); got != "DIFF" {
		t.Fatalf("既有 diff.txt 不应被覆盖: %q", got)
	}
	if got := readAt(t, filepath.Join(local, "diff (restored).txt")); got != strings.Repeat("D", 100) {
		t.Fatalf("改名落地的 diff (restored).txt 内容不符: %q", got)
	}
	// 快照被清空删除；回收站目录（已空）也一并回收。
	if _, serr := os.Stat(snap); !os.IsNotExist(serr) {
		t.Fatal("恢复完毕后空快照目录应被删除（只删空目录）")
	}
	if _, serr := os.Stat(filepath.Join(local, unbindTrashDir)); !os.IsNotExist(serr) {
		t.Fatal("空回收站目录应被回收")
	}
	// 本地根目录本身绝不能被删（护栏）。
	if _, serr := os.Stat(local); serr != nil {
		t.Fatalf("同步盘本地根不得被删除: %v", serr)
	}
}

// TestRestoreTrashSkipsDifferentCloud 重绑到不同云盘路径 → 一个文件都不动。
func TestRestoreTrashSkipsDifferentCloud(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()
	root.CloudRelPath = "Pics" // 与快照记录的 Docs 不同

	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101", "Docs", "mock",
		map[string]string{"a.txt": "AAA"})

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped || rep.Reason != reasonDifferentCloud {
		t.Fatalf("不同云路径应跳过 different_cloud_path: %+v", rep)
	}
	if rep.Restored != 0 || rep.Renamed != 0 || rep.SkippedSame != 0 {
		t.Fatalf("不同云路径不得移动任何文件: %+v", rep)
	}
	if _, serr := os.Stat(filepath.Join(local, "a.txt")); !os.IsNotExist(serr) {
		t.Fatal("不同云路径不得把文件放进本地根（数据污染）")
	}
	if _, serr := os.Stat(filepath.Join(snap, "a.txt")); serr != nil {
		t.Fatal("快照必须原地保留，等用户处理")
	}
}

// TestRestoreTrashSkipsDifferentAccount 同路径但不同账号（driveId 不同）→ 不恢复。
func TestRestoreTrashSkipsDifferentAccount(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()
	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101", root.CloudRelPath, "other-drive",
		map[string]string{"a.txt": "AAA"})

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped || rep.Reason != reasonDifferentCloud {
		t.Fatalf("账号不同应跳过 different_cloud_path: %+v", rep)
	}
	if _, serr := os.Stat(filepath.Join(snap, "a.txt")); serr != nil {
		t.Fatal("快照必须原地保留")
	}
}

// TestRestoreTrashDisabled 开关关闭 → 不动快照（Reason=disabled）。
func TestRestoreTrashDisabled(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()
	seedTrashSnapshot(t, local, "unbind-20260101-010101", root.CloudRelPath, "mock",
		map[string]string{"a.txt": "AAA"})
	if err := svc.opt.Store.Settings().Set(ctx, SettingKeyRestoreTrashOnRebind, "global", "false"); err != nil {
		t.Fatalf("写设置失败: %v", err)
	}

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped || rep.Reason != reasonDisabled {
		t.Fatalf("开关关闭应跳过 disabled: %+v", rep)
	}
	if _, serr := os.Stat(filepath.Join(local, "a.txt")); !os.IsNotExist(serr) {
		t.Fatal("开关关闭时不得恢复文件")
	}
}

// TestRestoreTrashRenamesOnConflict 多级改名：目标已存在且不同 → (restored)、
// 再撞车 → (restored 2)，既有文件一律不覆盖。
func TestRestoreTrashRenamesOnConflict(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()
	seedTrashSnapshot(t, local, "unbind-20260101-010101", root.CloudRelPath, "mock",
		map[string]string{"x.txt": strings.Repeat("S", 50)})
	// 既有 x.txt 与 x (restored).txt 都占位（尺寸均不同）。
	if err := os.WriteFile(filepath.Join(local, "x.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "x (restored).txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.Renamed != 1 || rep.Restored != 0 {
		t.Fatalf("撞车应改名落地一次: %+v", rep)
	}
	if got := readAt(t, filepath.Join(local, "x.txt")); got != "one" {
		t.Fatalf("既有 x.txt 不得被覆盖: %q", got)
	}
	if got := readAt(t, filepath.Join(local, "x (restored 2).txt")); got != strings.Repeat("S", 50) {
		t.Fatalf("应落地 x (restored 2).txt，实际内容 %q", got)
	}
}

// TestRestoreTrashUnsafeRoot 危险本地根（空/卷根）→ 拒绝（沿用 unbind 护栏）。
func TestRestoreTrashUnsafeRoot(t *testing.T) {
	svc, root, _ := newRestoreFixture(t)
	ctx := context.Background()
	for _, unsafe := range []string{"", ".", filepath.VolumeName(root.LocalPath) + string(filepath.Separator)} {
		root.LocalPath = unsafe
		rep, err := svc.RestoreTrashSnapshot(ctx, root)
		if err != nil {
			t.Fatalf("护栏路径不应报错（%q）: %v", unsafe, err)
		}
		if !rep.Skipped || rep.Reason != reasonUnsafeLocalRoot {
			t.Fatalf("危险路径 %q 应拒绝 unsafe_local_root: %+v", unsafe, rep)
		}
	}
}

// TestRestoreTrashManifestMissing 清单缺失/损坏 → 保守跳过（无法证明同源）。
func TestRestoreTrashManifestMissing(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()
	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101", root.CloudRelPath, "mock",
		map[string]string{"a.txt": "AAA"})
	if err := os.Remove(filepath.Join(snap, trashSnapshotManifest)); err != nil {
		t.Fatalf("删清单失败: %v", err)
	}
	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped || rep.Reason != reasonManifestMissing {
		t.Fatalf("清单缺失应跳过 manifest_missing: %+v", rep)
	}

	// 无快照目录 → no_snapshot。
	root2 := &model.SyncRoot{ID: "r2", AccountID: "acc1", CloudRelPath: "Docs",
		LocalPath: t.TempDir()}
	rep2, err := svc.RestoreTrashSnapshot(ctx, root2)
	if err != nil {
		t.Fatalf("无快照不应报错: %v", err)
	}
	if !rep2.Skipped || rep2.Reason != reasonNoSnapshot {
		t.Fatalf("无快照应跳过 no_snapshot: %+v", rep2)
	}
}

// TestRestoreTrashUsesLatestSnapshot 多个快照时只取名字字典序最大（最新）的。
func TestRestoreTrashUsesLatestSnapshot(t *testing.T) {
	svc, root, local := newRestoreFixture(t)
	ctx := context.Background()
	seedTrashSnapshot(t, local, "unbind-20251201-000000", root.CloudRelPath, "mock",
		map[string]string{"old.txt": "OLD"})
	seedTrashSnapshot(t, local, "unbind-20260101-000000", root.CloudRelPath, "mock",
		map[string]string{"new.txt": "NEW"})

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.Restored != 1 {
		t.Fatalf("应只恢复最新快照的 1 个文件: %+v", rep)
	}
	if got := readAt(t, filepath.Join(local, "new.txt")); got != "NEW" {
		t.Fatalf("应恢复最新快照: %q", got)
	}
	if _, serr := os.Stat(filepath.Join(local, "old.txt")); !os.IsNotExist(serr) {
		t.Fatal("较旧快照不应被恢复")
	}
}
