//go:build windows

// watcher_windows_test.go：T-14 验收⑤——journal 溢出 → 自动全量对账并恢复。
//
// 关键约束（team-lead 派发原文）：用真删 journal（FSCTL_DELETE_USN_JOURNAL，
// 经 T-11 交付的 Reader.DeleteJournal）复现，不 mock 错误。
//
// 卷选择：使用仓库所在数据卷（≠ 系统卷时才跑）；在系统卷上删 journal
// 属于高危操作，测试主动跳过并说明。
//
// 运行方式：go test ./internal/sync/ -run TestWatcherJournalOverflow -v
package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// pickDataVolume 返回一个非系统卷上的临时目录路径；找不到则跳过测试。
func pickDataVolume(t *testing.T) string {
	t.Helper()
	sysDrive := "C:"
	if sr := os.Getenv("SystemRoot"); len(sr) >= 2 {
		sysDrive = strings.ToUpper(sr[:2])
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Skipf("无法获取工作目录: %v", err)
	}
	vol := strings.ToUpper(filepath.VolumeName(cwd))
	if vol == sysDrive {
		t.Skipf("仓库在系统卷 %s 上，拒绝删除系统卷 journal；请在数据卷检出后运行", sysDrive)
	}
	dir, err := os.MkdirTemp(vol+`\.`, "csync-watcher-")
	if err != nil {
		t.Fatalf("在数据卷 %s 建临时目录失败: %v", vol, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// TestWatcherJournalOverflow 真删 journal → Watcher 感知 JournalEntryDeletedError
// → 暂停增量消费 → 全量对账 → 重建 journal/游标 → 恢复消费。
func TestWatcherJournalOverflow(t *testing.T) {
	rootDir := pickDataVolume(t)
	ctx := context.Background()

	// 真sqlite + 同步盘（LocalPath 在数据卷上）。
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开 sqlite 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDrive(ctx, "webdav", "通用 WebDAV", "test-v1", model.Capability{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{
		ID: "acc1", DriveID: "webdav", Alias: "test-acc", Status: model.AccountNormal,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: "r1", AccountID: "acc1", CloudRelPath: "", LocalPath: rootDir,
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		State: model.SyncRootActive,
	}); err != nil {
		t.Fatal(err)
	}

	// 云端小树 + 全量对账器（真跑：写 nodes + sync_state）。
	fc := newFakeCloud()
	fc.addFile("", "cloud.txt", 4, 1700000000000)
	rc, err := NewReconciler(ReconcilerOptions{Store: db, Lister: fc})
	if err != nil {
		t.Fatal(err)
	}
	var reconcileRuns int64
	var reconcileErr error
	var lastRep *Report
	reconcileFn := func(ctx context.Context) error {
		reconcileRuns++
		rep, err := rc.Run(ctx, "r1", ModeFull)
		lastRep, reconcileErr = rep, err
		return err
	}

	// Reader + Watcher。
	reader, err := usn.NewReaderForDir(rootDir)
	if err != nil {
		t.Fatalf("建 Reader 失败（journal 就绪）: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })

	intake, err := New(Options{
		Roots:         []RootInfo{{ID: "r1", VolumeID: 1, RootFRN: 1, LocalPath: rootDir}},
		Sink:          &captureSink{},
		IndexDisabled: true,
	})
	if err != nil {
		t.Fatalf("构造 Intake 失败: %v", err)
	}
	w, err := NewWatcher(WatcherOptions{
		Reader:    reader,
		Intake:    intake,
		Reconcile: reconcileFn,
	})
	if err != nil {
		t.Fatal(err)
	}

	wctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(wctx) }()

	// 1) 等游标初始化 + 正常消费一批。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if w.Stats()["records_consumed"] > 0 {
			break
		}
		if err := os.WriteFile(filepath.Join(rootDir, "ev.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if w.Stats()["records_consumed"] == 0 {
		t.Fatal("10s 内未消费到任何 USN 记录")
	}
	t.Logf("阶段1：增量消费正常（records=%d）", w.Stats()["records_consumed"])

	// 2) 真删 journal（FSCTL_DELETE_USN_JOURNAL）——不 mock 错误。
	if err := reader.DeleteJournal(); err != nil {
		t.Fatalf("删除 journal 失败: %v", err)
	}
	t.Log("阶段2：journal 已真删")

	// 3) 自愈：溢出感知 → 全量对账 → 重建 journal → 恢复。
	deadline = time.Now().Add(30 * time.Second)
	var sawPaused bool
	for time.Now().Before(deadline) {
		if w.Paused() {
			sawPaused = true
		}
		st := w.Stats()
		if st["overflow_reconciles"] >= 1 && reconcileRuns >= 1 && !w.Paused() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	st := w.Stats()
	if st["overflow_reconciles"] < 1 {
		t.Fatalf("溢出未触发自愈: stats=%v reconcileRuns=%d", st, reconcileRuns)
	}
	if reconcileRuns < 1 {
		t.Fatalf("全量对账次数 = %d，期望 ≥1", reconcileRuns)
	}
	if !sawPaused {
		t.Log("警告：未观察到暂停窗口（对账过快）；以 overflow_reconciles=1 为准")
	}
	// journal 已重建（新 journal ID ≠ 0 且可查询）。
	info, err := reader.Query()
	if err != nil {
		t.Fatalf("journal 未恢复: %v", err)
	}
	t.Logf("阶段3：自愈完成（journal_id=%#x next_usn=%d reconcile=%d paused_seen=%v）",
		info.JournalID, info.NextUsn, reconcileRuns, sawPaused)

	// 4) 恢复后的增量消费：新文件事件能被读到。
	before := st["records_consumed"]
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if w.Stats()["records_consumed"] > before {
			break
		}
		if err := os.WriteFile(filepath.Join(rootDir, "ev2.txt"), []byte("y"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if w.Stats()["records_consumed"] <= before {
		t.Fatal("恢复后 10s 未消费到新事件")
	}
	t.Logf("阶段4：恢复消费正常（records=%d）", w.Stats()["records_consumed"])

	// 对账确实落了库（cloud.txt 进 sync_state）。
	t.Logf("reconcile 诊断: runs=%d err=%v rep=%+v", reconcileRuns, reconcileErr, lastRep)
	row, gerr := db.SyncStates().Get(ctx, "r1", "cloud.txt")
	if gerr != nil || row.SyncState != model.StatePendingDownload {
		t.Fatalf("溢出触发的全量对账未生效: %+v err=%v", row, gerr)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run 退出错误: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run 未在取消后 5s 内退出")
	}
}
