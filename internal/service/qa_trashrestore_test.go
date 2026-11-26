// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_trashrestore_test.go —— 独立回归验证：重绑恢复回收站快照的护栏与破坏面。
//
// 用户裁决的硬约束（P0 十七轮 9d24fa2）：
//  1. 只有"同一云盘路径 + 同一账号"才恢复；不符时**一个文件都不许动**，快照原地保留；
//  2. 绝不 RemoveAll，只删空目录；
//  3. 有文件恢复失败时清单必须保留（否则剩余文件下次变成 manifest_missing 再也救不回来）。
//
// 本文件与实现方 trashrestore_test.go 的差异（刻意选不同角度"打"）：
//   - 护栏用例同时断言"快照内文件仍在 + 清单仍在 + 本地根没有出现任何文件"；
//   - 失败保留清单做**两次连续重绑**，验证第二次能继续救回剩余文件；
//   - 追一条"同名同尺寸只比 size"的行为固化用例（宽松点，见报告）。
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// qaRebindFixture 构造"待重绑"的新同步盘 + 数据库句柄（用于造第二个账号）。
func qaRebindFixture(t *testing.T) (*Service, *model.SyncRoot, string, func(acc *model.Account)) {
	t.Helper()
	svc, db, fixtureRoot := newUnbindFixture(t)
	local := t.TempDir()
	root := &model.SyncRoot{
		ID: "qa-rebind", AccountID: "acc1",
		CloudRelPath: fixtureRoot.CloudRelPath, LocalPath: local,
	}
	createAcc := func(acc *model.Account) {
		t.Helper()
		if err := db.Accounts().Create(context.Background(), acc); err != nil {
			t.Fatalf("建第二个账号失败: %v", err)
		}
	}
	return svc, root, local, createAcc
}

// qaAssertNoFileInRoot 断言本地根本身没有被"灌入"任何文件（数据污染的判定）。
func qaAssertNoFileInRoot(t *testing.T, local string, wantSnapshotFiles []string) {
	t.Helper()
	entries, err := os.ReadDir(local)
	if err != nil {
		t.Fatalf("读本地根失败: %v", err)
	}
	for _, e := range entries {
		if e.Name() == unbindTrashDir {
			continue // 回收站自身
		}
		t.Fatalf("护栏失效：本地根出现非预期条目 %q（应只留 %v 在快照里）",
			e.Name(), wantSnapshotFiles)
	}
}

// TestQARestoreGuardCrossCloudAndCrossDrive 跨云污染护栏：
// 云路径不同 / driveId 不同 → 一个文件都不许移动，快照与清单原地保留。
func TestQARestoreGuardCrossCloudAndCrossDrive(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		manifestRel string
		manifestDrv string
		rootRelFunc func(defaultRel string) string
		wantReason  string
	}{
		{
			name:        "云路径不同（Docs → Docs2）",
			manifestRel: "Docs", manifestDrv: "mock",
			rootRelFunc: func(string) string { return "Docs2" },
			wantReason:  reasonDifferentCloud,
		},
		{
			name:        "driveId 不同（换驱动/换账号类型）",
			manifestRel: "Docs", manifestDrv: "other-drive",
			rootRelFunc: func(def string) string { return def },
			wantReason:  reasonDifferentCloud,
		},
		{
			name:        "云路径仅大小写不同（保守视为不同源）",
			manifestRel: "Docs", manifestDrv: "mock",
			rootRelFunc: func(string) string { return "docs" },
			wantReason:  reasonDifferentCloud,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, root, local, _ := qaRebindFixture(t)
			files := map[string]string{"keep.txt": "KEEP-ME", "sub/deep.txt": "DEEP"}
			snap := seedTrashSnapshot(t, local, "unbind-20260101-010101",
				tc.manifestRel, tc.manifestDrv, files)
			root.CloudRelPath = tc.rootRelFunc(root.CloudRelPath)

			rep, err := svc.RestoreTrashSnapshot(ctx, root)
			if err != nil {
				t.Fatalf("护栏路径不应返回错误: %v", err)
			}
			if !rep.Skipped || rep.Reason != tc.wantReason {
				t.Fatalf("应跳过 %s，got %+v", tc.wantReason, rep)
			}
			if rep.Restored != 0 || rep.Renamed != 0 || rep.SkippedSame != 0 || len(rep.Failed) != 0 {
				t.Fatalf("不同源不得有任何文件动作: %+v", rep)
			}
			qaAssertNoFileInRoot(t, local, []string{"keep.txt", "sub/deep.txt"})
			// 快照（含子目录、清单）必须完整保留。
			if _, serr := os.Stat(filepath.Join(snap, trashSnapshotManifest)); serr != nil {
				t.Fatalf("清单必须保留: %v", serr)
			}
			for rel := range files {
				if _, serr := os.Stat(filepath.Join(snap, filepath.FromSlash(rel))); serr != nil {
					t.Fatalf("快照文件 %s 必须原地保留: %v", rel, serr)
				}
			}
		})
	}
}

// TestQARestoreCrossAccountSameDriveType 跨账号护栏（P1 十七轮回归锚点）：
// 同一驱动类型（mock）下的**不同账号**重绑到同一本地路径 + 同一云路径，
// 必须 zero-move 并报 different_account。
//
// 背景：修复前清单只记 driveId（= 驱动类型），A 账号的文件会被恢复到 B 账号
// 的盘里并随首次对账上传到 B 的云端（第 11 轮数据污染事故同类）。
// 修复后清单 v2 记 accountId，按账号身份判定。
func TestQARestoreCrossAccountSameDriveType(t *testing.T) {
	ctx := context.Background()
	svc, root, local, createAcc := qaRebindFixture(t)
	// 第二个账号：同驱动类型（mock），不同账号 ID。
	createAcc(&model.Account{ID: "acc2", DriveID: "mock", Alias: "a2",
		Status: model.AccountNormal})

	// 快照由解绑侧生产函数写入（当前版本 = v2，含 accountId=acc1）。
	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101",
		root.CloudRelPath, "mock", map[string]string{"from-acc1.txt": "ACC1"})

	root.AccountID = "acc2" // 换成另一个同类型账号重绑
	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped {
		t.Fatalf("换账号（同驱动类型）必须拒绝恢复，实际 %+v", rep)
	}
	if rep.Reason != reasonDifferentAccount && rep.Reason != reasonDifferentCloud {
		t.Fatalf("拒绝原因应为 different_account（或 different_cloud_path），got %q", rep.Reason)
	}
	if rep.Restored != 0 || rep.Renamed != 0 || rep.SkippedSame != 0 || len(rep.Failed) != 0 {
		t.Fatalf("换账号不得有任何文件动作: %+v", rep)
	}
	// 数据污染判定：本地根不得出现 acc1 的文件。
	qaAssertNoFileInRoot(t, local, []string{"from-acc1.txt"})
	// 快照原地保留（用户仍可手工取回）。
	if _, serr := os.Stat(filepath.Join(snap, "from-acc1.txt")); serr != nil {
		t.Fatalf("快照必须原地保留: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(snap, trashSnapshotManifest)); serr != nil {
		t.Fatalf("清单必须原地保留: %v", serr)
	}
}

// TestQARestoreV1ManifestCompat v1 旧清单（无 accountId）兼容路径：
// 必须"可读"而不是 manifest_missing；只比 driveId —— 同驱动 → 恢复，
// 不同驱动 → different_account（v1 时代 driveId 被当作账号身份）。
func TestQARestoreV1ManifestCompat(t *testing.T) {
	ctx := context.Background()

	seedV1 := func(t *testing.T, local, snapName, cloudRel, driveID string,
		files map[string]string) string {
		t.Helper()
		snap := filepath.Join(local, unbindTrashDir, snapName)
		if err := os.MkdirAll(snap, 0o755); err != nil {
			t.Fatal(err)
		}
		m := `{"version":1,"at":"2025-12-01T00:00:00Z","cloudRelPath":"` + cloudRel +
			`","driveId":"` + driveID + `"}`
		if err := os.WriteFile(filepath.Join(snap, trashSnapshotManifest), []byte(m), 0o644); err != nil {
			t.Fatal(err)
		}
		for rel, body := range files {
			p := filepath.Join(snap, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return snap
	}

	// ① v1 清单 + 同云路径 + 同驱动 → 恢复（不得报 manifest_missing），
	// 且必须留 WARN `sync.restore.legacy_manifest`（UAT 口径：兼容成功 + 有告警）。
	logs := qaCaptureSlog(t)
	svc, root, local, _ := qaRebindFixture(t)
	seedV1(t, local, "unbind-20251201-000000", root.CloudRelPath, "mock",
		map[string]string{"legacy.txt": "LEGACY"})
	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.Skipped {
		t.Fatalf("v1 旧清单必须可读（不能当 manifest_missing），got reason=%q", rep.Reason)
	}
	if rep.Restored != 1 {
		t.Fatalf("v1 同驱动应恢复 1 个文件: %+v", rep)
	}
	if got := readAt(t, filepath.Join(local, "legacy.txt")); got != "LEGACY" {
		t.Fatalf("v1 恢复内容不符: %q", got)
	}
	if !strings.Contains(logs.String(), "sync.restore.legacy_manifest") {
		t.Fatalf("v1 清单必须留 WARN sync.restore.legacy_manifest（无法校验账号身份）:\n%s",
			logs.String())
	}

	// ② v1 清单 + 驱动不同 → 视为"不同账号/驱动"（v1 无账号身份可比）。
	svc2, root2, local2, _ := qaRebindFixture(t)
	seedV1(t, local2, "unbind-20251201-000000", root2.CloudRelPath, "other-drive",
		map[string]string{"legacy.txt": "LEGACY"})
	rep2, err := svc2.RestoreTrashSnapshot(ctx, root2)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep2.Skipped || rep2.Reason != reasonDifferentAccount {
		t.Fatalf("v1 + 驱动不同应 different_account: %+v", rep2)
	}
	qaAssertNoFileInRoot(t, local2, []string{"legacy.txt"})
}

// TestQARestorePicksNewestSameOriginSnapshot 快照选择语义：不再"只取最新"，
// 而是从新到旧取**第一个同源**。最新属于别的云盘时，必须回退到次新的同源快照，
// 且别的云盘的快照必须原地不动。
func TestQARestorePicksNewestSameOriginSnapshot(t *testing.T) {
	ctx := context.Background()
	svc, root, local, _ := qaRebindFixture(t)

	// 次新：同源（= 当前绑定路径）。
	seedTrashSnapshot(t, local, "unbind-20260101-000000", root.CloudRelPath, "mock",
		map[string]string{"old.txt": "OLD"})
	// 最新：别的云盘。
	pics := seedTrashSnapshot(t, local, "unbind-20260105-000000", "Pics", "mock",
		map[string]string{"pics.txt": "PICS"})

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.Skipped || rep.Restored != 1 {
		t.Fatalf("应回退恢复次新同源快照的 1 个文件: %+v", rep)
	}
	if got := readAt(t, filepath.Join(local, "old.txt")); got != "OLD" {
		t.Fatalf("同源快照文件应回到本地: %q", got)
	}
	if _, serr := os.Stat(filepath.Join(local, "pics.txt")); !os.IsNotExist(serr) {
		t.Fatal("别的云盘的快照文件绝不能被恢复到本盘（数据污染）")
	}
	// 不同源快照必须原地保留（含文件与清单）。
	if _, serr := os.Stat(filepath.Join(pics, "pics.txt")); serr != nil {
		t.Fatalf("不同源快照文件应原地保留: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(pics, trashSnapshotManifest)); serr != nil {
		t.Fatalf("不同源快照清单应原地保留: %v", serr)
	}
}

// TestQARestoreAllSnapshotsNotSameOrigin 全部不同源时：reason 报**最新那个**的
// 结论，且零移动、所有快照原地保留。
func TestQARestoreAllSnapshotsNotSameOrigin(t *testing.T) {
	ctx := context.Background()
	svc, root, local, createAcc := qaRebindFixture(t)
	createAcc(&model.Account{ID: "acc2", DriveID: "mock", Alias: "a2",
		Status: model.AccountNormal})

	// 更旧：不同账号（different_account）。
	acc2Snap := filepath.Join(local, unbindTrashDir, "unbind-20251201-000000")
	if err := os.MkdirAll(acc2Snap, 0o755); err != nil {
		t.Fatal(err)
	}
	v2 := `{"version":2,"accountId":"acc2","cloudRelPath":"` + root.CloudRelPath +
		`","driveId":"mock"}`
	if err := os.WriteFile(filepath.Join(acc2Snap, trashSnapshotManifest), []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acc2Snap, "a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 最新：同账号但不同云路径（different_cloud_path）。
	newest := seedTrashSnapshot(t, local, "unbind-20260105-000000", "Pics", "mock",
		map[string]string{"p.txt": "P"})

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped {
		t.Fatalf("全部不同源应跳过: %+v", rep)
	}
	if rep.Reason != reasonDifferentCloud {
		t.Fatalf("reason 应报最新那个快照的结论 different_cloud_path，got %q", rep.Reason)
	}
	qaAssertNoFileInRoot(t, local, []string{"a.txt", "p.txt"})
	for _, snap := range []string{acc2Snap, newest} {
		if _, serr := os.Stat(filepath.Join(snap, trashSnapshotManifest)); serr != nil {
			t.Fatalf("快照清单必须原地保留 %s: %v", snap, serr)
		}
	}
}

// TestQARestoreAllManifestsBroken 三份清单全坏（缺失/非法 JSON/版本不支持）→
// manifest_missing，零移动，快照原地保留。
func TestQARestoreAllManifestsBroken(t *testing.T) {
	ctx := context.Background()
	svc, root, local, _ := qaRebindFixture(t)

	base := filepath.Join(local, unbindTrashDir)
	// ① 清单缺失。
	s1 := filepath.Join(base, "unbind-20260101-000000")
	// ② 非法 JSON。
	s2 := filepath.Join(base, "unbind-20260102-000000")
	// ③ 版本不支持。
	s3 := filepath.Join(base, "unbind-20260103-000000")
	for _, d := range []string{s1, s2, s3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.txt"), []byte("F"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s2, trashSnapshotManifest), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s3, trashSnapshotManifest),
		[]byte(`{"version":99,"cloudRelPath":"Docs","driveId":"mock"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !rep.Skipped || rep.Reason != reasonManifestMissing {
		t.Fatalf("清单全坏应 manifest_missing: %+v", rep)
	}
	if rep.Restored != 0 || len(rep.Failed) != 0 {
		t.Fatalf("清单不可用时不得动任何文件: %+v", rep)
	}
	qaAssertNoFileInRoot(t, local, []string{"f.txt"})
	for _, d := range []string{s1, s2, s3} {
		if _, serr := os.Stat(filepath.Join(d, "f.txt")); serr != nil {
			t.Fatalf("快照 %s 的文件必须原地保留: %v", d, serr)
		}
	}
}

// TestQARestoreV1ManifestSameDriveTwoAccountsKnownRisk **已知限制固化（不是护栏）**：
// v1 清单没有 accountId，恢复端只能退回比 driveId → **同驱动类型的两个账号**
// 重绑到同一云端路径时，A 账号的旧文件会被恢复到 B 账号的盘并随首次对账上传。
//
// 契约口径（architect 裁决 68d2f62 / 5add5b7）：v1 残留是「有界但**不会自动收敛**」
// ——新一轮解绑只在 .cloudsync-trash 下**新增** v2 快照，不迁移也不删除旧 v1；
// 旧 v1 在新快照被消费清理之后仍可能被"从新到旧取第一个同源"选中。
// 缓解：关 sync.restore_trash_on_rebind / 手工删旧 unbind-<ts> 目录。
//
// 本用例显式断言"风险确实存在"（architect 要求按已知限制记录，而不是断言它被拦住）。
// 若将来护栏收紧到能识别 v1 的账号，本用例会失败 —— 届时把它反转成
// `reason=different_account` + 零移动即可。
func TestQARestoreV1ManifestSameDriveTwoAccountsKnownRisk(t *testing.T) {
	ctx := context.Background()
	svc, root, local, createAcc := qaRebindFixture(t)
	createAcc(&model.Account{ID: "acc2", DriveID: "mock", Alias: "a2",
		Status: model.AccountNormal})

	// v1 清单：无 accountId，只有 driveId=mock（两个账号同属该驱动类型）。
	snap := filepath.Join(local, unbindTrashDir, "unbind-20251201-000000")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	v1 := `{"version":1,"at":"2025-12-01T00:00:00Z","cloudRelPath":"` +
		root.CloudRelPath + `","driveId":"mock"}`
	if err := os.WriteFile(filepath.Join(snap, trashSnapshotManifest), []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "acc1-secret.txt"), []byte("A1"), 0o644); err != nil {
		t.Fatal(err)
	}

	root.AccountID = "acc2" // 另一个同驱动类型账号重绑同一路径
	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.Skipped {
		t.Fatalf("护栏已收紧（reason=%s）：请把本用例反转为断言 different_account + 零移动",
			rep.Reason)
	}
	if rep.Restored != 1 {
		t.Fatalf("已知限制场景应恢复 1 个文件（v1 退回 driveId 判定）: %+v", rep)
	}
	if got := readAt(t, filepath.Join(local, "acc1-secret.txt")); got != "A1" {
		t.Fatalf("已知限制：A 账号文件被恢复到 B 账号盘，内容 %q", got)
	}
	t.Log("已知限制（有界但不会自动收敛）：v1 清单 + 同驱动双账号 → 跨账号恢复成立；" +
		"随首次对账会上传到 B 账号云端；缓解见 §15.0.G")
}

// qaLogCapture 是并发安全的 slog 输出缓冲。
type qaLogCapture struct {
	mu  stdsync.Mutex
	buf bytes.Buffer
}

func (c *qaLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *qaLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// qaCaptureSlog 把默认 logger 换成内存捕获（t.Cleanup 自动还原）。
func qaCaptureSlog(t *testing.T) *qaLogCapture {
	t.Helper()
	cap := &qaLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

// TestQAUnbindDegradesManifestToV1 解绑时读不到账号 → 清单降级写 version=1
// （绝不写"看起来 v2、实则无账号身份"的伪 v2），恢复端据此走 legacy 路径。
//
// 说明：store 的外键不允许建出"账号不存在"的同步盘（STORE_IO），因此这条在
// 清单写入点（unbind.go 的 ensureSnapshot 唯一调用方）上直接断言。
func TestQAUnbindDegradesManifestToV1(t *testing.T) {
	root := &model.SyncRoot{ID: "r-ghost", CloudRelPath: "Ghost", LocalPath: t.TempDir()}

	// ① acc == nil（账户读不到）→ version 1 + 无 accountId/driveId。
	deg := t.TempDir()
	if err := writeTrashSnapshotManifest(deg, root, nil); err != nil {
		t.Fatalf("写清单失败: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(deg, trashSnapshotManifest))
	if err != nil {
		t.Fatalf("读清单失败: %v", err)
	}
	var m trashSnapshotManifestData
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("清单解析失败: %v", err)
	}
	if m.Version != trashSnapshotLegacyVersion {
		t.Fatalf("无账号时清单必须降级 version=%d（不得写伪 v2），got %d",
			trashSnapshotLegacyVersion, m.Version)
	}
	if m.AccountID != "" {
		t.Fatalf("降级清单不应有 accountId，got %q", m.AccountID)
	}

	// ② 对照组：有账号 → version 2 + accountId（降级只在真的缺身份时发生）。
	ok := t.TempDir()
	acc := &model.Account{ID: "acc1", DriveID: "mock", Alias: "a1"}
	if err := writeTrashSnapshotManifest(ok, root, acc); err != nil {
		t.Fatalf("写清单失败: %v", err)
	}
	raw2, err := os.ReadFile(filepath.Join(ok, trashSnapshotManifest))
	if err != nil {
		t.Fatalf("读清单失败: %v", err)
	}
	var m2 trashSnapshotManifestData
	if err := json.Unmarshal(raw2, &m2); err != nil {
		t.Fatalf("清单解析失败: %v", err)
	}
	if m2.Version != trashSnapshotVersion || m2.AccountID != "acc1" {
		t.Fatalf("有账号时应写 v%d 且带 accountId，got v%d acc=%q",
			trashSnapshotVersion, m2.Version, m2.AccountID)
	}
}

// TestQARestoreFailedKeepsManifestAndRetries 失败保留清单：首次重绑有一个文件
// 恢复失败 → 清单与快照必须仍在；修好阻塞后**再次重绑**能继续救回剩余文件。
func TestQARestoreFailedKeepsManifestAndRetries(t *testing.T) {
	ctx := context.Background()
	svc, root, local, _ := qaRebindFixture(t)
	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101",
		root.CloudRelPath, "mock", map[string]string{
			"ok.txt":     "OK",
			"docs/a.txt": "BLOCKED",
		})
	// 阻塞手段：本地根下用**同名文件**占住目录位（docs 是文件而非目录）。
	if err := os.WriteFile(filepath.Join(local, "docs"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复不应返回错误（失败落 Failed）: %v", err)
	}
	if rep.Restored != 1 || len(rep.Failed) != 1 {
		t.Fatalf("应 1 成功 1 失败，got %+v", rep)
	}
	if rep.Failed[0] != "docs/a.txt" {
		t.Fatalf("失败清单不符: %v", rep.Failed)
	}
	// 关键：清单 + 未恢复文件必须原地保留（否则下次就成 manifest_missing）。
	if _, serr := os.Stat(filepath.Join(snap, trashSnapshotManifest)); serr != nil {
		t.Fatalf("有失败时清单必须保留: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(snap, "docs", "a.txt")); serr != nil {
		t.Fatalf("未恢复的文件必须留在快照里: %v", serr)
	}
	if got := readAt(t, filepath.Join(local, "ok.txt")); got != "OK" {
		t.Fatalf("成功的文件应已恢复: %q", got)
	}

	// 修好阻塞（删掉占位文件）→ 再次重绑：剩余文件被救回，快照清空回收。
	if err := os.Remove(filepath.Join(local, "docs")); err != nil {
		t.Fatal(err)
	}
	rep2, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("二次恢复失败: %v", err)
	}
	if rep2.Skipped || rep2.Restored != 1 || len(rep2.Failed) != 0 {
		t.Fatalf("二次重绑应救回剩余 1 个文件: %+v", rep2)
	}
	if got := readAt(t, filepath.Join(local, "docs", "a.txt")); got != "BLOCKED" {
		t.Fatalf("剩余文件内容不符: %q", got)
	}
	if _, serr := os.Stat(snap); !os.IsNotExist(serr) {
		t.Fatal("全部恢复后快照目录应被回收（只删空目录）")
	}
	// 本地根绝不能被删（护栏）。
	if _, serr := os.Stat(local); serr != nil {
		t.Fatalf("本地根不得被删除: %v", serr)
	}
}

// TestQARestoreSameSizeOnly 已知宽松点固化：同名同尺寸只比 size（不比 hash/mtime），
// 内容不同也会被当作"云端已有同一份"而丢弃快照副本。
func TestQARestoreSameSizeOnly(t *testing.T) {
	ctx := context.Background()
	svc, root, local, _ := qaRebindFixture(t)
	snap := seedTrashSnapshot(t, local, "unbind-20260101-010101",
		root.CloudRelPath, "mock", map[string]string{"same-len.txt": "AAAAA"})
	// 同名同长度（5 字节）但内容完全不同。
	if err := os.WriteFile(filepath.Join(local, "same-len.txt"), []byte("BBBBB"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := svc.RestoreTrashSnapshot(ctx, root)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if rep.SkippedSame != 1 || rep.Renamed != 0 || rep.Restored != 0 {
		t.Fatalf("同名同尺寸应按'已有一份'丢弃快照副本: %+v", rep)
	}
	// 本地内容被保留（不覆盖是正确的），但快照里的"AAAAA"被静默丢弃 = 宽松点。
	if got := readAt(t, filepath.Join(local, "same-len.txt")); got != "BBBBB" {
		t.Fatalf("本地既有文件不得被覆盖: %q", got)
	}
	if _, serr := os.Stat(filepath.Join(snap, "same-len.txt")); !os.IsNotExist(serr) {
		t.Fatal("同尺寸副本应被删除（当前实现）")
	}
	t.Log("已知宽松点：只比 size，AAAAA 的快照副本被丢弃（内容不同的同名文件会丢一份）")
}

// TestQARestoreNoRemoveAllInService 静态护栏：service 层新代码不得出现 RemoveAll。
func TestQARestoreNoRemoveAllInService(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") ||
			strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			t.Fatalf("读文件失败 %s: %v", e.Name(), rerr)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue // 注释里的"严禁 RemoveAll"不算
			}
			if strings.Contains(trimmed, "RemoveAll") {
				t.Fatalf("%s:%d 出现 RemoveAll（用户目录禁用递归删除）: %s",
					e.Name(), i+1, trimmed)
			}
		}
	}
}
